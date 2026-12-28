package service

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
)

var errTernTerminal = fmt.Errorf("%w: Tern does not provide an interactive browser terminal; use the conversation or focus the Location in Tern", ErrInvalidInput)

// TerminalPlan describes an interactive browser attachment. Rex uses its
// existing terminal, without starting a command in a browser-owned PTY.
type TerminalPlan struct {
	Bin             string            `json:"-"`
	Args            []string          `json:"-"`
	Argv            []string          `json:"argv"`
	Env             map[string]string `json:"env,omitempty"`
	UnsetEnv        []string          `json:"unset_env,omitempty"`
	Dir             string            `json:"dir,omitempty"`
	Label           string            `json:"label"`
	Harness         string            `json:"harness,omitempty"`
	Target          string            `json:"target,omitempty"`
	Mode            string            `json:"mode"`
	NeedsTmuxResume bool              `json:"-"`
	SessionID       string            `json:"-"`
	RunID           string            `json:"-"`
	Options         TerminalOptions   `json:"-"`
	location        mux.Location
	paneID          string
	tmuxStream      *PaneStreamConfig
	rexPane         *mux.Pane
	peerSSHTarget   string
	peerRelayConn   any
}

// TerminalOptions controls how a Session is attached into a browser PTY.
type TerminalOptions struct {
	Yolo       bool
	Args       string
	HideStatus bool
	AttachOnly bool
	Resume     bool
	Managed    bool
	RunID      string
	Location   mux.Location
	PaneID     string
}

func (s *Service) peerSessionRuntimeForOwner(host, key, wantOwner string, wantConn any, wantTarget string) (state.Runtime, bool) {
	if s.peers == nil {
		return state.Runtime{}, false
	}
	s.peers.mu.Lock()
	defer s.peers.mu.Unlock()
	peer := s.peers.entries[host]
	if peer == nil {
		return state.Runtime{}, false
	}
	if wantOwner != "" && peer.ownerKind != "" && peer.ownerKind != wantOwner {
		return state.Runtime{}, false
	}
	if wantOwner == "relay" && wantConn != nil && peer.ownerConn != nil && peer.ownerConn != wantConn {
		return state.Runtime{}, false
	}
	if wantOwner == "ssh" && wantTarget != "" && peer.ownerTarget != "" && peer.ownerTarget != wantTarget {
		return state.Runtime{}, false
	}
	if rt, ok := peer.runtimes[key]; ok {
		return rt, true
	}
	_, rawID, _ := strings.Cut(key, "/")
	if pending, ok := peer.pendingLaunches[rawID]; ok && !time.Now().After(pending.expiresAt) {
		return pending.rt, true
	}
	return state.Runtime{}, false
}

func isTernTerminalLocation(loc mux.Location) bool {
	_, native, _ := mux.UnwrapValue(loc.Instance)
	return strings.HasPrefix(loc.Instance, "tern:") || strings.HasPrefix(native, "tern:")
}

func normalizeTerminalOptions(opts TerminalOptions) (TerminalOptions, error) {
	if opts.RunID != "" {
		opts.Managed = true
	}
	if opts.Managed {
		opts.AttachOnly = true
	}
	if opts.Resume && (opts.AttachOnly || opts.pinned()) {
		return TerminalOptions{}, fmt.Errorf("%w: resume cannot be combined with an attachment pin", ErrInvalidInput)
	}
	return opts, nil
}

type peerTerminalOwner struct {
	kind      string
	conn      any
	sshTarget string
}

func (s *Service) resolvePeerTerminalOwner(cfg config.Config, r peerRoute) (peerTerminalOwner, error) {
	if r.relay {
		rp, err := s.requireExpectedRelayConn(r.host, r.conn)
		if err != nil {
			return peerTerminalOwner{}, err
		}
		return peerTerminalOwner{kind: "relay", conn: rp.conn}, nil
	}
	owner := peerTerminalOwner{kind: "ssh"}
	if h, ok := findConfiguredHost(cfg, r.host); ok {
		owner.sshTarget = sshTargetKey(h)
	}
	return owner, nil
}

func (s *Service) inspectPeerTerminalState(host, remoteID string, owner peerTerminalOwner) (managedMissingGen, tern, rex bool) {
	if s.peers == nil {
		return false, false, false
	}
	s.peers.mu.Lock()
	defer s.peers.mu.Unlock()
	peer := s.peers.entries[host]
	if peer == nil || peer.ownerKind != owner.kind || peer.ownerConn != owner.conn || peer.ownerTarget != owner.sshTarget {
		return false, false, false
	}
	// A partial report is not permission to run a legacy `attach`.
	if slices.ContainsFunc(peer.sessions, func(sess session.Session) bool {
		return sess.ID == remoteID && sess.Managed
	}) {
		return true, false, false
	}
	key := host + "/" + remoteID
	for _, loc := range peer.locations {
		if loc.Live && slices.Contains(loc.Agents, key) {
			tern = tern || loc.Mux == "tern"
			rex = rex || loc.Mux == "rex"
		}
	}
	return false, tern, rex
}

func (s *Service) planPeerSessionTerminal(ctx context.Context, cfg config.Config, id string, r peerRoute, opts TerminalOptions) (TerminalPlan, error) {
	owner, err := s.resolvePeerTerminalOwner(cfg, r)
	if err != nil {
		return TerminalPlan{}, err
	}
	key := r.host + "/" + r.id
	rt, known := s.peerSessionRuntimeForOwner(r.host, key, owner.kind, owner.conn, owner.sshTarget)
	if opts.Managed || rt.ManagedRunID != "" {
		if !known || rt.State != state.Live || opts.Managed && key != id {
			return TerminalPlan{}, fmt.Errorf("%w: managed Session is not live", ErrNotFound)
		}
		return managedPeerTerminal(ctx, cfg, r.host, r.id, rt.ManagedRunID, owner.conn, opts)
	}
	if opts.pinned() {
		return TerminalPlan{}, fmt.Errorf("%w: remote terminals cannot use local Location pins", ErrInvalidInput)
	}
	managedMissingGen, tern, rex := s.inspectPeerTerminalState(r.host, r.id, owner)
	if managedMissingGen {
		return TerminalPlan{}, fmt.Errorf("%w: managed peer generation unavailable", ErrNotFound)
	}
	if opts.Resume {
		if !known || rt.State == state.Live || key != id || adopt.IsNativeID(r.id) || adopt.IsNonAgentID(r.id) {
			return TerminalPlan{}, fmt.Errorf("%w: expected a stopped peer Session", ErrInvalidInput)
		}
		if r.relay {
			return TerminalPlan{Mode: "relay-pty", SessionID: key, Options: opts, peerRelayConn: owner.conn}, nil
		}
		return TerminalPlan{Mode: "remote-ssh", SessionID: key, Options: opts, peerSSHTarget: owner.sshTarget, NeedsTmuxResume: true}, nil
	}
	if tern {
		return TerminalPlan{}, errTernTerminal
	}
	if rex && !r.relay {
		return TerminalPlan{}, fmt.Errorf("%w: remote Rex terminals require a live Session over relay, without local Location pins", ErrInvalidInput)
	}
	if rex {
		opts.AttachOnly = true
	}
	if opts.AttachOnly {
		if opts.Yolo || strings.TrimSpace(opts.Args) != "" {
			return TerminalPlan{}, fmt.Errorf("%w: attach-only terminal cannot apply resume options", ErrInvalidInput)
		}
		if !known || rt.State != state.Live {
			return TerminalPlan{}, fmt.Errorf("%w: Session is not live", ErrInvalidInput)
		}
	}
	if r.relay {
		return TerminalPlan{Label: key, Target: r.host, Mode: "relay-pty", SessionID: key, Options: opts, peerRelayConn: owner.conn}, nil
	}
	return peerTerminalPlan(ctx, cfg, r.host, r.id, opts)
}

func (s *Service) planNonAgentTerminal(ctx context.Context, cfg config.Config, m mux.Multiplexer, id string, opts TerminalOptions) (TerminalPlan, error) {
	if opts.Yolo || strings.TrimSpace(opts.Args) != "" {
		return TerminalPlan{}, fmt.Errorf("%w: non-agent pane does not support agent launch options", ErrInvalidInput)
	}
	if m == nil || !m.Active() {
		return TerminalPlan{}, ErrNoMux
	}
	inspector, ok := m.(mux.Inspector)
	if !ok {
		return TerminalPlan{}, fmt.Errorf("%w: Client cannot inspect live panes", ErrInvalidInput)
	}
	inv, invErr := inspector.Inventory()
	if invErr != nil {
		return TerminalPlan{}, invErr
	}
	livePane, pErr := adopt.NonAgentPane(&inv, id, cfg.HarnessNames())
	if pErr != nil {
		return TerminalPlan{}, fmt.Errorf("%w: %v", ErrNotFound, pErr)
	}
	if err := opts.checkTarget(livePane); err != nil {
		return TerminalPlan{}, err
	}
	if rexTerminalLocation(livePane.Location) || opts.rexPins() {
		return planRexTerminal(livePane, id, livePane.Title, adopt.NormalizeProcessName(livePane), opts)
	}
	if isTernTerminalLocation(livePane.Location) {
		return TerminalPlan{}, errTernTerminal
	}
	if isTmuxTargetLocation(livePane.Location) {
		cmd := adopt.NormalizeProcessName(livePane)
		label := cmp.Or(livePane.Title, livePane.Location.DisplayPath(), cmd, id)
		return s.planTmuxViewerForPane(ctx, livePane, id, label, cmd, opts.HideStatus)
	}
	return TerminalPlan{}, fmt.Errorf("%w: interactive browser terminal requires a live tmux pane", ErrInvalidInput)
}

func (s *Service) planLocalAgentTerminal(ctx context.Context, cfg config.Config, m mux.Multiplexer, id string, opts TerminalOptions) (TerminalPlan, error) {
	sess, sessions, resolveErr := s.resolveLocalSession(cfg, id)
	if resolveErr != nil && !errors.Is(resolveErr, ErrNotFound) {
		return TerminalPlan{}, resolveErr
	}
	if resolveErr == nil {
		if id != sess.ID {
			if info, ok := broker.Lookup(sess.ID); ok {
				return managedTerminal(info, cmp.Or(sess.Name, sess.Title, sess.ID), opts)
			}
		}
		if sess.Managed || sess.ManagedRun != nil || sess.ManagedRunID != "" {
			return TerminalPlan{}, fmt.Errorf("%w: managed Session changed; refresh and reopen", ErrNotFound)
		}
		id = sess.ID
	}
	livePane, err := discoverSessionPane(m, sessions, cfg.HarnessNames(), id)
	if err != nil {
		return TerminalPlan{}, err
	}
	if err := opts.checkTarget(livePane); err != nil {
		return TerminalPlan{}, err
	}
	if rexTerminalLocation(livePane.Location) || opts.rexPins() {
		return planRexTerminal(livePane, id, cmp.Or(sess.Name, sess.Title, livePane.AgentName, id), cmp.Or(sess.Harness, livePane.Agent, livePane.Cmd), opts)
	}
	if isTernTerminalLocation(livePane.Location) {
		// A live Tern Session must never fall through to deferred tmux resume.
		return TerminalPlan{}, errTernTerminal
	}
	label := cmp.Or(sess.Name, sess.Title, livePane.AgentName, livePane.Agent, livePane.Cmd, id)
	if livePane.ID != "" && !opts.Yolo && strings.TrimSpace(opts.Args) == "" && isTmuxTargetLocation(livePane.Location) {
		return s.planTmuxViewerForPane(ctx, livePane, id, label, cmp.Or(sess.Harness, livePane.Agent, livePane.Cmd), opts.HideStatus)
	}
	if adopt.IsNativeID(id) && (m == nil || !m.Active()) {
		return TerminalPlan{}, ErrNoMux
	}
	if resolveErr != nil {
		return TerminalPlan{}, resolveErr
	}

	// Check live Herdr attach client (viewer only, never migrates/kills).
	if !opts.Yolo && strings.TrimSpace(opts.Args) == "" {
		if entry, ok := live.Snapshot()[sess.ID]; ok {
			if argv, err := mux.HerdrAttachClient(sess.ID, entry); err == nil && len(argv) > 0 {
				return TerminalPlan{
					Bin:       argv[0],
					Args:      argv[1:],
					Argv:      argv,
					Env:       defaultTermEnv(),
					Label:     label,
					Harness:   sess.Harness,
					Target:    livePane.Location.DisplayPath(),
					Mode:      "herdr-attach",
					SessionID: id,
				}, nil
			}
		}
	}
	return s.planDeferredLocalResume(cfg, m, sess, livePane, label, opts)
}

func (s *Service) planDeferredLocalResume(cfg config.Config, m mux.Multiplexer, sess session.Session, livePane mux.Pane, label string, opts TerminalOptions) (TerminalPlan, error) {
	// Stopped local session with active tmux: defer the detached resume until
	// after WebSocket upgrade succeeds (FinalizeSessionTerminal) so failed or
	// un-upgraded GET requests never cause side effects.
	if opts.AttachOnly {
		return TerminalPlan{}, fmt.Errorf("%w: Session is not live", ErrInvalidInput)
	}
	if opts.Resume && broker.Available() {
		if livePane.ID != "" {
			return TerminalPlan{}, fmt.Errorf("%w: expected a stopped saved Session", ErrInvalidInput)
		}
		return TerminalPlan{Mode: ManagedTerminalMode, SessionID: sess.ID, Harness: sess.Harness, Label: label, Options: opts}, nil
	}
	if m != nil && m.HasWindows() && slices.Contains(mux.ActiveMembers(m, cfg), "tmux") {
		return TerminalPlan{
			Env:             defaultTermEnv(),
			UnsetEnv:        []string{"TMUX", "TMUX_PANE"},
			Label:           label,
			Harness:         sess.Harness,
			Target:          "tmux",
			Mode:            "tmux-viewer",
			NeedsTmuxResume: true,
			SessionID:       sess.ID,
			Options:         opts,
		}, nil
	}

	// Never run a real harness directly inside a browser-owned PTY: closing the
	// browser tab would send SIGHUP/SIGTERM/SIGKILL to live work, violating AX's
	// Layer-3 browser viewport invariant.
	return TerminalPlan{}, fmt.Errorf("%w: interactive browser PTY requires an active persistent Client (tmux or Herdr) so closing the browser never terminates live sessions", ErrInvalidInput)
}

// RequiresLifecycleScope reports whether executing this terminal plan may
// resume or launch a Session rather than strictly attaching to an existing
// live terminal or managed run. Unmanaged remote SSH plans invoke `ax attach`,
// which can resume a stopped Session on the peer even when AttachOnly is set.
func (p TerminalPlan) RequiresLifecycleScope() bool {
	if p.Options.Resume || p.NeedsTmuxResume {
		return true
	}
	if p.Mode == "remote-ssh" && p.RunID == "" {
		return true
	}
	if p.Mode == "relay-pty" && p.RunID == "" && !p.Options.AttachOnly {
		return true
	}
	return false
}

func isRemoteTerminalPlan(p TerminalPlan) bool {
	if p.Mode == "remote-ssh" || p.Mode == "relay-pty" {
		return true
	}
	host, _, isPeer, _ := splitPeerKey(p.SessionID)
	return isPeer && host != ""
}

func checkTerminalRequestCapabilities(ctx context.Context, id string, opts TerminalOptions) error {
	caps, ok := CapabilitiesFromContext(ctx)
	if !ok {
		return nil
	}
	if !caps.Has(ScopeSessionInteract) {
		return fmt.Errorf("%w: opening a terminal requires %s scope", ErrForbidden, ScopeSessionInteract)
	}
	if opts.Resume && !caps.Has(ScopeSessionLifecycle) {
		return fmt.Errorf("%w: resuming a session terminal requires %s scope", ErrForbidden, ScopeSessionLifecycle)
	}
	if host, _, isPeer, _ := splitPeerKey(id); isPeer && host != "" && !caps.Has(ScopeRemoteWrite) {
		return fmt.Errorf("%w: opening a remote terminal requires %s scope", ErrForbidden, ScopeRemoteWrite)
	}
	return nil
}

func checkTerminalPlanCapabilities(ctx context.Context, plan TerminalPlan) error {
	caps, ok := CapabilitiesFromContext(ctx)
	if !ok {
		return nil
	}
	if !caps.Has(ScopeSessionInteract) {
		return fmt.Errorf("%w: opening a terminal requires %s scope", ErrForbidden, ScopeSessionInteract)
	}
	if isRemoteTerminalPlan(plan) && !caps.Has(ScopeRemoteWrite) {
		return fmt.Errorf("%w: opening a remote terminal requires %s scope", ErrForbidden, ScopeRemoteWrite)
	}
	if plan.RequiresLifecycleScope() && !caps.Has(ScopeSessionLifecycle) {
		if plan.Mode == "remote-ssh" && plan.RunID == "" {
			return fmt.Errorf("%w: unmanaged remote SSH terminal attach may resume a stopped session and requires %s scope", ErrForbidden, ScopeSessionLifecycle)
		}
		return fmt.Errorf("%w: opening a launch-capable terminal requires %s scope", ErrForbidden, ScopeSessionLifecycle)
	}
	return nil
}

// PlanSessionTerminal prefers the owning supervisor over any mux viewer.
// An explicit managed request must never fall back to capture or resume.
func (s *Service) PlanSessionTerminal(ctx context.Context, id string, opts TerminalOptions) (TerminalPlan, error) {
	if err := ctx.Err(); err != nil {
		return TerminalPlan{}, err
	}
	id = strings.TrimSpace(id)
	opts, err := normalizeTerminalOptions(opts)
	if err != nil {
		return TerminalPlan{}, err
	}
	if err := checkTerminalRequestCapabilities(ctx, id, opts); err != nil {
		return TerminalPlan{}, err
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return TerminalPlan{}, err
	}
	var plan TerminalPlan
	if r, isPeer, pErr := s.resolvePeerRouteInfo(cfg, id, checkPeerControl); isPeer {
		if pErr != nil {
			return TerminalPlan{}, pErr
		}
		plan, err = s.planPeerSessionTerminal(ctx, cfg, id, r, opts)
	} else if err = localKey(id); err == nil {
		if info, ok := broker.Lookup(id); ok {
			plan, err = managedTerminal(info, id, opts)
		} else if opts.Managed {
			err = fmt.Errorf("%w: managed Session is not live", ErrNotFound)
		} else if opts.Resume && (adopt.IsNativeID(id) || adopt.IsNonAgentID(id)) {
			err = fmt.Errorf("%w: cannot resume a pane handle", ErrInvalidInput)
		} else if adopt.IsNonAgentID(id) {
			plan, err = s.planNonAgentTerminal(ctx, cfg, m, id, opts)
		} else {
			plan, err = s.planLocalAgentTerminal(ctx, cfg, m, id, opts)
		}
	}
	if err != nil {
		return TerminalPlan{}, err
	}
	if err := checkTerminalPlanCapabilities(ctx, plan); err != nil {
		return TerminalPlan{}, err
	}
	return plan, nil
}

// FinalizeSessionTerminal revalidates the owner or performs an explicitly
// requested resume only after the authenticated WebSocket upgrade succeeds.
func (s *Service) FinalizeSessionTerminal(ctx context.Context, plan TerminalPlan) (TerminalPlan, error) {
	if err := checkTerminalPlanCapabilities(ctx, plan); err != nil {
		return TerminalPlan{}, err
	}
	if plan.Options.Resume && (plan.Mode == ManagedTerminalMode || plan.Mode == "remote-ssh" || plan.Mode == "relay-pty") {
		return s.resumeManagedTerminal(ctx, plan)
	}
	if !plan.NeedsTmuxResume {
		if plan.rexPane != nil {
			return s.finalizeRexTerminal(ctx, plan)
		}
		if plan.SessionID != "" {
			ready, err := s.PlanSessionTerminal(ctx, plan.SessionID, plan.Options)
			if err != nil {
				return TerminalPlan{}, err
			}
			if ready.NeedsTmuxResume || ready.Mode != plan.Mode || ready.SessionID != plan.SessionID || ready.RunID != plan.RunID || ready.paneID != plan.paneID || !sameTargetLocation(ready.location, plan.location) || !sameTmuxStream(plan.tmuxStream, ready.tmuxStream) || ready.peerSSHTarget != plan.peerSSHTarget || ready.peerRelayConn != plan.peerRelayConn {
				return TerminalPlan{}, fmt.Errorf("%w: Session pane changed before attach", ErrNotFound)
			}
			return ready, nil
		}
		if !plan.location.IsTarget() {
			return plan, nil
		}
		ready, err := s.PlanLocationTerminalWithOptions(ctx, plan.location, plan.paneID, plan.Options)
		if err == nil && !sameTmuxStream(plan.tmuxStream, ready.tmuxStream) {
			return TerminalPlan{}, fmt.Errorf("%w: tmux Location changed before attach", ErrNotFound)
		}
		ready.Label, ready.Harness = plan.Label, plan.Harness
		return ready, err
	}
	if err := ctx.Err(); err != nil {
		return TerminalPlan{}, err
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return TerminalPlan{}, err
	}
	if plan.Mode == "remote-ssh" {
		r, isPeer, pErr := s.resolvePeerRouteInfo(cfg, plan.SessionID, checkPeerControl)
		if pErr != nil {
			return TerminalPlan{}, pErr
		}
		if !isPeer {
			return TerminalPlan{}, fmt.Errorf("%w: invalid peer Session key", ErrInvalidInput)
		}
		if r.relay {
			return TerminalPlan{}, fmt.Errorf("%w: peer transport changed before attach", ErrNotFound)
		}
		h, ok := findConfiguredHost(cfg, r.host)
		if !ok || (plan.peerSSHTarget != "" && sshTargetKey(h) != plan.peerSSHTarget) {
			return TerminalPlan{}, fmt.Errorf("%w: peer endpoint changed before attach", ErrNotFound)
		}
		if err := peerResume(ctx, cfg, r.host, r.id, ResumeOptions{
			ID:      plan.SessionID,
			Yolo:    plan.Options.Yolo,
			Args:    plan.Options.Args,
			NoFocus: true,
		}); err != nil {
			return TerminalPlan{}, err
		}
		s.invalidatePeer(cfg, r.host)
		return peerTerminalPlan(ctx, cfg, r.host, r.id, TerminalOptions{HideStatus: plan.Options.HideStatus})
	}
	if !slices.Contains(mux.ActiveMembers(m, cfg), "tmux") {
		return TerminalPlan{}, ErrNoMux
	}
	sess, sessions, err := s.resolveLocalSession(cfg, plan.SessionID)
	if err != nil {
		return TerminalPlan{}, err
	}
	// Hold the per-session lock across live check + resume + pane discovery so
	// concurrent browser clients opening the same dormant Session never spawn
	// duplicate harness processes.
	unlock := s.lockSession(sess.ID)
	defer unlock()

	if info, ok := broker.Lookup(sess.ID); ok {
		return managedTerminal(info, plan.Label, plan.Options)
	}
	// A previously stopped Session may have become live in Rex during
	// upgrade. A deferred viewer must not resume it or apply launch options.
	if slices.Contains(mux.ActiveMembers(m, cfg), "rex") {
		p, err := discoverSessionPane(m, sessions, cfg.HarnessNames(), sess.ID)
		if err != nil {
			return TerminalPlan{}, err
		}
		if rexTerminalLocation(p.Location) {
			return TerminalPlan{}, fmt.Errorf("%w: Session is now live in Rex; reopen its terminal", ErrInvalidInput)
		}
	}
	if err := s.resumeWithFileLock(ctx, cfg, m, sess, sessions, ResumeOptions{
		ID:         sess.ID,
		Yolo:       plan.Options.Yolo,
		Args:       plan.Options.Args,
		NoFocus:    true,
		tmuxViewer: true,
	}); err != nil {
		return TerminalPlan{}, err
	}
	if broker.Available() {
		// A freshly tagged tmux pane can appear before the child registers.
		// Never attach that viewer during the startup gap.
		return awaitManagedTerminal(ctx, sess.ID, plan.Label)
	}
	var viewer TerminalPlan
	timedOut, err := pollUntil(ctx, 4*time.Second, 100*time.Millisecond, func(context.Context) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		p, err := discoverSessionPane(m, sessions, cfg.HarnessNames(), sess.ID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return false, err
		}
		if err == nil && p.ID != "" && !p.Managed {
			if rexTerminalLocation(p.Location) {
				return false, fmt.Errorf("%w: Session moved to Rex; reopen its terminal", ErrInvalidInput)
			}
			viewer, err = s.planTmuxViewerForPane(ctx, p, sess.ID, plan.Label, sess.Harness, plan.Options.HideStatus)
			return true, err
		}
		return false, nil
	})
	if timedOut {
		if ctx.Err() != nil {
			return TerminalPlan{}, ctx.Err()
		}
		return TerminalPlan{}, fmt.Errorf("session resumed in tmux, but its pane did not appear within 4s; refresh sessions to attach")
	}
	return viewer, err
}

// CheckViewer revalidates an open native viewer. An unchanged pane ID
// does not imply the foreground process is still an unmanaged terminal.
func (s *Service) CheckViewer(ctx context.Context, plan *TerminalPlan) error {
	if plan.Mode != "tmux-viewer" {
		return nil
	}
	if !plan.location.IsTarget() || plan.tmuxStream == nil {
		return ErrNotFound
	}
	return plan.tmuxStream.Check(ctx)
}

// PlanLocationTerminal builds a viewer plan for a live Target.
func (s *Service) PlanLocationTerminal(ctx context.Context, loc mux.Location) (TerminalPlan, error) {
	return s.PlanLocationTerminalWithOptions(ctx, loc, "", TerminalOptions{})
}

// PlanLocationTerminalWithOptions verifies the selected Target and pane.
func (s *Service) PlanLocationTerminalWithOptions(ctx context.Context, loc mux.Location, paneID string, opts TerminalOptions) (TerminalPlan, error) {
	if opts.Managed || opts.RunID != "" {
		return TerminalPlan{}, fmt.Errorf("%w: managed terminals require a Session ID", ErrInvalidInput)
	}
	if rexTerminalLocation(loc) || strings.HasPrefix(stripCompositePrefix(paneID), "block:") {
		return s.planRexLocation(ctx, loc, paneID, opts)
	}
	// A tmux viewer can switch panes, even when initially pinned to a shell.
	target, err := s.verifiedTmuxTarget(ctx, loc, paneID, tmuxWholeWindow)
	if err != nil {
		return TerminalPlan{}, err
	}
	args := buildTmuxViewerArgs(target.Socket, target.SessionID, target.WindowID, target.PaneID, opts.HideStatus)
	argv := append([]string{target.TmuxBin}, args...)
	return TerminalPlan{
		location:   loc,
		paneID:     target.PaneID,
		tmuxStream: &target,
		Options:    opts,
		Bin:        target.TmuxBin,
		Args:       args,
		Argv:       argv,
		Env:        defaultTermEnv(),
		UnsetEnv:   []string{"TMUX", "TMUX_PANE"},
		Label:      loc.DisplayPath(),
		Target:     loc.DisplayPath(),
		Mode:       "tmux-viewer",
	}, nil
}

func discoverSessionPane(m mux.Multiplexer, sessions []session.Session, names map[string]bool, id string) (mux.Pane, error) {
	_, _, inv, err := adopt.Discover(m, sessions, names)
	if err != nil || inv == nil {
		return mux.Pane{}, err
	}
	return sessionPaneFromInventory(inv, sessions, id)
}

func sessionPaneFromInventory(inv *mux.Inventory, sessions []session.Session, id string) (mux.Pane, error) {
	// A stale launch tag can coexist with a verified owner in another
	// Target after /new. Prefer the current report, never the tag.
	if p, ok := mux.OMPPane(inv.Panes, id); ok {
		return p, nil
	}
	if live.IsOMPLaunch(id) {
		return mux.Pane{}, nil
	}
	for _, sess := range sessions {
		if sess.ID == id && cmp.Or(sess.Format, sess.Harness) == "omp" {
			return mux.Pane{}, nil
		}
		if sess.ID != id || cmp.Or(sess.Format, sess.Harness) != "pi" {
			continue
		}
		var candidate, owner string
		ambiguous := false
		for _, p := range inv.Panes {
			if p.Dead || (p.Tag != id && p.SessionID != id) {
				continue
			}
			if candidate != "" && candidate != p.Target() {
				ambiguous = true
			}
			candidate = p.Target()
			if _, active := live.PiRoute(p.PID); active == id {
				if owner != "" && owner != p.Target() {
					return mux.Pane{}, fmt.Errorf("%w: multiple Pi terminals report this session", ErrAmbiguousID)
				}
				owner = p.Target()
			}
		}
		if ambiguous {
			for _, p := range inv.Panes {
				if owner != "" && p.Target() == owner && p.SessionID == id {
					return p, nil
				}
			}
			return mux.Pane{}, fmt.Errorf("%w: multiple Pi terminals claim this session and none reports it as active", ErrAmbiguousID)
		}
		break
	}
	if p, ok := inv.LiveSessions[id]; ok {
		return p, nil
	}
	for _, p := range inv.Panes {
		if p.Tag == id && p.SessionID != id {
			return mux.Pane{}, fmt.Errorf("%w: pane no longer belongs to Session %q", ErrNotFound, id)
		}
	}
	for _, p := range inv.Panes {
		if p.SessionID == id && !p.Shell() {
			return p, nil
		}
	}
	return mux.Pane{}, nil
}

func findLaunchedPane(inv *mux.Inventory, id string) (mux.Pane, bool) {
	for _, p := range inv.Panes {
		if id != "" && p.Location.IsTarget() && cmp.Or(p.SessionID, p.Tag) == id && !p.Shell() {
			return p, true
		}
	}
	return mux.Pane{}, false
}

func findLaunchedShellPane(inv *mux.Inventory, before map[string]bool, placedLoc mux.Location) (mux.Pane, bool) {
	for _, p := range inv.Panes {
		if !p.Location.IsTarget() || before[p.ID] {
			continue
		}
		if placedLoc.IsTarget() && p.Location.Key() != placedLoc.Key() {
			continue
		}
		if p.SessionID == "" && p.Tag == "" {
			return p, true
		}
	}
	return mux.Pane{}, false
}

func (s *Service) planTmuxViewerForPane(ctx context.Context, p mux.Pane, id, label, harnessName string, hideStatus bool) (TerminalPlan, error) {
	if p.ID == "" {
		return TerminalPlan{}, fmt.Errorf("%w: missing tmux pane ID", ErrInvalidInput)
	}
	plan, err := s.PlanLocationTerminalWithOptions(ctx, p.Location, p.ID, TerminalOptions{HideStatus: hideStatus})
	if err != nil {
		return TerminalPlan{}, err
	}
	plan.SessionID, plan.Label, plan.Harness = id, label, harnessName
	return plan, nil
}

func buildTmuxViewerArgs(socket, sessionID, windowID, paneID string, hideStatus bool) []string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	viewerName := "ax-web-" + hex.EncodeToString(b[:])
	// set-option takes a pane target. Without the colon tmux treats the
	// leading '=' as part of a name and aborts before selecting the Target.
	viewer := "=" + viewerName + ":"

	var args []string
	if socket != "" {
		args = append(args, "-S", socket)
	}
	args = append(args,
		// Link only the verified window, never all sibling Targets.
		"new-session", "-d", "-s", viewerName, "exec sleep 60",
		";", "set-option", "-t", viewer, "@ax_viewer", "1",
		";", "set-option", "-t", viewer, "detach-on-destroy", "on",
		";", "link-window", "-k", "-s", sessionID+":"+windowID, "-t", viewer+"^",
		";", "set-option", "-t", viewer, "destroy-unattached", "on",
		// Only the private browser viewer receives wheel reports. Do not
		// change the user's original session or global mouse setting.
		";", "set-option", "-t", viewer, "mouse", "on",
	)
	if hideStatus {
		args = append(args, ";", "set-option", "-t", viewer, "status", "off")
	}
	if paneID != "" {
		args = append(args, ";", "select-pane", "-t", viewer+windowID+"."+paneID)
	}
	return append(args, ";", "attach-session", "-E", "-t", "="+viewerName)
}

func buildTmuxViewerArgv(tmuxBin, socket, sessionID, windowID, paneID string, hideStatus bool) []string {
	return append([]string{tmuxBin}, buildTmuxViewerArgs(socket, sessionID, windowID, paneID, hideStatus)...)
}

func isAllASCIIUint(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isCanonicalTmuxSessionID(s string) bool {
	return len(s) >= 2 && s[0] == '$' && isAllASCIIUint(s[1:])
}

func isCanonicalTmuxWindowID(s string) bool {
	return len(s) >= 2 && s[0] == '@' && isAllASCIIUint(s[1:])
}

func isCanonicalTmuxPaneID(s string) bool {
	return len(s) >= 2 && s[0] == '%' && isAllASCIIUint(s[1:])
}

func stripCompositePrefix(v string) string {
	if _, rest, ok := strings.Cut(v, "::"); ok {
		return rest
	}
	return v
}

func defaultTermEnv() map[string]string {
	return map[string]string{
		"TERM":      "xterm-256color",
		"COLORTERM": "truecolor",
	}
}
