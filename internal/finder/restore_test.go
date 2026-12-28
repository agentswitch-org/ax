package finder

import (
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestRestoreWhileFirstScanPending(t *testing.T) {
	p := newTestPicker([]session.Session{{Details: session.Details{ID: "s1", Harness: "claude"}}}, map[string]view.RowMeta{"s1": {}})
	p.PlanRestore = func(config.Config, []session.Session, map[string]string, *mux.Inventory) RestoreSummary {
		return RestoreSummary{}
	}
	p.OnRestore = func([]RestoreItem) (int, int, error) { t.Fatal("restored before discovery"); return 0, 0, nil }
	p.reindexInFlight = true
	p.openRestoreModal()
	if !strings.Contains(p.flashText, "Checking") || strings.Contains(p.notice, "No dead") {
		t.Fatalf("premature verdict: %q %q", p.flashText, p.notice)
	}
	p.applyReindex(HostUpdate{Sessions: p.Sessions, Config: p.Config, Meta: p.Meta}.WithRestorePlan(RestoreSummary{Items: []RestoreItem{{SessionID: "stopped"}}}))
	if !strings.Contains(p.restoreBannerText(), "Restore 1 session") {
		t.Fatal("late restore banner missing")
	}
}

func TestPickerRestoreBannerAndKeyDispatch(t *testing.T) {
	restoredCalled := false
	p := newTestPicker(
		[]session.Session{{Details: session.Details{ID: "s1", Harness: "claude", Title: "Demo"}}},
		map[string]view.RowMeta{"s1": {}},
	)
	p.RestorePlan = RestoreSummary{
		Items: []RestoreItem{
			{SessionID: "s1", Harness: "claude", Title: "Demo", Target: "work / ax", PaneIndex: 0, InPlace: true, Yolo: true},
			{SessionID: "s2", Harness: "codex", Title: "API", Target: "work / api", PaneIndex: 0, InPlace: false},
		},
	}
	var gotItems []RestoreItem
	p.OnRestore = func(items []RestoreItem) (int, int, error) {
		restoredCalled = true
		gotItems = items
		return len(items), 0, nil
	}

	alert := view.StripANSI(p.toolbarAlert())
	if !strings.Contains(alert, "Restore 2 sessions? (r)") {
		t.Fatalf("toolbarAlert = %q, want restore banner", alert)
	}
	hints := view.StripANSI(p.hintLine())
	if !strings.Contains(hints, "r restore 2") {
		t.Fatalf("hintLine = %q, want restore hint", hints)
	}

	p.sc = &screen{rows: 30, cols: 100}
	menu := &menuState{filter: filterNormal}
	matches := restoreMatches(p.RestorePlan.Items, "")
	selected := []bool{true, true}
	box := strings.Join(p.restoreModalBox(p.RestorePlan.Items, matches, selected, "", "", menu), "\n")
	p.sc = nil
	plain := view.StripANSI(box)
	for _, want := range []string{"Restore dead sessions (2/2 selected)", "filter ❯", "[x] work / ax [pane 0]", "Demo (claude, YOLO)", "[x] work / api [new location]", "restore 2", "none (a)", "dismiss", "cancel"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("restore modal missing %q:\n%s", want, plain)
		}
	}

	// Dispatching keys.Restore in headless test picker triggers executeRestore cleanly.
	if p.km.Lookup("r") != keys.Restore {
		t.Fatalf("expected 'r' to map to keys.Restore, got %q", p.km.Lookup("r"))
	}
	p.dispatch(keys.Restore)
	if !restoredCalled {
		t.Fatal("expected OnRestore callback to run")
	}
	if len(gotItems) != 2 || gotItems[0].SessionID != "s1" || !gotItems[0].Yolo || gotItems[1].SessionID != "s2" || gotItems[1].Yolo {
		t.Fatalf("unexpected confirmed items passed to OnRestore: %+v", gotItems)
	}
	if p.restoreCount() != 0 {
		t.Fatalf("expected RestorePlan cleared after restore, got %d", p.restoreCount())
	}
	if !strings.Contains(view.StripANSI(p.flashText), "Restored 2 sessions") {
		t.Fatalf("unexpected flashText = %q", view.StripANSI(p.flashText))
	}
}

func TestRestoreModalFilterSelectAndOverflowScroll(t *testing.T) {
	items := []RestoreItem{
		{SessionID: "s1", Harness: "claude", Title: "Alpha API", Target: "work / api", PaneIndex: 0, InPlace: true, Yolo: true},
		{SessionID: "s2", Harness: "codex", Title: "Beta Web", Target: "work / web", PaneIndex: 1, InPlace: true},
		{SessionID: "s3", Harness: "pi", Title: "Gamma CLI", Target: "ops / cli", PaneIndex: 0, Action: "split_target"},
		{SessionID: "s4", Harness: "codex", Title: "Delta Auth", Target: "ops / auth", PaneIndex: 0},
		{SessionID: "s5", Harness: "claude", Title: "Epsilon Docs", Target: "docs / site", PaneIndex: 0},
		{SessionID: "s6", Harness: "grok", Title: "Zeta Tests", Target: "qa / tests", PaneIndex: 0},
	}
	matches := restoreMatches(items, "codex")
	if len(matches) != 2 || matches[0] != 1 || matches[1] != 3 {
		t.Fatalf("restoreMatches(codex) = %v, want [1 3]", matches)
	}
	selected := make([]bool, len(items))
	toggleAllRestore(selected, matches)
	if countSelectedRestore(selected) != 2 || !selected[1] || !selected[3] || selected[0] {
		t.Fatalf("filtered select all failed: %v", selected)
	}
	toggleAllRestore(selected, matches)
	if countSelectedRestore(selected) != 0 {
		t.Fatalf("filtered deselect all failed: %v", selected)
	}
	toggleAllRestore(selected, restoreMatches(items, ""))
	if countSelectedRestore(selected) != len(items) {
		t.Fatalf("full select all failed: %v", selected)
	}

	p := newTestPicker(nil, nil)
	p.RestorePlan = RestoreSummary{Items: items}
	var got []RestoreItem
	p.OnRestore = func(chosen []RestoreItem) (int, int, error) {
		got = slices.Clone(chosen)
		return len(chosen), 0, nil
	}
	p.sc = &screen{rows: 16, cols: 88}
	menu := &menuState{filter: filterNormal, cursor: 5}
	allIdx := restoreMatches(items, "")
	box := view.StripANSI(strings.Join(p.restoreModalBox(items, allIdx, selected, "", "", menu), "\n"))
	p.sc = nil
	if !strings.Contains(box, "showing ") || !strings.Contains(box, "Zeta Tests") {
		t.Fatalf("expected scrolled overflow viewport showing last item:\n%s", box)
	}

	p.executeRestore([]RestoreItem{items[1], items[3]})
	if len(got) != 2 || got[0].SessionID != "s2" || got[1].SessionID != "s4" {
		t.Fatalf("unexpected subset restored: %+v", got)
	}
	if p.restoreCount() != 4 {
		t.Fatalf("expected 4 unchecked items remaining in RestorePlan, got %d", p.restoreCount())
	}
}

func TestRestoreModalFilterInsertIgnoresCtrlRAndCtrlX(t *testing.T) {
	items := []RestoreItem{
		{SessionID: "s1", Harness: "claude", Title: "Alpha API", Target: "work / api", PaneIndex: 0, InPlace: true},
		{SessionID: "s2", Harness: "codex", Title: "Beta Web", Target: "work / web", PaneIndex: 1, InPlace: true},
	}
	p := newTestPicker(nil, nil)
	p.RestorePlan = RestoreSummary{Items: items}
	restored := false
	dismissed := false
	p.OnRestore = func(chosen []RestoreItem) (int, int, error) {
		restored = true
		return len(chosen), 0, nil
	}
	p.OnDismissRestore = func() error {
		dismissed = true
		return nil
	}
	events := make(chan ev, 16)
	events <- ev{t: evRune, r: '/'}
	events <- ev{t: evRune, r: 'a'}
	events <- ev{t: evCtrl, r: 'r'}
	events <- ev{t: evCtrl, r: 'x'}
	events <- ev{t: evCtrl, r: 'a'}
	events <- ev{t: evCtrlC}
	close(events)
	p.sc = &screen{rows: 20, cols: 90, events: events}
	p.openRestoreModal()
	if restored || dismissed {
		t.Fatalf("expected physical Ctrl+r/Ctrl+x in filter mode not to restore or dismiss, got restored=%v dismissed=%v", restored, dismissed)
	}
	if p.restoreCount() != 2 {
		t.Fatalf("expected RestorePlan unchanged, got %d", p.restoreCount())
	}
}

func TestRestoreModalDefaultsUncheckedWithSessionsVsSubagentsToggle(t *testing.T) {
	items := []RestoreItem{
		{SessionID: "s1", Harness: "claude", Title: "Main API", Target: "work / api", PaneIndex: 0, InPlace: true},
		{SessionID: "s2", Harness: "codex", Title: "Main Web", Target: "work / web", PaneIndex: 1, InPlace: true},
		{SessionID: "sub1", Harness: "codex", Title: "Worker Sub", Target: "work / sub", PaneIndex: 0, Subagent: true, Parent: "s1"},
	}
	p := newTestPicker(nil, nil)
	p.RestorePlan = RestoreSummary{Items: items}
	var got []RestoreItem
	p.OnRestore = func(chosen []RestoreItem) (int, int, error) {
		got = slices.Clone(chosen)
		return len(chosen), 0, nil
	}
	banner := view.StripANSI(p.restoreBannerText())
	if !strings.Contains(banner, "2 sessions (+1 sub)") {
		t.Fatalf("unexpected banner with subagents: %q", banner)
	}
	if m := restoreMatches(items, "subagent"); len(m) != 1 || m[0] != 2 {
		t.Fatalf("restoreMatches(subagent) = %v, want [2]", m)
	}

	events := make(chan ev, 16)
	events <- ev{t: evEnter}
	events <- ev{t: evRune, r: 'a'}
	events <- ev{t: evEnter}
	close(events)
	p.sc = &screen{rows: 20, cols: 90, events: events}
	p.openRestoreModal()
	if len(got) != 2 || got[0].SessionID != "s1" || got[1].SessionID != "s2" {
		t.Fatalf("expected Enter while unchecked to no-op and 'a'+Enter to restore only regular sessions, got %+v", got)
	}
	if p.restoreCount() != 1 || !p.RestorePlan.Items[0].Subagent {
		t.Fatalf("expected unchecked subagent to remain in RestorePlan, got %+v", p.RestorePlan.Items)
	}

	p.RestorePlan = RestoreSummary{Items: items}
	got = nil
	events2 := make(chan ev, 16)
	events2 <- ev{t: evRune, r: 's'}
	events2 <- ev{t: evEnter}
	close(events2)
	p.sc = &screen{rows: 20, cols: 90, events: events2}
	p.openRestoreModal()
	if len(got) != 3 {
		t.Fatalf("expected 's'+Enter to restore all sessions + subagents, got %+v", got)
	}

	subOnly := []RestoreItem{
		{SessionID: "sub1", Harness: "codex", Title: "Worker Sub", Target: "work / sub", PaneIndex: 0, Subagent: true, Parent: "s1"},
	}
	selSubOnly := make([]bool, len(subOnly))
	toggleRestoreSessions(subOnly, selSubOnly, []int{0})
	if selSubOnly[0] {
		t.Fatalf("expected 'Sessions' toggle never to select subagents on a subagent-only list")
	}
	selFilteredSub := []bool{false, false, false}
	toggleRestoreSessions(items, selFilteredSub, restoreMatches(items, "subagent"))
	if selFilteredSub[2] {
		t.Fatalf("expected 'Sessions' toggle never to select subagents when filtered to subagents")
	}
}

func TestHistoryToggleShowsPreCrashSessionsInResurrectedTargets(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := mousePicker(t, "stacked")
	scope := "tmux:/tmp/resurrect-o.sock"
	repoA := t.TempDir()
	repoB := t.TempDir()

	// Seed prior dead tmux server Instance 100 with two Targets:
	// - work / ax (winIdx 1) had session "0"
	// - work / claude (winIdx 2, dir repoB) had session "1"
	oldW1 := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "ax"}
	oldW2 := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@2", Window: "claude"}
	seed := mux.Inventory{
		Scope:    scope,
		Complete: true,
		Windows: map[string]mux.LocationRecord{
			oldW1.Key(): {Location: oldW1, WindowIndex: 1, Agents: []string{"0"}, Latest: []string{"0"}, Dirs: []string{repoA}},
			oldW2.Key(): {Location: oldW2, WindowIndex: 2, Agents: []string{"1"}, Latest: []string{"1"}, Dirs: []string{repoB}},
		},
	}
	if _, err := mux.RememberLocations(seed); err != nil {
		t.Fatalf("seed prior history: %v", err)
	}

	// New tmux server Instance 200 after tmux-resurrect:
	// - work / ax (same name, new Instance & @window_id)
	// - work / zsh (automatic-rename changed "claude" -> "zsh", same WindowIndex 2 + repoB)
	newW1 := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@10", Window: "ax"}
	newW2 := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@11", Window: "zsh"}
	liveInv := mux.Inventory{
		Scope:    scope,
		Complete: true,
		Windows: map[string]mux.LocationRecord{
			newW1.Key(): {Location: newW1, WindowIndex: 1, Dirs: []string{repoA}},
			newW2.Key(): {Location: newW2, WindowIndex: 2, Dirs: []string{repoB}},
		},
	}

	p.locations.hideClosed = true
	p.applyLocations(&liveInv, nil)
	p.chooseLocation(locationRow{liveOnly: true})

	// With `o` OFF (hideClosed=true), dead pre-crash sessions stay hidden in Live Locations.
	if len(p.matches) != 0 {
		t.Fatalf("expected 0 matches in Live Locations with o off, got %v", p.matches)
	}

	// Press `o`: Live Locations must reveal BOTH pre-crash sessions as dim history rows.
	p.handle(ev{t: evRune, r: 'o'})
	if p.locations.hideClosed {
		t.Fatal("expected o to toggle hideClosed off")
	}
	if len(p.matches) != 2 {
		t.Fatalf("expected 2 greyed-out pre-crash sessions in Live Locations after o, got %v", p.matches)
	}
	for _, id := range []string{"0", "1"} {
		idx := p.matchIndexOf(id)
		if idx < 0 {
			t.Fatalf("missing session %q in Live Locations after o", id)
		}
		if !p.locations.historyRow(id) {
			t.Fatalf("expected session %q to be marked as dim history row", id)
		}
		if !strings.Contains(p.rowLine(idx, 120), "\x1b[2;90m") {
			t.Fatalf("expected session %q row to be dimmed/greyed out", id)
		}
	}

	// Selecting live resurrected Target `work / ax` shows session "0" greyed out,
	// and pressing Enter targets the live resurrected Target `newW1`.
	p.chooseLocation(locationRow{Location: newW1})
	if len(p.matches) != 1 || p.Sessions[p.matches[0]].ID != "0" {
		t.Fatalf("expected session 0 in resurrected work/ax with o on, got %v", p.matches)
	}
	p.cursor = 0
	if !p.handle(ev{t: evEnter}) || len(p.choice.Picked) != 1 || p.choice.Picked[0].ID != "0" || p.choice.ResumeLocations["0"] != newW1 {
		t.Fatalf("expected Enter on greyed-out row to resume into live resurrected Target %+v, got %+v", newW1, p.choice)
	}

	// Selecting auto-renamed resurrected Target `work / zsh` (WindowIndex 2 + repoB) shows session "1".
	p.chooseLocation(locationRow{Location: newW2})
	if len(p.matches) != 1 || p.Sessions[p.matches[0]].ID != "1" {
		t.Fatalf("expected session 1 in auto-renamed resurrected work/zsh with o on, got %v", p.matches)
	}

	// Selecting live parent `work` shows both pre-crash sessions greyed out.
	parentWork := newW1
	parentWork.WindowID, parentWork.Window = "", ""
	p.chooseLocation(locationRow{Location: parentWork})
	if len(p.matches) != 2 {
		t.Fatalf("expected 2 greyed-out sessions under live parent work with o on, got %v", p.matches)
	}
}
