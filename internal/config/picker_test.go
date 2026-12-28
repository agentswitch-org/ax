package config

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
)

func TestPickerBuiltinsAllCompileAgainstAXQL(t *testing.T) {
	opts := axql.ParseOptions{}
	paneOpts := axql.ParseOptions{AllowLocalPanes: true}

	for _, s := range BuiltinPickerStates() {
		if !ValidPickerPresetID(s.ID) {
			t.Errorf("builtin state invalid ID %q", s.ID)
		}
		if s.Where != "" {
			if err := axql.ValidatePredicate(s.Target, s.Where, opts); err != nil {
				t.Errorf("builtin state %s/%s invalid predicate %q: %v", s.Target, s.ID, s.Where, err)
			}
		}
	}
	for _, f := range BuiltinPickerFilters() {
		if !ValidPickerPresetID(f.ID) {
			t.Errorf("builtin filter invalid ID %q", f.ID)
		}
		if err := axql.ValidatePredicate(f.Target, f.Where, opts); err != nil {
			t.Errorf("builtin filter %s/%s invalid predicate %q: %v", f.Target, f.ID, f.Where, err)
		}
	}
	for _, g := range BuiltinPickerGroups() {
		if !ValidPickerPresetID(g.ID) {
			t.Errorf("builtin group invalid ID %q", g.ID)
		}
		for i, expr := range g.By {
			if _, err := axql.ValidateGroupExpr(g.Target, expr, opts); err != nil {
				t.Errorf("builtin group %s/%s by[%d] %q invalid: %v", g.Target, g.ID, i, expr, err)
			}
		}
	}
	for _, pn := range BuiltinPickerPanes() {
		if !ValidPickerPresetID(pn.ID) {
			t.Errorf("builtin panes invalid ID %q", pn.ID)
		}
		if !pn.Disabled {
			if err := axql.ValidatePredicate(PickerTargetPanes, pn.Where, paneOpts); err != nil {
				t.Errorf("builtin panes %s invalid predicate %q: %v", pn.ID, pn.Where, err)
			}
		}
	}
	for _, v := range BuiltinPickerViews() {
		if !ValidPickerPresetID(v.ID) {
			t.Errorf("builtin view invalid ID %q", v.ID)
		}
		q, err := axql.ParseReadOnlySelect(v.Query, paneOpts)
		if err != nil {
			t.Errorf("builtin view %s invalid query: %v", v.ID, err)
			continue
		}
		if q.RequiresTranscript() {
			t.Errorf("builtin view %s must not require transcripts", v.ID)
		}
	}
}

func TestLoadPickerPresetsValidTOML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	data := `
auto_stores = false

[axql]
max_result_rows = 2000

[picker]
default_state = "needs_you"
default_group = "host_dir"
default_panes = "editors"
default_location_state = "live"
default_location_group = "loc_host_mux"
default_filters = ["claude"]
default_view = "busy_hosts"

[[picker.filter]]
id = "claude"
label = "Claude"
set = "harness"
where = "harness = 'claude'"

[[picker.filter]]
id = "codex"
label = "Codex"
set = "harness"
where = "harness = 'codex'"

[[picker.filter]]
id = "tmux_locs"
label = "tmux Locations"
target = "locations"
where = "mux = 'tmux' AND live = true"
default = true

[[picker.state]]
id = "needs_you"
label = "Action Needed"

[[picker.state]]
id = "recent_work"
label = "Recent Work"
where = "live = true AND archived = false AND updated_timestamp >= AGO('24h')"
include_panes = true

[[picker.state]]
id = "archived"
enabled = false

[[picker.group]]
id = "host_dir"
label = "Host / Directory"
by = ["COALESCE(host, 'local')", "dir"]

[[picker.group]]
id = "single_harness"
label = "Harness Only"
by = "harness"

[[picker.group]]
id = "loc_host_mux"
label = "Host / Mux"
target = "locations"
by = ["COALESCE(host, 'local')", "mux"]

[[picker.panes]]
id = "editors"
label = "Editors"
where = "process IN ('nvim', 'vim', 'helix')"

[[picker.view]]
id = "busy_hosts"
label = "Busy Hosts"
query = "SELECT name, status, live_session_count, session_count FROM host_summary ORDER BY live_session_count DESC LIMIT 50"
`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", path)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if cfg.Picker.DefaultState != "needs_you" || cfg.Picker.DefaultGroup != "host_dir" || cfg.Picker.DefaultPanes != "editors" || cfg.Picker.DefaultView != "busy_hosts" {
		t.Fatalf("defaults mismatch: %+v", cfg.Picker)
	}
	if len(cfg.Picker.Filters) != 3 || cfg.Picker.Filters[0].Target != PickerTargetSessions || cfg.Picker.Filters[2].Target != PickerTargetLocations {
		t.Fatalf("filters mismatch: %+v", cfg.Picker.Filters)
	}
	if !slices.Equal(cfg.Picker.Groups[0].By, StringList{"COALESCE(host, 'local')", "dir"}) ||
		!slices.Equal(cfg.Picker.Groups[1].By, StringList{"harness"}) {
		t.Fatalf("group By mismatch: %+v", cfg.Picker.Groups)
	}
}

func TestPickerPresetsPreserveEscapedTrailingSpace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	const data = `
[[picker.filter]]
id = "suffix"
where = 'description LIKE %foo\ '
[[picker.state]]
id = "suffix"
where = 'description LIKE %foo\ '
[[picker.panes]]
id = "suffix"
where = 'title LIKE %foo\ '
[[picker.view]]
id = "suffix"
query = 'SELECT id FROM sessions WHERE description LIKE %foo\ '
`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", path)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.Picker
	for _, s := range []string{p.Filters[0].Where, p.States[0].Where, p.Panes[0].Where, p.Views[0].Query} {
		if !strings.HasSuffix(s, `%foo\ `) {
			t.Errorf("lost escaped space: %q", s)
		}
	}
}

func TestPickerStoredPatternReview(t *testing.T) {
	const pattern = "name NOT LIKE 'a_b'"
	for _, pc := range []PickerConfig{
		{States: []PickerStatePreset{{ID: "old", Where: pattern, Default: true}}},
		{Filters: []PickerFilterPreset{{ID: "old", Where: pattern, Default: true}}},
		{Groups: []PickerGroupPreset{{ID: "old", By: StringList{pattern}}}},
		{Panes: []PickerPanesPreset{{ID: "old", Where: "title ILIKE '%old%'"}}},
		{Views: []PickerViewPreset{{ID: "old", Query: "SELECT id FROM sessions WHERE " + pattern, Default: true}}},
	} {
		if err := pc.Validate(AXQLConfig{}); err == nil || !strings.Contains(err.Error(), "ESCAPE") {
			t.Fatalf("preset was not held for review: %+v: %v", pc, err)
		}
	}
	for _, where := range []string{"name = 'a_b'", "name LIKE 'a!_b' ESCAPE '!'", "/* ax:sqlite */ " + pattern, "name LIKE %term%"} {
		pc := PickerConfig{Filters: []PickerFilterPreset{{ID: "reviewed", Where: where}}}
		if err := pc.Validate(AXQLConfig{}); err != nil {
			t.Fatalf("reviewed predicate %s: %v", where, err)
		}
	}
}

func TestLoadPickerPresetsRejectInvalidConfigs(t *testing.T) {
	cases := []struct {
		name    string
		toml    string
		wantErr string
	}{
		{
			name: "mutation in view",
			toml: `
[[picker.view]]
id = "nuke"
query = "UPDATE sessions SET status = 'archived'"
`,
			wantErr: "SELECT",
		},
		{
			name: "create location in view",
			toml: `
[[picker.view]]
id = "mk"
query = "CREATE LOCATION 'foo'"
`,
			wantErr: "SELECT",
		},
		{
			name: "stacked statements in view",
			toml: `
[[picker.view]]
id = "stack"
query = "SELECT id FROM sessions; UPDATE sessions SET status = 'archived'"
`,
			wantErr: "single",
		},
		{
			name: "parser bypass in filter where",
			toml: `
[[picker.filter]]
id = "bypass"
where = "live = true) OR (true"
`,
			wantErr: "trailing",
		},
		{
			name: "aggregate in group by",
			toml: `
[[picker.group]]
id = "agg"
by = ["COUNT(*)"]
`,
			wantErr: "aggregate",
		},
		{
			name: "window in group by",
			toml: `
[[picker.group]]
id = "win"
by = ["ROW_NUMBER() OVER (ORDER BY id)"]
`,
			wantErr: "window",
		},
		{
			name: "command body field in panes",
			toml: `
[[picker.panes]]
id = "leak"
where = "start LIKE %secret%"
`,
			wantErr: "unknown field",
		},
		{
			name: "panes target disallowed on state",
			toml: `
[[picker.state]]
id = "bad"
target = "panes"
where = "live = true"
`,
			wantErr: "target must be one of",
		},
		{
			name: "view exceeds axql max_result_rows",
			toml: `
[axql]
max_result_rows = 100

[[picker.view]]
id = "too_big"
query = "SELECT id FROM sessions LIMIT 500"
`,
			wantErr: "LIMIT",
		},
		{
			name: "duplicate id same target",
			toml: `
[[picker.filter]]
id = "dup"
where = "live = true"

[[picker.filter]]
id = "dup"
where = "yolo = true"
`,
			wantErr: "duplicate picker.filter",
		},
		{
			name: "conflicting defaults",
			toml: `
[picker]
default_state = "working"

[[picker.state]]
id = "needs_you"
default = true
`,
			wantErr: "conflicts",
		},
		{
			name: "default references disabled builtin",
			toml: `
[picker]
default_state = "archived"

[[picker.state]]
id = "archived"
enabled = false
`,
			wantErr: "unknown or disabled",
		},
		{
			name: "default_filters references unknown id",
			toml: `
[picker]
default_filters = ["nonexistent"]
`,
			wantErr: "unknown or disabled",
		},
		{
			name: "custom none group cannot set by",
			toml: `
[[picker.group]]
id = "none"
by = ["dir"]
`,
			wantErr: "cannot define by",
		},
		{
			name: "panes off builtin cannot set where",
			toml: `
[[picker.panes]]
id = "off"
where = "shell = false"
`,
			wantErr: "cannot define a where",
		},
		{
			name: "invalid id uppercase",
			toml: `
[[picker.filter]]
id = "BadID"
where = "live = true"
`,
			wantErr: "lowercase ASCII",
		},
		{
			name: "panes combined with messages in view",
			toml: `
[[picker.view]]
id = "pane_msgs"
query = "SELECT p.process, m.content FROM panes p JOIN session_locations sl ON sl.location_id = p.location_id JOIN messages m ON m.session_id = sl.session_id"
`,
			wantErr: "cannot combine picker-local panes with transcript",
		},
		{
			name: "panes combined with session_activity in view",
			toml: `
[[picker.view]]
id = "pane_act"
query = "SELECT p.process, a.last_user_message FROM panes p JOIN session_locations sl ON sl.location_id = p.location_id JOIN session_activity a ON a.id = sl.session_id"
`,
			wantErr: "cannot combine picker-local panes with transcript",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte("auto_stores = false\n"+tc.toml), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("AX_CONFIG", path)
			_, err := Load()
			if err == nil {
				t.Fatalf("Load() succeeded, want error containing %q", tc.wantErr)
			}
			if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.wantErr)) {
				t.Fatalf("Load() error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestPickerSubagentLabelPredicateIgnoresEmptyParentValue(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	snap, err := axql.NewSnapshot(axql.SnapshotInput{
		Now: now,
		Sessions: []axql.Row{
			{axql.SessionFieldID: "empty-first", axql.SessionFieldStatus: "idle", axql.SessionFieldArchived: false, axql.SessionFieldSubagent: false, axql.SessionFieldLabels: "ax.parent= env=prod"},
			{axql.SessionFieldID: "empty-mid", axql.SessionFieldStatus: "idle", axql.SessionFieldArchived: false, axql.SessionFieldSubagent: false, axql.SessionFieldLabels: "project=ax ax.parent= env=prod"},
			{axql.SessionFieldID: "empty-end", axql.SessionFieldStatus: "idle", axql.SessionFieldArchived: false, axql.SessionFieldSubagent: false, axql.SessionFieldLabels: "project=ax ax.parent="},
			{axql.SessionFieldID: "real-first", axql.SessionFieldStatus: "idle", axql.SessionFieldArchived: false, axql.SessionFieldSubagent: false, axql.SessionFieldLabels: "ax.parent=parent-1 env=prod"},
			{axql.SessionFieldID: "real-mid", axql.SessionFieldStatus: "idle", axql.SessionFieldArchived: false, axql.SessionFieldSubagent: false, axql.SessionFieldLabels: "project=ax ax.parent=parent-1"},
			{axql.SessionFieldID: "flag-sub", axql.SessionFieldStatus: "idle", axql.SessionFieldArchived: false, axql.SessionFieldSubagent: true},
		},
	})
	if err != nil {
		t.Fatalf("NewSnapshot: %v", err)
	}

	runIDs := func(where string) []string {
		t.Helper()
		q, err := axql.ComposeSelect(axql.SelectComposition{
			Entity:      axql.EntitySessions,
			WhereGroups: []axql.PredicateGroup{{Predicates: []string{where}}},
		}, axql.ParseOptions{})
		if err != nil {
			t.Fatalf("ComposeSelect(%q): %v", where, err)
		}
		res, err := axql.Run(context.Background(), snap, q, axql.RunOptions{Now: now})
		if err != nil {
			t.Fatalf("Run(%q): %v", where, err)
		}
		ids := make([]string, len(res.Rows))
		for i, r := range res.Rows {
			ids[i] = r.SourceKey
		}
		return ids
	}

	if got := runIDs(pickerSubagentExpr); !slices.Equal(got, []string{"real-first", "real-mid", "flag-sub"}) {
		t.Fatalf("pickerSubagentExpr = %v, want [real-first real-mid flag-sub]", got)
	}
	if got := runIDs(pickerTopLevelExpr); !slices.Equal(got, []string{"empty-first", "empty-mid", "empty-end"}) {
		t.Fatalf("pickerTopLevelExpr = %v, want [empty-first empty-mid empty-end]", got)
	}
}
