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
	"github.com/agentswitch-org/ax/internal/broker"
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
// Mux Location canvas.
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

// TargetSibling describes another live child Location in the same Parent.
type TargetSibling struct {
	Location TargetLocation `json:"location"`
	Label    string         `json:"label"`
	Active   bool           `json:"active"`
	Agents   int            `json:"agents"`
}

// TargetLayout captures the spatial pane tree of a Mux Location so AX
// Web renders real splits, pane surfaces, and universal mux controls in sync
// with the underlying multiplexer.
type TargetLayout struct {
	Location     TargetLocation  `json:"location"`
	Label        string          `json:"label"`
	Mux          string          `json:"mux"`
	Relay        bool            `json:"relay,omitempty"`
	Managed      bool            `json:"managed,omitempty"`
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

// TargetActionOptions executes a universal multiplexer action against a
// Location (splitting panes, moving focus, resizing, zooming, closing, or
// cycling sibling Locations) and returns the refreshed TargetLayout.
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
	instance  string
	panes     map[string]tmuxStreamPane
	roots     []int
	window    bool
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

type tmuxAccess int

const (
	tmuxLayout tmuxAccess = iota
	tmuxExactPane
	tmuxWholeWindow
)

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
	return s.verifiedTmuxTarget(ctx, loc, paneID, tmuxExactPane)
}

func (s *Service) verifiedTmuxTarget(ctx context.Context, loc mux.Location, paneID string, access tmuxAccess) (PaneStreamConfig, error) {
	_, m, err := s.configAndMux()
	if err != nil {
		return PaneStreamConfig{}, err
	}
	return verifiedTmuxTargetWithMux(ctx, m, loc, paneID, access, access != tmuxLayout)
}

func verifiedTmuxTargetWithMux(ctx context.Context, m mux.Multiplexer, loc mux.Location, paneID string, access tmuxAccess, stream bool) (PaneStreamConfig, error) {
	if err := ctx.Err(); err != nil {
		return PaneStreamConfig{}, err
	}
	if isTernTerminalLocation(loc) {
		return PaneStreamConfig{}, errTernTerminal
	}
	if isRexTarget(loc) || !isTmuxTargetLocation(loc) {
		return PaneStreamConfig{}, fmt.Errorf("%w: a live tmux Location is required", ErrInvalidInput)
	}
	pid := strings.TrimPrefix(paneID, "tmux::")
	if paneID != "" && !isCanonicalTmuxPaneID(pid) {
		return PaneStreamConfig{}, fmt.Errorf("%w: invalid tmux pane_id %q", ErrInvalidInput, paneID)
	}
	// A shell can attach to AX without changing any tmux IDs. Always read
	// the current inventory, even on repeated geometry actions.
	inspector, ok := m.(mux.Inspector)
	if !ok || !m.Active() {
		return PaneStreamConfig{}, fmt.Errorf("%w: no active tmux inventory", ErrInvalidInput)
	}
	inv, err := inspector.Inventory()
	if err != nil {
		return PaneStreamConfig{}, fmt.Errorf("verify tmux inventory: %w", err)
	}
	sock, ok := inv.TmuxSocket(loc)
	if !ok {
		return PaneStreamConfig{}, fmt.Errorf("%w: Location does not belong to the live tmux instance", ErrInvalidInput)
	}
	if access != tmuxLayout {
		scope := ""
		if access == tmuxExactPane {
			scope = pid
		}
		if err := checkNativeControl(&inv, loc, scope); err != nil {
			return PaneStreamConfig{}, err
		}
	}
	tmuxBin, err := tmuxLookPath("tmux")
	if err != nil {
		return PaneStreamConfig{}, fmt.Errorf("tmux not found in PATH: %w", err)
	}
	canonSession, canonWindow, canonPane, panes, err := verifyPaneInTarget(ctx, tmuxBin, sock, loc.SessionID, loc.WindowID, pid)
	if err != nil {
		return PaneStreamConfig{}, err
	}
	target := PaneStreamConfig{
		TmuxBin: tmuxBin, Socket: sock, SessionID: canonSession, WindowID: canonWindow, PaneID: canonPane,
	}
	if stream {
		target.instance = strings.TrimPrefix(loc.Instance, "tmux::")
		target.window = access == tmuxWholeWindow
		target.panes = make(map[string]tmuxStreamPane)
	}
	if access != tmuxLayout {
		for _, id := range panes {
			if access == tmuxExactPane && id != pid {
				continue
			}
			i := slices.IndexFunc(inv.Panes, func(p mux.Pane) bool {
				return sameTargetLocation(loc, p.Location) && stripCompositePrefix(p.ID) == id
			})
			if i < 0 {
				return PaneStreamConfig{}, fmt.Errorf("%w: pane inventory changed", ErrNotFound)
			}
			if stream {
				p := inv.Panes[i]
				target.panes[id] = tmuxStreamPane{p.TmuxRootPID(), p.TTY}
				target.roots = append(target.roots, p.TmuxRootPID())
			}
		}
	}
	return target, nil
}

func verifyPaneInTarget(ctx context.Context, tmuxBin, socket, sessionID, windowID, paneID string) (string, string, string, []string, error) {
	target := windowID
	if sessionID != "" {
		target = sessionID + ":" + windowID
	}
	out, err := tmuxQueryRunner(ctx, tmuxBin, socket, "-u", "list-panes", "-t", target, "-F", "#{session_id}\t#{window_id}\t#{pane_id}")
	if err != nil {
		return "", "", "", nil, fmt.Errorf("%w: Location %s unavailable", ErrNotFound, windowID)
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
		return "", "", "", nil, fmt.Errorf("%w: child Location %s does not belong to parent Location %s", ErrNotFound, windowID, sessionID)
	}
	if paneID == "" {
		return sessionID, windowID, "", panes, nil
	}
	if !foundPane {
		return "", "", "", nil, fmt.Errorf("%w: pane %s does not belong to Location %s/%s", ErrNotFound, paneID, sessionID, windowID)
	}
	return sessionID, windowID, paneID, panes, nil
}

// Only a workspace read may promote a launch handle. Keep this out of
// CanonicalSessionKey: inspection and every action must address the native ID.
func workspaceSession(rows []SessionView, id string) (*SessionView, error) {
	row, err := matchSession(rows, id, func(sv SessionView) string { return sv.Key })
	if !errors.Is(err, ErrNotFound) {
		return row, err
	}
	host, launch, peer, splitErr := splitPeerKey(id)
	if !peer {
		launch = id
	}
	if splitErr != nil || uuid.Validate(launch) != nil {
		return nil, err
	}
	return matchExactSession(rows, id, func(sv SessionView) string {
		if sv.Host != host || !sv.Managed || sv.ManagedRunID == "" || sv.State != state.Live ||
			sv.ObservedOnly || sv.Subagent || sv.ManagedLaunchID != launch {
			return ""
		}
		return id
	})
}

func singlePaneTargetLayout(loc TargetLocation, label, muxName string, relay, managed, live bool, width int, paneID, kind, cmd, title string, sess *SessionView, siblings []TargetSibling) TargetLayout {
	return TargetLayout{
		Location: loc, Label: label, Mux: muxName, Relay: relay, Managed: managed, Live: live,
		WindowWidth: width, WindowHeight: 40, ActivePaneID: paneID,
		Panes: []TargetPane{{
			PaneID: paneID, Width: width, Height: 40, Active: true,
			Cmd: cmd, Cwd: sess.Dir, Title: title, Kind: kind,
			SessionID: sess.Key, Harness: sess.Harness, Session: sess,
		}},
		Siblings: siblings,
	}
}

func tmuxDirectionFlag(dir string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(dir)) {
	case "left":
		return "-L", true
	case "right":
		return "-R", true
	case "up":
		return "-U", true
	case "down":
		return "-D", true
	default:
		return "", false
	}
}

func clampResizeAmount(amt int) int {
	if amt <= 0 {
		return 4
	}
	return min(amt, 50)
}

func cycleIndex(i, n int, reverse bool) int {
	if reverse {
		return (i + n - 1) % n
	}
	return (i + 1) % n
}

func tmuxCommandErr(action string, out []byte, err error) error {
	msg := strings.TrimSpace(string(out))
	if isTmuxMissingTarget(msg) {
		return fmt.Errorf("%w: tmux %s (%s)", ErrNotFound, action, msg)
	}
	return fmt.Errorf("tmux %s: %w (%s)", action, err, msg)
}

// SessionTargetLayout resolves a Session to its enclosing live Mux
// Location layout (showing every split pane in that Location), or synthesizes a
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

	matched, matchErr := workspaceSession(snap.Sessions, id)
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
			matched, matchErr = workspaceSession(snap.Sessions, id)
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

	// A Session terminal follows the supervisor, not one arbitrary viewer.
	// Only explicit Location requests should project that Location's splits.
	managed := matched != nil && (matched.Managed || matched.ManagedRunID != "") && matched.State == state.Live
	if !managed && matched != nil && matched.LocationKey != "" {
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
	if !managed && (matched == nil || matched.Host == "") {
		lookupID := id
		if matched != nil {
			lookupID = matched.Key
		}
		p, err := discoverSessionPane(m, s.indexFn(cfg), cfg.HarnessNames(), lookupID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return TargetLayout{}, err
		}
		if isManagedClient(p) {
			return TargetLayout{}, ErrManagedChanged
		}
		if p.Location.IsTarget() {
			return s.buildTargetLayout(ctx, cfg, snap, p.Location, stripCompositePrefix(p.ID))
		}
	}
	if matched == nil {
		return TargetLayout{}, matchErr
	}

	// A Session surface has no native address or mux controls of its own.
	label := cmp.Or(matched.Name, matched.Title, matched.Key)
	paneKind := "agent"
	if matched.Harness == "shell" {
		paneKind = "shell"
	}
	isLive := matched.State == state.Live
	paneID := "dormant:" + matched.Key
	if managed {
		paneID = "managed:" + matched.Key
	} else if isLive && matched.Host != "" {
		paneID = "remote:" + matched.Key
	}
	// A peer without a reported Location does not use the gateway's mux.
	backend := snap.Mux
	if managed || matched.Host != "" {
		backend = matched.Mux
	} else if !isLive && rexSessionOwner(snap, matched.Key) {
		// Retained history identifies the backend, never a live address.
		backend = "rex"
	}
	return singlePaneTargetLayout(TargetLocation{}, label, backend, matched.Host != "" && s.isRelayHost(cfg, matched.Host), managed, isLive, 120, paneID, paneKind, matched.Harness, label, matched, nil), nil
}

// TargetLayout returns the spatial pane layout for a concrete Mux Location.
func (s *Service) TargetLayout(ctx context.Context, loc mux.Location) (TargetLayout, error) {
	if err := ctx.Err(); err != nil {
		return TargetLayout{}, err
	}
	if !loc.IsTarget() {
		return TargetLayout{}, fmt.Errorf("%w: Location requires session_id and window_id", ErrInvalidInput)
	}
	cfg, _, err := s.configAndMux()
	if err != nil {
		return TargetLayout{}, err
	}
	// Rex block IDs survive a foreground process change. A cached snapshot
	// cannot tell which Session (or shell) now owns a tile.
	if isRexTarget(loc) {
		snap, err := s.Snapshot(ctx, ListOptions{IncludeArchived: true})
		if err != nil {
			return TargetLayout{}, err
		}
		return s.buildTargetLayout(ctx, cfg, snap, loc, "")
	}
	snap, err := s.cachedSnapshot(ctx)
	if err != nil {
		return TargetLayout{}, err
	}
	if !slices.ContainsFunc(snap.Locations, func(lv LocationView) bool { return sameTargetLocation(locationFromView(lv), loc) }) {
		if fresh, fErr := s.Snapshot(ctx, ListOptions{IncludeArchived: true}); fErr == nil {
			snap = fresh
		}
	}
	return s.buildTargetLayout(ctx, cfg, snap, loc, "")
}

func (s *Service) buildTargetLayoutForTmux(ctx context.Context, cfg config.Config, snap Snapshot, loc mux.Location, target PaneStreamConfig, preferPaneID string) (TargetLayout, error) {
	rawPanes, err := queryTmuxWindowPanes(ctx, target.TmuxBin, target.Socket, target.SessionID+":"+target.WindowID)
	if err != nil {
		return TargetLayout{}, err
	}
	return s.finishTmuxTargetLayout(cfg, snap, loc, rawPanes, preferPaneID)
}

func (s *Service) finishTmuxTargetLayout(cfg config.Config, snap Snapshot, loc mux.Location, rawPanes []rawTmuxPane, preferPaneID string) (TargetLayout, error) {
	normLoc := loc
	for _, lv := range snap.Locations {
		cand := locationFromView(lv)
		if sameTargetLocation(cand, loc) {
			normLoc = cand
			break
		}
	}
	siblings := collectTargetSiblings(snap.Locations, normLoc)
	label := cmp.Or(normLoc.DisplayPath(), normLoc.Window, normLoc.WindowID, "location")
	if len(rawPanes) == 0 {
		return TargetLayout{}, fmt.Errorf("%w: Location %q is closed", ErrNotFound, label)
	}
	return assembleTmuxTargetLayout(cfg, snap.withTargetViewers(normLoc), normLoc, label, siblings, rawPanes, preferPaneID), nil
}

// A Session has one row in the index but can occupy multiple native panes.
// Supply additional verified viewer placements only to the layout builder,
// never to the Session list or to actions as separate identities.
func (snap Snapshot) withTargetViewers(loc mux.Location) Snapshot {
	sessions := snap.Sessions
	snap.Sessions = slices.Clip(sessions)
	for _, p := range snap.managedPanes {
		if !sameTargetLocation(p.Location, loc) && !(isRexTarget(loc) && p.Location.ParentKey() == loc.ParentKey()) {
			continue
		}
		for i := range sessions {
			sv := &sessions[i]
			if sv.Host != "" || sv.Key != p.SessionID || !sv.Managed || sv.State != state.Live {
				continue
			}
			key := p.Location.Key()
			if sv.PaneID != p.ID || sv.LocationKey != key {
				tile := *sv
				tile.LocationKey, tile.LocationPath, tile.PaneID = key, p.Location.DisplayPath(), p.ID
				snap.Sessions = append(snap.Sessions, tile)
			}
			break
		}
	}
	return snap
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

	if !remote && isTmuxTargetLocation(normLoc) {
		target, err := s.verifiedTmuxTarget(ctx, normLoc, preferPaneID, tmuxLayout)
		if err != nil {
			return TargetLayout{}, err
		}
		return s.buildTargetLayoutForTmux(ctx, cfg, snap, normLoc, target, preferPaneID)
	}
	if !remote {
		snap = snap.withTargetViewers(normLoc)
	}
	if !remote && isRexTarget(normLoc) {
		layout, _, err := readRexTarget(ctx, cfg, snap, normLoc, preferPaneID)
		return layout, err
	}
	siblings := collectTargetSiblings(snap.Locations, normLoc)
	label := cmp.Or(normLoc.DisplayPath(), normLoc.Window, normLoc.WindowID, "location")

	// Other backends and peer reports do not expose split geometry.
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
		inTarget := sv.LocationKey == normLoc.Key() || remote && sv.Managed && slices.Contains(sv.LocationKeys, normLoc.Key())
		if !inTarget || remote && preferPaneID != "" && sv.Key != preferPaneID {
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
	if backend == "tern" || remote && backend == "rex" {
		if chosen == nil && locLive {
			if backend == "rex" {
				return TargetLayout{}, fmt.Errorf("%w: this remote Rex window has no live AgentSwitch Session", ErrInvalidInput)
			}
			return TargetLayout{}, fmt.Errorf("%w: this Tern tab has no live AgentSwitch Session; focus it in Tern from Locations", ErrInvalidInput)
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
		return TargetLayout{}, fmt.Errorf("%w: Location %q is not live", ErrNotFound, label)
	}
	pid := cmp.Or(stripCompositePrefix(chosen.PaneID), chosen.Key)
	kind := "agent"
	if chosen.NonAgent || chosen.Harness == "shell" {
		kind = "shell"
	}
	return singlePaneTargetLayout(
		toTargetLocation(normLoc), label, backend, remote && s.isRelayHost(cfg, chosen.Host),
		chosen.Managed && chosen.State == state.Live, locLive && chosen.State == "live", 100,
		pid, kind, cmp.Or(chosen.Cmd, chosen.Harness), cmp.Or(chosen.Name, chosen.Title, chosen.Cmd, chosen.Key),
		chosen, siblings,
	), nil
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
		return nil, tmuxCommandErr("list-panes "+windowID, out, err)
	}
	return parseTmuxWindowPanes(string(out)), nil
}

func runTmuxActionAndListPanes(ctx context.Context, tmuxBin, socket, windowTarget string, actionArgs []string) ([]rawTmuxPane, error) {
	args := []string{"-u"}
	args = append(args, actionArgs...)
	args = append(args, ";", "list-panes", "-t", windowTarget, "-F", tmuxWindowPanesFormat)
	out, err := tmuxQueryRunner(ctx, tmuxBin, socket, args...)
	if err != nil {
		return nil, tmuxCommandErr(actionArgs[0], out, err)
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
		if sv.NonAgent || sv.Host != "" {
			continue
		}
		if sv.Managed {
			// Even in a different Target, a stale tag cannot stand in for
			// a verified physical viewer.
			byID[sv.ID] = sv
		}
		if sv.LocationKey != "" && sv.LocationKey != loc.Key() {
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

		if rp.Tag != "" && byID[rp.Tag].Managed {
			rp.Tag = ""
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

// TargetActionRequiredScopes is shared by HTTP, WebSocket and local dispatch.
func TargetActionRequiredScopes(opts TargetActionOptions) ([]string, bool) {
	switch opts.Action {
	case "focus_pane", "resize_pane", "zoom_pane", "swap_pane", "next_layout", "next_target", "prev_target":
		return []string{ScopeSessionInteract}, true
	case "close_pane":
		return []string{ScopeSessionInteract, ScopeSessionLifecycle}, true
	case "split_h", "split_v", "new_target":
		h := strings.TrimSpace(opts.Harness)
		resume := opts.Action != "new_target" && opts.Location.ToMux() == (mux.Location{}) && opts.SessionID != ""
		if resume || (h != "" && !strings.EqualFold(h, "shell")) {
			return []string{ScopeSessionInteract, ScopeSessionLifecycle, ScopeLocationWrite}, true
		}
		return []string{ScopeSessionInteract, ScopeLocationWrite}, true
	default:
		return nil, false
	}
}

// TargetAction applies a universal multiplexer action (split, focus, resize,
// zoom, close, swap, layout cycle, new/next/prev target) directly on the
// underlying Layer 2 multiplexer and returns the refreshed TargetLayout.
func (s *Service) TargetAction(ctx context.Context, opts TargetActionOptions) (TargetLayout, error) {
	if err := ctx.Err(); err != nil {
		return TargetLayout{}, err
	}
	if caps, ok := CapabilitiesFromContext(ctx); ok {
		scopes, valid := TargetActionRequiredScopes(opts)
		if !valid {
			return TargetLayout{}, fmt.Errorf("%w: unknown Location action", ErrInvalidInput)
		}
		for _, scope := range scopes {
			if !caps.Has(scope) {
				return TargetLayout{}, fmt.Errorf("%w: Location action %q requires %s scope", ErrForbidden, opts.Action, scope)
			}
		}
	}
	if opts.SessionID != "" {
		if err := localKey(opts.SessionID); err != nil {
			return TargetLayout{}, err
		}
		if _, managed := broker.Lookup(opts.SessionID); managed {
			return TargetLayout{}, managedFocusError(opts.SessionID)
		}
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return TargetLayout{}, err
	}

	loc := opts.Location.ToMux()
	paneID := opts.PaneID
	if isRexTarget(loc) || strings.HasPrefix(strings.TrimPrefix(paneID, "rex::"), "block:") {
		return s.rexTargetAction(ctx, cfg, m, opts)
	}

	// If the user triggers a split on a dormant session, resume it into tmux
	// first so the Target Location becomes real and live.
	if loc == (mux.Location{}) && opts.SessionID != "" && (opts.Action == "split_h" || opts.Action == "split_v") {
		loc, paneID, err = s.resumeDormantTargetForSplit(ctx, cfg, m, opts.SessionID)
		if err != nil {
			return TargetLayout{}, err
		}
	}

	access := tmuxWholeWindow
	if opts.Action == "focus_pane" && opts.Direction == "" && paneID != "" {
		access = tmuxExactPane
	}
	target, err := verifiedTmuxTargetWithMux(ctx, m, loc, paneID, access, false)
	if err != nil {
		return TargetLayout{}, err
	}

	switch opts.Action {
	case "split_h", "split_v":
		return s.execTmuxSplitAction(ctx, cfg, m, loc, target, opts)
	case "focus_pane", "resize_pane", "zoom_pane", "swap_pane", "next_layout":
		return s.execTmuxGeometryAction(ctx, cfg, loc, target, opts)
	case "close_pane":
		return s.execTmuxClosePane(ctx, cfg, loc, target)
	case "new_target":
		return s.execTmuxNewTarget(ctx, cfg, loc, target, opts)
	case "next_target", "prev_target":
		return s.execTmuxCycleTarget(ctx, cfg, loc, target, opts.Action == "prev_target")
	default:
		return TargetLayout{}, fmt.Errorf("%w: unknown Location action %q", ErrInvalidInput, opts.Action)
	}
}

func (s *Service) resumeDormantTargetForSplit(ctx context.Context, cfg config.Config, m mux.Multiplexer, sessionID string) (mux.Location, string, error) {
	if !slices.Contains(mux.ActiveMembers(m, cfg), "tmux") {
		return mux.Location{}, "", ErrNoMux
	}
	snap, err := s.Snapshot(ctx, ListOptions{IncludeArchived: true})
	if err != nil {
		return mux.Location{}, "", err
	}
	if slices.ContainsFunc(snap.Sessions, func(sv SessionView) bool {
		return sv.Key == sessionID && (sv.Managed || sv.ManagedRunID != "")
	}) {
		return mux.Location{}, "", managedFocusError(sessionID)
	}
	if rexSessionOwner(snap, sessionID) {
		return mux.Location{}, "", fmt.Errorf("%w: select a live Rex Location before splitting", ErrInvalidInput)
	}
	if err := s.Resume(ctx, ResumeOptions{ID: sessionID, NoFocus: true, tmuxViewer: true}); err != nil {
		return mux.Location{}, "", err
	}
	sess, sessions, err := s.resolveLocalSession(cfg, sessionID)
	if err != nil {
		return mux.Location{}, "", err
	}
	var loc mux.Location
	var paneID string
	timedOut, err := pollUntil(ctx, 3*time.Second, 80*time.Millisecond, func(context.Context) (bool, error) {
		p, err := discoverSessionPane(m, sessions, cfg.HarnessNames(), sess.ID)
		if err != nil {
			return false, err
		}
		if p.Location.IsTarget() {
			loc, paneID = p.Location, stripCompositePrefix(p.ID)
			return true, nil
		}
		return false, nil
	})
	if timedOut {
		if ctx.Err() != nil {
			return mux.Location{}, "", ctx.Err()
		}
		return mux.Location{}, "", nil
	}
	return loc, paneID, err
}

func (s *Service) execTmuxSplitAction(ctx context.Context, cfg config.Config, m mux.Multiplexer, loc mux.Location, target PaneStreamConfig, opts TargetActionOptions) (TargetLayout, error) {
	flag := "-h"
	if opts.Action == "split_v" {
		flag = "-v"
	}
	targetPane := cmp.Or(target.PaneID, target.WindowID)
	args := []string{"split-window", flag, "-P", "-F", "#{pane_id}", "-t", targetPane}
	dir := config.ExpandHome(strings.TrimSpace(opts.Dir))
	if !config.DirExists(dir) {
		dir = ""
	}
	cwd := cmp.Or(dir, "#{pane_current_path}")
	newSessionTag := ""
	launchKey := ""
	var trackRoute bool
	if hName := strings.TrimSpace(opts.Harness); hName != "" && !strings.EqualFold(hName, "shell") {
		h, ok := lookupHarness(cfg.Harnesses, hName)
		if !ok {
			return TargetLayout{}, fmt.Errorf("%w: unknown harness %q", ErrInvalidInput, hName)
		}
		newSessionTag = uuid.NewString()
		launchDir := cmp.Or(dir, ".")
		launch, cmdErr := buildLaunchCommand(ctx, cfg, h, harness.LaunchPlanOptions{
			Dir: launchDir, NewID: newSessionTag, Model: opts.Model, Yolo: opts.Yolo,
		}, true)
		if cmdErr != nil {
			return TargetLayout{}, cmdErr
		}
		if err := adopt.RecordLaunchHandle(newSessionTag, h); err != nil {
			return TargetLayout{}, err
		}
		trackRoute = launch.trackRoute
		launchKey = launch.key
		if launch.dir != launchDir {
			cwd = launch.dir
		}
		args = append(args, "-c", cwd, launch.command)
	} else {
		args = append(args, "-c", cwd)
	}

	out, runErr := tmuxQueryRunner(ctx, target.TmuxBin, target.Socket, args...)
	if runErr != nil {
		return TargetLayout{}, fmt.Errorf("tmux split-window: %w (%s)", runErr, strings.TrimSpace(string(out)))
	}

	preferPane := target.PaneID
	createdPane := strings.TrimSpace(string(out))
	if createdPane != "" {
		preferPane = createdPane
		if newSessionTag != "" {
			_, _ = tmuxQueryRunner(ctx, target.TmuxBin, target.Socket, "set-option", "-p", "-t", createdPane, "@ax_session", newSessionTag)
		}
	}
	if trackRoute {
		if _, _, err := waitForRoutedLaunchOwner(ctx, m, newSessionTag, createdPane, launchKey, false); err != nil {
			return TargetLayout{}, err
		}
	}
	s.NotifyRefresh()
	var (
		snap Snapshot
		err  error
	)
	if trackRoute {
		// The cached layout can still contain the transient native pane.
		snap, err = s.Snapshot(ctx, ListOptions{IncludeArchived: true})
	} else {
		snap, err = s.cachedSnapshot(ctx)
	}
	if err != nil {
		return TargetLayout{}, err
	}
	return s.buildTargetLayoutForTmux(ctx, cfg, snap, loc, target, preferPane)
}

func buildTmuxGeometryAction(opts TargetActionOptions, target PaneStreamConfig) (args []string, label string, preferPane string, err error) {
	paneID := target.PaneID
	targetPane := cmp.Or(paneID, target.WindowID)
	preferPane = paneID

	switch opts.Action {
	case "focus_pane":
		if dirFlag, ok := tmuxDirectionFlag(opts.Direction); ok {
			return []string{"select-pane", "-t", targetPane, dirFlag}, "select-pane", "", nil
		}
		if paneID == "" {
			return nil, "", "", fmt.Errorf("%w: pane_id or direction is required", ErrInvalidInput)
		}
		if opts.Direction != "" {
			preferPane = ""
		}
		return []string{"select-pane", "-t", paneID}, "select-pane", preferPane, nil

	case "resize_pane":
		dirFlag, ok := tmuxDirectionFlag(opts.Direction)
		if !ok {
			return nil, "", "", fmt.Errorf("%w: resize direction must be left, right, up, or down", ErrInvalidInput)
		}
		return []string{"resize-pane", "-t", targetPane, dirFlag, strconv.Itoa(clampResizeAmount(opts.Amount))}, "resize-pane", preferPane, nil

	case "zoom_pane":
		return []string{"resize-pane", "-Z", "-t", targetPane}, "zoom", preferPane, nil

	case "swap_pane":
		flag := "-D"
		if strings.ToLower(strings.TrimSpace(opts.Direction)) == "up" {
			flag = "-U"
		}
		return []string{"swap-pane", "-t", targetPane, flag}, "swap-pane", "", nil

	case "next_layout":
		return []string{"next-layout", "-t", target.WindowID}, "next-layout", "", nil

	default:
		return nil, "", "", fmt.Errorf("%w: unknown Location action %q", ErrInvalidInput, opts.Action)
	}
}

func (s *Service) execTmuxGeometryAction(ctx context.Context, cfg config.Config, loc mux.Location, target PaneStreamConfig, opts TargetActionOptions) (TargetLayout, error) {
	actionArgs, label, preferPane, err := buildTmuxGeometryAction(opts, target)
	if err != nil {
		return TargetLayout{}, err
	}
	windowTarget := target.SessionID + ":" + target.WindowID
	var (
		batchedPanes    []rawTmuxPane
		hasBatchedPanes bool
	)
	if canBatchTmuxQueries() {
		raw, bErr := runTmuxActionAndListPanes(ctx, target.TmuxBin, target.Socket, windowTarget, actionArgs)
		if bErr != nil {
			return TargetLayout{}, bErr
		}
		batchedPanes = raw
		hasBatchedPanes = true
	} else if out, runErr := tmuxQueryRunner(ctx, target.TmuxBin, target.Socket, actionArgs...); runErr != nil {
		return TargetLayout{}, fmt.Errorf("tmux %s: %w (%s)", label, runErr, strings.TrimSpace(string(out)))
	}

	snap, err := s.cachedSnapshot(ctx)
	if err != nil {
		return TargetLayout{}, err
	}
	if hasBatchedPanes {
		return s.finishTmuxTargetLayout(cfg, snap, loc, batchedPanes, preferPane)
	}
	return s.buildTargetLayoutForTmux(ctx, cfg, snap, loc, target, preferPane)
}

func (s *Service) execTmuxClosePane(ctx context.Context, cfg config.Config, loc mux.Location, target PaneStreamConfig) (TargetLayout, error) {
	if target.PaneID == "" {
		return TargetLayout{}, fmt.Errorf("%w: pane_id is required to close a pane", ErrInvalidInput)
	}
	if out, runErr := tmuxQueryRunner(ctx, target.TmuxBin, target.Socket, "kill-pane", "-t", target.PaneID); runErr != nil {
		return TargetLayout{}, fmt.Errorf("tmux kill-pane: %w (%s)", runErr, strings.TrimSpace(string(out)))
	}
	s.NotifyRefresh()
	snap, err := s.cachedSnapshot(ctx)
	if err != nil {
		return TargetLayout{}, err
	}
	layout, err := s.buildTargetLayoutForTmux(ctx, cfg, snap, loc, target, "")
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return TargetLayout{Location: toTargetLocation(loc), Mux: "tmux", Closed: true}, nil
		}
		return TargetLayout{}, err
	}
	return layout, nil
}

func (s *Service) execTmuxNewTarget(ctx context.Context, cfg config.Config, loc mux.Location, target PaneStreamConfig, opts TargetActionOptions) (TargetLayout, error) {
	args := []string{"new-window", "-d", "-P", "-F", "#{session_id}\t#{session_name}\t#{window_id}\t#{window_name}\t#{pane_id}", "-t", target.SessionID}
	if dir := config.ExpandHome(strings.TrimSpace(opts.Dir)); dir != "" && config.DirExists(dir) {
		args = append(args, "-c", dir)
	}
	out, runErr := tmuxQueryRunner(ctx, target.TmuxBin, target.Socket, args...)
	if runErr != nil {
		return TargetLayout{}, fmt.Errorf("tmux new-window: %w (%s)", runErr, strings.TrimSpace(string(out)))
	}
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
	preferPane := target.PaneID
	if len(parts) == 5 {
		preferPane = parts[4]
	}
	newTarget := target
	newTarget.SessionID = newLoc.SessionID
	newTarget.WindowID = newLoc.WindowID
	newTarget.PaneID = preferPane

	s.NotifyRefresh()
	snap, err := s.cachedSnapshot(ctx)
	if err != nil {
		return TargetLayout{}, err
	}
	layout, err := s.buildTargetLayoutForTmux(ctx, cfg, snap, newLoc, newTarget, preferPane)
	if err == nil {
		if liveSibs := queryLiveTmuxSiblings(ctx, target.TmuxBin, target.Socket, newLoc, snap.Locations); len(liveSibs) > 0 {
			layout.Siblings = liveSibs
		}
	}
	return layout, err
}

func (s *Service) execTmuxCycleTarget(ctx context.Context, cfg config.Config, loc mux.Location, target PaneStreamConfig, prev bool) (TargetLayout, error) {
	snap, err := s.cachedSnapshot(ctx)
	if err != nil {
		return TargetLayout{}, err
	}
	sibs := queryLiveTmuxSiblings(ctx, target.TmuxBin, target.Socket, loc, snap.Locations)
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
	curIdx := max(0, slices.IndexFunc(sibs, func(sb TargetSibling) bool { return sb.Active }))
	nextIdx := cycleIndex(curIdx, len(sibs), prev)
	nextLoc := sibs[nextIdx].Location.ToMux()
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
}

func atoiSafe(s string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(s))
	return n
}

func isShellCmd(cmd string) bool {
	cmd = strings.TrimSpace(cmd)
	return cmd == "" || mux.IsInteractiveShell(filepath.Base(cmd))
}
