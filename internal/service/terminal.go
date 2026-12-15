package service

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

// TerminalPlan describes the command and environment to run inside a server-side
// PTY for an interactive browser terminal session.
type TerminalPlan struct {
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
}

// TerminalOptions controls how a Session is attached into a browser PTY.
type TerminalOptions struct {
	Yolo       bool
	Args       string
	HideStatus bool
}

// PlanSessionTerminal builds an interactive PTY attachment plan for session id.
//   - Live tmux panes attach via a temporary grouped tmux viewer session
//     (destroy-unattached on) so detaching never harms the agent and switching
//     in the browser does not hijack desktop tmux focus.
//   - Live Herdr panes attach via `hc attach`.
//   - Stopped local sessions resume into active tmux first (when available) so
//     persistence stays in Layer 2, then attach via grouped tmux viewer.
func (s *Service) PlanSessionTerminal(ctx context.Context, id string, opts TerminalOptions) (TerminalPlan, error) {
	if err := ctx.Err(); err != nil {
		return TerminalPlan{}, err
	}
	id = strings.TrimSpace(id)
	if err := localKey(id); err != nil {
		return TerminalPlan{}, err
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return TerminalPlan{}, err
	}

	// Fast path: check live mux panes first — handles native-only panes, newly
	// launched sessions whose harness hasn't written a transcript yet (e.g. Codex
	// blocked on its startup update popup), and panes tagged with @ax_session.
	if m != nil && m.Active() && !opts.Yolo && strings.TrimSpace(opts.Args) == "" {
		if p, ok := findLivePaneByTagOrNative(m, cfg.HarnessNames(), id); ok {
			if isTmuxTargetLocation(p.Location) {
				return s.planTmuxViewerForPane(ctx, p, cmp.Or(p.AgentName, p.Agent, p.Cmd, id), cmp.Or(p.Agent, p.Cmd), opts.HideStatus)
			}
		}
	}
	if adopt.IsNativeID(id) {
		if m == nil || !m.Active() {
			return TerminalPlan{}, ErrNoMux
		}
		return TerminalPlan{}, fmt.Errorf("%w: live pane %q cannot be attached in browser", ErrNotFound, id)
	}

	sess, sessions, err := s.resolveLocalSession(cfg, id)
	if err != nil {
		return TerminalPlan{}, err
	}
	label := cmp.Or(sess.Name, sess.Title, sess.ID)
	key := session.Key(sess)

	// 1. Check live pane in active mux (including raw @ax_session / SessionID tag
	// matches so startup popups like Codex's update prompt still attach cleanly).
	var livePane mux.Pane
	var hasLivePane bool
	if m != nil && m.Active() {
		_, _, inv, invErr := adopt.Discover(m, sessions, cfg.HarnessNames())
		if invErr == nil && inv != nil {
			livePane, hasLivePane = findPaneInInventory(inv, sess.ID, key)
		}
	}
	if hasLivePane && !opts.Yolo && strings.TrimSpace(opts.Args) == "" && isTmuxTargetLocation(livePane.Location) {
		return s.planTmuxViewerForPane(ctx, livePane, label, sess.Harness, opts.HideStatus)
	}

	// 2. Check live Herdr attach client (viewer only, never migrates/kills).
	if !opts.Yolo && strings.TrimSpace(opts.Args) == "" {
		if entry, ok := live.Snapshot()[sess.ID]; ok {
			if argv, err := mux.HerdrAttachClient(sess.ID, entry); err == nil && len(argv) > 0 {
				return TerminalPlan{
					Argv:    argv,
					Env:     defaultTermEnv(),
					Label:   label,
					Harness: sess.Harness,
					Target:  livePane.Location.DisplayPath(),
					Mode:    "herdr-attach",
				}, nil
			}
		}
	}

	// 3. Stopped local session with active tmux: defer the detached resume until
	// after WebSocket upgrade succeeds (FinalizeSessionTerminal) so failed or
	// un-upgraded GET requests never cause side effects.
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

	key := session.Key(sess)
	if !plan.Options.Yolo && strings.TrimSpace(plan.Options.Args) == "" {
		if _, _, inv, invErr := adopt.Discover(m, sessions, cfg.HarnessNames()); invErr == nil && inv != nil {
			if p, ok := findPaneInInventory(inv, sess.ID, key); ok {
				return s.planTmuxViewerForPane(ctx, p, plan.Label, sess.Harness, plan.Options.HideStatus)
			}
		}
	}
	if err := s.resumeUnlocked(ctx, cfg, m, sess, sessions, ResumeOptions{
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
		_, _, inv, invErr := adopt.Discover(m, sessions, cfg.HarnessNames())
		if invErr == nil && inv != nil {
			if p, ok := findPaneInInventory(inv, sess.ID, key); ok {
				return s.planTmuxViewerForPane(ctx, p, plan.Label, sess.Harness, plan.Options.HideStatus)
			}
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
	target, err := s.verifiedTmuxTarget(ctx, loc, paneID)
	if err != nil {
		return TerminalPlan{}, err
	}
	argv := buildTmuxViewerArgv(target.TmuxBin, target.Socket, target.SessionID, target.WindowID, target.PaneID, opts.HideStatus)
	return TerminalPlan{
		location: loc,
		paneID:   target.PaneID,
		Options:  opts,
		Argv:     argv,
		Env:      defaultTermEnv(),
		UnsetEnv: []string{"TMUX", "TMUX_PANE"},
		Label:    loc.DisplayPath(),
		Target:   loc.DisplayPath(),
		Mode:     "tmux-viewer",
	}, nil
}

func findLivePaneByTagOrNative(m mux.Multiplexer, names map[string]bool, id string) (mux.Pane, bool) {
	if m == nil || !m.Active() || id == "" {
		return mux.Pane{}, false
	}
	if adopt.IsNativeID(id) {
		_, _, inv, err := adopt.Discover(m, nil, names)
		if err == nil && inv != nil {
			if p, ok := inv.LiveSessions[id]; ok {
				return p, true
			}
		}
		return mux.Pane{}, false
	}
	inspector, ok := m.(mux.Inspector)
	if !ok {
		return mux.Pane{}, false
	}
	inv, err := inspector.Inventory()
	if err != nil {
		return mux.Pane{}, false
	}
	return findPaneInInventory(&inv, id, id)
}

func findPaneInInventory(inv *mux.Inventory, id, key string) (mux.Pane, bool) {
	if inv == nil {
		return mux.Pane{}, false
	}
	if key != "" {
		if p, ok := inv.LiveSessions[key]; ok {
			return p, true
		}
	}
	if id != "" {
		if p, ok := inv.LiveSessions[id]; ok {
			return p, true
		}
	}
	// Only match explicitly AX-tagged or Session-bound agent panes, never raw
	// terminal pane IDs (e.g. %5) belonging to unrelated shells.
	for _, p := range inv.Panes {
		if p.Location.SessionID == "" || p.Location.WindowID == "" {
			continue
		}
		if (id != "" && (p.Tag == id || p.SessionID == id)) ||
			(key != "" && (p.Tag == key || p.SessionID == key)) {
			return p, true
		}
	}
	return mux.Pane{}, false
}

func (s *Service) planTmuxViewerForPane(ctx context.Context, p mux.Pane, label, harnessName string, hideStatus bool) (TerminalPlan, error) {
	if p.ID == "" {
		return TerminalPlan{}, fmt.Errorf("%w: missing tmux pane ID", ErrInvalidInput)
	}
	plan, err := s.PlanLocationTerminalWithOptions(ctx, p.Location, p.ID, TerminalOptions{HideStatus: hideStatus})
	if err != nil {
		return TerminalPlan{}, err
	}
	plan.Label, plan.Harness = label, harnessName
	return plan, nil
}

func buildTmuxViewerArgv(tmuxBin, socket, sessionID, windowID, paneID string, hideStatus bool) []string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	viewerName := "ax-web-" + hex.EncodeToString(b[:])

	argv := []string{tmuxBin}
	if socket != "" {
		argv = append(argv, "-S", socket)
	}
	argv = append(argv,
		"new-session", "-t", sessionID, "-s", viewerName,
		";", "set-option", "destroy-unattached", "on",
		";", "set-option", "@ax_viewer", "1",
	)
	if hideStatus {
		argv = append(argv, ";", "set-option", "status", "off")
	}
	argv = append(argv, ";", "select-window", "-t", windowID)
	if paneID != "" {
		argv = append(argv, ";", "select-pane", "-t", paneID)
	}
	return argv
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

func (s *Service) resolveTmuxSocket(m mux.Multiplexer, loc mux.Location) (string, error) {
	inspector, ok := m.(mux.Inspector)
	if !ok || !m.Active() {
		return "", fmt.Errorf("%w: no active tmux inventory", ErrInvalidInput)
	}
	inv, err := inspector.Inventory()
	if err != nil {
		return "", fmt.Errorf("verify tmux inventory: %w", err)
	}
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
