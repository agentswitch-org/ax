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
		if strings.HasPrefix(t, "│") || strings.HasPrefix(t, "╭") ||
			strings.HasPrefix(t, "╰") || strings.HasPrefix(t, "├") {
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
		"ax " + build.Display(), "support@agentswitch.org"} {
		if !strings.Contains(out, s) {
			t.Errorf("expected %q in help output", s)
		}
	}
}

func TestLocationHelpSeparatesReorderAndSwap(t *testing.T) {
	km := keys.Build[[]string](nil)
	out := StripANSI(HelpFiltered(km, 40, 90, "locations"))
	_, locations, _ := strings.Cut(out, "LOCATIONS")
	locations = strings.Join(strings.Fields(locations), " ")
	for _, want := range []string{
		"t create an empty Location",
		"M move Target or reorder tab left/right",
		"S swap Targets in tmux",
		"s reverse Location sort order",
		"o show or hide closed Locations",
	} {
		if !strings.Contains(locations, want) {
			t.Errorf("missing %q in Location help:\n%s", want, out)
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

func TestHelpKeepsVersionInCompactHeader(t *testing.T) {
	km := keys.Build[[]string](nil)
	for _, width := range []int{70, 200} {
		out := StripANSI(Help(km, 30, width))
		if !strings.Contains(out, "ax "+build.Display()) {
			t.Fatalf("width %d lost build information", width)
		}
	}
}

func TestHelpFilteredMatchesDescriptionsAndKeys(t *testing.T) {
	km := keys.Build[[]string](nil)

	yolo := StripANSI(HelpFiltered(km, 40, 140, "yolo"))
	if !strings.Contains(yolo, "toggle YOLO") || !strings.Contains(yolo, "1 match") {
		t.Fatalf("expected yolo filter match:\n%s", yolo)
	}
	if strings.Contains(yolo, "MOVE") {
		t.Fatalf("unmatched section MOVE should be omitted:\n%s", yolo)
	}

	muxOut := StripANSI(HelpFiltered(km, 40, 140, "multiplexer"))
	if !strings.Contains(muxOut, "cycle active multiplexer filter") || !strings.Contains(muxOut, "multiplexer keybindings") {
		t.Fatalf("expected multiplexer filter matches:\n%s", muxOut)
	}

	states := StripANSI(HelpFiltered(km, 40, 90, "subagent"))
	for _, want := range []string{"All / Live", "ax.parent=ID", "All + subagents", "Live + subagents", "only non-archived subagents", "Needs you"} {
		if !strings.Contains(states, want) {
			t.Fatalf("missing %q in subagent help:\n%s", want, states)
		}
	}

	closedLoc := StripANSI(HelpFiltered(km, 40, 140, "closed location"))
	if !strings.Contains(closedLoc, "show or hide closed Locations") {
		t.Fatalf("expected multi-token closed location match:\n%s", closedLoc)
	}

	none := StripANSI(HelpFiltered(km, 40, 140, "zzzznonexistent"))
	if !strings.Contains(none, `No keybindings match "zzzznonexistent"`) {
		t.Fatalf("expected empty-match message:\n%s", none)
	}
	box := helpBoxLines(none)
	wantW := Width(box[0])
	for i, l := range box {
		if w := Width(l); w != wantW {
			t.Fatalf("empty-match box line %d width %d != %d: %q", i, w, wantW, l)
		}
	}
}
