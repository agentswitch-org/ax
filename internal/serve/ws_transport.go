package serve

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/service"
	"github.com/gorilla/websocket"
)

type termControlMsg struct {
	Type string `json:"type"`
	Cols int    `json:"cols,omitempty"`
	Rows int    `json:"rows,omitempty"`
	Seq  uint64 `json:"seq,omitempty"`
}

type frameWriter struct {
	mu   sync.Mutex
	conn *websocket.Conn
}

func (w *frameWriter) write(kind int, data []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.conn.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return err
	}
	return w.conn.WriteMessage(kind, data)
}

func (w *frameWriter) text(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return w.write(websocket.TextMessage, data)
}

func (w *frameWriter) errMsg(msg string) error {
	return w.text(map[string]any{"type": "error", "message": msg})
}

func (w *frameWriter) exit(code int) error {
	return w.text(map[string]any{"type": "exit", "code": code})
}

func (s *Server) allowTerminalWebSocket(w http.ResponseWriter, r *http.Request) bool {
	caps := s.callerCapabilities(r)
	if !caps.Has(service.ScopeSessionInteract) || s.noTerminal {
		writeError(w, http.StatusForbidden, "interactive terminal is disabled on this server")
		return false
	}
	if !s.sameOrigin(r) {
		writeError(w, http.StatusForbidden, "cross-origin terminal request rejected")
		return false
	}
	return true
}

type wsStream struct {
	ctx     context.Context
	conn    *websocket.Conn
	writer  *frameWriter
	stop    func()
	cleanup func()
}

func (ws *wsStream) close() {
	if ws != nil && ws.cleanup != nil {
		ws.cleanup()
	}
}

func (s *Server) openTerminalWebSocket(w http.ResponseWriter, r *http.Request, kind string) (*wsStream, bool) {
	upgrader := websocket.Upgrader{
		ReadBufferSize:  8192,
		WriteBufferSize: 16384,
		CheckOrigin:     s.sameOrigin,
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return nil, false
	}
	s.telemetry.streamOpen(kind)
	s.logger.Debug("stream_open", "kind", kind)

	ctx, cancel := context.WithCancel(r.Context())
	writer := &frameWriter{conn: conn}
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			cancel()
			_ = conn.Close()
		})
	}
	stopAfter := context.AfterFunc(ctx, stop)
	id, _ := IdentityFromContext(ctx)
	unregister := s.cookies.RegisterStream(id.SessionNonce, stop)
	var cleanupOnce sync.Once
	cleanup := func() {
		cleanupOnce.Do(func() {
			stop()
			stopAfter()
			unregister()
			s.telemetry.streamClose(kind)
			s.logger.Debug("stream_close", "kind", kind)
		})
	}
	if ctx.Err() != nil {
		cleanup()
		return nil, false
	}
	pingEvery := s.pingEvery
	if pingEvery <= 0 {
		pingEvery = 20 * time.Second
	}
	go func() {
		ticker := time.NewTicker(pingEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, ok := s.authenticate(r); !ok || writer.write(websocket.PingMessage, nil) != nil {
					stop()
					return
				}
			}
		}
	}()
	return &wsStream{
		ctx:     ctx,
		conn:    conn,
		writer:  writer,
		stop:    stop,
		cleanup: cleanup,
	}, true
}

// Revalidate the owner (or resume) only after a successful upgrade. Both
// local and relay terminals must use the resulting plan, not the preflight.
func (s *Server) openPlannedTerminal(w http.ResponseWriter, r *http.Request, plan *service.TerminalPlan) *wsStream {
	ws, ok := s.openTerminalWebSocket(w, r, "terminal")
	if !ok {
		return nil
	}
	ready, err := s.svc.FinalizeSessionTerminal(ws.ctx, *plan)
	if err != nil {
		_ = ws.writer.errMsg(err.Error())
		ws.close()
		return nil
	}
	*plan = ready
	return ws
}

func readTerminalInput(conn *websocket.Conn) (service.TerminalInput, error) {
	for {
		msgType, data, err := conn.ReadMessage()
		if err != nil {
			return service.TerminalInput{}, err
		}
		switch msgType {
		case websocket.BinaryMessage:
			if len(data) > 0 {
				return service.TerminalInput{Data: data}, nil
			}
		case websocket.TextMessage:
			var ctrl termControlMsg
			if json.Unmarshal(data, &ctrl) == nil && ctrl.Type == "resize" {
				return service.TerminalInput{
					Cols: clampUint16(ctrl.Cols, 20, 400),
					Rows: clampUint16(ctrl.Rows, 5, 200),
				}, nil
			}
		}
	}
}

func clampUint16(v int, lo, hi uint16) uint16 {
	if lo > hi {
		lo, hi = hi, lo
	}
	return uint16(min(max(v, int(lo)), int(hi)))
}

func parseRelayUint16Param(r *http.Request, key string, def, lo, hi uint16) uint16 {
	v, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get(key)))
	if err != nil {
		return def
	}
	return clampUint16(v, lo, hi)
}
