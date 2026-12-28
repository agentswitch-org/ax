package config

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/axql"
)

// Canonical picker preset targets.
const (
	PickerTargetSessions  = axql.EntitySessions
	PickerTargetLocations = axql.EntityLocations
	PickerTargetHosts     = axql.EntityHosts
	PickerTargetPanes     = axql.EntityPanes
)

// Bounds for user-defined picker presets.
const (
	MaxPickerPresetIDLen     = 64
	MaxPickerPresetLabelLen  = 64
	MaxPickerGroupDimensions = 8
)

// Stable builtin preset IDs (including native special cases).
const (
	// Sessions states
	PickerStateTopLevel     = "top_level"
	PickerStateLiveTopLevel = "live_top_level"
	PickerStateNeedsYou     = "needs_you"
	PickerStateWorking      = "working"
	PickerStateIdle         = "idle"
	PickerStateAll          = "all"
	PickerStateLive         = "live"
	PickerStateSubagents    = "subagents"
	PickerStateArchived     = "archived"

	// Locations states
	PickerLocStateAll          = "all"
	PickerLocStateLive         = "live"
	PickerLocStateWithSessions = "with_sessions"
	PickerLocStateShellOnly    = "shell_only"

	// Hosts states
	PickerHostStateAll        = "all"
	PickerHostStateOnline     = "online"
	PickerHostStateConfigured = "configured"

	// Group presets
	PickerGroupNone       = "none"
	PickerGroupDir        = "dir"
	PickerGroupHost       = "host"
	PickerGroupHarness    = "harness"
	PickerGroupLocation   = "location"
	PickerGroupMux        = "mux"
	PickerGroupModel      = "model"
	PickerGroupRun        = "run"
	PickerGroupState      = "state"
	PickerGroupStatus     = "status"
	PickerGroupLifecycle  = "lifecycle"
	PickerGroupActivity   = "activity"
	PickerGroupEffort     = "effort"
	PickerGroupYolo       = "yolo"
	PickerGroupArchived   = "archived"
	PickerGroupProject    = "project"
	PickerGroupKind       = "kind"
	PickerGroupLive       = "live"
	PickerGroupConfigured = "configured"

	// Panes presets
	PickerPanesOn     = "on"
	PickerPanesOff    = "off"
	PickerPanesTools  = "tools"
	PickerPanesShells = "shells"

	// Whole SELECT views
	PickerViewSessionsLive     = "sessions_live"
	PickerViewSessionsNeedsYou = "sessions_needs_you"
	PickerViewLocationsLive    = "locations_live"
	PickerViewHostsOverview    = "hosts_overview"
)

// PickerConfig configures read-only programmable AXQL picker view presets
// (`[picker]`) for both the Locations tree and the Sessions/Locations/Hosts
// tables, picker-local non-agent Panes, and named complete read-only SELECT views.
type PickerConfig struct {
	DefaultState         string   `toml:"default_state"`
	DefaultGroup         string   `toml:"default_group"`
	DefaultPanes         string   `toml:"default_panes"`
	DefaultLocationState string   `toml:"default_location_state"`
	DefaultLocationGroup string   `toml:"default_location_group"`
	DefaultFilters       []string `toml:"default_filters"`
	DefaultView          string   `toml:"default_view"`

	Filters []PickerFilterPreset `toml:"filter"`
	States  []PickerStatePreset  `toml:"state"`
	Groups  []PickerGroupPreset  `toml:"group"`
	Panes   []PickerPanesPreset  `toml:"panes"`
	Views   []PickerViewPreset   `toml:"view"`
}

// PickerFilterPreset configures a reusable boolean filter preset (`[[picker.filter]]`).
// Active filters sharing the same non-empty Set OR together; distinct sets and
// other active controls AND together.
type PickerFilterPreset struct {
	ID       string `toml:"id"`
	Label    string `toml:"label"`
	Target   string `toml:"target"` // "sessions" (default), "locations", "hosts", "panes"
	Set      string `toml:"set"`    // optional OR toggle-set name
	Where    string `toml:"where"`  // single AXQL boolean predicate
	Enabled  *bool  `toml:"enabled"`
	Default  bool   `toml:"default"`
	NativeID string `toml:"-"`
}

func (p PickerFilterPreset) IsEnabled() bool { return p.Enabled == nil || *p.Enabled }

// PickerStatePreset configures an ordered state preset (`[[picker.state]]`).
type PickerStatePreset struct {
	ID           string `toml:"id"`
	Label        string `toml:"label"`
	Target       string `toml:"target"`        // "sessions" (default), "locations", "hosts"
	Where        string `toml:"where"`         // single AXQL boolean predicate (empty allowed on builtin overrides)
	IncludePanes *bool  `toml:"include_panes"` // sessions only: whether non-agent panes show under this state
	Enabled      *bool  `toml:"enabled"`
	Default      bool   `toml:"default"`
	NativeID     string `toml:"-"`
}

func (p PickerStatePreset) IsEnabled() bool { return p.Enabled == nil || *p.Enabled }

// PickerGroupPreset configures an ordered scalar grouping preset (`[[picker.group]]`).
// By holds one or more ordered AXQL scalar projection expressions and NEVER uses
// GROUP BY aggregate collapsing.
type PickerGroupPreset struct {
	ID       string     `toml:"id"`
	Label    string     `toml:"label"`
	Target   string     `toml:"target"` // "sessions" (default), "locations", "hosts", "panes"
	By       StringList `toml:"by"`     // ordered AXQL scalar projection expressions
	Enabled  *bool      `toml:"enabled"`
	Default  bool       `toml:"default"`
	NativeID string     `toml:"-"`
}

func (p PickerGroupPreset) IsEnabled() bool { return p.Enabled == nil || *p.Enabled }

// PickerPanesPreset configures a preset for picker-local live non-agent panes (`[[picker.panes]]`).
type PickerPanesPreset struct {
	ID       string `toml:"id"`
	Label    string `toml:"label"`
	Where    string `toml:"where"` // single AXQL boolean predicate against picker-local panes source
	Enabled  *bool  `toml:"enabled"`
	Default  bool   `toml:"default"`
	Disabled bool   `toml:"-"` // true for the builtin "off" preset
}

func (p PickerPanesPreset) IsEnabled() bool { return p.Enabled == nil || *p.Enabled }

// PickerViewPreset configures a named complete read-only SELECT view (`[[picker.view]]`).
type PickerViewPreset struct {
	ID      string `toml:"id"`
	Label   string `toml:"label"`
	Query   string `toml:"query"` // single complete read-only AXQL SELECT statement
	Enabled *bool  `toml:"enabled"`
	Default bool   `toml:"default"`
}

func (p PickerViewPreset) IsEnabled() bool { return p.Enabled == nil || *p.Enabled }

func boolPtr(v bool) *bool { return &v }

// Blank overrides inherit built-ins. Otherwise keep the original tokens:
// the trailing space in a bare LIKE pattern can be escaped.
func pickerSQL(s string) string {
	if strings.TrimSpace(s) == "" {
		return ""
	}
	return s
}

// CheckStoredAXQL gates old, unversioned SQL, never freshly typed statements.
// A leading comment records explicit review without changing SQL or adding
// another flag. The engine alone decides which patterns need review.
func CheckStoredAXQL(sql string) error {
	if !strings.HasPrefix(strings.TrimSpace(sql), "/* ax:sqlite */") && axql.LegacyLikeRisk(sql) {
		return fmt.Errorf("review stored LIKE: %% and _ are wildcards; use = for literals, ESCAPE for patterns, or prefix reviewed SQL with /* ax:sqlite */")
	}
	return nil
}

const (
	pickerSubagentLabelExpr = `((COALESCE(labels, '') LIKE ax.parent=_% AND COALESCE(labels, '') NOT LIKE 'ax.parent= %' ESCAPE '\') OR (COALESCE(labels, '') LIKE '% ax.parent=_%' ESCAPE '\' AND COALESCE(labels, '') NOT LIKE '% ax.parent= %' ESCAPE '\'))`
	pickerSubagentExpr      = "COALESCE(subagent, false) = true OR " + pickerSubagentLabelExpr
	pickerTopLevelExpr      = "COALESCE(subagent, false) = false AND NOT " + pickerSubagentLabelExpr
)

// BuiltinPickerStates returns fresh copies of the built-in ordered state presets
// across sessions, locations, and hosts.
func BuiltinPickerStates() []PickerStatePreset {
	return []PickerStatePreset{
		// Sessions states (aligned with native picker state cycle)
		{ID: PickerStateTopLevel, Label: "Top-level", Target: PickerTargetSessions, Where: "archived = false AND " + pickerTopLevelExpr, IncludePanes: boolPtr(true), NativeID: PickerStateTopLevel},
		{ID: PickerStateLiveTopLevel, Label: "Live top-level", Target: PickerTargetSessions, Where: "live = true AND archived = false AND " + pickerTopLevelExpr, IncludePanes: boolPtr(true), NativeID: PickerStateLiveTopLevel},
		{ID: PickerStateNeedsYou, Label: "Needs you", Target: PickerTargetSessions, Where: "live = true AND archived = false AND waiting IN ('input', 'auth', 'done')", IncludePanes: boolPtr(false), NativeID: PickerStateNeedsYou},
		{ID: PickerStateWorking, Label: "Working", Target: PickerTargetSessions, Where: "live = true AND archived = false AND (COALESCE(activity, '') = 'working' OR COALESCE(waiting, '') = 'children')", IncludePanes: boolPtr(false), NativeID: PickerStateWorking},
		{ID: PickerStateIdle, Label: "Idle", Target: PickerTargetSessions, Where: "live = true AND archived = false AND COALESCE(activity, '') != 'working' AND COALESCE(waiting, '') NOT IN ('input', 'auth', 'done', 'children')", IncludePanes: boolPtr(false), NativeID: PickerStateIdle},
		{ID: PickerStateAll, Label: "All + subagents", Target: PickerTargetSessions, Where: "archived = false", IncludePanes: boolPtr(true), NativeID: PickerStateAll},
		{ID: PickerStateLive, Label: "Live + subagents", Target: PickerTargetSessions, Where: "live = true AND archived = false", IncludePanes: boolPtr(true), NativeID: PickerStateLive},
		{ID: PickerStateSubagents, Label: "Subagents", Target: PickerTargetSessions, Where: "archived = false AND (" + pickerSubagentExpr + ")", IncludePanes: boolPtr(false), NativeID: PickerStateSubagents},
		{ID: PickerStateArchived, Label: "Archived", Target: PickerTargetSessions, Where: "archived = true", IncludePanes: boolPtr(false), NativeID: PickerStateArchived},

		// Locations states (Location tree & Locations table)
		{ID: PickerLocStateAll, Label: "All Locations", Target: PickerTargetLocations, NativeID: PickerLocStateAll},
		{ID: PickerLocStateLive, Label: "Live Locations", Target: PickerTargetLocations, Where: "live = true", NativeID: PickerLocStateLive},
		{ID: PickerLocStateWithSessions, Label: "With Sessions", Target: PickerTargetLocations, Where: "session_count > 0"},
		{ID: PickerLocStateShellOnly, Label: "Shell-only", Target: PickerTargetLocations, Where: "live = true AND shell_only = true"},

		// Hosts states
		{ID: PickerHostStateAll, Label: "All Hosts", Target: PickerTargetHosts, NativeID: PickerHostStateAll},
		{ID: PickerHostStateOnline, Label: "Online", Target: PickerTargetHosts, Where: "status IN ('local', 'online')"},
		{ID: PickerHostStateConfigured, Label: "Configured", Target: PickerTargetHosts, Where: "configured = true"},
	}
}

// BuiltinPickerFilters returns fresh copies of the built-in toggleable filter presets.
func BuiltinPickerFilters() []PickerFilterPreset {
	return []PickerFilterPreset{
		// Sessions filters
		{ID: "live", Label: "Live", Target: PickerTargetSessions, Where: "live = true"},
		{ID: PickerStateNeedsYou, Label: "Needs you", Target: PickerTargetSessions, Set: "attention", Where: "live = true AND waiting IN ('input', 'auth', 'done')", NativeID: PickerStateNeedsYou},
		{ID: "working", Label: "Working", Target: PickerTargetSessions, Set: "attention", Where: "live = true AND (COALESCE(activity, '') = 'working' OR COALESCE(waiting, '') = 'children')"},
		{ID: "unread", Label: "Unread", Target: PickerTargetSessions, Where: "unread = true"},
		{ID: "managed", Label: "Managed", Target: PickerTargetSessions, Where: "managed = true"},
		{ID: "yolo", Label: "YOLO", Target: PickerTargetSessions, Where: "yolo = true"},
		{ID: "detached", Label: "Detached", Target: PickerTargetSessions, Where: "detached = true"},
		{ID: "archived", Label: "Archived", Target: PickerTargetSessions, Where: "archived = true"},

		// Locations filters
		{ID: "live", Label: "Live", Target: PickerTargetLocations, Where: "live = true"},
		{ID: "active", Label: "With Sessions", Target: PickerTargetLocations, Where: "session_count > 0"},
		{ID: "shell_only", Label: "Shell-only", Target: PickerTargetLocations, Where: "shell_only = true"},
		{ID: "local", Label: "Local", Target: PickerTargetLocations, Set: "locality", Where: "remote = false"},
		{ID: "remote", Label: "Remote", Target: PickerTargetLocations, Set: "locality", Where: "remote = true"},

		// Hosts filters
		{ID: "online", Label: "Online", Target: PickerTargetHosts, Set: "status", Where: "status IN ('local', 'online')"},
		{ID: "disconnected", Label: "Disconnected", Target: PickerTargetHosts, Set: "status", Where: "status = 'disconnected'"},
		{ID: "configured", Label: "Configured", Target: PickerTargetHosts, Where: "configured = true"},
	}
}

// BuiltinPickerGroups returns fresh copies of the built-in ordered group presets.
func BuiltinPickerGroups() []PickerGroupPreset {
	return []PickerGroupPreset{
		// Sessions groups
		{ID: PickerGroupNone, Label: "None", Target: PickerTargetSessions, NativeID: PickerGroupNone},
		{ID: PickerGroupHost, Label: "Host", Target: PickerTargetSessions, By: StringList{"COALESCE(host, 'local')"}, NativeID: PickerGroupHost},
		{ID: PickerGroupDir, Label: "Directory", Target: PickerTargetSessions, By: StringList{"dir"}, NativeID: PickerGroupDir},
		{ID: PickerGroupHarness, Label: "Harness", Target: PickerTargetSessions, By: StringList{"harness"}, NativeID: PickerGroupHarness},
		{ID: PickerGroupLocation, Label: "Location", Target: PickerTargetSessions, By: StringList{"location_id"}, NativeID: PickerGroupLocation},
		{ID: PickerGroupMux, Label: "Client", Target: PickerTargetSessions, By: StringList{"mux"}, NativeID: PickerGroupMux},
		{ID: PickerGroupModel, Label: "Model", Target: PickerTargetSessions, By: StringList{"model"}, NativeID: PickerGroupModel},
		{ID: PickerGroupRun, Label: "Run", Target: PickerTargetSessions, By: StringList{"group"}, NativeID: PickerGroupRun},
		{ID: PickerGroupState, Label: "State", Target: PickerTargetSessions, By: StringList{"COALESCE(waiting, activity, state)"}, NativeID: PickerGroupState},
		{ID: PickerGroupStatus, Label: "Status", Target: PickerTargetSessions, By: StringList{"status"}, NativeID: PickerGroupStatus},
		{ID: PickerGroupLifecycle, Label: "Lifecycle", Target: PickerTargetSessions, By: StringList{"COALESCE(display_phase, lifecycle)"}, NativeID: PickerGroupLifecycle},
		{ID: PickerGroupActivity, Label: "Activity", Target: PickerTargetSessions, By: StringList{"COALESCE(waiting, activity, state)"}, NativeID: PickerGroupActivity},
		{ID: PickerGroupEffort, Label: "Effort", Target: PickerTargetSessions, By: StringList{"effort"}, NativeID: PickerGroupEffort},
		{ID: PickerGroupYolo, Label: "YOLO", Target: PickerTargetSessions, By: StringList{"yolo"}, NativeID: PickerGroupYolo},
		{ID: PickerGroupArchived, Label: "Archived", Target: PickerTargetSessions, By: StringList{"archived"}, NativeID: PickerGroupArchived},
		{ID: PickerGroupProject, Label: "Project", Target: PickerTargetSessions, By: StringList{"project"}, NativeID: PickerGroupProject},

		// Locations groups (Location tree & Locations table)
		{ID: PickerGroupNone, Label: "None", Target: PickerTargetLocations, NativeID: PickerGroupNone},
		{ID: PickerGroupHost, Label: "Host", Target: PickerTargetLocations, By: StringList{"COALESCE(host, 'local')"}, NativeID: PickerGroupHost},
		{ID: PickerGroupMux, Label: "Client", Target: PickerTargetLocations, By: StringList{"mux"}, NativeID: PickerGroupMux},
		{ID: PickerGroupKind, Label: "Kind", Target: PickerTargetLocations, By: StringList{"kind"}, NativeID: PickerGroupKind},
		{ID: PickerGroupLive, Label: "Live", Target: PickerTargetLocations, By: StringList{"live"}, NativeID: PickerGroupLive},

		// Hosts groups
		{ID: PickerGroupNone, Label: "None", Target: PickerTargetHosts, NativeID: PickerGroupNone},
		{ID: PickerGroupStatus, Label: "Status", Target: PickerTargetHosts, By: StringList{"status"}, NativeID: PickerGroupStatus},
		{ID: PickerGroupConfigured, Label: "Configured", Target: PickerTargetHosts, By: StringList{"configured"}, NativeID: PickerGroupConfigured},
	}
}

// BuiltinPickerPanes returns fresh copies of the built-in picker-local panes presets.
func BuiltinPickerPanes() []PickerPanesPreset {
	return []PickerPanesPreset{
		{ID: PickerPanesOn, Label: "On", Where: "live = true"},
		{ID: PickerPanesOff, Label: "Off", Disabled: true},
		{ID: PickerPanesTools, Label: "Tools", Where: "COALESCE(shell, false) = false"},
		{ID: PickerPanesShells, Label: "Shells", Where: "shell = true"},
	}
}

// BuiltinPickerViews returns fresh copies of the built-in complete read-only SELECT views.
func BuiltinPickerViews() []PickerViewPreset {
	return []PickerViewPreset{
		{
			ID:    PickerViewSessionsLive,
			Label: "Live Sessions",
			Query: "SELECT id, description, harness, status, location, updated_timestamp FROM sessions WHERE live = true AND archived = false ORDER BY updated_timestamp DESC",
		},
		{
			ID:    PickerViewSessionsNeedsYou,
			Label: "Needs You",
			Query: "SELECT id, description, harness, waiting, location, updated_timestamp FROM sessions WHERE live = true AND archived = false AND waiting IN ('input', 'auth', 'done') ORDER BY updated_timestamp DESC",
		},
		{
			ID:    PickerViewLocationsLive,
			Label: "Live Locations",
			Query: "SELECT path, mux, host, session_count, pane_count, shell_only FROM locations WHERE live = true AND kind = 'concrete' ORDER BY session_count DESC, path ASC",
		},
		{
			ID:    PickerViewHostsOverview,
			Label: "Hosts",
			Query: "SELECT name, status, live_session_count, session_count, location_count FROM host_summary ORDER BY live_session_count DESC, name ASC",
		},
	}
}

// ValidPickerPresetID reports whether id is a valid stable preset identifier:
// 1..64 lowercase ASCII letters, digits, '_' or '-', starting with [a-z0-9].
func ValidPickerPresetID(id string) bool {
	if len(id) == 0 || len(id) > MaxPickerPresetIDLen {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if !isAlphaNum && (i == 0 || (c != '_' && c != '-')) {
			return false
		}
	}
	return true
}

func (p *PickerConfig) isEmpty() bool {
	return p.DefaultState == "" &&
		p.DefaultGroup == "" &&
		p.DefaultPanes == "" &&
		p.DefaultLocationState == "" &&
		p.DefaultLocationGroup == "" &&
		len(p.DefaultFilters) == 0 &&
		p.DefaultView == "" &&
		len(p.Filters) == 0 &&
		len(p.States) == 0 &&
		len(p.Groups) == 0 &&
		len(p.Panes) == 0 &&
		len(p.Views) == 0
}

func normalizePickerTarget(raw string, allowPanes bool) (string, error) {
	t := strings.ToLower(strings.TrimSpace(raw))
	if t == "" {
		return PickerTargetSessions, nil
	}
	switch t {
	case PickerTargetSessions, PickerTargetLocations, PickerTargetHosts:
		return t, nil
	case PickerTargetPanes:
		if allowPanes {
			return t, nil
		}
	}
	if allowPanes {
		return "", fmt.Errorf("target must be one of sessions, locations, hosts, panes, got %q", raw)
	}
	return "", fmt.Errorf("target must be one of sessions, locations, hosts, got %q", raw)
}

func validatePickerLabel(field, raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if strings.IndexFunc(s, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("%s must not contain control characters", field)
	}
	if utf8.RuneCountInString(s) > MaxPickerPresetLabelLen {
		return "", fmt.Errorf("%s exceeds maximum length of %d characters", field, MaxPickerPresetLabelLen)
	}
	return s, nil
}

func validatePickerID(field, raw string) (string, error) {
	id := strings.TrimSpace(raw)
	if !ValidPickerPresetID(id) {
		return "", fmt.Errorf("%s %q must be 1-%d lowercase ASCII letters, digits, '_' or '-', starting with a letter or digit", field, raw, MaxPickerPresetIDLen)
	}
	return id, nil
}

// Validate validates and normalizes [picker] presets, defaults, and every
// user-supplied AXQL predicate, scalar group expression, and read-only SELECT
// view query under axqlCfg bounds.
func (p *PickerConfig) Validate(axqlCfg AXQLConfig) error {
	if p == nil || p.isEmpty() {
		return nil
	}
	trimAll(
		&p.DefaultState,
		&p.DefaultGroup,
		&p.DefaultPanes,
		&p.DefaultLocationState,
		&p.DefaultLocationGroup,
		&p.DefaultView,
	)

	limits := axql.DefaultLimits()
	limits.MaxLimit = axqlCfg.EffectiveMaxResultRows()
	parseOpts := func(allowPanes bool) axql.ParseOptions {
		return axql.ParseOptions{Limits: limits, AllowLocalPanes: allowPanes}
	}

	enabledFilters := map[string]map[string]bool{}
	enabledStates := map[string]map[string]bool{}
	enabledGroups := map[string]map[string]bool{}
	enabledPanes := map[string]bool{}
	enabledViews := map[string]bool{}

	setEnabled := func(m map[string]map[string]bool, target, id string, on bool) {
		if m[target] == nil {
			m[target] = map[string]bool{}
		}
		if on {
			m[target][id] = true
		} else {
			delete(m[target], id)
		}
	}

	builtinFilters := map[string]bool{}
	for _, b := range BuiltinPickerFilters() {
		builtinFilters[b.Target+"\x00"+b.ID] = true
		setEnabled(enabledFilters, b.Target, b.ID, true)
	}
	builtinStates := map[string]bool{}
	for _, b := range BuiltinPickerStates() {
		builtinStates[b.Target+"\x00"+b.ID] = true
		setEnabled(enabledStates, b.Target, b.ID, true)
	}
	builtinGroups := map[string]bool{}
	for _, b := range BuiltinPickerGroups() {
		builtinGroups[b.Target+"\x00"+b.ID] = true
		setEnabled(enabledGroups, b.Target, b.ID, true)
	}
	builtinPanes := map[string]bool{}
	for _, b := range BuiltinPickerPanes() {
		builtinPanes[b.ID] = true
		enabledPanes[b.ID] = true
	}
	builtinViews := map[string]bool{}
	for _, b := range BuiltinPickerViews() {
		builtinViews[b.ID] = true
		enabledViews[b.ID] = true
	}

	// Validate [[picker.filter]].
	seenFilters := map[string]bool{}
	for i := range p.Filters {
		f := &p.Filters[i]
		id, err := validatePickerID(fmt.Sprintf("picker.filter[%d].id", i), f.ID)
		if err != nil {
			return err
		}
		f.ID = id
		target, err := normalizePickerTarget(f.Target, true)
		if err != nil {
			return fmt.Errorf("picker.filter %q: %w", f.ID, err)
		}
		f.Target = target
		key := f.Target + "\x00" + f.ID
		if seenFilters[key] {
			return fmt.Errorf("duplicate picker.filter %q for target %q", f.ID, f.Target)
		}
		seenFilters[key] = true

		label, err := validatePickerLabel(fmt.Sprintf("picker.filter %q label", f.ID), f.Label)
		if err != nil {
			return err
		}
		f.Label = label
		setName := strings.TrimSpace(f.Set)
		if setName != "" && !ValidPickerPresetID(setName) {
			return fmt.Errorf("picker.filter %q set %q must be a valid preset identifier", f.ID, f.Set)
		}
		f.Set = setName
		f.Where = pickerSQL(f.Where)

		if f.IsEnabled() {
			if f.Where != "" {
				if err := axql.ValidatePredicate(f.Target, f.Where, parseOpts(f.Target == PickerTargetPanes)); err != nil {
					return fmt.Errorf("picker.filter %q where: %w", f.ID, err)
				}
				if err := CheckStoredAXQL(f.Where); err != nil {
					return fmt.Errorf("picker.filter %q where: %w", f.ID, err)
				}
			} else if !builtinFilters[key] {
				return fmt.Errorf("picker.filter %q must specify a non-empty where predicate", f.ID)
			}
			setEnabled(enabledFilters, f.Target, f.ID, true)
		} else {
			if f.Default {
				return fmt.Errorf("picker.filter %q cannot be default when enabled = false", f.ID)
			}
			setEnabled(enabledFilters, f.Target, f.ID, false)
		}
	}

	// Validate [[picker.state]].
	seenStates := map[string]bool{}
	flagDefaultState := map[string]string{}
	for i := range p.States {
		s := &p.States[i]
		id, err := validatePickerID(fmt.Sprintf("picker.state[%d].id", i), s.ID)
		if err != nil {
			return err
		}
		s.ID = id
		target, err := normalizePickerTarget(s.Target, false)
		if err != nil {
			return fmt.Errorf("picker.state %q: %w", s.ID, err)
		}
		s.Target = target
		if s.IncludePanes != nil && s.Target != PickerTargetSessions {
			return fmt.Errorf("picker.state %q: include_panes is only supported for target \"sessions\"", s.ID)
		}
		key := s.Target + "\x00" + s.ID
		if seenStates[key] {
			return fmt.Errorf("duplicate picker.state %q for target %q", s.ID, s.Target)
		}
		seenStates[key] = true

		label, err := validatePickerLabel(fmt.Sprintf("picker.state %q label", s.ID), s.Label)
		if err != nil {
			return err
		}
		s.Label = label
		s.Where = pickerSQL(s.Where)

		if s.IsEnabled() {
			if s.Where != "" {
				if err := axql.ValidatePredicate(s.Target, s.Where, parseOpts(false)); err != nil {
					return fmt.Errorf("picker.state %q where: %w", s.ID, err)
				}
				if err := CheckStoredAXQL(s.Where); err != nil {
					return fmt.Errorf("picker.state %q where: %w", s.ID, err)
				}
			} else if !builtinStates[key] {
				return fmt.Errorf("picker.state %q must specify a non-empty where predicate", s.ID)
			}
			if s.Default {
				if prev := flagDefaultState[s.Target]; prev != "" {
					return fmt.Errorf("multiple default picker.state entries for target %q (%q and %q)", s.Target, prev, s.ID)
				}
				flagDefaultState[s.Target] = s.ID
			}
			setEnabled(enabledStates, s.Target, s.ID, true)
		} else {
			if s.Default {
				return fmt.Errorf("picker.state %q cannot be default when enabled = false", s.ID)
			}
			setEnabled(enabledStates, s.Target, s.ID, false)
		}
	}

	// Validate [[picker.group]].
	seenGroups := map[string]bool{}
	flagDefaultGroup := map[string]string{}
	for i := range p.Groups {
		g := &p.Groups[i]
		id, err := validatePickerID(fmt.Sprintf("picker.group[%d].id", i), g.ID)
		if err != nil {
			return err
		}
		g.ID = id
		target, err := normalizePickerTarget(g.Target, true)
		if err != nil {
			return fmt.Errorf("picker.group %q: %w", g.ID, err)
		}
		g.Target = target
		key := g.Target + "\x00" + g.ID
		if seenGroups[key] {
			return fmt.Errorf("duplicate picker.group %q for target %q", g.ID, g.Target)
		}
		seenGroups[key] = true

		label, err := validatePickerLabel(fmt.Sprintf("picker.group %q label", g.ID), g.Label)
		if err != nil {
			return err
		}
		g.Label = label

		for _, expr := range g.By {
			if strings.TrimSpace(expr) == "" {
				return fmt.Errorf("picker.group %q by contains an empty expression", g.ID)
			}
		}
		if len(g.By) > MaxPickerGroupDimensions {
			return fmt.Errorf("picker.group %q by exceeds maximum of %d dimensions", g.ID, MaxPickerGroupDimensions)
		}

		if g.IsEnabled() {
			if g.ID == PickerGroupNone && len(g.By) > 0 {
				return fmt.Errorf("picker.group %q cannot define by expressions", g.ID)
			}
			if len(g.By) > 0 {
				opts := parseOpts(g.Target == PickerTargetPanes)
				for idx, expr := range g.By {
					if _, err := axql.ValidateGroupExpr(g.Target, expr, opts); err != nil {
						return fmt.Errorf("picker.group %q by[%d]: %w", g.ID, idx, err)
					}
					if err := CheckStoredAXQL(expr); err != nil {
						return fmt.Errorf("picker.group %q by[%d]: %w", g.ID, idx, err)
					}
				}
			} else if !builtinGroups[key] {
				return fmt.Errorf("picker.group %q must specify at least one by expression", g.ID)
			}
			if g.Default {
				if prev := flagDefaultGroup[g.Target]; prev != "" {
					return fmt.Errorf("multiple default picker.group entries for target %q (%q and %q)", g.Target, prev, g.ID)
				}
				flagDefaultGroup[g.Target] = g.ID
			}
			setEnabled(enabledGroups, g.Target, g.ID, true)
		} else {
			if g.Default {
				return fmt.Errorf("picker.group %q cannot be default when enabled = false", g.ID)
			}
			setEnabled(enabledGroups, g.Target, g.ID, false)
		}
	}

	// Validate [[picker.panes]].
	seenPanes := map[string]bool{}
	flagDefaultPanes := ""
	for i := range p.Panes {
		pn := &p.Panes[i]
		id, err := validatePickerID(fmt.Sprintf("picker.panes[%d].id", i), pn.ID)
		if err != nil {
			return err
		}
		pn.ID = id
		if seenPanes[pn.ID] {
			return fmt.Errorf("duplicate picker.panes %q", pn.ID)
		}
		seenPanes[pn.ID] = true

		label, err := validatePickerLabel(fmt.Sprintf("picker.panes %q label", pn.ID), pn.Label)
		if err != nil {
			return err
		}
		pn.Label = label
		pn.Where = pickerSQL(pn.Where)

		if pn.IsEnabled() {
			if pn.ID == PickerPanesOff && pn.Where != "" {
				return fmt.Errorf("picker.panes %q cannot define a where predicate", pn.ID)
			}
			if pn.Where != "" {
				if err := axql.ValidatePredicate(PickerTargetPanes, pn.Where, parseOpts(true)); err != nil {
					return fmt.Errorf("picker.panes %q where: %w", pn.ID, err)
				}
				if err := CheckStoredAXQL(pn.Where); err != nil {
					return fmt.Errorf("picker.panes %q where: %w", pn.ID, err)
				}
			} else if !builtinPanes[pn.ID] {
				return fmt.Errorf("picker.panes %q must specify a non-empty where predicate", pn.ID)
			}
			if pn.Default {
				if flagDefaultPanes != "" {
					return fmt.Errorf("multiple default picker.panes entries (%q and %q)", flagDefaultPanes, pn.ID)
				}
				flagDefaultPanes = pn.ID
			}
			enabledPanes[pn.ID] = true
		} else {
			if pn.Default {
				return fmt.Errorf("picker.panes %q cannot be default when enabled = false", pn.ID)
			}
			delete(enabledPanes, pn.ID)
		}
	}

	// Validate [[picker.view]].
	seenViews := map[string]bool{}
	flagDefaultView := ""
	for i := range p.Views {
		v := &p.Views[i]
		id, err := validatePickerID(fmt.Sprintf("picker.view[%d].id", i), v.ID)
		if err != nil {
			return err
		}
		v.ID = id
		if seenViews[v.ID] {
			return fmt.Errorf("duplicate picker.view %q", v.ID)
		}
		seenViews[v.ID] = true

		label, err := validatePickerLabel(fmt.Sprintf("picker.view %q label", v.ID), v.Label)
		if err != nil {
			return err
		}
		v.Label = label
		v.Query = pickerSQL(v.Query)

		if v.IsEnabled() {
			if v.Query != "" {
				q, err := axql.ParseReadOnlySelect(v.Query, parseOpts(true))
				if err != nil {
					return fmt.Errorf("picker.view %q query: %w", v.ID, err)
				}
				if err := CheckStoredAXQL(v.Query); err != nil {
					return fmt.Errorf("picker.view %q query: %w", v.ID, err)
				}
				if q.RequiresTranscript() && slices.Contains(q.Sources(), PickerTargetPanes) {
					return fmt.Errorf("picker.view %q query: cannot combine picker-local panes with transcript entities", v.ID)
				}
			} else if !builtinViews[v.ID] {
				return fmt.Errorf("picker.view %q must specify a non-empty read-only SELECT query", v.ID)
			}
			if v.Default {
				if flagDefaultView != "" {
					return fmt.Errorf("multiple default picker.view entries (%q and %q)", flagDefaultView, v.ID)
				}
				flagDefaultView = v.ID
			}
			enabledViews[v.ID] = true
		} else {
			if v.Default {
				return fmt.Errorf("picker.view %q cannot be default when enabled = false", v.ID)
			}
			delete(enabledViews, v.ID)
		}
	}

	checkSingleDefault := func(field, topID, flagID string, allowed map[string]bool) error {
		if topID != "" && flagID != "" && topID != flagID {
			return fmt.Errorf("%s=%q conflicts with preset %q marked default = true", field, topID, flagID)
		}
		if topID != "" && !allowed[topID] {
			return fmt.Errorf("%s references unknown or disabled preset %q", field, topID)
		}
		return nil
	}
	if err := checkSingleDefault("picker.default_state", p.DefaultState, flagDefaultState[PickerTargetSessions], enabledStates[PickerTargetSessions]); err != nil {
		return err
	}
	if err := checkSingleDefault("picker.default_location_state", p.DefaultLocationState, flagDefaultState[PickerTargetLocations], enabledStates[PickerTargetLocations]); err != nil {
		return err
	}
	if err := checkSingleDefault("picker.default_group", p.DefaultGroup, flagDefaultGroup[PickerTargetSessions], enabledGroups[PickerTargetSessions]); err != nil {
		return err
	}
	if err := checkSingleDefault("picker.default_location_group", p.DefaultLocationGroup, flagDefaultGroup[PickerTargetLocations], enabledGroups[PickerTargetLocations]); err != nil {
		return err
	}
	if err := checkSingleDefault("picker.default_panes", p.DefaultPanes, flagDefaultPanes, enabledPanes); err != nil {
		return err
	}
	if err := checkSingleDefault("picker.default_view", p.DefaultView, flagDefaultView, enabledViews); err != nil {
		return err
	}

	if len(p.DefaultFilters) > 0 {
		seen := make(map[string]bool, len(p.DefaultFilters))
		cleaned := make([]string, 0, len(p.DefaultFilters))
		for _, raw := range p.DefaultFilters {
			id := strings.TrimSpace(raw)
			if id == "" {
				return fmt.Errorf("picker.default_filters must not contain an empty preset id")
			}
			if !enabledFilters[PickerTargetSessions][id] {
				return fmt.Errorf("picker.default_filters references unknown or disabled preset %q", id)
			}
			if seen[id] {
				return fmt.Errorf("picker.default_filters contains duplicate preset %q", id)
			}
			seen[id] = true
			cleaned = append(cleaned, id)
		}
		p.DefaultFilters = cleaned
	}

	return nil
}
