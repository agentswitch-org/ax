package view

import (
	"slices"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
)

func TestResolveSpinWidth(t *testing.T) {
	visible := true
	cfg := config.Config{ColumnDefaults: []config.ColumnDefault{{Key: "spin", Visible: &visible}}}
	for _, tc := range []struct {
		prefs []ColumnPreference
		want  int
	}{
		{nil, 1},
		{[]ColumnPreference{{Key: " Spin ", Visible: true, Width: 1}}, 1},
		{[]ColumnPreference{{Key: "spin", Visible: true, Width: 3}}, 3},
		{[]ColumnPreference{{Key: "spin", Visible: true, Width: 300}}, ColumnWidthMax},
	} {
		cols, widths := ResolveColumns(cfg, tc.prefs, false)
		if !slices.Contains(cols, "spin") || widths["spin"] != tc.want {
			t.Errorf("prefs %v: columns %v, spin width %d, want %d", tc.prefs, cols, widths["spin"], tc.want)
		}
	}
}

func TestResolveColumns(t *testing.T) {
	t.Setenv("TMUX", "")
	t.Setenv("ZELLIJ", "")
	yes, no := true, false
	cfg := config.Config{Columns: []string{" Updated ", "group", "tag:Role"}}
	cols, widths := ResolveColumns(cfg, nil, true)
	if !slices.Equal(cols, []string{"host", "age", "run", "tag:role"}) || widths != nil || cfg.Columns[0] != " Updated " {
		t.Fatalf("plain columns: %v widths %v, input %v", cols, widths, cfg.Columns)
	}
	cfg.ColumnDefaults = []config.ColumnDefault{
		{Key: "status", Visible: &yes, Width: 1},
		{Key: "tag:team", Width: 300},
		{Key: "dir", Visible: &no},
		{Key: "host", Width: 12},
		{Key: "updated", Width: 12},
		{Key: "age", Width: 15},
	}
	cols, widths = ResolveColumns(cfg, nil, true)
	want := []string{"host", "status", "tag:team", "age", "harness", "name", "ctx", "tag:role"}
	if !slices.Equal(cols, want) || widths["status"] != 2 || widths["tag:team"] != 240 || widths["host"] != 12 || widths["age"] != 15 {
		t.Fatalf("preset columns: %v widths %v", cols, widths)
	}
	cfg.ColumnDefaults[3].Visible = &no
	if cols, _ := ResolveColumns(cfg, nil, true); slices.Contains(cols, "host") {
		t.Fatal("explicitly hidden host is visible", cols)
	}
	prefs := []ColumnPreference{
		{Key: " tag:Owner ", Visible: true, Width: 0},
		{Key: "group", Visible: true, Width: 400},
		{Key: "run", Visible: false, Width: 7},
		{Key: "harness", Visible: false, Width: 1},
		{Key: "unknown", Visible: true},
	}
	cols, widths = ResolveColumns(cfg, prefs, true)
	want = []string{"host", "tag:owner", "run", "name", "dir", "age", "ctx", "tag:role", "tag:team"}
	if !slices.Equal(cols, want) || widths["tag:owner"] != 14 || widths["run"] != 240 || widths["harness"] != 2 || widths["age"] != 9 {
		t.Fatalf("saved columns: %v widths %v", cols, widths)
	}
	prefs = append(prefs, ColumnPreference{Key: "HOST", Visible: false, Width: 15})
	cols, widths = ResolveColumns(cfg, prefs, true)
	if !slices.Equal(cols, want[1:]) || widths["host"] != 15 || prefs[0].Key != " tag:Owner " {
		t.Fatalf("hidden host: %v widths %v, input %v", cols, widths, prefs)
	}
}
