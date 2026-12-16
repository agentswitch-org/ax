package serve

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/build"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/gorilla/websocket"
)

type PeerAuthenticator struct {
	shared string
	named  map[string]string
}

func NewPeerAuthenticator(shared string, named map[string]string) *PeerAuthenticator {
	s := strings.TrimSpace(shared)
	clean := make(map[string]string, len(named))
	for k, v := range named {
		nk := strings.TrimSpace(k)
		nv := strings.TrimSpace(v)
		if peerlink.ValidPeerName(nk) && nv != "" {
			clean[nk] = nv
		}
	}
	if s == "" && len(clean) == 0 {
		return nil
	}
	return &PeerAuthenticator{shared: s, named: clean}
}

func (a *PeerAuthenticator) AuthenticateRequest(r *http.Request) (pinnedName string, shared bool, ok bool) {
	if a == nil || r == nil {
		return "", false, false
	}
	hdr := r.Header.Get("Authorization")
	tok, hasBearer := strings.CutPrefix(hdr, "Bearer ")
	tok = strings.TrimSpace(tok)
	if !hasBearer || tok == "" {
		return "", false, false
	}
	for name, secret := range a.named {
		if subtle.ConstantTimeCompare([]byte(tok), []byte(secret)) == 1 {
			return name, false, true
		}
	}
	if a.shared != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(a.shared)) == 1 {
		return "", true, true
	}
	return "", false, false
}

func (a *PeerAuthenticator) IsNamed(name string) bool {
	if a == nil {
		return false
	}
	for k := range a.named {
		if strings.EqualFold(k, name) {
			return true
		}
	}
	return false
}

func (s *Server) handlePeerConnect(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.peerAuth == nil {
		s.telemetry.recordAuthFailure("forbidden")
		writeError(w, http.StatusForbidden, "peer relay is not enabled on this server")
		return
	}
	if strings.TrimSpace(r.Header.Get("Origin")) != "" {
		s.telemetry.recordAuthFailure("forbidden")
		writeError(w, http.StatusForbidden, "browser origin rejected on peer relay endpoint")
		return
	}
	pinnedName, isShared, ok := s.peerAuth.AuthenticateRequest(r)
	if !ok {
		s.telemetry.recordAuthFailure("unauthorized")
		writeError(w, http.StatusUnauthorized, "peer authentication required")
		return
	}

	upgrader := websocket.Upgrader{
		ReadBufferSize:  8192,
		WriteBufferSize: 16384,
	}
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}

	_ = ws.SetReadDeadline(time.Now().Add(10 * time.Second))
	conn := peerlink.NewConn(ws, peerlink.Handlers{
		PingEvery: s.pingEvery,
	})
	first, err := conn.ReadFrame()
	if err != nil || first.Type != peerlink.FrameHello {
		_ = conn.Close()
		return
	}
	var hello peerlink.HelloMsg
	if err := json.Unmarshal(first.Payload, &hello); err != nil || hello.Proto != peerlink.ProtoVersion {
		_ = conn.Close()
		return
	}

	assignedName := pinnedName
	if assignedName == "" && isShared {
		cand := strings.TrimSpace(hello.Name)
		if !peerlink.ValidPeerName(cand) || s.peerAuth.IsNamed(cand) {
			_ = conn.Close()
			return
		}
		assignedName = cand
	}
	if !peerlink.ValidPeerName(assignedName) {
		_ = conn.Close()
		return
	}

	peerConn := peerlink.NewConn(ws, peerlink.Handlers{
		PingEvery: s.pingEvery,
		OnReport: func(msg peerlink.ReportMsg) {
			s.svc.ApplyRelayReport(assignedName, msg.Report)
		},
	})
	unregister, err := s.svc.RegisterRelayPeer(assignedName, hello.NodeID, peerConn, hello.Capability)
	if err != nil {
		_ = peerConn.Close()
		return
	}
	defer unregister()

	welcomePayload, err := json.Marshal(peerlink.WelcomeMsg{
		Proto:         peerlink.ProtoVersion,
		Name:          assignedName,
		ServerNodeID:  s.svc.LocalNodeID(),
		ServerVersion: build.Version,
	})
	if err != nil {
		_ = peerConn.Close()
		return
	}
	if err := peerConn.SendFrame(peerlink.Frame{Type: peerlink.FrameWelcome, Payload: welcomePayload}); err != nil {
		_ = peerConn.Close()
		return
	}

	s.logger.Info("peer_connected", "host", assignedName)
	defer s.logger.Info("peer_disconnected", "host", assignedName)

	_ = peerConn.Run(r.Context())
}

type relayFrameWriter struct {
	mu   sync.Mutex
	conn *websocket.Conn
}

func (w *relayFrameWriter) write(kind int, data []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.conn.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return err
	}
	return w.conn.WriteMessage(kind, data)
}

func (w *relayFrameWriter) text(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return w.write(websocket.TextMessage, data)
}

func (s *Server) serveRelayPTYWebSocket(w http.ResponseWriter, r *http.Request, plan service.TerminalPlan) {
	cols := parseRelayUint16Param(r, "cols", 120, 20, 400)
	rows := parseRelayUint16Param(r, "rows", 36, 5, 200)

	upgrader := websocket.Upgrader{
		ReadBufferSize:  8192,
		WriteBufferSize: 16384,
		CheckOrigin:     s.sameOrigin,
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	s.telemetry.streamOpen("terminal")
	s.logger.Debug("stream_open", "kind", "terminal")
	defer func() {
		s.telemetry.streamClose("terminal")
		s.logger.Debug("stream_close", "kind", "terminal")
	}()

	ctx := r.Context()
	writer := &relayFrameWriter{conn: conn}
	id, _ := IdentityFromContext(ctx)
	doneCh := make(chan struct{})
	var closeOnce sync.Once
	stop := func() {
		closeOnce.Do(func() {
			close(doneCh)
			_ = conn.Close()
		})
	}
	unregister := s.cookies.RegisterStream(id.SessionNonce, stop)
	defer func() {
		stop()
		unregister()
	}()

	go func() {
		ticker := time.NewTicker(s.pingEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				stop()
				return
			case <-doneCh:
				return
			case <-ticker.C:
				if _, ok := s.authenticate(r); !ok || writer.write(websocket.PingMessage, nil) != nil {
					stop()
					return
				}
			}
		}
	}()

	stream, err := s.svc.OpenRelayPTY(ctx, plan, cols, rows)
	if err != nil {
		_ = writer.text(map[string]any{"type": "error", "message": err.Error()})
		return
	}
	defer stream.Close()

	_ = writer.text(map[string]any{
		"type":    "meta",
		"label":   plan.Label,
		"harness": plan.Harness,
		"target":  plan.Target,
		"mode":    plan.Mode,
		"cols":    cols,
		"rows":    rows,
	})

	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		conn.SetReadLimit(1 << 20)
		for {
			mt, payload, rErr := conn.ReadMessage()
			if rErr != nil {
				stream.Close()
				return
			}
			switch mt {
			case websocket.BinaryMessage:
				if len(payload) > 0 {
					if err := stream.Write(payload); err != nil {
						return
					}
				}
			case websocket.TextMessage:
				var msg struct {
					Type string `json:"type"`
					Cols int    `json:"cols"`
					Rows int    `json:"rows"`
				}
				if json.Unmarshal(payload, &msg) == nil && msg.Type == "resize" {
					c := clampRelayUint16(msg.Cols, 20, 400)
					rw := clampRelayUint16(msg.Rows, 5, 200)
					_ = stream.Resize(c, rw)
				}
			}
		}
	}()

	for ev := range stream.Events() {
		if len(ev.Data) > 0 {
			if err := writer.write(websocket.BinaryMessage, ev.Data); err != nil {
				return
			}
		}
		if ev.Closed {
			if ev.Error != "" {
				_ = writer.text(map[string]any{"type": "error", "message": ev.Error})
			} else {
				_ = writer.text(map[string]any{"type": "exit", "code": ev.ExitCode})
			}
			return
		}
	}
	_ = conn.Close()
	<-readDone
}

func parseRelayUint16Param(r *http.Request, key string, def, lo, hi uint16) uint16 {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return clampRelayUint16(v, int(lo), int(hi))
}

func clampRelayUint16(v, lo, hi int) uint16 {
	if v < lo {
		v = lo
	}
	if v > hi {
		v = hi
	}
	return uint16(v)
}
