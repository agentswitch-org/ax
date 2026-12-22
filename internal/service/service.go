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
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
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
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/metrics"
	"github.com/agentswitch-org/ax/internal/models"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/search"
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
	FetchPeer      PeerReportFetcher
	PollInterval   time.Duration
	LocalOnly      bool
}

type ompViewProbe func(context.Context, mux.Multiplexer, mux.Pane, []session.Session) (session.Session, bool, bool)

type sessionLockEntry struct {
	mu   sync.Mutex
	refs int
}

// Service provides goroutine-safe access to AX sessions, locations, search,
// turns, metrics, adapters, and live event streaming.
type Service struct {
	loadCfg     func() (config.Config, error)
	fixedMux    mux.Multiplexer
	indexFn     func(config.Config) []session.Session
	ompViewFn   ompViewProbe
	permFn      PermissionToggleFunc
	fetchPeerFn PeerReportFetcher
	localOnly   bool
	peers       *peerCache
	relay       *relayHub
	pollEvery   time.Duration

	hubMu       sync.Mutex
	subs        map[chan Event]struct{}
	turnWatches map[string]*turnWatch
	stopPol     context.CancelFunc
	last        *Snapshot
	pollGen     uint64
	pollRunning bool
	pollDirty   bool

	sessLockMu   sync.Mutex
	sessLocks    map[string]*sessionLockEntry
	recentOpens  map[string]time.Time
	localAliases map[string]launchAlias
	sendReceipts map[uuid.UUID]sendReceipt

	muxCacheMu   sync.Mutex
	cachedMux    mux.Multiplexer
	cachedMuxAt  time.Time
	cachedMuxID  string
	muxProbeDone chan struct{}

	turnIndexMu sync.Mutex
	turnIndex   *turnIndexRead

	targetCacheMu sync.Mutex
	targetInv     mux.Inventory
	targetInvMux  mux.Multiplexer
	targetInvAt   time.Time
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
		loadCfg:     loadCfg,
		fixedMux:    opts.Mux,
		indexFn:     indexFn,
		ompViewFn:   muxOMPSavedSession,
		permFn:      opts.SetPermissions,
		fetchPeerFn: opts.FetchPeer,
		localOnly:   opts.LocalOnly,
		peers:       &peerCache{entries: map[string]*peerSnapshot{}},
		relay:       newRelayHub(),
		pollEvery:   pollEvery,
		subs:        map[chan Event]struct{}{},
	}
}

func muxConfigCacheKey(cfg config.Config) string {
	h := sha256.New()
	_, _ = h.Write([]byte(cfg.Mux))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(strings.Join(cfg.Muxes, ",")))
	_, _ = h.Write([]byte{0})
	if raw, err := json.Marshal(cfg.Adapters); err == nil {
		_, _ = h.Write(raw)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (s *Service) configAndMux() (config.Config, mux.Multiplexer, error) {
	cfg, err := s.loadCfg()
	if err != nil {
		return config.Config{}, nil, err
	}
	cfg.Hosts = hostreg.Merge(cfg.Hosts)
	harness.SetConfiguredAdapters(cfg.Adapters)
	mux.SetConfiguredAdapters(cfg.Adapters)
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
	Key          string    `json:"key"`
	Format       string    `json:"format,omitempty"`
	Unread       bool      `json:"unread"`
	Host         string    `json:"host,omitempty"`
	LivePane     string    `json:"live_pane,omitempty"`
	NonAgent     bool      `json:"non_agent,omitempty"`
	Kind         string    `json:"kind,omitempty"`
	Cmd          string    `json:"cmd,omitempty"`
	Mux          string    `json:"mux,omitempty"`
	Effort       string    `json:"effort,omitempty"`
	Created      time.Time `json:"created,omitzero"`
	LastOpened   time.Time `json:"last_opened,omitzero"`
	StoppedAt    time.Time `json:"stopped_at,omitzero"`
	TerminalAt   time.Time `json:"terminal_at,omitzero"`
	State        string    `json:"state"`
	Activity     string    `json:"activity"`
	DisplayPhase string    `json:"display_phase"`
	Waiting      string    `json:"waiting,omitempty"`
	Yolo         bool      `json:"yolo,omitempty"`
	YoloPending  string    `json:"yolo_pending,omitempty"`
	YoloError    string    `json:"yolo_error,omitempty"`
	Done         bool      `json:"done,omitempty"`
	Failed       bool      `json:"failed,omitempty"`
	DirExists    bool      `json:"dir_exists"`
	CtxPct       int       `json:"ctx_pct,omitempty"`
	HasCtx       bool      `json:"has_ctx,omitempty"`
	LocationKey  string    `json:"location_key,omitempty"`
	LocationPath string    `json:"location_path,omitempty"`
	PaneID       string    `json:"pane_id,omitempty"`
	Locator      string    `json:"locator,omitempty"`
	viewPaneID   string
}

// LocationView describes a Layer-2 Location (live or retained closed history).
type LocationView struct {
	Key          string   `json:"key"`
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

	indexed := sessions
	muxName := mux.BackendName(m, cfg)
	names := cfg.HarnessNames()
	sessions, locators, inv, invErr := DiscoverForView(ctx, m, muxName, indexed, names, preInv, preInvErr)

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

	// Merge 1-hop peer node Sessions and Locations (non-blocking, independent
	// peer graph — no central daemon and no transitive peer forwarding).
	peerHosts := s.allPeerHosts(cfg)
	peerSessions, peerRT, peerLocs, peerStatus := s.peerSnapshot(peerHosts, axdir.LoadOrCreateNodeID(cfg.NodeID))
	peerLocByAgent := map[string]LocationView{}
	if len(peerSessions) > 0 {
		sessions = append(sessions, peerSessions...)
		for k, v := range peerRT {
			runtimes[k] = v
		}
	}
	for _, pl := range peerLocs {
		for _, aid := range pl.Agents {
			peerLocByAgent[aid] = pl
		}
	}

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
		recordLivePaneOccupancy(inv, sessions, runtimes)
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
			ps := panesByLoc[k]
			shellOnly := isLive && rec.IsTarget() && len(ps) > 0
			var layout string
			for _, p := range ps {
				if p.WindowLayout != "" {
					layout = p.WindowLayout
				}
				if !p.Shell() || p.SessionID != "" {
					shellOnly = false
				}
			}
			locViews = append(locViews, LocationView{
				Key:          k,
				ParentKey:    rec.ParentKey(),
				Mux:          locationViewMux(muxName, rec.Instance, nil),
				Instance:     rec.Instance,
				SessionID:    rec.SessionID,
				Session:      rec.Session,
				WindowID:     rec.WindowID,
				Window:       rec.Window,
				DisplayName:  rec.DisplayName(),
				DisplayPath:  rec.DisplayPath(),
				Live:         isLive,
				Origin:       originKey != "" && k == originKey,
				ShellOnly:    shellOnly,
				PaneCount:    len(ps),
				WindowIndex:  rec.WindowIndex,
				WindowLayout: layout,
				Agents:       slices.Clone(rec.Agents),
				Latest:       slices.Clone(rec.Latest),
				Dirs:         slices.Clone(rec.Dirs),
			})
		}
	}
	var observations OMPViews
	var hidden map[string]bool
	if invErr == nil {
		observations = ompViews(ctx, m, inv, indexed, "", s.ompViewFn)
		hidden = projectOMPViews(observations, paneBySession, locViews, runtimes)
	}
	if len(peerLocs) > 0 {
		locViews = append(locViews, peerLocs...)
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
		if hidden[key] {
			continue
		}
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
			Key:          key,
			Format:       sess.Format,
			Unread:       sessionUnread(sess, rt),
			Host:         sess.Host,
			LivePane:     sess.LivePane,
			Effort:       sess.Effort,
			Created:      sess.Created,
			LastOpened:   sess.LastOpened,
			StoppedAt:    rt.StoppedAt,
			TerminalAt:   rt.TerminalAt,
			State:        rt.State,
			Activity:     rt.Activity,
			DisplayPhase: phase,
			Waiting:      rt.Waiting,
			Yolo:         rt.Yolo,
			YoloPending:  rt.YoloPending,
			YoloError:    rt.YoloError,
			Done:         rt.Done,
			Failed:       rt.Failed,
			DirExists:    rt.DirExists,
			Locator:      locators[key],
		}
		var screenCtx string
		if p, ok := paneBySession[sess.ID]; ok && sess.Host == "" {
			// Pi and omp can report a UUID before writing a transcript.
			// Keep the Web/relay key stable across that first save without
			// changing the picker's native pane handle or inventing a file.
			if sess.LivePane != "" && verifiedRoutedSession(p, p.SessionID) {
				sv.ID, sv.Key, sv.Format = p.SessionID, p.SessionID, "pi"
				if mux.IsOMPPane(p) {
					sv.Format = "omp"
				}
				sv.LastOpened = meta.OpenedAt(sv.ID)
			}
			sv.PaneID = p.ID
			if sv.viewPaneID = observations[key].NativeID; sv.viewPaneID != "" {
				sv.Locator = p.Locator
			}
			screenCtx = p.ScreenContext
			if p.Location.IsTarget() {
				sv.LocationKey = p.Location.Key()
				sv.LocationPath = p.Location.DisplayPath()
				sv.Mux = locationViewMux(muxName, p.Location.Instance, nil)
			}
		} else if pl, ok := peerLocByAgent[key]; ok {
			sv.LocationKey = pl.Key
			sv.LocationPath = pl.DisplayPath
			sv.Mux = pl.Mux
			if adopt.IsNativeID(sess.ID) {
				// Peer pane handles are host-qualified, never local mux addresses.
				sv.LivePane = key
			}
		}
		if opts.LocationKey != "" && sv.LocationKey != opts.LocationKey {
			continue
		}
		if cost := view.Cost(sess, db); cost >= 0 {
			sv.Cost = cost
			sv.HasCost = true
		}
		ctxSess := sess
		if ctxSess.CtxWindow <= 0 {
			if h, ok := lookupHarness(cfg.Harnesses, sess.Harness); ok && h.ContextWindows[sess.Model] > 0 {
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
		views = append(views, sv)
	}

	if !opts.ExcludeNonAgent && inv != nil && opts.Harness == "" {
		stateFilter := strings.ToLower(opts.State)
		if stateFilter == "" || stateFilter == "live" {
			nonAgentRows, nonAgentPanes := adopt.NonAgentPanes(inv, sessions, cfg.HarnessNames())
			for _, na := range nonAgentRows {
				pane := nonAgentPanes[na.ID]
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
					Mux:          cmp.Or(na.Mux, locationViewMux(muxName, pane.Location.Instance, nil)),
					State:        state.Live,
					DirExists:    na.Dir == "" || config.DirExists(na.Dir),
					LocationKey:  locKey,
					LocationPath: pane.Location.DisplayPath(),
					PaneID:       pane.ID,
					Locator:      pane.Locator,
				})
			}
		}
	}

	sort.SliceStable(views, func(i, j int) bool {
		// Live sessions first (agent Sessions ahead of non-agent panes), then waiting/working, then most recent activity.
		li, lj := views[i].State == state.Live, views[j].State == state.Live
		if li != lj {
			return li
		}
		if views[i].NonAgent != views[j].NonAgent {
			return !views[i].NonAgent
		}
		wi, wj := views[i].Waiting != "", views[j].Waiting != ""
		if wi != wj {
			return wi
		}
		if !views[i].Last.Equal(views[j].Last) {
			return views[i].Last.After(views[j].Last)
		}
		return views[i].Key < views[j].Key
	})

	prefs := uistate.Load()
	hasRemote := len(peerHosts) > 0
	resolvedCols, resolvedWidths := view.ResolveColumns(cfg, prefs.Columns, hasRemote)
	colRegistry := view.AllColumns(cfg)
	colSettings := view.ColumnSettings(cfg, prefs.Columns, hasRemote)
	harnessList := make([]string, 0, len(cfg.Harnesses))
	for _, h := range cfg.Harnesses {
		harnessList = append(harnessList, h.Name)
	}
	km := keys.BuildWeb(cfg.Keys)
	keyMap := make(map[string][]string, len(keys.Defs))
	for _, d := range keys.Defs {
		ks := km.Keys(d.Action)
		if ks == nil {
			ks = []string{}
		}
		keyMap[string(d.Action)] = ks
	}
	layout := cmp.Or(prefs.Layout, cfg.Layout, "stacked")
	defLoc := cfg.DefaultLocation
	if defLoc == "" {
		defLoc = "live"
	}
	active := mux.ActiveMembers(m, cfg)
	controls := make(map[string]mux.LocationControls, len(active))
	for _, name := range active {
		controls[name] = mux.Controls(name)
	}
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
		Controls:         mux.Controls(muxName),
		Sessions:         views,
		Locations:        locViews,
	}
	if opts.IncludeArchived && !opts.ExcludeNonAgent && opts.Harness == "" && opts.State == "" && opts.LocationKey == "" {
		cp := snap
		s.targetCacheMu.Lock()
		s.snapCache = &cp
		s.snapCacheAt = time.Now()
		s.targetCacheMu.Unlock()
	}
	return snap, nil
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

func localKey(id string) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("%w: empty session id", ErrInvalidInput)
	}
	if strings.Contains(id, "/") {
		return fmt.Errorf("%w: remote peer Sessions cannot be controlled locally", ErrInvalidInput)
	}
	return nil
}

func matchSession[T any](rows []T, id string, key func(T) string) (*T, error) {
	if id == "" {
		return nil, fmt.Errorf("%w: empty session id", ErrInvalidInput)
	}
	if host, remoteID, remote := strings.Cut(id, "/"); remote && (host == "" || remoteID == "" || strings.Contains(remoteID, "/")) {
		return nil, fmt.Errorf("%w: invalid peer Session key", ErrInvalidInput)
	}
	var match *T
	count := 0
	for i, row := range rows {
		k := key(row)
		if k == id {
			return &rows[i], nil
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
		wantOwner := "ssh"
		if s.isRelayHost(cfg, host) {
			wantOwner = "relay"
		}
		if canon := s.canonicalPeerIDForOwner(cfg, host, remoteID, wantOwner); canon != "" && canon != remoteID {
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
		wantOwner = "ssh"
		if s.isRelayHost(cfg, host) {
			wantOwner = "relay"
		}
	}
	return s.resolveSessionFreshForOwner(ctx, cfg, id, wantOwner, nil)
}

func (s *Service) resolveSessionFreshForOwner(ctx context.Context, cfg config.Config, id, wantOwner string, wantConn *peerlink.Conn) (session.Session, []session.Session, error) {
	sess, sessions, err := s.resolveSessionForOwner(cfg, id, wantOwner, wantConn)
	if err == nil || !errors.Is(err, ErrNotFound) {
		return sess, sessions, err
	}
	if host, _, isPeer, pErr := splitPeerKey(id); isPeer && pErr == nil {
		if wantOwner == "relay" || (wantOwner == "" && s.isRelayHost(cfg, host)) {
			if s.relayRefreshNow(ctx, host, wantConn) {
				return s.resolveSessionForOwner(cfg, id, wantOwner, wantConn)
			}
		} else if h, ok := findConfiguredHost(cfg, host); ok && s.refreshPeerNow(ctx, h) {
			return s.resolveSessionForOwner(cfg, id, wantOwner, wantConn)
		}
	}
	return sess, sessions, err
}

func (s *Service) resolveSession(cfg config.Config, id string) (session.Session, []session.Session, error) {
	wantOwner := ""
	if host, _, isPeer, err := splitPeerKey(id); isPeer && err == nil {
		wantOwner = "ssh"
		if s.isRelayHost(cfg, host) {
			wantOwner = "relay"
		}
	}
	return s.resolveSessionForOwner(cfg, id, wantOwner, nil)
}

func (s *Service) resolveSessionForOwner(cfg config.Config, id, wantOwner string, wantConn *peerlink.Conn) (session.Session, []session.Session, error) {
	if host, remoteID, isPeer, err := splitPeerKey(id); isPeer && err == nil {
		if wantOwner == "" {
			wantOwner = "ssh"
			if s.isRelayHost(cfg, host) {
				wantOwner = "relay"
			}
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
				sessions = slices.Clone(peer.sessions)
				for _, pending := range peer.pendingLaunches {
					if now.After(pending.expiresAt) {
						continue
					}
					if !slices.ContainsFunc(sessions, func(s session.Session) bool { return s.Host == host && s.ID == pending.sess.ID }) {
						sessions = append(sessions, pending.sess)
					}
				}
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
	if host, remoteID, isPeer, useRelay, _, pErr := s.resolvePeerKey(cfg, id); isPeer {
		if pErr != nil {
			return pErr
		}
		if useRelay {
			return meta.SaveOpened(host+"/"+remoteID, time.Now())
		}
		h, ok := findConfiguredHost(cfg, host)
		if !ok {
			return fmt.Errorf("%w: unknown host %q", ErrInvalidInput, host)
		}
		if _, _, tErr := h.TransportFields(false); tErr != nil {
			return fmt.Errorf("%w: %v", ErrInvalidInput, tErr)
		}
		return meta.SaveOpened(host+"/"+remoteID, time.Now())
	}
	sess, sessions, err := s.resolveLocalSession(cfg, id)
	if errors.Is(err, ErrNotFound) && (adopt.IsNativeID(id) || uuid.Validate(id) == nil) {
		p, paneErr := discoverSessionPane(m, sessions, cfg.HarnessNames(), id)
		if paneErr != nil {
			return paneErr
		}
		if p.ID != "" && (adopt.IsNativeID(id) || verifiedRoutedSession(p, id)) {
			return meta.SaveOpened(id, time.Now())
		}
	}
	if err != nil {
		return err
	}
	return meta.SaveOpened(session.Key(sess), time.Now())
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
	return s.ReadTurnsWithOptions(ctx, id, TurnOptions{Limit: limit, IncludeTools: includeTools, IncludeStatus: includeStatus})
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
}

// ReadTurnsWithOptions applies the projection at the owner, before relay
// serialization, and also handles local reads, SSH and older connectors.
func (s *Service) ReadTurnsWithOptions(ctx context.Context, id string, opts TurnOptions) ([]session.Turn, session.LiveStatus, error) {
	turns, ls, err := s.readTurns(ctx, id, opts)
	if err == nil && opts.TraceSummary {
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
	}
	return turns, ls, err
}

func (s *Service) readTurns(ctx context.Context, id string, opts TurnOptions) ([]session.Turn, session.LiveStatus, error) {
	limit, includeTools, includeStatus := opts.Limit, opts.IncludeTools, opts.IncludeStatus
	if err := ctx.Err(); err != nil {
		return nil, session.LiveStatus{}, err
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 500 {
		limit = 500
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return nil, session.LiveStatus{}, err
	}
	if host, remoteID, isPeer, useRelay, relayConn, pErr := s.resolvePeerKey(cfg, id); isPeer {
		if pErr != nil {
			return nil, session.LiveStatus{}, pErr
		}
		wantOwner := "ssh"
		if useRelay {
			wantOwner = "relay"
		}
		targetID := remoteID
		sess, peers, rErr := s.resolveSessionFreshForOwner(ctx, cfg, host+"/"+remoteID, wantOwner, relayConn)
		if rErr == nil && sess.Host == host && sess.ID != "" {
			targetID = sess.ID
		} else if rErr != nil && !errors.Is(rErr, ErrNotFound) {
			return nil, session.LiveStatus{}, rErr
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
		} else {
			if h, ok := findConfiguredHost(cfg, host); ok {
				ownerTarget = sshTargetKey(h)
			}
			turns, ls, resolvedID, tErr = peerTurnsResolved(ctx, cfg, host, targetID, limit, includeTools)
		}
		if tErr != nil {
			return nil, session.LiveStatus{}, tErr
		}
		if resolvedID != "" && resolvedID != targetID {
			// An omp UUID is final, not a provisional handle. An unknown
			// UUID is not evidence of an aliasable launch either.
			if cmp.Or(sess.Format, sess.Harness) == "omp" || rErr != nil && uuid.Validate(targetID) == nil {
				return nil, session.LiveStatus{}, fmt.Errorf("%w: peer returned a different Session", ErrNotFound)
			}
			s.recordPeerLaunchAlias(host, targetID, resolvedID, wantOwner, ownerConn, ownerTarget)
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
						return nil, session.LiveStatus{}, tErr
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
			return turns, session.LiveStatus{}, nil
		}
		if ls.Empty() {
			rtKey := host + "/" + cmp.Or(resolvedID, targetID)
			if rt, ok := s.peerSessionRuntimeForOwner(host, rtKey, wantOwner, ownerConn, ownerTarget); ok {
				ls = harness.MergeLiveStatus(ls, session.LiveStatus{}, rt.State, rt.Activity, rt.Waiting)
			}
		}
		return turns, ls, nil
	}
	id = s.CanonicalSessionKey(id)
	if adopt.IsNonAgentID(id) {
		if m == nil || !m.Active() {
			return nil, session.LiveStatus{}, ErrNoMux
		}
		if _, ok := m.(mux.ScreenReader); !ok {
			return []session.Turn{}, session.LiveStatus{}, nil
		}
		_, screen, rErr := adopt.ReadNonAgentScreen(m, nil, id, cfg.HarnessNames())
		if rErr != nil {
			return nil, session.LiveStatus{}, fmt.Errorf("%w: %v", ErrNotFound, rErr)
		}
		text := cleanScreenForChat(screen)
		if text == "" {
			text = strings.TrimSpace(view.ScreenText(screen))
		}
		if text != "" {
			return []session.Turn{{Role: "screen", Text: text}}, session.LiveStatus{}, nil
		}
		return []session.Turn{}, session.LiveStatus{}, nil
	}
	opts.Limit = limit
	var sessions []session.Session
	if !adopt.IsNativeID(id) {
		if err := localKey(id); err != nil {
			return nil, session.LiveStatus{}, err
		}
		sessions = s.indexForTurns(ctx, cfg)
		if err := ctx.Err(); err != nil {
			return nil, session.LiveStatus{}, err
		}
		row, err := matchSession(sessions, id, session.Key)
		if err == nil {
			sess := *row
			if opts.Watch && cmp.Or(sess.Format, sess.Harness) == "omp" && sess.File != "" {
				s.watchTurns(sess.ID, sess.File)
			}
			turns := recentSessionTurns(sess, opts)
			if !includeStatus {
				return turns, session.LiveStatus{}, nil
			}
			ls := s.localLiveStatus(ctx, cfg, m, sess, sessions)
			return turns, ls, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return nil, session.LiveStatus{}, err
		}
	}
	if m != nil && m.Active() {
		omp := live.IsOMPLaunch(id)
		if name := adopt.LaunchHarness(id); name != "" && !omp {
			if _, _, inv, dErr := adopt.Discover(m, sessions, cfg.HarnessNames()); dErr == nil {
				if real, ok := adopt.LaunchedSession(inv, sessions, id, name); ok {
					s.recordLocalLaunchAlias(id, real.ID)
					turns := recentSessionTurns(real, opts)
					var ls session.LiveStatus
					if includeStatus {
						ls = s.localLiveStatus(ctx, cfg, m, real, sessions)
					}
					return turns, ls, nil
				}
			}
		}
		p, err := discoverTurnPane(ctx, m, sessions, cfg.HarnessNames(), id)
		if err != nil {
			return nil, session.LiveStatus{}, err
		}
		if omp && !mux.VerifiedOMP(p, id) {
			return nil, session.LiveStatus{}, fmt.Errorf("%w: omp has not confirmed Session %q", ErrNotFound, id)
		}
		if p.ID != "" {
			if adopt.IsNativeID(id) && p.Agent == "omp" && !p.SessionVerified {
				if history := s.ternOMPHistory(ctx, cfg, m, p, opts); len(history) != 0 {
					return history, session.LiveStatus{}, nil
				}
			}
			var ls session.LiveStatus
			var screen string
			if reader, ok := m.(mux.ScreenReader); ok {
				if adopt.IsNativeID(id) {
					if text, handled, err := mux.ReadTernSurface(ctx, m, p); handled {
						if err != nil {
							return nil, ls, err
						}
						// The surface document is not a live status footer or a transcript.
						return []session.Turn{{Role: "screen", Text: text}}, ls, nil
					}
				}
				if raw, rErr := reader.ReadScreen(p.Target()); rErr == nil {
					screen = raw
					if includeStatus {
						ls = harness.MergeLiveStatus(session.LiveStatus{}, harness.ParseLiveScreenStatus(cmp.Or(p.Agent, p.Cmd), screen), state.Live, "", "")
					}
				}
			}
			if verifiedRoutedSession(p, id) {
				// Linked, but no turn has been persisted yet. A startup screen
				// is neither a conversation nor evidence of a failed link.
				return []session.Turn{}, ls, nil
			}
			if adopt.IsNativeID(id) && mux.IsPiPaneForConfig(p, cfg.HarnessNames(), cfg.Harnesses) {
				if history, ok := s.piPaneHistory(cfg, p, screen, limit, includeTools); ok {
					return history, ls, nil
				}
			}
			if text := cleanScreenForChat(screen); text != "" {
				return []session.Turn{{Role: "screen", Text: text}}, ls, nil
			}
			return []session.Turn{}, ls, nil
		}
	}
	return nil, session.LiveStatus{}, fmt.Errorf("%w: session %q", ErrNotFound, id)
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

func recentSessionTurns(s session.Session, opts TurnOptions) []session.Turn {
	format := cmp.Or(s.Format, s.Harness)
	limit := opts.Limit
	if opts.IncludeTools {
		if format == "omp" && opts.TraceSummary {
			return session.RecentOMPTrace(s.File, limit, true)
		}
		return session.RecentTurnsWithTrace(format, s.ID, s.File, s.Database, s.Isolated, limit)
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
	return session.RecentTextForSession(format, s.ID, s.File, limit, false)
}

func (s *Service) localLiveStatus(ctx context.Context, cfg config.Config, m mux.Multiplexer, sess session.Session, sessions []session.Session) session.LiveStatus {
	format := cmp.Or(sess.Format, sess.Harness)
	tr := session.ReadLiveStatus(format, sess.ID, sess.File, sess.Database)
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
		_, locs, inv, err := adopt.DiscoverWithInventory(m, sessions, cfg.HarnessNames(), candidates, nil)
		locators = locs
		if inv != nil {
			if p, ok := inv.LiveSessions[sess.ID]; ok {
				livePane = p
			} else if format == "omp" && err == nil && sess.Dir != "" {
				if ompViews(ctx, m, inv, sessions, sess.Dir, s.ompViewFn)[sess.ID].Working {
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
	rt := state.ComputeWithOwners([]session.Session{sess}, locators, panePIDs)[sess.ID]
	if livePane.ID != "" || sess.LivePane != "" {
		rt.State = state.Live
	}
	if rt.State != state.Live {
		return session.LiveStatus{}
	}
	var sc session.LiveStatus
	if livePane.ID != "" && m != nil {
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
		remoteWG.Add(1)
		go func() {
			defer remoteWG.Done()
			hits, okCnt, err := peerSearch(ctx, eligiblePeers, query)
			remoteMu.Lock()
			remoteHits = append(remoteHits, hits...)
			peerOK += okCnt
			if peerErr == nil {
				peerErr = err
			}
			remoteMu.Unlock()
		}()
	}
	for _, rHost := range relaySearchHosts {
		rHost := rHost
		remoteWG.Add(1)
		go func() {
			defer remoteWG.Done()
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
		}()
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

	hitsByKey := map[string]SearchHit{}
	for f, lines := range fileHits {
		if sess, ok := byFile[f]; ok {
			hitsByKey[searchHitKey("", sess.ID)] = SearchHit{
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

	out := make([]SearchHit, 0, len(hitsByKey))
	for _, h := range hitsByKey {
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Matches != out[j].Matches {
			return out[i].Matches > out[j].Matches
		}
		if out[i].Host != out[j].Host {
			return out[i].Host < out[j].Host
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
			if st == "" {
				st = "checking"
			}
			switch st {
			case "online":
				out.PeerStatusCounts["online"]++
				if configured[h.Name] {
					out.PeerUp[h.Name] = true
				}
			case "offline":
				out.PeerStatusCounts["offline"]++
				if configured[h.Name] {
					out.PeerUp[h.Name] = false
				}
			default:
				out.PeerStatusCounts["checking"]++
				if configured[h.Name] {
					out.PeerUp[h.Name] = false
				}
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

func focusTarget(sess session.Session, inv *mux.Inventory, locators map[string]string) string {
	if sess.Host == "" && cmp.Or(sess.Format, sess.Harness) == "omp" {
		if inv != nil {
			if p, ok := mux.OMPPane(inv.Panes, sess.ID); ok {
				return p.Target()
			}
		}
		return ""
	}
	key := session.Key(sess)
	if inv != nil {
		if p, ok := inv.LiveSessions[key]; ok && p.Target() != "" {
			return p.Target()
		}
	}
	return locators[key]
}

// Focus switches the active multiplexer to the running Target owning session id.
func (s *Service) Focus(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := localKey(id); err != nil {
		return err
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return err
	}
	if m == nil || !m.Active() {
		return ErrNoMux
	}
	if adopt.IsNonAgentID(id) {
		return adopt.FocusNonAgent(m, id, cfg.HarnessNames())
	}
	if adopt.IsNativeID(id) {
		return adopt.FocusNative(m, id, cfg.HarnessNames())
	}
	sess, sessions, err := s.resolveLocalSession(cfg, id)
	if errors.Is(err, ErrNotFound) && uuid.Validate(id) == nil {
		p, paneErr := discoverSessionPane(m, sessions, cfg.HarnessNames(), id)
		if paneErr != nil {
			return paneErr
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

// Resume focuses a running Session or opens its native resume command in the mux
// (or forwards detached resume over SSH for a configured remote peer Session).
func (s *Service) Resume(ctx context.Context, opts ResumeOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return err
	}
	if host, remoteID, isPeer, useRelay, relayConn, pErr := s.resolvePeerKey(cfg, opts.ID); isPeer {
		if pErr != nil {
			return pErr
		}
		var err error
		if useRelay {
			err = s.relayResume(ctx, host, remoteID, opts, relayConn)
		} else {
			err = peerResume(ctx, cfg, host, remoteID, opts)
		}
		if err != nil {
			return err
		}
		s.invalidatePeer(cfg, host)
		return nil
	}
	if err := localKey(opts.ID); err != nil {
		return err
	}
	if adopt.IsNonAgentID(strings.TrimSpace(opts.ID)) {
		return fmt.Errorf("%w: non-agent pane is not an agent Session", ErrInvalidInput)
	}
	if m == nil || !m.Active() || !m.HasWindows() {
		return ErrNoMux
	}
	sess, sessions, err := s.resolveLocalSession(cfg, opts.ID)
	if err != nil {
		return err
	}
	unlock := s.lockSession(sess.ID)
	defer unlock()
	return s.resumeWithFileLock(ctx, cfg, m, sess, sessions, opts)
}

func (s *Service) resumeWithFileLock(ctx context.Context, cfg config.Config, m mux.Multiplexer, sess session.Session, sessions []session.Session, opts ResumeOptions) error {
	sum := sha256.Sum256([]byte(sess.ID))
	lockPath := filepath.Join(axdir.State("locks"), "resume-"+hex.EncodeToString(sum[:12])+".lock")
	return axdir.WithLock(lockPath, func() error {
		return s.resumeUnlocked(ctx, cfg, m, sess, sessions, opts)
	})
}

func (s *Service) resumeUnlocked(ctx context.Context, cfg config.Config, m mux.Multiplexer, sess session.Session, sessions []session.Session, opts ResumeOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h, ok := lookupHarness(cfg.Harnesses, sess.Harness)
	if !ok {
		return fmt.Errorf("unknown harness %q", sess.Harness)
	}
	_, locators, inv, err := adopt.Discover(m, sessions, cfg.HarnessNames())
	if err != nil {
		return err
	}
	if !opts.Yolo {
		win := focusTarget(sess, inv, locators)
		if win == "" && h.Format != "omp" && s.wasRecentlyOpened(sess.ID) {
			if inv != nil {
				for _, p := range inv.Panes {
					if p.SessionID == sess.ID || p.Tag == sess.ID {
						win = p.Target()
						break
					}
				}
			}
			if win == "" {
				if opts.NoFocus {
					return nil
				}
				deadline := time.Now().Add(400 * time.Millisecond)
				for time.Now().Before(deadline) {
					for _, p := range m.Panes() {
						if p.SessionID == sess.ID || p.Tag == sess.ID {
							win = p.Target()
							break
						}
					}
					if win != "" {
						break
					}
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(40 * time.Millisecond):
					}
				}
				if win == "" {
					return nil
				}
			}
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
	cmd, dir, err := buildResumeCommandWithModel(cfg, h, sess, opts.Model, opts.Yolo, opts.Args)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	destination := cmp.Or(strings.TrimSpace(opts.Target), cfg.MuxGroup)
	if opts.RestoreTarget {
		dst, err := rememberedTarget(inv, sess.ID)
		if err != nil {
			return err
		}
		destination = dst.Instance
		restorer, ok := m.(mux.WindowRestorer)
		if !ok {
			return fmt.Errorf("%w: multiplexer cannot restore a Target", ErrInvalidInput)
		}
		if err := restorer.RestoreWindow(dst, mux.AgentPlacement{Agent: sess.ID, Dir: dir, Title: dst.Window, Command: cmd, Harness: sess.Harness}, !opts.NoFocus); err != nil && !errors.Is(err, mux.ErrAlreadyLive) {
			return err
		}
	} else if opts.Location != nil {
		destination = opts.Location.Instance
		if _, _, err := s.placeAgentInLocation(cfg, m, opts.Location, dir, view.WindowTitle(sess, mux.BackendName(m, cfg)), sess.ID, cmd); err != nil {
			return err
		}
	} else {
		target := destination
		if opts.tmuxViewer && inv != nil && strings.HasPrefix(inv.Scope, "composite:") {
			_, group, tagged := strings.Cut(target, "::")
			if tagged {
				target = group
			}
			target = "tmux::" + target
		}
		destination = target
		if err := m.Open(dir, view.WindowTitle(sess, mux.BackendName(m, cfg)), cmd, sess.ID, target, !opts.NoFocus); err != nil {
			return err
		}
	}
	// Keep the cross-process resume lock until the child reports the active UUID.
	if _, err := confirmOMPResume(ctx, m, cfg, h, destination, opts.Args, sess.ID, ""); err != nil {
		return err
	}
	s.markRecentlyOpened(sess.ID)
	return nil
}

// Opening a Target precedes both the OMP lease and the active Session route.
// Fork and resume must not report success based on placement alone.
func confirmOMPResume(ctx context.Context, m mux.Multiplexer, cfg config.Config, h config.Harness, destination, args, id, pane string) (mux.Pane, error) {
	if stockOMPResume(h) && slices.Contains([]string{"tmux", "tern"}, mux.LaunchBackendName(m, cfg, destination)) {
		extra, _ := shell.SplitPosix(args)
		if harness.OMPInteractive(extra) {
			return waitForRoutedLaunch(ctx, m, id, pane)
		}
	}
	return mux.Pane{}, nil
}

func (s *Service) placeAgentInLocation(cfg config.Config, m mux.Multiplexer, loc *TargetLocation, placeDir, title, agentID, cmd string) (mux.Location, string, error) {
	dst, dErr := validateLocalDestination(cfg, m, loc.ToMux())
	if dErr != nil {
		return mux.Location{}, "", dErr
	}
	req := mux.AgentPlacement{
		Dir:     placeDir,
		Title:   title,
		Agent:   agentID,
		Command: cmd,
	}
	if dst.IsTarget() {
		if placed, pid, handled, pErr := placeWithPane(m, dst, req); handled {
			return placed, pid, pErr
		}
		if wa, ok := m.(mux.WindowActions); ok {
			if pErr := wa.NewPane(dst, "cd "+shell.QuotePosix(placeDir)+" && "+cmd); pErr != nil {
				return mux.Location{}, "", pErr
			}
			return dst, "", nil
		}
		return mux.Location{}, "", fmt.Errorf("%w: multiplexer cannot place a session into the selected Target", ErrInvalidInput)
	}
	if dst.SessionID != "" || dst.Session != "" {
		if w := strings.TrimSpace(dst.Window); w != "" {
			req.Title = w
			req.ExactTitle = true
		}
		if handled, pErr := mux.LaunchInParent(m, dst, req); handled {
			return mux.Location{}, "", pErr
		}
		if placed, pid, ok, pErr := placeWithPane(m, dst, req); ok {
			if !placed.IsTarget() {
				placed = mux.Location{}
			}
			return placed, pid, pErr
		}
		if err := m.Open(placeDir, req.Title, cmd, agentID, cmp.Or(dst.Session, dst.SessionID), false); err != nil {
			return mux.Location{}, "", err
		}
		return mux.Location{}, "", nil
	}
	return mux.Location{}, "", fmt.Errorf("%w: destination location requires a parent session or target", ErrInvalidInput)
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
		return mux.Location{}, fmt.Errorf("%w: multiple remembered Targets for %q", ErrInvalidInput, id)
	}
	if !best.IsTarget() {
		return mux.Location{}, fmt.Errorf("%w: no remembered Target for %q", ErrNotFound, id)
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
	ID       string          `json:"id"`
	Host     string          `json:"host,omitempty"`
	Harness  string          `json:"harness"`
	Format   string          `json:"format,omitempty"`
	Dir      string          `json:"dir"`
	PaneID   string          `json:"pane_id,omitempty"`
	Location *TargetLocation `json:"location,omitempty"`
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
	if m == nil || !m.Active() || !m.HasWindows() {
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
	var (
		cmd       string
		title     string
		placeDir  = dir
		format    string
		waitRoute bool
	)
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
		hName, format = h.Name, h.Format
		destination := cmp.Or(opts.Target, cfg.MuxGroup)
		if opts.Location != nil {
			destination = opts.Location.Instance
		}
		launch, err := buildLaunchCommand(cfg, h, harness.LaunchPlanOptions{
			Dir: dir, NewID: newID, Model: opts.Model, Yolo: opts.Yolo, Args: opts.Args,
		}, (h.Format == "pi" || h.Format == "omp") && slices.Contains([]string{"tmux", "tern"}, mux.LaunchBackendName(m, cfg, destination)))
		if err != nil {
			return LaunchResult{}, err
		}
		if err := adopt.RecordLaunchHandle(newID, h); err != nil {
			return LaunchResult{}, err
		}
		cmd, placeDir, waitRoute = launch.command, launch.dir, launch.trackRoute
		dir = placeDir
		title = h.Name + ":" + filepath.Base(dir)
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
		dst, dErr := validateLocalDestination(cfg, m, opts.Location.ToMux())
		if dErr != nil {
			return LaunchResult{}, dErr
		}
		if dst.IsTarget() {
			req := mux.AgentPlacement{
				Dir:     placeDir,
				Title:   title,
				Agent:   placementAgent,
				Command: cmd,
			}
			if placed, pid, handled, pErr := placeWithPane(m, dst, req); handled {
				if pErr != nil {
					return LaunchResult{}, pErr
				}
				placedLoc, placedPaneID = placed, pid
			} else if wa, ok := m.(mux.WindowActions); ok {
				if pErr := wa.NewPane(dst, "cd "+shell.QuotePosix(placeDir)+" && "+cmd); pErr != nil {
					return LaunchResult{}, pErr
				}
				placedLoc = dst
			} else {
				return LaunchResult{}, fmt.Errorf("%w: multiplexer cannot place a session into the selected Target", ErrInvalidInput)
			}
		} else if dst.SessionID != "" || dst.Session != "" {
			req := mux.AgentPlacement{
				Dir:     placeDir,
				Title:   title,
				Agent:   placementAgent,
				Command: cmd,
			}
			if w := strings.TrimSpace(dst.Window); w != "" {
				req.Title = w
				req.ExactTitle = true
			}
			if handled, pErr := mux.LaunchInParent(m, dst, req); handled {
				if pErr != nil {
					return LaunchResult{}, pErr
				}
			} else if placed, pid, ok, pErr := placeWithPane(m, dst, req); ok {
				if pErr != nil {
					return LaunchResult{}, pErr
				}
				placedLoc, placedPaneID = placed, pid
			} else {
				target := cmp.Or(dst.Session, dst.SessionID, opts.Target, cfg.MuxGroup)
				if err := m.Open(placeDir, req.Title, cmd, placementAgent, target, opts.Focus); err != nil {
					return LaunchResult{}, err
				}
			}
		} else {
			return LaunchResult{}, fmt.Errorf("%w: target location requires a parent session or space", ErrInvalidInput)
		}
	} else {
		target := cmp.Or(opts.Target, cfg.MuxGroup)
		if err := m.Open(placeDir, title, cmd, placementAgent, target, opts.Focus); err != nil {
			return LaunchResult{}, err
		}
	}

	res := LaunchResult{ID: newID, Harness: hName, Format: format, Dir: dir, PaneID: placedPaneID}
	if placedLoc.IsTarget() {
		locCopy := toTargetLocation(placedLoc)
		res.Location = &locCopy
	}
	if waitRoute {
		p, err := waitForRoutedLaunch(ctx, m, newID, placedPaneID)
		if err != nil {
			return res, err
		}
		res.PaneID = p.ID
		if res.Location == nil {
			loc := toTargetLocation(p.Location)
			res.Location = &loc
		}
	} else if opts.DelegateParent != "" && adopt.LaunchHarness(newID) != "" {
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
			deadline := time.Now().Add(1200 * time.Millisecond)
		discover:
			for time.Now().Before(deadline) {
				if inv, invErr := inspector.Inventory(); invErr == nil {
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
						break
					}
				}
				select {
				case <-ctx.Done():
					break discover
				case <-time.After(60 * time.Millisecond):
				}
			}
		}
	}
	if opts.DelegateParent != "" {
		// The new UUID may not have a transcript yet. Update it exactly,
		// without the prefix resolution used by interactive metadata edits.
		if err := meta.Update(res.ID, func(m *meta.Meta) {
			m.Labels = session.EditLabels(m.Labels, "ax.parent="+opts.DelegateParent)
		}); err != nil {
			return res, fmt.Errorf("could not save ax.parent: %w", err)
		}
	}
	return res, nil
}

func waitForDelegateSession(ctx context.Context, m mux.Multiplexer, cfg config.Config, launch LaunchResult) (mux.Pane, error) {
	inspector, ok := m.(mux.Inspector)
	if !ok {
		return mux.Pane{}, errors.New("cannot verify worker Session without Target inventory; ax.parent not set")
	}
	wait, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	names := cfg.HarnessNames()
	for {
		inv, err := inspector.Inventory()
		if err != nil {
			return mux.Pane{}, fmt.Errorf("cannot verify worker Session; ax.parent not set: %w", err)
		}
		var found mux.Pane
		for _, p := range inv.Panes {
			if p.Tag != launch.ID || p.Dead || p.Shell() || !p.SessionVerified || p.SessionID == launch.ID ||
				!ValidDelegateParent(p.SessionID) || p.Harness(names) != launch.Harness || !p.Location.IsTarget() {
				continue
			}
			if launch.PaneID != "" && stripCompositePrefix(p.ID) != stripCompositePrefix(launch.PaneID) {
				continue
			}
			if found.SessionID != "" && found.SessionID != p.SessionID {
				return mux.Pane{}, errors.New("ambiguous worker Session; ax.parent not set")
			}
			found = p
		}
		if found.SessionID != "" {
			return found, nil
		}
		select {
		case <-wait.Done():
			return mux.Pane{}, fmt.Errorf("worker did not confirm its Session ID; ax.parent not set: %w", wait.Err())
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// SendOptions delivers text or an interrupt signal to a live Session.
type SendOptions struct {
	waitForPi       bool
	ResumeIfStopped bool   `json:"resume_if_stopped,omitempty"`
	RequestID       string `json:"request_id,omitempty"`
	ID              string `json:"id"`
	Text            string `json:"text,omitempty"`
	Enter           bool   `json:"enter"`
	Interrupt       bool   `json:"interrupt,omitempty"`
}

type sendReceipt struct {
	id        string
	enter     bool
	interrupt bool
	textHash  [32]byte
	outcome   error
	expires   time.Time
}

// Send delivers text or Ctrl-C to a running Session through its multiplexer
// (or forwards over SSH for a configured remote peer Session).
func (s *Service) Send(ctx context.Context, opts SendOptions) error {
	if opts.RequestID == "" {
		return s.sendWithResume(ctx, opts)
	}
	token, err := uuid.Parse(opts.RequestID)
	if err != nil || token == uuid.Nil {
		return fmt.Errorf("%w: invalid send request ID", ErrInvalidInput)
	}
	unlock := s.lockSession("send/" + token.String())
	defer unlock()
	want := sendReceipt{id: opts.ID, enter: opts.Enter, interrupt: opts.Interrupt, textHash: sha256.Sum256([]byte(opts.Text))}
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
		if got.id != want.id || got.enter != want.enter || got.interrupt != want.interrupt || got.textHash != want.textHash {
			return fmt.Errorf("%w: send request ID already used for different input", ErrInvalidInput)
		}
		return got.outcome
	}
	err = s.sendWithResume(ctx, opts)
	if err == nil || errors.Is(err, mux.ErrTextStaged) || errors.Is(err, live.ErrCodexDeliveryUnknown) {
		want.outcome = err
		want.expires = time.Now().Add(5 * time.Minute)
		s.sessLockMu.Lock()
		s.sendReceipts[token] = want
		s.sessLockMu.Unlock()
	}
	return err
}

func (s *Service) sendWithResume(ctx context.Context, opts SendOptions) error {
	err := s.deliverInput(ctx, opts)
	if errors.Is(err, mux.ErrTextStaged) || !opts.ResumeIfStopped || opts.Interrupt || !opts.Enter || opts.Text == "" || !errors.Is(err, ErrNotFound) {
		return err
	}
	if err := s.Resume(ctx, ResumeOptions{ID: opts.ID, NoFocus: true, forMessage: true}); err != nil && !errors.Is(err, mux.ErrSessionInUse) {
		return err
	}
	opts.waitForPi = true
	wait, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	for {
		err = s.deliverInput(wait, opts)
		if errors.Is(err, mux.ErrTextStaged) || (!errors.Is(err, ErrNotFound) && !errors.Is(err, mux.ErrThreadUnverified) && !errors.Is(err, mux.ErrSessionInUse)) {
			return err
		}
		select {
		case <-wait.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("resumed session has not reported a ready input target: %v", err)
		case <-time.After(200 * time.Millisecond):
		}
	}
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
	if host, remoteID, isPeer, useRelay, relayConn, pErr := s.resolvePeerKey(cfg, id); isPeer {
		if pErr != nil {
			return pErr
		}
		var err error
		if useRelay {
			err = s.relaySend(ctx, host, remoteID, opts, relayConn)
		} else {
			err = peerSend(ctx, cfg, host, remoteID, opts)
		}
		if err != nil {
			return err
		}
		s.invalidatePeer(cfg, host)
		return nil
	}
	if err := localKey(id); err != nil {
		return err
	}
	if adopt.IsNonAgentID(id) {
		return fmt.Errorf("%w: non-agent pane is not an agent Session", ErrInvalidInput)
	}
	sess, sessions, err := s.resolveLocalSession(cfg, id)
	if err == nil {
		id = sess.ID
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	unlock := s.lockSession(id)
	defer unlock()
	if err == nil && (opts.waitForPi || s.wasRecentlyOpened(id)) {
		h, _ := lookupHarness(cfg.Harnesses, sess.Harness)
		opts.waitForPi = stockPiResume(h)
	} else {
		opts.waitForPi = false
	}
	paneErr := deliverPaneInput(cfg, m, sessions, id, opts, err)
	if paneErr != nil && err == nil && cmp.Or(sess.Format, sess.Harness) == "omp" && errors.Is(paneErr, ErrNotFound) {
		// A missing route can be /new or an expired heartbeat. Never turn
		// that into an implicit launch and send to a different client.
		return fmt.Errorf("no verified live omp Target for Session %s; use ax attach to resume it", id)
	}
	if paneErr == nil || errors.Is(paneErr, mux.ErrTextStaged) || err != nil || !opts.Enter || opts.Interrupt || opts.Text == "" || strings.HasPrefix(strings.TrimSpace(opts.Text), "/") {
		return paneErr
	}
	if !errors.Is(paneErr, ErrNotFound) && !errors.Is(paneErr, mux.ErrThreadUnverified) && !errors.Is(paneErr, mux.ErrSessionInUse) && !errors.Is(paneErr, ErrNoMux) {
		return paneErr
	}
	h, ok := lookupHarness(cfg.Harnesses, sess.Harness)
	if ok && h.Format == "codex" {
		if delivered, nativeErr := live.SendLoadedCodexText(ctx, h, sess.File, sess.ID, opts.RequestID, opts.Text); delivered || nativeErr != nil {
			return nativeErr
		}
	}
	return paneErr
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
		if p.ID == "" || p.Shell() {
			return fmt.Errorf("%w: Session %q has no live pane", ErrNotFound, id)
		}
		if omp || mux.IsOMPPane(p) {
			if !mux.VerifiedOMP(p, id) {
				return fmt.Errorf("no verified live omp Target for Session %s", id)
			}
			omp = true
			origNativePane = p
		}
		if opts.waitForPi && !p.SessionVerified && (strings.HasPrefix(p.ID, "%") || strings.HasPrefix(p.ID, "tmux::%") || strings.HasPrefix(stripCompositePrefix(p.ID), "tern:")) {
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
		return fmt.Errorf("multiplexer cannot verify omp Session ownership")
	} else if resolveErr != nil {
		return resolveErr
	}
	var verify mux.PaneVerifier
	if expectedSessionID != "" {
		verify = func(p mux.Pane) error {
			if omp && (p.PID != origNativePane.PID || p.ID != origNativePane.ID || p.Location.Key() != origNativePane.Location.Key() || !mux.IsOMPPane(p)) {
				return fmt.Errorf("omp Target changed before input delivery")
			}
			return adopt.VerifyPaneSession(m, p, expectedSessionID, harnessNames)
		}
	} else if isNativeTarget {
		origCodexID := origNativePane.ScreenThreadID
		if !origNativePane.ScreenObserved && mux.IsCodexPane(origNativePane, harnessNames) {
			if origNativePane.SessionVerified && origNativePane.SessionID != "" {
				origCodexID = origNativePane.SessionID
			} else if _, canRead := m.(mux.ScreenReader); canRead {
				return fmt.Errorf("cannot verify native codex screen during discovery before input delivery")
			}
		} else if !origNativePane.ScreenObserved {
			var cErr error
			origCodexID, cErr = adopt.CodexScreenThreadID(m, origNativePane, harnessNames)
			if cErr != nil {
				return cErr
			}
		}
		verify = func(p mux.Pane) error {
			return adopt.VerifyNativePane(m, origNativePane, origCodexID, p, harnessNames)
		}
	}
	if opts.Interrupt {
		if iErr := mux.InterruptCheckedOrVerified(m, targetID, expectedSessionID, verify); iErr != nil {
			return iErr
		}
		if opts.Text == "" {
			return nil
		}
	}
	if opts.Text == "" && !opts.Enter {
		return fmt.Errorf("%w: text, enter, or interrupt is required", ErrInvalidInput)
	}
	return mux.SendCheckedOrVerified(m, targetID, expectedSessionID, opts.Text, opts.Enter, verify)
}

// SetPermissions toggles YOLO mode ("on" or "off") on a local or remote peer Session.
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
	if host, remoteID, isPeer, useRelay, relayConn, pErr := s.resolvePeerKey(cfg, id); isPeer {
		if pErr != nil {
			return pErr
		}
		var err error
		if useRelay {
			err = s.relaySetPermissions(ctx, host, remoteID, mode, relayConn)
		} else {
			err = peerSetPermissions(ctx, cfg, host, remoteID, mode)
		}
		if err != nil {
			return err
		}
		s.invalidatePeer(cfg, host)
		return nil
	}
	if adopt.IsNonAgentID(strings.TrimSpace(id)) {
		return fmt.Errorf("%w: non-agent pane is not an agent Session", ErrInvalidInput)
	}
	sess, _, err := s.resolveLocalSession(cfg, id)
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

// UpdateMeta applies a metadata patch to a local or remote peer Session.
func (s *Service) UpdateMeta(ctx context.Context, id string, patch MetaPatch) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return err
	}
	if host, remoteID, isPeer, useRelay, relayConn, pErr := s.resolvePeerKey(cfg, id); isPeer {
		if pErr != nil {
			return pErr
		}
		var err error
		if useRelay {
			err = s.relayUpdateMeta(ctx, host, remoteID, patch, relayConn)
		} else {
			err = UpdatePeerMeta(ctx, cfg, host, remoteID, patch)
		}
		if err != nil {
			return err
		}
		s.invalidatePeer(cfg, host)
		return nil
	}
	if adopt.IsNonAgentID(strings.TrimSpace(id)) {
		return fmt.Errorf("%w: non-agent pane is not an agent Session", ErrInvalidInput)
	}
	sess, sessions, err := s.resolveLocalSession(cfg, id)
	targetID := sess.ID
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
		}
	}
	if err != nil {
		return err
	}
	if err := axdir.ValidateSessionID(targetID); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	return meta.Update(targetID, func(m *meta.Meta) {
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
			m.SetArchive(*patch.Archived, archiveOwner)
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
	if adopt.IsNonAgentID(strings.TrimSpace(opts.ID)) {
		return convert.Result{}, fmt.Errorf("%w: non-agent pane is not an agent Session", ErrInvalidInput)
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
	if host, remoteID, isPeer, useRelay, relayConn, pErr := s.resolvePeerKey(cfg, id); isPeer {
		if pErr != nil {
			return pErr
		}
		var err error
		if useRelay {
			err = s.relayKill(ctx, host, remoteID, relayConn)
		} else {
			err = peerKill(ctx, cfg, host, remoteID)
		}
		if err != nil {
			return err
		}
		s.invalidatePeer(cfg, host)
		return nil
	}
	origID := strings.TrimSpace(id)
	id = s.CanonicalSessionKey(origID)
	wasAliased := id != origID
	if err := localKey(id); err != nil {
		return err
	}
	if adopt.IsNonAgentID(id) {
		return fmt.Errorf("%w: non-agent pane is not an agent Session", ErrInvalidInput)
	}
	sess, sessions, err := s.resolveLocalSession(cfg, id)
	if err == nil {
		id = sess.ID
	} else if !errors.Is(err, ErrNotFound) {
		return err
	} else if !adopt.IsNativeID(id) && !wasAliased && uuid.Validate(id) != nil {
		return err
	}
	unlock := s.lockSession(id)
	defer unlock()
	harnessNames := cfg.HarnessNames()
	p, paneErr := discoverSessionPane(m, sessions, harnessNames, id)
	if paneErr != nil {
		return paneErr
	}
	if err != nil && !adopt.IsNativeID(id) && !wasAliased && !verifiedRoutedSession(p, id) {
		return err
	}
	var killErr error
	if e, ok := live.Snapshot()[id]; ok && live.Running(e) && (p.PID == 0 || p.PID == e.PID) {
		killErr = live.StopOwner(id, e)
	} else if cmp.Or(sess.Format, sess.Harness) == "omp" || (mux.IsOMPPane(p) && !adopt.IsNativeID(id)) {
		// An expired report or a replacement foreground must not turn a
		// Session kill into a close of the old Target.
		return fmt.Errorf("%w: omp has not confirmed Session %q", ErrNotFound, id)
	} else if p.ID != "" && !p.Shell() && m.HasWindows() && (err == nil || p.Harness(harnessNames) != "" || p.Agent != "") {
		if !adopt.IsNativeID(id) && mux.IsCodexPane(p, harnessNames) && !p.SessionVerified {
			if _, canRead := m.(mux.ScreenReader); canRead {
				if vErr := adopt.VerifyPaneSession(m, p, id, harnessNames); vErr != nil {
					return fmt.Errorf("%w: %v", ErrNotFound, vErr)
				}
			}
		}
		killErr = adopt.CloseSessionPane(m, p, id, harnessNames)
	} else if err != nil {
		return err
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
	if host, ok := s.ternRelayHost(cfg, loc); ok {
		res, err := s.relayTernLocation(ctx, host, loc, "focus", "")
		return res.PaneID, err
	}
	if isRemoteLocation(loc, hostreg.Merge(cfg.Hosts)) {
		return "", fmt.Errorf("%w: cannot focus remote peer Location on local multiplexer", ErrInvalidInput)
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
	cfg, m, err := s.configAndMux()
	if err != nil {
		return mux.Location{}, err
	}
	if host, ok := s.ternRelayHost(cfg, parent); ok {
		res, err := s.relayTernLocation(ctx, host, parent, "create", name)
		if err != nil {
			return mux.Location{}, err
		}
		return fromPeerLinkLocation(&res.Location, host).ToMux(), nil
	}
	parent, err = validateLocalDestination(cfg, m, parent)
	if err != nil {
		return mux.Location{}, err
	}
	return mux.CreateLocation(m, parent, name)
}

func validateLocalDestination(cfg config.Config, m mux.Multiplexer, loc mux.Location) (mux.Location, error) {
	if isRemoteLocation(loc, hostreg.Merge(cfg.Hosts)) {
		return mux.Location{}, fmt.Errorf("%w: remote peer Locations are read-only from this node", ErrInvalidInput)
	}
	if m == nil || !m.Active() {
		return mux.Location{}, ErrNoMux
	}
	if owner, raw, tagged := strings.Cut(loc.Instance, "::"); tagged {
		if !slices.Contains(mux.ActiveMembers(m, cfg), owner) {
			return mux.Location{}, fmt.Errorf("%w: inactive multiplexer %q", ErrInvalidInput, owner)
		}
		if mux.BackendName(m, cfg) != "composite" {
			loc.Instance = raw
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
	if host, ok := s.ternRelayHost(cfg, loc); ok {
		if verb != "rename" && verb != "close" {
			return fmt.Errorf("%w: unsupported remote Tern Location action", ErrInvalidInput)
		}
		_, err := s.relayTernLocation(ctx, host, loc, verb, value)
		return err
	}
	if isRemoteLocation(loc, hostreg.Merge(cfg.Hosts)) || isRemoteLocation(dest, hostreg.Merge(cfg.Hosts)) {
		return fmt.Errorf("%w: remote peer Locations are read-only from this node", ErrInvalidInput)
	}
	loc, err = validateLocalDestination(cfg, m, loc)
	if err != nil {
		return err
	}
	if dest.Instance != "" || dest.SessionID != "" || dest.Session != "" {
		dest, err = validateLocalDestination(cfg, m, dest)
		if err != nil {
			return err
		}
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
	if err := localKey(id); err != nil {
		return mux.Location{}, err
	}
	if adopt.IsNonAgentID(strings.TrimSpace(id)) {
		return mux.Location{}, fmt.Errorf("%w: non-agent pane is not an agent Session", ErrInvalidInput)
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
	unlock := s.lockSession(sess.ID)
	defer unlock()
	_, locators, inv, err := adopt.Discover(m, sessions, cfg.HarnessNames())
	if err != nil {
		return mux.Location{}, err
	}
	key := session.Key(sess)
	var livePane mux.Pane
	if inv != nil {
		if sess.LivePane != "" {
			if p, nErr := adopt.NativePane(inv, key, cfg.HarnessNames()); nErr == nil {
				livePane = p
			}
		} else if sess.Host == "" && cmp.Or(sess.Format, sess.Harness) == "omp" {
			livePane, _ = mux.OMPPane(inv.Panes, sess.ID)
		} else if p, ok := mux.SessionPane(inv.Panes, key); ok {
			screenMismatch := sess.Host == "" && !p.SessionVerified && p.ScreenObserved && p.ScreenThreadID != "" && p.ScreenThreadID != key
			if !screenMismatch && (sess.Host != "" || sess.Harness == "" || p.SessionVerified || mux.PaneCmdMayOwnHarnessForConfig(p, sess.Harness, cfg.HarnessNames(), cfg.Harnesses)) {
				livePane = p
			}
		} else if locators[key] != "" {
			entry := live.Snapshot()[key]
			for _, candidate := range inv.Panes {
				if candidate.Locator == locators[key] && mux.PaneMatchesRegisteredEntry(candidate, entry, sess.Harness, cfg.HarnessNames(), cfg.Harnesses) {
					livePane = candidate
					break
				}
			}
		}
	}
	if placer, ok := m.(mux.AgentPlacer); ok {
		req := mux.AgentPlacement{
			Agent:           key,
			Pane:            livePane.ID,
			NativePID:       livePane.PID,
			Endpoint:        livePane.Endpoint,
			RequireEndpoint: livePane.Endpoint != "",
			Harness:         sess.Harness,
			Title:           view.WindowTitle(sess, mux.BackendName(m, cfg)),
			Dir:             sess.Dir,
		}
		if livePane.ID != "" && livePane.ScreenObserved && livePane.ScreenThreadID == key {
			wantKey, fallbackCwd := key, livePane.Cwd
			req.VerifyScreen = func(text, cwd string) bool {
				return adopt.VerifyCodexScreenText(text, cmp.Or(cwd, fallbackCwd), wantKey)
			}
		}
		if livePane.ID == "" {
			if inv != nil {
				if uErr := inv.UnverifiedSessionError(key, sess.Harness, cfg.Harnesses); uErr != nil {
					return mux.Location{}, uErr
				}
			}
			if locators[key] != "" || s.wasRecentlyOpened(key) {
				return mux.Location{}, fmt.Errorf("%w: session %q already has an owner but no movable pane", ErrInvalidInput, key)
			}
			if sess.Host == "" && sess.LivePane == "" && (cmp.Or(sess.Format, sess.Harness) == "codex" || mux.IsCodexHarnessName(sess.Harness)) {
				wantKey, fallbackCwd := key, sess.Dir
				req.VerifyScreen = func(text, cwd string) bool {
					return adopt.VerifyCodexScreenText(text, cmp.Or(cwd, fallbackCwd), wantKey)
				}
			}
			h, ok := lookupHarness(cfg.Harnesses, sess.Harness)
			if !ok {
				return mux.Location{}, fmt.Errorf("unknown harness %q", sess.Harness)
			}
			cmd, dir, err := buildResumeCommand(cfg, h, sess, false, "")
			if err != nil {
				return mux.Location{}, err
			}
			req.Command, req.Dir = cmd, dir
		}
		placed, err := placer.PlaceAgent(dst, req)
		if err == nil && req.Command != "" {
			s.markRecentlyOpened(key)
		}
		return placed, err
	}
	if livePane.ID != "" {
		if err := m.MoveWindow(sess.ID, cmp.Or(dst.Session, dst.SessionID)); err != nil {
			return mux.Location{}, err
		}
		return dst, nil
	}
	return mux.Location{}, errors.New("active multiplexer does not support placing sessions")
}

func (s *Service) UpdateUIPrefs(ctx context.Context, patch uistate.Patch) (uistate.Prefs, error) {
	if err := ctx.Err(); err != nil {
		return uistate.Prefs{}, err
	}
	if patch.Layout != nil {
		v := strings.TrimSpace(*patch.Layout)
		if v != "" && v != "stacked" && v != "side-by-side" {
			return uistate.Prefs{}, fmt.Errorf("%w: invalid layout %q", ErrInvalidInput, v)
		}
		patch.Layout = &v
	}
	if patch.WebTheme != nil || patch.WebThemeDark != nil || patch.WebThemeLight != nil {
		profiles, _ := webtheme.LoadProfiles(filepath.Dir(config.Path()))
		findProfile := func(id string) (webtheme.Profile, bool) {
			for _, pr := range profiles {
				if pr.ID == id {
					return pr, true
				}
			}
			return webtheme.Profile{}, false
		}
		validateTheme := func(field string, p *string, wantAppearance string) (*string, error) {
			if p == nil {
				return nil, nil
			}
			v := strings.ToLower(strings.TrimSpace(*p))
			if v != "" {
				pr, ok := findProfile(v)
				if !ok {
					return nil, fmt.Errorf("%w: unknown %s %q", ErrInvalidInput, field, v)
				}
				if wantAppearance == "light" && pr.Appearance != "light" {
					return nil, fmt.Errorf("%w: %s %q is not a light theme", ErrInvalidInput, field, v)
				}
				if wantAppearance == "dark" && pr.Appearance == "light" {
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
	if patch.LocationsGroupBy != nil {
		v := strings.TrimSpace(*patch.LocationsGroupBy)
		if v != "" && v != "none" && v != "host" && v != "mux" {
			return uistate.Prefs{}, fmt.Errorf("%w: invalid locationsGroupBy %q", ErrInvalidInput, v)
		}
		patch.LocationsGroupBy = &v
	}
	if patch.GroupBy != nil {
		v := strings.TrimSpace(*patch.GroupBy)
		if strings.ContainsAny(v, "\x00\r\n") {
			return uistate.Prefs{}, fmt.Errorf("%w: invalid groupBy", ErrInvalidInput)
		}
		if v != "" {
			v = cmp.Or(uistate.CanonicalGroupBy(v), "none")
		}
		patch.GroupBy = &v
	}
	if patch.SortCol != nil {
		v := view.ColKey(*patch.SortCol)
		if strings.ContainsAny(v, "\x00\r\n") {
			return uistate.Prefs{}, fmt.Errorf("%w: invalid sortCol", ErrInvalidInput)
		}
		patch.SortCol = &v
	}
	if patch.LocationsWidth != nil {
		v := *patch.LocationsWidth
		if v != 0 {
			v = min(max(v, 14), 80)
		}
		patch.LocationsWidth = &v
	}
	if patch.StackedPreviewPercent != nil {
		v := *patch.StackedPreviewPercent
		if v != 0 {
			v = min(max(v, 10), 90)
		}
		patch.StackedPreviewPercent = &v
	}
	if patch.SidePreviewPercent != nil {
		v := *patch.SidePreviewPercent
		if v != 0 {
			v = min(max(v, 10), 90)
		}
		patch.SidePreviewPercent = &v
	}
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

func resolveColumnLayout(cfg config.Config) ([]string, map[string]int) {
	prefs := uistate.Load()
	return view.ResolveColumns(cfg, prefs.Columns, len(hostreg.Merge(cfg.Hosts)) > 0)
}

func lookupHarness(harnesses []config.Harness, name string) (config.Harness, bool) {
	return harness.LookupConfig(harnesses, name)
}

type launchCommand struct {
	command    string
	dir        string
	trackRoute bool
}

func buildLaunchCommand(cfg config.Config, h config.Harness, opts harness.LaunchPlanOptions, supportsRoute bool) (launchCommand, error) {
	plan, err := harness.PlanLaunch(cfg, h, opts)
	if err != nil {
		return launchCommand{}, err
	}
	trackRoute := supportsRoute && h.Format == "pi" && slices.Equal(h.LaunchArgv, []string{"pi", "--session-id", "{newid}"}) &&
		len(plan.Argv) >= 3 && plan.Argv[2] == opts.NewID && harness.PiRouteAllowed(plan.Argv[3:])
	omp := harness.StockOMPLaunch(h)
	if omp {
		trackRoute = supportsRoute && harness.OMPInteractive(plan.Argv[3:])
	}
	if omp || trackRoute {
		if err := harness.WrapRoutedLaunch(&plan); err != nil {
			return launchCommand{}, err
		}
	}
	return launchCommand{command: harness.RenderShellCommand(plan, opts.NewID), dir: plan.Dir, trackRoute: trackRoute}, nil
}

func buildResumeCommand(cfg config.Config, h config.Harness, s session.Session, yolo bool, extraStr string) (string, string, error) {
	return buildResumeCommandWithModel(cfg, h, s, "", yolo, extraStr)
}

func stockOMPResume(h config.Harness) bool {
	return h.Format == "omp" && slices.Equal(h.ResumeArgv, []string{"omp", "--resume", "{transcript}"})
}

func stockPiResume(h config.Harness) bool {
	return h.Format == "pi" && slices.Equal(h.ResumeArgv, []string{"pi", "--session", "{transcript}"})
}

func buildResumeCommandWithModel(cfg config.Config, h config.Harness, s session.Session, model string, yolo bool, extraStr string) (string, string, error) {
	if err := harness.ResumeSupported(h, s); err != nil {
		return "", "", err
	}
	if err := harness.CheckAttachBusy(h, s); err != nil {
		return "", "", err
	}
	if err := live.CheckIdle(s.ID); err != nil {
		return "", "", err
	}
	plan, err := harness.PlanResume(cfg, h, s, harness.ResumePlanOptions{
		Model: model,
		Yolo:  yolo,
		Args:  extraStr,
	})
	if err != nil {
		return "", "", err
	}
	stockCodex := h.Format == "codex" && slices.Equal(h.ResumeArgv, []string{"codex", "resume", "{id}"})
	stockOMP := stockOMPResume(h)
	if (stockPiResume(h) || stockOMP || stockCodex) && len(plan.Argv) >= 3 {
		exe, err := os.Executable()
		if err != nil {
			return "", "", err
		}
		path, err := filepath.Abs(config.Path())
		if err != nil {
			return "", "", err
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
	return harness.RenderShellCommand(plan, s.ID), plan.Dir, nil
}
