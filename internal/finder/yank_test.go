package finder

import (
	"encoding/base64"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

// Capture OSC 52 in the fixture terminal, never the system clipboard.
func expectYank(t *testing.T, p *picker, want, notice string) {
	t.Helper()
	got, err := os.ReadFile(p.sc.out.Name())
	if err != nil {
		t.Fatal(err)
	}
	if want != "" {
		want = "\x1b]52;c;" + base64.StdEncoding.EncodeToString([]byte(want)) + "\x07"
	}
	if string(got) != want || view.StripANSI(p.notice) != notice {
		t.Fatalf("clipboard = %q, notice = %q; want %q, %q", got, p.notice, want, notice)
	}
}

func TestVisualYankMixedSessionRows(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	p := mousePicker(t, "stacked")
	p.Sessions = []session.Session{
		{Details: session.Details{ID: "same", Dir: "a"}},
		{Details: session.Details{ID: "last", Dir: "b"}},
		{Details: session.Details{ID: "shell", Dir: "a"}, NonAgent: true},
		{Details: session.Details{ID: "same", Dir: "a"}, Host: "peer"},
		{Details: session.Details{ID: "pane-new", Dir: "a"}, LivePane: "%1"},
		{Details: session.Details{ID: "saved", Dir: "a"}},
		{Details: session.Details{ID: "pane-unknown", Dir: "a"}, LivePane: "%2"},
	}
	p.Inventory = &mux.Inventory{LiveSessions: map[string]mux.Pane{
		"pane-new":     {SessionVerified: true, SessionID: "saved"},
		"pane-unknown": {SessionID: "guess"},
	}}
	p.groupBy = "dir"
	p.recompute()
	p.cursor = len(p.matches) - 1
	locationKeys(p, "VvKKKKKKKKKy") // overlap the mark, cross headers, end on a header
	expectYank(t, p, "same\npeer/same\nsaved\nlast", "yanked 4 Session IDs")
	if p.visual >= 0 || len(p.marks) != 0 || p.cursor != 0 {
		t.Fatalf("selection after copy: cursor=%d visual=%d marks=%v", p.cursor, p.visual, p.marks)
	}
}

func TestVisualYankMotionsAndRepeats(t *testing.T) {
	for _, list := range []string{"Sessions", "Locations"} {
		t.Run(list, func(t *testing.T) {
			t.Setenv("PATH", t.TempDir())
			p := mousePicker(t, "stacked")
			p.Sessions = p.Sessions[:5]
			p.recompute()
			p.sc.tsp = true
			defer p.stopHold()
			p.cursor = 2
			pos := func() int { return p.cursor }
			count := func() int { return len(p.visualSessions()) }
			if list == "Locations" {
				l := &p.locations
				l.focused, l.native = true, map[string]mux.Pane{}
				for _, s := range p.Sessions {
					loc := historyLocation("work", s.ID)
					l.visible = append(l.visible, locationRow{Location: loc})
					l.native[s.ID] = mux.Pane{Location: loc}
				}
				p.moveLocation(2)
				pos = l.index
				count = func() int { return len(l.selection()) }
			} else {
				p.previewTop = 1
				locationKeys(p, "J")
				if p.previewTop != 2 || pos() != 2 {
					t.Fatal("normal J did not scroll preview")
				}
				locationKeys(p, "K")
				if p.previewTop != 1 || pos() != 2 {
					t.Fatal("normal K did not scroll preview")
				}
			}
			feed := func(raw string, cursor, size int) {
				t.Helper()
				for _, e := range decodeString(t, raw) {
					if p.handleInputBatch(e) {
						t.Fatal("unexpected picker exit")
					}
				}
				if pos() != cursor || count() != size {
					t.Fatalf("%q: cursor=%d size=%d; want %d, %d", raw, pos(), count(), cursor, size)
				}
			}
			feed("v", 2, 1)
			feed("jJJj", 4, 3)
			feed("Kk", 2, 1)
			feed("\x1b[107;2:2u\x1b[107;2:3u\x1b[107;5:2u", 1, 2)
			feed("\x1b[107;1:2uKK", 0, 3)
			feed("\x1b[106:74;2:2u\x1b[74;1:2u", 2, 1)
			hold := func(key string, on bool) string {
				return fmt.Sprintf("\x1b_tsp;e;{\"ev\":\"hold\",\"sf\":\"ax\",\"id\":\"in\",\"key\":%q,\"on\":%t}\x1b\\", key, on)
			}
			feed(hold("ctrl+j", true), 2, 1)
			if p.holdKey != 0 {
				t.Fatal("unrelated modifier started a hold")
			}
			feed(hold("shift+j", true), 3, 2)
			if !p.handleHoldTick(time.Now()) || p.handleHoldTick(time.Now()) {
				t.Fatal("repeat did not stop at bottom")
			}
			feed(hold("shift+j", false), 4, 3)
			if p.handleHoldTick(time.Now()) || p.holdKey != 0 {
				t.Fatal("released hold still active")
			}
			feed(hold("k", true), 3, 2)
			feed(hold("shift+k", true), 2, 1)
			feed(hold("k", false), 2, 1)
			if !p.handleHoldTick(time.Now()) {
				t.Fatal("plain k release canceled shifted hold")
			}
			feed(hold("shift+k", false), 1, 2)
			if p.handleHoldTick(time.Now()) || p.holdKey != 0 {
				t.Fatal("shift+k kept moving after release")
			}
			feed("Ky", 0, 0)
			expectYank(t, p, "0\n1\n2", "yanked 3 Session IDs")
			if p.modeName() != "NORMAL" || p.holdKey != 0 {
				t.Fatal("yank left visual or repeat active")
			}
		})
	}
}

func TestVisualYankLocations(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	a, b, old := historyLocation("work", "a"), historyLocation("work", "b"), historyLocation("work", "old")
	remote := historyLocation("work", "a")
	remote.Instance = "peer::core"
	p, mx := historyPicker(t, []mux.Location{a, b}, mux.LocationRecord{Location: old, Agents: []string{"7"}})
	p.Config.YankSeparator = "comma"
	p.Sessions = append(p.Sessions[:8], session.Session{Host: "peer", Details: session.Details{ID: "1"}}, session.Session{Host: "peer", Details: session.Details{ID: "dead"}})
	p.Sessions[3].NonAgent = true
	p.Sessions[5].LivePane, p.Sessions[5].ID = "%5", "pane-new"
	mx.inv.LiveSessions = map[string]mux.Pane{
		"0": {Location: b}, "1": {Location: a}, "2": {Location: a}, "3": {Location: a},
		"4": {Location: b, Dead: true}, "pane-new": {Location: b, SessionVerified: true, SessionID: "2"},
		"7": {Location: old},
	}
	p.RemoteLocations = []RemoteLocation{{Host: "peer", LocationRecord: mux.LocationRecord{Location: remote, Agents: []string{"peer/1", "peer/dead"}}}}
	p.RemoteState = map[string]state.Runtime{"peer/1": {State: state.Live}, "peer/dead": {State: state.Crash}}
	p.syncLocationPeers()
	p.applyLocations(&mx.inv, nil)
	p.chooseLocation(locationRow{Location: remote, host: "peer"})
	locationKeys(p, "VgvJJJJJJJJJJy")
	expectYank(t, p, "1,2,0,peer/1", "yanked 4 Session IDs")
	if p.locations.hasSelection() || !p.locations.focused {
		t.Fatal("Locations selection or focus after yank")
	}
}

func TestMarkedYankAndRemaps(t *testing.T) {
	for _, list := range []string{"Sessions", "Locations"} {
		t.Run(list, func(t *testing.T) {
			t.Setenv("PATH", t.TempDir())
			a, b := historyLocation("work", "a"), historyLocation("work", "b")
			p, mx := historyPicker(t, []mux.Location{a, b})
			mx.inv.LiveSessions = map[string]mux.Pane{"0": {Location: a}, "1": {Location: a}, "2": {Location: b}}
			p.applyLocations(&mx.inv, nil)
			if list == "Sessions" {
				p.locations.focused = false
				p.chooseLocation(locationRow{})
			} else {
				p.chooseLocation(locationRow{Location: a})
			}
			p.km = keys.Build(map[string][]string{"down": {"w"}, "up": {"W"}, "visual": {"A"}, "yank": {"J"}, "preview_down": {"Z"}})
			locationKeys(p, "AjkZ")
			if list == "Sessions" && p.cursor != 1 || list == "Locations" && p.locations.selected.Location != b {
				t.Fatal("remapped preview motion did not extend")
			}
			p.handle(ev{t: evEsc})
			if p.visualActive() {
				t.Fatal("Esc did not cancel visual mode")
			}
			locationKeys(p, "WAwi") // filter editing must not treat typed J as yank
			locationKeys(p, "J")
			if p.query != "J" && p.locations.query != "J" {
				t.Fatal("typing J did not edit the filter")
			}
			p.handle(ev{t: evEsc})
			if list == "Sessions" {
				p.cursor = 0
				p.clearVisual()
				locationKeys(p, "VVyJ")
			} else {
				p.chooseLocation(locationRow{Location: a})
				locationKeys(p, "VyJ") // mark one Target; cursor advances to unrelated b
			}
			expectYank(t, p, "0\n1", "yanked 2 Session IDs")
		})
	}
}

func TestVisualYankOnlyConcreteTargets(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	a, b := historyLocation("work", "a"), historyLocation("work", "b")
	p, mx := historyPicker(t, []mux.Location{a, b})
	mx.inv.LiveSessions = map[string]mux.Pane{"0": {Location: a}, "1": {Location: b}}
	p.applyLocations(&mx.inv, nil)
	locationKeys(p, "gvjjy") // All Locations through the parent, but no children
	expectYank(t, p, "", "no live Session IDs in selected Locations")
	if !p.visualActive() {
		t.Fatal("virtual rows ended visual mode")
	}
	locationKeys(p, "Jy")
	expectYank(t, p, "0", "yanked 1 Session ID")
}

func TestMarkedYankIncludesOffListMarks(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	p := mousePicker(t, "stacked")
	p.marks["1"], p.marks["2"], p.marks["3"] = true, true, true
	p.matches = []int{3, 1, 0}
	locationKeys(p, "y")
	expectYank(t, p, "3\n1\n2", "yanked 3 Session IDs")
}

func TestVisualYankEmptyAndClipboardError(t *testing.T) {
	for _, list := range []string{"Sessions", "Locations"} {
		t.Run(list, func(t *testing.T) {
			t.Setenv("PATH", t.TempDir())
			a := historyLocation("work", "a")
			p, mx := historyPicker(t, []mux.Location{a})
			mx.inv.LiveSessions = map[string]mux.Pane{"0": {Location: a}}
			p.applyLocations(&mx.inv, nil)
			p.chooseLocation(locationRow{Location: a})
			if list == "Sessions" {
				p.locations.focused = false
				p.marks["gone"] = true
				locationKeys(p, "y")
				expectYank(t, p, "", "no Session IDs in selection")
				if !p.marks["gone"] {
					t.Fatal("empty yank cleared mark")
				}
			} else {
				locationKeys(p, "kVy") // parent mark, cursor on live child
				expectYank(t, p, "", "no live Session IDs in selected Locations")
				if !p.locations.hasSelection() {
					t.Fatal("empty yank cleared Location mark")
				}
			}
			p.handle(ev{t: evEsc})
			if err := p.sc.out.Close(); err != nil {
				t.Fatal(err)
			}
			locationKeys(p, "vy")
			if !p.visualActive() || !strings.Contains(p.notice, "Copy Session ID:") {
				t.Fatalf("clipboard failure lost selection or notice: %q", p.notice)
			}
		})
	}
}
