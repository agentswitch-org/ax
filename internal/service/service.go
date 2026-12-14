// Package service exposes AX's core session, location, search, and adapter
// operations as a pure Go service without CLI flag parsing, stdout formatting,
// or process exits. Both the HTTP/SSE API (`ax serve`) and MCP server (`ax mcp`)
// build directly on this package.
package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/build"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/convert"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/metrics"
	"github.com/agentswitch-org/ax/internal/models"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/search"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/google/uuid"
)

var (
	ErrNotFound     = errors.New("session not found")
	ErrAmbiguousID  = errors.New("session id prefix is ambiguous")
	ErrInvalidInput = errors.New("invalid request")
	ErrNoMux        = errors.New("no active multiplexer")
)

// PermissionToggleFunc applies a YOLO permission mode change ("on" or "off")
// using the caller's full harness runtime (e.g., Codex control socket or staged
// relaunch). When nil, Service falls back to external adapter setPermissionMode.
type PermissionToggleFunc func(ctx context.Context, cfg config.Config, m mux.Multiplexer, s session.Session, mode string) error

// Options configures a Service instance. All fields are optional and default to
// local config.Load, auto-detected mux.New, and a 1.5s live event poll cadence.
type Options struct {
	LoadConfig     func() (config.Config, error)
	Mux            mux.Multiplexer
	IndexSessions  func(config.Config) []session.Session
	SetPermissions PermissionToggleFunc
	PollInterval   time.Duration
}

type sessionLockEntry struct {
	mu   sync.Mutex
	refs int
}

// Service provides goroutine-safe access to AX sessions, locations, search,
// turns, metrics, adapters, and live event streaming.
type Service struct {
	loadCfg   func() (config.Config, error)
	fixedMux  mux.Multiplexer
	indexFn   func(config.Config) []session.Session
	permFn    PermissionToggleFunc
	pollEvery time.Duration

	hubMu       sync.Mutex
	subs        map[chan Event]struct{}
	stopPol     context.CancelFunc
	last        *Snapshot
	pollRunning bool
	pollDirty   bool

	sessLockMu sync.Mutex
	sessLocks  map[string]*sessionLockEntry
}

// lockSession serializes concurrent mutating operations targeting the same
// Session ID (e.g., simultaneous resume, YOLO relaunch, send, move, or kill
// from multiple browser clients) while keeping distinct Sessions parallel.
func (s *Service) lockSession(id string) func() {
	if id == "" {
		return func() {}
	}
	s.sessLockMu.Lock()
	if s.sessLocks == nil {
		s.sessLocks = map[string]*sessionLockEntry{}
	}
	e, ok := s.sessLocks[id]
	if !ok {
		e = &sessionLockEntry{}
		s.sessLocks[id] = e
	}
	e.refs++
	s.sessLockMu.Unlock()

	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		s.sessLockMu.Lock()
		e.refs--
		if e.refs == 0 {
			delete(s.sessLocks, id)
		}
		s.sessLockMu.Unlock()
	}
}

// New constructs a Service with the supplied options.
func New(opts Options) *Service {
	loadCfg := opts.LoadConfig
	if loadCfg == nil {
		loadCfg = config.Load
	}
	indexFn := opts.IndexSessions
	if indexFn == nil {
		indexFn = session.Index
	}
	pollEvery := opts.PollInterval
	if pollEvery <= 0 {
		pollEvery = 1500 * time.Millisecond
	}
	return &Service{
		loadCfg:   loadCfg,
		fixedMux:  opts.Mux,
		indexFn:   indexFn,
		permFn:    opts.SetPermissions,
		pollEvery: pollEvery,
		subs:      map[chan Event]struct{}{},
	}
}

func (s *Service) configAndMux() (config.Config, mux.Multiplexer, error) {
	cfg, err := s.loadCfg()
	if err != nil {
		return config.Config{}, nil, err
	}
	harness.SetConfiguredAdapters(cfg.Adapters)
	mux.SetConfiguredAdapters(cfg.Adapters)
	m := s.fixedMux
	if m == nil {
		m = mux.NewForConfig(cfg)
	}
	return cfg, m, nil
}

// ListOptions filters a Snapshot query.
type ListOptions struct {
	IncludeArchived bool
	Harness         string
	State           string // "live", "working", "waiting", "dormant", or ""
	LocationKey     string
}

// SessionView is the stable API representation of a Session with live runtime
// state, cost/context estimates, and Location ownership.
type SessionView struct {
	session.Details
	Host         string    `json:"host,omitempty"`
	LivePane     string    `json:"live_pane,omitempty"`
	Effort       string    `json:"effort,omitempty"`
	Created      time.Time `json:"created,omitzero"`
	LastOpened   time.Time `json:"last_opened,omitzero"`
	State        string    `json:"state"`
	Activity     string    `json:"activity"`
	DisplayPhase string    `json:"display_phase"`
	Waiting      string    `json:"waiting,omitempty"`
	Yolo         bool      `json:"yolo,omitempty"`
	Done         bool      `json:"done,omitempty"`
	Failed       bool      `json:"failed,omitempty"`
	DirExists    bool      `json:"dir_exists"`
	CtxPct       int       `json:"ctx_pct,omitempty"`
	LocationKey  string    `json:"location_key,omitempty"`
	LocationPath string    `json:"location_path,omitempty"`
	PaneID       string    `json:"pane_id,omitempty"`
	Locator      string    `json:"locator,omitempty"`
}

// LocationView describes a Layer-2 Location (live or retained closed history).
type LocationView struct {
	Key         string   `json:"key"`
	ParentKey   string   `json:"parent_key"`
	Instance    string   `json:"instance,omitempty"`
	SessionID   string   `json:"session_id,omitempty"`
	Session     string   `json:"session,omitempty"`
	WindowID    string   `json:"window_id,omitempty"`
	Window      string   `json:"window,omitempty"`
	DisplayName string   `json:"display_name"`
	DisplayPath string   `json:"display_path"`
	Live        bool     `json:"live"`
	Origin      bool     `json:"origin,omitempty"`
	ShellOnly   bool     `json:"shell_only,omitempty"`
	Agents      []string `json:"agents,omitempty"`
	Latest      []string `json:"latest,omitempty"`
	Dirs        []string `json:"dirs,omitempty"`
}

// Snapshot is a complete point-in-time view of AX sessions and Layer-2 Locations.
type Snapshot struct {
	GeneratedAt     time.Time            `json:"generated_at"`
	Version         string               `json:"version"`
	Mux             string               `json:"mux"`
	MuxActive       bool                 `json:"mux_active"`
	ActiveMuxes     []string             `json:"active_muxes,omitempty"`
	Scope           string               `json:"scope,omitempty"`
	OriginPath      string               `json:"origin_path,omitempty"`
	Layout          string               `json:"layout,omitempty"`
	DefaultLocation string               `json:"default_location,omitempty"`
	Columns         []string             `json:"columns,omitempty"`
	ColWidths       map[string]int       `json:"col_widths,omitempty"`
	Harnesses       []string             `json:"harnesses,omitempty"`
	Hosts           []string             `json:"hosts,omitempty"`
	Keys            map[string][]string  `json:"keys,omitempty"`
	Controls        mux.LocationControls `json:"controls"`
	Sessions        []SessionView        `json:"sessions"`
	Locations       []LocationView       `json:"locations"`
}

// Snapshot loads sessions and mux inventory in parallel and merges runtime
// state, Locations, and model cost/context metrics.
func (s *Service) Snapshot(ctx context.Context, opts ListOptions) (Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return Snapshot{}, err
	}

	var sessions []session.Session
	var preInv *mux.Inventory
	var preInvErr error
	inspector, hasInspector := m.(mux.Inspector)
	var wg sync.WaitGroup
	wg.Go(func() {
		sessions = s.indexFn(cfg)
	})
	if hasInspector && m.Active() {
		wg.Go(func() {
			inv, invErr := inspector.Inventory()
			preInv, preInvErr = &inv, invErr
		})
	}
	wg.Wait()

	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}

	sessions, locators, inv, _ := adopt.DiscoverWithInventory(m, sessions, cfg.HarnessNames(), preInv, preInvErr)

	panePIDs := map[string]int{}
	paneBySession := map[string]mux.Pane{}
	if inv != nil {
		for id, p := range inv.LiveSessions {
			paneBySession[id] = p
			if p.PID > 0 {
				panePIDs[id] = p.PID
			}
		}
	}
	runtimes := state.ComputeWithOwners(sessions, locators, panePIDs)
	db := models.Load()

	// Remember and merge live + retained closed Locations.
	var locViews []LocationView
	var scope, originPath string
	if inv != nil && inv.Scope != "" {
		scope = inv.Scope
		if inv.Origin.IsTarget() {
			originPath = inv.Origin.DisplayPath()
		}
		panesByLoc := map[string][]mux.Pane{}
		for _, p := range inv.Panes {
			if p.Location.IsTarget() {
				lk := p.Location.Key()
				panesByLoc[lk] = append(panesByLoc[lk], p)
			}
		}
		allLocs, remErr := mux.RememberLocations(*inv)
		if remErr != nil {
			allLocs = inv.Windows
		}
		originKey := inv.Origin.Key()
		locKeys := make([]string, 0, len(allLocs))
		for k := range allLocs {
			locKeys = append(locKeys, k)
		}
		sort.Strings(locKeys)
		for _, k := range locKeys {
			rec := allLocs[k]
			_, isLive := inv.Windows[k]
			shellOnly := false
			if isLive && rec.IsTarget() {
				ps := panesByLoc[k]
				if len(ps) > 0 {
					shellOnly = true
					for _, p := range ps {
						if !p.Shell() || p.SessionID != "" {
							shellOnly = false
							break
						}
					}
				}
			}
			locViews = append(locViews, LocationView{
				Key:         k,
				ParentKey:   rec.ParentKey(),
				Instance:    rec.Instance,
				SessionID:   rec.SessionID,
				Session:     rec.Session,
				WindowID:    rec.WindowID,
				Window:      rec.Window,
				DisplayName: rec.DisplayName(),
				DisplayPath: rec.DisplayPath(),
				Live:        isLive,
				Origin:      originKey != "" && k == originKey,
				ShellOnly:   shellOnly,
				Agents:      slices.Clone(rec.Agents),
				Latest:      slices.Clone(rec.Latest),
				Dirs:        slices.Clone(rec.Dirs),
			})
		}
	}

	// Build enriched SessionViews.
	views := make([]SessionView, 0, len(sessions))
	for _, sess := range sessions {
		if !opts.IncludeArchived && sess.Archived {
			continue
		}
		if opts.Harness != "" && !strings.EqualFold(sess.Harness, opts.Harness) {
			continue
		}
		key := session.Key(sess)
		rt := runtimes[key]
		if sess.LivePane != "" {
			rt.State = state.Live
			rt.DirExists = sess.Dir == "" || config.DirExists(sess.Dir)
		}
		phase := state.DisplayPhase(rt)
		switch strings.ToLower(opts.State) {
		case "live":
			if rt.State != state.Live {
				continue
			}
		case "working":
			if rt.State != state.Live || rt.Activity != state.Working {
				continue
			}
		case "waiting":
			if rt.Waiting == "" {
				continue
			}
		case "dormant":
			if rt.State == state.Live {
				continue
			}
		}

		sv := SessionView{
			Details:      sess.Details,
			Host:         sess.Host,
			LivePane:     sess.LivePane,
			Effort:       sess.Effort,
			Created:      sess.Created,
			LastOpened:   sess.LastOpened,
			State:        rt.State,
			Activity:     rt.Activity,
			DisplayPhase: phase,
			Waiting:      rt.Waiting,
			Yolo:         rt.Yolo,
			Done:         rt.Done,
			Failed:       rt.Failed,
			DirExists:    rt.DirExists,
			Locator:      locators[key],
		}
		if p, ok := paneBySession[sess.ID]; ok {
			sv.PaneID = p.ID
			if p.Location.IsTarget() {
				sv.LocationKey = p.Location.Key()
				sv.LocationPath = p.Location.DisplayPath()
			}
		}
		if opts.LocationKey != "" && sv.LocationKey != opts.LocationKey {
			continue
		}
		if cost := view.Cost(sess, db); cost >= 0 {
			sv.Cost = cost
			sv.HasCost = true
		}
		if sess.CtxTok > 0 {
			win := sess.CtxWindow
			if win <= 0 {
				if h, ok := lookupHarness(cfg.Harnesses, sess.Harness); ok && h.ContextWindows[sess.Model] > 0 {
					win = h.ContextWindows[sess.Model]
				} else if info, ok := db[sess.Model]; ok && info.Context > 0 {
					win = info.Context
				}
			}
			if win > 0 {
				sv.CtxPct = min(100, (sess.CtxTok*100)/win)
			}
		}
		views = append(views, sv)
	}

	sort.SliceStable(views, func(i, j int) bool {
		// Live sessions first, then waiting/working, then most recent activity.
		li, lj := views[i].State == state.Live, views[j].State == state.Live
		if li != lj {
			return li
		}
		wi, wj := views[i].Waiting != "", views[j].Waiting != ""
		if wi != wj {
			return wi
		}
		if !views[i].Last.Equal(views[j].Last) {
			return views[i].Last.After(views[j].Last)
		}
		return views[i].ID < views[j].ID
	})

	muxName := mux.EffectiveMuxName(cfg)
	resolvedCols, resolvedWidths := resolveColumnLayout(cfg)
	harnessList := make([]string, 0, len(cfg.Harnesses))
	for _, h := range cfg.Harnesses {
		harnessList = append(harnessList, h.Name)
	}
	km := keys.Build(cfg.Keys)
	keyMap := make(map[string][]string, len(keys.Defs))
	for _, d := range keys.Defs {
		if ks := km.Keys(d.Action); len(ks) > 0 {
			keyMap[string(d.Action)] = ks
		}
	}
	layout := cfg.Layout
	if layout == "" {
		layout = "stacked"
	}
	defLoc := cfg.DefaultLocation
	if defLoc == "" {
		defLoc = "live"
	}
	return Snapshot{
		GeneratedAt:     time.Now().UTC(),
		Version:         build.Display(),
		Mux:             muxName,
		MuxActive:       m != nil && m.Active(),
		ActiveMuxes:     mux.ActiveMembers(m, cfg),
		Scope:           scope,
		OriginPath:      originPath,
		Layout:          layout,
		DefaultLocation: defLoc,
		Columns:         resolvedCols,
		ColWidths:       resolvedWidths,
		Harnesses:       harnessList,
		Hosts:           configuredHostNames(cfg),
		Keys:            keyMap,
		Controls:        mux.Controls(muxName),
		Sessions:        views,
		Locations:       locViews,
	}, nil
}

func (s *Service) resolveSession(cfg config.Config, id string) (session.Session, []session.Session, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return session.Session{}, nil, fmt.Errorf("%w: empty session id", ErrInvalidInput)
	}
	sessions := s.indexFn(cfg)
	var prefixMatches []session.Session
	for _, sess := range sessions {
		if sess.ID == id || session.Key(sess) == id {
			return sess, sessions, nil
		}
		if strings.HasPrefix(sess.ID, id) {
			prefixMatches = append(prefixMatches, sess)
		}
	}
	if len(prefixMatches) == 1 {
		return prefixMatches[0], sessions, nil
	}
	if len(prefixMatches) > 1 {
		return session.Session{}, sessions, fmt.Errorf("%w: %q matches %d sessions", ErrAmbiguousID, id, len(prefixMatches))
	}
	return session.Session{}, sessions, fmt.Errorf("%w: %q", ErrNotFound, id)
}

// Turns returns recent conversation turns for the specified Session.
func (s *Service) Turns(ctx context.Context, id string, limit int, includeTools bool) ([]session.Turn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 500 {
		limit = 500
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return nil, err
	}
	if !adopt.IsNativeID(id) {
		if sess, _, resErr := s.resolveSession(cfg, id); resErr == nil {
			format := cmp.Or(sess.Format, sess.Harness)
			return session.RecentTextForSession(format, sess.ID, sess.File, limit, includeTools), nil
		}
	}
	// Live unlinked pane or newly launched session before its first saved turn.
	// Emit role="screen" explicitly so callers never mistake a raw terminal
	// capture for a harness assistant transcript turn.
	if m != nil && m.Active() {
		if p, ok := findLivePaneByTagOrNative(m, cfg.HarnessNames(), id); ok {
			if reader, ok := m.(mux.ScreenReader); ok {
				if screen, rErr := reader.ReadScreen(p.Target()); rErr == nil {
					text := cleanScreenForChat(screen)
					if text != "" {
						return []session.Turn{{Role: "screen", Text: text}}, nil
					}
				}
			}
			return []session.Turn{}, nil
		}
	}
	return nil, fmt.Errorf("%w: session %q", ErrNotFound, id)
}

// cleanScreenForChat trims pure TUI divider/box-drawing chrome and collapses
// blank runs so unlinked live panes read cleanly inside the AX Chat view.
func cleanScreenForChat(raw string) string {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(lines))
	prevBlank := true
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || isPureRuleLine(trimmed) {
			if !prevBlank {
				out = append(out, "")
				prevBlank = true
			}
			continue
		}
		out = append(out, strings.TrimRight(line, " \t"))
		prevBlank = false
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func isPureRuleLine(s string) bool {
	if s == "" {
		return true
	}
	for _, r := range s {
		switch r {
		case ' ', '\t', '─', '━', '═', '┄', '┅', '┈', '┉', '┌', '┐', '└', '┘', '╭', '╮', '╰', '╯', '├', '┤', '┬', '┴', '┼', '│', '┃', '-', '_', '=', '~':
		default:
			return false
		}
	}
	return true
}

// SearchHit describes a full-text or metadata match for a Session.
type SearchHit struct {
	ID      string `json:"id"`
	Harness string `json:"harness"`
	Title   string `json:"title"`
	Name    string `json:"name,omitempty"`
	Dir     string `json:"dir,omitempty"`
	Matches int    `json:"matches"`
	Lines   []int  `json:"lines,omitempty"`
}

// Search searches session transcripts, titles, names, and directories.
func (s *Service) Search(ctx context.Context, query string, limit int) ([]SearchHit, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 50
	}
	cfg, _, err := s.configAndMux()
	if err != nil {
		return nil, err
	}
	sessions := s.indexFn(cfg)
	var files []string
	byFile := map[string]session.Session{}
	for _, sess := range sessions {
		if sess.File != "" {
			files = append(files, sess.File)
			byFile[sess.File] = sess
		}
	}
	fileHits := search.New(cfg).Matches(query, files, 5)
	qLower := strings.ToLower(query)

	hitsByID := map[string]SearchHit{}
	for f, lines := range fileHits {
		if sess, ok := byFile[f]; ok {
			hitsByID[sess.ID] = SearchHit{
				ID:      sess.ID,
				Harness: sess.Harness,
				Title:   sess.Title,
				Name:    sess.Name,
				Dir:     sess.Dir,
				Matches: len(lines),
				Lines:   lines,
			}
		}
	}
	for _, sess := range sessions {
		if _, exists := hitsByID[sess.ID]; exists {
			continue
		}
		if strings.Contains(strings.ToLower(sess.Title), qLower) ||
			strings.Contains(strings.ToLower(sess.Name), qLower) ||
			strings.Contains(strings.ToLower(sess.Dir), qLower) ||
			strings.Contains(strings.ToLower(sess.ID), qLower) {
			hitsByID[sess.ID] = SearchHit{
				ID:      sess.ID,
				Harness: sess.Harness,
				Title:   sess.Title,
				Name:    sess.Name,
				Dir:     sess.Dir,
				Matches: 1,
			}
		}
	}

	out := make([]SearchHit, 0, len(hitsByID))
	for _, h := range hitsByID {
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Matches != out[j].Matches {
			return out[i].Matches > out[j].Matches
		}
		return out[i].ID < out[j].ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// LocationsView bundles live + retained closed Locations with mux metadata.
type LocationsView struct {
	Mux       string               `json:"mux"`
	MuxActive bool                 `json:"mux_active"`
	Controls  mux.LocationControls `json:"controls"`
	Locations []LocationView       `json:"locations"`
}

// Locations returns the current Layer-2 Location tree.
func (s *Service) Locations(ctx context.Context) (LocationsView, error) {
	snap, err := s.Snapshot(ctx, ListOptions{IncludeArchived: true})
	if err != nil {
		return LocationsView{}, err
	}
	return LocationsView{
		Mux:       snap.Mux,
		MuxActive: snap.MuxActive,
		Controls:  snap.Controls,
		Locations: snap.Locations,
	}, nil
}

// BuiltinHarnessInfo describes a built-in vertical harness adapter.
type BuiltinHarnessInfo struct {
	Name         string               `json:"name"`
	Format       string               `json:"format"`
	Capabilities []adapter.Capability `json:"capabilities"`
}

// ExternalAdapterInfo describes a configured external JSON-RPC adapter.
type ExternalAdapterInfo struct {
	Name      string   `json:"name"`
	Kind      string   `json:"kind"`
	Enabled   bool     `json:"enabled"`
	Exec      []string `json:"exec"`
	TimeoutMS int      `json:"timeout_ms,omitempty"`
}

// AdaptersView reports all built-in and configured adapters.
type AdaptersView struct {
	BuiltinHarnesses []BuiltinHarnessInfo  `json:"builtin_harnesses"`
	BuiltinMuxes     []string              `json:"builtin_muxes"`
	External         []ExternalAdapterInfo `json:"external"`
}

// Adapters returns built-in harness/mux adapters and configured external plugins.
func (s *Service) Adapters(ctx context.Context) (AdaptersView, error) {
	if err := ctx.Err(); err != nil {
		return AdaptersView{}, err
	}
	cfg, _, err := s.configAndMux()
	if err != nil {
		return AdaptersView{}, err
	}
	out := AdaptersView{
		BuiltinMuxes: mux.BuiltinNames(),
		External:     make([]ExternalAdapterInfo, 0, len(cfg.Adapters)),
	}
	for _, b := range harness.Builtins() {
		out.BuiltinHarnesses = append(out.BuiltinHarnesses, BuiltinHarnessInfo{
			Name:         b.Name(),
			Format:       b.Format(),
			Capabilities: b.Capabilities(),
		})
	}
	for _, a := range cfg.Adapters {
		out.External = append(out.External, ExternalAdapterInfo{
			Name:      a.Name,
			Kind:      a.Kind,
			Enabled:   a.IsEnabled(),
			Exec:      a.Exec,
			TimeoutMS: a.TimeoutMS,
		})
	}
	return out, nil
}

// Metrics returns per-session token, duration, and cost metrics.
func (s *Service) Metrics(ctx context.Context) (metrics.Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return metrics.Snapshot{}, err
	}
	cfg, _, err := s.configAndMux()
	if err != nil {
		return metrics.Snapshot{}, err
	}
	return metrics.Build(cfg, models.Load()), nil
}

// Focus switches the active multiplexer to the running Target owning session id.
func (s *Service) Focus(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return err
	}
	if m == nil || !m.Active() {
		return ErrNoMux
	}
	if adopt.IsNativeID(id) {
		return adopt.FocusNative(m, id, cfg.HarnessNames())
	}
	sess, sessions, err := s.resolveSession(cfg, id)
	if err != nil {
		return err
	}
	_, locators, inv, err := adopt.Discover(m, sessions, cfg.HarnessNames())
	if err != nil {
		return err
	}
	key := session.Key(sess)
	win := ""
	if inv != nil {
		if p, ok := inv.LiveSessions[key]; ok {
			win = p.Target()
		}
	}
	if win == "" {
		win = locators[key]
	}
	if win == "" {
		return fmt.Errorf("%w: session %q is not running in %s", ErrNotFound, sess.ID, mux.EffectiveMuxName(cfg))
	}
	return m.Focus(win)
}

// ResumeOptions controls resuming a saved Session inside the active multiplexer.
type ResumeOptions struct {
	ID      string `json:"id"`
	Yolo    bool   `json:"yolo,omitempty"`
	Args    string `json:"args,omitempty"`
	NoFocus bool   `json:"no_focus,omitempty"`
}

// Resume focuses a running Session or opens its native resume command in the mux.
func (s *Service) Resume(ctx context.Context, opts ResumeOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return err
	}
	if m == nil || !m.Active() || !m.HasWindows() {
		return ErrNoMux
	}
	sess, sessions, err := s.resolveSession(cfg, opts.ID)
	if err != nil {
		return err
	}
	unlock := s.lockSession(sess.ID)
	defer unlock()
	return s.resumeUnlocked(ctx, cfg, m, sess, sessions, opts)
}

func (s *Service) resumeUnlocked(ctx context.Context, cfg config.Config, m mux.Multiplexer, sess session.Session, sessions []session.Session, opts ResumeOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h, ok := lookupHarness(cfg.Harnesses, sess.Harness)
	if !ok {
		return fmt.Errorf("unknown harness %q", sess.Harness)
	}
	if err := harness.ResumeSupported(h, sess); err != nil {
		return err
	}
	_, locators, inv, err := adopt.Discover(m, sessions, cfg.HarnessNames())
	if err != nil {
		return err
	}
	if !opts.Yolo {
		key := session.Key(sess)
		win := ""
		if inv != nil {
			if p, ok := inv.LiveSessions[key]; ok {
				win = p.Target()
			}
		}
		if win == "" {
			win = locators[key]
		}
		if win != "" {
			if opts.NoFocus {
				return nil
			}
			return m.Focus(win)
		}
	} else {
		// Prevent duplicate launches when YOLO is requested on an already-live
		// Session: transition permissions safely on the existing pane instead.
		key := session.Key(sess)
		alreadyLive := false
		if inv != nil {
			_, alreadyLive = inv.LiveSessions[key]
		}
		if !alreadyLive && locators[key] != "" {
			alreadyLive = true
		}
		if alreadyLive {
			if s.permFn != nil {
				return s.permFn(ctx, cfg, m, sess, "on")
			}
			return fmt.Errorf("%w: session %s is already live; toggle YOLO permissions instead of launching a duplicate", ErrInvalidInput, sess.ID)
		}
	}
	if err := harness.CheckAttachBusy(h, sess); err != nil {
		return err
	}
	cmd, err := buildResumeCommand(cfg, h, sess, opts.Yolo, opts.Args)
	if err != nil {
		return err
	}
	title := view.WindowTitle(sess, mux.EffectiveMuxName(cfg))
	return m.Open(sess.Dir, title, cmd, sess.ID, cfg.MuxGroup, !opts.NoFocus)
}

// LaunchOptions controls starting a new Session inside the active multiplexer.
type LaunchOptions struct {
	Host     string          `json:"host,omitempty"`
	Harness  string          `json:"harness"`
	Dir      string          `json:"dir"`
	Model    string          `json:"model,omitempty"`
	Yolo     bool            `json:"yolo,omitempty"`
	Args     []string        `json:"args,omitempty"`
	Target   string          `json:"target,omitempty"`
	Location *TargetLocation `json:"location,omitempty"`
	Focus    bool            `json:"focus,omitempty"`
}

// LaunchResult identifies a newly opened Session.
type LaunchResult struct {
	ID       string          `json:"id"`
	Host     string          `json:"host,omitempty"`
	Harness  string          `json:"harness"`
	Dir      string          `json:"dir"`
	PaneID   string          `json:"pane_id,omitempty"`
	Location *TargetLocation `json:"location,omitempty"`
}

// Launch starts a new native coding-agent Session (or plain shell) in the active
// multiplexer, locally or on a verified configured remote [[host]].
func (s *Service) Launch(ctx context.Context, opts LaunchOptions) (LaunchResult, error) {
	if err := ctx.Err(); err != nil {
		return LaunchResult{}, err
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return LaunchResult{}, err
	}
	if m == nil || !m.Active() || !m.HasWindows() {
		return LaunchResult{}, ErrNoMux
	}
	hostName := strings.TrimSpace(opts.Host)
	isRemote := hostName != "" && !strings.EqualFold(hostName, "local")

	dir := strings.TrimSpace(opts.Dir)
	if dir == "" {
		return LaunchResult{}, fmt.Errorf("%w: dir is required", ErrInvalidInput)
	}
	hName := cmp.Or(strings.TrimSpace(opts.Harness), cfg.DefaultHarness)
	if hName == "" && len(cfg.Harnesses) > 0 {
		hName = cfg.Harnesses[0].Name
	}

	newID := uuid.NewString()
	var (
		cmd      string
		title    string
		placeDir string
	)
	if isRemote {
		rh, ok := findConfiguredHost(cfg, hostName)
		if !ok {
			return LaunchResult{}, fmt.Errorf("%w: unknown host %q", ErrInvalidInput, hostName)
		}
		resolvedRemoteDir, err := verifyRemoteDir(ctx, rh, dir)
		if err != nil {
			return LaunchResult{}, err
		}
		dir = resolvedRemoteDir
		if strings.EqualFold(hName, "shell") {
			hName = "shell"
		}
		cmd, err = buildRemoteLaunchCommand(rh, hName, dir, opts.Model, opts.Yolo, opts.Args)
		if err != nil {
			return LaunchResult{}, err
		}
		title = rh.Name + ":" + hName + ":" + filepath.Base(dir)
		// Local tmux pane starts in user's local home while SSH immediately cd's
		// into the verified remote directory.
		placeDir, _ = os.UserHomeDir()
	} else {
		dir = config.ExpandHome(dir)
		if !config.DirExists(dir) {
			return LaunchResult{}, fmt.Errorf("%w: directory does not exist: %s", ErrInvalidInput, dir)
		}
		placeDir = dir
		if strings.EqualFold(hName, "shell") {
			hName = "shell"
			sh := cmp.Or(strings.TrimSpace(cfg.Shell), os.Getenv("SHELL"), "/bin/sh")
			cmd = "exec " + shell.QuotePosix(sh) + " -l"
			title = "shell:" + filepath.Base(dir)
		} else {
			h, ok := lookupHarness(cfg.Harnesses, hName)
			if !ok {
				return LaunchResult{}, fmt.Errorf("%w: unknown harness %q", ErrInvalidInput, hName)
			}
			hName = h.Name
			cmd, err = buildLaunchCommand(cfg, h, dir, newID, opts.Model, opts.Yolo, opts.Args)
			if err != nil {
				return LaunchResult{}, err
			}
			title = h.Name + ":" + filepath.Base(dir)
		}
	}
	var placedLoc mux.Location
	if opts.Location != nil {
		dst := opts.Location.ToMux()
		if dst.IsTarget() {
			if placer, ok := m.(mux.AgentPlacer); ok {
				placed, pErr := placer.PlaceAgent(dst, mux.AgentPlacement{
					Dir:     placeDir,
					Title:   title,
					Agent:   newID,
					Command: cmd,
				})
				if pErr != nil {
					return LaunchResult{}, pErr
				}
				placedLoc = placed
			} else if wa, ok := m.(mux.WindowActions); ok {
				if pErr := wa.NewPane(dst, "cd "+shell.QuotePosix(placeDir)+" && "+cmd); pErr != nil {
					return LaunchResult{}, pErr
				}
				placedLoc = dst
			} else {
				return LaunchResult{}, fmt.Errorf("%w: multiplexer cannot place a session into the selected Target", ErrInvalidInput)
			}
		} else if dst.SessionID != "" || dst.Session != "" {
			if placer, ok := m.(mux.AgentPlacer); ok {
				placed, pErr := placer.PlaceAgent(dst, mux.AgentPlacement{
					Dir:     placeDir,
					Title:   title,
					Agent:   newID,
					Command: cmd,
				})
				if pErr != nil {
					return LaunchResult{}, pErr
				}
				placedLoc = placed
			} else {
				target := cmp.Or(dst.Session, dst.SessionID, opts.Target, cfg.MuxGroup)
				if err := m.Open(placeDir, title, cmd, newID, target, opts.Focus); err != nil {
					return LaunchResult{}, err
				}
			}
		} else {
			target := cmp.Or(opts.Target, cfg.MuxGroup)
			if err := m.Open(placeDir, title, cmd, newID, target, opts.Focus); err != nil {
				return LaunchResult{}, err
			}
		}
	} else {
		target := cmp.Or(opts.Target, cfg.MuxGroup)
		if err := m.Open(placeDir, title, cmd, newID, target, opts.Focus); err != nil {
			return LaunchResult{}, err
		}
	}

	res := LaunchResult{ID: newID, Harness: hName, Dir: dir}
	if isRemote {
		res.Host = hostName
	}
	if placedLoc.IsTarget() {
		locCopy := toTargetLocation(placedLoc)
		res.Location = &locCopy
	}
	if inspector, ok := m.(mux.Inspector); ok {
		deadline := time.Now().Add(1200 * time.Millisecond)
		for time.Now().Before(deadline) {
			if inv, invErr := inspector.Inventory(); invErr == nil {
				if p, found := findPaneInInventory(&inv, newID, newID); found {
					res.PaneID = p.ID
					locCopy := toTargetLocation(p.Location)
					res.Location = &locCopy
					break
				}
			}
			select {
			case <-ctx.Done():
				return res, nil
			case <-time.After(60 * time.Millisecond):
			}
		}
	}
	return res, nil
}

// SendOptions delivers text or an interrupt signal to a live Session.
type SendOptions struct {
	ID        string `json:"id"`
	Text      string `json:"text,omitempty"`
	Enter     bool   `json:"enter"`
	Interrupt bool   `json:"interrupt,omitempty"`
}

// Send delivers text or Ctrl-C to a running Session through its multiplexer.
func (s *Service) Send(ctx context.Context, opts SendOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return err
	}
	if m == nil || !m.Active() {
		return ErrNoMux
	}
	targetID := ""
	if !adopt.IsNativeID(opts.ID) {
		if sess, _, resErr := s.resolveSession(cfg, opts.ID); resErr == nil {
			targetID = sess.ID
		}
	}
	if targetID == "" {
		if p, ok := findLivePaneByTagOrNative(m, cfg.HarnessNames(), opts.ID); ok {
			targetID = cmp.Or(p.SessionID, p.Tag, p.ID)
		}
	}
	if targetID == "" {
		return fmt.Errorf("%w: session %q", ErrNotFound, opts.ID)
	}
	unlock := s.lockSession(targetID)
	defer unlock()
	if opts.Interrupt {
		if err := m.Interrupt(targetID); err != nil {
			return err
		}
		if opts.Text == "" {
			return nil
		}
	}
	if opts.Text == "" && !opts.Enter {
		return fmt.Errorf("%w: text, enter, or interrupt is required", ErrInvalidInput)
	}
	return m.Send(targetID, opts.Text, opts.Enter)
}

// SetPermissions toggles YOLO mode ("on" or "off") on a local Session.
func (s *Service) SetPermissions(ctx context.Context, id, mode string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if mode != "on" && mode != "off" {
		return fmt.Errorf("%w: mode must be \"on\" or \"off\"", ErrInvalidInput)
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return err
	}
	sess, _, err := s.resolveSession(cfg, id)
	if err != nil {
		return err
	}
	unlock := s.lockSession(sess.ID)
	defer unlock()
	if s.permFn != nil {
		return s.permFn(ctx, cfg, m, sess, mode)
	}
	h, ok := lookupHarness(cfg.Harnesses, sess.Harness)
	if !ok {
		return fmt.Errorf("unknown harness %q", sess.Harness)
	}
	if strings.HasPrefix(h.Format, "adapter:") {
		applied, err := harness.SetExternalPermissionMode(cfg, h, sess, mode)
		if err != nil {
			return err
		}
		if applied {
			return nil
		}
	}
	return errors.New("permission toggle handler not configured for this harness")
}

// MetaPatch updates AX-side metadata for a Session without touching transcripts.
type MetaPatch struct {
	Name         *string  `json:"name,omitempty"`
	Group        *string  `json:"group,omitempty"`
	AddLabels    []string `json:"add_labels,omitempty"`
	RemoveLabels []string `json:"remove_labels,omitempty"`
	Archived     *bool    `json:"archived,omitempty"`
}

// UpdateMeta applies a metadata patch to a Session.
func (s *Service) UpdateMeta(ctx context.Context, id string, patch MetaPatch) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cfg, _, err := s.configAndMux()
	if err != nil {
		return err
	}
	sess, _, err := s.resolveSession(cfg, id)
	if err != nil {
		return err
	}
	if err := axdir.ValidateSessionID(sess.ID); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	return meta.Update(sess.ID, func(m *meta.Meta) {
		if patch.Name != nil {
			m.Name = *patch.Name
		}
		if patch.Group != nil {
			m.Group = *patch.Group
		}
		for _, l := range patch.AddLabels {
			m.Labels = session.EditLabels(m.Labels, l)
		}
		for _, l := range patch.RemoveLabels {
			m.Labels = session.EditLabels(m.Labels, "-"+l)
		}
		if patch.Archived != nil {
			m.Archived = *patch.Archived
			if *patch.Archived {
				m.ArchivedAt = time.Now().UTC()
			} else {
				m.ArchivedAt = time.Time{}
			}
		}
	})
}

// ConvertOptions controls converting a Session copy into another harness format.
type ConvertOptions struct {
	ID        string `json:"id"`
	To        string `json:"to"`
	Dir       string `json:"dir,omitempty"`
	AllowLoss bool   `json:"allow_loss,omitempty"`
}

// Convert copies a Session's active branch into another harness format.
func (s *Service) Convert(ctx context.Context, opts ConvertOptions) (convert.Result, error) {
	if err := ctx.Err(); err != nil {
		return convert.Result{}, err
	}
	if strings.TrimSpace(opts.To) == "" {
		return convert.Result{}, fmt.Errorf("%w: destination harness is required", ErrInvalidInput)
	}
	cfg, _, err := s.configAndMux()
	if err != nil {
		return convert.Result{}, err
	}
	dst, ok := lookupHarness(cfg.Harnesses, opts.To)
	if !ok {
		return convert.Result{}, fmt.Errorf("%w: unknown destination harness %q", ErrInvalidInput, opts.To)
	}
	sess, _, err := s.resolveSession(cfg, opts.ID)
	if err != nil {
		return convert.Result{}, err
	}
	srcHarness, _ := lookupHarness(cfg.Harnesses, sess.Harness)
	conv, err := convert.Load(cmp.Or(srcHarness.Format, sess.Format, sess.Harness), sess)
	if err != nil {
		return convert.Result{}, err
	}
	if opts.Dir != "" {
		abs, err := filepath.Abs(config.ExpandHome(opts.Dir))
		if err != nil {
			return convert.Result{}, err
		}
		conv.Source.Dir = abs
	}
	return convert.Write(conv, dst, opts.AllowLoss)
}

// Kill stops a running Session process and closes its multiplexer window if open.
func (s *Service) Kill(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return err
	}
	sess, _, err := s.resolveSession(cfg, id)
	if err != nil {
		return err
	}
	unlock := s.lockSession(sess.ID)
	defer unlock()
	var killErr error
	if e, ok := live.Snapshot()[sess.ID]; ok && live.Running(e) {
		killErr = live.Kill(sess.ID)
	} else if m != nil && m.Active() && m.HasWindows() {
		killErr = m.CloseWindow(sess.ID)
	} else {
		killErr = fmt.Errorf("%w: session %s is not running in a known process or pane", ErrNotFound, sess.ID)
	}
	if killErr != nil {
		return killErr
	}
	if !state.Terminal(sess.ID) {
		state.RemoveHook(sess.ID)
	}
	return nil
}

// FocusLocation focuses an exact Layer-2 Location (e.g. a shell-only live Target).
func (s *Service) FocusLocation(ctx context.Context, loc mux.Location) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	_, m, err := s.configAndMux()
	if err != nil {
		return "", err
	}
	if m == nil || !m.Active() {
		return "", ErrNoMux
	}
	wa, ok := m.(mux.WindowActions)
	if !ok {
		return "", fmt.Errorf("multiplexer does not support focusing locations")
	}
	return wa.FocusLocation(loc)
}

// CreateLocation creates an empty parent or child Target in the active mux.
func (s *Service) CreateLocation(ctx context.Context, parent mux.Location, name string) (mux.Location, error) {
	if err := ctx.Err(); err != nil {
		return mux.Location{}, err
	}
	if strings.TrimSpace(name) == "" {
		return mux.Location{}, fmt.Errorf("%w: location name is required", ErrInvalidInput)
	}
	_, m, err := s.configAndMux()
	if err != nil {
		return mux.Location{}, err
	}
	if m == nil || !m.Active() {
		return mux.Location{}, ErrNoMux
	}
	return mux.CreateLocation(m, parent, name)
}

// ChangeLocation performs a Location edit verb ("rename", "close", "move",
// "swap", "left", "right", or "forget" for closed Location history).
func (s *Service) ChangeLocation(ctx context.Context, scope string, loc mux.Location, verb, value string, dest mux.Location) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	verb = strings.ToLower(strings.TrimSpace(verb))
	if verb == "" {
		return fmt.Errorf("%w: location verb is required", ErrInvalidInput)
	}
	if verb == "forget" {
		if scope == "" {
			return fmt.Errorf("%w: scope is required to forget closed locations", ErrInvalidInput)
		}
		_, err := mux.EditLocationHistory(scope, func(records map[string]mux.LocationRecord) bool {
			changed := false
			if loc.WindowID != "" {
				if _, ok := records[loc.Key()]; ok {
					delete(records, loc.Key())
					changed = true
				}
			} else if loc.SessionID != "" {
				pk := loc.ParentKey()
				for k, r := range records {
					if r.ParentKey() == pk {
						delete(records, k)
						changed = true
					}
				}
			}
			return changed
		})
		return err
	}
	_, m, err := s.configAndMux()
	if err != nil {
		return err
	}
	if m == nil || !m.Active() {
		return ErrNoMux
	}
	return mux.ChangeLocation(m, loc, verb, value, dest)
}

// MoveSession places a running or saved Session into a destination Target or Parent.
func (s *Service) MoveSession(ctx context.Context, id string, dst mux.Location) (mux.Location, error) {
	if err := ctx.Err(); err != nil {
		return mux.Location{}, err
	}
	if dst.SessionID == "" && dst.Session == "" {
		return mux.Location{}, fmt.Errorf("%w: destination location is required", ErrInvalidInput)
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return mux.Location{}, err
	}
	if m == nil || !m.Active() {
		return mux.Location{}, ErrNoMux
	}
	sess, sessions, err := s.resolveSession(cfg, id)
	if err != nil {
		return mux.Location{}, err
	}
	unlock := s.lockSession(sess.ID)
	defer unlock()
	_, _, inv, err := adopt.Discover(m, sessions, cfg.HarnessNames())
	if err != nil {
		return mux.Location{}, err
	}
	key := session.Key(sess)
	var livePane mux.Pane
	if inv != nil {
		livePane = inv.LiveSessions[key]
	}
	if placer, ok := m.(mux.AgentPlacer); ok {
		req := mux.AgentPlacement{
			Agent:     key,
			Pane:      livePane.ID,
			NativePID: livePane.PID,
			Title:     view.WindowTitle(sess, mux.EffectiveMuxName(cfg)),
			Dir:       sess.Dir,
		}
		if livePane.ID == "" {
			h, ok := lookupHarness(cfg.Harnesses, sess.Harness)
			if !ok {
				return mux.Location{}, fmt.Errorf("unknown harness %q", sess.Harness)
			}
			cmd, err := buildResumeCommand(cfg, h, sess, false, "")
			if err != nil {
				return mux.Location{}, err
			}
			req.Command = cmd
		}
		return placer.PlaceAgent(dst, req)
	}
	if livePane.ID != "" {
		if err := m.MoveWindow(sess.ID, cmp.Or(dst.Session, dst.SessionID)); err != nil {
			return mux.Location{}, err
		}
		return dst, nil
	}
	return mux.Location{}, errors.New("active multiplexer does not support placing sessions")
}

type uiPrefsColumns struct {
	Columns []uiColPref `json:"columns,omitempty"`
}

type uiColPref struct {
	Key     string `json:"key"`
	Visible bool   `json:"visible"`
	Width   int    `json:"width"`
}

// resolveColumnLayout mirrors internal/finder/columns.go so AX Web and API
// consumers inherit the exact same saved columns and widths as the AX TUI:
//   1. Saved column prefs in ~/.local/state/ax/ui.json
//   2. [[column]] presets in ~/.config/ax/config.toml
//   3. columns = [...] or view.WithDefaultColumns(cfg)
func resolveColumnLayout(cfg config.Config) ([]string, map[string]int) {
	colsCfg := view.WithDefaultColumns(cfg)
	if len(cfg.Hosts) > 0 {
		colsCfg = view.WithHostColumn(colsCfg)
	}

	var prefs uiPrefsColumns
	_ = axdir.ReadJSON(axdir.StatePath("ui.json"), &prefs)

	// Ensure any custom tag:* keys from ui.json or [[column]] are present in the
	// column universe returned by view.AllColumns.
	universeCfg := colsCfg
	extraCols := append([]string(nil), universeCfg.Columns...)
	for _, p := range prefs.Columns {
		if k := view.ColKey(p.Key); strings.HasPrefix(k, "tag:") && !slices.Contains(extraCols, k) {
			extraCols = append(extraCols, k)
		}
	}
	for _, cd := range cfg.ColumnDefaults {
		if k := view.ColKey(cd.Key); strings.HasPrefix(k, "tag:") && !slices.Contains(extraCols, k) {
			extraCols = append(extraCols, k)
		}
	}
	universeCfg.Columns = extraCols

	universe := view.AllColumns(universeCfg)
	info := make(map[string]view.ColInfo, len(universe))
	for _, ci := range universe {
		info[ci.Key] = ci
	}

	clampW := func(w int) int { return min(max(w, 2), 240) }

	buildFromOrder := func(order []string, settings func(view.ColInfo) (bool, int)) ([]string, map[string]int) {
		seen := make(map[string]bool, len(universe))
		keys := make([]string, 0, len(order)+len(universe))
		keys = append(keys, order...)
		for _, ci := range universe {
			keys = append(keys, ci.Key)
		}
		var cols []string
		widths := make(map[string]int, len(universe))
		for _, raw := range keys {
			k := view.ColKey(raw)
			if seen[k] {
				continue
			}
			ci, ok := info[k]
			if !ok {
				continue
			}
			seen[k] = true
			vis, w := settings(ci)
			if w <= 0 {
				w = ci.Width
			}
			widths[ci.Key] = clampW(w)
			if vis {
				cols = append(cols, ci.Key)
			}
		}
		return cols, widths
	}

	if len(prefs.Columns) > 0 {
		saved := make(map[string]uiColPref, len(prefs.Columns))
		order := make([]string, 0, len(prefs.Columns))
		for _, p := range prefs.Columns {
			k := view.ColKey(p.Key)
			if _, exists := saved[k]; !exists {
				saved[k] = p
				order = append(order, k)
			}
		}
		cols, widths := buildFromOrder(order, func(ci view.ColInfo) (bool, int) {
			if p, ok := saved[ci.Key]; ok {
				return p.Visible, p.Width
			}
			return ci.DefaultVisible, ci.Width
		})
		if len(cfg.Hosts) > 0 && !slices.Contains(cols, "host") {
			if _, explicit := saved["host"]; !explicit {
				cols = append([]string{"host"}, cols...)
			}
		}
		return cols, widths
	}

	if len(cfg.ColumnDefaults) > 0 {
		overrides := make(map[string]config.ColumnDefault, len(cfg.ColumnDefaults))
		order := make([]string, 0, len(cfg.ColumnDefaults))
		for _, cd := range cfg.ColumnDefaults {
			k := view.ColKey(cd.Key)
			overrides[k] = cd
			order = append(order, k)
		}
		cols, widths := buildFromOrder(order, func(ci view.ColInfo) (bool, int) {
			vis, w := ci.DefaultVisible, ci.Width
			if ov, ok := overrides[ci.Key]; ok {
				if ov.Visible != nil {
					vis = *ov.Visible
				}
				if ov.Width > 0 {
					w = ov.Width
				}
			}
			return vis, w
		})
		if len(cfg.Hosts) > 0 && !slices.Contains(cols, "host") {
			if ov, explicit := overrides["host"]; !explicit || ov.Visible == nil {
				cols = append([]string{"host"}, cols...)
			}
		}
		return cols, widths
	}

	cols := make([]string, 0, len(colsCfg.Columns))
	for _, k := range colsCfg.Columns {
		cols = append(cols, view.ColKey(k))
	}
	return cols, nil
}

func lookupHarness(harnesses []config.Harness, name string) (config.Harness, bool) {
	for _, h := range harnesses {
		if h.Name == name {
			return h, true
		}
	}
	if name == "antigravity" {
		for _, h := range harnesses {
			if h.Format == "antigravity" {
				return h, true
			}
		}
	}
	return config.Harness{}, false
}

func buildLaunchCommand(cfg config.Config, h config.Harness, dir, newID, model string, yolo bool, extra []string) (string, error) {
	if strings.HasPrefix(h.Format, "adapter:") {
		plan, handled, err := harness.PlanExternalLaunch(cfg, h, dir, model, yolo, extra)
		if handled {
			if err != nil {
				return "", err
			}
			return renderArgvCommand(plan.Argv, plan.Env), nil
		}
	}
	var argv []string
	if len(h.LaunchArgv) > 0 {
		repl := strings.NewReplacer("{newid}", newID, "{dir}", dir)
		for _, w := range h.LaunchArgv {
			argv = append(argv, repl.Replace(w))
		}
		if mName := strings.TrimSpace(model); mName != "" && !hasModelFlag(extra) {
			argv = append(argv, "--model", mName)
		}
		if yolo && strings.TrimSpace(h.SkipPermissions) != "" {
			if words, err := shell.SplitPosix(h.SkipPermissions); err == nil {
				argv = append(argv, words...)
			}
		}
		argv = append(argv, extra...)
		return renderArgvCommand(argv, nil), nil
	}
	if strings.TrimSpace(h.Launch) == "" {
		return "", fmt.Errorf("harness %q has no launch command", h.Name)
	}
	var quotedExtra []string
	if mName := strings.TrimSpace(model); mName != "" && !hasModelFlag(extra) {
		quotedExtra = append(quotedExtra, "--model", shell.Quote(mName))
	}
	if yolo && strings.TrimSpace(h.SkipPermissions) != "" {
		if words, err := shell.SplitPosix(h.SkipPermissions); err == nil {
			for _, w := range words {
				quotedExtra = append(quotedExtra, shell.Quote(w))
			}
		}
	}
	for _, a := range extra {
		quotedExtra = append(quotedExtra, shell.Quote(a))
	}
	extraStr := strings.Join(quotedExtra, " ")
	cmd := strings.NewReplacer("{newid}", shell.Quote(newID), "{dir}", shell.Quote(dir), "{args}", extraStr).Replace(h.Launch)
	return strings.TrimSpace(cmd), nil
}

func hasModelFlag(args []string) bool {
	for _, a := range args {
		if a == "--model" || a == "-m" || strings.HasPrefix(a, "--model=") {
			return true
		}
	}
	return false
}

func buildResumeCommand(cfg config.Config, h config.Harness, s session.Session, yolo bool, extraStr string) (string, error) {
	var extra []string
	if strings.TrimSpace(extraStr) != "" {
		if words, err := shell.SplitPosix(extraStr); err == nil {
			extra = words
		}
	}
	if strings.HasPrefix(h.Format, "adapter:") {
		plan, handled, err := harness.PlanExternalResume(cfg, h, s, yolo, extra)
		if handled {
			if err != nil {
				return "", err
			}
			return renderArgvCommand(plan.Argv, plan.Env), nil
		}
	}
	transcript := cmp.Or(s.File, s.ID)
	target := s.ID
	if h.Format == "pi" {
		target = transcript
	}
	isolation := ""
	if s.Isolated {
		isolation = h.IsolationArg
	}
	if len(h.ResumeArgv) > 0 {
		repl := strings.NewReplacer("{id}", s.ID, "{session}", target, "{transcript}", transcript, "{dir}", s.Dir, "{isolation}", isolation)
		var argv []string
		for _, w := range h.ResumeArgv {
			if w == "{isolation}" && isolation == "" {
				continue
			}
			argv = append(argv, repl.Replace(w))
		}
		if yolo && strings.TrimSpace(h.SkipPermissions) != "" {
			if words, err := shell.SplitPosix(h.SkipPermissions); err == nil {
				argv = append(argv, words...)
			}
		}
		argv = append(argv, extra...)
		return renderArgvCommand(argv, nil), nil
	}
	if strings.TrimSpace(h.Resume) == "" {
		return "", fmt.Errorf("harness %q has no resume command", h.Name)
	}
	if yolo && h.SkipPermissions != "" {
		extraStr = strings.TrimSpace(h.SkipPermissions + " " + extraStr)
	}
	cmd := strings.NewReplacer(
		"{id}", shell.Quote(s.ID),
		"{session}", shell.Quote(target),
		"{transcript}", shell.Quote(transcript),
		"{dir}", shell.Quote(cmp.Or(s.Dir, ".")),
		"{isolation}", isolation,
		"{args}", extraStr,
	).Replace(h.Resume)
	return strings.TrimSpace(cmd), nil
}

func renderArgvCommand(argv []string, env map[string]string) string {
	if len(argv) == 0 {
		return ""
	}
	words := make([]string, len(argv))
	words[0] = shell.Invoke(argv[0])
	for i := 1; i < len(argv); i++ {
		words[i] = shell.Quote(argv[i])
	}
	cmd := strings.Join(words, " ")
	if len(env) > 0 {
		keys := make([]string, 0, len(env))
		for k := range env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		ops := make([]shell.Op, 0, len(keys))
		for _, k := range keys {
			ops = append(ops, shell.SetLiteral(k, env[k]))
		}
		cmd = shell.InheritEnv(ops, cmd)
	}
	return cmd
}
