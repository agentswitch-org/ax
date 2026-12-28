package view

import (
	"reflect"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/models"
	"github.com/agentswitch-org/ax/internal/session"
	terminal "github.com/charmbracelet/x/ansi"
)

func TestRunColumnKeyAndDeprecatedGroupAlias(t *testing.T) {
	for _, key := range []string{"run", "group"} {
		cfg := config.Config{Columns: []string{key}}
		got := StripANSI(Columns(cfg, -1, -1, false))
		if got != "Run       │" {
			t.Errorf("columns=[%q]: header = %q, want %q", key, got, "Run       │")
		}
		if NumCols(cfg) != 1 {
			t.Errorf("columns=[%q]: NumCols = %d, want 1", key, NumCols(cfg))
		}
	}
	winCfg := config.Config{Columns: []string{"win"}}
	if got := StripANSI(Columns(winCfg, -1, -1, false)); got != "Location      │" {
		t.Errorf("columns=[win]: header = %q, want %q", got, "Location      │")
	}
}

func TestDefaultColumns(t *testing.T) {
	t.Setenv("ZELLIJ", "")
	for _, tmux := range []string{"", "socket,1,0"} {
		t.Run(tmux, func(t *testing.T) {
			t.Setenv("TMUX", tmux)
			want := []string{"harness", "name", "dir", "age", "ctx"}
			if tmux != "" {
				want = append(want, "win")
			}
			cfg := WithDefaultColumns(config.Config{})
			if !reflect.DeepEqual(cfg.Columns, want) {
				t.Fatalf("columns = %v, want %v", cfg.Columns, want)
			}
			var visible []string
			for _, c := range AllColumns(cfg) {
				if c.DefaultVisible {
					visible = append(visible, c.Key)
				}
			}
			if !reflect.DeepEqual(visible, want) {
				t.Fatalf("reset columns = %v, want %v", visible, want)
			}
			if ColumnKey(cfg, DefaultSortCol(cfg)) != "age" {
				t.Fatal("default sort must use conversation activity")
			}
		})
	}
}

func TestZellijDefaultWindowColumn(t *testing.T) {
	t.Setenv("TMUX", "")
	t.Setenv("ZELLIJ", "1")
	columns := WithDefaultColumns(config.Config{}).Columns
	if columns[len(columns)-1] != "win" {
		t.Fatalf("Zellij location column missing: %v", columns)
	}
}

func TestHarnessANSIClipping(t *testing.T) {
	for _, harness := range []string{"claude", "codex", "pi", "opencode"} {
		for _, store := range []string{"", "win", "wsl"} {
			s := session.Session{Details: session.Details{Harness: harness, Store: store}}
			c := registryByKey("harness")
			want := harnessBadgePlain(s)
			if len(want) > c.width {
				want = Clip(want, c.width)
			}
			if got := StripANSI(c.cell(s, models.DB{}, RowMeta{}, c.width, 0)); got != want {
				t.Fatalf("%s/%s: %q, want %q", harness, store, got, want)
			}
		}
	}
	for _, tc := range []struct {
		input string
		width int
		want  string
	}{
		{ANSI("38;5;114", "codex"), 3, "co…"},
		{ANSI("31", "界界界"), 4, "界…"},
		{ANSI("31", "codex"), 0, ""},
	} {
		if got := StripANSI(Clip(tc.input, tc.width)); got != tc.want {
			t.Fatalf("clip: %q, want %q", got, tc.want)
		}
		if got := Width(Pad(tc.input, tc.width)); got != tc.width {
			t.Fatalf("pad width %d, want %d", got, tc.width)
		}
	}
}

func TestSessionNameFallsBackToTitle(t *testing.T) {
	c := registryByKey("name")
	s := session.Session{Details: session.Details{Name: "Named session", Title: "Original prompt"}}
	if got := StripANSI(c.cell(s, models.DB{}, RowMeta{}, c.width, 0)); got != s.Name {
		t.Fatalf("name: %q", got)
	}
	s.Name = ""
	if got := StripANSI(c.cell(s, models.DB{}, RowMeta{}, c.width, 0)); got != s.Title {
		t.Fatalf("title: %q", got)
	}
}

func TestStripANSIHandlesHyperlinksAndCursorSequences(t *testing.T) {
	text := "before \x1b]8;;https://example.invalid\x1b\\link\x1b]8;;\x1b\\\x1b[2K after"
	if got := StripANSI(text); got != "before link after" {
		t.Fatalf("visible text = %q", got)
	}
}

func TestPadMaintainsCellWidth(t *testing.T) {
	for _, width := range []int{-1, 0, 1, 2, 3, 8} {
		got := Pad("\x1b[32m界界\x1b[0m", width)
		if Width(got) != max(width, 0) {
			t.Fatalf("Pad at width %d produced %d cells: %q", width, Width(got), got)
		}
	}
}

func TestFitKeepsConfiguredCharacterWidths(t *testing.T) {
	for _, text := range []string{"αβγ", "界界", "a\U0001f469\u200d\U0001f4bbZ", "e\u0301xy"} {
		for width := 0; width < 8; width++ {
			got := Fit("\x1b[31m"+text, width)
			want := terminal.Truncate(text, width, "")
			if StripANSI(got) != want || Width(got) > width {
				t.Fatalf("fit %q at %d cells = %q, want %q", text, width, got, want)
			}
		}
	}
}
