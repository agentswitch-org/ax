package view

import (
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestWinTarget(t *testing.T) {
	cases := []struct {
		name string
		loc  string
		w    int
		want string
	}{
		{"empty", "", 14, ""},
		{"pane dropped", "main:5.0", 14, "main:5"},
		{"pane dropped, multi-digit window", "work:12.1", 14, "work:12"},
		{"run session fits", "ax_812d2aed:0.0", 14, "ax_812d2aed:0"},
		{"long session trims left, keeps index", "ax_agentswitch:1.0", 14, "…agentswitch:1"},
		{"no pane suffix", "main:3", 14, "main:3"},
		{"index survives even in a narrow column", "ax_agentswitch:7.0", 6, "…tch:7"},
	}
	for _, c := range cases {
		if got := winTarget(c.loc, c.w); got != c.want {
			t.Errorf("%s: winTarget(%q, %d) = %q, want %q", c.name, c.loc, c.w, got, c.want)
		}
		if Width(winTarget(c.loc, c.w)) > c.w {
			t.Errorf("%s: winTarget(%q, %d) = %q overflows width %d", c.name, c.loc, c.w, winTarget(c.loc, c.w), c.w)
		}
	}
}

func TestWinColumnRendersJumpTarget(t *testing.T) {
	col := columnByKey(t, "win")
	got := StripANSI(col.cell(session.Session{}, nil, RowMeta{Locator: "ax_812d2aed:2.0"}, col.width, 0))
	if got != "ax_812d2aed:2" {
		t.Fatalf("WIN cell = %q, want %q", got, "ax_812d2aed:2")
	}
}

func TestRexTargetColumn(t *testing.T) {
	cfg := config.Config{Columns: []string{"win"}}
	a := session.Session{Details: session.Details{ID: "a"}}
	b := session.Session{Details: session.Details{ID: "b"}}
	meta := map[string]RowMeta{
		a.ID: {Mux: "rex", Locator: "rex:block:0001", LocationPath: "Work:team / Review.v2"},
		b.ID: {Mux: "rex", Locator: "block:9999", LocationPath: "Basin / Dock"},
	}
	rows := []session.Session{a, b}
	Sort(cfg, rows, nil, 0, false, meta)
	if rows[0].ID != b.ID {
		t.Fatal("Target sorted by block instead of path")
	}
	for _, s := range rows {
		m := meta[s.ID]
		if got := ColumnFilterText(cfg, nil, s, m, 0); got != m.LocationPath {
			t.Errorf("filter = %q, want full path %q", got, m.LocationPath)
		}
		if got := ColumnNaturalWidth(cfg, nil, s, m, 0); got != Width(m.LocationPath) {
			t.Errorf("auto-fit width = %d for %q", got, m.LocationPath)
		}
	}
	for _, tc := range []struct {
		m    RowMeta
		w    int
		want string
	}{
		{meta[a.ID], 90, "Work:team / Review.v2"},
		{meta[b.ID], 14, "Basin / Dock"},
		{RowMeta{Mux: "rex", LocationPath: "Basin / Dock #2"}, 14, "Bas… / Dock #2"},
		{RowMeta{Mux: "rex", LocationPath: "Basin / Dock #2"}, 8, "…Dock #2"},
		{RowMeta{Mux: "rex", Locator: "block:123"}, 14, "block:123"},
		{RowMeta{Mux: "tmux", Locator: "work:9.1", LocationPath: "work / review"}, 14, "work:9"},
	} {
		cfg.ColWidths = map[string]int{"win": tc.w}
		if got := StripANSI(Row(cfg, nil, a, tc.m, 0)); got != tc.want {
			t.Errorf("width %d: got %q, want %q", tc.w, got, tc.want)
		}
	}
	for w := 1; w <= 20; w++ {
		if got := rexTarget("工作區 / 開發版本 #2", w); Width(got) > w {
			t.Fatalf("%q overflows %d cells", got, w)
		}
	}
}

func columnByKey(t *testing.T, key string) column {
	t.Helper()
	for _, c := range registry {
		if c.key == key {
			return c
		}
	}
	t.Fatalf("no %q column in registry", key)
	return column{}
}
