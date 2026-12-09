package view

import (
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/build"
	"github.com/agentswitch-org/ax/internal/keys"
)

func helpBoxLines(out string) []string {
	var box []string
	for _, l := range strings.Split(out, "\n") {
		s := StripANSI(l)
		t := strings.TrimLeft(s, " ")
		if strings.HasPrefix(t, "║") || strings.HasPrefix(t, "╔") ||
			strings.HasPrefix(t, "╚") || strings.HasPrefix(t, "╠") {
			box = append(box, t)
		}
	}
	return box
}

func TestHelpFrameFits(t *testing.T) {
	km := keys.Build[[]string](nil)

	for _, cols := range []int{200, 160, 120, 100, 90, 70, 64, 50, 40} {
		out := Help(km, 60, cols)
		box := helpBoxLines(out)
		if len(box) == 0 {
			t.Fatalf("cols=%d: no box rendered", cols)
		}
		want := Width(box[0])
		for i, l := range box {
			if w := Width(l); w != want {
				t.Errorf("cols=%d line %d width %d, want %d (ragged frame): %q", cols, i, w, want, l)
			}
		}
		if cols >= 64 && want > cols {
			t.Errorf("cols=%d: box width %d exceeds terminal width", cols, want)
		}
	}
}

func TestHelpShowsEveryBinding(t *testing.T) {
	km := keys.Build[[]string](nil)
	out := StripANSI(Help(km, 60, 200))
	for _, d := range keys.Defs {
		if len(km.Keys(d.Action)) == 0 {
			if strings.Contains(out, d.Desc) {
				t.Errorf("keyless action %s should not render a row, but %q appears", d.Action, d.Desc)
			}
			continue
		}
		if !strings.Contains(out, d.Desc) {
			t.Errorf("missing description for %s: %q", d.Action, d.Desc)
		}
		for _, k := range km.Keys(d.Action) {
			if !strings.Contains(out, k) {
				t.Errorf("missing key %q for %s", k, d.Action)
			}
		}
	}
	for _, s := range []string{"enter", "esc", "MOVE", "PREVIEW", "SESSION", "QUIT",
		"agentswitch", "support@agentswitch.org"} {
		if !strings.Contains(out, s) {
			t.Errorf("expected %q in help output", s)
		}
	}
}

func TestHelpKeyColumnAligned(t *testing.T) {
	km := keys.Build[[]string](nil)
	out := Help(km, 60, 200)

	probes := map[string]string{
		"detach the attached window": "w",
		"open a window and reattach": "o",
		"resume the session with no": "e",
		"stop the selected sessions": "x",
	}
	col := -1
	for _, l := range strings.Split(StripANSI(out), "\n") {
		for desc := range probes {
			if idx := strings.Index(l, desc); idx >= 0 {
				if col == -1 {
					col = idx
				} else if idx != col {
					t.Errorf("description %q starts at col %d, want %d (ragged): %q", desc, idx, col, l)
				}
			}
		}
	}
	if col == -1 {
		t.Fatal("probe descriptions not found")
	}
}

func TestHelpNarrowDropsBanner(t *testing.T) {
	km := keys.Build[[]string](nil)
	narrow := StripANSI(Help(km, 70, 70))
	if strings.Contains(narrow, "agentswitch  ·  "+build.Display()) {
		t.Error("banner subtitle should be dropped on a narrow terminal")
	}
	wide := StripANSI(Help(km, 70, 200))
	if !strings.Contains(wide, "agentswitch  ·  "+build.Display()) {
		t.Error("banner subtitle should be present on a wide terminal")
	}
}
