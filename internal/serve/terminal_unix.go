//go:build !windows

package serve

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/creack/pty"
	"github.com/gorilla/websocket"
)

func terminalSupported() bool { return true }

type termControlMsg struct {
	Type string `json:"type"`
	Cols int    `json:"cols,omitempty"`
	Rows int    `json:"rows,omitempty"`
}

func (s *Server) handleSessionTerminal(w http.ResponseWriter, r *http.Request) {
	id, _ := IdentityFromContext(r.Context())
	if s.readOnly || id.ReadOnly || s.noTerminal {
		writeError(w, http.StatusForbidden, "interactive terminal is disabled on this server")
		return
	}
	if !s.sameOrigin(r) {
		writeError(w, http.StatusForbidden, "cross-origin terminal request rejected")
		return
	}
	sessID := requestSessionKey(r)
	opts := service.TerminalOptions{
		Yolo:       r.URL.Query().Get("yolo") == "1" || r.URL.Query().Get("yolo") == "true",
		Args:       r.URL.Query().Get("args"),
		HideStatus: r.URL.Query().Get("status") == "off" || r.URL.Query().Get("hide_status") == "1",
		AttachOnly: r.URL.Query().Get("attach_only") == "1" || r.URL.Query().Get("attach_only") == "true",
	}
	var (
		plan service.TerminalPlan
		err  error
	)
	if s.planSessionTerm != nil {
		plan, err = s.planSessionTerm(r.Context(), sessID, opts)
	} else {
		plan, err = s.svc.PlanSessionTerminal(r.Context(), sessID, opts)
	}
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	s.servePTYWebSocket(w, r, plan)
}

func (s *Server) handleLocationTerminal(w http.ResponseWriter, r *http.Request) {
	id, _ := IdentityFromContext(r.Context())
	if s.readOnly || id.ReadOnly || s.noTerminal {
		writeError(w, http.StatusForbidden, "interactive terminal is disabled on this server")
		return
	}
	if !s.sameOrigin(r) {
		writeError(w, http.StatusForbidden, "cross-origin terminal request rejected")
		return
	}
	q := r.URL.Query()
	loc := mux.Location{
		Instance:  q.Get("instance"),
		SessionID: q.Get("session_id"),
		Session:   q.Get("session"),
		WindowID:  q.Get("window_id"),
		Window:    q.Get("window"),
	}
	termOpts := service.TerminalOptions{
		HideStatus: q.Get("status") == "off" || q.Get("hide_status") == "1",
	}
	var (
		plan service.TerminalPlan
		err  error
	)
	if s.planLocationTerm != nil {
		plan, err = s.planLocationTerm(r.Context(), loc)
	} else {
		plan, err = s.svc.PlanLocationTerminalWithOptions(r.Context(), loc, q.Get("pane_id"), termOpts)
	}
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	s.servePTYWebSocket(w, r, plan)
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

func (s *Server) webSocketStream(r *http.Request, conn *websocket.Conn) (context.Context, context.CancelFunc, *frameWriter) {
	ctx, cancel := context.WithCancel(r.Context())
	writer := &frameWriter{conn: conn}
	id, _ := IdentityFromContext(ctx)
	unregister := s.cookies.RegisterStream(id.SessionNonce, cancel)
	context.AfterFunc(ctx, func() { _ = conn.Close() })
	go func() {
		ticker := time.NewTicker(s.pingEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, ok := s.authenticate(r); !ok || writer.write(websocket.PingMessage, nil) != nil {
					cancel()
					return
				}
			}
		}
	}()
	return ctx, func() {
		cancel()
		unregister()
	}, writer
}

func (s *Server) servePTYWebSocket(w http.ResponseWriter, r *http.Request, plan service.TerminalPlan) {
	if plan.Mode == "relay-pty" {
		s.serveRelayPTYWebSocket(w, r, plan)
		return
	}
	if !plan.NeedsTmuxResume && strings.TrimSpace(plan.Bin) == "" {
		writeError(w, http.StatusInternalServerError, "empty terminal command")
		return
	}
	cols := parseUint16Param(r, "cols", 120, 20, 400)
	rows := parseUint16Param(r, "rows", 36, 5, 200)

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
	ctx, cancel, writer := s.webSocketStream(r, conn)
	defer cancel()
	if ctx.Err() != nil {
		return
	}
	plan, err = s.svc.FinalizeSessionTerminal(ctx, plan)
	if err != nil {
		_ = writer.text(map[string]any{"type": "error", "message": err.Error()})
		return
	}
	if strings.TrimSpace(plan.Bin) == "" || strings.ContainsAny(plan.Bin, "\x00\r\n") {
		_ = writer.text(map[string]any{"type": "error", "message": "empty terminal command"})
		return
	}

	cmd := exec.CommandContext(ctx, plan.Bin, plan.Args...)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGHUP) }
	cmd.WaitDelay = 800 * time.Millisecond
	if plan.Dir != "" {
		if info, err := os.Stat(plan.Dir); err == nil && info.IsDir() {
			cmd.Dir = plan.Dir
		}
	}
	cmd.Env = buildChildEnv(plan.Env, plan.UnsetEnv)

	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{
		Rows: rows,
		Cols: cols,
	})
	if err != nil {
		_ = writer.text(map[string]any{"type": "error", "message": "start pty: " + err.Error()})
		return
	}

	_ = writer.text(map[string]any{
		"type":    "meta",
		"mode":    plan.Mode,
		"label":   plan.Label,
		"harness": plan.Harness,
		"target":  plan.Target,
	})

	// Reap child process exactly once.
	waitDone := make(chan struct{})
	var code int
	go func() {
		waitErr := cmd.Wait()
		if waitErr != nil {
			var ee *exec.ExitError
			if errors.As(waitErr, &ee) {
				code = ee.ExitCode()
			} else {
				code = 1
			}
		}
		close(waitDone)
	}()

	ptyDone := make(chan struct{})
	defer func() {
		cancel()
		_ = ptmx.Close()
		<-waitDone
		<-ptyDone
		s.svc.NotifyRefresh()
	}()

	// PTY stdout -> WebSocket binary frames.
	go func() {
		defer close(ptyDone)
		buf := make([]byte, 16*1024)
		for {
			n, readErr := ptmx.Read(buf)
			if n > 0 {
				if err := writer.write(websocket.BinaryMessage, buf[:n]); err != nil {
					cancel()
					return
				}
			}
			if readErr != nil {
				break
			}
		}
		select {
		case <-waitDone:
			_ = writer.text(map[string]any{"type": "exit", "code": code})
			_ = writer.write(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "process exited"))
		case <-ctx.Done():
		}
		cancel()
	}()

	// WebSocket -> PTY stdin / resize.
	conn.SetReadLimit(1 << 20)
	for {
		msgType, data, err := conn.ReadMessage()
		if err != nil {
			break
		}
		switch msgType {
		case websocket.BinaryMessage:
			if len(data) > 0 {
				if _, err := ptmx.Write(data); err != nil {
					return
				}
			}
		case websocket.TextMessage:
			var ctrl termControlMsg
			if json.Unmarshal(data, &ctrl) == nil && ctrl.Type == "resize" {
				c := clampUint16(ctrl.Cols, 20, 400)
				rr := clampUint16(ctrl.Rows, 5, 200)
				_ = pty.Setsize(ptmx, &pty.Winsize{
					Rows: rr,
					Cols: c,
				})
			}
		}
	}
}

func buildChildEnv(set map[string]string, unset []string) []string {
	drop := make(map[string]bool, len(unset)+len(set))
	for _, k := range unset {
		drop[k] = true
	}
	for k := range set {
		drop[k] = true
	}
	base := os.Environ()
	out := make([]string, 0, len(base)+len(set))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if drop[k] {
			continue
		}
		out = append(out, kv)
	}
	for k, v := range set {
		out = append(out, k+"="+v)
	}
	return out
}

func parseUint16Param(r *http.Request, key string, def, lo, hi uint16) uint16 {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return def
	}
	n, err := strconv.ParseUint(raw, 10, 16)
	if err != nil || n == 0 {
		return def
	}
	v := uint16(n)
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func clampUint16(v int, lo, hi uint16) uint16 {
	if v < int(lo) {
		return lo
	}
	if v > int(hi) {
		return hi
	}
	return uint16(v)
}
