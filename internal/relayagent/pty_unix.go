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

type localPTY struct {
	ptmx   *os.File
	cmd    *exec.Cmd
	cancel context.CancelFunc
	once   sync.Once
}

func (p *localPTY) close() {
	p.once.Do(func() {
		p.cancel()
		if p.cmd != nil && p.cmd.Process != nil {
			_ = p.cmd.Process.Signal(syscall.SIGHUP)
		}
		if p.ptmx != nil {
			_ = p.ptmx.Close()
		}
	})
}

type ptyManager struct {
	mu      sync.Mutex
	streams map[uint64]*localPTY
}

func newPTYManager() *ptyManager {
	return &ptyManager{streams: map[uint64]*localPTY{}}
}

func (m *ptyManager) open(ctx context.Context, svc *service.Service, conn *peerlink.Conn, streamID uint64, req peerlink.PTYOpenReq) {
	cols := req.Cols
	if cols < 20 || cols > 400 {
		cols = 120
	}
	rows := req.Rows
	if rows < 5 || rows > 200 {
		rows = 36
	}
	pCtx, cancel := context.WithCancel(ctx)
	opts := service.TerminalOptions{
		Yolo:       req.Yolo,
		Args:       req.Args,
		HideStatus: req.HideStatus,
		AttachOnly: req.AttachOnly,
	}
	plan, err := svc.PlanSessionTerminal(pCtx, req.SessionID, opts)
	if err != nil {
		cancel()
		_ = conn.SendFrame(peerlink.Frame{Type: peerlink.FramePTYClose, StreamID: streamID, Error: err.Error()})
		return
	}
	plan, err = svc.FinalizeSessionTerminal(pCtx, plan)
	if err != nil {
		cancel()
		_ = conn.SendFrame(peerlink.Frame{Type: peerlink.FramePTYClose, StreamID: streamID, Error: err.Error()})
		return
	}
	if strings.TrimSpace(plan.Bin) == "" || strings.ContainsAny(plan.Bin, "\x00\r\n") {
		cancel()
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
	cmd.Env = buildPTYEnv(plan.Env, plan.UnsetEnv)

	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: rows, Cols: cols})
	if err != nil {
		cancel()
		_ = conn.SendFrame(peerlink.Frame{Type: peerlink.FramePTYClose, StreamID: streamID, Error: err.Error()})
		return
	}
	lp := &localPTY{ptmx: ptmx, cmd: cmd, cancel: cancel}
	m.mu.Lock()
	if len(m.streams) >= peerlink.MaxPTYStreams {
		m.mu.Unlock()
		lp.close()
		_ = conn.SendFrame(peerlink.Frame{Type: peerlink.FramePTYClose, StreamID: streamID, Error: peerlink.ErrStreamLimit.Error()})
		return
	}
	m.streams[streamID] = lp
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		delete(m.streams, streamID)
		m.mu.Unlock()
		lp.close()
	}()

	buf := make([]byte, 16384)
	for {
		n, rErr := ptmx.Read(buf)
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, buf[:n])
			if wErr := conn.SendFrame(peerlink.Frame{Type: peerlink.FramePTYData, StreamID: streamID, Data: chunk}); wErr != nil {
				return
			}
		}
		if rErr != nil {
			break
		}
	}
	exitCode := 0
	if wErr := cmd.Wait(); wErr != nil {
		var ee *exec.ExitError
		if errors.As(wErr, &ee) {
			exitCode = ee.ExitCode()
		}
	}
	_ = conn.SendFrame(peerlink.Frame{Type: peerlink.FramePTYClose, StreamID: streamID, ExitCode: exitCode})
}

func (m *ptyManager) write(streamID uint64, data []byte) {
	m.mu.Lock()
	lp := m.streams[streamID]
	m.mu.Unlock()
	if lp != nil && lp.ptmx != nil && len(data) > 0 {
		_, _ = lp.ptmx.Write(data)
	}
}

func (m *ptyManager) resize(streamID uint64, cols, rows uint16) {
	m.mu.Lock()
	lp := m.streams[streamID]
	m.mu.Unlock()
	if lp != nil && lp.ptmx != nil {
		_ = pty.Setsize(lp.ptmx, &pty.Winsize{Rows: rows, Cols: cols})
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

func buildPTYEnv(extra map[string]string, unset []string) []string {
	drop := make(map[string]bool, len(unset)+len(extra))
	for _, k := range unset {
		drop[k] = true
	}
	for k := range extra {
		drop[k] = true
	}
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if drop[k] {
			continue
		}
		env = append(env, kv)
	}
	for k, v := range extra {
		env = append(env, k+"="+v)
	}
	return env
}
