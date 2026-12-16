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
