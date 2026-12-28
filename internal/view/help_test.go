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
		"focus open view in this client first", "viewer-only inline switch", "always join inline here",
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
		"M move Location or reorder tab left/right",
		"S swap Locations in tmux",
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
		"detach the attached window":   "w",
		"open a window and reattach":   "o",
		"resume the session with no":   "e",
		"stop confirmed live sessions": "x",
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

	locNav := StripANSI(HelpFiltered(keys.Build(map[string][]string{"go_to_target": {"ctrl-y"}}), 40, 140, "go to location"))
	if !strings.Contains(locNav, "ctrl-y") || !strings.Contains(locNav, "go to Location of highlighted Session") {
		t.Fatalf("missing configured Location navigation:\n%s", locNav)
	}
	if strings.Contains(StripANSI(Help(km, 60, 200)), "Target") {
		t.Fatalf("legacy Target nomenclature leaked into help:\n%s", StripANSI(Help(km, 60, 200)))
	}

	yolo := StripANSI(HelpFiltered(km, 40, 140, "yolo"))
	if !strings.Contains(yolo, "toggle YOLO") || !strings.Contains(yolo, "1 match") {
		t.Fatalf("expected yolo filter match:\n%s", yolo)
	}
	if strings.Contains(yolo, "MOVE") {
		t.Fatalf("unmatched section MOVE should be omitted:\n%s", yolo)
	}

	muxOut := StripANSI(HelpFiltered(km, 40, 140, "Client"))
	if !strings.Contains(muxOut, "cycle active Client filter") || !strings.Contains(muxOut, "Client keybindings") ||
		!strings.Contains(muxOut, "terminal type (tmux, Tern, Rex") || !strings.Contains(muxOut, "local visits and activity by connection") {
		t.Fatalf("expected Client filter matches:\n%s", muxOut)
	}

	states := StripANSI(HelpFiltered(km, 40, 90, "subagent"))
	for _, want := range []string{"Top-level", "Live top-level", "ax.parent=ID", "All + subagents", "Live + subagents", "only non-archived subagents", "Needs you", "i + ID", "8+ prefix"} {
		if !strings.Contains(states, want) {
			t.Fatalf("missing %q in subagent help:\n%s", want, states)
		}
	}

	closedLoc := StripANSI(HelpFiltered(km, 40, 140, "closed location"))
	if !strings.Contains(closedLoc, "show or hide closed Locations") {
		t.Fatalf("expected multi-token closed location match:\n%s", closedLoc)
	}

	axqlHelp := StripANSI(HelpFiltered(km, 40, 140, "axql"))
	if !strings.Contains(axqlHelp, "switch AX / AXQL") || !strings.Contains(axqlHelp, "e hide/show editor") || !strings.Contains(axqlHelp, "NORMAL") || !strings.Contains(axqlHelp, "VISUAL") || !strings.Contains(axqlHelp, "Shift-Enter") || !strings.Contains(axqlHelp, "{/}") {
		t.Fatalf("expected AXQL query editor help match:\n%s", axqlHelp)
	}

	if !strings.Contains(axqlHelp, `'%term%' or %term%: % and _ are wildcards`) || !strings.Contains(axqlHelp, "use = for literals") {
		t.Fatalf("missing AXQL LIKE pattern and literal guidance:\n%s", axqlHelp)
	}
	if !strings.Contains(axqlHelp, "Ctrl-X") || !strings.Contains(axqlHelp, "external editor") {
		t.Fatalf("missing worksheet editor handoff in help:\n%s", axqlHelp)
	}
	presetHelp := StripANSI(HelpFiltered(km, 40, 140, "preset"))
	for _, want := range []string{
		"toggle filters, presets, and AXQL views",
		"Location state, filters, and presets",
		"group Locations (Host, Client, or custom preset)",
		"toggle or choose non-agent panes preset",
	} {
		if !strings.Contains(presetHelp, want) {
			t.Fatalf("missing %q in preset help:\n%s", want, presetHelp)
		}
	}
	if axqlGrid := StripANSI(HelpFiltered(km, 40, 140, "axql")); !strings.Contains(axqlGrid, "f view") {
		t.Fatalf("missing 'f view' in AXQL grid help:\n%s", axqlGrid)
	}
	filterHelp := StripANSI(HelpFiltered(keys.Build(map[string][]string{"filters": {"F"}}), 40, 140, "filters"))
	if !strings.Contains(filterHelp, "F") || !strings.Contains(filterHelp, "OR within set, AND across sets & State") {
		t.Fatalf("expected remapped Filters key and set semantics in help:\n%s", filterHelp)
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
