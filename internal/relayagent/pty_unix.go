//go:build !windows

package relayagent

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/creack/pty"
)

var errRelayManagedPin = errors.New("select the current managed Session and run")

// validateRelayTerminalPlan requires an exact incoming canonical Session ID and
// managed generation before attaching to (or triggering a managed resume for) a
// managed run at the connector boundary. Unpinned legacy requests stay confined
// to legacy unmanaged terminals.
func validateRelayTerminalPlan(req peerlink.PTYOpenReq, plan service.TerminalPlan, managedAvailable bool) error {
	if plan.NeedsTmuxResume && managedAvailable {
		return errRelayManagedPin
	}
	if plan.Mode == service.ManagedTerminalMode || plan.RunID != "" || req.RunID != "" {
		if plan.Mode != service.ManagedTerminalMode || req.RunID == "" || req.SessionID == "" ||
			plan.SessionID != req.SessionID || plan.RunID != req.RunID {
			return errRelayManagedPin
		}
	}
	return nil
}

const (
	ptyInputQueueBytes  = 256 << 10
	ptyInputQueueFrames = 128
)

type localPTY struct {
	mu     sync.Mutex
	ptmx   *os.File
	cmd    *exec.Cmd
	cancel context.CancelFunc
	closed bool
	in     *service.TerminalInputQueue
}

func newLocalPTY(cancel context.CancelFunc) *localPTY {
	return &localPTY{
		cancel: cancel,
		in:     service.NewTerminalInputQueue(ptyInputQueueFrames, ptyInputQueueBytes),
	}
}

func (p *localPTY) attach(ptmx *os.File, cmd *exec.Cmd) bool {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		if cmd != nil && cmd.Process != nil {
			_ = cmd.Process.Signal(syscall.SIGHUP)
		}
		if ptmx != nil {
			_ = ptmx.Close()
		}
		return false
	}
	p.ptmx = ptmx
	p.cmd = cmd
	p.mu.Unlock()
	return true
}

func (p *localPTY) enqueueData(data []byte) bool {
	if len(data) == 0 {
		return true
	}
	if !p.in.TryPushData(data) {
		p.close()
		return false
	}
	return true
}

func (p *localPTY) enqueueResize(cols, rows uint16) {
	p.in.PushResize(cols, rows)
}

func (p *localPTY) close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	cancel := p.cancel
	cmd := p.cmd
	ptmx := p.ptmx
	p.mu.Unlock()
	p.in.Discard()
	if cancel != nil {
		cancel()
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Signal(syscall.SIGHUP)
	}
	if ptmx != nil {
		_ = ptmx.Close()
	}
}

type ptyManager struct {
	mu       sync.Mutex
	streams  map[uint64]*localPTY
	tokenEnv string
}

func newPTYManager(tokenEnv string) *ptyManager {
	return &ptyManager{
		streams:  map[uint64]*localPTY{},
		tokenEnv: strings.TrimSpace(tokenEnv),
	}
}

func sendPTYClose(conn *peerlink.Conn, streamID uint64, exitCode int, errMsg string) {
	_ = conn.SendFrame(peerlink.Frame{Type: peerlink.FramePTYClose, StreamID: streamID, ExitCode: exitCode, Error: errMsg})
}

func (m *ptyManager) open(ctx context.Context, svc *service.Service, conn *peerlink.Conn, streamID uint64, req peerlink.PTYOpenReq) {
	if err := checkPTYOpenPolicy(svc, req); err != nil {
		sendPTYClose(conn, streamID, 0, err.Error())
		return
	}
	if strings.Contains(strings.TrimSpace(req.SessionID), "/") {
		sendPTYClose(conn, streamID, 0, "peer agent only accepts local session ids")
		return
	}
	pCtx, cancel := context.WithCancel(ctx)
	lp := newLocalPTY(cancel)
	m.mu.Lock()
	if len(m.streams) >= peerlink.MaxPTYStreams {
		m.mu.Unlock()
		cancel()
		sendPTYClose(conn, streamID, 0, peerlink.ErrStreamLimit.Error())
		return
	}
	if _, dup := m.streams[streamID]; dup {
		m.mu.Unlock()
		cancel()
		sendPTYClose(conn, streamID, 0, "duplicate terminal stream id")
		return
	}
	m.streams[streamID] = lp
	m.mu.Unlock()

	go m.runStream(pCtx, svc, conn, streamID, req, lp)
}

func (m *ptyManager) runStream(pCtx context.Context, svc *service.Service, conn *peerlink.Conn, streamID uint64, req peerlink.PTYOpenReq, lp *localPTY) {
	defer func() {
		m.mu.Lock()
		if m.streams[streamID] == lp {
			delete(m.streams, streamID)
		}
		m.mu.Unlock()
		lp.close()
	}()

	cols, rows := req.Cols, req.Rows
	if cols < 20 || cols > 400 {
		cols = 120
	}
	if rows < 5 || rows > 200 {
		rows = 36
	}
	opts := service.TerminalOptions{
		Yolo:       req.Yolo,
		Args:       req.Args,
		HideStatus: req.HideStatus,
		AttachOnly: req.AttachOnly,
		RunID:      req.RunID,
	}
	plan, err := svc.PlanSessionTerminal(pCtx, req.SessionID, opts)
	if err == nil {
		err = checkPTYPlanPolicy(svc, plan)
	}
	if err == nil {
		err = validateRelayTerminalPlan(req, plan, broker.Available())
	}
	if err == nil {
		plan, err = svc.FinalizeSessionTerminal(pCtx, plan)
	}
	if err == nil {
		err = validateRelayTerminalPlan(req, plan, broker.Available())
	}
	if err != nil {
		sendPTYClose(conn, streamID, 0, err.Error())
		return
	}
	switch plan.Mode {
	case service.ManagedTerminalMode:
		err := plan.RunManagedTerminal(pCtx, cols, rows, lp.in, nil, func() error {
			return conn.SendFrameCtx(pCtx, peerlink.Frame{Type: peerlink.FramePTYReady, StreamID: streamID})
		}, func(data []byte) error {
			return conn.SendFrameCtx(pCtx, peerlink.Frame{Type: peerlink.FramePTYData, StreamID: streamID, Data: data})
		})
		errMsg := ""
		if err != nil {
			errMsg = err.Error()
		}
		sendPTYClose(conn, streamID, 0, errMsg)
		return
	case service.RexTerminalMode:
		lp.runRexTerminal(pCtx, svc, conn, streamID, plan, cols, rows)
		return
	}
	if strings.TrimSpace(plan.Bin) == "" || strings.ContainsAny(plan.Bin, "\x00\r\n") {
		sendPTYClose(conn, streamID, 0, "empty terminal command")
		return
	}
	if err := svc.CheckViewer(pCtx, &plan); err != nil {
		sendPTYClose(conn, streamID, 0, err.Error())
		return
	}
	cmd := exec.CommandContext(pCtx, plan.Bin, plan.Args...)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGHUP) }
	cmd.WaitDelay = 800 * time.Millisecond
	if plan.Dir != "" {
		if info, sErr := os.Stat(plan.Dir); sErr == nil && info.IsDir() {
			cmd.Dir = plan.Dir
		}
	}
	cmd.Env = buildPTYEnv(plan.Env, plan.UnsetEnv, m.tokenEnv)

	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: rows, Cols: cols})
	if err != nil {
		sendPTYClose(conn, streamID, 0, err.Error())
		return
	}

	reap := func() int {
		if wErr := cmd.Wait(); wErr != nil {
			var ee *exec.ExitError
			if errors.As(wErr, &ee) {
				return ee.ExitCode()
			}
		}
		return 0
	}

	if !lp.attach(ptmx, cmd) {
		_ = reap()
		return
	}

	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for {
			ev, ok := lp.in.Pop(pCtx)
			if !ok {
				return
			}
			if svc.CheckViewer(pCtx, &plan) != nil {
				lp.close()
				return
			}
			if ev.Cols != 0 {
				_ = pty.Setsize(ptmx, &pty.Winsize{Cols: ev.Cols, Rows: ev.Rows})
				continue
			}
			if len(ev.Data) > 0 {
				if _, wErr := ptmx.Write(ev.Data); wErr != nil {
					return
				}
			}
		}
	}()

	buf := make([]byte, 16384)
	sendFailed := false
	for {
		n, rErr := ptmx.Read(buf)
		if n > 0 {
			if svc.CheckViewer(pCtx, &plan) != nil {
				break
			}
			chunk := append([]byte(nil), buf[:n]...)
			if wErr := conn.SendFrame(peerlink.Frame{Type: peerlink.FramePTYData, StreamID: streamID, Data: chunk}); wErr != nil {
				sendFailed = true
				lp.close()
				break
			}
		}
		if rErr != nil {
			break
		}
	}

	lp.close()
	<-writerDone
	exitCode := reap()
	if !sendFailed {
		sendPTYClose(conn, streamID, exitCode, "")
	}
}

func (m *ptyManager) lookup(streamID uint64, remove bool) *localPTY {
	m.mu.Lock()
	lp := m.streams[streamID]
	if remove {
		delete(m.streams, streamID)
	}
	m.mu.Unlock()
	return lp
}

func (m *ptyManager) write(streamID uint64, data []byte) {
	if lp := m.lookup(streamID, false); lp != nil {
		_ = lp.enqueueData(data)
	}
}

func (m *ptyManager) resize(streamID uint64, cols, rows uint16) {
	if lp := m.lookup(streamID, false); lp != nil {
		lp.enqueueResize(cols, rows)
	}
}

func (m *ptyManager) close(streamID uint64) {
	if lp := m.lookup(streamID, true); lp != nil {
		lp.close()
	}
}

func (m *ptyManager) closeAll() {
	m.mu.Lock()
	all := m.streams
	m.streams = map[uint64]*localPTY{}
	m.mu.Unlock()
	for _, lp := range all {
		lp.close()
	}
}

func buildPTYEnv(extra map[string]string, unset []string, tokenEnv string) []string {
	drop := make(map[string]bool, len(unset)+len(extra)+3)
	for _, k := range unset {
		drop[k] = true
	}
	for k := range extra {
		drop[k] = true
	}
	drop["AX_PEER_TOKEN"] = true
	drop["AX_SERVE_TOKEN"] = true
	if tokenEnv != "" {
		drop[tokenEnv] = true
	}
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if drop[k] || strings.HasPrefix(k, "AX_PEER_TOKEN_") {
			continue
		}
		env = append(env, kv)
	}
	for k, v := range extra {
		env = append(env, k+"="+v)
	}
	return env
}
