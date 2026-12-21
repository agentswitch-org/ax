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
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
)

var errTernTerminal = fmt.Errorf("%w: Tern does not provide an interactive browser terminal; use the conversation or focus the Target in Tern", ErrInvalidInput)

// TerminalPlan describes the command and environment to run inside a server-side
// PTY for an interactive browser terminal session.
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
	Mode            string            `json:"mode"` // "tmux-viewer", "herdr-attach", "ax-attach"
	NeedsTmuxResume bool              `json:"-"`
	SessionID       string            `json:"-"`
	Options         TerminalOptions   `json:"-"`
	location        mux.Location
	paneID          string
	peerSSHTarget   string
	peerRelayConn   any
}

// TerminalOptions controls how a Session is attached into a browser PTY.
type TerminalOptions struct {
	Yolo       bool
	Args       string
	HideStatus bool
	AttachOnly bool
}

// PlanSessionTerminal builds an interactive PTY attachment plan for session id.
//   - Live tmux panes attach via a temporary grouped tmux viewer session
//     (destroy-unattached on) so detaching never harms the agent and switching
//     in the browser does not hijack desktop tmux focus.
//   - Live Herdr panes attach via `hc attach`.
//   - Stopped local sessions resume into active tmux first (when available) so
//     persistence stays in Layer 2, then attach via grouped tmux viewer.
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

func (s *Service) PlanSessionTerminal(ctx context.Context, id string, opts TerminalOptions) (TerminalPlan, error) {
	if err := ctx.Err(); err != nil {
		return TerminalPlan{}, err
	}
	id = strings.TrimSpace(id)
	cfg, m, err := s.configAndMux()
	if err != nil {
		return TerminalPlan{}, err
	}
	if host, remoteID, isPeer, useRelay, relayConn, pErr := s.resolvePeerKey(cfg, id); isPeer {
		if pErr != nil {
			return TerminalPlan{}, pErr
		}
		wantOwner := "ssh"
		var (
			rp         *relayPeer
			wantConn   any
			wantTarget string
		)
		if useRelay {
			wantOwner = "relay"
			rp, err = s.requireExpectedRelayConn(host, relayConn)
			if err != nil {
				return TerminalPlan{}, err
			}
			wantConn = rp.conn
		} else if h, ok := findConfiguredHost(cfg, host); ok {
			wantTarget = sshTargetKey(h)
		}
		s.peers.mu.Lock()
		peer := s.peers.entries[host]
		tern := peer != nil && peer.ownerKind == wantOwner && peer.ownerConn == wantConn && peer.ownerTarget == wantTarget &&
			slices.ContainsFunc(peer.locations, func(loc LocationView) bool {
				return loc.Live && loc.Mux == "tern" && slices.Contains(loc.Agents, host+"/"+remoteID)
			})
		s.peers.mu.Unlock()
		if tern {
			return TerminalPlan{}, errTernTerminal
		}
		if opts.AttachOnly {
			if opts.Yolo || strings.TrimSpace(opts.Args) != "" {
				return TerminalPlan{}, fmt.Errorf("%w: attach-only terminal cannot apply resume options", ErrInvalidInput)
			}
			sess, _, err := s.resolveSessionForOwner(cfg, host+"/"+remoteID, wantOwner, relayConn)
			if err != nil {
				return TerminalPlan{}, err
			}
			if rt, ok := s.peerSessionRuntimeForOwner(host, session.Key(sess), wantOwner, wantConn, wantTarget); !ok || rt.State != state.Live {
				return TerminalPlan{}, fmt.Errorf("%w: Session is not live", ErrInvalidInput)
			}
		}
		if useRelay {
			key := host + "/" + remoteID
			return TerminalPlan{
				Label:         key,
				Target:        host,
				Mode:          "relay-pty",
				SessionID:     key,
				Options:       opts,
				peerRelayConn: rp.conn,
			}, nil
		}
		return peerTerminalPlan(cfg, host, remoteID, opts)
	}
	if err := localKey(id); err != nil {
		return TerminalPlan{}, err
	}
	if adopt.IsNonAgentID(id) {
		if opts.Yolo || strings.TrimSpace(opts.Args) != "" {
			return TerminalPlan{}, fmt.Errorf("%w: non-agent pane does not support agent launch options", ErrInvalidInput)
		}
		if m == nil || !m.Active() {
			return TerminalPlan{}, ErrNoMux
		}
		inspector, ok := m.(mux.Inspector)
		if !ok {
			return TerminalPlan{}, fmt.Errorf("%w: multiplexer cannot inspect live panes", ErrInvalidInput)
		}
		inv, invErr := inspector.Inventory()
		if invErr != nil {
			return TerminalPlan{}, invErr
		}
		livePane, pErr := adopt.NonAgentPane(&inv, id, cfg.HarnessNames())
		if pErr != nil {
			return TerminalPlan{}, fmt.Errorf("%w: %v", ErrNotFound, pErr)
		}
		_, nativeInst, _ := mux.UnwrapValue(livePane.Location.Instance)
		if strings.HasPrefix(livePane.Location.Instance, "tern:") || strings.HasPrefix(nativeInst, "tern:") {
			return TerminalPlan{}, errTernTerminal
		}
		if isTmuxTargetLocation(livePane.Location) {
			cmd := adopt.NormalizeProcessName(livePane)
			label := cmp.Or(livePane.Title, livePane.Location.DisplayPath(), cmd, id)
			return s.planTmuxViewerForPane(ctx, livePane, id, label, cmd, opts.HideStatus)
		}
		return TerminalPlan{}, fmt.Errorf("%w: interactive browser terminal requires a live tmux pane", ErrInvalidInput)
	}

	sess, sessions, resolveErr := s.resolveLocalSession(cfg, id)
	if resolveErr != nil && !errors.Is(resolveErr, ErrNotFound) {
		return TerminalPlan{}, resolveErr
	}
	if resolveErr == nil {
		id = sess.ID
	}
	livePane, err := discoverSessionPane(m, sessions, cfg.HarnessNames(), id)
	if err != nil {
		return TerminalPlan{}, err
	}
	if strings.HasPrefix(livePane.Location.Instance, "tern:") {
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

	// 2. Check live Herdr attach client (viewer only, never migrates/kills).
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

	// 3. Stopped local session with active tmux: defer the detached resume until
	// after WebSocket upgrade succeeds (FinalizeSessionTerminal) so failed or
	// un-upgraded GET requests never cause side effects.
	if opts.AttachOnly {
		return TerminalPlan{}, fmt.Errorf("%w: Session is not live", ErrInvalidInput)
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
	return TerminalPlan{}, fmt.Errorf("%w: interactive browser PTY requires an active persistent multiplexer (tmux or Herdr) so closing the browser never terminates live sessions", ErrInvalidInput)
}

// FinalizeSessionTerminal executes deferred tmux resume for a TerminalPlan
// returned with NeedsTmuxResume=true, called only after WebSocket upgrade succeeds.
func (s *Service) FinalizeSessionTerminal(ctx context.Context, plan TerminalPlan) (TerminalPlan, error) {
	if !plan.NeedsTmuxResume {
		if plan.SessionID != "" {
			ready, err := s.PlanSessionTerminal(ctx, plan.SessionID, plan.Options)
			if err != nil {
				return TerminalPlan{}, err
			}
			if ready.NeedsTmuxResume || ready.Mode != plan.Mode || ready.paneID != plan.paneID || !sameTargetLocation(ready.location, plan.location) || ready.peerSSHTarget != plan.peerSSHTarget || ready.peerRelayConn != plan.peerRelayConn {
				return TerminalPlan{}, fmt.Errorf("%w: Session pane changed before attach", ErrNotFound)
			}
			return ready, nil
		}
		if !plan.location.IsTarget() {
			return plan, nil
		}
		ready, err := s.PlanLocationTerminalWithOptions(ctx, plan.location, plan.paneID, plan.Options)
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
		host, remoteID, isPeer, useRelay, _, pErr := s.resolvePeerKey(cfg, plan.SessionID)
		if pErr != nil {
			return TerminalPlan{}, pErr
		}
		if !isPeer {
			return TerminalPlan{}, fmt.Errorf("%w: invalid peer Session key", ErrInvalidInput)
		}
		if useRelay {
			return TerminalPlan{}, fmt.Errorf("%w: peer transport changed before attach", ErrNotFound)
		}
		h, ok := findConfiguredHost(cfg, host)
		if !ok || (plan.peerSSHTarget != "" && sshTargetKey(h) != plan.peerSSHTarget) {
			return TerminalPlan{}, fmt.Errorf("%w: peer endpoint changed before attach", ErrNotFound)
		}
		if err := peerResume(ctx, cfg, host, remoteID, ResumeOptions{
			ID:      plan.SessionID,
			Yolo:    plan.Options.Yolo,
			Args:    plan.Options.Args,
			NoFocus: true,
		}); err != nil {
			return TerminalPlan{}, err
		}
		s.invalidatePeer(cfg, host)
		return peerTerminalPlan(cfg, host, remoteID, TerminalOptions{HideStatus: plan.Options.HideStatus})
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

	if err := s.resumeWithFileLock(ctx, cfg, m, sess, sessions, ResumeOptions{
		ID:         sess.ID,
		Yolo:       plan.Options.Yolo,
		Args:       plan.Options.Args,
		NoFocus:    true,
		tmuxViewer: true,
	}); err != nil {
		return TerminalPlan{}, err
	}
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return TerminalPlan{}, err
		}
		p, err := discoverSessionPane(m, sessions, cfg.HarnessNames(), sess.ID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return TerminalPlan{}, err
		}
		if err == nil && p.ID != "" {
			return s.planTmuxViewerForPane(ctx, p, sess.ID, plan.Label, sess.Harness, plan.Options.HideStatus)
		}
		select {
		case <-ctx.Done():
			return TerminalPlan{}, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return TerminalPlan{}, fmt.Errorf("session resumed in tmux, but its pane did not appear within 4s; refresh sessions to attach")
}

// PlanLocationTerminal builds a grouped tmux viewer PTY plan for a live tmux
// Location (e.g., pressing Enter on a shell-only Target in Locations).
func (s *Service) PlanLocationTerminal(ctx context.Context, loc mux.Location) (TerminalPlan, error) {
	return s.PlanLocationTerminalWithOptions(ctx, loc, "", TerminalOptions{})
}

// PlanLocationTerminalWithOptions builds a grouped tmux viewer PTY plan for a
// live tmux Location and optional specific pane ID.
func (s *Service) PlanLocationTerminalWithOptions(ctx context.Context, loc mux.Location, paneID string, opts TerminalOptions) (TerminalPlan, error) {
	target, err := s.verifiedTmuxTarget(ctx, loc, paneID, false)
	if err != nil {
		return TerminalPlan{}, err
	}
	args := buildTmuxViewerArgs(target.Socket, target.SessionID, target.WindowID, target.PaneID, opts.HideStatus)
	argv := append([]string{target.TmuxBin}, args...)
	return TerminalPlan{
		location: loc,
		paneID:   target.PaneID,
		Options:  opts,
		Bin:      target.TmuxBin,
		Args:     args,
		Argv:     argv,
		Env:      defaultTermEnv(),
		UnsetEnv: []string{"TMUX", "TMUX_PANE"},
		Label:    loc.DisplayPath(),
		Target:   loc.DisplayPath(),
		Mode:     "tmux-viewer",
	}, nil
}

func discoverSessionPane(m mux.Multiplexer, sessions []session.Session, names map[string]bool, id string) (mux.Pane, error) {
	_, _, inv, err := adopt.Discover(m, sessions, names)
	if err != nil || inv == nil {
		return mux.Pane{}, err
	}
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
		"new-session", "-t", sessionID, "-s", viewerName,
		";", "set-option", "destroy-unattached", "on",
		";", "set-option", "@ax_viewer", "1",
		// Only the private browser viewer receives wheel reports. Do not
		// change the user's original session or global mouse setting.
		";", "set-option", "-t", viewer, "mouse", "on",
	)
	if hideStatus {
		args = append(args, ";", "set-option", "status", "off")
	}
	args = append(args, ";", "select-window", "-t", viewer+windowID)
	if paneID != "" {
		args = append(args, ";", "select-pane", "-t", viewer+windowID+"."+paneID)
	}
	return args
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

func (s *Service) resolveTmuxSocket(m mux.Multiplexer, loc mux.Location, allowCache bool) (string, error) {
	inspector, ok := m.(mux.Inspector)
	if !ok || !m.Active() {
		return "", fmt.Errorf("%w: no active tmux inventory", ErrInvalidInput)
	}
	if allowCache {
		s.targetCacheMu.Lock()
		if s.targetInvMux == m && time.Since(s.targetInvAt) < 2*time.Second {
			if socket, hit := s.targetInv.TmuxSocket(loc); hit {
				s.targetCacheMu.Unlock()
				return socket, nil
			}
		}
		s.targetCacheMu.Unlock()
	}

	inv, err := inspector.Inventory()
	if err != nil {
		return "", fmt.Errorf("verify tmux inventory: %w", err)
	}
	s.targetCacheMu.Lock()
	s.targetInv = inv
	s.targetInvMux = m
	s.targetInvAt = time.Now()
	s.targetCacheMu.Unlock()

	socket, ok := inv.TmuxSocket(loc)
	if !ok {
		return "", fmt.Errorf("%w: Target does not belong to the live tmux instance", ErrInvalidInput)
	}
	return socket, nil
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
