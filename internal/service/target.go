package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
	"github.com/google/uuid"
)

// TargetLocation is the stable snake_case JSON representation of a mux.Location
// for HTTP/WebSocket APIs (leaving mux.Location's on-disk JSON untouched).
type TargetLocation struct {
	Instance    string `json:"instance,omitempty"`
	SessionID   string `json:"session_id,omitempty"`
	Session     string `json:"session,omitempty"`
	WindowID    string `json:"window_id,omitempty"`
	Window      string `json:"window,omitempty"`
	DisplayPath string `json:"display_path,omitempty"`
}

// ToMux converts a TargetLocation back into a mux.Location.
func (l TargetLocation) ToMux() mux.Location {
	return mux.Location{
		Instance:  l.Instance,
		SessionID: l.SessionID,
		Session:   l.Session,
		WindowID:  l.WindowID,
		Window:    l.Window,
	}
}

func toTargetLocation(loc mux.Location) TargetLocation {
	return TargetLocation{
		Instance:    loc.Instance,
		SessionID:   loc.SessionID,
		Session:     loc.Session,
		WindowID:    loc.WindowID,
		Window:      loc.Window,
		DisplayPath: loc.DisplayPath(),
	}
}

// TargetPane represents a single live (or dormant single-pane) tile inside a
// Mux Target Location canvas.
type TargetPane struct {
	PaneID    string       `json:"pane_id"`
	Left      int          `json:"left"`
	Top       int          `json:"top"`
	Width     int          `json:"width"`
	Height    int          `json:"height"`
	Active    bool         `json:"active"`
	Cmd       string       `json:"cmd,omitempty"`
	Cwd       string       `json:"cwd,omitempty"`
	Title     string       `json:"title,omitempty"`
	Kind      string       `json:"kind"` // "agent" | "shell"
	SessionID string       `json:"session_id,omitempty"`
	Harness   string       `json:"harness,omitempty"`
	Session   *SessionView `json:"session,omitempty"`
}

// TargetSibling describes another live Target Location in the same Parent.
type TargetSibling struct {
	Location TargetLocation `json:"location"`
	Label    string         `json:"label"`
	Active   bool           `json:"active"`
	Agents   int            `json:"agents"`
}

// TargetLayout captures the spatial pane tree of a Mux Target Location so AX
// Web renders real splits, pane surfaces, and universal mux controls in sync
// with the underlying multiplexer.
type TargetLayout struct {
	Location     TargetLocation  `json:"location"`
	Label        string          `json:"label"`
	Mux          string          `json:"mux"`
	Relay        bool            `json:"relay,omitempty"`
	Live         bool            `json:"live"`
	Controllable bool            `json:"controllable"`
	Closed       bool            `json:"closed,omitempty"`
	WindowWidth  int             `json:"window_width"`
	WindowHeight int             `json:"window_height"`
	Zoomed       bool            `json:"zoomed"`
	ActivePaneID string          `json:"active_pane_id,omitempty"`
	Panes        []TargetPane    `json:"panes"`
	Siblings     []TargetSibling `json:"siblings,omitempty"`
}

// TargetActionOptions executes a universal multiplexer action against a Target
// Location (splitting panes, moving focus, resizing, zooming, closing, or
// cycling sibling Targets) and returns the refreshed TargetLayout.
type TargetActionOptions struct {
	Location  TargetLocation `json:"location"`
	SessionID string         `json:"session_id,omitempty"` // fallback for dormant sessions
	PaneID    string         `json:"pane_id,omitempty"`
	Action    string         `json:"action"`
	Direction string         `json:"direction,omitempty"` // left, right, up, down
	Amount    int            `json:"amount,omitempty"`
	Dir       string         `json:"dir,omitempty"`
	Harness   string         `json:"harness,omitempty"`
	Model     string         `json:"model,omitempty"`
	Yolo      bool           `json:"yolo,omitempty"`
}

// PaneStreamConfig identifies a single live tmux pane for control-mode streaming.
type PaneStreamConfig struct {
	TmuxBin   string
	Socket    string
	SessionID string
	WindowID  string
	PaneID    string
}

type rawTmuxPane struct {
	PaneID       string
	Left         int
	Top          int
	Width        int
	Height       int
	WindowWidth  int
	WindowHeight int
	Zoomed       bool
	Active       bool
	Cmd          string
	Cwd          string
	Title        string
	Tag          string
	Dead         bool
}

// tmuxQueryRunner and tmuxLookPath can be swapped in unit tests to exercise
// layout parsing and action dispatch without spawning a live tmux daemon.
var (
	tmuxQueryRunner = defaultTmuxQueryRunner
	tmuxLookPath    = exec.LookPath
	forceTmuxBatch  = false
)

const tmuxWindowPanesFormat = "#{pane_id}\t#{pane_left}\t#{pane_top}\t#{pane_width}\t#{pane_height}\t#{window_width}\t#{window_height}\t#{window_zoomed_flag}\t#{pane_active}\t#{pane_current_command}\t#{pane_current_path}\t#{pane_title}\t#{@ax_session}\t#{pane_dead}"

func canBatchTmuxQueries() bool {
	if forceTmuxBatch {
		return true
	}
	return reflect.ValueOf(tmuxQueryRunner).Pointer() == reflect.ValueOf(defaultTmuxQueryRunner).Pointer()
}

func (s *Service) invalidateTargetCache(sock, sid, wid string) {
	s.targetCacheMu.Lock()
	s.targetInvAt = time.Time{}
	s.targetCacheMu.Unlock()
}

func defaultTmuxQueryRunner(ctx context.Context, tmuxBin, socket string, args ...string) ([]byte, error) {
	var argv []string
	if socket != "" {
		argv = append(argv, "-S", socket)
	}
	argv = append(argv, args...)
	cmd := exec.CommandContext(ctx, tmuxBin, argv...)
	return cmd.CombinedOutput()
}

// ResolvePaneStream validates and resolves tmux connection parameters for
// streaming a single live pane via `tmux -C`, verifying end-to-end ownership
// (instance, session_id, window_id, and pane_id) before returning.
func (s *Service) ResolvePaneStream(ctx context.Context, loc mux.Location, paneID string) (PaneStreamConfig, error) {
	if paneID == "" {
		return PaneStreamConfig{}, fmt.Errorf("%w: pane_id is required", ErrInvalidInput)
	}
	return s.verifiedTmuxTarget(ctx, loc, paneID, false)
}

func (s *Service) verifiedTmuxTarget(ctx context.Context, loc mux.Location, paneID string, allowCache bool) (PaneStreamConfig, error) {
	_, m, err := s.configAndMux()
	if err != nil {
		return PaneStreamConfig{}, err
	}
	return s.verifiedTmuxTargetWithMux(ctx, m, loc, paneID, allowCache)
}

func (s *Service) verifiedTmuxTargetWithMux(ctx context.Context, m mux.Multiplexer, loc mux.Location, paneID string, allowCache bool) (PaneStreamConfig, error) {
	if err := ctx.Err(); err != nil {
		return PaneStreamConfig{}, err
	}
	_, native, _ := mux.UnwrapValue(loc.Instance)
	if strings.HasPrefix(loc.Instance, "tern:") || strings.HasPrefix(native, "tern:") {
		return PaneStreamConfig{}, errTernTerminal
	}
	if !isTmuxTargetLocation(loc) {
		return PaneStreamConfig{}, fmt.Errorf("%w: a live tmux Target is required", ErrInvalidInput)
	}
	pid := strings.TrimPrefix(paneID, "tmux::")
	if paneID != "" && !isCanonicalTmuxPaneID(pid) {
		return PaneStreamConfig{}, fmt.Errorf("%w: invalid tmux pane_id %q", ErrInvalidInput, paneID)
	}
	sock, err := s.resolveTmuxSocket(m, loc, allowCache)
	if err != nil {
		return PaneStreamConfig{}, err
	}
	tmuxBin, err := tmuxLookPath("tmux")
	if err != nil {
		return PaneStreamConfig{}, fmt.Errorf("tmux not found in PATH: %w", err)
	}
	canonSession, canonWindow, canonPane, _, err := verifyPaneInTarget(ctx, tmuxBin, sock, loc.SessionID, loc.WindowID, pid)
	if err != nil {
		s.invalidateTargetCache(sock, loc.SessionID, loc.WindowID)
		return PaneStreamConfig{}, err
	}
	return PaneStreamConfig{
		TmuxBin:   tmuxBin,
		Socket:    sock,
		SessionID: canonSession,
		WindowID:  canonWindow,
		PaneID:    canonPane,
	}, nil
}

func verifyPaneInTarget(ctx context.Context, tmuxBin, socket, sessionID, windowID, paneID string) (string, string, string, []string, error) {
	target := windowID
	if sessionID != "" {
		target = sessionID + ":" + windowID
	}
	out, err := tmuxQueryRunner(ctx, tmuxBin, socket, "-u", "list-panes", "-t", target, "-F", "#{session_id}\t#{window_id}\t#{pane_id}")
	if err != nil {
		return "", "", "", nil, fmt.Errorf("%w: Target %s unavailable", ErrNotFound, windowID)
	}
	foundWindow := false
	foundPane := false
	var panes []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		f := strings.SplitN(line, "\t", 3)
		if len(f) != 3 {
			continue
		}
		if f[0] != sessionID || f[1] != windowID {
			continue
		}
		foundWindow = true
		if f[2] != "" {
			panes = append(panes, f[2])
		}
		if paneID != "" && f[2] == paneID {
			foundPane = true
		}
	}
	if !foundWindow {
		return "", "", "", nil, fmt.Errorf("%w: Target %s does not belong to Location %s", ErrNotFound, windowID, sessionID)
	}
	if paneID == "" {
		return sessionID, windowID, "", panes, nil
	}
	if !foundPane {
		return "", "", "", nil, fmt.Errorf("%w: pane %s does not belong to Target %s/%s", ErrNotFound, paneID, sessionID, windowID)
	}
	return sessionID, windowID, paneID, panes, nil
}

// SessionTargetLayout resolves a Session to its enclosing live Mux Target
// Location layout (showing every split pane in that Target), or synthesizes a
// clean single-pane TargetLayout when the Session is currently dormant.
func (s *Service) SessionTargetLayout(ctx context.Context, id string) (TargetLayout, error) {
	if err := ctx.Err(); err != nil {
		return TargetLayout{}, err
	}
	id = s.CanonicalSessionKey(id)
	if id == "" {
		return TargetLayout{}, fmt.Errorf("%w: session id is required", ErrInvalidInput)
	}
	snap, err := s.Snapshot(ctx, ListOptions{IncludeArchived: true})
	if err != nil {
		return TargetLayout{}, err
	}

	matched, matchErr := matchSession(snap.Sessions, id, func(sv SessionView) string { return sv.Key })
	if matchErr != nil && !errors.Is(matchErr, ErrNotFound) {
		return TargetLayout{}, matchErr
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return TargetLayout{}, err
	}
	if host, remoteID, peer, _ := splitPeerKey(id); peer {
		// An old pane link may have been superseded since the last push.
		// Resolve it only from a new report on this very connection. Never
		// teach CanonicalSessionKey (also used by mutations) this mapping.
		native := adopt.IsNativeID(remoteID)
		relay := s.isRelayHost(cfg, host)
		if matched == nil || native && relay && matched.Harness == "omp" {
			var rep wire.Report
			var owner *relayPeer
			refreshed := false
			if relay {
				if owner = s.relay.get(host); owner != nil {
					rep, refreshed = s.refreshRelayReport(ctx, host, owner.conn)
				}
			} else if h, ok := findConfiguredHost(cfg, host); ok {
				refreshed = s.refreshPeerNow(ctx, h)
			}
			if !refreshed {
				return TargetLayout{}, fmt.Errorf("%w: %q", ErrNotFound, id)
			}
			snap, err = s.Snapshot(ctx, ListOptions{IncludeArchived: true})
			if err != nil {
				return TargetLayout{}, err
			}
			id = s.CanonicalSessionKey(id)
			matched, matchErr = matchSession(snap.Sessions, id, func(sv SessionView) string { return sv.Key })
			if native && relay {
				if s.relay.get(host) != owner {
					return TargetLayout{}, fmt.Errorf("%w: peer connection changed for %s", ErrNotFound, host)
				}
				if errors.Is(matchErr, ErrNotFound) {
					matched = reportedOMPView(snap, rep, host, remoteID)
				}
			}
			if matched == nil {
				return TargetLayout{}, matchErr
			}
		}
	} else if matched == nil && adopt.IsNativeID(id) {
		for i := range snap.Sessions {
			sv := &snap.Sessions[i]
			if sv.Host == "" && sv.viewPaneID == id {
				matched = sv
				break
			}
		}
		if matched == nil {
			return TargetLayout{}, matchErr
		}
	}

	if matched != nil && matched.LocationKey != "" {
		for _, lv := range snap.Locations {
			if lv.Key == matched.LocationKey && lv.Live && lv.Host == matched.Host {
				preferred := cmp.Or(stripCompositePrefix(matched.PaneID), matched.Key)
				if lv.Remote {
					preferred = matched.Key
				}
				return s.buildTargetLayout(ctx, cfg, snap, locationFromView(lv), preferred)
			}
		}
	}
	if matched == nil || matched.Host == "" {
		lookupID := id
		if matched != nil {
			lookupID = matched.Key
		}
		p, err := discoverSessionPane(m, s.indexFn(cfg), cfg.HarnessNames(), lookupID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return TargetLayout{}, err
		}
		if p.Location.IsTarget() {
			return s.buildTargetLayout(ctx, cfg, snap, p.Location, stripCompositePrefix(p.ID))
		}
	}
	if matched == nil {
		return TargetLayout{}, matchErr
	}

	// Dormant or remote unlocated session: present as a clean single-pane Target surface.
	label := cmp.Or(matched.Name, matched.Title, matched.Key)
	paneKind := "agent"
	if matched.Harness == "shell" {
		paneKind = "shell"
	}
	isLive := matched.State == state.Live
	paneID := "dormant:" + matched.Key
	if isLive && matched.Host != "" {
		paneID = "remote:" + matched.Key
	}
	// A peer without a reported Location does not use the gateway's mux.
	backend := snap.Mux
	if matched.Host != "" {
		backend = matched.Mux
	}
	return TargetLayout{
		Label:        label,
		Mux:          backend,
		Relay:        matched.Host != "" && s.isRelayHost(cfg, matched.Host),
		Live:         isLive,
		Controllable: false,
		WindowWidth:  120,
		WindowHeight: 40,
		ActivePaneID: paneID,
		Panes: []TargetPane{{
			PaneID:    paneID,
			Left:      0,
			Top:       0,
			Width:     120,
			Height:    40,
			Active:    true,
			Cmd:       matched.Harness,
			Cwd:       matched.Dir,
			Title:     label,
			Kind:      paneKind,
			SessionID: matched.Key,
			Harness:   matched.Harness,
			Session:   matched,
		}},
	}, nil
}

// TargetLayout returns the spatial pane layout for a concrete Mux Target Location.
func (s *Service) TargetLayout(ctx context.Context, loc mux.Location) (TargetLayout, error) {
	if err := ctx.Err(); err != nil {
		return TargetLayout{}, err
	}
	if !loc.IsTarget() {
		return TargetLayout{}, fmt.Errorf("%w: target location requires session_id and window_id", ErrInvalidInput)
	}
	cfg, _, err := s.configAndMux()
	if err != nil {
		return TargetLayout{}, err
	}
	snap, err := s.cachedSnapshot(ctx)
	if err != nil {
		return TargetLayout{}, err
	}
	foundLoc := false
	for _, lv := range snap.Locations {
		if sameTargetLocation(locationFromView(lv), loc) {
			foundLoc = true
			break
		}
	}
	if !foundLoc {
		if fresh, fErr := s.Snapshot(ctx, ListOptions{IncludeArchived: true}); fErr == nil {
			snap = fresh
		}
	}
	return s.buildTargetLayout(ctx, cfg, snap, loc, "")
}

func (s *Service) buildTargetLayoutForTmux(ctx context.Context, cfg config.Config, snap Snapshot, loc mux.Location, target PaneStreamConfig, preferPaneID string) (TargetLayout, error) {
	rawPanes, err := queryTmuxWindowPanes(ctx, target.TmuxBin, target.Socket, target.SessionID+":"+target.WindowID)
	if err != nil {
		s.invalidateTargetCache(target.Socket, target.SessionID, target.WindowID)
		return TargetLayout{}, err
	}
	return s.finishTmuxTargetLayout(cfg, snap, loc, target, rawPanes, preferPaneID)
}

func (s *Service) finishTmuxTargetLayout(cfg config.Config, snap Snapshot, loc mux.Location, target PaneStreamConfig, rawPanes []rawTmuxPane, preferPaneID string) (TargetLayout, error) {
	normLoc := loc
	for _, lv := range snap.Locations {
		cand := locationFromView(lv)
		if sameTargetLocation(cand, loc) {
			normLoc = cand
			break
		}
	}
	siblings := collectTargetSiblings(snap.Locations, normLoc)
	label := normLoc.DisplayPath()
	if label == "" {
		label = cmp.Or(normLoc.Window, normLoc.WindowID, "target")
	}
	if len(rawPanes) == 0 {
		s.invalidateTargetCache(target.Socket, target.SessionID, target.WindowID)
		return TargetLayout{}, fmt.Errorf("%w: target %q is closed", ErrNotFound, label)
	}
	return assembleTmuxTargetLayout(cfg, snap, normLoc, label, siblings, rawPanes, preferPaneID), nil
}

func (s *Service) buildTargetLayout(ctx context.Context, cfg config.Config, snap Snapshot, loc mux.Location, preferPaneID string) (TargetLayout, error) {
	// Normalize location display metadata from snapshot when available.
	normLoc := loc
	backend := snap.Mux
	remote := false
	for _, lv := range snap.Locations {
		cand := locationFromView(lv)
		if sameTargetLocation(cand, loc) {
			normLoc, remote = cand, lv.Remote
			if remote || lv.Mux != "" {
				backend = lv.Mux
			}
			break
		}
	}

	siblings := collectTargetSiblings(snap.Locations, normLoc)
	label := normLoc.DisplayPath()
	if label == "" {
		label = cmp.Or(normLoc.Window, normLoc.WindowID, "target")
	}

	if !remote && isTmuxTargetLocation(normLoc) {
		target, err := s.verifiedTmuxTarget(ctx, normLoc, preferPaneID, false)
		if err != nil {
			return TargetLayout{}, err
		}
		rawPanes, err := queryTmuxWindowPanes(ctx, target.TmuxBin, target.Socket, target.SessionID+":"+target.WindowID)
		if err != nil {
			s.invalidateTargetCache(target.Socket, target.SessionID, target.WindowID)
			return TargetLayout{}, err
		}
		if len(rawPanes) == 0 {
			s.invalidateTargetCache(target.Socket, target.SessionID, target.WindowID)
			return TargetLayout{}, fmt.Errorf("%w: target %q is closed", ErrNotFound, label)
		}
		return assembleTmuxTargetLayout(cfg, snap, normLoc, label, siblings, rawPanes, preferPaneID), nil
	}

	// Non-tmux multiplexers do not expose real split-pane geometry. Never
	// fabricate synthetic multi-pane tiles or claim live status unless observed.
	locLive := false
	for _, lv := range snap.Locations {
		if sameTargetLocation(locationFromView(lv), normLoc) {
			locLive = lv.Live
			break
		}
	}
	var chosen *SessionView
	for i := range snap.Sessions {
		sv := snap.Sessions[i]
		if sv.LocationKey != normLoc.Key() || (remote && preferPaneID != "" && sv.Key != preferPaneID) {
			continue
		}
		pid := cmp.Or(stripCompositePrefix(sv.PaneID), sv.Key)
		exactMatch := preferPaneID != "" && (pid == preferPaneID || sv.Key == preferPaneID)
		if sv.NonAgent && !exactMatch {
			continue
		}
		svCopy := sv
		if chosen == nil || exactMatch {
			chosen = &svCopy
			if exactMatch {
				break
			}
		}
	}
	if backend == "tern" {
		if chosen == nil && locLive {
			return TargetLayout{}, fmt.Errorf("%w: this Tern tab has no live AX Session; focus it in Tern from Locations", ErrInvalidInput)
		}
		// The conversation switcher can open only tabs with a Session. Shell
		// tabs remain focusable and valid launch destinations in Locations.
		counts := make(map[string]int)
		for _, sv := range snap.Sessions {
			if !sv.NonAgent && sv.LocationKey != "" && sv.State == state.Live {
				counts[sv.LocationKey]++
			}
		}
		open := siblings[:0]
		for _, sb := range siblings {
			if sb.Agents = counts[sb.Location.ToMux().Key()]; sb.Agents > 0 {
				open = append(open, sb)
			}
		}
		siblings = open
	}
	if chosen == nil {
		return TargetLayout{}, fmt.Errorf("%w: target %q is not live", ErrNotFound, label)
	}
	pid := cmp.Or(stripCompositePrefix(chosen.PaneID), chosen.Key)
	kind := "agent"
	if chosen.NonAgent || chosen.Harness == "shell" {
		kind = "shell"
	}
	return TargetLayout{
		Location:     toTargetLocation(normLoc),
		Label:        label,
		Mux:          backend,
		Relay:        remote && s.isRelayHost(cfg, chosen.Host),
		Live:         locLive && chosen.State == "live",
		Controllable: false,
		WindowWidth:  100,
		WindowHeight: 40,
		ActivePaneID: pid,
		Panes: []TargetPane{{
			PaneID:    pid,
			Left:      0,
			Top:       0,
			Width:     100,
			Height:    40,
			Active:    true,
			Cmd:       cmp.Or(chosen.Cmd, chosen.Harness),
			Cwd:       chosen.Dir,
			Title:     cmp.Or(chosen.Name, chosen.Title, chosen.Cmd, chosen.Key),
			Kind:      kind,
			SessionID: chosen.Key,
			Harness:   chosen.Harness,
			Session:   chosen,
		}},
		Siblings: siblings,
	}, nil
}

func isTmuxTargetLocation(loc mux.Location) bool {
	if owner, _, ok := strings.Cut(loc.Instance, "::"); ok && owner != "" && owner != "tmux" {
		return false
	}
	return isCanonicalTmuxSessionID(loc.SessionID) && isCanonicalTmuxWindowID(loc.WindowID)
}

func sameTargetLocation(a, b mux.Location) bool {
	return a.Instance == b.Instance && a.SessionID == b.SessionID && a.WindowID == b.WindowID
}

func locationFromView(lv LocationView) mux.Location {
	return mux.Location{
		Instance:  lv.Instance,
		SessionID: lv.SessionID,
		Session:   lv.Session,
		WindowID:  lv.WindowID,
		Window:    lv.Window,
	}
}

func collectTargetSiblings(locs []LocationView, current mux.Location) []TargetSibling {
	var out []TargetSibling
	for _, lv := range locs {
		loc := locationFromView(lv)
		if !lv.Live || !loc.IsTarget() {
			continue
		}
		if loc.ParentKey() != current.ParentKey() {
			continue
		}
		lbl := cmp.Or(lv.DisplayName, loc.DisplayName(), lv.DisplayPath)
		out = append(out, TargetSibling{
			Location: toTargetLocation(loc),
			Label:    lbl,
			Active:   loc.WindowID == current.WindowID,
			Agents:   len(lv.Agents),
		})
	}
	return out
}

func isTmuxMissingTarget(stderr string) bool {
	low := strings.ToLower(stderr)
	return strings.Contains(low, "can't find window") ||
		strings.Contains(low, "can't find session") ||
		strings.Contains(low, "can't find pane") ||
		strings.Contains(low, "no server running") ||
		strings.Contains(low, "no current target")
}

func queryTmuxWindowPanes(ctx context.Context, tmuxBin, socket, windowID string) ([]rawTmuxPane, error) {
	out, err := tmuxQueryRunner(ctx, tmuxBin, socket, "-u", "list-panes", "-t", windowID, "-F", tmuxWindowPanesFormat)
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if isTmuxMissingTarget(msg) {
			return nil, fmt.Errorf("%w: tmux list-panes %s (%s)", ErrNotFound, windowID, msg)
		}
		return nil, fmt.Errorf("tmux list-panes %s: %w (%s)", windowID, err, msg)
	}
	return parseTmuxWindowPanes(string(out)), nil
}

func runTmuxActionAndListPanes(ctx context.Context, tmuxBin, socket, windowTarget string, actionArgs []string) ([]rawTmuxPane, error) {
	args := []string{"-u"}
	args = append(args, actionArgs...)
	args = append(args, ";", "list-panes", "-t", windowTarget, "-F", tmuxWindowPanesFormat)
	out, err := tmuxQueryRunner(ctx, tmuxBin, socket, args...)
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if isTmuxMissingTarget(msg) {
			return nil, fmt.Errorf("%w: tmux %s (%s)", ErrNotFound, actionArgs[0], msg)
		}
		return nil, fmt.Errorf("tmux %s: %w (%s)", actionArgs[0], err, msg)
	}
	return parseTmuxWindowPanes(string(out)), nil
}

func queryLiveTmuxSiblings(ctx context.Context, tmuxBin, socket string, loc mux.Location, snapLocs []LocationView) []TargetSibling {
	sid := stripCompositePrefix(loc.SessionID)
	if sid == "" {
		return nil
	}
	out, err := tmuxQueryRunner(ctx, tmuxBin, socket, "-u", "list-windows", "-t", sid, "-F", "#{session_id}\t#{session_name}\t#{window_id}\t#{window_name}")
	if err != nil {
		return nil
	}
	agentCounts := make(map[string]int, len(snapLocs))
	for _, lv := range snapLocs {
		if lv.Live && lv.WindowID != "" {
			agentCounts[stripCompositePrefix(lv.WindowID)] = len(lv.Agents)
		}
	}
	curWID := stripCompositePrefix(loc.WindowID)
	var sibs []TargetSibling
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if line == "" {
			continue
		}
		f := strings.SplitN(line, "\t", 4)
		if len(f) < 4 || f[2] == "" {
			continue
		}
		sl := mux.Location{
			Instance:  loc.Instance,
			SessionID: f[0],
			Session:   f[1],
			WindowID:  f[2],
			Window:    f[3],
		}
		sibs = append(sibs, TargetSibling{
			Location: toTargetLocation(sl),
			Label:    cmp.Or(sl.DisplayName(), sl.Window, sl.WindowID),
			Active:   f[2] == curWID,
			Agents:   agentCounts[f[2]],
		})
	}
	return sibs
}

func parseTmuxWindowPanes(raw string) []rawTmuxPane {
	var panes []rawTmuxPane
	for _, line := range strings.Split(strings.TrimRight(raw, "\n"), "\n") {
		if line == "" {
			continue
		}
		f := strings.SplitN(line, "\t", 14)
		if len(f) != 14 {
			continue
		}
		p := rawTmuxPane{
			PaneID:       f[0],
			Left:         atoiSafe(f[1]),
			Top:          atoiSafe(f[2]),
			Width:        max(1, atoiSafe(f[3])),
			Height:       max(1, atoiSafe(f[4])),
			WindowWidth:  max(1, atoiSafe(f[5])),
			WindowHeight: max(1, atoiSafe(f[6])),
			Zoomed:       f[7] == "1",
			Active:       f[8] == "1",
			Cmd:          f[9],
			Cwd:          f[10],
			Title:        f[11],
			Tag:          f[12],
			Dead:         f[13] == "1",
		}
		panes = append(panes, p)
	}
	return panes
}

func assembleTmuxTargetLayout(cfg config.Config, snap Snapshot, loc mux.Location, label string, siblings []TargetSibling, rawPanes []rawTmuxPane, preferPaneID string) TargetLayout {
	byPane := make(map[string]SessionView, len(snap.Sessions))
	byID := make(map[string]SessionView, len(snap.Sessions))
	for _, sv := range snap.Sessions {
		if sv.NonAgent || sv.Host != "" || sv.LocationKey != "" && sv.LocationKey != loc.Key() {
			continue
		}
		byID[sv.ID] = sv
		if pid := stripCompositePrefix(sv.PaneID); pid != "" {
			byPane[pid] = sv
		}
	}
	harnessNames := cfg.HarnessNames()

	winW, winH := 120, 40
	zoomed := false
	activeID := ""
	panes := make([]TargetPane, 0, len(rawPanes))
	for _, rp := range rawPanes {
		if rp.WindowWidth > 0 {
			winW = rp.WindowWidth
		}
		if rp.WindowHeight > 0 {
			winH = rp.WindowHeight
		}
		if rp.Zoomed {
			zoomed = true
		}

		tp := TargetPane{
			PaneID: rp.PaneID,
			Left:   rp.Left,
			Top:    rp.Top,
			Width:  rp.Width,
			Height: rp.Height,
			Active: rp.Active,
			Cmd:    rp.Cmd,
			Cwd:    rp.Cwd,
			Title:  rp.Title,
			Kind:   "shell",
		}

		var sv SessionView
		found := false
		if s, ok := byPane[rp.PaneID]; ok {
			sv, found = s, true
		} else if rp.Tag != "" && filepath.Base(rp.Cmd) != "omp" {
			if s, ok := byID[rp.Tag]; ok && s.Harness != "omp" {
				sv, found = s, true
			}
		}

		if found && sv.Harness != "shell" {
			svCopy := sv
			tp.Kind = "agent"
			tp.SessionID = sv.ID
			tp.Harness = sv.Harness
			tp.Session = &svCopy
			tp.Title = cmp.Or(sv.Name, sv.Title, rp.Title, sv.Harness)
		} else if !isShellCmd(rp.Cmd) {
			if base := filepath.Base(rp.Cmd); harnessNames[base] {
				tp.Kind = "agent"
				tp.Harness = base
				if base != "omp" {
					tp.SessionID = cmp.Or(rp.Tag, rp.PaneID)
				}
				tp.Title = cmp.Or(rp.Title, base)
			} else if rp.Tag != "" {
				tp.Kind = "agent"
				tp.SessionID = rp.Tag
				tp.Title = cmp.Or(rp.Title, rp.Cmd)
			}
		}

		if tp.Active {
			activeID = tp.PaneID
		}
		panes = append(panes, tp)
	}

	if preferPaneID != "" {
		for i := range panes {
			if panes[i].PaneID == preferPaneID {
				activeID = preferPaneID
				for j := range panes {
					panes[j].Active = j == i
				}
				break
			}
		}
	}
	if activeID == "" && len(panes) > 0 {
		panes[0].Active = true
		activeID = panes[0].PaneID
	}

	return TargetLayout{
		Location:     toTargetLocation(loc),
		Label:        label,
		Mux:          "tmux",
		Live:         true,
		Controllable: true,
		WindowWidth:  winW,
		WindowHeight: winH,
		Zoomed:       zoomed,
		ActivePaneID: activeID,
		Panes:        panes,
		Siblings:     siblings,
	}
}

func (s *Service) cachedSnapshot(ctx context.Context) (Snapshot, error) {
	s.hubMu.Lock()
	last := s.last
	s.hubMu.Unlock()
	if last != nil {
		return *last, nil
	}
	s.targetCacheMu.Lock()
	cached := s.snapCache
	fresh := cached != nil && time.Since(s.snapCacheAt) < 5*time.Second
	s.targetCacheMu.Unlock()
	if fresh {
		return *cached, nil
	}
	return s.Snapshot(ctx, ListOptions{IncludeArchived: true})
}

// TargetAction applies a universal multiplexer action (split, focus, resize,
// zoom, close, swap, layout cycle, new/next/prev target) directly on the
// underlying Layer 2 multiplexer and returns the refreshed TargetLayout.
func (s *Service) TargetAction(ctx context.Context, opts TargetActionOptions) (TargetLayout, error) {
	if err := ctx.Err(); err != nil {
		return TargetLayout{}, err
	}
	if opts.SessionID != "" {
		if err := localKey(opts.SessionID); err != nil {
			return TargetLayout{}, err
		}
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return TargetLayout{}, err
	}

	loc := opts.Location.ToMux()
	paneID := opts.PaneID

	// If the user triggers a split on a dormant session, resume it into tmux
	// first so the Target Location becomes real and live.
	if loc == (mux.Location{}) && opts.SessionID != "" && (opts.Action == "split_h" || opts.Action == "split_v") {
		if !slices.Contains(mux.ActiveMembers(m, cfg), "tmux") {
			return TargetLayout{}, ErrNoMux
		}
		if err := s.Resume(ctx, ResumeOptions{ID: opts.SessionID, NoFocus: true, tmuxViewer: true}); err != nil {
			return TargetLayout{}, err
		}
		sess, sessions, err := s.resolveLocalSession(cfg, opts.SessionID)
		if err != nil {
			return TargetLayout{}, err
		}
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			p, err := discoverSessionPane(m, sessions, cfg.HarnessNames(), sess.ID)
			if err != nil {
				return TargetLayout{}, err
			}
			if p.Location.IsTarget() {
				loc = p.Location
				paneID = stripCompositePrefix(p.ID)
				break
			}
			select {
			case <-ctx.Done():
				return TargetLayout{}, ctx.Err()
			case <-time.After(80 * time.Millisecond):
			}
		}
	}

	allowSocketCache := opts.Action == "resize_pane" || opts.Action == "focus_pane" || opts.Action == "zoom_pane" || opts.Action == "swap_pane" || opts.Action == "next_layout" || opts.Action == "next_target" || opts.Action == "prev_target"
	target, err := s.verifiedTmuxTargetWithMux(ctx, m, loc, paneID, allowSocketCache)
	if err != nil {
		return TargetLayout{}, err
	}
	tmuxBin, sock := target.TmuxBin, target.Socket
	sid, wid := target.SessionID, target.WindowID
	paneID = target.PaneID
	targetPane := cmp.Or(paneID, wid)
	preferPane := paneID
	windowTarget := sid + ":" + wid
	var batchedPanes []rawTmuxPane
	var hasBatchedPanes bool
	execGeometryAction := func(actionArgs []string, label string) error {
		if canBatchTmuxQueries() {
			raw, bErr := runTmuxActionAndListPanes(ctx, tmuxBin, sock, windowTarget, actionArgs)
			if bErr != nil {
				s.invalidateTargetCache(sock, sid, wid)
				return bErr
			}
			batchedPanes = raw
			hasBatchedPanes = true
			return nil
		}
		if out, runErr := tmuxQueryRunner(ctx, tmuxBin, sock, actionArgs...); runErr != nil {
			s.invalidateTargetCache(sock, sid, wid)
			return fmt.Errorf("tmux %s: %w (%s)", label, runErr, strings.TrimSpace(string(out)))
		}
		return nil
	}

	var trackRoute bool
	switch opts.Action {
	case "split_h", "split_v":
		flag := "-h"
		if opts.Action == "split_v" {
			flag = "-v"
		}
		args := []string{"split-window", flag, "-P", "-F", "#{pane_id}", "-t", targetPane}
		dir := config.ExpandHome(strings.TrimSpace(opts.Dir))
		if !config.DirExists(dir) {
			dir = ""
		}
		cwd := cmp.Or(dir, "#{pane_current_path}")
		newSessionTag := ""
		if hName := strings.TrimSpace(opts.Harness); hName != "" && !strings.EqualFold(hName, "shell") {
			h, ok := lookupHarness(cfg.Harnesses, hName)
			if !ok {
				return TargetLayout{}, fmt.Errorf("%w: unknown harness %q", ErrInvalidInput, hName)
			}
			newSessionTag = uuid.NewString()
			launchDir := cmp.Or(dir, ".")
			launch, cmdErr := buildLaunchCommand(cfg, h, harness.LaunchPlanOptions{
				Dir: launchDir, NewID: newSessionTag, Model: opts.Model, Yolo: opts.Yolo,
			}, true)
			if cmdErr != nil {
				return TargetLayout{}, cmdErr
			}
			if err := adopt.RecordLaunchHandle(newSessionTag, h); err != nil {
				return TargetLayout{}, err
			}
			trackRoute = launch.trackRoute
			if launch.dir != launchDir {
				cwd = launch.dir
			}
			args = append(args, "-c", cwd, launch.command)
		} else {
			args = append(args, "-c", cwd)
		}
		out, runErr := tmuxQueryRunner(ctx, tmuxBin, sock, args...)
		if runErr != nil {
			s.invalidateTargetCache(sock, sid, wid)
			return TargetLayout{}, fmt.Errorf("tmux split-window: %w (%s)", runErr, strings.TrimSpace(string(out)))
		}
		s.invalidateTargetCache(sock, sid, wid)
		createdPane := strings.TrimSpace(string(out))
		if createdPane != "" {
			preferPane = createdPane
			if newSessionTag != "" {
				_, _ = tmuxQueryRunner(ctx, tmuxBin, sock, "set-option", "-p", "-t", createdPane, "@ax_session", newSessionTag)
			}
		}
		if trackRoute {
			if _, err := waitForRoutedLaunch(ctx, m, newSessionTag, createdPane); err != nil {
				return TargetLayout{}, err
			}
		}

	case "focus_pane":
		var args []string
		switch strings.ToLower(strings.TrimSpace(opts.Direction)) {
		case "left":
			args = []string{"select-pane", "-t", targetPane, "-L"}
		case "right":
			args = []string{"select-pane", "-t", targetPane, "-R"}
		case "up":
			args = []string{"select-pane", "-t", targetPane, "-U"}
		case "down":
			args = []string{"select-pane", "-t", targetPane, "-D"}
		default:
			if paneID == "" {
				return TargetLayout{}, fmt.Errorf("%w: pane_id or direction is required", ErrInvalidInput)
			}
			args = []string{"select-pane", "-t", paneID}
		}
		if runErr := execGeometryAction(args, "select-pane"); runErr != nil {
			return TargetLayout{}, runErr
		}
		if opts.Direction != "" {
			preferPane = ""
		}

	case "resize_pane":
		dirFlag := ""
		switch strings.ToLower(strings.TrimSpace(opts.Direction)) {
		case "left":
			dirFlag = "-L"
		case "right":
			dirFlag = "-R"
		case "up":
			dirFlag = "-U"
		case "down":
			dirFlag = "-D"
		default:
			return TargetLayout{}, fmt.Errorf("%w: resize direction must be left, right, up, or down", ErrInvalidInput)
		}
		amt := opts.Amount
		if amt <= 0 {
			amt = 4
		}
		if amt > 50 {
			amt = 50
		}
		if runErr := execGeometryAction([]string{"resize-pane", "-t", targetPane, dirFlag, strconv.Itoa(amt)}, "resize-pane"); runErr != nil {
			return TargetLayout{}, runErr
		}

	case "zoom_pane":
		if runErr := execGeometryAction([]string{"resize-pane", "-Z", "-t", targetPane}, "zoom"); runErr != nil {
			return TargetLayout{}, runErr
		}

	case "swap_pane":
		flag := "-D"
		if strings.ToLower(strings.TrimSpace(opts.Direction)) == "up" {
			flag = "-U"
		}
		if runErr := execGeometryAction([]string{"swap-pane", "-t", targetPane, flag}, "swap-pane"); runErr != nil {
			return TargetLayout{}, runErr
		}
		preferPane = ""

	case "next_layout":
		if runErr := execGeometryAction([]string{"next-layout", "-t", wid}, "next-layout"); runErr != nil {
			return TargetLayout{}, runErr
		}
		preferPane = ""

	case "close_pane":
		if paneID == "" {
			return TargetLayout{}, fmt.Errorf("%w: pane_id is required to close a pane", ErrInvalidInput)
		}
		if out, runErr := tmuxQueryRunner(ctx, tmuxBin, sock, "kill-pane", "-t", paneID); runErr != nil {
			s.invalidateTargetCache(sock, sid, wid)
			return TargetLayout{}, fmt.Errorf("tmux kill-pane: %w (%s)", runErr, strings.TrimSpace(string(out)))
		}
		s.invalidateTargetCache(sock, sid, wid)
		s.NotifyRefresh()
		snap, sErr := s.cachedSnapshot(ctx)
		if sErr != nil {
			return TargetLayout{}, sErr
		}
		layout, err := s.buildTargetLayoutForTmux(ctx, cfg, snap, loc, target, "")
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return TargetLayout{Location: toTargetLocation(loc), Mux: "tmux", Closed: true}, nil
			}
			return TargetLayout{}, err
		}
		return layout, nil

	case "new_target":
		args := []string{"new-window", "-d", "-P", "-F", "#{session_id}\t#{session_name}\t#{window_id}\t#{window_name}\t#{pane_id}", "-t", sid}
		if dir := config.ExpandHome(strings.TrimSpace(opts.Dir)); dir != "" && config.DirExists(dir) {
			args = append(args, "-c", dir)
		}
		out, runErr := tmuxQueryRunner(ctx, tmuxBin, sock, args...)
		if runErr != nil {
			s.invalidateTargetCache(sock, sid, wid)
			return TargetLayout{}, fmt.Errorf("tmux new-window: %w (%s)", runErr, strings.TrimSpace(string(out)))
		}
		s.invalidateTargetCache(sock, sid, wid)
		parts := strings.SplitN(strings.TrimSpace(string(out)), "\t", 5)
		if len(parts) < 4 {
			return TargetLayout{}, fmt.Errorf("unexpected tmux new-window output: %q", string(out))
		}
		newLoc := mux.Location{
			Instance:  loc.Instance,
			SessionID: parts[0],
			Session:   parts[1],
			WindowID:  parts[2],
			Window:    parts[3],
		}
		if len(parts) == 5 {
			preferPane = parts[4]
		}
		loc = newLoc
		target.SessionID = newLoc.SessionID
		target.WindowID = newLoc.WindowID
		target.PaneID = preferPane

	case "next_target", "prev_target":
		snap, sErr := s.cachedSnapshot(ctx)
		if sErr != nil {
			return TargetLayout{}, sErr
		}
		sibs := queryLiveTmuxSiblings(ctx, tmuxBin, sock, loc, snap.Locations)
		if len(sibs) == 0 {
			sibs = collectTargetSiblings(snap.Locations, loc)
		}
		if len(sibs) <= 1 {
			layout, lErr := s.buildTargetLayoutForTmux(ctx, cfg, snap, loc, target, "")
			if lErr == nil && len(sibs) > 0 {
				layout.Siblings = sibs
			}
			return layout, lErr
		}
		curIdx := 0
		for i, sb := range sibs {
			if sb.Active {
				curIdx = i
				break
			}
		}
		delta := 1
		if opts.Action == "prev_target" {
			delta = -1
		}
		nextIdx := (curIdx + delta + len(sibs)) % len(sibs)
		next := sibs[nextIdx]
		nextLoc := next.Location.ToMux()
		nextTarget := target
		nextTarget.SessionID = nextLoc.SessionID
		nextTarget.WindowID = nextLoc.WindowID
		nextTarget.PaneID = ""
		layout, lErr := s.buildTargetLayoutForTmux(ctx, cfg, snap, nextLoc, nextTarget, "")
		if lErr == nil {
			for i := range sibs {
				sibs[i].Active = i == nextIdx
			}
			layout.Siblings = sibs
		}
		return layout, lErr

	default:
		return TargetLayout{}, fmt.Errorf("%w: unknown target action %q", ErrInvalidInput, opts.Action)
	}

	geometryOnly := opts.Action == "resize_pane" || opts.Action == "focus_pane" || opts.Action == "zoom_pane" || opts.Action == "swap_pane" || opts.Action == "next_layout"
	if !geometryOnly {
		s.NotifyRefresh()
	}
	var snap Snapshot
	if trackRoute {
		// The cached layout can still contain the transient native pane.
		snap, err = s.Snapshot(ctx, ListOptions{IncludeArchived: true})
	} else {
		snap, err = s.cachedSnapshot(ctx)
	}
	if err != nil {
		return TargetLayout{}, err
	}
	if hasBatchedPanes {
		return s.finishTmuxTargetLayout(cfg, snap, loc, target, batchedPanes, preferPane)
	}
	layout, err := s.buildTargetLayoutForTmux(ctx, cfg, snap, loc, target, preferPane)
	if err == nil && opts.Action == "new_target" {
		if liveSibs := queryLiveTmuxSiblings(ctx, tmuxBin, sock, loc, snap.Locations); len(liveSibs) > 0 {
			layout.Siblings = liveSibs
		}
	}
	return layout, err
}

func atoiSafe(s string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(s))
	return n
}

func isShellCmd(cmd string) bool {
	switch strings.ToLower(strings.TrimSpace(filepath.Base(cmd))) {
	case "", "sh", "bash", "zsh", "fish", "pwsh", "powershell", "powershell.exe", "cmd", "cmd.exe", "nu", "xonsh":
		return true
	}
	return false
}
