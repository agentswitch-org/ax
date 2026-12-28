package service

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

// Catalog holds one observation. Inventory and Locators retain native identities
// for restore; the Targets and rows returned by Project are display evidence only.
type Catalog struct {
	cfg          config.Config
	Sessions     []session.Session
	Inventory    *mux.Inventory
	InventoryErr error
	Locators     map[string]string
	OMPViews     OMPViews
}

func filterIdentified(runs []broker.Info) []broker.Info {
	if len(runs) == 0 {
		return nil
	}
	var out []broker.Info
	for _, info := range runs {
		if info.RunID != "" && info.ID != "" {
			out = append(out, info)
		}
	}
	return out
}

// IndexCatalog overlaps the two expensive reads. The caller can start peer
// discovery or filter indexed rows before reconciling this same inventory.
func IndexCatalog(cfg config.Config, m mux.Multiplexer) Catalog {
	return indexCatalog(cfg, m, nil)
}

func indexCatalog(cfg config.Config, m mux.Multiplexer, index func(config.Config) []session.Session) Catalog {
	return indexCatalogWithCensus(cfg, m, index, sync.OnceValue(broker.Census))
}

func indexCatalogWithCensus(cfg config.Config, m mux.Multiplexer, index func(config.Config) []session.Session, census func() []broker.Info) Catalog {
	c := Catalog{cfg: cfg}
	runs := func() []broker.Info { return filterIdentified(census()) }
	if index == nil {
		index = func(cfg config.Config) []session.Session { return session.IndexForDisplayWith(cfg, census) }
	}
	var wg sync.WaitGroup
	if inspector, ok := m.(mux.Inspector); ok && m.Active() {
		wg.Go(func() {
			inv, err := mux.InventoryWith(inspector, cfg, runs)
			if err == nil {
				inv.IdentifyExternalPanes(cfg)
			}
			c.Inventory, c.InventoryErr = &inv, err
		})
	}
	c.Sessions = index(cfg)
	wg.Wait()
	c.filterDeleted()
	return c
}

func (c *Catalog) filterDeleted() {
	c.Sessions = session.VisibleRecords(c.Sessions, func(id string) bool {
		inv := c.Inventory
		if inv == nil {
			return false
		}
		if _, ok := inv.LiveSessions[id]; ok || inv.HasUnverifiedTag(id) {
			return true
		}
		for _, p := range inv.Panes {
			if !p.Dead && (p.SessionID == id || p.Tag == id) {
				return true
			}
		}
		return false
	})
}

// CatalogRows takes a private copy for sorting and editing. A queued update
// without a fresh index may predate a local metadata write; rejoin only those
// local records, never a peer with the same native ID or a routed pane.
func CatalogRows(rows []session.Session, metadataApplied bool) []session.Session {
	rows = slices.Clone(rows)
	if !metadataApplied {
		session.ApplyMetadata(rows)
	}
	return rows
}

// RefreshCatalog reuses a private copy of indexed rows. A pane or viewer from
// the previous observation cannot survive a failed or empty inventory read.
func RefreshCatalog(rows []session.Session) Catalog {
	return RefreshCatalogWithMux(config.Config{}, nil, rows)
}

// RefreshCatalogWithMux overlaps a fresh mux inventory with managed supervisor
// updates using a single shared broker census for this observation.
func RefreshCatalogWithMux(cfg config.Config, m mux.Multiplexer, rows []session.Session) Catalog {
	rows = slices.DeleteFunc(rows, func(s session.Session) bool { return s.NonAgent || s.LivePane != "" })
	for i := range rows {
		if rows[i].Host == "" {
			rows[i].ObservedOnly = false // rediscover from the next local inventory
		}
	}
	c := Catalog{cfg: cfg}
	census := sync.OnceValue(broker.Census)
	var wg sync.WaitGroup
	if inspector, ok := m.(mux.Inspector); ok && m.Active() {
		runs := func() []broker.Info { return filterIdentified(census()) }
		wg.Go(func() {
			inv, err := mux.InventoryWith(inspector, cfg, runs)
			if err == nil {
				inv.IdentifyExternalPanes(cfg)
			}
			c.Inventory, c.InventoryErr = &inv, err
		})
	}
	rows = session.RefreshManagedWith(rows, census)
	session.ApplyMetadata(rows)
	wg.Wait()
	c.Sessions = rows
	c.filterDeleted()
	return c
}

func (c *Catalog) Discover(ctx context.Context, cfg config.Config, m mux.Multiplexer) {
	c.discover(ctx, cfg, m, muxOMPSavedSession)
}

func (c *Catalog) discover(ctx context.Context, cfg config.Config, m mux.Multiplexer, probe ompViewProbe) {
	c.cfg = cfg
	if c.Inventory == nil && c.InventoryErr == nil {
		if inspector, ok := m.(mux.Inspector); ok && m.Active() {
			snapshot, e := mux.InventoryWith(inspector, cfg, nil)
			if e == nil {
				snapshot.IdentifyExternalPanes(cfg)
			}
			c.Inventory, c.InventoryErr = &snapshot, e
		}
	} else if c.Inventory != nil && c.InventoryErr == nil {
		c.Inventory.IdentifyExternalPanes(cfg)
	}
	indexed := c.Sessions
	c.Sessions, c.Locators, c.Inventory, c.InventoryErr = DiscoverForView(ctx, m, mux.BackendName(m, cfg), indexed, cfg.HarnessNames(), c.Inventory, c.InventoryErr)
	c.OMPViews = nil
	if c.InventoryErr == nil {
		c.OMPViews = ompViews(ctx, m, c.Inventory, indexed, "", probe)
	}
}

// MergeHosts replaces only peer rows. Never repeat a mux, screen, supervisor
// or journal probe for a late peer response, or roll back newer local rows.
func (c *Catalog) MergeHosts(incoming []session.Session, names map[string]bool) {
	rows := make([]session.Session, 0, len(c.Sessions))
	for _, s := range c.Sessions {
		if s.Host == "" && !s.NonAgent {
			rows = append(rows, s)
		}
	}
	for _, s := range incoming {
		if s.Host != "" {
			rows = append(rows, s)
		}
	}
	c.Sessions = rows
	if c.Inventory != nil && c.InventoryErr == nil {
		c.Sessions, c.Locators, c.Inventory = adopt.ReconcileHostRows(rows, names, *c.Inventory)
	}
}

// CatalogTargets separates the representative pane from all verified viewers.
// Keys never includes a remembered placement or a journal-only association.
type CatalogTargets struct {
	Native    map[string]mux.Pane
	Keys      map[string][]string
	Preferred map[string]string // live preferred key, independent of Location filters
	NonAgent  map[string]mux.Pane
	PreSave   map[string]string // native handle -> confirmed Pi or OMP UUID
	RexBadges map[string]string // duplicate live paths only, keyed by exact Target
}

// Number equal Rex paths in native key order, independent of the selected
// viewer, filters and sidebar sort. These are display hints, not window IDs.
func rexTargetBadges(inv *mux.Inventory) map[string]string {
	backend, _, _ := strings.Cut(inv.Scope, ":")
	if backend != "rex" && backend != "composite" {
		return nil
	}
	paths := make(map[string][]string)
	for key, rec := range inv.Windows {
		if rec.IsTarget() && locationViewMux(backend, rec.Instance, nil) == "rex" {
			path := rec.DisplayPath()
			paths[path] = append(paths[path], key)
		}
	}
	var badges map[string]string
	for _, keys := range paths {
		if len(keys) < 2 {
			continue
		}
		if badges == nil {
			badges = make(map[string]string)
		}
		slices.Sort(keys)
		for i, key := range keys {
			badges[key] = "#" + strconv.Itoa(i+1)
		}
	}
	return badges
}

func (t CatalogTargets) displayPath(loc mux.Location, key string) string {
	path := loc.DisplayPath()
	if badge := t.RexBadges[key]; badge != "" {
		path += " " + badge
	}
	return path
}

// A Location filter may select another viewer without changing the origin
// representative or its native inventory.
func (t CatalogTargets) atLocation(viewers []mux.Pane, key string) map[string]mux.Pane {
	panes := t.Native
	var cloned bool
	for _, p := range viewers {
		if p.Location.Key() == key && slices.Contains(t.Keys[p.SessionID], key) {
			if !cloned {
				panes = maps.Clone(panes)
				cloned = true
			}
			panes[p.SessionID] = p
		}
	}
	return panes
}

func (t CatalogTargets) OtherLocations(inv *mux.Inventory) map[string][]mux.Location {
	var other map[string][]mux.Location
	for id, keys := range t.Keys {
		for _, key := range keys {
			if rec, ok := inv.Windows[key]; ok && key != t.Native[id].Location.Key() {
				if other == nil {
					other = make(map[string][]mux.Location)
				}
				other[id] = append(other[id], rec.Location)
			}
		}
	}
	return other
}

func (c Catalog) Targets(names map[string]bool, includePanes bool) (CatalogTargets, []session.Session) {
	var targets CatalogTargets
	if c.Inventory == nil || c.InventoryErr != nil {
		return targets, nil
	}
	targets.Native = c.Inventory.LiveSessions
	targets.Keys = adopt.LiveTargetKeys(c.Inventory)
	targets.RexBadges = rexTargetBadges(c.Inventory)
	var runs map[string]*broker.Info
	for i := range c.Sessions {
		s := &c.Sessions[i]
		if s.Host == "" && s.Managed && !s.ObservedOnly && s.ManagedRun != nil && s.ManagedRun.ID == s.ID && len(targets.Keys[s.ID]) != 0 {
			if runs == nil {
				runs = make(map[string]*broker.Info)
			}
			runs[s.ID] = s.ManagedRun
		}
	}
	if preferred := c.Inventory.PreferredViewers(runs); len(preferred) != 0 {
		targets.Preferred = make(map[string]string, len(preferred))
		cloned := false
		for id, pane := range preferred {
			targets.Preferred[id] = pane.Location.Key()
			if targets.Native[id] == pane {
				continue
			}
			if !cloned {
				targets.Native = make(map[string]mux.Pane, len(c.Inventory.LiveSessions))
				maps.Copy(targets.Native, c.Inventory.LiveSessions)
				cloned = true
			}
			targets.Native[id] = pane
		}
	}
	// Only a current extension route can replace a native reference before first save.
	harnesses := c.cfg.Harnesses
	if harnesses == nil {
		harnesses = c.Inventory.Harnesses()
	}
	for key, pane := range targets.Native {
		if !adopt.IsNativeID(key) || !pane.SessionVerified || pane.Managed || !pane.Location.IsTarget() ||
			(!mux.IsOMPPane(pane) && !mux.IsPiPaneForConfig(pane, names, harnesses)) || !verifiedRoutedSession(pane, pane.SessionID) {
			continue
		}
		if targets.PreSave == nil {
			targets.PreSave = make(map[string]string)
		}
		targets.PreSave[key] = pane.SessionID
		targets.Keys[key] = []string{pane.Location.Key()}
	}
	if len(c.OMPViews) > 0 {
		targets.Native = maps.Clone(targets.Native)
		for id, obs := range c.OMPViews {
			pane, ok := targets.Native[obs.NativeID]
			if !ok {
				continue
			}
			delete(targets.Native, obs.NativeID)
			pane.AgentStatus = obs.Activity()
			targets.Native[id] = pane
		}
	}
	var panes []session.Session
	if includePanes {
		panes, targets.NonAgent = adopt.NonAgentPanes(c.Inventory, c.Sessions, names)
	}
	return targets, panes
}

// NonAgentTarget reports whether a concrete Target contains only live shells
// or tools. An empty Target or a missing inventory is not focus evidence.
func (c Catalog) NonAgentTarget(dst mux.Location) bool {
	if c.Inventory == nil || c.InventoryErr != nil || !dst.IsTarget() {
		return false
	}
	found := false
	for _, pane := range c.Inventory.Panes {
		if pane.Location.Key() != dst.Key() {
			continue
		}
		if pane.Dead || pane.Agent != "" || pane.SessionID != "" {
			return false
		}
		found = true
	}
	return found
}

// Locations uses history alone when the current mux observation failed.
func (c Catalog) Locations() (map[string]mux.LocationRecord, error) {
	if c.Inventory == nil {
		return nil, c.InventoryErr
	}
	if c.Inventory.Scope == "" {
		if c.InventoryErr != nil {
			return nil, c.InventoryErr
		}
		return c.Inventory.Windows, nil
	}
	if c.InventoryErr != nil {
		return mux.EditLocationHistory(c.Inventory.Scope, nil)
	}
	return mux.RememberLocations(*c.Inventory)
}

type CatalogProjection struct {
	Catalog
	Targets   CatalogTargets
	NonAgents []session.Session
	runtimes  map[string]state.Runtime
}

// Project resolves owner state once for the full batch. Persistable occupancy
// is derived from native rows before applying read-only display aliases.
func (c Catalog) Project(names map[string]bool, remote map[string]state.Runtime, includePanes bool) CatalogProjection {
	if c.InventoryErr != nil {
		c.Locators, c.OMPViews = nil, nil
	}
	var owners map[string]int
	if c.Inventory != nil && c.InventoryErr == nil {
		owners = make(map[string]int, len(c.Inventory.LiveSessions))
		for key, pane := range c.Inventory.LiveSessions {
			if !pane.Managed && pane.PID > 0 {
				owners[key] = pane.PID
			}
		}
	}
	rt := state.ComputeWithConfig(c.cfg, c.Sessions, c.Locators, owners)
	for key, r := range remote {
		if strings.Contains(key, "/") {
			rt[key] = r
		}
	}
	if c.Inventory != nil && c.InventoryErr == nil {
		recordLivePaneOccupancy(c.Inventory, c.Sessions, rt)
	}
	targets, panes := c.Targets(names, includePanes)
	if len(c.OMPViews) != 0 {
		hidden := make(map[string]bool, len(c.OMPViews))
		for id, obs := range c.OMPViews {
			if pane, ok := targets.Native[id]; ok {
				r := obs.Runtime(rt[id].DirExists)
				r.SignalAt = pane.StatusAt
				rt[id] = r
				hidden[obs.NativeID] = true
			}
		}
		// The observation can be projected again when a peer reports. Never
		// compact its backing slice or discard its native row in place.
		visible := make([]session.Session, 0, len(c.Sessions))
		for _, s := range c.Sessions {
			if !hidden[session.Key(s)] {
				if s.Host == "" && !s.Managed {
					_, projected := targets.Native[s.ID]
					s.ObservedOnly = projected && c.OMPViews[s.ID].NativeID != ""
				}
				visible = append(visible, s)
			}
		}
		c.Sessions = visible
	}
	for _, s := range c.Sessions {
		key := session.Key(s)
		if s.Host == "" && s.Managed && s.ObservedOnly {
			// A live child without an identity has no attributable turn signals.
			rt[key] = state.Runtime{State: state.Live, ManagedRunID: s.ManagedRunID, DirExists: rt[key].DirExists}
			continue
		}
		if pane, ok := targets.Native[key]; ok && !pane.Managed && c.OMPViews[key].NativeID == "" {
			r := rt[key]
			if s.LivePane != "" && s.Host == "" {
				r.State, r.DirExists = state.Live, s.Dir == "" || r.DirExists
			}
			rt[key] = paneRuntime(s, r, pane)
		}
	}
	return CatalogProjection{Catalog: c, Targets: targets, NonAgents: panes, runtimes: rt}
}

// A viewer is not the child's activity. For native panes a newer owner or
// harness signal beats stale mux status, and generic idle is not a turn end.
func paneRuntime(s session.Session, r state.Runtime, p mux.Pane) state.Runtime {
	if s.Host == "" && !r.PendingPermission {
		newer := !p.StatusAt.IsZero() && (r.SignalAt.After(p.StatusAt) || r.OwnerStartedAt.After(p.StatusAt))
		genericIdle := p.AgentStatus == "idle" && p.StatusAt.IsZero() && p.CompletedTurns == 0
		keepActivity := genericIdle && (r.Activity == state.Working || r.Done || r.Failed)
		keepStop := p.AgentStatus == "idle" && !r.StoppedAt.IsZero() && (p.StatusAt.IsZero() || p.CompletedTurns == 0)
		if r.State == state.Live && (newer || keepActivity || keepStop) {
			p.AgentStatus = ""
		}
		switch p.AgentStatus {
		case "working", "blocked", "idle", "done", "failed", "error":
			if !p.StatusAt.IsZero() {
				r.SignalAt = p.StatusAt
			}
			r.State, r.Activity, r.Waiting = state.Live, state.Idle, ""
			r.Done, r.Failed = p.AgentStatus == "done", p.AgentStatus == "failed" || p.AgentStatus == "error"
			r.StoppedAt, r.TerminalAt = time.Time{}, time.Time{}
			if p.AgentStatus == "blocked" || p.AgentStatus == "idle" && p.CompletedTurns > 0 {
				r.StoppedAt = p.StatusAt
			}
			if r.Done || r.Failed {
				r.TerminalAt = p.StatusAt
			}
			if p.AgentStatus == "working" {
				r.Activity = state.Working
			}
			if p.AgentStatus == "blocked" {
				r.Waiting = "input"
			}
		}
	}
	current := func(at time.Time) bool {
		return !at.Before(r.OwnerStartedAt) && !at.Before(r.SignalAt) && !at.Before(r.StoppedAt) && !at.Before(r.TerminalAt)
	}
	if at := p.ScreenWorkingAt; (s.Harness == "pi" || s.Harness == "codex") && !at.IsZero() && current(at) && !at.Before(s.TurnAt) && !at.Before(p.StatusAt) && r.Waiting != "input" && r.Waiting != "auth" && r.Waiting != "done" {
		r.State, r.Activity, r.Done, r.Failed = state.Live, state.Working, false, false
		r.TerminalAt, r.StoppedAt = time.Time{}, time.Time{}
	}
	if p.ScreenInput && s.Harness == "codex" && (p.ScreenAt.IsZero() || current(p.ScreenAt)) {
		if r.Waiting != "input" {
			r.StoppedAt = time.Time{}
		}
		r.State, r.Activity, r.Waiting = state.Live, state.Idle, "input"
		r.Done, r.Failed, r.TerminalAt = false, false, time.Time{}
	}
	return r
}

func (c *CatalogProjection) backend() string {
	if c.Inventory == nil {
		return ""
	}
	backend, _, _ := strings.Cut(c.Inventory.Scope, ":")
	return backend
}

// rowMeta is the read-only picker projection. Only Rows records a first
// observation for clockless rows; queries must not create that state.
func (c *CatalogProjection) rowMeta(s *session.Session, key, backend string) view.RowMeta {
	r, known := c.runtimes[key]
	pane := c.Targets.Native[key]
	m := view.RowMeta{Runtime: r, Locator: c.Locators[key], DirGone: known && s.Dir != "" && !r.DirExists, Archived: s.Archived}
	if c.OMPViews[key].NativeID != "" || pane.Managed {
		m.Locator = pane.Locator
	}
	if s.Host != "" && s.PeerTarget != nil && !pane.Location.IsTarget() {
		m.LocationKey, m.LocationPath, m.Mux = s.PeerTarget.Key, s.PeerTarget.Path, s.PeerTarget.Mux
		m.Locator = m.LocationPath
	}
	if pane.Location.IsTarget() {
		m.LocationKey = pane.Location.Key()
		m.LocationPath = c.Targets.displayPath(pane.Location, m.LocationKey)
		m.Mux = locationViewMux(backend, pane.Location.Instance, nil)
	}
	if s.Harness == "pi" && !pane.Managed {
		m.ScreenContext = pane.ScreenContext
	}
	m.Detached = s.Host == "" && r.State == state.Live && m.Locator == ""
	m.Lifecycle, m.DisplayPhase = state.Lifecycle(r), state.DisplayPhase(r)
	return m
}

// Rows retains native handles and the full indexed Session (including file,
// model and managed generation) for in-process clients, not the HTTP DTO.
func (c CatalogProjection) Rows() ([]session.Session, map[string]view.RowMeta) {
	rows := make(map[string]view.RowMeta, len(c.Sessions)+len(c.NonAgents))
	backend := c.backend()
	for i := range c.Sessions {
		s := &c.Sessions[i]
		key := session.Key(*s)
		m := c.rowMeta(s, key, backend)
		if s.Last.IsZero() && view.ActivityTime(*s, m).IsZero() {
			m.SeenAt = s.LastOpened
			if m.SeenAt.IsZero() {
				m.SeenAt = meta.FirstSeenAt(key)
			}
		}
		rows[key] = m
	}
	for _, s := range c.NonAgents {
		pane := c.Targets.NonAgent[s.ID]
		key := pane.Location.Key()
		rows[s.ID] = view.RowMeta{
			Runtime: state.Runtime{State: state.Live, DirExists: true}, NonAgent: true,
			Locator: pane.Locator, LocationKey: key, LocationPath: c.Targets.displayPath(pane.Location, key),
			Mux: cmp.Or(s.Mux, locationViewMux(backend, pane.Location.Instance, nil)),
		}
	}
	return append(slices.Clip(c.Sessions), c.NonAgents...), rows
}
