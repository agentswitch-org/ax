// Package service exposes AX's core session, location, search, and adapter
// operations as a pure Go service without CLI flag parsing, stdout formatting,
// or process exits. Both the HTTP/SSE API (`ax serve`) and MCP server (`ax mcp`)
// build directly on this package.
package service

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/build"
	"github.com/agentswitch-org/ax/internal/caller"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/convert"
	"github.com/agentswitch-org/ax/internal/harness"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/messageorigin"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/metrics"
	"github.com/agentswitch-org/ax/internal/models"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/uistate"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/agentswitch-org/ax/internal/webtheme"
	"github.com/google/uuid"
)

var (
	ErrNotFound     = errors.New("session not found")
	ErrAmbiguousID  = errors.New("session id prefix is ambiguous")
	ErrInvalidInput = errors.New("invalid request")
	ErrForbidden    = errors.New("forbidden")
	ErrNoMux        = errors.New("no active Client")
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
	FetchPeer      PeerReportFetcher
	PollInterval   time.Duration
	LocalOnly      bool
	// PeerCacheManaged means FetchPeer already handles freshness and backoff
	// (the picker). AXQL must not cache a second, older copy between queries.
	PeerCacheManaged bool
	// AllowHeadless opts explicit CLI launches into local execution even
	// when mux=none. Web and MCP must keep stateless gateways launch-free.
	AllowHeadless bool
}

type ompViewProbe func(context.Context, mux.Multiplexer, mux.Pane, []session.Session) (session.Session, bool, bool)

type sessionLockEntry struct {
	mu   sync.Mutex
	refs int
}

// Service provides goroutine-safe access to AX sessions, locations, search,
// turns, metrics, adapters, and live event streaming.
type Service struct {
	loadCfg          func() (config.Config, error)
	fixedMux         mux.Multiplexer
	indexFn          func(config.Config) []session.Session
	customIndex      bool
	ompViewFn        ompViewProbe
	permFn           PermissionToggleFunc
	fetchPeerFn      PeerReportFetcher
	peerCacheManaged bool
	localOnly        bool
	allowHeadless    bool
	peers            *peerCache
	relay            *relayHub
	pollEvery        time.Duration

	hubMu       sync.Mutex
	subs        map[chan Event]struct{}
	turnWatches map[string]*turnWatch
	poller      *eventPoller
	last        *Snapshot

	sessLockMu   sync.Mutex
	sessLocks    map[string]*sessionLockEntry
	recentOpens  map[string]time.Time
	localAliases map[string]launchAlias
	sendReceipts map[uuid.UUID]sendReceipt

	muxCacheMu   sync.Mutex
	cachedMux    mux.Multiplexer
	cachedMuxAt  time.Time
	cachedMuxID  [sha256.Size]byte
	muxProbeDone chan struct{}

	turnIndexMu  sync.Mutex
	turnIndex    *turnIndexRead
	historyCache historySnapshotCache
	axqlCache    axqlSnapshotCache
	clientIndex  broker.ClientHistoryIndex

	snapshotRevision atomic.Uint64

	targetCacheMu sync.Mutex
	snapCache     *Snapshot
	snapCacheAt   time.Time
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

// LocalConfig loads this Service's host configuration, not a peer's or a
// default configuration from a different AX environment.
func (s *Service) LocalConfig() (config.Config, error) {
	return s.loadCfg()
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
		loadCfg:          loadCfg,
		fixedMux:         opts.Mux,
		indexFn:          indexFn,
		customIndex:      opts.IndexSessions != nil,
		ompViewFn:        muxOMPSavedSession,
		permFn:           opts.SetPermissions,
		fetchPeerFn:      opts.FetchPeer,
		peerCacheManaged: opts.PeerCacheManaged,
		localOnly:        opts.LocalOnly,
		allowHeadless:    opts.AllowHeadless || opts.LocalOnly,
		peers:            &peerCache{entries: map[string]*peerSnapshot{}},
		relay:            newRelayHub(),
		pollEvery:        pollEvery,
		subs:             map[chan Event]struct{}{},
	}
}

func muxConfigCacheKey(cfg config.Config) [sha256.Size]byte {
	key := struct {
		Mux       string
		Muxes     []string
		Adapters  []config.Adapter
		Harnesses []config.Harness
	}{Mux: cfg.Mux, Muxes: cfg.Muxes, Adapters: cfg.Adapters}
	if len(cfg.Adapters) > 0 {
		key.Harnesses = cfg.Harnesses
	}
	raw, _ := json.Marshal(key)
	return sha256.Sum256(raw)
}

func (s *Service) configAndMux() (config.Config, mux.Multiplexer, error) {
	cfg, err := s.loadCfg()
	if err != nil {
		return config.Config{}, nil, err
	}
	cfg.Hosts = hostreg.Merge(cfg.Hosts)
	m := s.fixedMux
	if m == nil {
		key := muxConfigCacheKey(cfg)
		for {
			s.muxCacheMu.Lock()
			ttl := 1500 * time.Millisecond
			if s.cachedMux != nil && s.cachedMux.Active() {
				ttl = 5 * time.Second
			}
			if s.cachedMux != nil && s.cachedMuxID == key && time.Since(s.cachedMuxAt) < ttl {
				m = s.cachedMux
				s.muxCacheMu.Unlock()
				return cfg, m, nil
			}
			if waitCh := s.muxProbeDone; waitCh != nil {
				s.muxCacheMu.Unlock()
				<-waitCh
				continue
			}
			done := make(chan struct{})
			s.muxProbeDone = done
			s.muxCacheMu.Unlock()

			probed := mux.ProbeForInventory(mux.NewForConfig(cfg), cfg)

			s.muxCacheMu.Lock()
			s.cachedMux = probed
			s.cachedMuxID = key
			s.cachedMuxAt = time.Now()
			s.muxProbeDone = nil
			close(done)
			s.muxCacheMu.Unlock()
			return cfg, probed, nil
		}
	}
	return cfg, m, nil
}

// ListOptions filters a Snapshot query.
type ListOptions struct {
	ClientHistory   bool // local inventory only, never Target layouts or peer reports
	IncludeArchived bool
	ExcludeNonAgent bool
	Harness         string
	State           string // "live", "working", "waiting", "dormant", or ""
	LocationKey     string
}

// SessionView is the stable API representation of a Session with live runtime
// state, cost/context estimates, and Location ownership.
type SessionView struct {
	session.Details
	Key             string    `json:"key"`
	Format          string    `json:"format,omitempty"`
	Unread          bool      `json:"unread"`
	Host            string    `json:"host,omitempty"`
	LivePane        string    `json:"live_pane,omitempty"`
	Managed         bool      `json:"managed,omitempty"`
	ManagedRunID    string    `json:"managed_run_id,omitempty"`
	ManagedLaunchID string    `json:"managed_launch_id,omitempty"`
	ObservedOnly    bool      `json:"observed_only,omitempty"`
	NonAgent        bool      `json:"non_agent,omitempty"`
	Kind            string    `json:"kind,omitempty"`
	Cmd             string    `json:"cmd,omitempty"`
	Mux             string    `json:"mux,omitempty"`
	Effort          string    `json:"effort,omitempty"`
	Created         time.Time `json:"created,omitzero"`
	LastOpened      time.Time `json:"last_opened,omitzero"`
	StoppedAt       time.Time `json:"stopped_at,omitzero"`
	TerminalAt      time.Time `json:"terminal_at,omitzero"`
	State           string    `json:"state"`
	Activity        string    `json:"activity"`
	DisplayPhase    string    `json:"display_phase"`
	Waiting         string    `json:"waiting,omitempty"`
	Yolo            bool      `json:"yolo,omitempty"`
	YoloPending     string    `json:"yolo_pending,omitempty"`
	YoloError       string    `json:"yolo_error,omitempty"`
	Done            bool      `json:"done,omitempty"`
	Failed          bool      `json:"failed,omitempty"`
	DirExists       bool      `json:"dir_exists"`
	CtxPct          int       `json:"ctx_pct,omitempty"`
	HasCtx          bool      `json:"has_ctx,omitempty"`
	LocationKey     string    `json:"location_key,omitempty"`
	LocationKeys    []string  `json:"location_keys,omitempty"`
	LocationPath    string    `json:"location_path,omitempty"`
	PaneID          string    `json:"pane_id,omitempty"`
	Locator         string    `json:"locator,omitempty"`
	viewPaneID      string

	ambiguousHistory bool

	PreferredLocationKey string         `json:"preferred_location_key,omitempty"`
	ClientHistory        *clientHistory `json:"client_history,omitempty"`
}

// LocationView describes a Layer-2 Location (live or retained closed history).
type LocationView struct {
	Key          string   `json:"key"`
	AXQLKey      string   `json:"axql_key"` // Correlation only, never a native Target address.
	ParentKey    string   `json:"parent_key"`
	Mux          string   `json:"mux,omitempty"`
	Instance     string   `json:"instance,omitempty"`
	SessionID    string   `json:"session_id,omitempty"`
	Session      string   `json:"session,omitempty"`
	WindowID     string   `json:"window_id,omitempty"`
	Window       string   `json:"window,omitempty"`
	DisplayName  string   `json:"display_name"`
	DisplayPath  string   `json:"display_path"`
	Host         string   `json:"host,omitempty"`
	Remote       bool     `json:"remote,omitempty"`
	RelayActions bool     `json:"relay_actions,omitempty"`
	Live         bool     `json:"live"`
	Origin       bool     `json:"origin,omitempty"`
	ShellOnly    bool     `json:"shell_only,omitempty"`
	PaneCount    int      `json:"pane_count,omitempty"`
	WindowIndex  int      `json:"window_index,omitempty"`
	WindowLayout string   `json:"window_layout,omitempty"`
	Agents       []string `json:"agents,omitempty"`
	Latest       []string `json:"latest,omitempty"`
	Dirs         []string `json:"dirs,omitempty"`
}

// locationViewMux names the backend for display without changing the native
// address. Resolve composite members before adding a peer's host prefix.
func locationViewMux(backend, instance string, active []string) string {
	if strings.HasPrefix(instance, "rex:") {
		return "rex"
	}
	if strings.HasPrefix(instance, "tern:") {
		return "tern"
	}
	// A native instance (e.g. a socket path) can itself contain ::.
	if owner, _, ok := mux.UnwrapValue(instance); ok {
		if backend == "composite" || slices.Contains(active, owner) || (backend == "" && len(active) == 0) {
			return owner
		}
	}
	// A peer's probed inventory can differ from its configured default.
	if len(active) == 1 {
		return active[0]
	}
	if backend == "composite" || backend == "none" || len(active) > 1 {
		return ""
	}
	return backend
}

type WebThemeSnapshot struct {
	Active    string               `json:"active"`
	ThemesDir string               `json:"themes_dir,omitempty"`
	Tokens    []webtheme.TokenSpec `json:"tokens,omitempty"`
	Profiles  []webtheme.Profile   `json:"profiles"`
}

// Snapshot is a complete point-in-time view of AX sessions and Layer-2 Locations.
type Snapshot struct {
	GeneratedAt      time.Time                       `json:"generated_at"`
	Version          string                          `json:"version"`
	Mux              string                          `json:"mux"`
	HostMux          string                          `json:"host_mux,omitempty"`
	MuxActive        bool                            `json:"mux_active"`
	HeadlessLaunch   bool                            `json:"headless_launch"`
	ActiveMuxes      []string                        `json:"active_muxes,omitempty"`
	Scope            string                          `json:"scope,omitempty"`
	OriginPath       string                          `json:"origin_path,omitempty"`
	Layout           string                          `json:"layout,omitempty"`
	DefaultLocation  string                          `json:"default_location,omitempty"`
	Columns          []string                        `json:"columns,omitempty"`
	ColWidths        map[string]int                  `json:"col_widths,omitempty"`
	ColumnRegistry   []view.ColInfo                  `json:"column_registry,omitempty"`
	ColumnSettings   []view.ColumnSetting            `json:"column_settings,omitempty"`
	UIPrefs          uistate.Prefs                   `json:"ui_prefs"`
	WebTheme         WebThemeSnapshot                `json:"web_theme"`
	BackupsAvailable bool                            `json:"backups_available,omitempty"`
	Harnesses        []string                        `json:"harnesses,omitempty"`
	Hosts            []string                        `json:"hosts,omitempty"`
	PeerStatus       map[string]string               `json:"peer_status,omitempty"`
	Keys             map[string][]string             `json:"keys,omitempty"`
	MuxControls      map[string]mux.LocationControls `json:"mux_controls,omitempty"`
	Controls         mux.LocationControls            `json:"controls"`
	Sessions         []SessionView                   `json:"sessions"`
	Locations        []LocationView                  `json:"locations"`
	managedPanes     []mux.Pane
}

// Snapshot loads sessions and mux inventory in parallel and merges runtime
// state, Locations, and model cost/context metrics.
func (s *Service) Snapshot(ctx context.Context, opts ListOptions) (Snapshot, error) {
	revision := s.snapshotRevision.Load()
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return Snapshot{}, err
	}

	var index func(config.Config) []session.Session
	if s.customIndex {
		index = s.indexFn
	}
	catalog := indexCatalog(cfg, m, index)
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}

	muxName := mux.BackendName(m, cfg)
	catalog.discover(ctx, cfg, m, s.ompViewFn)
	db := models.Load()

	// Merge 1-hop peer node Sessions and Locations (non-blocking, independent
	// peer graph — no central daemon and no transitive peer forwarding).
	peerHosts := s.allPeerHosts(cfg)
	peerSessions, peerRT, peerLocs, peerStatus := s.peerSnapshot(peerHosts, axdir.LoadOrCreateNodeID(cfg.NodeID))
	catalog.Sessions = append(catalog.Sessions, peerSessions...)

	stateFilter := strings.ToLower(opts.State)
	includePanes := !opts.ExcludeNonAgent && opts.Harness == "" && (stateFilter == "" || stateFilter == "live")
	projection := catalog.Project(cfg.HarnessNames(), peerRT, includePanes)
	views := newSnapshotProjection(&projection, muxName, peerLocs, &opts)
	locViews, _ := views.locations()
	var scope, originPath string
	if inv := views.inv; inv != nil && inv.Scope != "" {
		scope = inv.Scope
		if inv.Origin.IsTarget() {
			originPath = inv.Origin.DisplayPath()
		}
	}
	sessions := views.sessions(db, opts, stateFilter)

	prefs := uistate.Load()
	hasRemote := len(peerHosts) > 0
	resolvedCols, resolvedWidths := view.ResolveColumns(cfg, prefs.Columns, hasRemote)
	colRegistry := view.AllColumns(cfg)
	colSettings := view.ColumnSettings(cfg, prefs.Columns, hasRemote)
	harnessList := make([]string, 0, len(cfg.Harnesses))
	for _, h := range cfg.Harnesses {
		harnessList = append(harnessList, h.Name)
	}
	keyMap := buildWebKeyMap(cfg.Keys)
	layout := cmp.Or(prefs.Layout, cfg.Layout, "stacked")
	defLoc := cmp.Or(cfg.DefaultLocation, "live")
	active, controls, primaryControls := s.buildSnapshotMuxControls(m, cfg, muxName, locViews)
	themeProfiles, themesDir := webtheme.LoadProfiles(filepath.Dir(config.Path()))
	activeTheme := webtheme.Resolve(themeProfiles, prefs.WebTheme, cfg.Server.Theme, "dark")
	webTheme := WebThemeSnapshot{
		Active:    activeTheme.ID,
		ThemesDir: themesDir,
		Tokens:    webtheme.Tokens(),
		Profiles:  themeProfiles,
	}
	snap := Snapshot{
		MuxControls:      controls,
		GeneratedAt:      time.Now().UTC(),
		Version:          build.Display(),
		Mux:              muxName,
		HostMux:          mux.DetectedName(),
		MuxActive:        m != nil && m.Active(),
		HeadlessLaunch:   s.canStartDetached(cfg),
		ActiveMuxes:      active,
		Scope:            scope,
		OriginPath:       originPath,
		Layout:           layout,
		DefaultLocation:  defLoc,
		Columns:          resolvedCols,
		ColWidths:        resolvedWidths,
		ColumnRegistry:   colRegistry,
		ColumnSettings:   colSettings,
		UIPrefs:          prefs,
		WebTheme:         webTheme,
		BackupsAvailable: len(cfg.Backups) > 0 && !strings.EqualFold(strings.TrimSpace(cfg.Mux), "none"),
		Harnesses:        harnessList,
		Hosts:            s.visibleHostNamesWithRelay(cfg, peerStatus),
		PeerStatus:       peerStatus,
		Keys:             keyMap,
		Controls:         primaryControls,
		Sessions:         sessions,
		Locations:        locViews,
		managedPanes:     views.managedPanes,
	}
	shared := false
	if opts.IncludeArchived && !opts.ExcludeNonAgent && opts.Harness == "" && opts.State == "" && opts.LocationKey == "" {
		s.targetCacheMu.Lock()
		if revision == s.snapshotRevision.Load() {
			cp := snap
			s.snapCache = &cp
			s.snapCacheAt = time.Now()
			shared = true
		}
		s.targetCacheMu.Unlock()
	}
	if opts.ClientHistory {
		s.addClientHistory(&snap, shared)
	}
	return snap, nil
}

// snapshotProjection joins one already-authorized catalog to its concrete
// Targets. The caller owns peer selection, discovery and mutation authority.
type snapshotProjection struct {
	catalog      *CatalogProjection
	inv          *mux.Inventory
	muxName      string
	locationKey  string
	panes        map[string]mux.Pane
	keys         map[string][]string
	peerLocs     []LocationView
	peerByAgent  map[string]*LocationView
	managedPanes []mux.Pane
}

func newSnapshotProjection(c *CatalogProjection, muxName string, peerLocs []LocationView, opts *ListOptions) snapshotProjection {
	p := snapshotProjection{catalog: c, muxName: muxName, panes: c.Targets.Native, keys: c.Targets.Keys, peerLocs: peerLocs}
	if c.InventoryErr == nil {
		p.inv = c.Inventory
	}
	// AXQL needs neither a filtered representative nor the viewer list used
	// by native Target layouts. A filter must not change the preferred viewer.
	if opts != nil {
		p.locationKey = opts.LocationKey
		if p.inv != nil {
			for i := range p.inv.Panes {
				pane := &p.inv.Panes[i]
				if pane.Managed && pane.SessionVerified && !pane.Dead && pane.Location.IsTarget() {
					p.managedPanes = append(p.managedPanes, *pane)
				}
			}
			if p.locationKey != "" {
				p.panes = c.Targets.atLocation(p.managedPanes, p.locationKey)
			}
		}
	}
	if len(peerLocs) > 0 {
		p.peerByAgent = make(map[string]*LocationView)
		if p.keys == nil {
			p.keys = make(map[string][]string)
		}
		for i := range peerLocs {
			pl := &peerLocs[i]
			for _, aid := range pl.Agents {
				if pl.Live && pl.WindowID != "" && !slices.Contains(p.keys[aid], pl.Key) {
					p.keys[aid] = append(p.keys[aid], pl.Key)
				}
				if prev := p.peerByAgent[aid]; prev == nil || prev.Key != p.locationKey {
					p.peerByAgent[aid] = pl
				}
			}
		}
	}
	return p
}

// locations reads history once, only for consumers requesting Locations.
// AXQL also uses those same records for the last-seen timestamps.
func (p *snapshotProjection) locations() ([]LocationView, map[string]mux.LocationRecord) {
	inv := p.inv
	if inv == nil || inv.Scope == "" {
		return p.peerLocs, nil
	}
	records, err := p.catalog.Locations()
	if err != nil {
		records = inv.Windows
	}
	return p.locationsFromRecords(records), records
}

func (p *snapshotProjection) locationsFromRecords(records map[string]mux.LocationRecord) []LocationView {
	inv := p.inv
	type paneSummary struct {
		count    int
		notShell bool
		layout   string
	}
	byLocation := make(map[string]paneSummary)
	for i := range inv.Panes {
		pane := &inv.Panes[i]
		if !pane.Location.IsTarget() {
			continue
		}
		key := pane.Location.Key()
		summary := byLocation[key]
		summary.count++
		summary.notShell = summary.notShell || !pane.Shell() || pane.SessionID != ""
		if pane.WindowLayout != "" {
			summary.layout = pane.WindowLayout
		}
		byLocation[key] = summary
	}
	originKey := inv.Origin.Key()
	var views []LocationView
	if len(records) > 0 {
		views = make([]LocationView, 0, len(records)+len(p.peerLocs))
	}
	for _, key := range slices.Sorted(maps.Keys(records)) {
		rec := records[key]
		_, live := inv.Windows[key]
		panes := byLocation[key]
		views = append(views, LocationView{
			Key:          key,
			AXQLKey:      AXQLLocationKey("", key),
			ParentKey:    rec.ParentKey(),
			Mux:          locationViewMux(p.muxName, rec.Instance, nil),
			Instance:     rec.Instance,
			SessionID:    rec.SessionID,
			Session:      rec.Session,
			WindowID:     rec.WindowID,
			Window:       rec.Window,
			DisplayName:  rec.DisplayName(),
			DisplayPath:  rec.DisplayPath(),
			Live:         live,
			Origin:       originKey != "" && key == originKey,
			ShellOnly:    live && rec.IsTarget() && panes.count > 0 && !panes.notShell,
			PaneCount:    panes.count,
			WindowIndex:  rec.WindowIndex,
			WindowLayout: panes.layout,
			Agents:       slices.Clone(rec.Agents),
			Latest:       slices.Clone(rec.Latest),
			Dirs:         slices.Clone(rec.Dirs),
		})
	}
	projectOMPLocations(p.catalog.OMPViews, p.panes, views)
	return append(views, p.peerLocs...)
}

func matchesSnapshotStateFilter(stateFilter string, rt state.Runtime) bool {
	switch stateFilter {
	case "live":
		return rt.State == state.Live
	case "working":
		return rt.State == state.Live && rt.Activity == state.Working
	case "waiting":
		return rt.Waiting != ""
	case "dormant":
		return rt.State != state.Live
	default:
		return true
	}
}

func (v *snapshotProjection) localPane(sess *session.Session, key string) (mux.Pane, bool) {
	p, ok := v.panes[key]
	return p, ok && sess.Host == "" && (!sess.Managed || p.Managed && slices.Contains(v.keys[key], p.Location.Key()))
}

func (v *snapshotProjection) attachOwnership(sv *SessionView, sess *session.Session, key string) string {
	if p, ok := v.localPane(sess, key); ok {
		if p.Managed {
			sv.Locator, p.ScreenContext = p.Locator, ""
		}
		// Pi and omp can report a UUID before writing a transcript.
		// Keep the Web/relay key stable across that first save without
		// changing the picker's native pane handle or inventing a file.
		if id := v.catalog.Targets.PreSave[key]; id != "" {
			sv.ID, sv.Key, sv.Format = id, id, "pi"
			if mux.IsOMPPane(p) {
				sv.Format = "omp"
			}
			sv.LastOpened = meta.OpenedAt(sv.ID)
		}
		sv.PaneID = p.ID
		if sv.viewPaneID = v.catalog.OMPViews[key].NativeID; sv.viewPaneID != "" {
			sv.ObservedOnly = true
			sv.Locator = p.Locator
		}
		if p.Location.IsTarget() {
			sv.LocationKey = p.Location.Key()
			sv.LocationPath = p.Location.DisplayPath()
			sv.Mux = locationViewMux(v.muxName, p.Location.Instance, nil)
		}
		return p.ScreenContext
	}
	if pl := v.peerByAgent[key]; pl != nil {
		sv.LocationKey = pl.Key
		sv.LocationPath = pl.DisplayPath
		sv.Mux = pl.Mux
		if adopt.IsNativeID(sess.ID) {
			// Peer pane handles are host-qualified, never local mux addresses.
			sv.LivePane = key
		}
	}
	return ""
}

// sessionView is the common inventory and query representation. Keep the
// original key for ownership and runtime lookups even if a pre-save route
// promotes the public ID. The source Session remains unchanged.
func (v *snapshotProjection) sessionView(sess *session.Session, key string, rt state.Runtime, db models.DB) (SessionView, bool) {
	sv := SessionView{
		ambiguousHistory:     sess.AmbiguousHistory,
		Details:              sess.Details,
		Key:                  key,
		Format:               sess.Format,
		Unread:               sessionUnread(*sess, rt),
		Host:                 sess.Host,
		LivePane:             sess.LivePane,
		Managed:              sess.Managed,
		ManagedRunID:         rt.ManagedRunID,
		ObservedOnly:         sess.ObservedOnly,
		LocationKeys:         v.keys[key],
		PreferredLocationKey: v.catalog.Targets.Preferred[key],
		Effort:               sess.Effort,
		Created:              sess.Created,
		LastOpened:           sess.LastOpened,
		StoppedAt:            rt.StoppedAt,
		TerminalAt:           rt.TerminalAt,
		State:                rt.State,
		Activity:             rt.Activity,
		DisplayPhase:         state.DisplayPhase(rt),
		Waiting:              rt.Waiting,
		Yolo:                 rt.Yolo,
		YoloPending:          rt.YoloPending,
		YoloError:            rt.YoloError,
		Done:                 rt.Done,
		Failed:               rt.Failed,
		DirExists:            rt.DirExists,
		Locator:              v.catalog.Locators[key],
	}
	if sess.ManagedRun != nil {
		sv.ManagedRunID = sess.ManagedRun.RunID
		sv.ManagedLaunchID = adopt.ManagedLaunchID(*sess)
	} else if sess.Host != "" {
		sv.ManagedLaunchID = sess.PeerLaunchID
	}
	// Catalog.Targets builds private key slices for this observation.
	slices.Sort(sv.LocationKeys)
	screenCtx := v.attachOwnership(&sv, sess, key)
	if target := sess.PeerTarget; sess.Host != "" && target != nil && slices.Contains(sv.LocationKeys, target.Key) {
		sv.PreferredLocationKey = target.Key
		if v.locationKey == "" {
			sv.LocationKey, sv.LocationPath, sv.Mux = target.Key, target.Path, target.Mux
		}
	}
	if v.locationKey != "" && sv.LocationKey != v.locationKey {
		return SessionView{}, false
	}
	if cost := view.Cost(*sess, db); cost >= 0 {
		sv.Cost = cost
		sv.HasCost = true
	}
	ctxSess := *sess
	if ctxSess.CtxWindow <= 0 {
		if h, ok := lookupHarness(v.catalog.cfg.Harnesses, sess.Harness); ok && h.ContextWindows[sess.Model] > 0 {
			ctxSess.CtxWindow = h.ContextWindows[sess.Model]
		}
	}
	if pct, win, ok := view.ContextUsage(ctxSess, db, view.RowMeta{ScreenContext: screenCtx}); ok {
		sv.CtxPct = pct
		sv.HasCtx = true
		if win > 0 {
			sv.CtxWindow = win
		}
	}
	return sv, true
}

func (v *snapshotProjection) sessions(db models.DB, opts ListOptions, stateFilter string) []SessionView {
	c := v.catalog
	views := make([]SessionView, 0, len(c.Sessions)+len(c.NonAgents))
	for i := range c.Sessions {
		sess := &c.Sessions[i]
		if !opts.IncludeArchived && sess.Archived {
			continue
		}
		if opts.Harness != "" && !strings.EqualFold(sess.Harness, opts.Harness) {
			continue
		}
		key := session.Key(*sess)
		rt := c.runtimes[key]
		if !matchesSnapshotStateFilter(stateFilter, rt) {
			continue
		}
		if sv, ok := v.sessionView(sess, key, rt, db); ok {
			views = append(views, sv)
		}
	}

	for _, na := range c.NonAgents {
		pane := c.Targets.NonAgent[na.ID]
		locKey := pane.Location.Key()
		if opts.LocationKey != "" && locKey != opts.LocationKey {
			continue
		}
		views = append(views, SessionView{
			Details:      na.Details,
			Key:          na.ID,
			LivePane:     na.LivePane,
			NonAgent:     true,
			Kind:         "pane",
			Cmd:          na.Process,
			Mux:          cmp.Or(na.Mux, locationViewMux(v.muxName, pane.Location.Instance, nil)),
			State:        state.Live,
			DirExists:    na.Dir == "" || config.DirExists(na.Dir),
			LocationKey:  locKey,
			LocationPath: pane.Location.DisplayPath(),
			PaneID:       pane.ID,
			Locator:      pane.Locator,
		})
	}

	slices.SortStableFunc(views, func(a, b SessionView) int { return compareSessionViews(&a, &b) })
	return views
}

func compareSessionViews(a, b *SessionView) int {
	boolDesc := func(a, b bool) int {
		if a == b {
			return 0
		}
		if a {
			return -1
		}
		return 1
	}
	return cmp.Or(
		boolDesc(a.State == state.Live, b.State == state.Live),
		boolDesc(!a.NonAgent, !b.NonAgent),
		boolDesc(a.Waiting != "", b.Waiting != ""),
		b.Last.Compare(a.Last),
		strings.Compare(a.Key, b.Key),
	)
}

func buildWebKeyMap(cfgKeys map[string]config.StringList) map[string][]string {
	km := keys.BuildWeb(cfgKeys)
	keyMap := make(map[string][]string, len(keys.Defs))
	for _, d := range keys.Defs {
		ks := km.Keys(d.Action)
		if ks == nil {
			ks = []string{}
		}
		keyMap[string(d.Action)] = ks
	}
	return keyMap
}

func (s *Service) buildSnapshotMuxControls(m mux.Multiplexer, cfg config.Config, muxName string, locViews []LocationView) ([]string, map[string]mux.LocationControls, mux.LocationControls) {
	active := mux.ActiveMembers(m, cfg)
	controls := make(map[string]mux.LocationControls, len(active))
	for _, name := range active {
		controls[name] = mux.ControlsFor(m, cfg, name)
	}
	for _, loc := range locViews {
		if loc.RelayActions {
			controls[loc.Mux] = mux.ControlsFor(m, cfg, loc.Mux)
		}
	}
	return active, controls, mux.ControlsFor(m, cfg, muxName)
}

func sessionUnread(sess session.Session, rt state.Runtime) bool {
	switch {
	case rt.Waiting == "input" || rt.Waiting == "auth":
		return cmp.Or(rt.TerminalAt, rt.StoppedAt, sess.Last).After(sess.LastOpened)
	case rt.Activity == state.Working:
		return false
	case rt.Done || rt.Failed || (rt.State == state.Live && !rt.StoppedAt.IsZero()):
		return cmp.Or(rt.TerminalAt, rt.StoppedAt).After(sess.LastOpened)
	default:
		return false
	}
}

func rejectNonAgentID(id string) error {
	if adopt.IsNonAgentID(strings.TrimSpace(id)) {
		return fmt.Errorf("%w: non-agent pane is not an agent Session", ErrInvalidInput)
	}
	return nil
}

func localKey(id string) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("%w: empty session id", ErrInvalidInput)
	}
	if strings.Contains(id, "/") {
		return fmt.Errorf("%w: remote peer Sessions cannot be controlled locally", ErrInvalidInput)
	}
	if mux.IsRawPaneTarget(strings.TrimSpace(id)) {
		// A transport address never identifies a Session. Do not reveal
		// whether the underlying pane exists.
		return ErrNotFound
	}
	return nil
}

func validateMatchID(id string) error {
	if id == "" {
		return fmt.Errorf("%w: empty session id", ErrInvalidInput)
	}
	if host, remoteID, remote := strings.Cut(id, "/"); remote && (host == "" || remoteID == "" || strings.Contains(remoteID, "/")) {
		return fmt.Errorf("%w: invalid peer Session key", ErrInvalidInput)
	}
	return nil
}

func matchSession[T any](rows []T, id string, key func(T) string) (*T, error) {
	if err := validateMatchID(id); err != nil {
		return nil, err
	}
	var match *T
	count := 0
	for i, row := range rows {
		k := key(row)
		if k == id {
			// Exact beats a prefix, but never choose between two exact
			// histories (for example, Pi and OMP sharing a UUID).
			return matchExactSession(rows[i:], id, key)
		}
		if strings.HasPrefix(k, id) && !strings.Contains(k[len(id):], "/") {
			match = &rows[i]
			count++
		}
	}
	if count > 1 {
		return nil, fmt.Errorf("%w: %q matches %d sessions", ErrAmbiguousID, id, count)
	}
	if match == nil {
		return nil, fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	return match, nil
}

func matchExactSession[T any](rows []T, id string, key func(T) string) (*T, error) {
	if err := validateMatchID(id); err != nil {
		return nil, err
	}
	var match *T
	for i := range rows {
		if key(rows[i]) == id {
			if match != nil {
				return nil, fmt.Errorf("%w: %q matches multiple sessions", ErrAmbiguousID, id)
			}
			match = &rows[i]
		}
	}
	if match == nil {
		return nil, fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	return match, nil
}

func (s *Service) resolveLocalSession(cfg config.Config, id string) (session.Session, []session.Session, error) {
	if err := localKey(id); err != nil {
		return session.Session{}, nil, err
	}
	return s.resolveSession(cfg, id)
}

func (s *Service) CanonicalSessionKey(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	if host, remoteID, isPeer, err := splitPeerKey(id); isPeer && err == nil {
		cfg, _, cfgErr := s.configAndMux()
		if cfgErr != nil {
			return id
		}
		if canon := s.canonicalPeerIDForOwner(cfg, host, remoteID, s.defaultPeerOwner(cfg, host)); canon != "" && canon != remoteID {
			return host + "/" + canon
		}
		return id
	}
	now := time.Now()
	s.sessLockMu.Lock()
	defer s.sessLockMu.Unlock()
	if alias, ok := s.localAliases[id]; ok {
		if now.After(alias.expiresAt) {
			delete(s.localAliases, id)
			return id
		}
		if alias.realID != "" {
			return alias.realID
		}
	}
	return id
}

func (s *Service) recordLocalLaunchAlias(launchID, realID string) {
	if launchID == "" || realID == "" || launchID == realID {
		return
	}
	s.sessLockMu.Lock()
	if s.localAliases == nil {
		s.localAliases = map[string]launchAlias{}
	}
	s.localAliases[launchID] = launchAlias{realID: realID, expiresAt: time.Now().Add(launchAliasTTL)}
	s.sessLockMu.Unlock()
}

func (s *Service) resolveSessionFresh(ctx context.Context, cfg config.Config, id string) (session.Session, []session.Session, error) {
	wantOwner := ""
	if host, _, isPeer, err := splitPeerKey(id); isPeer && err == nil {
		wantOwner = s.defaultPeerOwner(cfg, host)
	}
	return s.resolveSessionFreshForOwner(ctx, cfg, id, wantOwner, nil)
}

func (s *Service) resolveSessionFreshForOwner(ctx context.Context, cfg config.Config, id, wantOwner string, wantConn *peerlink.Conn) (session.Session, []session.Session, error) {
	sess, sessions, err := s.resolveSessionForOwner(cfg, id, wantOwner, wantConn)
	if err == nil || !errors.Is(err, ErrNotFound) {
		return sess, sessions, err
	}
	if host, _, isPeer, pErr := splitPeerKey(id); isPeer && pErr == nil {
		relay := wantOwner == "relay" || (wantOwner == "" && s.isRelayHost(cfg, host))
		if s.refreshPeerRoute(ctx, cfg, peerRoute{host: host, relay: relay, conn: wantConn}) {
			return s.resolveSessionForOwner(cfg, id, wantOwner, wantConn)
		}
	}
	return sess, sessions, err
}

func (s *Service) resolveSession(cfg config.Config, id string) (session.Session, []session.Session, error) {
	wantOwner := ""
	if host, _, isPeer, err := splitPeerKey(id); isPeer && err == nil {
		wantOwner = s.defaultPeerOwner(cfg, host)
	}
	return s.resolveSessionForOwner(cfg, id, wantOwner, nil)
}

func (s *Service) resolveSessionForOwner(cfg config.Config, id, wantOwner string, wantConn *peerlink.Conn) (session.Session, []session.Session, error) {
	if host, remoteID, isPeer, err := splitPeerKey(id); isPeer && err == nil {
		if wantOwner == "" {
			wantOwner = s.defaultPeerOwner(cfg, host)
		}
		if wantOwner != "relay" || wantConn == nil {
			id = host + "/" + s.canonicalPeerIDForOwner(cfg, host, remoteID, wantOwner)
		} else {
			id = host + "/" + remoteID
		}
	} else {
		id = s.CanonicalSessionKey(id)
	}
	var sessions []session.Session
	if host, _, remote := strings.Cut(id, "/"); remote {
		if s.hasPeerHost(cfg, host) {
			now := time.Now()
			s.peers.mu.Lock()
			if peer := s.peers.entries[host]; peer != nil &&
				(wantOwner == "" || peer.ownerKind == "" || peer.ownerKind == wantOwner) &&
				(wantOwner != "relay" || wantConn == nil || peer.ownerConn == wantConn) &&
				(wantOwner != "ssh" || sshOwnerTargetMatches(cfg, host, peer)) {
				sessions = peer.sessionsWithPendingLocked(host, now)
			}
			s.peers.mu.Unlock()
		}
	} else {
		sessions = s.indexFn(cfg)
	}
	sess, err := matchSession(sessions, id, session.Key)
	if err != nil {
		return session.Session{}, sessions, err
	}
	return *sess, sessions, nil
}

func (s *Service) Touch(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if adopt.IsNonAgentID(strings.TrimSpace(id)) {
		return nil
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return err
	}
	if r, isPeer, pErr := s.resolvePeerRouteInfo(cfg, id, nil); isPeer {
		if pErr != nil {
			return pErr
		}
		if !r.relay {
			h, ok := findConfiguredHost(cfg, r.host)
			if !ok {
				return fmt.Errorf("%w: unknown host %q", ErrInvalidInput, r.host)
			}
			if _, _, tErr := h.TransportFields(false); tErr != nil {
				return fmt.Errorf("%w: %v", ErrInvalidInput, tErr)
			}
		}
		return RecordOpened(session.Session{Host: r.host, Details: session.Details{ID: r.id}})
	}
	sess, sessions, err := s.resolveLocalSession(cfg, id)
	if errors.Is(err, ErrNotFound) && (adopt.IsNativeID(id) || uuid.Validate(id) == nil) {
		p, paneErr := discoverSessionPane(m, sessions, cfg.HarnessNames(), id)
		if paneErr != nil {
			return paneErr
		}
		if p.ID != "" && (adopt.IsNativeID(id) || verifiedRoutedSession(p, id)) {
			return RecordOpened(session.Session{Details: session.Details{ID: id}})
		}
	}
	if err != nil {
		return err
	}
	return RecordOpened(sess)
}

// Turns returns recent conversation turns for the specified Session.
func (s *Service) Turns(ctx context.Context, id string, limit int, includeTools bool) ([]session.Turn, error) {
	turns, _, err := s.TurnsWithStatus(ctx, id, limit, includeTools)
	return turns, err
}

func (s *Service) TurnsWithStatus(ctx context.Context, id string, limit int, includeTools bool) ([]session.Turn, session.LiveStatus, error) {
	return s.ReadTurns(ctx, id, limit, includeTools, true)
}

func (s *Service) ReadTurns(ctx context.Context, id string, limit int, includeTools, includeStatus bool) ([]session.Turn, session.LiveStatus, error) {
	return s.ReadTurnsWithOptions(ctx, id, TurnOptions{Limit: limit, IncludeTools: includeTools, IncludeStatus: includeStatus, AllowPrefix: true})
}

type turnIndexRead struct {
	cfg  config.Config
	done chan struct{}
	rows []session.Session
}

// Concurrent chat projections can share an in-flight scan, never a completed
// one. These rows are read-only and are not used for actions or routing.
func (s *Service) indexForTurns(ctx context.Context, cfg config.Config) []session.Session {
	s.turnIndexMu.Lock()
	if r := s.turnIndex; r != nil && reflect.DeepEqual(r.cfg, cfg) {
		s.turnIndexMu.Unlock()
		select {
		case <-r.done:
			return r.rows
		case <-ctx.Done():
			return nil
		}
	}
	r := &turnIndexRead{cfg: cfg, done: make(chan struct{})}
	s.turnIndex = r
	s.turnIndexMu.Unlock()

	r.rows = s.indexFn(cfg)
	s.turnIndexMu.Lock()
	if s.turnIndex == r {
		s.turnIndex = nil
	}
	close(r.done)
	s.turnIndexMu.Unlock()
	return r.rows
}

type TurnOptions struct {
	Limit         int
	IncludeTools  bool
	IncludeStatus bool
	TraceSummary  bool
	Watch         bool
	AllowPrefix   bool
	toolText      bool // flat harness tool turns for terminal previews
}

// ReadTurnsWithOptions applies the projection at the owner, before relay
// serialization, and also handles local reads, SSH and older connectors.
// Unless AllowPrefix is set, it requires exact canonical Session identity and
// rejects both prefixes and launch aliases.
func (s *Service) ReadTurnsWithOptions(ctx context.Context, id string, opts TurnOptions) ([]session.Turn, session.LiveStatus, error) {
	turns, ls, _, err := s.readTurns(ctx, id, opts, opts.AllowPrefix)
	if err == nil && opts.TraceSummary {
		turns = stripTraceSummaryBodies(turns)
	}
	return turns, ls, err
}

// ReadRecentTurns serves HTTP /turns (including Web UI and SDK recent). It
// rejects prefix matching while preserving the verified launch-alias contract
// by returning resolvedID atomically whenever a launch alias was resolved, so
// callers never echo a noncanonical ID as exact.
func (s *Service) ReadRecentTurns(ctx context.Context, id string, opts TurnOptions) ([]session.Turn, session.LiveStatus, string, error) {
	opts.AllowPrefix = false
	turns, ls, resolvedID, err := s.readTurns(ctx, id, opts, true)
	if err == nil && opts.TraceSummary {
		turns = stripTraceSummaryBodies(turns)
	}
	return turns, ls, resolvedID, err
}

func stripTraceSummaryBodies(turns []session.Turn) []session.Turn {
	// Never modify a cached transcript that a subsequent expansion needs.
	cloned := false
	for i, turn := range turns {
		if !slices.ContainsFunc(turn.Trace, func(item session.TraceItem) bool {
			return item.Input != "" || item.Output != "" || item.Text != ""
		}) {
			continue
		}
		if !cloned {
			turns = slices.Clone(turns)
			cloned = true
		}
		turns[i].Trace = slices.Clone(turn.Trace)
		for j := range turns[i].Trace {
			item := &turns[i].Trace[j]
			item.Input, item.Output, item.Text = "", "", ""
		}
	}
	return turns
}

func (s *Service) lookupExactPeerTurnsRow(cfg config.Config, host, id string, useRelay bool, relayConn *peerlink.Conn) (session.Session, []session.Session, bool, error) {
	now := time.Now()
	s.peers.mu.Lock()
	defer s.peers.mu.Unlock()
	e := s.peers.entries[host]
	if e == nil || e.lastFetched.IsZero() || e.status != "online" || e.suppressed != "" ||
		useRelay && (e.ownerKind != "relay" || e.ownerConn != relayConn) ||
		!useRelay && (e.ownerKind != "ssh" || !sshOwnerTargetMatches(cfg, host, e)) {
		return session.Session{}, nil, true, ErrNotFound
	}
	stale := now.Sub(e.lastFetched) > peerRefreshInterval
	sessions := e.sessionsWithPendingLocked(host, now)
	row, err := matchExactSession(sessions, host+"/"+id, session.Key)
	if err != nil {
		return session.Session{}, sessions, stale || errors.Is(err, ErrNotFound), err
	}
	return *row, sessions, stale, nil
}

func (s *Service) readTurns(ctx context.Context, id string, opts TurnOptions, allowLaunchAlias bool) ([]session.Turn, session.LiveStatus, string, error) {
	limit, includeTools, includeStatus := opts.Limit, opts.IncludeTools, opts.IncludeStatus
	if err := ctx.Err(); err != nil {
		return nil, session.LiveStatus{}, "", err
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 500 {
		limit = 500
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return nil, session.LiveStatus{}, "", err
	}
	if rawHost, rawID, isPeer, splitErr := splitPeerKey(id); isPeer {
		if splitErr != nil {
			return nil, session.LiveStatus{}, "", splitErr
		}
		if !opts.AllowPrefix && strings.TrimSpace(id) != id {
			return nil, session.LiveStatus{}, "", fmt.Errorf("%w: invalid peer Session key %q", ErrInvalidInput, id)
		}
		r, _, pErr := s.resolvePeerRouteInfo(cfg, id, nil)
		if pErr != nil {
			if !opts.AllowPrefix && errors.Is(pErr, ErrAmbiguousID) {
				// resolvePeerKey uses prefix matching; distinguish multiple
				// prefix matches (ErrNotFound) from duplicate exact IDs.
				exactCount := 0
				s.peers.mu.Lock()
				if e := s.peers.entries[rawHost]; e != nil {
					for _, sv := range e.sessions {
						if sv.Host == rawHost && sv.ID == rawID {
							exactCount++
						}
					}
				}
				s.peers.mu.Unlock()
				if exactCount == 0 {
					return nil, session.LiveStatus{}, "", ErrNotFound
				}
			}
			return nil, session.LiveStatus{}, "", pErr
		}
		host, remoteID, useRelay, relayConn := r.host, r.id, r.relay, r.conn
		wantOwner := r.ownerKind()
		var (
			targetID    string
			resolvedKey string
			sess        session.Session
			peers       []session.Session
			rErr        error
		)
		if opts.AllowPrefix {
			targetID = remoteID
			sess, peers, rErr = s.resolveSessionFreshForOwner(ctx, cfg, host+"/"+remoteID, wantOwner, relayConn)
			if rErr == nil && sess.Host == host && sess.ID != "" {
				targetID = sess.ID
			} else if rErr != nil && !errors.Is(rErr, ErrNotFound) {
				return nil, session.LiveStatus{}, "", rErr
			}
		} else {
			targetID = rawID
			if remoteID != rawID {
				if !allowLaunchAlias {
					return nil, session.LiveStatus{}, "", ErrNotFound
				}
				aliasTarget := s.canonicalPeerIDForOwner(cfg, host, rawID, wantOwner)
				if aliasTarget == rawID || aliasTarget != remoteID {
					return nil, session.LiveStatus{}, "", ErrNotFound
				}
				targetID = aliasTarget
				resolvedKey = host + "/" + aliasTarget
			}
			var needRefresh bool
			sess, peers, needRefresh, rErr = s.lookupExactPeerTurnsRow(cfg, host, targetID, useRelay, relayConn)
			if needRefresh {
				s.refreshPeerRoute(ctx, cfg, r)
				if allowLaunchAlias && targetID == rawID {
					if aliasTarget := s.canonicalPeerIDForOwner(cfg, host, rawID, wantOwner); aliasTarget != rawID {
						targetID = aliasTarget
						resolvedKey = host + "/" + aliasTarget
					}
				}
				sess, peers, _, rErr = s.lookupExactPeerTurnsRow(cfg, host, targetID, useRelay, relayConn)
			}
			if allowLaunchAlias && targetID == rawID && errors.Is(rErr, ErrNotFound) {
				if real, ok := peerLaunchHandoff(peers, host, rawID); ok {
					sess, targetID, resolvedKey, rErr = real, real.ID, session.Key(real), nil
				}
			}
			if rErr != nil {
				return nil, session.LiveStatus{}, "", rErr
			}
		}
		var (
			turns       []session.Turn
			ls          session.LiveStatus
			resolvedID  string
			ownerConn   any
			ownerTarget string
			tErr        error
		)
		if useRelay {
			var rConn any
			opts.Limit = limit
			turns, ls, resolvedID, rConn, tErr = s.relayTurns(ctx, host, targetID, opts, relayConn)
			ownerConn = rConn
			if tErr == nil && !opts.AllowPrefix {
				if _, checkErr := s.requireExpectedRelayConn(host, relayConn); checkErr != nil {
					return nil, session.LiveStatus{}, "", checkErr
				}
			}
		} else {
			if h, ok := findConfiguredHost(cfg, host); ok {
				ownerTarget = sshTargetKey(h)
			}
			turns, ls, resolvedID, tErr = peerTurnsResolved(ctx, cfg, host, targetID, limit, includeTools)
			if tErr == nil && !opts.AllowPrefix {
				if current, _, cfgErr := s.configAndMux(); cfgErr != nil {
					return nil, session.LiveStatus{}, "", cfgErr
				} else if h, ok := findConfiguredHost(current, host); !ok || sshTargetKey(h) != ownerTarget {
					return nil, session.LiveStatus{}, "", ErrNotFound
				}
			}
		}
		if tErr != nil {
			return nil, session.LiveStatus{}, "", tErr
		}
		if resolvedID != "" && resolvedID != targetID {
			if !allowLaunchAlias || sess.Managed || sess.PeerLaunchID != "" {
				return nil, session.LiveStatus{}, "", fmt.Errorf("%w: peer returned a different Session", ErrNotFound)
			}
			// An omp UUID is final, not a provisional handle. An unknown
			// UUID is not evidence of an aliasable launch either.
			if cmp.Or(sess.Format, sess.Harness) == "omp" || rErr != nil && uuid.Validate(targetID) == nil {
				return nil, session.LiveStatus{}, "", fmt.Errorf("%w: peer returned a different Session", ErrNotFound)
			}
			s.recordPeerLaunchAlias(host, targetID, resolvedID, wantOwner, ownerConn, ownerTarget)
			resolvedKey = host + "/" + resolvedID
		}
		if cmp.Or(sess.Format, sess.Harness) == "pi" {
			if (resolvedID == "" || resolvedID == targetID) && adopt.IsNativeID(targetID) && len(turns) == 1 && turns[0].Role == "screen" {
				candidate, ok := piHistoryCandidate(sess, peers, "")
				if ok {
					var history []session.Turn
					var alias string
					n := max(limit, 6)
					if !includeTools {
						n = 6
					}
					if useRelay {
						// The legacy Pi screen match needs full trace text before projection.
						history, _, alias, _, tErr = s.relayTurns(ctx, host, candidate.ID, TurnOptions{Limit: n, IncludeTools: true}, relayConn)
					} else if ownerTarget != "" {
						history, _, alias, tErr = peerTurnsResolved(ctx, cfg, host, candidate.ID, n, true)
					}
					if tErr != nil {
						return nil, session.LiveStatus{}, "", tErr
					}
					if (alias == "" || alias == candidate.ID) && piHistoryMatches(turns[0].Text, history) {
						turns = history
						if includeTools && len(turns) > limit {
							turns = turns[len(turns)-limit:]
						}
					}
				}
			}
			if !includeTools && (len(turns) != 1 || turns[0].Role != "screen") {
				turns = piTextOnly(turns, limit)
			}
		}
		if !includeStatus {
			return turns, session.LiveStatus{}, resolvedKey, nil
		}
		if ls.Empty() {
			rtKey := host + "/" + cmp.Or(resolvedID, targetID)
			if rt, ok := s.peerSessionRuntimeForOwner(host, rtKey, wantOwner, ownerConn, ownerTarget); ok {
				ls = harness.MergeLiveStatus(ls, session.LiveStatus{}, rt.State, rt.Activity, rt.Waiting)
			}
		}
		return turns, ls, resolvedKey, nil
	}
	if !opts.AllowPrefix && strings.TrimSpace(id) != id {
		return nil, session.LiveStatus{}, "", fmt.Errorf("%w: invalid session id", ErrInvalidInput)
	}
	origID := id
	resolvedKey := ""
	if canonical := s.CanonicalSessionKey(id); canonical != origID {
		if !allowLaunchAlias {
			return nil, session.LiveStatus{}, "", ErrNotFound
		}
		id = canonical
		resolvedKey = canonical
	}
	if adopt.IsNonAgentID(id) {
		if m == nil || !m.Active() {
			return nil, session.LiveStatus{}, "", ErrNoMux
		}
		if _, ok := m.(mux.ScreenReader); !ok {
			return []session.Turn{}, session.LiveStatus{}, resolvedKey, nil
		}
		_, screen, rErr := readPreviewScreen(m, nil, session.Session{Details: session.Details{ID: id}, NonAgent: true}, "", cfg.HarnessNames())
		if rErr != nil {
			return nil, session.LiveStatus{}, "", fmt.Errorf("%w: %v", ErrNotFound, rErr)
		}
		text := cleanScreenForChat(screen)
		if text == "" {
			text = strings.TrimSpace(view.ScreenText(screen))
		}
		if text != "" {
			return []session.Turn{{Role: "screen", Text: text}}, session.LiveStatus{}, resolvedKey, nil
		}
		return []session.Turn{}, session.LiveStatus{}, resolvedKey, nil
	}
	opts.Limit = limit
	var sessions []session.Session
	if !adopt.IsNativeID(id) {
		if err := localKey(id); err != nil {
			return nil, session.LiveStatus{}, "", err
		}
		sessions = s.indexForTurns(ctx, cfg)
		if err := ctx.Err(); err != nil {
			return nil, session.LiveStatus{}, "", err
		}
		var (
			row *session.Session
			err error
		)
		if opts.AllowPrefix {
			row, err = matchSession(sessions, id, session.Key)
		} else {
			row, err = matchExactSession(sessions, id, session.Key)
		}
		if err == nil {
			sess := *row
			if sess.AmbiguousHistory {
				return nil, session.LiveStatus{}, "", ErrAmbiguousID
			}
			if opts.Watch && cmp.Or(sess.Format, sess.Harness) == "omp" && sess.File != "" {
				s.watchTurns(sess.ID, sess.File)
			}
			turns := recentSessionTurns(cfg, sess, opts)
			if !includeStatus {
				return turns, session.LiveStatus{}, resolvedKey, nil
			}
			ls := s.localLiveStatus(ctx, cfg, m, sess, sessions)
			return turns, ls, resolvedKey, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return nil, session.LiveStatus{}, "", err
		}
	}
	if allowLaunchAlias && resolvedKey == "" {
		if name, key := adopt.LaunchHandle(id); name != "" && !live.IsOMPLaunch(id) {
			var inv *mux.Inventory
			if key == "" && m != nil && m.Active() {
				_, _, inv, _ = adopt.Discover(m, sessions, cfg.HarnessNames())
			}
			if real, ok := adopt.LaunchedSession(inv, sessions, id, name); ok {
				// A managed handoff is evidence for this read only. Never
				// install it in the routing cache used by mutations.
				if !real.Managed {
					s.recordLocalLaunchAlias(id, real.ID)
				}
				turns := recentSessionTurns(cfg, real, opts)
				var ls session.LiveStatus
				if includeStatus {
					ls = s.localLiveStatus(ctx, cfg, m, real, sessions)
				}
				return turns, ls, real.ID, nil
			}
			if key != "" {
				return nil, session.LiveStatus{}, "", ErrNotFound
			}
		}
	}
	if m != nil && m.Active() {
		omp := live.IsOMPLaunch(id)
		p, err := discoverTurnPane(ctx, m, sessions, cfg.HarnessNames(), id)
		if err != nil {
			return nil, session.LiveStatus{}, "", err
		}
		if omp && !mux.VerifiedOMP(p, id) {
			return nil, session.LiveStatus{}, "", fmt.Errorf("%w: omp has not confirmed Session %q", ErrNotFound, id)
		}
		if p.ID != "" {
			if adopt.IsNativeID(id) && p.Agent == "omp" && !p.SessionVerified {
				if history := s.ternOMPHistory(ctx, cfg, m, p, opts); len(history) != 0 {
					return history, session.LiveStatus{}, resolvedKey, nil
				}
			}
			var ls session.LiveStatus
			var screen string
			if _, ok := m.(mux.ScreenReader); ok {
				raw, surface, rErr := readPaneOutput(ctx, m, p, adopt.IsNativeID(id))
				if surface {
					if rErr != nil {
						return nil, ls, "", rErr
					}
					return []session.Turn{{Role: "screen", Text: raw}}, ls, resolvedKey, nil
				}
				if rErr == nil {
					screen = raw
					if includeStatus {
						ls = harness.MergeLiveStatus(session.LiveStatus{}, harness.ParseLiveScreenStatus(cmp.Or(p.Agent, p.Cmd), screen), state.Live, "", "")
					}
				}
			}
			if verifiedRoutedSession(p, id) {
				// Linked, but no turn has been persisted yet. A startup screen
				// is neither a conversation nor evidence of a failed link.
				return []session.Turn{}, ls, resolvedKey, nil
			}
			if adopt.IsNativeID(id) && mux.IsPiPaneForConfig(p, cfg.HarnessNames(), cfg.Harnesses) {
				if history, ok := s.piPaneHistory(cfg, p, screen, limit, includeTools); ok {
					return history, ls, resolvedKey, nil
				}
			}
			if text := cleanScreenForChat(screen); text != "" {
				return []session.Turn{{Role: "screen", Text: text}}, ls, resolvedKey, nil
			}
			return []session.Turn{}, ls, resolvedKey, nil
		}
	}
	return nil, session.LiveStatus{}, "", fmt.Errorf("%w: session %q", ErrNotFound, id)
}

func discoverTurnPane(ctx context.Context, m mux.Multiplexer, sessions []session.Session, names map[string]bool, id string) (mux.Pane, error) {
	if runtime.GOOS == "darwin" && adopt.IsNativeID(id) && names["omp"] {
		if inv := mux.TernOMPReadInventory(ctx, m, ""); inv != nil {
			if p, err := adopt.NativePane(inv, id, names); err == nil && p.Agent == "omp" && eligibleOMPView(id, p) {
				return p, nil
			}
		}
		if err := ctx.Err(); err != nil {
			return mux.Pane{}, err
		}
	}
	return discoverSessionPane(m, sessions, names, id)
}

func recentSessionTurns(cfg config.Config, s session.Session, opts TurnOptions) []session.Turn {
	if s.Managed && s.File == "" && s.Database == "" {
		return []session.Turn{}
	}
	format := cmp.Or(s.Format, s.Harness)
	limit := opts.Limit
	if opts.IncludeTools {
		if format == "omp" && opts.TraceSummary {
			return session.RecentOMPTrace(s.File, limit, true)
		}
		return session.RecentTurnsWithTraceForConfig(cfg, format, s.ID, s.File, s.Database, s.Isolated, limit)
	}
	if format == "opencode" && s.Database != "" {
		// The search sidecar is plain text, not a JSONL transcript.
		rows, _ := session.OpenCodeTurns(s.Database, s.ID, s.Isolated, 0)
		rows = rows[max(0, len(rows)-limit):]
		turns := make([]session.Turn, len(rows))
		for i, row := range rows {
			at, _ := time.Parse(time.RFC3339Nano, row.Ts)
			turns[i] = session.Turn{Role: row.Role, Text: row.Text, Model: row.Model, Time: at}
		}
		return turns
	}
	return session.RecentTextForSessionWithConfig(cfg, format, s.ID, s.File, limit, opts.toolText)
}

// LocalLiveStatus resolves a local Session's live status through the common
// managed fast-path, Tern/native OMP observation, non-live gate, and screen
// fallback rules shared by Service reads and CLI `ax read`.
func LocalLiveStatus(ctx context.Context, cfg config.Config, m mux.Multiplexer, sess session.Session, sessions []session.Session) session.LiveStatus {
	return localLiveStatusWithOMP(ctx, cfg, m, sess, sessions, muxOMPSavedSession)
}

func (s *Service) localLiveStatus(ctx context.Context, cfg config.Config, m mux.Multiplexer, sess session.Session, sessions []session.Session) session.LiveStatus {
	return localLiveStatusWithOMP(ctx, cfg, m, sess, sessions, s.ompViewFn)
}

func localLiveStatusWithOMP(ctx context.Context, cfg config.Config, m mux.Multiplexer, sess session.Session, sessions []session.Session, probe ompViewProbe) session.LiveStatus {
	if ctx == nil {
		ctx = context.Background()
	}
	if probe == nil {
		probe = muxOMPSavedSession
	}
	format := cmp.Or(sess.Format, sess.Harness)
	tr := session.ReadLiveStatus(format, sess.ID, sess.File, sess.Database)
	if sess.Managed {
		rt := state.ComputeWithConfig(cfg, []session.Session{sess}, nil, nil)[sess.ID]
		if rt.State != state.Live {
			return session.LiveStatus{}
		}
		return harness.MergeLiveStatus(tr, session.LiveStatus{}, rt.State, rt.Activity, rt.Waiting)
	}
	var locators map[string]string
	panePIDs := map[string]int{}
	var livePane mux.Pane
	if m != nil && m.Active() {
		var candidates *mux.Inventory
		if runtime.GOOS == "darwin" && format == "omp" && sess.File != "" {
			// A routed owner need not publish OSC metadata at all.
			if _, routed := live.OMPOwners()[sess.ID]; !routed {
				candidates = mux.TernOMPReadInventory(ctx, m, sess.File)
			}
		}
		if ctx.Err() != nil {
			return session.LiveStatus{}
		}
		if candidates == nil {
			if inspector, ok := m.(mux.Inspector); ok {
				if snap, iErr := mux.InventoryWith(inspector, cfg, nil); iErr == nil {
					snap.IdentifyExternalPanes(cfg)
					candidates = &snap
				}
			}
		}
		_, locs, inv, err := adopt.DiscoverWithInventory(m, sessions, cfg.HarnessNames(), candidates, nil)
		locators = locs
		if inv != nil {
			if p, ok := inv.LiveSessions[sess.ID]; ok {
				livePane = p
			} else if format == "omp" && err == nil && sess.Dir != "" {
				if ompViews(ctx, m, inv, sessions, sess.Dir, probe)[sess.ID].Working {
					return harness.MergeLiveStatus(tr, session.LiveStatus{}, state.Live, state.Working, "")
				}
			} else {
				for _, p := range inv.Panes {
					if p.SessionID == sess.ID && !p.Shell() {
						livePane = p
						break
					}
				}
			}
		}
		if livePane.PID > 0 {
			panePIDs[sess.ID] = livePane.PID
		}
	}
	rt := state.ComputeWithConfig(cfg, []session.Session{sess}, locators, panePIDs)[sess.ID]
	if livePane.ID != "" || sess.LivePane != "" {
		rt.State = state.Live
	}
	if rt.State != state.Live {
		return session.LiveStatus{}
	}
	var sc session.LiveStatus
	if livePane.ID != "" && !livePane.Managed && m != nil {
		if reader, ok := m.(mux.ScreenReader); ok {
			if screen, rErr := reader.ReadScreen(livePane.Target()); rErr == nil {
				sc = harness.ParseLiveScreenStatus(cmp.Or(sess.Harness, format), screen)
			}
		}
	}
	return harness.MergeLiveStatus(tr, sc, rt.State, rt.Activity, rt.Waiting)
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
	Host    string `json:"host,omitempty"`
	Harness string `json:"harness"`
	Title   string `json:"title"`
	Name    string `json:"name,omitempty"`
	Dir     string `json:"dir,omitempty"`
	Matches int    `json:"matches"`
	Lines   []int  `json:"lines,omitempty"`
}

func searchHitKey(host, id string) string {
	if host == "" {
		return id
	}
	return host + "/" + id
}

// Search searches session transcripts, titles, names, and directories across
// local Sessions and configured 1-hop remote peers.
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
	hosts := s.allPeerHosts(cfg)
	eligiblePeers, cachedPeerSessions, skippedOffline := s.searchablePeerHosts(hosts)
	var relaySearchHosts []string
	for _, h := range hosts {
		if s.isRelayHost(cfg, h.Name) && s.relay.get(h.Name) != nil {
			relaySearchHosts = append(relaySearchHosts, h.Name)
		}
	}

	var (
		remoteHits []SearchHit
		peerOK     int
		peerErr    error
		remoteMu   sync.Mutex
		remoteWG   sync.WaitGroup
	)
	if len(eligiblePeers) > 0 {
		remoteWG.Go(func() {
			hits, okCnt, err := peerSearch(ctx, eligiblePeers, query)
			remoteMu.Lock()
			remoteHits = append(remoteHits, hits...)
			peerOK += okCnt
			if peerErr == nil {
				peerErr = err
			}
			remoteMu.Unlock()
		})
	}
	for _, rHost := range relaySearchHosts {
		remoteWG.Go(func() {
			hits, err := s.relaySearchHost(ctx, rHost, query, limit)
			remoteMu.Lock()
			if err != nil {
				if peerErr == nil {
					peerErr = err
				}
			} else {
				peerOK++
				remoteHits = append(remoteHits, hits...)
			}
			remoteMu.Unlock()
		})
	}

	sessions := s.indexFn(cfg)
	qLower := strings.ToLower(query)
	hitsByKey := map[string]SearchHit{}
	// API line numbers refer to the original file, not the text sidecar.
	for match := range SearchTranscripts(cfg, sessions, query, TranscriptSearch{PerFile: 5, Raw: true, Done: ctx.Done()}) {
		sess := match.Row
		hitsByKey[sess.ID] = SearchHit{
			ID: sess.ID, Harness: sess.Harness, Title: sess.Title, Name: sess.Name, Dir: sess.Dir,
			Matches: len(match.Lines), Lines: match.Lines,
		}
	}
	matchMeta := func(sess session.Session) {
		k := searchHitKey(sess.Host, sess.ID)
		if _, exists := hitsByKey[k]; exists {
			return
		}
		if strings.Contains(strings.ToLower(sess.Title), qLower) ||
			strings.Contains(strings.ToLower(sess.Name), qLower) ||
			strings.Contains(strings.ToLower(sess.Dir), qLower) ||
			strings.Contains(strings.ToLower(sess.ID), qLower) ||
			(sess.Host != "" && strings.Contains(strings.ToLower(sess.Host), qLower)) {
			hitsByKey[k] = SearchHit{
				ID:      sess.ID,
				Host:    sess.Host,
				Harness: sess.Harness,
				Title:   sess.Title,
				Name:    sess.Name,
				Dir:     sess.Dir,
				Matches: 1,
			}
		}
	}
	for _, sess := range sessions {
		matchMeta(sess)
	}
	remoteWG.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, rh := range remoteHits {
		k := searchHitKey(rh.Host, rh.ID)
		if prev, exists := hitsByKey[k]; !exists || rh.Matches > prev.Matches {
			hitsByKey[k] = rh
		}
	}
	for _, sess := range cachedPeerSessions {
		matchMeta(sess)
	}
	if (len(eligiblePeers) > 0 || len(relaySearchHosts) > 0 || skippedOffline > 0) && peerOK == 0 && len(hitsByKey) == 0 {
		if peerErr != nil {
			return nil, peerErr
		}
		if len(sessions) == 0 {
			return nil, fmt.Errorf("all configured remote peers are currently unreachable")
		}
	}

	out := slices.Collect(maps.Values(hitsByKey))
	slices.SortFunc(out, func(a, b SearchHit) int {
		return cmp.Or(cmp.Compare(b.Matches, a.Matches), strings.Compare(a.Host, b.Host), strings.Compare(a.ID, b.ID))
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

type ObservabilitySummary struct {
	LocalMetrics     metrics.Snapshot
	SessionStates    map[string]int
	PeerStatusCounts map[string]int
	PeerUp           map[string]bool
}

func (s *Service) ObservabilitySummary(ctx context.Context) (ObservabilitySummary, error) {
	if err := ctx.Err(); err != nil {
		return ObservabilitySummary{}, err
	}
	cfg, _, err := s.configAndMux()
	if err != nil {
		return ObservabilitySummary{}, err
	}
	out := ObservabilitySummary{
		SessionStates: map[string]int{
			"working":  0,
			"waiting":  0,
			"idle":     0,
			"stopped":  0,
			"archived": 0,
		},
		PeerStatusCounts: map[string]int{
			"online":   0,
			"offline":  0,
			"checking": 0,
		},
		PeerUp: map[string]bool{},
	}
	if !strings.EqualFold(strings.TrimSpace(cfg.Mux), "none") {
		out.LocalMetrics = metrics.Build(cfg, models.Load())
	}

	s.hubMu.Lock()
	lastSnap := s.last
	s.hubMu.Unlock()
	if lastSnap != nil {
		for _, sv := range lastSnap.Sessions {
			if sv.Host != "" {
				continue
			}
			out.SessionStates[classifySessionState(sv.Archived, sv.State, sv.Activity, sv.Waiting)]++
		}
	} else {
		out.SessionStates["stopped"] += len(out.LocalMetrics.Sessions)
	}

	hosts := s.allPeerHosts(cfg)
	if len(hosts) > 0 {
		localNodeID := axdir.LoadOrCreateNodeID(cfg.NodeID)
		peerSessions, peerRT, _, peerStatuses := s.peerSnapshot(hosts, localNodeID)
		configured := map[string]bool{}
		for _, h := range hostreg.Merge(cfg.Hosts) {
			if n := strings.TrimSpace(h.Name); n != "" {
				configured[n] = true
			}
		}
		for _, p := range cfg.Server.Peers {
			if n := strings.TrimSpace(p.Name); n != "" {
				configured[n] = true
			}
		}
		for _, h := range hosts {
			st := peerStatuses[h.Name]
			if st == "self" || st == "duplicate" {
				continue
			}
			bucket := "checking"
			if st == "online" || st == "offline" {
				bucket = st
			}
			out.PeerStatusCounts[bucket]++
			if configured[h.Name] {
				out.PeerUp[h.Name] = st == "online"
			}
		}
		for _, ps := range peerSessions {
			key := ps.Host + "/" + ps.ID
			rt := peerRT[key]
			out.SessionStates[classifySessionState(ps.Archived, rt.State, rt.Activity, rt.Waiting)]++
		}
	}
	return out, nil
}

func classifySessionState(archived bool, st, act, waiting string) string {
	if archived {
		return "archived"
	}
	if st != state.Live {
		return "stopped"
	}
	if waiting != "" {
		return "waiting"
	}
	if act == state.Working {
		return "working"
	}
	return "idle"
}

func localOMP(sess session.Session) bool {
	return sess.Host == "" && cmp.Or(sess.Format, sess.Harness) == "omp"
}

func focusPane(sess session.Session, inv *mux.Inventory) (mux.Pane, bool) {
	if inv == nil {
		return mux.Pane{}, false
	}
	if localOMP(sess) {
		return mux.OMPPane(inv.Panes, sess.ID)
	}
	p, ok := inv.LiveSessions[session.Key(sess)]
	return p, ok
}

func focusTarget(sess session.Session, inv *mux.Inventory, locators map[string]string) string {
	if p, ok := focusPane(sess, inv); ok && p.Target() != "" {
		return p.Target()
	}
	if localOMP(sess) {
		return ""
	}
	return locators[session.Key(sess)]
}

// A viewer is never a fallback input or stop path. Pin the process seen by
// the index, then require the same generation at the point of mutation.
func managedOwner(id string, sess session.Session) (broker.Info, bool, error) {
	info, ok := broker.Lookup(id)
	if !ok && !sess.Managed && sess.ManagedRun == nil && sess.ManagedRunID == "" {
		return broker.Info{}, false, nil
	}
	if !ok || info.ID != id || info.RunID == "" ||
		sess.Managed && sess.ManagedRun == nil && sess.ManagedRunID == "" ||
		sess.ManagedRun != nil && sess.ManagedRun.RunID != info.RunID ||
		sess.ManagedRunID != "" && sess.ManagedRunID != info.RunID ||
		sess.Harness != "" && sess.Harness != info.Harness {
		return broker.Info{}, false, fmt.Errorf("%s: %w", id, ErrManagedChanged)
	}
	return info, true, nil
}

func managedFocusError(key string) error {
	id := "ID"
	if strings.Contains(key, "/") {
		id = "host/ID"
	}
	return fmt.Errorf("%w: managed Sessions cannot be focused; run 'ax attach %s' in the terminal you want to use", ErrInvalidInput, id)
}

// Focus is for native terminals. A managed client must attach for itself.
func (s *Service) Focus(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return err
	}
	if r, peer, err := s.resolvePeerRouteInfo(cfg, id, checkPeerFocus); peer && (err != nil || r.relay) {
		if err != nil {
			return err
		}
		_, err = s.relayLocation(ctx, r.host, r.conn, mux.Location{}, "focus-session", r.id)
		return err
	}
	if err := localKey(id); err != nil {
		return err
	}
	if adopt.IsNonAgentID(id) || adopt.IsNativeID(id) {
		if m == nil || !m.Active() {
			return ErrNoMux
		}
		return FocusTerminal(m, cfg, id)
	}
	sess, sessions, err := s.resolveLocalSession(cfg, id)
	if err == nil {
		if _, managed, ownerErr := managedOwner(sess.ID, sess); ownerErr != nil {
			return ownerErr
		} else if managed {
			return managedFocusError(sess.ID)
		}
	} else if errors.Is(err, ErrNotFound) {
		if _, managed := broker.Lookup(id); managed {
			return managedFocusError(id)
		}
	}
	if m == nil || !m.Active() {
		return ErrNoMux
	}
	if errors.Is(err, ErrNotFound) && uuid.Validate(id) == nil {
		p, paneErr := discoverSessionPane(m, sessions, cfg.HarnessNames(), id)
		if paneErr != nil {
			return paneErr
		}
		if p.Managed {
			return ErrManagedChanged
		}
		if verifiedRoutedSession(p, id) {
			return m.Focus(p.Target())
		}
	}
	if err != nil {
		return err
	}
	_, locators, inv, err := adopt.Discover(m, sessions, cfg.HarnessNames())
	if err != nil {
		return err
	}
	if inv != nil && inv.LiveSessions[sess.ID].Managed {
		return ErrManagedChanged
	}
	win := focusTarget(sess, inv, locators)
	if win == "" {
		return fmt.Errorf("%w: session %q is not running in %s", ErrNotFound, sess.ID, mux.BackendName(m, cfg))
	}
	return m.Focus(win)
}

// ResumeOptions controls resuming a saved Session inside the active multiplexer.
type ResumeOptions struct {
	ID            string          `json:"id"`
	Model         string          `json:"model,omitempty"`
	Yolo          bool            `json:"yolo,omitempty"`
	Args          string          `json:"args,omitempty"`
	Target        string          `json:"target,omitempty"`
	Location      *TargetLocation `json:"location,omitempty"`
	NoFocus       bool            `json:"no_focus,omitempty"`
	RestoreTarget bool            `json:"restore_target,omitempty"`
	tmuxViewer    bool
	forMessage    bool
}

// Resume starts stopped Sessions or focuses unmanaged terminals. NoFocus
// ensures a managed Session is running without creating a terminal client.
func (s *Service) Resume(ctx context.Context, opts ResumeOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return err
	}
	check := checkPeerControl
	if !opts.NoFocus && !opts.Yolo {
		check = checkPeerFocus
	}
	if r, isPeer, pErr := s.resolvePeerRouteInfo(cfg, opts.ID, check); isPeer {
		if pErr != nil {
			return pErr
		}
		return s.dispatchPeerAction(cfg, r,
			func(conn *peerlink.Conn) error { return s.relayResume(ctx, r.host, r.id, opts, conn) },
			func() error { return peerResume(ctx, cfg, r.host, r.id, opts) },
		)
	}
	if err := localKey(opts.ID); err != nil {
		return err
	}
	if err := rejectNonAgentID(opts.ID); err != nil {
		return err
	}
	sess, sessions, err := s.resolveLocalSession(cfg, opts.ID)
	if err != nil {
		return err
	}
	unlock := s.lockSession(sess.ID)
	defer unlock()
	return s.resumeWithFileLock(ctx, cfg, m, sess, sessions, opts)
}

func (s *Service) canStartDetached(cfg config.Config) bool {
	return broker.Available() && (s.allowHeadless || !strings.EqualFold(strings.TrimSpace(cfg.Mux), "none"))
}

func hasLaunchMux(m mux.Multiplexer) bool {
	return m != nil && m.Active() && m.HasWindows()
}

// WithResumeLock serializes local start decisions across AX processes. Use
// the resolved Session ID, not a prefix. This is not the owner's live claim:
// a mux child can start after placement returns, and must claim for itself.
func WithResumeLock(id string, start func() error) error {
	return axdir.WithLock(resumeLockPath(id), start)
}

func resumeLockPath(id string) string {
	sum := sha256.Sum256([]byte(id))
	return filepath.Join(axdir.State("locks"), "resume-"+hex.EncodeToString(sum[:12])+".lock")
}

func (s *Service) resumeWithFileLock(ctx context.Context, cfg config.Config, m mux.Multiplexer, sess session.Session, sessions []session.Session, opts ResumeOptions) error {
	return WithResumeLock(sess.ID, func() error {
		return s.resumeUnlocked(ctx, cfg, m, sess, sessions, opts, nil)
	})
}

// A non-nil started requires a stopped Session and receives only this
// invocation's generation. Ordinary Resume can still join an existing run.
func (s *Service) resumeUnlocked(ctx context.Context, cfg config.Config, m mux.Multiplexer, sess session.Session, sessions []session.Session, opts ResumeOptions, started *broker.Info) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if sess.ObservedOnly {
		return ErrObservedOnly
	}
	info, managed, err := managedOwner(sess.ID, sess)
	if err != nil {
		return err
	}
	if started != nil && (managed || s.wasRecentlyOpened(sess.ID)) {
		return ErrRunChanged
	}
	hasDestination := opts.Location != nil || opts.Target != "" || opts.RestoreTarget
	if (!managed || opts.Yolo) && !hasLaunchMux(m) && (!s.canStartDetached(cfg) || hasDestination) {
		return ErrNoMux
	}
	if managed {
		if opts.Yolo {
			sess.Managed, sess.ManagedRun, sess.ManagedRunID = true, &info, info.RunID
			return s.applyPermissions(ctx, cfg, m, sess, "on")
		}
		if hasDestination {
			return fmt.Errorf("%w: Session %q is live; visit it without a resume destination", ErrInvalidInput, sess.ID)
		}
		if opts.NoFocus || opts.forMessage {
			return nil
		}
		return managedFocusError(sess.ID)
	}
	h, ok := lookupHarness(cfg.Harnesses, sess.Harness)
	if !ok {
		return fmt.Errorf("unknown harness %q", sess.Harness)
	}
	_, locators, inv, err := adopt.Discover(m, sessions, cfg.HarnessNames())
	if err != nil {
		return err
	}
	if inv != nil && inv.LiveSessions[sess.ID].Managed {
		return fmt.Errorf("cannot verify the managed owner of Session %q", sess.ID)
	}
	if err := checkResumeObservation(ctx, m, inv, sessions, sess, s.ompViewFn); err != nil {
		return err
	}
	if started != nil {
		if locators[sess.ID] != "" || focusTarget(sess, inv, locators) != "" {
			return ErrRunChanged
		}
		if inv != nil {
			if _, live := inv.LiveSessions[sess.ID]; live {
				return ErrRunChanged
			}
		}
	} else if !opts.Yolo {
		// A recent placement suppresses duplicates while the child starts.
		// It cannot turn a launch tag or an old locator into a focus route.
		if s.wasRecentlyOpened(sess.ID) {
			if opts.NoFocus {
				return nil
			}
			if inv != nil {
				if err := inv.UnverifiedSessionError(sess.ID, sess.Harness, cfg.Harnesses); err != nil {
					return err
				}
				if err := uniqueEditPane(inv, sess.ID); err != nil {
					return err
				}
				if p, ok := focusPane(sess, inv); ok && !p.Managed && confirmedEditPane(cfg, sess, p, cfg.HarnessNames()) {
					return m.Focus(p.Target())
				}
			}
			return fmt.Errorf("%w: Session %q was just opened; refresh to verify its Location", ErrNotFound, sess.ID)
		}
		win := focusTarget(sess, inv, locators)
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
		alreadyLive := s.wasRecentlyOpened(sess.ID)
		if !alreadyLive && inv != nil {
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
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(opts.Args) != "" {
		if _, err := shell.SplitPosix(strings.TrimSpace(opts.Args)); err != nil {
			return fmt.Errorf("%w: invalid resume arguments: %v", ErrInvalidInput, err)
		}
	}
	if inv != nil {
		if err := inv.UnverifiedSessionError(sess.ID, sess.Harness, cfg.Harnesses); err != nil {
			return err
		}
	}
	if opts.forMessage && stockPiResume(h) {
		probeCtx, cancel := context.WithTimeout(ctx, time.Second)
		probe := exec.CommandContext(probeCtx, "pi", "--no-extensions", "--help")
		probe.Dir = sess.Dir
		probe.Env = shell.MergeEnv(os.Environ(), []string{"PI_OFFLINE=1"})
		help, err := probe.Output()
		cancel()
		if err == nil && strings.Contains(string(help), "--tui-mode ") {
			opts.Args = "--tui-mode regular"
		}
	}
	if !hasLaunchMux(m) {
		info, err := s.resumeDetached(ctx, cfg, h, sess, opts.Model, opts.Yolo, opts.Args)
		if started != nil {
			*started = info
		}
		return err
	}
	res, err := planResumeCommand(ctx, cfg, h, sess, opts.Model, opts.Yolo, opts.Args, started != nil)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var (
		destination string
		dst         mux.Location
		target      string
	)
	if opts.RestoreTarget {
		dst, err = rememberedTarget(inv, sess.ID)
		if err != nil {
			return err
		}
		destination = dst.Instance
	} else if opts.Location != nil {
		destination = opts.Location.Instance
	} else {
		target, err = launchTarget(m, cfg, strings.TrimSpace(opts.Target), sess.Labels, "", !opts.NoFocus && !opts.tmuxViewer)
		if err != nil {
			return err
		}
		if opts.tmuxViewer && inv != nil && strings.HasPrefix(inv.Scope, "composite:") {
			_, group, tagged := strings.Cut(target, "::")
			if tagged {
				target = group
			}
			target = "tmux::" + target
		}
		destination = target
	}
	confirmRoute := res.trackRoute && routedMuxBackend(m, cfg, destination)
	if res.key != "" && (started != nil || confirmRoute) {
		cancel, err := broker.ExpectLaunch(sess.ID, res.key)
		if err != nil {
			return err
		}
		defer cancel()
	}
	var (
		placedPane  string
		alreadyLive bool
	)
	if opts.RestoreTarget {
		if err := restoreSessionWindow(m, dst, mux.AgentPlacement{Agent: sess.ID, Dir: res.dir, Command: res.command, Harness: sess.Harness}, !opts.NoFocus); err != nil {
			if !errors.Is(err, mux.ErrAlreadyLive) {
				return err
			}
			alreadyLive = true
		}
	} else if opts.Location != nil {
		placed, pane, err := s.placeAgentInLocation(cfg, m, opts.Location, res.dir, view.WindowTitle(sess, mux.BackendName(m, cfg)), sess.ID, res.command)
		if err != nil {
			return err
		}
		placedPane = pane
		if err := focusPlacedRex(m, placed, pane, !opts.NoFocus); err != nil {
			return err
		}
	} else {
		if err := m.Open(res.dir, view.WindowTitle(sess, mux.BackendName(m, cfg)), res.command, sess.ID, target, !opts.NoFocus); err != nil {
			return err
		}
	}
	// Keep the cross-process resume lock until the child confirms this run and active UUID.
	var confirmedInfo broker.Info
	if alreadyLive {
		if started != nil {
			return ErrRunChanged
		}
	} else if confirmRoute {
		if _, confirmedInfo, err = waitForRoutedLaunchOwner(ctx, m, sess.ID, placedPane, res.key, res.key != ""); err != nil {
			return err
		}
	}
	s.markRecentlyOpened(sess.ID)
	if started != nil {
		if confirmedInfo.RunID != "" {
			*started = confirmedInfo
			return nil
		}
		*started, err = awaitTerminalStart(ctx, sess.ID, res.key)
		return err
	}
	return nil
}

// routedMuxBackend reports whether destination runs on a mux that verifies
// routed Pi and OMP launches via native inventory.
func routedMuxBackend(m mux.Multiplexer, cfg config.Config, destination string) bool {
	return slices.Contains([]string{"tmux", "tern", "rex"}, mux.LaunchBackendName(m, cfg, destination))
}

func focusPlacedRex(m mux.Multiplexer, placed mux.Location, pane string, focus bool) error {
	if !focus || !strings.HasPrefix(placed.Instance, "rex:") {
		return nil
	}
	return focusNewBlock(m, pane)
}

func focusNewBlock(m mux.Multiplexer, pane string) error {
	if pane == "" {
		return errors.New("Rex did not confirm the new block; refresh before retrying")
	}
	if err := m.Focus(pane); err != nil {
		return fmt.Errorf("created %s but could not focus it; do not relaunch: %w", pane, err)
	}
	return nil
}

func (s *Service) placeAgentInLocation(cfg config.Config, m mux.Multiplexer, loc *TargetLocation, placeDir, title, agentID, cmd string) (mux.Location, string, error) {
	placed, pane, err := placeLaunch(cfg, m, loc.ToMux(), mux.AgentPlacement{
		Dir: placeDir, Title: title, Agent: agentID, Command: cmd,
	}, false, false)
	if !placed.IsTarget() {
		placed = mux.Location{}
	}
	return placed, pane, err
}

func rememberedTarget(inv *mux.Inventory, id string) (mux.Location, error) {
	if inv == nil || inv.Scope == "" {
		return mux.Location{}, fmt.Errorf("%w: location history unavailable", ErrInvalidInput)
	}
	records, err := mux.EditLocationHistory(inv.Scope, nil)
	if err != nil {
		return mux.Location{}, err
	}
	var best mux.Location
	var latest, ambiguous bool
	for _, rec := range records {
		recent := slices.Contains(rec.Latest, id)
		if !rec.IsTarget() || (!recent && !slices.Contains(rec.Agents, id)) {
			continue
		}
		if !best.IsTarget() || recent && !latest {
			best, latest, ambiguous = rec.Location, recent, false
		} else if recent == latest {
			ambiguous = true
		}
	}
	if ambiguous {
		return mux.Location{}, fmt.Errorf("%w: multiple remembered Locations for %q", ErrInvalidInput, id)
	}
	if !best.IsTarget() {
		return mux.Location{}, fmt.Errorf("%w: no remembered Location for %q", ErrNotFound, id)
	}
	return best, nil
}

const recentOpenGrace = 3 * time.Second

func (s *Service) markRecentlyOpened(id string) {
	if id == "" {
		return
	}
	s.sessLockMu.Lock()
	if s.recentOpens == nil {
		s.recentOpens = map[string]time.Time{}
	}
	now := time.Now()
	s.recentOpens[id] = now
	for k, t := range s.recentOpens {
		if now.Sub(t) > recentOpenGrace*2 {
			delete(s.recentOpens, k)
		}
	}
	s.sessLockMu.Unlock()
}

func (s *Service) wasRecentlyOpened(id string) bool {
	if id == "" {
		return false
	}
	s.sessLockMu.Lock()
	t, ok := s.recentOpens[id]
	s.sessLockMu.Unlock()
	return ok && time.Since(t) < recentOpenGrace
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

	DelegateParent string `json:"-"` // Explicit detached CLI launches only.
}

// ValidDelegateParent accepts full native Session IDs, never prefixes or pane handles.
func ValidDelegateParent(id string) bool {
	return scrollbackSessionIDRe.MatchString(id) && id != "00000000-0000-0000-0000-000000000000"
}

// LaunchResult identifies a newly opened Session.
type LaunchResult struct {
	ID              string          `json:"id"`
	ManagedLaunchID string          `json:"managed_launch_id,omitempty"`
	ManagedRunID    string          `json:"managed_run_id,omitempty"`
	Host            string          `json:"host,omitempty"`
	Harness         string          `json:"harness"`
	Format          string          `json:"format,omitempty"`
	Dir             string          `json:"dir"`
	PaneID          string          `json:"pane_id,omitempty"`
	Location        *TargetLocation `json:"location,omitempty"`
}

// Launch starts a new native coding-agent Session (or plain shell) in the active
// multiplexer locally, or directly inside a configured remote [[host]] peer's
// multiplexer over 1-hop SSH (requiring no local multiplexer on a gateway node).
func (s *Service) Launch(ctx context.Context, opts LaunchOptions) (LaunchResult, error) {
	if err := ctx.Err(); err != nil {
		return LaunchResult{}, err
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return LaunchResult{}, err
	}
	hostName := strings.TrimSpace(opts.Host)
	if hostName != "" && !strings.EqualFold(hostName, "local") {
		var (
			res         LaunchResult
			ownerKind   string
			ownerConn   any
			ownerTarget string
			err         error
		)
		if s.isRelayHost(cfg, hostName) {
			ownerKind = "relay"
			res, ownerConn, err = s.relayLaunch(ctx, cfg, hostName, opts)
		} else {
			ownerKind = "ssh"
			if h, ok := findConfiguredHost(cfg, hostName); ok {
				ownerTarget = sshTargetKey(h)
			}
			res, err = peerLaunch(ctx, cfg, hostName, opts)
		}
		if err != nil {
			return res, err
		}
		s.recordLaunchedPeerSession(res.Host, res, ownerKind, ownerConn, ownerTarget)
		s.invalidatePeer(cfg, res.Host)
		return res, nil
	}
	headless := !hasLaunchMux(m)
	if headless && (!s.canStartDetached(cfg) || opts.Location != nil || opts.Target != "") {
		return LaunchResult{}, ErrNoMux
	}

	dir := strings.TrimSpace(opts.Dir)
	if dir == "" {
		return LaunchResult{}, fmt.Errorf("%w: dir is required", ErrInvalidInput)
	}
	hName := cmp.Or(strings.TrimSpace(opts.Harness), cfg.DefaultHarness)
	if hName == "" && len(cfg.Harnesses) > 0 {
		hName = cfg.Harnesses[0].Name
	}

	newID := uuid.NewString()
	dir = config.ExpandHome(dir)
	if !config.DirExists(dir) {
		return LaunchResult{}, fmt.Errorf("%w: directory does not exist: %s", ErrInvalidInput, dir)
	}
	var destination string
	if opts.Location != nil {
		destination = opts.Location.Instance
	} else if !headless {
		var labels []string
		if opts.DelegateParent != "" && cfg.MuxGroup == "ax.parent" {
			labels = []string{"ax.parent=" + opts.DelegateParent}
		}
		destination, err = launchTarget(m, cfg, opts.Target, labels, dir, opts.Focus)
		if err != nil {
			return LaunchResult{}, err
		}
	}
	var (
		cmd             string
		title           string
		placeDir        = dir
		format          string
		waitRoute       bool
		managedLaunchID string
		launchKey       string
		cancelLaunch    func()
	)
	if strings.EqualFold(hName, "shell") {
		if headless {
			return LaunchResult{}, ErrNoMux
		}
		hName = "shell"
		sh := cmp.Or(strings.TrimSpace(cfg.Shell), os.Getenv("SHELL"), "/bin/sh")
		cmd = "exec " + shell.QuotePosix(sh) + " -l"
		title = "shell:" + filepath.Base(dir)
	} else {
		h, ok := lookupHarness(cfg.Harnesses, hName)
		if !ok {
			return LaunchResult{}, fmt.Errorf("%w: unknown harness %q", ErrInvalidInput, hName)
		}
		hName, format = h.Name, h.Format
		launchOpts := harness.LaunchPlanOptions{
			Dir: dir, NewID: newID, Model: opts.Model, Yolo: opts.Yolo, Args: opts.Args,
		}
		if headless {
			return s.launchDetached(ctx, cfg, h, launchOpts, opts.DelegateParent)
		}
		launch, err := buildLaunchCommand(ctx, cfg, h, launchOpts, (h.Format == "pi" || h.Format == "omp") && routedMuxBackend(m, cfg, destination))
		if err != nil {
			return LaunchResult{}, err
		}
		newID = launch.id
		cancelLaunch, err = adopt.TrackLaunch(newID, h, launch.key)
		if err != nil {
			return LaunchResult{}, err
		}
		if cancelLaunch != nil {
			managedLaunchID = newID
		}
		cmd, placeDir, waitRoute = launch.command, launch.dir, launch.trackRoute
		dir = placeDir
		title = h.Name + ":" + filepath.Base(dir)
		launchKey = launch.key
	}
	placementAgent := newID
	if hName == "shell" {
		placementAgent = ""
	}
	var beforePanes map[string]bool
	if hName == "shell" {
		if inspector, ok := m.(mux.Inspector); ok {
			if inv, invErr := inspector.Inventory(); invErr == nil {
				beforePanes = make(map[string]bool, len(inv.Panes))
				for _, p := range inv.Panes {
					beforePanes[p.ID] = true
				}
			}
		}
	}
	var (
		placedLoc    mux.Location
		placedPaneID string
	)
	if opts.Location != nil {
		placedLoc, placedPaneID, err = placeLaunch(cfg, m, opts.Location.ToMux(), mux.AgentPlacement{
			Dir: placeDir, Title: title, Agent: placementAgent, Command: cmd,
		}, false, opts.Focus)
	} else {
		err = m.Open(placeDir, title, cmd, placementAgent, destination, opts.Focus)
	}
	if err != nil {
		if cancelLaunch != nil {
			cancelLaunch()
		}
		return LaunchResult{}, err
	}

	res := LaunchResult{ID: newID, Harness: hName, Format: format, Dir: dir, PaneID: placedPaneID, ManagedLaunchID: managedLaunchID}
	if placedLoc.IsTarget() {
		locCopy := toTargetLocation(placedLoc)
		res.Location = &locCopy
	}
	if err := focusPlacedRex(m, placedLoc, placedPaneID, opts.Focus); err != nil {
		return res, err
	}
	if waitRoute {
		p, _, err := waitForRoutedLaunchOwner(ctx, m, newID, placedPaneID, launchKey, false)
		if err != nil {
			return res, err
		}
		res.PaneID = p.ID
		if res.Location == nil {
			loc := toTargetLocation(p.Location)
			res.Location = &loc
		}
	} else if opts.DelegateParent != "" && (managedLaunchID != "" || adopt.LaunchHarness(newID) != "") {
		// Some harnesses choose their own ID. The mux tag is only a launch
		// handle; never persist a label against it or guess by directory.
		p, err := waitForDelegateSession(ctx, m, cfg, res)
		if err != nil {
			return res, err
		}
		loc := toTargetLocation(p.Location)
		res.ID, res.PaneID, res.Location = p.SessionID, p.ID, &loc
	} else if res.PaneID == "" || res.Location == nil {
		if inspector, ok := m.(mux.Inspector); ok {
			_, _ = pollUntil(ctx, 1200*time.Millisecond, 60*time.Millisecond, func(context.Context) (bool, error) {
				inv, invErr := inspector.Inventory()
				if invErr != nil {
					return false, nil
				}
				var (
					p     mux.Pane
					found bool
				)
				if hName == "shell" {
					p, found = findLaunchedShellPane(&inv, beforePanes, placedLoc)
				} else {
					p, found = findLaunchedPane(&inv, newID)
				}
				if found {
					res.PaneID = p.ID
					locCopy := toTargetLocation(p.Location)
					res.Location = &locCopy
					return true, nil
				}
				return false, nil
			})
		}
	}
	return labelDelegate(res, opts.DelegateParent)
}

func (s *Service) launchDetached(ctx context.Context, cfg config.Config, h config.Harness, opts harness.LaunchPlanOptions, parent string) (LaunchResult, error) {
	plan, err := harness.PlanLaunch(cfg, h, opts)
	if err != nil {
		return LaunchResult{}, err
	}
	trackRoute := trackLaunchRoute(h, plan, opts.NewID)
	plan, err = harness.ManagedPlan(h, opts.NewID, plan)
	if err != nil {
		return LaunchResult{}, err
	}
	var key string
	if plan.Managed() {
		key = plan.Argv[2]
	}
	cancelLaunch, err := adopt.TrackLaunch(opts.NewID, h, key)
	if err != nil {
		return LaunchResult{}, err
	}
	if cancelLaunch != nil {
		defer cancelLaunch()
	}
	info, err := harness.StartDetached(ctx, h, opts.NewID, plan.Dir, plan)
	if err != nil {
		return LaunchResult{}, err
	}
	res := LaunchResult{ID: cmp.Or(info.ID, opts.NewID), Harness: h.Name, Format: h.Format, Dir: plan.Dir}
	if info.InitialLaunch {
		res.ManagedLaunchID, res.ManagedRunID = info.LaunchID, info.RunID
	}
	if trackRoute {
		if err := WaitForDetachedRoute(ctx, info); err != nil {
			return res, err
		}
	}
	if parent != "" && cancelLaunch != nil {
		// Native IDs chosen by the harness cannot be inferred from cwd or
		// a later Session at a Target. Only follow this launch generation.
		timedOut, err := pollUntil(ctx, 8*time.Second, 200*time.Millisecond, func(wait context.Context) (bool, error) {
			if res.ID != opts.NewID && ValidDelegateParent(res.ID) {
				return true, nil
			}
			if wait.Err() != nil {
				return false, nil
			}
			for _, current := range broker.List() {
				if current.InitialLaunch && current.RunID == info.RunID && current.LaunchID == opts.NewID {
					res.ID = current.ID
					return res.ID != opts.NewID && ValidDelegateParent(res.ID), nil
				}
			}
			return false, nil
		})
		if timedOut {
			return res, fmt.Errorf("worker did not confirm its Session ID; ax.parent not set: %w", err)
		}
	}
	return labelDelegate(res, parent)
}

func labelDelegate(res LaunchResult, parent string) (LaunchResult, error) {
	if parent != "" {
		// The new UUID may not have a transcript yet. Update it exactly,
		// without the prefix resolution used by interactive metadata edits.
		if err := meta.Update(res.ID, func(m *meta.Meta) {
			m.Labels = session.EditLabels(m.Labels, "ax.parent="+parent)
		}); err != nil {
			return res, fmt.Errorf("could not save ax.parent: %w", err)
		}
	}
	return res, nil
}

func waitForDelegateSession(ctx context.Context, m mux.Multiplexer, cfg config.Config, launch LaunchResult) (mux.Pane, error) {
	inspector, ok := m.(mux.Inspector)
	if !ok {
		return mux.Pane{}, errors.New("cannot verify worker Session without Location inventory; ax.parent not set")
	}
	names := cfg.HarnessNames()
	var found mux.Pane
	timedOut, err := pollUntil(ctx, 8*time.Second, 200*time.Millisecond, func(context.Context) (bool, error) {
		inv, err := inspector.Inventory()
		if err != nil {
			return false, fmt.Errorf("cannot verify worker Session; ax.parent not set: %w", err)
		}
		var matched mux.Pane
		for _, p := range inv.Panes {
			if p.Tag != launch.ID || p.Dead || p.Shell() || !p.SessionVerified || p.SessionID == launch.ID ||
				!ValidDelegateParent(p.SessionID) || p.HarnessForConfig(names, cfg.Harnesses) != launch.Harness || !p.Location.IsTarget() {
				continue
			}
			if launch.PaneID != "" && stripCompositePrefix(p.ID) != stripCompositePrefix(launch.PaneID) {
				continue
			}
			if matched.SessionID != "" && matched.SessionID != p.SessionID {
				return false, errors.New("ambiguous worker Session; ax.parent not set")
			}
			matched = p
		}
		if matched.SessionID != "" {
			found = matched
			return true, nil
		}
		return false, nil
	})
	if timedOut {
		return mux.Pane{}, fmt.Errorf("worker did not confirm its Session ID; ax.parent not set: %w", err)
	}
	return found, err
}

// SendOptions delivers text or an interrupt signal to a live Session.
// RunID pins a local submit or interrupt, or a stage on a capable owner.
// A pinned operation never resumes a Session or falls back to another route.
type SendOptions struct {
	waitForPi       bool
	RunID           string `json:"run_id,omitempty"`
	ResumeIfStopped bool   `json:"resume_if_stopped,omitempty"`
	RequestID       string `json:"request_id,omitempty"`
	ID              string `json:"id"`
	Text            string `json:"text,omitempty"`
	Enter           bool   `json:"enter"`
	Interrupt       bool   `json:"interrupt,omitempty"`
}

type sendInput struct {
	id, runID                string
	enter, interrupt, resume bool
	textHash                 [32]byte
}

type sendReceipt struct {
	input   sendInput
	outcome error
	expires time.Time
}

var (
	ErrDeliveryUnknown = errors.New("delivery unconfirmed; check the Session before sending again")
	ErrRunChanged      = fmt.Errorf("run_id: %w", ErrManagedChanged)
)

func IsDeliveryUnknown(err error) bool {
	return errors.Is(err, ErrDeliveryUnknown) || errors.Is(err, live.ErrCodexDeliveryUnknown) || errors.Is(err, broker.ErrDeliveryUnknown)
}

// Send delivers text or Ctrl-C to a running Session through its multiplexer
// (or forwards over SSH for a configured remote peer Session).
func (s *Service) Send(ctx context.Context, opts SendOptions) error {
	_, err := s.SendWithReceipt(ctx, opts)
	return err
}

// SendWithReceipt reports whether the result came from an earlier dispatch.
// Replaying a receipt must not wake prompt watchers on a replacement run.
func (s *Service) SendWithReceipt(ctx context.Context, opts SendOptions) (replayed bool, err error) {
	if caps, ok := CapabilitiesFromContext(ctx); ok {
		if !caps.Has(ScopeSessionInteract) {
			return false, fmt.Errorf("%w: sending input requires %s scope", ErrForbidden, ScopeSessionInteract)
		}
		if opts.ResumeIfStopped && !caps.Has(ScopeSessionLifecycle) {
			return false, fmt.Errorf("%w: resuming a stopped session requires %s scope", ErrForbidden, ScopeSessionLifecycle)
		}
		if host, _, isPeer, _ := splitPeerKey(opts.ID); isPeer && host != "" && !caps.Has(ScopeRemoteWrite) {
			return false, fmt.Errorf("%w: sending input to a remote session requires %s scope", ErrForbidden, ScopeRemoteWrite)
		}
	}
	if opts.RequestID == "" {
		return false, s.sendWithResume(ctx, opts)
	}
	token, err := uuid.Parse(opts.RequestID)
	if err != nil || token == uuid.Nil {
		return false, fmt.Errorf("%w: invalid send request ID", ErrInvalidInput)
	}
	unlock := s.lockSession("send/" + token.String())
	defer unlock()
	want := sendInput{id: opts.ID, runID: opts.RunID, enter: opts.Enter, interrupt: opts.Interrupt, resume: opts.ResumeIfStopped, textHash: sha256.Sum256([]byte(opts.Text))}
	now := time.Now()
	s.sessLockMu.Lock()
	if s.sendReceipts == nil {
		s.sendReceipts = make(map[uuid.UUID]sendReceipt)
	}
	for key, rec := range s.sendReceipts {
		if !rec.expires.After(now) {
			delete(s.sendReceipts, key)
		}
	}
	got, found := s.sendReceipts[token]
	s.sessLockMu.Unlock()
	if found {
		if got.input != want {
			return false, fmt.Errorf("%w: send request ID already used for different input", ErrInvalidInput)
		}
		return true, got.outcome
	}
	err = s.sendWithResume(ctx, opts)
	if err == nil || errors.Is(err, mux.ErrTextStaged) || IsDeliveryUnknown(err) {
		s.sessLockMu.Lock()
		s.sendReceipts[token] = sendReceipt{input: want, outcome: err, expires: time.Now().Add(5 * time.Minute)}
		s.sessLockMu.Unlock()
	}
	return false, err
}

// Only an absent owner can authorize an implicit resume. A missing Session,
// stale pane tag or changed route also returns ErrNotFound, but is not idle.
var errNoInputOwner = fmt.Errorf("%w: no live input owner", ErrNotFound)

func (s *Service) sendWithResume(ctx context.Context, opts SendOptions) error {
	if opts.RunID != "" {
		return s.sendPinned(ctx, opts)
	}
	err := s.deliverInput(ctx, opts)
	// A relay connector handles resume on the owning host. Never repeat a
	// failed send or resume it on a replacement connection at the gateway.
	if !opts.ResumeIfStopped || opts.Interrupt || !opts.Enter || opts.Text == "" || !errors.Is(err, errNoInputOwner) {
		return err
	}
	if broker.ClientOriginFrom(ctx).Location == "ssh" {
		if pErr := s.requirePeerPolicy(ScopeSessionLifecycle); pErr != nil {
			return pErr
		}
	}
	if err := s.Resume(ctx, ResumeOptions{ID: opts.ID, NoFocus: true, forMessage: true}); err != nil && !errors.Is(err, mux.ErrSessionInUse) {
		return err
	}
	opts.waitForPi = true
	var lastErr error
	timedOut, err := pollUntil(ctx, 8*time.Second, 200*time.Millisecond, func(wait context.Context) (bool, error) {
		lastErr = s.deliverInput(wait, opts)
		if IsDeliveryUnknown(lastErr) || errors.Is(lastErr, mux.ErrTextStaged) || (!errors.Is(lastErr, ErrNotFound) && !errors.Is(lastErr, mux.ErrThreadUnverified) && !errors.Is(lastErr, mux.ErrSessionInUse)) {
			return true, lastErr
		}
		return false, nil
	})
	if timedOut {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("resumed session has not reported a ready input Location: %v", lastErr)
	}
	return err
}

func (s *Service) deliverInput(ctx context.Context, opts SendOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	id := strings.TrimSpace(opts.ID)
	cfg, m, err := s.configAndMux()
	if err != nil {
		return err
	}
	if r, isPeer, pErr := s.resolvePeerRouteInfo(cfg, id, checkPeerControl); isPeer {
		if pErr != nil {
			return pErr
		}
		return s.dispatchPeerAction(cfg, r,
			func(conn *peerlink.Conn) error { return s.relaySend(ctx, r.host, r.id, opts, conn) },
			func() error { return peerSend(ctx, cfg, r.host, r.id, opts) },
		)
	}
	if err := localKey(id); err != nil {
		return err
	}
	if err := rejectNonAgentID(id); err != nil {
		return err
	}
	// An injected index (including the CLI's resolved snapshot) can pin a
	// generation or harness. Never bypass it. For exact IDs the default
	// index would derive that same pin from a full broker and store scan.
	if !s.customIndex && s.CanonicalSessionKey(id) == id {
		if info, ok := broker.LookupRouted(id); ok {
			unlock := s.lockSession(id)
			defer unlock()
			sentAt := time.Now().UTC()
			if err := sendManaged(ctx, info, opts); err != nil {
				return err
			}
			recordConfirmedSend(ctx, info.ID, opts, sentAt, time.Now().UTC())
			return nil
		}
	}
	sess, sessions, err := s.resolveLocalSession(cfg, id)
	if err == nil {
		id = sess.ID
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	unlock := s.lockSession(id)
	defer unlock()
	if info, managed, lookupErr := managedOwner(id, sess); lookupErr != nil {
		return lookupErr
	} else if managed {
		sentAt := time.Now().UTC()
		if err := sendManaged(ctx, info, opts); err != nil {
			return err
		}
		recordConfirmedSend(ctx, info.ID, opts, sentAt, time.Now().UTC())
		return nil
	}
	if err == nil && (opts.waitForPi || s.wasRecentlyOpened(id)) {
		h, _ := lookupHarness(cfg.Harnesses, sess.Harness)
		opts.waitForPi = stockPiResume(h)
	} else {
		opts.waitForPi = false
	}
	paneSentAt := time.Now().UTC()
	paneErr := deliverPaneInput(cfg, m, sessions, id, opts, err)
	if paneErr == nil {
		if err == nil {
			recordConfirmedSend(ctx, id, opts, paneSentAt, time.Now().UTC())
		}
		return nil
	}
	if err == nil && cmp.Or(sess.Format, sess.Harness) == "omp" && (errors.Is(paneErr, ErrNotFound) || errors.Is(paneErr, ErrNoMux)) {
		// A missing route can be /new or an expired heartbeat. Never turn
		// that into an implicit launch and send to a different client.
		return fmt.Errorf("no verified live omp Location for Session %s; use ax attach to resume it", id)
	}
	if errors.Is(paneErr, mux.ErrTextStaged) || err != nil || !opts.Enter || opts.Interrupt || opts.Text == "" || strings.HasPrefix(strings.TrimSpace(opts.Text), "/") {
		return paneErr
	}
	if !errors.Is(paneErr, ErrNotFound) && !errors.Is(paneErr, mux.ErrThreadUnverified) && !errors.Is(paneErr, mux.ErrSessionInUse) && !errors.Is(paneErr, ErrNoMux) {
		return paneErr
	}
	h, ok := lookupHarness(cfg.Harnesses, sess.Harness)
	if ok && h.Format == "codex" {
		codexSentAt := time.Now().UTC()
		if delivered, nativeErr := live.SendLoadedCodexText(ctx, h, sess.File, sess.ID, opts.RequestID, opts.Text); delivered || nativeErr != nil {
			if nativeErr == nil && delivered {
				recordConfirmedSend(ctx, sess.ID, opts, codexSentAt, time.Now().UTC())
			}
			return nativeErr
		}
	}
	if errors.Is(paneErr, ErrNoMux) && s.canStartDetached(cfg) && opts.ResumeIfStopped {
		return fmt.Errorf("%w for Session %q", errNoInputOwner, id)
	}
	return paneErr
}

func (s *Service) sendPinned(ctx context.Context, opts SendOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	host, id, err := inspectKey(opts.ID)
	if err != nil {
		return err
	}
	if !opts.Enter && !opts.Interrupt {
		if err := validateStage(opts); err != nil {
			return err
		}
		if host != "" {
			return s.stageDraft(ctx, opts)
		}
	} else if host != "" || opts.ResumeIfStopped || opts.Interrupt && (opts.Enter || opts.Text != "") || !opts.Interrupt && opts.Text == "" {
		return fmt.Errorf("%w: expected a local managed run and either text with enter=true or interrupt alone, without resume", ErrInvalidInput)
	}

	info, unlock, err := s.lockPinnedInput(id, opts.RunID)
	if err != nil {
		return err
	}
	defer unlock()
	sentAt := time.Now().UTC()
	if err := dispatchManagedInput(ctx, info, opts); err != nil {
		return err
	}
	recordConfirmedSend(ctx, info.ID, opts, sentAt, time.Now().UTC())
	return nil
}

func recordConfirmedSend(ctx context.Context, sessionID string, opts SendOptions, sentAt, deliveredAt time.Time) {
	enter := opts.Enter && (!opts.Interrupt || opts.Text != "")
	if !enter || sessionID == "" || adopt.IsNativeID(sessionID) || strings.TrimSpace(opts.Text) == "" {
		return
	}
	origin := messageorigin.OriginUnknown
	senderID := ""
	if v := caller.MessageOrigin(ctx); v.Verified {
		switch v.Origin {
		case messageorigin.OriginAgent:
			if v.SenderSessionID != "" {
				origin = messageorigin.OriginAgent
				senderID = v.SenderSessionID
			}
		case messageorigin.OriginAutomation:
			origin = messageorigin.OriginAutomation
		}
	}
	// Best-effort informational attribution; storage errors must never disturb normal send.
	_ = messageorigin.RecordSend(messageorigin.SendEvent{
		SessionID:       sessionID,
		Origin:          origin,
		SenderSessionID: senderID,
		Text:            opts.Text,
		SentAt:          sentAt,
		DeliveredAt:     deliveredAt,
	})
}

// A supplied snapshot can veto a generation or harness, never authorize it.
// Read it before waiting, then check the exact owner under the Session lock.
// On success the caller holds the lock through the broker operation.
func (s *Service) lockPinnedInput(id, run string) (broker.Info, func(), error) {
	var sess session.Session
	if s.customIndex {
		cfg, err := s.loadCfg()
		if err != nil {
			return broker.Info{}, nil, err
		}
		for _, row := range s.indexFn(cfg) {
			if row.Host == "" && row.ID == id {
				if row.ObservedOnly {
					return broker.Info{}, nil, ErrObservedOnly
				}
				sess = row
				break
			}
		}
	}
	unlock := s.lockSession(id)
	if s.CanonicalSessionKey(id) != id {
		unlock()
		return broker.Info{}, nil, ErrRunChanged
	}
	info, err := pinnedInputOwner(id, run, sess)
	if err != nil {
		unlock()
		return broker.Info{}, nil, err
	}
	return info, unlock, nil
}

func pinnedInputOwner(id, run string, sess session.Session) (broker.Info, error) {
	info, managed, err := managedOwner(id, sess)
	if err != nil || !managed || info.RunID != run || info.PID <= 1 || !managedInputReady(info) {
		return broker.Info{}, ErrRunChanged
	}
	return info, nil
}

// A launch ID is discoverable before the first native report. Neither
// a routing hint nor an indexed generation confirms the active prompt.
func managedInputReady(info broker.Info) bool {
	info.Format = cmp.Or(info.Format, info.Harness)
	return info.Format != "pi" && info.Format != "omp" || managedRouteReady(info)
}

func sendManaged(ctx context.Context, info broker.Info, opts SendOptions) error {
	if opts.Text == "" && !opts.Enter && !opts.Interrupt {
		return fmt.Errorf("%w: text, enter, or interrupt is required", ErrInvalidInput)
	}
	if !managedInputReady(info) {
		return ErrRunChanged
	}
	return dispatchManagedInput(ctx, info, opts)
}

func dispatchManagedInput(ctx context.Context, info broker.Info, opts SendOptions) error {
	enter := opts.Enter && (!opts.Interrupt || opts.Text != "")
	err := broker.Send(ctx, info.ID, info.RunID, opts.Text, enter, opts.Interrupt)
	if errors.Is(err, broker.ErrStaged) {
		return fmt.Errorf("%w: %w", mux.ErrTextStaged, err)
	}
	if errors.Is(err, broker.ErrInvalidInput) {
		return fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	if opts.RunID != "" && err != nil && !IsDeliveryUnknown(err) && ctx.Err() == nil {
		return fmt.Errorf("%w: %v", ErrRunChanged, err)
	}
	return err
}

func deliverPaneInput(cfg config.Config, m mux.Multiplexer, sessions []session.Session, id string, opts SendOptions, resolveErr error) error {
	if m == nil || !m.Active() {
		return ErrNoMux
	}
	targetID := id
	expectedSessionID := ""
	harnessNames := cfg.HarnessNames()
	var origNativePane mux.Pane
	isNativeTarget := false
	omp := slices.ContainsFunc(sessions, func(s session.Session) bool {
		return s.Host == "" && s.ID == id && cmp.Or(s.Format, s.Harness) == "omp"
	})
	if _, inspectable := m.(mux.Inspector); inspectable {
		p, err := discoverSessionPane(m, sessions, harnessNames, id)
		if err != nil {
			return err
		}
		if p.Managed {
			return fmt.Errorf("cannot send to a viewer without the verified owner of Session %q", id)
		}
		if p.ID == "" || p.Shell() {
			if resolveErr != nil {
				return resolveErr
			}
			return fmt.Errorf("%w for Session %q", errNoInputOwner, id)
		}
		if omp || mux.IsOMPPane(p) {
			if !mux.VerifiedOMP(p, id) {
				return fmt.Errorf("no verified live omp Location for Session %s", id)
			}
			omp = true
			origNativePane = p
		}
		if opts.waitForPi && !p.SessionVerified && (mux.IsRawPaneTarget(p.ID) || strings.HasPrefix(stripCompositePrefix(p.ID), "tern:")) {
			launch, active := live.PiRoute(p.PID)
			if launch == "" || active != id {
				return fmt.Errorf("%w: waiting for Pi to identify its session", ErrNotFound)
			}
		}
		targetID = p.ID
		if !adopt.IsNativeID(id) {
			expectedSessionID = id
		} else {
			origNativePane = p
			isNativeTarget = true
		}
	} else if omp {
		return fmt.Errorf("Client cannot verify the pane for this omp Session")
	} else if resolveErr != nil {
		return resolveErr
	}
	var verify mux.PaneVerifier
	if expectedSessionID != "" {
		verify = func(p mux.Pane) error {
			if p.Managed {
				return errors.New("Location changed to a managed viewer before input delivery")
			}
			if omp && (p.PID != origNativePane.PID || p.ID != origNativePane.ID || p.Location.Key() != origNativePane.Location.Key() || !mux.IsOMPPane(p)) {
				return fmt.Errorf("omp Location changed before input delivery")
			}
			return adopt.VerifyPaneSession(m, p, expectedSessionID, harnessNames, cfg.Harnesses)
		}
	} else if isNativeTarget {
		origCodexID := origNativePane.ScreenThreadID
		if !origNativePane.ScreenObserved && mux.IsCodexPaneForConfig(origNativePane, harnessNames, cfg.Harnesses) {
			if origNativePane.SessionVerified && origNativePane.SessionID != "" {
				origCodexID = origNativePane.SessionID
			} else if _, canRead := m.(mux.ScreenReader); canRead {
				return fmt.Errorf("cannot verify native codex screen during discovery before input delivery")
			}
		} else if !origNativePane.ScreenObserved {
			var cErr error
			origCodexID, cErr = adopt.CodexScreenThreadID(m, origNativePane, harnessNames, cfg.Harnesses)
			if cErr != nil {
				return cErr
			}
		}
		verify = func(p mux.Pane) error {
			if p.Managed {
				return errors.New("Location changed to a managed viewer before input delivery")
			}
			return adopt.VerifyNativePane(m, origNativePane, origCodexID, p, harnessNames, cfg.Harnesses)
		}
	}
	if opts.Interrupt {
		if iErr := mux.InterruptCheckedOrVerified(m, targetID, expectedSessionID, verify); iErr != nil {
			return muxDeliveryErr(iErr, false)
		}
		if opts.Text == "" {
			return nil
		}
	}
	if opts.Text == "" && !opts.Enter {
		return fmt.Errorf("%w: text, enter, or interrupt is required", ErrInvalidInput)
	}
	err := mux.SendCheckedOrVerified(m, targetID, expectedSessionID, opts.Text, opts.Enter, verify)
	return muxDeliveryErr(err, opts.Interrupt)
}

// A disconnected backend may have acted. Also never repeat a successful
// interrupt just because its accompanying text could not be delivered.
func muxDeliveryErr(err error, interrupted bool) error {
	if err == nil || errors.Is(err, mux.ErrTextStaged) || IsDeliveryUnknown(err) {
		return err
	}
	var netErr net.Error
	if interrupted || errors.As(err, &netErr) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.ErrClosedPipe) || errors.Is(err, net.ErrClosed) || errors.Is(err, context.Canceled) {
		return fmt.Errorf("%w: %v", ErrDeliveryUnknown, err)
	}
	return err
}

// SetPermissions toggles YOLO mode ("on" or "off") on a local or remote peer Session.
func (s *Service) SetPermissions(ctx context.Context, id, mode string) error {
	return s.SetPermissionsForRun(ctx, id, mode, nil)
}

// SetPermissionsForRun pins a managed selection or, for local stopped history,
// an empty generation. Only nil requests Session-scoped behavior.
func (s *Service) SetPermissionsForRun(ctx context.Context, id, mode string, expected *string) error {
	if expected != nil && *expected != "" {
		return s.ControlRun(ctx, RunControl{SessionID: id, RunID: *expected, Action: "permissions", Mode: mode})
	}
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
	if r, isPeer, pErr := s.resolvePeerRouteInfo(cfg, id, checkPeerControl); isPeer {
		if pErr != nil {
			return pErr
		}
		if expected != nil {
			return ErrManagedChanged
		}
		return s.dispatchPeerAction(cfg, r,
			func(conn *peerlink.Conn) error { return s.relaySetPermissions(ctx, r.host, r.id, mode, conn) },
			func() error { return peerSetPermissions(ctx, cfg, r.host, r.id, mode) },
		)
	}
	if err := rejectNonAgentID(id); err != nil {
		return err
	}
	sess, _, err := s.resolveLocalSession(cfg, id)
	if err != nil {
		return err
	}
	unlock := s.lockSession(sess.ID)
	defer unlock()
	if info, managed, err := selectedOwner(sess); err != nil {
		return err
	} else if managed {
		sess.Managed, sess.ManagedRun, sess.ManagedRunID = true, &info, info.RunID
	}
	if expected != nil && sess.Managed {
		return ErrManagedChanged
	}
	return s.applyPermissions(ctx, cfg, m, sess, mode)
}

func (s *Service) applyPermissions(ctx context.Context, cfg config.Config, m mux.Multiplexer, sess session.Session, mode string) error {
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
	ExactLocal   bool     `json:"exact_local,omitempty"`
	Name         *string  `json:"name,omitempty"`
	Group        *string  `json:"group,omitempty"`
	AddLabels    []string `json:"add_labels,omitempty"`
	RemoveLabels []string `json:"remove_labels,omitempty"`
	Archived     *bool    `json:"archived,omitempty"`
}

// UpdateMeta applies a metadata patch to a local or remote peer Session.
func (s *Service) UpdateMeta(ctx context.Context, id string, patch MetaPatch) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if patch.ExactLocal {
		if host, _, err := inspectKey(id); err != nil || host != "" {
			return fmt.Errorf("%w: expected a full local Session ID", ErrInvalidInput)
		}
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return err
	}
	if r, isPeer, pErr := s.resolvePeerRouteInfo(cfg, id, nil); isPeer {
		if pErr != nil {
			return pErr
		}
		return s.dispatchPeerAction(cfg, r,
			func(conn *peerlink.Conn) error { return s.relayUpdateMeta(ctx, r.host, r.id, patch, conn) },
			func() error { return UpdatePeerMeta(ctx, cfg, r.host, r.id, patch) },
		)
	}
	if err := rejectNonAgentID(id); err != nil {
		return err
	}
	sess, sessions, err := s.resolveLocalSession(cfg, id)
	targetID := sess.ID
	var native mux.Pane
	var archiveOwner string
	if adopt.IsNativeID(id) && patch.Archived != nil {
		// Only an exact synthetic row can supply the archive owner. Never
		// follow an alias, prefix or a new saved Session at the same Target.
		rows, _, _, discoverErr := adopt.Discover(m, sessions, cfg.HarnessNames())
		if discoverErr != nil {
			return discoverErr
		}
		for _, row := range rows {
			if row.ID == id && row.LivePane != "" {
				archiveOwner = row.ArchiveOwner
				break
			}
		}
		if archiveOwner == "" && (*patch.Archived || !meta.Load(id).Archived) {
			return fmt.Errorf("%w: %q", ErrNotFound, id)
		}
		targetID, err = id, nil
	} else if errors.Is(err, ErrNotFound) && (adopt.IsNativeID(id) || uuid.Validate(id) == nil) && m != nil && m.Active() {
		p, paneErr := discoverSessionPane(m, sessions, cfg.HarnessNames(), id)
		if paneErr != nil {
			return paneErr
		}
		if p.ID != "" && (adopt.IsNativeID(id) || verifiedRoutedSession(p, id)) {
			targetID, err = id, nil
			if adopt.IsNativeID(id) {
				native, sess.LivePane = p, p.Target()
			}
		}
	}
	if err != nil {
		return err
	}
	if patch.ExactLocal && targetID != id {
		return ErrNotFound
	}
	sess.ID, sess.ArchiveOwner = targetID, archiveOwner
	_, err = UpdateLocalMeta(sess, native, patch)
	return err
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
	if err := rejectNonAgentID(opts.ID); err != nil {
		return convert.Result{}, err
	}
	sess, _, err := s.resolveLocalSession(cfg, opts.ID)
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

// Kill stops a running Session process and closes its multiplexer window if open
// (or forwards kill over SSH for a configured remote peer Session).
func (s *Service) Kill(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return err
	}
	if r, isPeer, pErr := s.resolvePeerRouteInfo(cfg, id, checkPeerControl); isPeer {
		if pErr != nil {
			return pErr
		}
		return s.dispatchPeerAction(cfg, r,
			func(conn *peerlink.Conn) error { return s.relayKill(ctx, r.host, r.id, conn) },
			func() error { return peerKill(ctx, cfg, r.host, r.id) },
		)
	}
	origID := strings.TrimSpace(id)
	id = s.CanonicalSessionKey(origID)
	wasAliased := id != origID
	if err := localKey(id); err != nil {
		return err
	}
	if err := rejectNonAgentID(id); err != nil {
		return err
	}
	sess, sessions, err := s.resolveLocalSession(cfg, id)
	if err == nil {
		id = sess.ID
	} else if !errors.Is(err, ErrNotFound) {
		return err
	} else if !adopt.IsNativeID(id) && !wasAliased && uuid.Validate(id) != nil {
		return err
	}
	sess.ID = id
	return s.killResolved(ctx, cfg, m, sess, sessions, killPolicy{missing: err, aliased: wasAliased})
}

// The caller holds the Session lock and has verified this broker generation.
func (s *Service) stopManagedRun(ctx context.Context, info broker.Info) error {
	if err := broker.Stop(ctx, info.ID, info.RunID); err != nil {
		return err
	}
	s.sessLockMu.Lock()
	delete(s.recentOpens, info.ID)
	s.sessLockMu.Unlock()
	if !state.Terminal(info.ID) {
		state.RemoveHook(info.ID)
	}
	return nil
}

type killPolicy struct {
	missing error
	aliased bool
	cli     bool
}

func (s *Service) killResolved(ctx context.Context, cfg config.Config, m mux.Multiplexer, sess session.Session, sessions []session.Session, policy killPolicy) error {
	if sess.ObservedOnly {
		return ErrObservedOnly
	}
	id := sess.ID
	unlock := s.lockSession(id)
	defer unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	owner := selectedOwner
	if policy.cli && policy.missing != nil {
		owner = LocalManaged
	}
	if info, managed, lookupErr := owner(sess); lookupErr != nil {
		return lookupErr
	} else if managed {
		return s.stopManagedRun(ctx, info)
	}
	harnessNames := cfg.HarnessNames()
	_, _, inv, err := adopt.Discover(m, sessions, harnessNames)
	if err != nil {
		return err
	}
	var p mux.Pane
	if inv != nil {
		if err := uniqueEditPane(inv, id); err != nil {
			return err
		}
		p, err = sessionPaneFromInventory(inv, sessions, id)
		if err != nil {
			return err
		}
	}
	if p.Managed {
		return fmt.Errorf("cannot stop a viewer without the verified owner of Session %q", id)
	}
	e, registered := live.Snapshot()[id]
	registered = registered && live.Running(e)
	if registered && p.PID != 0 && p.PID != e.PID {
		return ErrManagedChanged
	}
	if policy.missing != nil && !adopt.IsNativeID(id) && !policy.aliased && !verifiedRoutedSession(p, id) &&
		!(policy.cli && (registered || uuid.Validate(id) == nil && p.SessionVerified && p.SessionID == id)) {
		return policy.missing
	}
	var killErr error
	if registered {
		killErr = live.StopOwner(id, e)
	} else if cmp.Or(sess.Format, sess.Harness) == "omp" || (mux.IsOMPPane(p) && !adopt.IsNativeID(id)) {
		// An expired report or a replacement foreground must not turn a
		// Session kill into a close of the old Target.
		return fmt.Errorf("%w: omp has not confirmed Session %q", ErrNotFound, id)
	} else if p.ID != "" && !p.Shell() && m.HasWindows() && (policy.missing == nil || p.HarnessForConfig(harnessNames, cfg.Harnesses) != "" || p.Agent != "") {
		if !adopt.IsNativeID(id) && mux.IsCodexPaneForConfig(p, harnessNames, cfg.Harnesses) && !p.SessionVerified {
			if _, canRead := m.(mux.ScreenReader); canRead {
				if vErr := adopt.VerifyPaneSession(m, p, id, harnessNames, cfg.Harnesses); vErr != nil {
					return fmt.Errorf("%w: %v", ErrNotFound, vErr)
				}
			}
		}
		killErr = adopt.CloseSessionPane(m, p, id, harnessNames, cfg.Harnesses)
	} else if policy.missing != nil {
		return policy.missing
	} else {
		killErr = fmt.Errorf("%w: session %s is not running in a known process or pane", ErrNotFound, id)
	}
	if killErr != nil {
		return killErr
	}
	if !state.Terminal(id) {
		state.RemoveHook(id)
	}
	return nil
}

// FocusLocation focuses an exact Layer-2 Location (e.g. a shell-only live Target).
func (s *Service) FocusLocation(ctx context.Context, loc mux.Location) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return "", err
	}
	if host, ok := s.remoteLocationHost(cfg, m, loc); ok {
		return s.focusLocationOnHost(ctx, host, loc)
	}
	return LocalLocations{Config: cfg, Mux: m}.Focus(loc)
}

// CreateLocation creates an empty parent or child Target in the active mux.
func (s *Service) CreateLocation(ctx context.Context, parent mux.Location, name string) (mux.Location, error) {
	if err := ctx.Err(); err != nil {
		return mux.Location{}, err
	}
	if strings.TrimSpace(name) == "" {
		return mux.Location{}, fmt.Errorf("%w: location name is required", ErrInvalidInput)
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return mux.Location{}, err
	}
	if host, ok := s.remoteLocationHost(cfg, m, parent); ok {
		return s.createLocationRemote(ctx, cfg, host, parent, name)
	}
	return LocalLocations{Config: cfg, Mux: m}.Create(parent, name)
}

func validateLocalDestination(cfg config.Config, m mux.Multiplexer, loc mux.Location) (mux.Location, error) {
	if isRemoteLocation(loc, hostreg.Merge(cfg.Hosts)) {
		owner, raw, tagged := mux.UnwrapLocation(loc)
		localCollision := tagged && m != nil && m.Active() && slices.Contains(activeLocalMuxMembers(m, cfg), owner) && !strings.Contains(raw.Instance, "::")
		if !localCollision {
			return mux.Location{}, fmt.Errorf("%w: remote peer Locations are read-only from this node", ErrInvalidInput)
		}
	}
	if m == nil || !m.Active() {
		return mux.Location{}, ErrNoMux
	}
	owner, raw, tagged := mux.UnwrapLocation(loc)
	if strings.HasPrefix(raw.Instance, "rex:") || raw.Instance == "" && !tagged &&
		(strings.HasPrefix(loc.SessionID, "session:") || strings.HasPrefix(loc.WindowID, "window:")) {
		if tagged && owner != "rex" || !slices.Contains(mux.ActiveMembers(m, cfg), "rex") {
			return mux.Location{}, fmt.Errorf("%w: select a live Rex Location", ErrInvalidInput)
		}
	}
	if tagged {
		if !slices.Contains(mux.ActiveMembers(m, cfg), owner) {
			return mux.Location{}, fmt.Errorf("%w: inactive Client %q", ErrInvalidInput, owner)
		}
		if mux.BackendName(m, cfg) != "composite" {
			loc.Instance = raw.Instance
		}
	}
	return loc, nil
}

func placeWithPane(m mux.Multiplexer, dst mux.Location, req mux.AgentPlacement) (mux.Location, string, bool, error) {
	if pp, ok := m.(mux.PanePlacer); ok {
		loc, paneID, err := pp.PlaceAgentPane(dst, req)
		return loc, paneID, true, err
	}
	if placer, ok := m.(mux.AgentPlacer); ok {
		loc, err := placer.PlaceAgent(dst, req)
		return loc, "", true, err
	}
	return mux.Location{}, "", false, nil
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
	cfg, m, err := s.configAndMux()
	if err != nil {
		return err
	}
	if host, ok := s.remoteLocationHost(cfg, m, loc); ok {
		return s.changeLocationRemote(ctx, cfg, host, loc, verb, value, dest)
	}
	return LocalLocations{Config: cfg, Mux: m}.Change(scope, loc, verb, value, dest)
}

// MoveSession places a running or saved Session into a destination Target or Parent.
func (s *Service) MoveSession(ctx context.Context, id string, dst mux.Location) (mux.Location, error) {
	return s.moveSession(ctx, id, dst, nil)
}

// MoveSessionAtRun pins a Web selection across the request boundary. An
// empty pin means the selected row was not a managed run.
func (s *Service) MoveSessionAtRun(ctx context.Context, id string, dst mux.Location, runID string) (mux.Location, error) {
	return s.moveSession(ctx, id, dst, &runID)
}

func (s *Service) moveSession(ctx context.Context, id string, dst mux.Location, runID *string) (mux.Location, error) {
	if err := ctx.Err(); err != nil {
		return mux.Location{}, err
	}
	if dst.SessionID == "" && dst.Session == "" {
		return mux.Location{}, fmt.Errorf("%w: destination location is required", ErrInvalidInput)
	}
	if err := localKey(id); err != nil {
		return mux.Location{}, err
	}
	if err := rejectNonAgentID(id); err != nil {
		return mux.Location{}, err
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return mux.Location{}, err
	}
	dst, err = validateLocalDestination(cfg, m, dst)
	if err != nil {
		return mux.Location{}, err
	}
	sess, sessions, err := s.resolveLocalSession(cfg, id)
	if err != nil {
		return mux.Location{}, err
	}
	if runID != nil && (*runID != sess.ManagedRunID || (*runID != "") != sess.Managed || sess.Managed && id != sess.ID) {
		return mux.Location{}, ErrManagedChanged
	}
	return s.moveResolved(ctx, cfg, m, sess, sessions, dst, "")
}

func validateTrimmedEnum(p **string, label string, allowed ...string) error {
	if *p == nil {
		return nil
	}
	v := strings.TrimSpace(**p)
	if v != "" && !slices.Contains(allowed, v) {
		return fmt.Errorf("%w: invalid %s %q", ErrInvalidInput, label, v)
	}
	*p = &v
	return nil
}

func (s *Service) UpdateUIPrefs(ctx context.Context, patch uistate.Patch) (uistate.Prefs, error) {
	if err := ctx.Err(); err != nil {
		return uistate.Prefs{}, err
	}
	if err := validateTrimmedEnum(&patch.Layout, "layout", "stacked", "side-by-side"); err != nil {
		return uistate.Prefs{}, err
	}
	if patch.WebTheme != nil || patch.WebThemeDark != nil || patch.WebThemeLight != nil {
		profiles, _ := webtheme.LoadProfiles(filepath.Dir(config.Path()))
		validateTheme := func(field string, p *string, wantAppearance string) (*string, error) {
			if p == nil {
				return nil, nil
			}
			v := strings.ToLower(strings.TrimSpace(*p))
			if v != "" {
				idx := slices.IndexFunc(profiles, func(pr webtheme.Profile) bool { return pr.ID == v })
				if idx < 0 {
					return nil, fmt.Errorf("%w: unknown %s %q", ErrInvalidInput, field, v)
				}
				if wantAppearance == "light" && profiles[idx].Appearance != "light" {
					return nil, fmt.Errorf("%w: %s %q is not a light theme", ErrInvalidInput, field, v)
				}
				if wantAppearance == "dark" && profiles[idx].Appearance == "light" {
					return nil, fmt.Errorf("%w: %s %q is not a dark theme", ErrInvalidInput, field, v)
				}
			}
			return &v, nil
		}
		var err error
		if patch.WebTheme, err = validateTheme("webTheme", patch.WebTheme, ""); err != nil {
			return uistate.Prefs{}, err
		}
		if patch.WebThemeDark, err = validateTheme("webThemeDark", patch.WebThemeDark, "dark"); err != nil {
			return uistate.Prefs{}, err
		}
		if patch.WebThemeLight, err = validateTheme("webThemeLight", patch.WebThemeLight, "light"); err != nil {
			return uistate.Prefs{}, err
		}
	}
	if err := validateTrimmedEnum(&patch.LocationsGroupBy, "locationsGroupBy", "none", "host", "mux"); err != nil {
		return uistate.Prefs{}, err
	}
	if patch.GroupBy != nil {
		v := strings.TrimSpace(*patch.GroupBy)
		if !noControlChars(v) {
			return uistate.Prefs{}, fmt.Errorf("%w: invalid groupBy", ErrInvalidInput)
		}
		if v != "" {
			v = cmp.Or(uistate.CanonicalGroupBy(v), "none")
		}
		patch.GroupBy = &v
	}
	if patch.SortCol != nil {
		v := view.ColKey(*patch.SortCol)
		if !noControlChars(v) {
			return uistate.Prefs{}, fmt.Errorf("%w: invalid sortCol", ErrInvalidInput)
		}
		patch.SortCol = &v
	}
	clampOptInt(&patch.LocationsWidth, 14, 80)
	clampOptInt(&patch.StackedPreviewPercent, 10, 90)
	clampOptInt(&patch.SidePreviewPercent, 10, 90)
	if patch.Columns != nil {
		seen := make(map[string]bool, len(*patch.Columns))
		cleaned := make([]view.ColumnPreference, 0, len(*patch.Columns))
		visibleCount := 0
		for _, c := range *patch.Columns {
			key := view.ColKey(c.Key)
			if key == "" || strings.ContainsAny(key, "\x00\r\n") || seen[key] {
				continue
			}
			seen[key] = true
			w := c.Width
			if w > 0 {
				w = view.ClampColumnWidthFor(key, w)
			}
			if c.Visible {
				visibleCount++
			}
			cleaned = append(cleaned, view.ColumnPreference{Key: key, Visible: c.Visible, Width: w})
		}
		if len(cleaned) > 0 && visibleCount == 0 {
			return uistate.Prefs{}, fmt.Errorf("%w: at least one column must remain visible", ErrInvalidInput)
		}
		patch.Columns = &cleaned
	}
	updated, err := uistate.Update(patch)
	if err != nil {
		return uistate.Prefs{}, err
	}
	s.NotifyRefresh()
	return updated, nil
}

func clampOptInt(p **int, lo, hi int) {
	if *p == nil {
		return
	}
	v := **p
	if v != 0 {
		v = min(max(v, lo), hi)
	}
	*p = &v
}

func resolveColumnLayout(cfg config.Config) ([]string, map[string]int) {
	prefs := uistate.Load()
	return view.ResolveColumns(cfg, prefs.Columns, len(hostreg.Merge(cfg.Hosts)) > 0)
}

func lookupHarness(harnesses []config.Harness, name string) (config.Harness, bool) {
	return harness.LookupConfig(harnesses, name)
}

type launchCommand struct {
	id         string
	key        string
	command    string
	dir        string
	trackRoute bool
}

func trackLaunchRoute(h config.Harness, plan harness.CommandPlan, id string) bool {
	if len(plan.Argv) < 3 || plan.Argv[2] != id {
		return false
	}
	if harness.StockOMPLaunch(h) {
		return harness.OMPInteractive(plan.Argv[3:])
	}
	return h.Format == "pi" && slices.Equal(h.LaunchArgv, []string{"pi", "--session-id", "{newid}"}) && harness.PiRouteAllowed(plan.Argv[3:])
}

func buildLaunchCommand(ctx context.Context, cfg config.Config, h config.Harness, opts harness.LaunchPlanOptions, supportsRoute bool) (launchCommand, error) {
	plan, trackRoute, err := windowLaunchPlan(cfg, h, opts, supportsRoute)
	if err != nil {
		return launchCommand{}, err
	}
	id := cmp.Or(plan.SessionID, opts.NewID)
	launch := launchCommand{id: id, command: renderLaunch(ctx, plan, id), dir: plan.Dir, trackRoute: trackRoute}
	if plan.Managed() {
		launch.key = plan.Argv[2]
	}
	return launch, nil
}

func renderLaunch(ctx context.Context, plan harness.CommandPlan, id string) string {
	if plan.Managed() {
		plan.Env = append(plan.Env, caller.Env+"="+caller.LaunchEnv(ctx))
	}
	return harness.RenderShellCommand(plan, id)
}

func stockOMPResume(h config.Harness) bool {
	return h.Format == "omp" && slices.Equal(h.ResumeArgv, []string{"omp", "--resume", "{transcript}"})
}

func stockPiResume(h config.Harness) bool {
	return h.Format == "pi" && slices.Equal(h.ResumeArgv, []string{"pi", "--session", "{transcript}"})
}

func routedResume(h config.Harness, plan harness.CommandPlan) bool {
	if len(plan.Argv) < 3 {
		return false
	}
	return stockOMPResume(h) && harness.OMPInteractive(plan.Argv[3:]) ||
		stockPiResume(h) && harness.PiRouteAllowed(plan.Argv[3:])
}

type resumeCommand struct {
	command    string
	dir        string
	key        string
	trackRoute bool
}

func resumePlan(cfg config.Config, h config.Harness, s session.Session, model string, yolo bool, extraStr string) (harness.CommandPlan, error) {
	if err := CheckResume(h, s); err != nil {
		return harness.CommandPlan{}, err
	}
	return harness.PlanResume(cfg, h, s, harness.ResumePlanOptions{
		Model: model,
		Yolo:  yolo,
		Args:  extraStr,
	})
}

func (s *Service) resumeDetached(ctx context.Context, cfg config.Config, h config.Harness, sess session.Session, model string, yolo bool, args string) (broker.Info, error) {
	plan, err := resumePlan(cfg, h, sess, model, yolo, args)
	if err != nil {
		return broker.Info{}, err
	}
	info, err := harness.StartDetached(ctx, h, sess.ID, plan.Dir, plan)
	if err != nil {
		return broker.Info{}, err
	}
	if info.ID != sess.ID {
		return broker.Info{}, fmt.Errorf("resumed harness reported Session %q instead of %q; check before retrying", info.ID, sess.ID)
	}
	if routedResume(h, plan) {
		return info, WaitForDetachedRoute(ctx, info)
	}
	return info, nil
}

func planResumeCommand(ctx context.Context, cfg config.Config, h config.Harness, s session.Session, model string, yolo bool, extraStr string, requireManaged bool) (resumeCommand, error) {
	plan, err := resumePlan(cfg, h, s, model, yolo, extraStr)
	if err != nil {
		return resumeCommand{}, err
	}
	track := routedResume(h, plan)
	if broker.Available() || requireManaged {
		plan, err = harness.ManagedPlan(h, s.ID, plan)
		if err != nil {
			return resumeCommand{}, err
		}
		if !plan.Managed() || plan.SessionID != s.ID {
			return resumeCommand{}, fmt.Errorf("cannot start a managed viewer for Session %q; use interactive resume arguments", s.ID)
		}
		return resumeCommand{
			command:    renderLaunch(ctx, plan, s.ID),
			dir:        plan.Dir,
			key:        plan.Argv[2],
			trackRoute: track,
		}, nil
	}
	stockCodex := h.Format == "codex" && slices.Equal(h.ResumeArgv, []string{"codex", "resume", "{id}"})
	stockOMP := stockOMPResume(h)
	if (stockPiResume(h) || stockOMP || stockCodex) && len(plan.Argv) >= 3 {
		exe, err := os.Executable()
		if err != nil {
			return resumeCommand{}, err
		}
		path, err := filepath.Abs(config.Path())
		if err != nil {
			return resumeCommand{}, err
		}
		plan.Env = append(plan.Env, "AX_CONFIG="+path)
		if stockOMP {
			plan.Env = append(plan.Env, "XDG_STATE_HOME="+filepath.Dir(axdir.StatePath()), "AX_OMP_RESUME_FILE="+s.File)
		}
		var flags []string
		for _, arg := range plan.Argv[3:] {
			flags = append(flags, shell.QuotePosix(arg))
		}
		plan.Argv = []string{exe, "attach", s.ID, "--args", strings.Join(flags, " ")}
	}
	return resumeCommand{
		command:    harness.RenderShellCommand(plan, s.ID),
		dir:        plan.Dir,
		trackRoute: track,
	}, nil
}

func buildResumeCommand(ctx context.Context, cfg config.Config, h config.Harness, s session.Session, model string, yolo bool, extraStr string) (string, string, error) {
	res, err := planResumeCommand(ctx, cfg, h, s, model, yolo, extraStr, false)
	return res.command, res.dir, err
}
