package finder

import (
	"fmt"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/view"
)

func historyLocation(parent, child string) mux.Location {
	return mux.Location{Instance: "core", SessionID: parent, Session: parent, WindowID: child, Window: child}
}

func historyPicker(t *testing.T, live []mux.Location, closed ...mux.LocationRecord) (*picker, *shellTargetMux) {
	t.Helper()
	p := mousePicker(t, "stacked")
	mx := &shellTargetMux{inv: mux.Inventory{Scope: "herdr-app:fixture", Windows: map[string]mux.LocationRecord{}}}
	p.mx = mx
	for _, loc := range live {
		mx.inv.Windows[loc.Key()] = mux.LocationRecord{Location: loc}
	}
	if _, err := mux.EditLocationHistory(mx.inv.Scope, func(records map[string]mux.LocationRecord) bool {
		for _, r := range closed {
			records[r.Key()] = r
		}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	p.applyLocations(&mx.inv, nil)
	p.focusLocations()
	p.recompute()
	return p, mx
}

func locationKeys(p *picker, keys string) {
	for _, key := range keys {
		p.handle(ev{t: evRune, r: key})
	}
}

func TestLocationRangeAndIndividualMarks(t *testing.T) {
	a, b := historyLocation("work", "a"), historyLocation("work", "b")
	c, d := historyLocation("work", "c"), historyLocation("work", "d")
	p, mx := historyPicker(t, nil, mux.LocationRecord{Location: a}, mux.LocationRecord{Location: b, Agents: []string{"1"}}, mux.LocationRecord{Location: c}, mux.LocationRecord{Location: d})
	p.chooseLocation(locationRow{Location: a, closed: true})
	locationKeys(p, "vj")
	if p.modeName() != "VISUAL" || len(p.matches) != 1 || p.locations.selected.Location != b || len(p.marks) != 0 || p.visual != -1 {
		t.Fatalf("range interfered with Session filtering: %+v %v", p.locations.selected, p.matches)
	}
	lines := make([]string, p.sc.rows)
	p.drawLocations(lines, p.sidebarWidth())
	if strings.Count(view.StripANSI(strings.Join(lines, "")), "+") != 2 || !strings.Contains(view.StripANSI(p.hintLine()), "x forget 2") {
		t.Fatal("missing range marks or count", lines, p.hintLine())
	}
	p.confirmFn = func(msg string) bool {
		if !strings.Contains(msg, "Forget 2 closed Locations") {
			t.Fatal(msg)
		}
		return false
	}
	locationKeys(p, "x")
	if len(p.locations.selection()) != 2 || !p.locations.focused || p.locations.selected.Location != b || len(p.locations.records) != 4 {
		t.Fatal("cancel lost the active range or changed history")
	}
	locationKeys(p, "vV") // commit a/b, then unmark b and advance to c
	if len(p.locations.marks) != 1 || !p.locations.marks[a.Key()] || p.locations.selected.Location != c {
		t.Fatal("V did not toggle one mark and advance")
	}
	locationKeys(p, "jV") // mark d, leaving the cursor on No Location
	p.applyLocations(&mx.inv, nil)
	if !p.locations.selected.unlocated || !p.locations.marks[d.Key()] || !p.locations.marks[a.Key()] {
		t.Fatal("refresh lost the marked Locations")
	}
	p.confirmFn = func(msg string) bool { return strings.Contains(msg, "Forget 2 closed Locations") }
	locationKeys(p, "x")
	got, err := mux.EditLocationHistory(mx.inv.Scope, nil)
	if err != nil || len(got) != 2 || got[b.Key()].Location != b || got[c.Key()].Location != c || p.locations.hasSelection() || len(p.locations.records) != 2 {
		t.Fatalf("wrong history after batch: %v, %v, %s", got, err, p.notice)
	}
}

func TestLocationRangeDoesNotGrowOnRefresh(t *testing.T) {
	a, b, c := historyLocation("work", "a"), historyLocation("work", "b"), historyLocation("work", "c")
	p, mx := historyPicker(t, nil, mux.LocationRecord{Location: a}, mux.LocationRecord{Location: c})
	p.chooseLocation(locationRow{Location: c, closed: true})
	locationKeys(p, "vk")
	if _, err := mux.EditLocationHistory(mx.inv.Scope, func(records map[string]mux.LocationRecord) bool {
		records[b.Key()] = mux.LocationRecord{Location: b}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	p.applyLocations(&mx.inv, nil)
	if marks := p.locations.selection(); len(marks) != 2 || !marks[a.Key()] || !marks[c.Key()] {
		t.Fatal("refresh changed the selected range", marks)
	}
}

func TestLocationSelectionConfirmsMixedRowsAndClearsBeforeFilter(t *testing.T) {
	live, closed := historyLocation("work", "live"), historyLocation("work", "old")
	p, _ := historyPicker(t, []mux.Location{live}, mux.LocationRecord{Location: closed})
	var prompt string
	p.confirmFn = func(msg string) bool { prompt = msg; return false }
	p.chooseLocation(locationRow{Location: live})
	locationKeys(p, "vjx")
	if !strings.Contains(prompt, "Close 1 live Location including terminals") || !strings.Contains(prompt, "forget") || len(p.locations.selection()) != 2 {
		t.Fatal("cancel changed mixed selection or failed to warn", prompt)
	}
	p.handle(ev{t: evEsc})
	if p.locations.hasSelection() || !p.locations.focused {
		t.Fatal("Esc did not clear the range first")
	}
	locationKeys(p, "iold")
	p.handle(ev{t: evRight})
	locationKeys(p, "HV")
	p.handle(ev{t: evEsc})
	if p.locations.hasSelection() || p.locations.query != "old" || !p.locations.focused {
		t.Fatal("Esc cleared the filter instead of the marks")
	}
	locationKeys(p, "vo")
	if p.locations.hasSelection() {
		t.Fatal("hidden rows stayed selected")
	}
}

func TestLocationRemovalRefusesPartialMarks(t *testing.T) {
	a, b := historyLocation("work", "a"), historyLocation("work", "b")
	p, _ := historyPicker(t, []mux.Location{a})
	p.locations.marks = map[string]bool{a.Key(): true, b.Key(): true}
	p.confirmFn = func(msg string) bool { t.Fatalf("partial close: %s", msg); return true }
	locationKeys(p, "xD")
	if !strings.Contains(p.notice, "Locations changed") || len(p.locations.marks) != 2 || len(p.locations.dismissed) != 0 {
		t.Fatalf("changed selection: %v, %q", p.locations.marks, p.notice)
	}
}

func TestLocationRemovalSurvivesRefreshAndResets(t *testing.T) {
	a, b, c := historyLocation("work", "a"), historyLocation("work", "b"), historyLocation("work", "c")
	for _, scenario := range []string{"unsupported", "offline", "hide only", "new split"} {
		t.Run(scenario, func(t *testing.T) {
			p, mx := historyPicker(t, []mux.Location{a, b, c})
			l := &p.locations
			l.hideClosed = true
			l.unavailable = scenario == "offline"
			l.rebuild()
			p.chooseLocation(locationRow{Location: a})
			p.confirmFn = func(msg string) bool {
				if scenario == "offline" || scenario == "hide only" {
					if !strings.Contains(msg, "Terminals stay open") {
						t.Fatal(msg)
					}
				} else if !strings.Contains(msg, "Close 2 live Locations including terminals") {
					t.Fatal(msg)
				}
				if scenario == "new split" {
					mx.inv.Panes = []mux.Pane{{Location: a, ID: "new"}, {Location: b, ID: "another"}}
				}
				return true
			}
			key := "x"
			if scenario == "hide only" {
				key = "D"
			}
			locationKeys(p, "vj"+key)
			if l.hasSelection() || l.selected.Location != c || !strings.Contains(p.notice, "Hidden") {
				t.Fatalf("selection after removal: %+v %q", l.selected, p.notice)
			}
			if scenario == "new split" && !strings.Contains(p.notice, "changed Location") {
				t.Fatalf("new terminal reached close: %s", p.notice)
			}
			// Tern renumbers unnamed tabs after other tabs close.
			renamed := a
			renamed.Window = "Tab 2"
			mx.inv.Windows[a.Key()] = mux.LocationRecord{Location: renamed}
			p.applyLocations(&mx.inv, nil)
			for _, row := range l.rows {
				if row.Key() == a.Key() || row.Key() == b.Key() {
					t.Fatalf("refresh resurrected %+v", row)
				}
			}
			p.resetView()
			if len(l.records) != 3 || l.childCounts[a.ParentKey()] != 3 {
				t.Fatalf("reset lost live Targets: %+v", l.rows)
			}
		})
	}
}

func TestLocationCloseParentCoversChildrenOnce(t *testing.T) {
	a, b := historyLocation("work", "a"), historyLocation("work", "b")
	p, _ := historyPicker(t, []mux.Location{a, b})
	locationKeys(p, "gjjvj")
	selected := p.locations.selectedLocations()
	if len(selected) != 1 || selected[0].WindowID != "" || selected[0].SessionID != "work" {
		t.Fatalf("overlapping close: %+v", selected)
	}
	p.confirmFn = func(msg string) bool { return strings.Contains(msg, "Close all terminals") }
	locationKeys(p, "x")
	if p.locations.childCounts[a.ParentKey()] != 0 || p.locations.hasSelection() {
		t.Fatal("parent dismissal left selected children behind")
	}
}

func TestPeerFiltersCannotCreateOrForgetLocalLocations(t *testing.T) {
	closed := historyLocation("work", "unused")
	p, mx := historyPicker(t, nil, mux.LocationRecord{Location: closed})
	p.Sessions[0].Host = "peer"
	p.Hosts = []view.HostStatus{{Name: "local", State: view.HostLocal}, {Name: "peer", State: view.HostOnline, Sessions: 1}}
	p.syncLocationPeers()
	p.confirmFn = func(msg string) bool { t.Fatalf("unexpected local confirmation: %s", msg); return false }
	check := func() {
		t.Helper()
		hints := view.StripANSI(p.hintLine())
		if strings.Contains(hints, "t new ") || strings.Contains(hints, "x forget") {
			t.Fatalf("local action in peer view: %s", hints)
		}
		p.sc.events <- ev{t: evEsc} // catch a local name prompt
		locationKeys(p, "tx")
		if len(p.sc.events) != 1 {
			t.Fatal("peer selection prompted for a local Location")
		}
		<-p.sc.events
		got, err := mux.EditLocationHistory(mx.inv.Scope, nil)
		if err != nil || got[closed.Key()].Location != closed || len(mx.inv.Windows) != 0 {
			t.Fatalf("peer action changed local Locations: %v %v", got, err)
		}
	}
	host := ev{t: evRune, r: 'm'}
	runPopupEvs(t, p, host, host, ev{t: evEnter})
	check()
	locationKeys(p, "j") // Live Locations
	check()
	runPopupEvs(t, p, host, ev{t: evRune, r: 'g'}, ev{t: evEnter})
	locationKeys(p, "g")
	if _, kind := p.locations.creation(); kind == "" || !p.locations.canForgetUnused() {
		t.Fatal("returning to All did not restore local actions")
	}
	runPopupEvs(t, p, ev{t: evRune, r: 'b'}, ev{t: evEnter})
	locationKeys(p, "Gk")
	if p.locations.selected.sectionHeader != "peer" {
		t.Fatal("missing history-only peer")
	}
	check()
}

func TestForgetUnusedClosedLocations(t *testing.T) {
	parent := historyLocation("used", "")
	used, latest := historyLocation("used", "stopped"), historyLocation("used", "latest")
	live := historyLocation("running", "shell")
	closed := []mux.LocationRecord{
		{Location: parent}, {Location: used, Agents: []string{"not-indexed"}}, {Location: latest, Latest: []string{"not-visible"}},
		{Location: historyLocation("running", "")}, {Location: historyLocation("unused", "")},
		{Location: historyLocation("used", "empty")}, {Location: historyLocation("running", "empty")},
	}
	for i := range 200 {
		closed = append(closed, mux.LocationRecord{Location: historyLocation("unused", fmt.Sprint(i)), Dirs: []string{"/tmp"}})
	}
	p, mx := historyPicker(t, []mux.Location{live}, closed...)
	p.confirmFn = func(msg string) bool { t.Fatalf("unexpected prompt: %s", msg); return true }
	locationKeys(p, "ogx") // history hidden
	if strings.Contains(view.StripANSI(p.hintLine()), "forget unused") {
		t.Fatal("offered cleanup with history hidden")
	}
	locationKeys(p, "o")
	if !strings.Contains(view.StripANSI(p.hintLine()), "x forget unused") {
		t.Fatal("missing named cleanup action")
	}
	confirmed := false
	p.confirmFn = func(msg string) bool {
		if msg != "Forget 203 unused closed Locations for this Client?" {
			t.Fatal(msg)
		}
		return confirmed
	}
	locationKeys(p, "x")
	if len(p.locations.records) != len(closed)+1 || !p.locations.focused {
		t.Fatal("cancel changed history or focus")
	}
	confirmed = true
	locationKeys(p, "x")
	got, err := mux.EditLocationHistory(mx.inv.Scope, nil)
	if err != nil || len(got) != 5 || len(p.locations.records) != 5 {
		t.Fatalf("history after cleanup: %d, %v, %s", len(got), err, p.notice)
	}
	for _, keep := range []mux.Location{parent, used, latest, live, historyLocation("running", "")} {
		if got[keep.Key()].Location != keep {
			t.Fatal("removed retained Location", keep)
		}
	}
	locationKeys(p, "x")
	if !strings.Contains(p.notice, "No unused") {
		t.Fatal("did not report empty cleanup", p.notice)
	}
}

func TestForgetLocationsRechecksConfirmation(t *testing.T) {
	for _, change := range []string{"reopened", "new history", "different mux", "unavailable"} {
		t.Run(change, func(t *testing.T) {
			a, b := historyLocation("work", "a"), historyLocation("work", "b")
			p, mx := historyPicker(t, nil, mux.LocationRecord{Location: a}, mux.LocationRecord{Location: b})
			scope := mx.inv.Scope
			locationKeys(p, "g")
			if change == "reopened" {
				// The implicit closed parent and its marked child overlap.
				locationKeys(p, "jjvj")
			}
			p.confirmFn = func(msg string) bool {
				if !strings.Contains(msg, "2 ") {
					t.Fatal("wrong count", msg)
				}
				switch change {
				case "reopened":
					mx.inv.Windows[a.Key()] = mux.LocationRecord{Location: a}
				case "new history":
					_, err := mux.EditLocationHistory(scope, func(records map[string]mux.LocationRecord) bool {
						records[a.Key()] = mux.LocationRecord{Location: a, Agents: []string{"new"}}
						return true
					})
					if err != nil {
						t.Fatal(err)
					}
				case "different mux":
					mx.inv.Scope = "herdr-app:other"
				case "unavailable":
					p.mx = nil
				}
				return true
			}
			locationKeys(p, "x")
			got, err := mux.EditLocationHistory(scope, nil)
			if err != nil || len(got) != 2 || !strings.Contains(p.notice, "nothing forgotten") {
				t.Fatalf("unsafe partial cleanup: %v, %v, %s", got, err, p.notice)
			}
		})
	}
}
