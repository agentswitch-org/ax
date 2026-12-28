//go:build darwin || linux

package broker

import (
	"context"
	"errors"
	"net"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"golang.org/x/term"
)

type nativeClient struct {
	id    string
	pid   int
	actor ClientRecord
	conn  *net.UnixConn
}

// NativeClient holds a verified non-PTY native terminal client registration
// with the local supervisor so the client appears in Clients, PhysicalViewers,
// and ClientRegistry without joining display.viewers or resizing the PTY.
type NativeClient struct {
	conn      *net.UnixConn
	done      chan struct{}
	closeOnce sync.Once
	closeErr  error
}

// Close ends the client registration and triggers immediate supervisor cleanup.
func (c *NativeClient) Close() error {
	if c == nil {
		return nil
	}
	c.closeOnce.Do(func() {
		if c.conn != nil {
			c.closeErr = c.conn.Close()
		}
	})
	return c.closeErr
}

// Done closes when the registration connection ends, including on supervisor exit.
func (c *NativeClient) Done() <-chan struct{} {
	if c == nil {
		return nil
	}
	return c.done
}

// RegisterNativeClient registers a verified interactive terminal process as a
// non-PTY native client of one pinned local managed run.
func RegisterNativeClient(ctx context.Context, id, runID string) (*NativeClient, error) {
	dir, err := runtimeDir(false)
	if err != nil {
		return nil, err
	}
	c, _, err := connectReply(ctx, dir, request{Op: "native_client", ID: id, RunID: runID})
	if err != nil {
		return nil, err
	}
	nc := &NativeClient{conn: c, done: make(chan struct{})}
	go func() {
		defer close(nc.done)
		defer nc.Close()
		var buf [64]byte
		for {
			if _, err := c.Read(buf[:]); err != nil {
				return
			}
		}
	}()
	return nc, nil
}

// WithTerminalOrigin attaches the calling interactive terminal's logical
// ClientOrigin to ctx so guarded input from a registered native terminal
// client is attributed to the same client record as its visit.
func WithTerminalOrigin(ctx context.Context) context.Context {
	if ClientOriginFrom(ctx).ID != "" {
		return ctx
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return ctx
	}
	if o := terminalOrigin(ctx); o.ID != "" {
		return WithClientOrigin(ctx, o)
	}
	return ctx
}

// AttachTerminal runs a foreground PTY viewer and returns any chosen
// replacement Session instead of execing directly, allowing callers with
// active native UI surfaces to tear down cleanly before exec.
func AttachTerminal(ctx context.Context, id, runID string, pick ViewerPicker) (Info, error) {
	var next Info
	err := attachTerminal(ctx, id, runID, "", pick, &next)
	return next, err
}

// SendReadyAllowError performs the same atomic guarded send as SendReady while
// permitting explicit interactive human recovery when the live feed remained in
// terminal "error" phase after a failed provider turn. Busy ("working", "tool")
// and "waiting" phases remain unconditionally blocked.
func SendReadyAllowError(ctx context.Context, id, runID, text string, expectInputSeq uint64) (uint64, error) {
	if text == "" {
		return 0, errors.New("empty guarded send")
	}
	r, err := callSupervisor(ctx, request{
		Op:                 "send_ready",
		ID:                 id,
		RunID:              runID,
		Data:               []byte(text),
		Enter:              true,
		AllowErrorRecovery: true,
		ExpectInputSeq:     expectInputSeq,
	})
	return r.InputSeq, err
}

// Called with control held. Combines verified physical PTY viewers and
// verified non-PTY native clients without duplicating PIDs across Ctrl+T.
func (s *supervisor) allClients() ([]int, []string) {
	pids, sources := s.display.clients()
	for _, nc := range s.nativeClients {
		if terminalPID(nc.pid) && !slices.Contains(pids, nc.pid) {
			pids = append(pids, nc.pid)
		}
	}
	return pids, sources
}

func (s *supervisor) removeNativeClient(target *nativeClient) {
	for i, nc := range s.nativeClients {
		if nc == target {
			s.nativeClients = append(s.nativeClients[:i], s.nativeClients[i+1:]...)
			return
		}
	}
}

func (s *supervisor) closeNativeClients() {
	for _, nc := range s.nativeClients {
		_ = nc.conn.Close()
	}
}

// Called with control held on observeWith. Allows one initial provisional
// LaunchID -> first verified native ID rebind on the same run, and revokes
// pinned native clients on any post-launch /new switch so ended tabs never
// appear in the new Session's Clients or hijack picker reuse.
func (s *supervisor) reconcileNativeClients(id string) {
	if id == "" || len(s.nativeClients) == 0 {
		return
	}
	kept := s.nativeClients[:0]
	for _, nc := range s.nativeClients {
		if nc.id == id {
			kept = append(kept, nc)
			continue
		}
		if !s.switched && nc.id == s.info.LaunchID {
			nc.id = id
			kept = append(kept, nc)
			continue
		}
		_ = nc.conn.Close()
	}
	clear(s.nativeClients[len(kept):])
	s.nativeClients = kept
}

// Called with control held. Mirrors attach verification, ttyDir marking, and
// registry visit tracking without joining display.viewers or touching PTY size.
func (s *supervisor) registerNativeClient(c *net.UnixConn, peer int, req request, err error) {
	var rep viewerReply
	if err == nil {
		if req.PopupSource != "" {
			err = errStale
		} else if !terminalPID(peer) {
			err = errors.New("unverified terminal viewer")
		} else {
			var marker *os.File
			marker, err = os.CreateTemp(s.ttyDir, strconv.Itoa(peer)+"-")
			if err == nil {
				defer os.Remove(marker.Name())
				err = marker.Close()
			}
		}
	}
	if err != nil {
		s.control.Unlock()
		rep.Error = err.Error()
		_ = writeMessage(c, rep)
		return
	}
	nc := &nativeClient{
		id:    req.ID,
		pid:   peer,
		actor: actor(req.Origin, peer),
		conn:  c,
	}
	s.nativeClients = append(s.nativeClients, nc)
	rep.Info.ID, rep.Info.RunID = req.ID, req.RunID
	if writeMessage(c, rep) != nil {
		s.removeNativeClient(nc)
		s.control.Unlock()
		return
	}
	s.note(nc.actor, "visit", false)
	s.control.Unlock()
	_ = c.SetDeadline(time.Time{})
	var buf [64]byte
	for {
		if _, err := c.Read(buf[:]); err != nil {
			break
		}
	}
	s.control.Lock()
	s.removeNativeClient(nc)
	s.control.Unlock()
}
