package finder

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/build"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestCreateDestinationFollowsPickerFocus(t *testing.T) {
	p := mousePicker(t, "stacked")
	source := mux.Location{Instance: "s", SessionID: "a", Session: "Orchard", WindowID: "1", Window: "origin"}
	other := source
	other.WindowID, other.Window = "2", "review"
	parent := source
	parent.Window, parent.WindowID = "", ""
	inv := mux.Inventory{Scope: "herdr-app:s", Origin: source, Windows: map[string]mux.LocationRecord{source.Key(): {Location: source}, other.Key(): {Location: other}}, LiveSessions: map[string]mux.Pane{"1": {Location: other, ID: "t2"}}}
	p.applyLocations(&inv, nil)
	p.recompute()
	if !p.restoreCursorRef(rowRef{sessionKey: "1"}) {
		t.Fatal("fixture row not live")
	}
	check := func(want mux.Location) {
		t.Helper()
		dst, ok := p.newSessionDestination()
		if !ok || dst.Location != want {
			t.Fatalf("got %+v, %v; want %+v", dst, ok, want)
		}
	}
	check(other) // aggregate Sessions: use highlighted live Session, not origin
	p.chooseLocation(locationRow{Location: parent})
	check(other) // parent is only a filter in Sessions
	p.locations.focused = true
	check(parent) // in Locations this explicitly requests a new child
	p.chooseLocation(locationRow{Location: source})
	p.locations.focused = false
	check(source) // explicit Target, even when empty
	inv.Origin = other
	p.applyLocations(&inv, nil)
	if p.locations.origin != source {
		t.Fatal("refresh replaced the opening Target")
	}
}

func TestCreateAsksForLiveTargetWithoutImplicitFallback(t *testing.T) {
	for _, tc := range []struct {
		name     string
		selected locationRow
		focus    bool
		cancel   bool
	}{
		{"all locations", locationRow{}, true, false}, {"live locations", locationRow{liveOnly: true}, true, false},
		{"no location", locationRow{unlocated: true}, true, false}, {"saved session", locationRow{}, false, false},
		{"cancel", locationRow{liveOnly: true}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := mousePicker(t, "stacked")
			a := mux.Location{Instance: "s", SessionID: "p", Session: "Orchard", WindowID: "a", Window: "alpha"}
			b := a
			b.WindowID, b.Window = "b", "beta"
			p.applyLocations(&mux.Inventory{Scope: "tmux:s", Origin: a, Windows: map[string]mux.LocationRecord{a.Key(): {Location: a}, b.Key(): {Location: b}}, LiveSessions: map[string]mux.Pane{"1": {ID: "t1", Location: a}}}, nil)
			p.chooseLocation(tc.selected)
			p.locations.focused = tc.focus
			if !tc.focus && !p.restoreCursorRef(rowRef{sessionKey: "0"}) {
				t.Fatal("missing saved row")
			}
			out, err := os.CreateTemp(t.TempDir(), "terminal")
			if err != nil {
				t.Fatal(err)
			}
			defer out.Close()
			p.sc.out = out
			p.sc.events = make(chan ev, 8)
			if tc.cancel {
				p.sc.events <- ev{t: evCtrlC}
			} else {
				for _, c := range "beta" {
					p.sc.events <- ev{t: evRune, r: c}
				}
				p.sc.events <- ev{t: evEnter}
			}
			if finish := p.handle(ev{t: evRune, r: 'c'}); finish == tc.cancel || p.choice.New == tc.cancel {
				t.Fatalf("unexpected choice %+v", p.choice)
			}
			if !tc.cancel && p.choice.NewLocation != b {
				t.Fatal("wrong target", p.choice.NewLocation)
			}
			data, err := os.ReadFile(out.Name())
			if err != nil || !strings.Contains(view.StripANSI(string(data)), "Create in which Location?") {
				t.Fatal("did not prompt before choosing a host or harness")
			}
		})
	}
}

func TestAggregateCreateOpensSingleNewTargetForm(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		p := mousePicker(t, "stacked")
		seed := mux.Location{Instance: "mx", SessionID: "seed", Session: "Source", WindowID: "0", Window: "main"}
		empty := mux.Location{Instance: "mx", SessionID: "other", Session: "Empty"}
		p.applyLocations(&mux.Inventory{Scope: "herdr-app:mx", Origin: seed, Windows: map[string]mux.LocationRecord{seed.Key(): {Location: seed}, empty.Key(): {Location: empty}}}, nil)
		p.chooseLocation(locationRow{})
		p.locations.focused = true
		out, err := os.CreateTemp(t.TempDir(), "screen")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { out.Close() })
		p.sc.out = out
		p.sc.events = make(chan ev, 32)
		for _, r := range "new location" {
			p.sc.events <- ev{t: evRune, r: r}
		}
		if cancel {
			p.sc.events <- ev{t: evCtrlC}
		} else {
			p.sc.events <- ev{t: evEnter}
		}
		if finish := p.handle(ev{t: evRune, r: 'c'}); finish == cancel || p.choice.New == cancel {
			t.Fatalf("cancel=%t choice=%+v", cancel, p.choice)
		}
		if !cancel && (!p.choice.NewTarget || p.choice.NewLocation != (mux.Location{}) || !slices.Contains(p.choice.TargetOwners, empty) || len(p.choice.TargetOwners) != 2) {
			t.Fatalf("wrong form context: %+v", p.choice)
		}
		data, err := os.ReadFile(out.Name())
		text := view.StripANSI(string(data))
		if err != nil || !strings.Contains(text, "New Location") || strings.Contains(text, "New Target") || strings.Contains(text, "New tab…") || strings.Contains(text, "New space / tab…") {
			t.Fatal("expected one New Location creation action")
		}
	}
}

func TestCreateWithNoTargetsDoesNotLaunchElsewhere(t *testing.T) {
	p := mousePicker(t, "stacked")
	p.locations.scope = "herdr-app:fixture"
	p.locations.origin = mux.Location{SessionID: "old", WindowID: "old"}
	out, err := os.CreateTemp(t.TempDir(), "screen")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	p.sc.out = out
	p.sc.events = make(chan ev, 16)
	p.sc.events <- ev{t: evEnter}
	if !p.handle(ev{t: evRune, r: 'c'}) || !p.choice.New || !p.choice.NewTarget || p.choice.NewLocation != (mux.Location{}) {
		t.Fatalf("wrong draft: %+v", p.choice)
	}
	p.locations.unavailable = true
	if _, ok := p.newSessionDestination(); ok || !strings.Contains(p.notice, "unavailable") {
		t.Fatal("used stale inventory")
	}
	p.locations = locationSidebar{}
	if loc, ok := p.newSessionDestination(); !ok || loc != (locationRow{}) {
		t.Fatal("outside a mux should use normal handoff")
	}
	p.mx = &movePickerMux{}
	if _, ok := p.newSessionDestination(); ok {
		t.Fatal("started without local mux inventory")
	}
}

func TestLongTargetPrefixLeavesRoomForTheTabName(t *testing.T) {
	sc := screen{cols: 46, rows: 12}
	box := view.StripANSI(strings.Join(sc.textBox(strings.Repeat("設計", 25)+" / ", "New tab name", "review"), "\n"))
	if !strings.Contains(box, "… / review") {
		t.Fatalf("editing component disappeared: %s", box)
	}
}

func TestHeaderReadsControlsThenCountsThenOrigin(t *testing.T) {
	p := mousePicker(t, "stacked")
	p.sc.cols = 160
	p.scope, p.archive = stateChoices[0].scope, stateChoices[0].archive
	origin := mux.Location{SessionID: "p", Session: "AgentSwitch", WindowID: "w", Window: "ax-pi"}
	p.locations.origin = origin
	p.locations.scope = "herdr-app:test"
	other := origin
	other.Window = "review"
	other.WindowID = "elsewhere"
	p.locations.selected = locationRow{Location: other}
	p.summary = view.Metrics{Sessions: 6, Total: 181, Live: 6}
	line := view.StripANSI(p.navbar())
	last := -1
	for _, label := range []string{" ax " + build.Display(), "Client: herdr-app", "6/181 sessions", "6 live", "← AgentSwitch / ax-pi"} {
		i := strings.Index(line, label)
		if i <= last {
			t.Fatalf("%q missing or out of order: %q", label, line)
		}
		last = i
	}
	toolbar := view.StripANSI(p.sessionsToolbarSegment())
	if !strings.Contains(toolbar, "State: ↻ "+p.stateLabel()) || !strings.Contains(toolbar, "Group: ↻ None") {
		t.Fatalf("sessions toolbar missing State/Group: %q", toolbar)
	}
	if strings.Contains(line, "From ") || strings.Contains(line, "review") {
		t.Fatal("source and destination conflated:", line)
	}
	p.locations.origin.Session = strings.Repeat("界", 60)
	for _, width := range []int{160, 100, 80, 55, 40, 25, 12, 4, 1} {
		p.sc.cols = width
		line = view.StripANSI(p.navbar())
		if view.Width(line) != width {
			t.Fatalf("width %d: %q", width, line)
		}
		if width >= view.Width(view.NavbarBrand()) && !strings.HasPrefix(line, " ax "+build.Display()) {
			t.Fatalf("width %d lost ax version brand: %q", width, line)
		}
		if width >= 40 && !strings.Contains(line, "ax-pi") {
			t.Fatalf("lost child Target: %q", line)
		}
	}
}
