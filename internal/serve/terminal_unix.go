//go:build !windows

package serve

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/agentswitch-org/ax/internal/caller"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/creack/pty"
	"github.com/gorilla/websocket"
)

func terminalSupported() bool { return true }

func (s *Server) handleSessionTerminal(w http.ResponseWriter, r *http.Request) {
	if !s.allowTerminalWebSocket(w, r) {
		return
	}
	r = r.WithContext(caller.HTTP(r.Context(), r.URL.Query().Get("ax_client")))
	sessID := requestSessionKey(r)
	opts := sessionTerminalOptions(r)
	if opts.Resume && !s.requireCallerScope(w, r, service.ScopeSessionLifecycle) {
		return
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
		if errors.Is(err, service.ErrForbidden) {
			s.telemetry.recordAuthFailure("forbidden")
		}
		writeServiceErr(w, err)
		return
	}
	if terminalRequiresLifecycle(opts, plan) &&
		!s.requireCallerScope(w, r, service.ScopeSessionLifecycle) {
		return
	}
	// Don't turn a stale native link or an unpinned request into an
	// attachment to whatever managed run happens to exist now.
	if plan.RunID != "" && (plan.SessionID != sessID || plan.RunID != opts.RunID || len(r.URL.Query()["managed_run_id"]) != 1) {
		writeError(w, http.StatusBadRequest, "select the current managed Session and run")
		return
	}
	s.servePTYWebSocket(w, r, plan)
}

func (s *Server) handleLocationTerminal(w http.ResponseWriter, r *http.Request) {
	if !s.allowTerminalWebSocket(w, r) {
		return
	}
	q := r.URL.Query()
	r = r.WithContext(caller.HTTP(r.Context(), q.Get("ax_client")))
	if q.Has("managed") || q.Has("managed_run_id") {
		writeError(w, http.StatusBadRequest, "managed terminals require a Session ID")
		return
	}
	loc := locationFromQuery(q)
	if s.locationIsRemote(r.Context(), loc) && !s.requireRemoteWrite(w, r) {
		return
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
		if errors.Is(err, service.ErrForbidden) {
			s.telemetry.recordAuthFailure("forbidden")
		}
		writeServiceErr(w, err)
		return
	}
	if terminalRequiresLifecycle(termOpts, plan) &&
		!s.requireCallerScope(w, r, service.ScopeSessionLifecycle) {
		return
	}
	s.servePTYWebSocket(w, r, plan)
}

func (s *Server) servePTYWebSocket(w http.ResponseWriter, r *http.Request, plan service.TerminalPlan) {
	if plan.Mode == "relay-pty" {
		s.serveRelayPTYWebSocket(w, r, plan)
		return
	}
	if plan.Mode != service.RexTerminalMode && plan.Mode != service.ManagedTerminalMode && !plan.NeedsTmuxResume && strings.TrimSpace(plan.Bin) == "" {
		writeError(w, http.StatusInternalServerError, "empty terminal command")
		return
	}
	cols := parseUint16Param(r, "cols", 120, 20, 400)
	rows := parseUint16Param(r, "rows", 36, 5, 200)

	ws := s.openPlannedTerminal(w, r, &plan)
	if ws == nil {
		return
	}
	defer ws.close()
	ctx, conn, writer := ws.ctx, ws.conn, ws.writer
	if plan.Mode == service.ManagedTerminalMode || plan.RunID != "" {
		input := terminalInputStream(ctx, ws.stop, conn)
		err := plan.RunManagedTerminal(ctx, cols, rows, input, nil, func() error {
			return writer.text(terminalMeta(plan, cols, rows))
		}, func(data []byte) error {
			return writer.write(websocket.BinaryMessage, data)
		})
		if ctx.Err() == nil {
			if err != nil {
				_ = writer.errMsg(err.Error())
			} else {
				_ = writer.text(map[string]any{"type": "exit"})
			}
		}
		return
	}
	if plan.Mode == service.RexTerminalMode {
		s.serveRexTerminal(ctx, conn, writer, plan, cols, rows)
		return
	}
	if strings.TrimSpace(plan.Bin) == "" || strings.ContainsAny(plan.Bin, "\x00\r\n") {
		_ = writer.errMsg("empty terminal command")
		return
	}

	if err := s.svc.CheckViewer(ctx, &plan); err != nil {
		_ = writer.errMsg(err.Error())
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
		_ = writer.errMsg("start pty: " + err.Error())
		return
	}

	_ = writer.text(terminalMeta(plan, cols, rows))

	// Reap child process exactly once.
	waitDone := make(chan struct{})
	var code int
	go func() {
		if waitErr := cmd.Wait(); waitErr != nil {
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
		ws.stop()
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
				if s.svc.CheckViewer(ctx, &plan) != nil || writer.write(websocket.BinaryMessage, buf[:n]) != nil {
					ws.stop()
					return
				}
			}
			if readErr != nil {
				break
			}
		}
		select {
		case <-waitDone:
			_ = writer.exit(code)
			_ = writer.write(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "process exited"))
		case <-ctx.Done():
		}
		ws.stop()
	}()

	// WebSocket -> PTY stdin / resize.
	conn.SetReadLimit(1 << 20)
	for {
		ev, err := readTerminalInput(conn)
		if err != nil || s.svc.CheckViewer(ctx, &plan) != nil {
			return
		}
		if ev.Cols != 0 {
			_ = pty.Setsize(ptmx, &pty.Winsize{Rows: ev.Rows, Cols: ev.Cols})
		} else if _, err := ptmx.Write(ev.Data); err != nil {
			return
		}
	}
}

const (
	terminalInputQueueFrames = 128
	terminalInputQueueBytes  = 256 << 10
)

func terminalInputStream(ctx context.Context, cancel context.CancelFunc, conn *websocket.Conn) *service.TerminalInputQueue {
	input := service.NewTerminalInputQueue(terminalInputQueueFrames, terminalInputQueueBytes)
	go func() {
		defer func() {
			input.Close()
			cancel()
		}()
		conn.SetReadLimit(1 << 20)
		for {
			event, err := readTerminalInput(conn)
			if err != nil {
				return
			}
			if event.Cols != 0 {
				input.PushResize(event.Cols, event.Rows)
				continue
			}
			if !input.PushData(ctx, event.Data) {
				return
			}
		}
	}()
	return input
}

func buildChildEnv(set map[string]string, unset []string) []string {
	extra := make([]string, 0, len(set))
	for k, v := range set {
		extra = append(extra, k+"="+v)
	}
	return shell.MergeEnv(os.Environ(), extra, unset...)
}

func parseUint16Param(r *http.Request, key string, def, lo, hi uint16) uint16 {
	n, err := strconv.ParseUint(strings.TrimSpace(r.URL.Query().Get(key)), 10, 16)
	if err != nil || n == 0 {
		return def
	}
	return clampUint16(int(n), lo, hi)
}
