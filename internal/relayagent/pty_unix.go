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

	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/creack/pty"
)

const ptyInputQueueBytes = 256 << 10

type ptyInputEvent struct {
	data   []byte
	resize *[2]uint16
}

type localPTY struct {
	mu          sync.Mutex
	ptmx        *os.File
	cmd         *exec.Cmd
	cancel      context.CancelFunc
	closed      bool
	inCh        chan ptyInputEvent
	queuedBytes int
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
	cp := make([]byte, len(data))
	copy(cp, data)
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return false
	}
	if p.queuedBytes+len(cp) > ptyInputQueueBytes {
		p.mu.Unlock()
		p.close()
		return false
	}
	select {
	case p.inCh <- ptyInputEvent{data: cp}:
		p.queuedBytes += len(cp)
		p.mu.Unlock()
		return true
	default:
		p.mu.Unlock()
		p.close()
		return false
	}
}

func (p *localPTY) enqueueResize(cols, rows uint16) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	sz := [2]uint16{cols, rows}
	select {
	case p.inCh <- ptyInputEvent{resize: &sz}:
	default:
	}
	p.mu.Unlock()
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
	close(p.inCh)
	p.mu.Unlock()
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

func (m *ptyManager) open(ctx context.Context, svc *service.Service, conn *peerlink.Conn, streamID uint64, req peerlink.PTYOpenReq) {
	if strings.Contains(strings.TrimSpace(req.SessionID), "/") {
		_ = conn.SendFrame(peerlink.Frame{Type: peerlink.FramePTYClose, StreamID: streamID, Error: "peer agent only accepts local session ids"})
		return
	}
	pCtx, cancel := context.WithCancel(ctx)
	lp := &localPTY{
		cancel: cancel,
		inCh:   make(chan ptyInputEvent, 128),
	}
	m.mu.Lock()
	if len(m.streams) >= peerlink.MaxPTYStreams {
		m.mu.Unlock()
		cancel()
		_ = conn.SendFrame(peerlink.Frame{Type: peerlink.FramePTYClose, StreamID: streamID, Error: peerlink.ErrStreamLimit.Error()})
		return
	}
	if _, dup := m.streams[streamID]; dup {
		m.mu.Unlock()
		cancel()
		_ = conn.SendFrame(peerlink.Frame{Type: peerlink.FramePTYClose, StreamID: streamID, Error: "duplicate terminal stream id"})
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

	cols := req.Cols
	if cols < 20 || cols > 400 {
		cols = 120
	}
	rows := req.Rows
	if rows < 5 || rows > 200 {
		rows = 36
	}
	opts := service.TerminalOptions{
		Yolo:       req.Yolo,
		Args:       req.Args,
		HideStatus: req.HideStatus,
		AttachOnly: req.AttachOnly,
	}
	plan, err := svc.PlanSessionTerminal(pCtx, req.SessionID, opts)
	if err != nil {
		_ = conn.SendFrame(peerlink.Frame{Type: peerlink.FramePTYClose, StreamID: streamID, Error: err.Error()})
		return
	}
	plan, err = svc.FinalizeSessionTerminal(pCtx, plan)
	if err != nil {
		_ = conn.SendFrame(peerlink.Frame{Type: peerlink.FramePTYClose, StreamID: streamID, Error: err.Error()})
		return
	}
	if strings.TrimSpace(plan.Bin) == "" || strings.ContainsAny(plan.Bin, "\x00\r\n") {
		_ = conn.SendFrame(peerlink.Frame{Type: peerlink.FramePTYClose, StreamID: streamID, Error: "empty terminal command"})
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
		_ = conn.SendFrame(peerlink.Frame{Type: peerlink.FramePTYClose, StreamID: streamID, Error: err.Error()})
		return
	}

	waitDone := make(chan int, 1)
	reap := func() int {
		exitCode := 0
		if wErr := cmd.Wait(); wErr != nil {
			var ee *exec.ExitError
			if errors.As(wErr, &ee) {
				exitCode = ee.ExitCode()
			}
		}
		return exitCode
	}

	if !lp.attach(ptmx, cmd) {
		_ = reap()
		return
	}

	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for ev := range lp.inCh {
			if ev.resize != nil {
				_ = pty.Setsize(ptmx, &pty.Winsize{Cols: ev.resize[0], Rows: ev.resize[1]})
				continue
			}
			if len(ev.data) > 0 {
				lp.mu.Lock()
				lp.queuedBytes -= len(ev.data)
				if lp.queuedBytes < 0 {
					lp.queuedBytes = 0
				}
				lp.mu.Unlock()
				if _, wErr := ptmx.Write(ev.data); wErr != nil {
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
			chunk := make([]byte, n)
			copy(chunk, buf[:n])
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
	go func() {
		waitDone <- reap()
	}()
	exitCode := <-waitDone
	if !sendFailed {
		_ = conn.SendFrame(peerlink.Frame{Type: peerlink.FramePTYClose, StreamID: streamID, ExitCode: exitCode})
	}
}

func (m *ptyManager) write(streamID uint64, data []byte) {
	m.mu.Lock()
	lp := m.streams[streamID]
	m.mu.Unlock()
	if lp != nil {
		_ = lp.enqueueData(data)
	}
}

func (m *ptyManager) resize(streamID uint64, cols, rows uint16) {
	m.mu.Lock()
	lp := m.streams[streamID]
	m.mu.Unlock()
	if lp != nil {
		lp.enqueueResize(cols, rows)
	}
}

func (m *ptyManager) close(streamID uint64) {
	m.mu.Lock()
	lp := m.streams[streamID]
	delete(m.streams, streamID)
	m.mu.Unlock()
	if lp != nil {
		lp.close()
	}
}

func (m *ptyManager) closeAll() {
	m.mu.Lock()
	all := make([]*localPTY, 0, len(m.streams))
	for id, lp := range m.streams {
		delete(m.streams, id)
		all = append(all, lp)
	}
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
