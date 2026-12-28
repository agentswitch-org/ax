// Package pickerview implements typed, read-only programmable AXQL picker view
// presets, pure in-memory live-identity snapshots, and reusable compiled query
// plans for both the Location tree and the Sessions/Locations/Hosts/Panes
// tables and named complete SELECT views.
package pickerview

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/config"
)

// Re-exported target entity names for picker surfaces.
const (
	TargetSessions  = config.PickerTargetSessions
	TargetLocations = config.PickerTargetLocations
	TargetHosts     = config.PickerTargetHosts
	TargetPanes     = config.PickerTargetPanes
)

// Re-exported stable builtin preset IDs (including legitimate native special cases).
const (
	StateTopLevel     = config.PickerStateTopLevel
	StateLiveTopLevel = config.PickerStateLiveTopLevel
	StateNeedsYou     = config.PickerStateNeedsYou
	StateWorking      = config.PickerStateWorking
	StateIdle         = config.PickerStateIdle
	StateAll          = config.PickerStateAll
	StateLive         = config.PickerStateLive
	StateSubagents    = config.PickerStateSubagents
	StateArchived     = config.PickerStateArchived

	LocStateAll          = config.PickerLocStateAll
	LocStateLive         = config.PickerLocStateLive
	LocStateWithSessions = config.PickerLocStateWithSessions
	LocStateShellOnly    = config.PickerLocStateShellOnly

	HostStateAll        = config.PickerHostStateAll
	HostStateOnline     = config.PickerHostStateOnline
	HostStateConfigured = config.PickerHostStateConfigured

	GroupNone       = config.PickerGroupNone
	GroupDir        = config.PickerGroupDir
	GroupHost       = config.PickerGroupHost
	GroupHarness    = config.PickerGroupHarness
	GroupLocation   = config.PickerGroupLocation
	GroupMux        = config.PickerGroupMux
	GroupModel      = config.PickerGroupModel
	GroupRun        = config.PickerGroupRun
	GroupState      = config.PickerGroupState
	GroupStatus     = config.PickerGroupStatus
	GroupLifecycle  = config.PickerGroupLifecycle
	GroupActivity   = config.PickerGroupActivity
	GroupEffort     = config.PickerGroupEffort
	GroupYolo       = config.PickerGroupYolo
	GroupArchived   = config.PickerGroupArchived
	GroupProject    = config.PickerGroupProject
	GroupKind       = config.PickerGroupKind
	GroupLive       = config.PickerGroupLive
	GroupConfigured = config.PickerGroupConfigured

	PanesOn     = config.PickerPanesOn
	PanesOff    = config.PickerPanesOff
	PanesTools  = config.PickerPanesTools
	PanesShells = config.PickerPanesShells

	ViewSessionsLive     = config.PickerViewSessionsLive
	ViewSessionsNeedsYou = config.PickerViewSessionsNeedsYou
	ViewLocationsLive    = config.PickerViewLocationsLive
	ViewHostsOverview    = config.PickerViewHostsOverview
)

var (
	// ErrInvalidPreset indicates an unknown, disabled, or malformed preset or plan specification.
	ErrInvalidPreset = errors.New("invalid picker preset")

	// ErrInvalidScope indicates an invalid or conflicting host/mux/local-only scope.
	ErrInvalidScope = errors.New("invalid picker scope")

	// ErrTranscriptDisallowed indicates a transcript-backed query (messages or
	// session_activity) cannot run on in-memory LiveSnapshot or auto-refresh;
	// route interactive transcript views through normal Service.AXQL.
	ErrTranscriptDisallowed = errors.New("transcript queries are disallowed during auto-refresh or on in-memory picker snapshots")

	// ErrLimitExceeded indicates a query or preset result exceeded configured AXQL bounds.
	ErrLimitExceeded = errors.New("picker view query exceeded AXQL result limit")
)

// PlanKind distinguishes composed entity preset plans from named SELECT view plans.
type PlanKind string

const (
	PlanComposed   PlanKind = "composed"
	PlanSelectView PlanKind = "select_view"
)

// FilterPreset is one resolved, enabled boolean filter preset.
type FilterPreset struct {
	ID       string
	Label    string
	Target   string
	Set      string // non-empty: OR with active filters sharing the same Set
	Where    string
	NativeID string
	Builtin  bool
	Default  bool
}

// StatePreset is one resolved, enabled state preset.
type StatePreset struct {
	ID                    string
	Label                 string
	Target                string
	Where                 string
	NativeID              string
	IncludePanes          bool
	TracksHiddenSubagents bool
	Builtin               bool
	Default               bool
}

// GroupPreset is one resolved, enabled per-row scalar grouping preset.
// By holds 0 (for "none") or 1..8 ordered AXQL scalar projection expressions
// and never collapses detail rows via GROUP BY.
type GroupPreset struct {
	ID       string
	Label    string
	Target   string
	By       []string
	NativeID string
	Builtin  bool
	Default  bool
}

// PanesPreset is one resolved, enabled preset for picker-local non-agent panes.
type PanesPreset struct {
	ID       string
	Label    string
	Where    string
	Disabled bool
	Builtin  bool
	Default  bool
}

// ViewPreset is one resolved, enabled named complete read-only SELECT view.
// Views with RequiresTranscript == true must not auto-refresh on LiveSnapshot
// and should be run interactively through normal Service.AXQL paths.
type ViewPreset struct {
	ID                 string
	Label              string
	Query              string
	Entity             string
	Aggregated         bool
	RequiresTranscript bool
	UsesClock          bool
	Columns            []axql.Column
	Builtin            bool
	Default            bool
}

// Registry holds all resolved, validated, ordered picker view presets and
// effective AXQL bounds for one loaded configuration.
type Registry struct {
	limits        axql.Limits
	maxResultRows int

	filters map[string][]FilterPreset
	states  map[string][]StatePreset
	groups  map[string][]GroupPreset
	panes   []PanesPreset
	views   []ViewPreset

	filterByID map[string]map[string]FilterPreset
	stateByID  map[string]map[string]StatePreset
	groupByID  map[string]map[string]GroupPreset
	panesByID  map[string]PanesPreset
	viewByID   map[string]ViewPreset

	defaultState   map[string]string
	defaultGroup   map[string]string
	defaultFilters map[string][]string
	defaultPanes   string
	defaultView    string
}

// PlanSpec describes active picker controls to compile into ONE reusable
// read-only AXQL query plan for LiveSnapshot.Eval.
type PlanSpec struct {
	// Target is "sessions" (default), "locations", "hosts", or "panes".
	// Derived from the SELECT statement when ViewID is set.
	Target string

	// StateID selects an enabled state preset for Target.
	StateID string

	// FilterIDs selects zero or more enabled filter preset IDs for Target.
	// Active filters sharing the same non-empty Set OR together; distinct sets
	// and filters with empty Set AND together and AND with StateID.
	FilterIDs []string

	// ExtraWhere adds validated AXQL boolean predicate groups ANDed with active presets.
	ExtraWhere []axql.PredicateGroup

	// GroupID selects an enabled group preset for Target (empty or "none" = ungrouped).
	GroupID string

	// GroupExprs appends additional ordered AXQL scalar grouping expressions.
	GroupExprs []string

	// PanesID selects an enabled panes preset when Target == "panes".
	PanesID string

	// ViewID selects an enabled named complete read-only SELECT view.
	// Transcript-backed views (ViewPreset.RequiresTranscript) fail explicitly
	// with ErrTranscriptDisallowed and should be run via normal Service.AXQL.
	ViewID string

	// LocationKeys optionally restricts sessions/panes results to rows attached
	// to any of the given concrete or parent Location keys (raw mux.Location.Key
	// or opaque loc:<hex>), using many:many session_locations membership.
	LocationKeys []string

	// ExtraSessionKeys optionally unions remembered closed-location session
	// picker keys into LocationKeys membership.
	ExtraSessionKeys []string
}

// CompiledPlan is a reusable, immutable, concurrency-safe compiled AXQL plan
// for one picker surface. Compile once when controls change and run repeatedly
// against LiveSnapshots with zero extra parsing or service calls.
type CompiledPlan struct {
	Target           string
	Kind             PlanKind
	Query            *axql.Query
	Disabled         bool
	Aggregated       bool
	UsesClock        bool
	BaseColumnCount  int
	GroupDimensions  int
	GroupExprs       []string
	StatePreset      *StatePreset
	GroupPreset      *GroupPreset
	PanesPreset      *PanesPreset
	ViewPreset       *ViewPreset
	ActiveFilters    []FilterPreset
	LocationKeys     []string
	ExtraSessionKeys []string
	MaxResultRows    int
}

// IncludesPanes reports whether non-agent panes should be displayed alongside
// sessions under this plan.
func (p *CompiledPlan) IncludesPanes() bool {
	if p == nil || p.Disabled || p.Kind != PlanComposed || p.Target != TargetSessions {
		return false
	}
	if p.StatePreset == nil {
		return true
	}
	return p.StatePreset.IncludePanes
}

// Compile validates cfg.Picker against cfg.AXQL bounds and resolves all
// ordered built-in and user-defined presets into an immutable Registry.
func Compile(cfg config.Config) (*Registry, error) {
	pc := clonePickerConfig(cfg.Picker)
	if err := pc.Validate(cfg.AXQL); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidPreset, err)
	}

	limits := axql.DefaultLimits()
	maxRows := cfg.AXQL.EffectiveMaxResultRows()
	limits.MaxLimit = maxRows

	reg := &Registry{
		limits:         limits,
		maxResultRows:  maxRows,
		filters:        map[string][]FilterPreset{},
		states:         map[string][]StatePreset{},
		groups:         map[string][]GroupPreset{},
		filterByID:     map[string]map[string]FilterPreset{},
		stateByID:      map[string]map[string]StatePreset{},
		groupByID:      map[string]map[string]GroupPreset{},
		panesByID:      map[string]PanesPreset{},
		viewByID:       map[string]ViewPreset{},
		defaultState:   map[string]string{},
		defaultGroup:   map[string]string{},
		defaultFilters: map[string][]string{},
	}

	reg.initStates(pc, cfg.DefaultLocation)
	reg.initFilters(pc)
	reg.initGroups(pc)
	reg.initPanes(pc)
	if err := reg.initViews(pc); err != nil {
		return nil, err
	}
	return reg, nil
}

func clonePickerConfig(in config.PickerConfig) config.PickerConfig {
	out := in
	out.DefaultFilters = slices.Clone(in.DefaultFilters)
	out.Filters = slices.Clone(in.Filters)
	out.States = slices.Clone(in.States)
	out.Groups = make([]config.PickerGroupPreset, len(in.Groups))
	for i, g := range in.Groups {
		g.By = slices.Clone(g.By)
		out.Groups[i] = g
	}
	out.Panes = slices.Clone(in.Panes)
	out.Views = slices.Clone(in.Views)
	return out
}

func (r *Registry) initStates(pc config.PickerConfig, defaultLocation string) {
	byTarget := map[string][]StatePreset{}
	for _, b := range config.BuiltinPickerStates() {
		byTarget[b.Target] = append(byTarget[b.Target], StatePreset{
			ID:                    b.ID,
			Label:                 b.Label,
			Target:                b.Target,
			Where:                 b.Where,
			NativeID:              b.NativeID,
			IncludePanes:          b.IncludePanes != nil && *b.IncludePanes,
			TracksHiddenSubagents: b.NativeID == StateTopLevel || b.NativeID == StateLiveTopLevel,
			Builtin:               true,
		})
	}

	disabled := map[string]bool{}
	flagDefault := map[string]string{}
	for _, u := range pc.States {
		key := u.Target + "\x00" + u.ID
		list := byTarget[u.Target]
		idx := slices.IndexFunc(list, func(x StatePreset) bool { return x.ID == u.ID })
		if !u.IsEnabled() {
			disabled[key] = true
			continue
		}
		if idx >= 0 {
			cur := list[idx]
			if u.Label != "" {
				cur.Label = u.Label
			}
			if u.Where != "" {
				cur.Where = u.Where
				cur.NativeID = ""
				cur.TracksHiddenSubagents = false
			}
			if u.IncludePanes != nil {
				cur.IncludePanes = *u.IncludePanes
			}
			cur.Default = u.Default
			list[idx] = cur
		} else {
			label := u.Label
			if label == "" {
				label = u.ID
			}
			list = append(list, StatePreset{
				ID:           u.ID,
				Label:        label,
				Target:       u.Target,
				Where:        u.Where,
				IncludePanes: u.Target == TargetSessions && (u.IncludePanes == nil || *u.IncludePanes),
				Default:      u.Default,
			})
		}
		byTarget[u.Target] = list
		if u.Default {
			flagDefault[u.Target] = u.ID
		}
	}

	topDefaults := map[string]string{
		TargetSessions:  pc.DefaultState,
		TargetLocations: pc.DefaultLocationState,
	}
	fallbackDefaults := map[string]string{
		TargetSessions:  StateTopLevel,
		TargetLocations: LocStateLive,
		TargetHosts:     HostStateAll,
	}
	if strings.EqualFold(strings.TrimSpace(defaultLocation), "all") {
		fallbackDefaults[TargetLocations] = LocStateAll
	}

	for _, target := range []string{TargetSessions, TargetLocations, TargetHosts} {
		var enabled []StatePreset
		for _, sp := range byTarget[target] {
			if !disabled[target+"\x00"+sp.ID] {
				enabled = append(enabled, sp)
			}
		}

		defID := topDefaults[target]
		if defID == "" {
			defID = flagDefault[target]
		}
		if defID == "" {
			if fb := fallbackDefaults[target]; slices.ContainsFunc(enabled, func(s StatePreset) bool { return s.ID == fb }) {
				defID = fb
			} else if len(enabled) > 0 {
				defID = enabled[0].ID
			}
		}
		r.defaultState[target] = defID

		idxMap := make(map[string]StatePreset, len(enabled))
		for i := range enabled {
			enabled[i].Default = enabled[i].ID == defID
			idxMap[enabled[i].ID] = enabled[i]
		}
		r.states[target] = enabled
		r.stateByID[target] = idxMap
	}
}

func (r *Registry) initFilters(pc config.PickerConfig) {
	byTarget := map[string][]FilterPreset{}
	for _, b := range config.BuiltinPickerFilters() {
		byTarget[b.Target] = append(byTarget[b.Target], FilterPreset{
			ID:       b.ID,
			Label:    b.Label,
			Target:   b.Target,
			Set:      b.Set,
			Where:    b.Where,
			NativeID: b.NativeID,
			Builtin:  true,
		})
	}

	disabled := map[string]bool{}
	flagDefaults := map[string][]string{}
	for _, u := range pc.Filters {
		key := u.Target + "\x00" + u.ID
		list := byTarget[u.Target]
		idx := slices.IndexFunc(list, func(x FilterPreset) bool { return x.ID == u.ID })
		if !u.IsEnabled() {
			disabled[key] = true
			continue
		}
		if idx >= 0 {
			cur := list[idx]
			if u.Label != "" {
				cur.Label = u.Label
			}
			if u.Set != "" {
				cur.Set = u.Set
			}
			if u.Where != "" {
				cur.Where = u.Where
				cur.NativeID = ""
			}
			cur.Default = u.Default
			list[idx] = cur
		} else {
			label := u.Label
			if label == "" {
				label = u.ID
			}
			list = append(list, FilterPreset{
				ID:      u.ID,
				Label:   label,
				Target:  u.Target,
				Set:     u.Set,
				Where:   u.Where,
				Default: u.Default,
			})
		}
		byTarget[u.Target] = list
		if u.Default {
			flagDefaults[u.Target] = append(flagDefaults[u.Target], u.ID)
		}
	}

	topDefaults := map[string][]string{
		TargetSessions: pc.DefaultFilters,
	}

	for _, target := range []string{TargetSessions, TargetLocations, TargetHosts, TargetPanes} {
		var enabled []FilterPreset
		for _, fp := range byTarget[target] {
			if !disabled[target+"\x00"+fp.ID] {
				enabled = append(enabled, fp)
			}
		}

		var defs []string
		seenDef := map[string]bool{}
		for _, id := range append(slices.Clone(topDefaults[target]), flagDefaults[target]...) {
			if !seenDef[id] {
				seenDef[id] = true
				defs = append(defs, id)
			}
		}
		r.defaultFilters[target] = defs

		idxMap := make(map[string]FilterPreset, len(enabled))
		for i := range enabled {
			enabled[i].Default = seenDef[enabled[i].ID]
			idxMap[enabled[i].ID] = enabled[i]
		}
		r.filters[target] = enabled
		r.filterByID[target] = idxMap
	}
}

func (r *Registry) initGroups(pc config.PickerConfig) {
	byTarget := map[string][]GroupPreset{}
	for _, b := range config.BuiltinPickerGroups() {
		byTarget[b.Target] = append(byTarget[b.Target], GroupPreset{
			ID:       b.ID,
			Label:    b.Label,
			Target:   b.Target,
			By:       slices.Clone(b.By),
			NativeID: b.NativeID,
			Builtin:  true,
		})
	}

	disabled := map[string]bool{}
	flagDefault := map[string]string{}
	for _, u := range pc.Groups {
		key := u.Target + "\x00" + u.ID
		list := byTarget[u.Target]
		idx := slices.IndexFunc(list, func(x GroupPreset) bool { return x.ID == u.ID })
		if !u.IsEnabled() {
			disabled[key] = true
			continue
		}
		if idx >= 0 {
			cur := list[idx]
			if u.Label != "" {
				cur.Label = u.Label
			}
			if len(u.By) > 0 {
				cur.By = slices.Clone(u.By)
				cur.NativeID = ""
			}
			cur.Default = u.Default
			list[idx] = cur
		} else {
			label := u.Label
			if label == "" {
				label = u.ID
			}
			list = append(list, GroupPreset{
				ID:      u.ID,
				Label:   label,
				Target:  u.Target,
				By:      slices.Clone(u.By),
				Default: u.Default,
			})
		}
		byTarget[u.Target] = list
		if u.Default {
			flagDefault[u.Target] = u.ID
		}
	}

	topDefaults := map[string]string{
		TargetSessions:  pc.DefaultGroup,
		TargetLocations: pc.DefaultLocationGroup,
	}
	fallbackDefaults := map[string]string{
		TargetSessions:  GroupDir,
		TargetLocations: GroupNone,
		TargetHosts:     GroupNone,
		TargetPanes:     GroupNone,
	}

	for _, target := range []string{TargetSessions, TargetLocations, TargetHosts, TargetPanes} {
		var enabled []GroupPreset
		for _, gp := range byTarget[target] {
			if !disabled[target+"\x00"+gp.ID] {
				enabled = append(enabled, gp)
			}
		}

		defID := topDefaults[target]
		if defID == "" {
			defID = flagDefault[target]
		}
		if defID == "" {
			if fb := fallbackDefaults[target]; slices.ContainsFunc(enabled, func(g GroupPreset) bool { return g.ID == fb }) {
				defID = fb
			} else if len(enabled) > 0 {
				defID = enabled[0].ID
			}
		}
		r.defaultGroup[target] = defID

		idxMap := make(map[string]GroupPreset, len(enabled))
		for i := range enabled {
			enabled[i].Default = enabled[i].ID == defID
			idxMap[enabled[i].ID] = enabled[i]
		}
		r.groups[target] = enabled
		r.groupByID[target] = idxMap
	}
}

func (r *Registry) initPanes(pc config.PickerConfig) {
	list := make([]PanesPreset, 0, len(config.BuiltinPickerPanes())+len(pc.Panes))
	for _, b := range config.BuiltinPickerPanes() {
		list = append(list, PanesPreset{
			ID:       b.ID,
			Label:    b.Label,
			Where:    b.Where,
			Disabled: b.Disabled,
			Builtin:  true,
		})
	}

	disabled := map[string]bool{}
	flagDefault := ""
	for _, u := range pc.Panes {
		idx := slices.IndexFunc(list, func(x PanesPreset) bool { return x.ID == u.ID })
		if !u.IsEnabled() {
			disabled[u.ID] = true
			continue
		}
		if idx >= 0 {
			cur := list[idx]
			if u.Label != "" {
				cur.Label = u.Label
			}
			if u.Where != "" {
				cur.Where = u.Where
			}
			cur.Default = u.Default
			list[idx] = cur
		} else {
			label := u.Label
			if label == "" {
				label = u.ID
			}
			list = append(list, PanesPreset{
				ID:      u.ID,
				Label:   label,
				Where:   u.Where,
				Default: u.Default,
			})
		}
		if u.Default {
			flagDefault = u.ID
		}
	}

	var enabled []PanesPreset
	for _, pn := range list {
		if !disabled[pn.ID] {
			enabled = append(enabled, pn)
		}
	}

	defID := pc.DefaultPanes
	if defID == "" {
		defID = flagDefault
	}
	if defID == "" {
		if slices.ContainsFunc(enabled, func(p PanesPreset) bool { return p.ID == PanesOn }) {
			defID = PanesOn
		} else if len(enabled) > 0 {
			defID = enabled[0].ID
		}
	}
	r.defaultPanes = defID

	for i := range enabled {
		enabled[i].Default = enabled[i].ID == defID
		r.panesByID[enabled[i].ID] = enabled[i]
	}
	r.panes = enabled
}

func (r *Registry) initViews(pc config.PickerConfig) error {
	list := make([]config.PickerViewPreset, 0, len(config.BuiltinPickerViews())+len(pc.Views))
	builtins := map[string]bool{}
	for _, b := range config.BuiltinPickerViews() {
		builtins[b.ID] = true
		list = append(list, b)
	}

	disabled := map[string]bool{}
	flagDefault := ""
	for _, u := range pc.Views {
		idx := slices.IndexFunc(list, func(x config.PickerViewPreset) bool { return x.ID == u.ID })
		if !u.IsEnabled() {
			disabled[u.ID] = true
			continue
		}
		if idx >= 0 {
			cur := list[idx]
			if u.Label != "" {
				cur.Label = u.Label
			}
			if u.Query != "" {
				cur.Query = u.Query
			}
			cur.Default = u.Default
			list[idx] = cur
		} else {
			if u.Label == "" {
				u.Label = u.ID
			}
			list = append(list, u)
		}
		if u.Default {
			flagDefault = u.ID
		}
	}

	parseOpts := axql.ParseOptions{Limits: r.limits, AllowLocalPanes: true}
	var enabled []ViewPreset
	for _, raw := range list {
		if disabled[raw.ID] {
			continue
		}
		q, err := axql.ParseReadOnlySelect(raw.Query, parseOpts)
		if err != nil {
			return fmt.Errorf("%w: view %q: %v", ErrInvalidPreset, raw.ID, err)
		}
		if q.RequiresTranscript() && slices.Contains(q.Sources(), TargetPanes) {
			return fmt.Errorf("%w: view %q: cannot combine picker-local panes with transcript entities", ErrInvalidPreset, raw.ID)
		}
		enabled = append(enabled, ViewPreset{
			ID:                 raw.ID,
			Label:              raw.Label,
			Query:              raw.Query,
			Entity:             q.Entity(),
			Aggregated:         q.Aggregated(),
			RequiresTranscript: q.RequiresTranscript(),
			UsesClock:          q.UsesClock(),
			Columns:            q.Columns(),
			Builtin:            builtins[raw.ID],
			Default:            raw.Default,
		})
	}

	defID := pc.DefaultView
	if defID == "" {
		defID = flagDefault
	}
	r.defaultView = defID

	for i := range enabled {
		enabled[i].Default = defID != "" && enabled[i].ID == defID
		r.viewByID[enabled[i].ID] = enabled[i]
	}
	r.views = enabled
	return nil
}

// Limits returns the effective AXQL parse limits derived from config.
func (r *Registry) Limits() axql.Limits { return r.limits }

// MaxResultRows returns the effective bounded result row cap from config.
func (r *Registry) MaxResultRows() int { return r.maxResultRows }

// States returns a copy of the ordered enabled state presets for target.
func (r *Registry) States(target string) []StatePreset {
	return slices.Clone(r.states[canonTarget(target)])
}

// Filters returns a copy of the ordered enabled filter presets for target.
func (r *Registry) Filters(target string) []FilterPreset {
	return slices.Clone(r.filters[canonTarget(target)])
}

// Groups returns a copy of the ordered enabled group presets for target.
func (r *Registry) Groups(target string) []GroupPreset {
	list := r.groups[canonTarget(target)]
	out := make([]GroupPreset, len(list))
	for i, g := range list {
		g.By = slices.Clone(g.By)
		out[i] = g
	}
	return out
}

// Panes returns a copy of the ordered enabled picker-local panes presets.
func (r *Registry) Panes() []PanesPreset {
	return slices.Clone(r.panes)
}

// Views returns a copy of the ordered enabled named SELECT view presets.
func (r *Registry) Views() []ViewPreset {
	out := make([]ViewPreset, len(r.views))
	for i, v := range r.views {
		v.Columns = slices.Clone(v.Columns)
		out[i] = v
	}
	return out
}

// State looks up an enabled state preset for target by stable ID.
func (r *Registry) State(target, id string) (StatePreset, bool) {
	v, ok := r.stateByID[canonTarget(target)][id]
	return v, ok
}

// Filter looks up an enabled filter preset for target by stable ID.
func (r *Registry) Filter(target, id string) (FilterPreset, bool) {
	v, ok := r.filterByID[canonTarget(target)][id]
	return v, ok
}

// Group looks up an enabled group preset for target by stable ID.
func (r *Registry) Group(target, id string) (GroupPreset, bool) {
	v, ok := r.groupByID[canonTarget(target)][id]
	if ok {
		v.By = slices.Clone(v.By)
	}
	return v, ok
}

// PanesPreset looks up an enabled panes preset by stable ID.
func (r *Registry) PanesPreset(id string) (PanesPreset, bool) {
	v, ok := r.panesByID[id]
	return v, ok
}

// View looks up an enabled named SELECT view preset by stable ID.
func (r *Registry) View(id string) (ViewPreset, bool) {
	v, ok := r.viewByID[id]
	if ok {
		v.Columns = slices.Clone(v.Columns)
	}
	return v, ok
}

// DefaultState returns the resolved default state preset for target.
func (r *Registry) DefaultState(target string) (StatePreset, bool) {
	t := canonTarget(target)
	return r.State(t, r.defaultState[t])
}

// DefaultGroup returns the resolved default group preset for target.
func (r *Registry) DefaultGroup(target string) (GroupPreset, bool) {
	t := canonTarget(target)
	return r.Group(t, r.defaultGroup[t])
}

// DefaultFilters returns the default active filter IDs for target.
func (r *Registry) DefaultFilters(target string) []string {
	return slices.Clone(r.defaultFilters[canonTarget(target)])
}

// DefaultPanes returns the resolved default panes preset.
func (r *Registry) DefaultPanes() (PanesPreset, bool) {
	return r.PanesPreset(r.defaultPanes)
}

// DefaultView returns the default named SELECT view preset, if configured.
func (r *Registry) DefaultView() (ViewPreset, bool) {
	if r.defaultView == "" {
		return ViewPreset{}, false
	}
	return r.View(r.defaultView)
}

func canonTarget(target string) string {
	t := strings.ToLower(strings.TrimSpace(target))
	if t == "" {
		return TargetSessions
	}
	return t
}

// CompilePlan compiles the active controls described by spec into ONE reusable,
// read-only AXQL query plan for LiveSnapshot.Eval. It fails explicitly on
// unknown presets, invalid expressions, incompatible combinations, exceeded
// AXQL limits, or transcript views (which must run interactively via Service.AXQL).
func (r *Registry) CompilePlan(spec PlanSpec) (*CompiledPlan, error) {
	if r == nil {
		return nil, fmt.Errorf("%w: registry is nil", ErrInvalidPreset)
	}
	if spec.ViewID != "" {
		return r.compileSelectViewPlan(spec)
	}

	target := canonTarget(spec.Target)
	if spec.PanesID != "" {
		if spec.Target != "" && target != TargetPanes {
			return nil, fmt.Errorf("%w: PanesID is only valid for target %q, got %q", ErrInvalidPreset, TargetPanes, target)
		}
		target = TargetPanes
	}

	switch target {
	case TargetSessions, TargetLocations, TargetHosts:
		return r.compileComposedEntityPlan(target, spec)
	case TargetPanes:
		return r.compilePanesPlan(spec)
	default:
		return nil, fmt.Errorf("%w: unsupported target %q", ErrInvalidPreset, spec.Target)
	}
}

func (r *Registry) compileSelectViewPlan(spec PlanSpec) (*CompiledPlan, error) {
	if spec.StateID != "" {
		return nil, fmt.Errorf("%w: StateID cannot be combined with a named SELECT view; use FilterIDs or ExtraWhere", ErrInvalidPreset)
	}
	if spec.PanesID != "" {
		return nil, fmt.Errorf("%w: PanesID cannot be combined with a named SELECT view", ErrInvalidPreset)
	}

	vp, ok := r.View(spec.ViewID)
	if !ok {
		return nil, fmt.Errorf("%w: unknown or disabled view %q", ErrInvalidPreset, spec.ViewID)
	}
	if vp.RequiresTranscript {
		return nil, fmt.Errorf("%w: view %q references transcript data; run interactively via Service.AXQL", ErrTranscriptDisallowed, vp.ID)
	}

	whereGroups, activeFilters, err := r.resolveFilters(vp.Entity, spec.FilterIDs, spec.ExtraWhere)
	if err != nil {
		return nil, err
	}
	groupPreset, groupExprs, err := r.resolveGroup(vp.Entity, spec.GroupID, spec.GroupExprs)
	if err != nil {
		return nil, err
	}

	parseOpts := axql.ParseOptions{Limits: r.limits, AllowLocalPanes: true}
	q, baseColCount, err := axql.RefineSelect(vp.Query, whereGroups, groupExprs, parseOpts)
	if err != nil {
		return nil, wrapPresetAXQLError(err)
	}
	if q.RequiresTranscript() {
		return nil, fmt.Errorf("%w: view %q references transcript data", ErrTranscriptDisallowed, vp.ID)
	}
	if lim, hasLim := q.Limit(); hasLim && lim > r.maxResultRows {
		return nil, fmt.Errorf("%w: LIMIT %d exceeds max_result_rows %d", ErrLimitExceeded, lim, r.maxResultRows)
	}

	vpCopy := vp
	return &CompiledPlan{
		Target:           vp.Entity,
		Kind:             PlanSelectView,
		Query:            q,
		Aggregated:       q.Aggregated(),
		UsesClock:        q.UsesClock(),
		BaseColumnCount:  baseColCount,
		GroupDimensions:  len(groupExprs),
		GroupExprs:       slices.Clone(groupExprs),
		GroupPreset:      groupPreset,
		ViewPreset:       &vpCopy,
		ActiveFilters:    activeFilters,
		LocationKeys:     slices.Clone(spec.LocationKeys),
		ExtraSessionKeys: slices.Clone(spec.ExtraSessionKeys),
		MaxResultRows:    r.maxResultRows,
	}, nil
}

func (r *Registry) compileComposedEntityPlan(target string, spec PlanSpec) (*CompiledPlan, error) {
	var (
		whereGroups []axql.PredicateGroup
		stateCopy   *StatePreset
	)
	if spec.StateID != "" {
		sp, ok := r.State(target, spec.StateID)
		if !ok {
			return nil, fmt.Errorf("%w: unknown or disabled state %q for target %q", ErrInvalidPreset, spec.StateID, target)
		}
		stateCopy = &sp
		if sp.Where != "" {
			whereGroups = append(whereGroups, axql.PredicateGroup{
				Label:      "state:" + sp.ID,
				Predicates: []string{sp.Where},
			})
		}
	}

	filterGroups, activeFilters, err := r.resolveFilters(target, spec.FilterIDs, spec.ExtraWhere)
	if err != nil {
		return nil, err
	}
	whereGroups = append(whereGroups, filterGroups...)

	groupPreset, groupExprs, err := r.resolveGroup(target, spec.GroupID, spec.GroupExprs)
	if err != nil {
		return nil, err
	}

	q, err := axql.ComposeSelect(axql.SelectComposition{
		Entity:      target,
		GroupExprs:  groupExprs,
		WhereGroups: whereGroups,
	}, axql.ParseOptions{Limits: r.limits})
	if err != nil {
		return nil, wrapPresetAXQLError(err)
	}

	return &CompiledPlan{
		Target:           target,
		Kind:             PlanComposed,
		Query:            q,
		UsesClock:        q.UsesClock(),
		BaseColumnCount:  len(q.Columns()) - len(groupExprs),
		GroupDimensions:  len(groupExprs),
		GroupExprs:       slices.Clone(groupExprs),
		StatePreset:      stateCopy,
		GroupPreset:      groupPreset,
		ActiveFilters:    activeFilters,
		LocationKeys:     slices.Clone(spec.LocationKeys),
		ExtraSessionKeys: slices.Clone(spec.ExtraSessionKeys),
		MaxResultRows:    r.maxResultRows,
	}, nil
}

func (r *Registry) compilePanesPlan(spec PlanSpec) (*CompiledPlan, error) {
	if spec.StateID != "" {
		return nil, fmt.Errorf("%w: StateID is not supported for target %q; use PanesID", ErrInvalidPreset, TargetPanes)
	}
	var panesCopy *PanesPreset
	if spec.PanesID != "" {
		pp, ok := r.PanesPreset(spec.PanesID)
		if !ok {
			return nil, fmt.Errorf("%w: unknown or disabled panes preset %q", ErrInvalidPreset, spec.PanesID)
		}
		panesCopy = &pp
	} else if len(spec.FilterIDs) == 0 && len(spec.ExtraWhere) == 0 {
		if pp, ok := r.DefaultPanes(); ok {
			panesCopy = &pp
		}
	}

	if panesCopy != nil && panesCopy.Disabled {
		return &CompiledPlan{
			Target:        TargetPanes,
			Kind:          PlanComposed,
			Disabled:      true,
			PanesPreset:   panesCopy,
			LocationKeys:  slices.Clone(spec.LocationKeys),
			MaxResultRows: r.maxResultRows,
		}, nil
	}

	var whereGroups []axql.PredicateGroup
	if panesCopy != nil && panesCopy.Where != "" {
		whereGroups = append(whereGroups, axql.PredicateGroup{
			Label:      "panes:" + panesCopy.ID,
			Predicates: []string{panesCopy.Where},
		})
	}
	filterGroups, activeFilters, err := r.resolveFilters(TargetPanes, spec.FilterIDs, spec.ExtraWhere)
	if err != nil {
		return nil, err
	}
	whereGroups = append(whereGroups, filterGroups...)

	groupPreset, groupExprs, err := r.resolveGroup(TargetPanes, spec.GroupID, spec.GroupExprs)
	if err != nil {
		return nil, err
	}

	q, err := axql.ComposeSelect(axql.SelectComposition{
		Entity:      TargetPanes,
		GroupExprs:  groupExprs,
		WhereGroups: whereGroups,
	}, axql.ParseOptions{Limits: r.limits, AllowLocalPanes: true})
	if err != nil {
		return nil, wrapPresetAXQLError(err)
	}

	return &CompiledPlan{
		Target:          TargetPanes,
		Kind:            PlanComposed,
		Query:           q,
		UsesClock:       q.UsesClock(),
		BaseColumnCount: len(q.Columns()) - len(groupExprs),
		GroupDimensions: len(groupExprs),
		GroupExprs:      slices.Clone(groupExprs),
		GroupPreset:     groupPreset,
		PanesPreset:     panesCopy,
		ActiveFilters:   activeFilters,
		LocationKeys:    slices.Clone(spec.LocationKeys),
		MaxResultRows:   r.maxResultRows,
	}, nil
}

// PanesGroupCompatible reports whether every expression in groupExprs is valid
// against the picker-local panes schema (e.g. host, dir, mux, location_id).
func (r *Registry) PanesGroupCompatible(groupExprs []string) bool {
	if len(groupExprs) == 0 {
		return false
	}
	opts := axql.ParseOptions{Limits: r.limits, AllowLocalPanes: true}
	for _, expr := range groupExprs {
		if _, err := axql.ValidateGroupExpr(TargetPanes, expr, opts); err != nil {
			return false
		}
	}
	return true
}

// CompilePanesPlanForTable compiles a picker-local panes plan aligned with the
// Sessions table's active panes preset, Location selection, and group preset.
// When the active session group preset's expressions are valid on panes (such
// as host, dir, mux, or location), grouped is true and panes inherit those
// dimensions; otherwise panes run ungrouped (grouped == false) so callers can
// place them in the dedicated non-agent panes section.
func (r *Registry) CompilePanesPlanForTable(panesID, sessionGroupID string, locationKeys []string) (plan *CompiledPlan, grouped bool, err error) {
	spec := PlanSpec{
		Target:       TargetPanes,
		PanesID:      panesID,
		LocationKeys: locationKeys,
	}
	var inheritedGroup *GroupPreset
	if sessionGroupID != "" && sessionGroupID != GroupNone {
		gp, ok := r.Group(TargetSessions, sessionGroupID)
		if !ok {
			return nil, false, fmt.Errorf("%w: unknown or disabled sessions group %q", ErrInvalidPreset, sessionGroupID)
		}
		if r.PanesGroupCompatible(gp.By) {
			spec.GroupExprs = gp.By
			gpCopy := gp
			inheritedGroup = &gpCopy
			grouped = true
		}
	}
	plan, err = r.CompilePlan(spec)
	if err != nil {
		return nil, false, err
	}
	if plan.Disabled {
		grouped = false
	} else if inheritedGroup != nil && plan.GroupPreset == nil {
		plan.GroupPreset = inheritedGroup
	}
	return plan, grouped, nil
}

func (r *Registry) resolveFilters(target string, filterIDs []string, extra []axql.PredicateGroup) ([]axql.PredicateGroup, []FilterPreset, error) {
	var (
		groups []axql.PredicateGroup
		active []FilterPreset
		seenID = map[string]bool{}
		setIdx = map[string]int{}
	)

	// Active FilterIDs sharing a non-empty Set OR together; filters with empty
	// Set become singleton ANDed controls.
	for _, rawID := range filterIDs {
		id := strings.TrimSpace(rawID)
		if id == "" || seenID[id] {
			continue
		}
		fp, ok := r.Filter(target, id)
		if !ok {
			return nil, nil, fmt.Errorf("%w: unknown or disabled filter %q for target %q", ErrInvalidPreset, id, target)
		}
		seenID[id] = true
		active = append(active, fp)
		if fp.Set != "" {
			if idx, exists := setIdx[fp.Set]; exists {
				groups[idx].Predicates = append(groups[idx].Predicates, fp.Where)
			} else {
				setIdx[fp.Set] = len(groups)
				groups = append(groups, axql.PredicateGroup{
					Label:      "filter_set:" + fp.Set,
					Predicates: []string{fp.Where},
				})
			}
		} else {
			groups = append(groups, axql.PredicateGroup{
				Label:      "filter:" + fp.ID,
				Predicates: []string{fp.Where},
			})
		}
	}

	groups = append(groups, extra...)
	return groups, active, nil
}

func (r *Registry) resolveGroup(target, groupID string, extraExprs []string) (*GroupPreset, []string, error) {
	var (
		gpCopy *GroupPreset
		exprs  []string
	)
	if groupID != "" {
		gp, ok := r.Group(target, groupID)
		if !ok {
			return nil, nil, fmt.Errorf("%w: unknown or disabled group %q for target %q", ErrInvalidPreset, groupID, target)
		}
		gpCopy = &gp
		exprs = append(exprs, gp.By...)
	}
	for _, raw := range extraExprs {
		if strings.TrimSpace(raw) == "" {
			return nil, nil, fmt.Errorf("%w: group expression must not be empty", ErrInvalidPreset)
		}
		exprs = append(exprs, raw)
	}
	if len(exprs) > config.MaxPickerGroupDimensions {
		return nil, nil, fmt.Errorf("%w: %d group dimensions exceed maximum of %d", ErrLimitExceeded, len(exprs), config.MaxPickerGroupDimensions)
	}
	return gpCopy, exprs, nil
}

func wrapPresetAXQLError(err error) error {
	if err == nil {
		return nil
	}
	if aerr, ok := axql.AsError(err); ok {
		for _, d := range aerr.Diagnostics {
			if d.Kind == axql.DiagLimit {
				return fmt.Errorf("%w: %w", ErrLimitExceeded, err)
			}
		}
	}
	return fmt.Errorf("%w: %w", ErrInvalidPreset, err)
}
