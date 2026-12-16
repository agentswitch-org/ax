package view

import (
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/models"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
)

func TestLargeBadgeCentersAcrossCellBoundary(t *testing.T) {
	for w := 1; w <= 8; w++ {
		cfg := config.Config{Columns: []string{"yolo"}, ColWidths: map[string]int{"yolo": w}, LargeSkullFont: true}
		r := StripANSI(Row(cfg, nil, session.Session{}, RowMeta{Runtime: state.Runtime{Yolo: true}}, 0))
		l := len(r) - len(strings.TrimLeft(r, " "))
		right := len(r) - len(strings.TrimRight(r, " "))
		if l != right || Width(r) != w || (w == 1) != (r == yoloSkull) {
			t.Fatalf("width %d: %q left=%d right=%d display=%d", w, r, l, right, Width(r))
		}
		head := StripANSI(Columns(cfg, -1, -1, false))
		if head != Pad("YOLO", w)+"│" || strings.Contains(head, yoloSkull) {
			t.Fatalf("width %d: unexpected header %q", w, head)
		}
	}
}

func TestYOLOSkullCenteredAtCellWidth(t *testing.T) {
	for width, want := range map[int]string{1: "☠︎", 2: "☠︎ ", 3: " ☠︎ ", 4: " ☠︎  ", 7: "   ☠︎   "} {
		cfg := config.Config{Columns: []string{"yolo"}, ColWidths: map[string]int{"yolo": width}}
		if head := StripANSI(Columns(cfg, -1, -1, false)); head != Pad("YOLO", width)+"│" {
			t.Fatalf("header width %d = %q, want %q", width, head, Pad("YOLO", width)+"│")
		}
		got := StripANSI(Row(cfg, nil, session.Session{}, RowMeta{Runtime: state.Runtime{Yolo: true}}, 0))
		if got != want || Width(got) != width {
			t.Fatalf("width %d: %q (%d)", width, got, Width(got))
		}
	}
}

func TestYoloIconPresetsCenterCleanly(t *testing.T) {
	cases := []struct {
		setting string
		width   int
		want    string
	}{
		{"nerd", 3, " " + yoloSkullNerd + " "},
		{"nerd", 4, " " + yoloSkullNerd + "  "},
		{"skull", 3, " " + yoloSkullAlt + " "},
		{"plain", 3, " " + yoloSkull + " "},
		{"*", 3, " * "},
	}
	for _, tc := range cases {
		cfg := config.Config{Columns: []string{"yolo"}, ColWidths: map[string]int{"yolo": tc.width}, YoloIcon: tc.setting}
		got := StripANSI(Row(cfg, nil, session.Session{}, RowMeta{Runtime: state.Runtime{Yolo: true}}, 0))
		if got != tc.want || Width(got) != tc.width {
			t.Errorf("yolo_icon=%q width=%d: got %q (w=%d), want %q", tc.setting, tc.width, got, Width(got), tc.want)
		}
	}
}

func TestYoloPendingBlinksAcrossFramesAndLocksSteady(t *testing.T) {
	for _, large := range []bool{false, true} {
		cfg := config.Config{Columns: []string{"yolo"}, ColWidths: map[string]int{"yolo": 4}, LargeSkullFont: large}
		pending := RowMeta{Runtime: state.Runtime{Yolo: false, YoloPending: "on"}}
		bright := Row(cfg, nil, session.Session{}, pending, 0)
		dim := Row(cfg, nil, session.Session{}, pending, 4)
		if !strings.Contains(bright, "\x1b[1;93m") || !strings.Contains(dim, "\x1b[2;33m") || bright == dim {
			t.Fatalf("large=%v expected blinking ANSI states: bright=%q dim=%q", large, bright, dim)
		}
		steady := RowMeta{Runtime: state.Runtime{Yolo: true}}
		s0 := Row(cfg, nil, session.Session{}, steady, 0)
		s4 := Row(cfg, nil, session.Session{}, steady, 4)
		if s0 != s4 || !strings.Contains(s0, "\x1b[1;93m") {
			t.Fatalf("large=%v expected steady YOLO ANSI: s0=%q s4=%q", large, s0, s4)
		}
	}
}

func TestContextColumnsKeepTheirFormat(t *testing.T) {
	db := models.DB{"m": {Context: 8000}}
	cfg := config.Config{Columns: []string{"ctx", "ctx_ratio"}}
	for _, tc := range []struct {
		model, screen string
		used, limit   int
		pct, ratio    string
	}{
		{"m", "", 4000, 0, "50%", "4K/8K"},
		{"m", "", 21000, 128000, "16%", "21K/128K"},
		{"m", "", 23642, 128000, "18%", "24K/128K"},
		{"", "", 999, 1000, "100%", "999/1K"},
		{"", "", 1099, 1000000, "0%", "1K/1M"},
		{"", "", 1000000, 1000000, "100%", "1M/1M"},
		{"", "37.5%/272k", 0, 0, "38%", "102K/272K"},
		{"", "0%/272k", 0, 0, "0%", "0K/272K"},
		{"", "16.4%/128K", 0, 0, "16%", "21K/128K"},
		{"", "24%/1.5M", 0, 0, "24%", "360K/1500K"},
		{"", "75%/unknown", 0, 0, "75%", ""},
		{"m", "37.5%/272k", 4000, 16000, "38%", "102K/272K"},
		{"m", "?/272k", 4000, 0, "1%", "4K/272K"},
		{"", "?/272k", 0, 0, "", ""},
		{"", "", 4000, 0, "", ""},
		{"m", "", 0, 0, "", ""},
		{"", "", 0, 0, "", ""},
	} {
		s := session.Session{Details: session.Details{Model: tc.model, CtxTok: tc.used, CtxWindow: tc.limit}}
		m := RowMeta{ScreenContext: tc.screen}
		for i, want := range []string{tc.pct, tc.ratio} {
			c := columnAt(cfg, i)
			for _, width := range []int{4, c.width, 32} {
				expected := want
				if len(want) > width {
					expected = ""
				}
				if got := StripANSI(c.cell(s, db, m, width, 0)); got != expected {
					t.Errorf("%+v, %s width %d: got %q, want %q", tc, c.key, width, got, expected)
				}
			}
			if got := ColumnFilterText(cfg, db, s, m, i); got != want || ColumnNaturalWidth(cfg, db, s, m, i) != len(want) {
				t.Errorf("%+v, %s: filter %q or auto-fit disagrees with %q", tc, c.key, got, want)
			}
		}
	}
}

func TestContextColumnSortUsesAvailableFractions(t *testing.T) {
	cfg := config.Config{Columns: []string{"ctx", "ctx_ratio"}}
	meta := map[string]RowMeta{"pi": {ScreenContext: "75%"}}
	for col, want := range []string{"pi small large", "small large pi"} {
		rows := []session.Session{
			{Details: session.Details{ID: "large", CtxTok: 10000, CtxWindow: 100000}},
			{Details: session.Details{ID: "small", CtxTok: 500, CtxWindow: 1000}},
			{Details: session.Details{ID: "pi"}},
		}
		Sort(cfg, rows, nil, col, true, meta)
		if got := rows[0].ID + " " + rows[1].ID + " " + rows[2].ID; got != want {
			t.Errorf("%s: %s, want %s", ColumnKey(cfg, col), got, want)
		}
	}
}

func TestPreviewContextOmitsUnavailableMeasurements(t *testing.T) {
	s := session.Session{Details: session.Details{Harness: "pi", CtxTok: 4000}}
	if got := StripANSI(previewHeader(s, nil)); strings.Contains(got, "ctx ") {
		t.Fatalf("incomplete context in preview: %q", got)
	}
	s.CtxWindow = 8000
	if got := StripANSI(previewHeader(s, nil)); !strings.Contains(got, "ctx 50%") {
		t.Fatalf("missing context percent in preview: %q", got)
	}
}

func TestContextAndCostResolveEffortSuffixedAntigravityModels(t *testing.T) {
	db := models.DB{
		"gemini-4-neon": {Context: 1048576, Input: 3, Output: 15, CacheRead: 0.15},
	}
	s := session.Session{
		Details: session.Details{
			Harness:    "agy",
			Model:      "gemini-4-neon-xhigh",
			InTok:      100000,
			OutTok:     20000,
			CacheReadT: 400000,
			CtxTok:     500000,
		},
	}
	pct, limit, ok := ContextUsage(s, db, RowMeta{})
	if !ok || pct != 48 || limit != 1048576 {
		t.Fatalf("ContextUsage = (%d, %d, %v), want (48, 1048576, true)", pct, limit, ok)
	}
	cfg := config.Config{Columns: []string{"ctx", "ctx_ratio"}}
	if got := StripANSI(columnAt(cfg, 0).cell(s, db, RowMeta{}, 8, 0)); got != "48%" {
		t.Fatalf("ctx cell = %q, want 48%%", got)
	}
	if got := StripANSI(columnAt(cfg, 1).cell(s, db, RowMeta{}, 16, 0)); got != "500K/1049K" {
		t.Fatalf("ctx_ratio cell = %q, want 500K/1049K", got)
	}
	if got := Cost(s, db); got <= 0 {
		t.Fatalf("Cost = %v, want > 0", got)
	}
}
