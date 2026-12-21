package uistate

import (
	"slices"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/view"
)

func TestUpdatePreservesUnpatchedFieldsAndSharesState(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	opened := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	initial := Prefs{
		LastSession: "sess-1",
		LastTargets: map[string]string{"tmux:default": "$1/@1"},
		Unread:      map[string]time.Time{"sess-1": opened},
		GroupBy:     "dir",
		Collapsed:   []string{"/work/a"},
	}
	if err := Save(initial); err != nil {
		t.Fatal(err)
	}
	layout := "side-by-side"
	locGroup := "host"
	sortCol := "yolo"
	sortDesc := false
	themeAuto := true
	themeRandom := true
	themeDark := "tokyo-night"
	themeLight := "light"
	cols := []view.ColumnPreference{
		{Key: "yolo", Visible: true, Width: 4},
		{Key: "name", Visible: true, Width: 30},
	}
	updated, err := Update(Patch{
		Layout:           &layout,
		LocationsGroupBy: &locGroup,
		SortCol:          &sortCol,
		SortDesc:         &sortDesc,
		WebThemeAuto:     &themeAuto,
		WebThemeRandom:   &themeRandom,
		WebThemeDark:     &themeDark,
		WebThemeLight:    &themeLight,
		Columns:          &cols,
	})
	if err != nil {
		t.Fatal(err)
	}
	reloaded := Load()
	if !Equal(updated, reloaded) {
		t.Fatalf("reloaded prefs differ: %+v vs %+v", reloaded, updated)
	}
	if reloaded.LastSession != "sess-1" || reloaded.LastTargets["tmux:default"] != "$1/@1" || !reloaded.Unread["sess-1"].Equal(opened) {
		t.Fatalf("unpatched TUI metadata lost: %+v", reloaded)
	}
	if reloaded.Layout != "side-by-side" || reloaded.LocationsGroupBy != "host" || reloaded.SortCol != "yolo" || reloaded.SortDesc == nil || *reloaded.SortDesc || !reloaded.WebThemeAuto || !reloaded.WebThemeRandom || reloaded.WebThemeDark != "tokyo-night" || reloaded.WebThemeLight != "light" {
		t.Fatalf("patched fields not persisted: %+v", reloaded)
	}
	if !slices.Equal(reloaded.Columns, cols) {
		t.Fatalf("columns = %+v, want %+v", reloaded.Columns, cols)
	}
	if reloaded.GroupBy != "dir" || !slices.Equal(reloaded.Collapsed, []string{"/work/a"}) {
		t.Fatalf("group state unexpectedly mutated: %+v", reloaded)
	}
	if err := SavePicker(Prefs{Layout: "stacked", GroupBy: "host"}); err != nil {
		t.Fatal(err)
	}
	afterPicker := Load()
	if !afterPicker.WebThemeAuto || !afterPicker.WebThemeRandom || afterPicker.WebThemeDark != "tokyo-night" || afterPicker.WebThemeLight != "light" {
		t.Fatalf("SavePicker erased web theme prefs: %+v", afterPicker)
	}
	if afterPicker.Layout != "stacked" || afterPicker.GroupBy != "host" {
		t.Fatalf("SavePicker failed to update picker fields: %+v", afterPicker)
	}
}

func TestCanonicalGroupByAndEffectivePrefs(t *testing.T) {
	for _, tc := range []struct {
		raw, want string
	}{
		{"", ""},
		{"none", ""},
		{"NONE", ""},
		{"win", "location"},
		{"location", "location"},
		{"group", "run"},
		{"run", "run"},
		{"status", "status"},
		{"lifecycle", "lifecycle"},
		{"activity", "activity"},
		{"effort", "effort"},
		{"yolo", "yolo"},
		{"archived", "archived"},
		{"mux", "mux"},
		{"tag:Team", "tag:Team"},
	} {
		if got := CanonicalGroupBy(tc.raw); got != tc.want {
			t.Fatalf("CanonicalGroupBy(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
	if got := (Prefs{}).EffectiveGroupBy(); got != "dir" {
		t.Fatalf("default EffectiveGroupBy = %q, want dir", got)
	}
	if got := (Prefs{GroupBy: "none"}).EffectiveGroupBy(); got != "" {
		t.Fatalf("EffectiveGroupBy(none) = %q, want empty", got)
	}
	if got := (Prefs{GroupBy: "win"}).EffectiveGroupBy(); got != "location" {
		t.Fatalf("EffectiveGroupBy(win) = %q, want location", got)
	}
	collapsed := (Prefs{GroupBy: "location", Collapsed: []string{"dev:1"}}).CollapsedFor("win")
	if !collapsed["dev:1"] {
		t.Fatalf("CollapsedFor(win) did not match persisted location group: %v", collapsed)
	}
}

func TestHideNonAgentPanesPersistenceAndEquality(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if p := Load(); p.HideNonAgentPanes {
		t.Fatalf("expected HideNonAgentPanes default false, got %+v", p)
	}
	hide := true
	updated, err := Update(Patch{HideNonAgentPanes: &hide})
	if err != nil {
		t.Fatal(err)
	}
	if !updated.HideNonAgentPanes {
		t.Fatalf("Update did not set HideNonAgentPanes=true: %+v", updated)
	}
	if reloaded := Load(); !reloaded.HideNonAgentPanes || !Equal(updated, reloaded) {
		t.Fatalf("Reloaded HideNonAgentPanes mismatch: %+v vs %+v", reloaded, updated)
	}
	if Equal(Prefs{HideNonAgentPanes: true}, Prefs{HideNonAgentPanes: false}) {
		t.Fatal("Equal failed to detect HideNonAgentPanes difference")
	}
}
