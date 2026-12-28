package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
)

const ManagedTerminalMode = "managed"

func (o TerminalOptions) pinned() bool {
	return o.PaneID != "" || o.Location != (mux.Location{})
}

func (o TerminalOptions) checkTarget(p mux.Pane) error {
	if p.Managed {
		return fmt.Errorf("%w: managed viewer is not a native Session terminal", ErrNotFound)
	}
	if o.pinned() && (!o.Location.IsTarget() || !sameTargetLocation(o.Location, p.Location) || o.PaneID == "" || o.PaneID != p.ID && o.PaneID != stripCompositePrefix(p.ID)) {
		return fmt.Errorf("%w: terminal no longer belongs to this Location", ErrNotFound)
	}
	return nil
}

func managedTerminal(info broker.Info, label string, opts TerminalOptions) (TerminalPlan, error) {
	if opts.pinned() || opts.Yolo || strings.TrimSpace(opts.Args) != "" {
		return TerminalPlan{}, fmt.Errorf("%w: attach a managed Session without Location pins or resume options", ErrInvalidInput)
	}
	if opts.Resume || info.ID == "" || info.RunID == "" || opts.RunID != "" && opts.RunID != info.RunID {
		return TerminalPlan{}, fmt.Errorf("%w: managed Session changed; refresh and reopen", ErrNotFound)
	}
	opts.Managed, opts.AttachOnly, opts.RunID, opts.Resume = true, true, info.RunID, false
	return TerminalPlan{Mode: ManagedTerminalMode, Label: label, Harness: info.Harness, SessionID: info.ID, RunID: info.RunID, Options: opts}, nil
}

func managedPeerTerminal(ctx context.Context, cfg config.Config, host, id, runID string, relayConn any, opts TerminalOptions) (TerminalPlan, error) {
	key := host + "/" + id
	plan, err := managedTerminal(broker.Info{ID: key, RunID: runID}, key, opts)
	if err != nil {
		return TerminalPlan{}, err
	}
	plan.Target = host
	if relayConn != nil {
		plan.Mode, plan.peerRelayConn = "relay-pty", relayConn
		return plan, nil
	}
	h, ok := findConfiguredHost(cfg, host)
	if !ok || !validPeerSessionID(id) || !noControlChars(runID) {
		return TerminalPlan{}, fmt.Errorf("%w: invalid peer terminal identity", ErrInvalidInput)
	}
	// Never fall back to `attach` (may resume) or a physical tty viewer
	// (may follow the child into a different conversation).
	cmd, err := remoteAXAction(ctx, h, false, "__ax_terminal", id, runID)
	if err != nil {
		return TerminalPlan{}, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	plan.Mode, plan.peerSSHTarget = "remote-ssh", sshTargetKey(h)
	plan.Bin, plan.Args, plan.Argv = cmd.bin, cmd.args, cmd.argv()
	return plan, nil
}

// A stopped Session has no generation to pin until its owner has resumed it.
// Submit once, then wait for evidence from that same host. Never use a pane
// that happens to appear while the supervisor is starting.
func (s *Service) resumeManagedTerminal(ctx context.Context, plan TerminalPlan) (TerminalPlan, error) {
	req := TerminalStart{SessionID: plan.SessionID, Args: plan.Options.Args, Yolo: plan.Options.Yolo}
	if plan.Mode == ManagedTerminalMode {
		started, err := s.StartTerminal(ctx, req)
		if err != nil {
			return TerminalPlan{}, err
		}
		return managedTerminal(broker.Info{ID: started.SessionID, RunID: started.RunID, Harness: plan.Harness}, plan.Label, TerminalOptions{})
	}
	cfg, _, err := s.configAndMux()
	if err != nil {
		return TerminalPlan{}, err
	}
	r, peer, err := s.resolvePeerRouteInfo(cfg, plan.SessionID, checkPeerControl)
	if err != nil {
		return TerminalPlan{}, err
	}
	if !peer || r.host+"/"+r.id != plan.SessionID || r.relay != (plan.Mode == "relay-pty") {
		return TerminalPlan{}, fmt.Errorf("%w: peer Session changed before resume", ErrNotFound)
	}
	req.SessionID = r.id
	var started TerminalStarted
	if r.relay {
		expected, _ := plan.peerRelayConn.(*peerlink.Conn)
		if r.conn != expected {
			return TerminalPlan{}, fmt.Errorf("%w: relay connection changed before resume", ErrNotFound)
		}
		rctx, cancel := context.WithTimeout(ctx, peerActionTimeout)
		defer cancel()
		if err := expected.Call(rctx, peerlink.MethodStartTerminal, req, &started); err != nil {
			return TerminalPlan{}, mapRelayErr("start managed terminal", r.host, err)
		}
		if !s.relayRefreshNow(ctx, r.host, expected) {
			return TerminalPlan{}, fmt.Errorf("%w: refresh the resumed peer Session before attaching", ErrNotFound)
		}
	} else {
		h, ok := findConfiguredHost(cfg, r.host)
		if !ok || sshTargetKey(h) != plan.peerSSHTarget {
			return TerminalPlan{}, fmt.Errorf("%w: SSH endpoint changed before resume", ErrNotFound)
		}
		started, err = sshStartTerminal(ctx, h, req)
		if err != nil {
			return TerminalPlan{}, err
		}
		if !s.refreshPeer(ctx, h, true) {
			return TerminalPlan{}, fmt.Errorf("%w: refresh the resumed peer Session before attaching", ErrNotFound)
		}
	}
	if started.SessionID != r.id || started.RunID == "" {
		return TerminalPlan{}, ErrRunChanged
	}
	ready, err := s.PlanSessionTerminal(ctx, plan.SessionID, TerminalOptions{RunID: started.RunID})
	if err != nil {
		return TerminalPlan{}, err
	}
	if ready.peerRelayConn != plan.peerRelayConn || ready.peerSSHTarget != plan.peerSSHTarget {
		return TerminalPlan{}, fmt.Errorf("%w: peer changed during resume", ErrNotFound)
	}
	return ready, nil
}

func awaitManagedTerminal(ctx context.Context, id, label string) (TerminalPlan, error) {
	var plan TerminalPlan
	timedOut, err := pollUntil(ctx, 4*time.Second, 100*time.Millisecond, func(context.Context) (bool, error) {
		info, ok := broker.Lookup(id)
		if !ok {
			return false, nil
		}
		var err error
		plan, err = managedTerminal(info, label, TerminalOptions{})
		return true, err
	})
	if timedOut {
		return TerminalPlan{}, fmt.Errorf("Session resumed but its managed terminal was not confirmed: %w", err)
	}
	return plan, err
}

type managedStream interface {
	io.ReadWriteCloser
	Resize(cols, rows uint16) error
}

func (p TerminalPlan) openManaged(ctx context.Context, cols, rows uint16) (managedStream, error) {
	if p.RunID != "" {
		if p.Mode == ManagedTerminalMode && localKey(p.SessionID) == nil {
			return broker.Open(ctx, p.SessionID, p.RunID, cols, rows)
		}
		if p.Mode == "remote-ssh" && p.peerSSHTarget != "" && p.Bin != "" {
			return p.openSSH(ctx, cols, rows)
		}
	}
	return nil, fmt.Errorf("%w: expected a verified managed terminal", ErrInvalidInput)
}

// RunManagedTerminal bridges a single authenticated viewer. Close only the
// broker connection on cancellation, input failure or output backpressure.
func (p TerminalPlan) RunManagedTerminal(ctx context.Context, cols, rows uint16, input *TerminalInputQueue, consumed func(int), ready func() error, output func([]byte) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	client, err := p.openManaged(ctx, cols, rows)
	if err != nil {
		return err
	}
	defer client.Close()
	if err := ready(); err != nil {
		return err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		forwardManagedInput(ctx, cancel, client, input, consumed)
	}()
	defer func() {
		cancel(nil)
		<-done
	}()
	buf := make([]byte, 16<<10)
	for {
		n, err := client.Read(buf)
		if n != 0 {
			if err := output(buf[:n]); err != nil {
				return err
			}
		}
		if err != nil {
			if cause := context.Cause(ctx); cause != nil {
				return cause
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

func forwardManagedInput(ctx context.Context, cancel context.CancelCauseFunc, client managedStream, input *TerminalInputQueue, consumed func(int)) {
	for {
		ev, ok := input.Pop(ctx)
		if !ok {
			if ctx.Err() == nil {
				cancel(nil)
			}
			return
		}
		if ev.Cols != 0 {
			if err := client.Resize(ev.Cols, ev.Rows); err != nil {
				cancel(err)
				return
			}
			continue
		}
		if consumed != nil {
			consumed(len(ev.Data))
		}
		if _, err := client.Write(ev.Data); err != nil {
			cancel(err)
			return
		}
	}
}
