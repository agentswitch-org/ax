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
	sessID := r.PathValue("id")
	opts := service.TerminalOptions{
		Yolo:       r.URL.Query().Get("yolo") == "1" || r.URL.Query().Get("yolo") == "true",
		Args:       r.URL.Query().Get("args"),
		HideStatus: r.URL.Query().Get("status") == "off" || r.URL.Query().Get("hide_status") == "1",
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

func (s *Server) servePTYWebSocket(w http.ResponseWriter, r *http.Request, plan service.TerminalPlan) {
	if !plan.NeedsTmuxResume && len(plan.Argv) == 0 {
		writeError(w, http.StatusInternalServerError, "empty terminal command")
		return
	}
	cols := clampInt(parseIntParam(r, "cols", 120), 20, 400)
	rows := clampInt(parseIntParam(r, "rows", 36), 5, 200)

	upgrader := websocket.Upgrader{
		ReadBufferSize:  8192,
		WriteBufferSize: 16384,
		CheckOrigin:     s.sameOrigin,
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()

	if plan.NeedsTmuxResume {
		plan, err = s.svc.FinalizeSessionTerminal(r.Context(), plan)
		if err != nil {
			_ = conn.WriteJSON(map[string]any{"type": "error", "message": err.Error()})
			return
		}
		if len(plan.Argv) == 0 {
			_ = conn.WriteJSON(map[string]any{"type": "error", "message": "empty terminal command"})
			return
		}
	}

	cmd := exec.Command(plan.Argv[0], plan.Argv[1:]...)
	if plan.Dir != "" {
		if info, err := os.Stat(plan.Dir); err == nil && info.IsDir() {
			cmd.Dir = plan.Dir
		}
	}
	cmd.Env = buildChildEnv(plan.Env, plan.UnsetEnv)

	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{
		Rows: uint16(rows),
		Cols: uint16(cols),
	})
	if err != nil {
		_ = conn.WriteJSON(map[string]any{"type": "error", "message": "start pty: " + err.Error()})
		return
	}

	var writeMu sync.Mutex
	writeText := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		return conn.WriteMessage(websocket.TextMessage, b)
	}
	writeBinary := func(b []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		return conn.WriteMessage(websocket.BinaryMessage, b)
	}
	writePing := func() error {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		return conn.WriteMessage(websocket.PingMessage, nil)
	}

	_ = writeText(map[string]any{
		"type":    "meta",
		"mode":    plan.Mode,
		"label":   plan.Label,
		"harness": plan.Harness,
		"target":  plan.Target,
	})

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	if id, ok := IdentityFromContext(r.Context()); ok && id.SessionNonce != "" && s.cookies != nil {
		unregister := s.cookies.RegisterStream(id.SessionNonce, func() {
			cancel()
			if uc := conn.UnderlyingConn(); uc != nil {
				_ = uc.SetReadDeadline(time.Now())
			}
		})
		defer unregister()
	}
	go func() {
		<-ctx.Done()
		if uc := conn.UnderlyingConn(); uc != nil {
			_ = uc.SetReadDeadline(time.Now())
		}
	}()

	// Reap child process exactly once.
	waitDone := make(chan int, 1)
	go func() {
		waitErr := cmd.Wait()
		code := 0
		if waitErr != nil {
			var ee *exec.ExitError
			if errors.As(waitErr, &ee) {
				code = ee.ExitCode()
			} else {
				code = 1
			}
		}
		waitDone <- code
		close(waitDone)
	}()

	var closePTYOnce sync.Once
	closePTY := func() {
		closePTYOnce.Do(func() {
			_ = ptmx.Close()
		})
	}
	var stopChildOnce sync.Once
	stopChild := func() {
		stopChildOnce.Do(func() {
			cancel()
			if cmd.Process != nil {
				_ = cmd.Process.Signal(syscall.SIGHUP)
			}
			closePTY()
			// Wait briefly for graceful detach/exit, then escalate so we never leak viewers.
			select {
			case <-waitDone:
			case <-time.After(500 * time.Millisecond):
				if cmd.Process != nil {
					_ = cmd.Process.Signal(syscall.SIGTERM)
				}
				select {
				case <-waitDone:
				case <-time.After(300 * time.Millisecond):
					if cmd.Process != nil {
						_ = cmd.Process.Kill()
					}
					<-waitDone
				}
			}
		})
	}
	defer func() {
		stopChild()
		s.svc.NotifyRefresh()
	}()

	// Ping ticker to keep Tailscale/proxy connections healthy.
	go func() {
		ticker := time.NewTicker(s.pingEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, ok := s.authenticate(r); !ok {
					cancel()
					return
				}
				if err := writePing(); err != nil {
					cancel()
					return
				}
			}
		}
	}()

	// PTY stdout -> WebSocket binary frames.
	ptyDone := make(chan struct{})
	go func() {
		defer close(ptyDone)
		buf := make([]byte, 16*1024)
		for {
			n, readErr := ptmx.Read(buf)
			if n > 0 {
				chunk := make([]byte, n)
				copy(chunk, buf[:n])
				if err := writeBinary(chunk); err != nil {
					cancel()
					return
				}
			}
			if readErr != nil {
				break
			}
		}
		// Child closed PTY; report exit status to client if WS is still open.
		code := 0
		select {
		case c, ok := <-waitDone:
			if ok {
				code = c
			}
		case <-time.After(300 * time.Millisecond):
		}
		_ = writeText(map[string]any{"type": "exit", "code": code})
		writeMu.Lock()
		_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "process exited"))
		writeMu.Unlock()
		cancel()
	}()

	// Unblock WS read loop cleanly when PTY finishes using the underlying
	// concurrency-safe net.Conn deadline instead of Gorilla's single-reader API.
	go func() {
		<-ctx.Done()
		if uc := conn.UnderlyingConn(); uc != nil {
			_ = uc.SetReadDeadline(time.Now())
		}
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
				c := clampInt(ctrl.Cols, 20, 400)
				rr := clampInt(ctrl.Rows, 5, 200)
				_ = pty.Setsize(ptmx, &pty.Winsize{
					Rows: uint16(rr),
					Cols: uint16(c),
				})
			}
		}
	}
	stopChild()
	<-ptyDone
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

func parseIntParam(r *http.Request, key string, def int) int {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
