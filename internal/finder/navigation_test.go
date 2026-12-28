package finder

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestDefaultViewHidesDelegationButKeepsForks(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := newTestPicker([]session.Session{
		{Details: session.Details{ID: "root"}},
		{Details: session.Details{ID: "fork", Parent: "root", Labels: []string{"ax.parent", "ax.parent=", "parent=root", "AX.parent=root", "ax.parent.extra=root"}}},
		{Details: session.Details{ID: "child", Parent: "root", Subagent: true}},
		{Details: session.Details{ID: "remote-child", Parent: "remote-root", Subagent: true}, Host: "remote"},
		{Details: session.Details{ID: "old", Archived: true}},
	}, nil)
	p.archive = retention.ActiveOnly
	p.recompute()
	if got := testMatchIDs(p); !slices.Equal(got, []string{"root", "fork"}) || p.stateLabel() != "Top-level" {
		t.Fatalf("default includes delegation, archived, or hides forks: %v, %s", got, p.stateLabel())
	}
	chooseViewForTest(t, p, keys.Scope, "All + subagents")
	if got := testMatchIDs(p); len(got) != 4 {
		t.Fatalf("All + subagents hid local or remote subagents: %v", got)
	}
	p.resetView()
	if got := testMatchIDs(p); !slices.Equal(got, []string{"root", "fork"}) || p.stateLabel() != "Top-level" {
		t.Fatalf("reset did not restore default view: %v", got)
	}
	out, err := os.CreateTemp(t.TempDir(), "terminal")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	p.sc = &screen{out: out, cols: 120, rows: 24, events: make(chan ev, 2)}
	p.sc.events <- ev{t: evEsc}
	p.cycleNavControl("state")
	if p.stateLabel() != "Live top-level" {
		t.Fatalf("mouse state cycle did not advance to Live top-level: %s", p.stateLabel())
	}
}

func TestStateFiltersDoNotIncludeInactiveGroupMembers(t *testing.T) {
	for _, group := range []string{"", "run", "dir", "host", "tag:project"} {
		p := newTestPicker([]session.Session{
			{Details: session.Details{ID: "working", Group: "batch", Labels: []string{"project=fixture"}}},
			{Details: session.Details{ID: "idle", Group: "batch", Labels: []string{"project=fixture"}}},
			{Details: session.Details{ID: "old", Group: "batch", Labels: []string{"project=fixture"}}},
		}, map[string]view.RowMeta{
			"working": {Runtime: state.Runtime{State: state.Live, Activity: state.Working}},
			"idle":    {Runtime: state.Runtime{State: state.Live}},
		})
		p.groupBy, p.groupFilter, p.archive = group, "batch", retention.All
		for _, tc := range []struct {
			scope scopeMode
			ids   []string
		}{{scopeWorking, []string{"working"}}, {scopeLive, []string{"working", "idle"}}, {scopeAll, []string{"working", "idle", "old"}}} {
			p.scope = tc.scope
			p.recompute()
			if got := testMatchIDs(p); !slices.Equal(got, tc.ids) {
				t.Fatalf("group=%q state=%v: got %v, want %v", group, tc.scope, got, tc.ids)
			}
		}
	}
}

func TestStopFailureRemainsVisible(t *testing.T) {
	p := newTestPicker([]session.Session{{Details: session.Details{ID: "fixture"}}}, map[string]view.RowMeta{
		"fixture": {Runtime: state.Runtime{State: state.Live}},
	})
	out, err := os.CreateTemp(t.TempDir(), "terminal")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	p.sc = &screen{rows: 24, cols: 80, out: out, events: make(chan ev, 1)}
	p.sc.events <- ev{t: evRune, r: 'y'}
	p.OnKill = func(picked []session.Session) error {
		if len(picked) != 1 || picked[0].ID != "fixture" {
			t.Fatalf("stopped wrong sessions: %v", picked)
		}
		return errors.New("fixture: transport failed")
	}
	if p.killSel() || len(testMatchIDs(p)) != 0 {
		t.Fatal("stop did not dismiss selection")
	}
	if frame := view.StripANSI(strings.Join(p.frameLines(), "\n")); !strings.Contains(frame, "stop unconfirmed: fixture: transport failed") {
		t.Fatalf("stop failure was hidden: %q", frame)
	}
}

func TestRemovalNeverSubstitutesCursorForMissingMarks(t *testing.T) {
	p := newTestPicker([]session.Session{{Details: session.Details{ID: "live"}}}, map[string]view.RowMeta{
		"live": {Runtime: state.Runtime{State: state.Live}},
	})
	p.confirmFn = func(msg string) bool { t.Fatalf("unsafe prompt: %s", msg); return true }
	p.OnArchive = func([]ArchiveChange) map[string]error { t.Fatal("archived a different selection"); return nil }
	p.marks["gone"] = true
	for _, action := range []keys.Action{keys.Kill, keys.ToggleArchived} {
		p.dispatch(action)
		if !p.marks["gone"] || p.matchIndexOf("live") < 0 || !strings.Contains(p.notice, "Sessions changed") {
			t.Fatalf("lost selection after %s: %v, %q", action, p.marks, p.notice)
		}
	}
}

func TestKillSelectionOnlyStopsConfirmedLiveOwners(t *testing.T) {
	rows := []session.Session{
		{Details: session.Details{ID: "live"}},
		{Details: session.Details{ID: "saved"}},
		{Details: session.Details{ID: "pane"}, LivePane: "%2", ArchiveOwner: "owner"},
		{Details: session.Details{ID: "journal"}, ObservedOnly: true},
	}
	meta := map[string]view.RowMeta{"saved": {}}
	for _, id := range []string{"live", "pane", "journal"} {
		meta[id] = view.RowMeta{Runtime: state.Runtime{State: state.Live}}
	}
	p := newTestPicker(rows, meta)
	for _, row := range rows {
		p.marks[row.ID] = true
	}
	confirmed, stopped, archived := false, false, false
	p.confirmFn = func(msg string) bool {
		if !strings.Contains(msg, "Stop 1 live Session") || !strings.Contains(msg, "archive") {
			t.Fatal(msg)
		}
		return confirmed
	}
	p.OnArchive = func(changes []ArchiveChange) map[string]error {
		if !confirmed || len(testMatchIDs(p)) != 0 || len(changes) != len(rows) {
			t.Fatalf("archive before dismissal or wrong selection: %+v", changes)
		}
		archived = true
		return nil
	}
	p.OnKill = func(sel []session.Session) error {
		if !confirmed || len(testMatchIDs(p)) != 0 || len(sel) != 1 || sel[0].ID != "live" {
			t.Fatalf("unsafe stop: %+v", sel)
		}
		stopped = true
		return nil
	}
	p.dispatch(keys.Kill)
	if len(p.selection()) != len(rows) || stopped || archived {
		t.Fatal("cancel changed selection or ran callbacks")
	}
	confirmed = true
	p.dispatch(keys.Kill)
	if !stopped || !archived || len(testMatchIDs(p)) != 0 {
		t.Fatalf("confirmed selection not removed: %v %q", testMatchIDs(p), p.notice)
	}
	p.archive = retention.ArchivedOnly
	p.recompute()
	if len(testMatchIDs(p)) != len(rows) {
		t.Fatal("archived Sessions are not recoverable")
	}
}

func TestResetViewRevealsHistoryAndKeepsLayout(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := newTestPicker([]session.Session{
		{Details: session.Details{ID: "live", Group: "run"}},
		{Details: session.Details{ID: "old", Group: "run", Parent: "live", Archived: true}},
		{Details: session.Details{ID: "remote"}, Host: "other"},
	}, map[string]view.RowMeta{"live": {Runtime: state.Runtime{State: state.Live}}, "old": {DisplayPhase: state.DisplayConcluded}})
	p.scope, p.archive = scopeLive, retention.ActiveOnly
	p.hostFilter, p.groupFilter = "local", "run"
	p.groupBy, p.sortCol, p.sortDesc = "run", 1, true
	p.colPrefs = []colPref{{Key: "title", Visible: true, Width: 40}}
	p.collapsed["run"] = true
	p.marks["live"] = true
	p.visual, p.visualKey = 0, "live"
	p.mode, p.query = mContent, "missing phrase"
	p.searches[localSearch].inFlight = true
	p.recompute()

	if p.handle(ev{t: evCtrl, r: 'r'}) {
		t.Fatal("reset closed the picker")
	}
	if got := testMatchIDs(p); !slices.Equal(got, []string{"live", "remote"}) {
		t.Fatalf("reset did not reveal local and remote active sessions: %v", got)
	}
	if p.mode != mNormal || p.committed != 0 || p.query != "" || p.hostFilter != "" || p.groupFilter != "" || p.scope != scopeMain || p.archive != retention.ActiveOnly {
		t.Fatal("reset left narrowing filters behind")
	}
	if p.visual != -1 || len(p.marks) != 0 {
		t.Fatal("reset left selected rows behind")
	}
	for _, g := range p.groupRows {
		if g.collapsed {
			t.Fatal("reset left a group folded")
		}
	}
	if p.groupBy != "run" || p.sortCol != 1 || !p.sortDesc || len(p.colPrefs) != 1 || p.colPrefs[0].Width != 40 {
		t.Fatal("reset changed layout or sorting")
	}
	prefs := loadPrefs()
	if prefs.GroupBy != "run" || len(prefs.Collapsed) != 0 || len(prefs.Columns) != 1 {
		t.Fatalf("reset recovery was not persisted with the layout: %+v", prefs)
	}
	reopened := newTestPicker(p.Sessions, p.Meta)
	reopened.scope, reopened.archive = scopeMain, retention.ActiveOnly
	reopened.groupBy, reopened.collapsed = prefs.groupBy(), prefs.collapsedFor(prefs.groupBy())
	reopened.recompute()
	if len(testMatchIDs(reopened)) != 2 {
		t.Fatal("reopening hid completed run members after reset")
	}

	p.applySearchResult(searchResult{source: localSearch, query: "missing phrase", hits: map[string]bool{"live": true}})
	if len(testMatchIDs(p)) != 2 || p.query != "" {
		t.Fatal("a stale search result undid reset")
	}
}

func TestExpandAllPersistsExplicitGroupExpansion(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := newTestPicker([]session.Session{{Details: session.Details{ID: "root", Group: "run"}}, {Details: session.Details{ID: "child", Group: "run", Parent: "root"}}}, map[string]view.RowMeta{"child": {DisplayPhase: state.DisplayConcluded}})
	p.groupBy = "run"
	p.collapsed["run"] = true
	p.recompute()
	if len(testMatchIDs(p)) != 0 {
		t.Fatal("fixture should start with a folded group")
	}
	p.dispatch(keys.ExpandAll)
	if len(testMatchIDs(p)) != 2 {
		t.Fatal("expand all folded the completed run again")
	}
	p.collapsed = loadPrefs().collapsedFor("run")
	p.recompute()
	if len(testMatchIDs(p)) != 2 {
		t.Fatal("explicit expansion was lost on reopen")
	}
}

func TestResetShortcutRespectsExistingOverrides(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := newTestPicker([]session.Session{{Details: session.Details{ID: "one"}}}, map[string]view.RowMeta{})
	p.km = keys.Build(map[string][]string{"quit": {"ctrl-r"}})
	if p.km.Lookup("ctrl-r") != keys.Quit || strings.Contains(view.StripANSI(p.hintLine()), "ctrl-r reset") {
		t.Fatal("new default shadowed an existing shortcut or advertised a false binding")
	}
	p.km = keys.Build(map[string][]string{"reset_view": {"ctrl-y"}})
	p.scope = scopeLive
	if !strings.Contains(view.StripANSI(view.Help(p.km, 80, 240)), "ctrl-y") {
		t.Fatal("full key map ignored the custom reset key")
	}
	p.handle(ev{t: evCtrl, r: 'y'})
	if p.scope != scopeMain || p.archive != retention.ActiveOnly {
		t.Fatal("custom reset shortcut did not reset the view")
	}
}

func TestEnterOpensSessionWithoutHint(t *testing.T) {
	for _, tc := range []struct {
		name string
		meta view.RowMeta
	}{
		{"historical", view.RowMeta{}},
		{"held", view.RowMeta{Runtime: state.Runtime{State: state.Live}}},
		{"window", view.RowMeta{Runtime: state.Runtime{State: state.Live}, Locator: "@1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPicker([]session.Session{{Details: session.Details{ID: "one", Harness: "codex"}}}, map[string]view.RowMeta{"one": tc.meta})
			if got := p.enterHint(); got != "" {
				t.Fatalf("unexpected Session hint: %q", got)
			}
			if !p.handle(ev{t: evEnter}) || len(p.choice.Picked) != 1 || p.choice.Picked[0].ID != "one" {
				t.Fatal("Enter no longer opens the selected session")
			}
		})
	}
}

func TestEnterHintForGroupsAndSelections(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := newTestPicker([]session.Session{{Details: session.Details{ID: "a", Group: "run"}}, {Details: session.Details{ID: "b", Group: "run"}}}, map[string]view.RowMeta{})
	p.groupBy, p.collapsed["run"] = "run", true
	p.recompute()
	if p.enterHint() != "expand group" || p.handle(ev{t: evEnter}) {
		t.Fatal("Enter on a collapsed group should expand it")
	}
	if p.enterHint() != "collapse group" {
		t.Fatal("expanded group hint should describe collapsing")
	}
	p.cursor, p.visual = 1, 1
	if p.enterHint() != "mark selection" || p.handle(ev{t: evEnter}) || p.visual != -1 {
		t.Fatal("Enter in visual mode should mark the selection")
	}
	p.marks["a"], p.marks["b"] = true, true
	if p.enterHint() != "" || !p.handle(ev{t: evEnter}) || len(p.choice.Picked) != 2 {
		t.Fatal("Enter should open the marked set without an open hint")
	}
}

func TestSearchStillRequiresCommitThenOpen(t *testing.T) {
	p := newTestPicker([]session.Session{{Details: session.Details{ID: "a", Title: "alpha"}}, {Details: session.Details{ID: "b", Title: "beta"}}}, map[string]view.RowMeta{})
	p.dispatch(keys.Filter)
	for _, r := range "alpha" {
		p.handle(ev{t: evRune, r: r})
	}
	if p.handle(ev{t: evEnter}) || len(p.choice.Picked) != 0 || p.committed != mFilter {
		t.Fatal("first Enter should keep the filter without opening")
	}
	if !strings.Contains(view.StripANSI(p.hintLine()), "esc clear filter") {
		t.Fatal("committed filter should explain how to leave it")
	}
	if !p.handle(ev{t: evEnter}) || len(p.choice.Picked) != 1 || p.choice.Picked[0].ID != "a" {
		t.Fatal("second Enter should open the filtered selection")
	}
}

func TestEmptyViewShowsActiveFilterAndSearchState(t *testing.T) {
	p := newTestPicker([]session.Session{{Details: session.Details{ID: "a"}}, {Details: session.Details{ID: "b"}}}, map[string]view.RowMeta{})
	p.hostFilter = "unreachable"
	p.recompute()
	p.sc = &screen{cols: 100, rows: 24}
	frame := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	for _, want := range []string{"0/2 sessions", "No matching sessions", "unreachable"} {
		if !strings.Contains(frame, want) {
			t.Fatalf("empty view is missing %q:\n%s", want, frame)
		}
	}
	p.hostFilter = ""
	p.mode, p.query = mContent, "needle"
	p.recompute()
	if got := strings.Join(p.emptyStateLines(), "\n"); !strings.Contains(got, "searching transcript text") {
		t.Fatalf("pending search reported no results prematurely: %s", got)
	}
	p.searches[localSearch].query = "needle"
	if got := strings.Join(p.emptyStateLines(), "\n"); !strings.Contains(got, "No sessions match this search") {
		t.Fatalf("finished empty search has no explanation: %s", got)
	}
}

func TestHeaderKeepsCountsAndFiltersOnNarrowScreen(t *testing.T) {
	p := newTestPicker([]session.Session{{Details: session.Details{ID: "a"}}, {Details: session.Details{ID: "b"}}}, map[string]view.RowMeta{"a": {Runtime: state.Runtime{State: state.Live}}})
	p.scope, p.archive = scopeLive, retention.ActiveOnly
	p.recompute()
	p.sc = &screen{cols: 80, rows: 24}
	p.hostMux = "herdr-app"
	header := view.StripANSI(p.frameLines()[0])
	toolbar := view.StripANSI(p.frameLines()[p.geometry().toolbar.y])
	last := -1
	for _, want := range []string{"Client: herdr-app", "1/2 sessions"} {
		idx := strings.Index(header, want)
		if idx <= last {
			t.Fatalf("80-column header missing or out of order %q: %q", want, header)
		}
		last = idx
	}
	last = -1
	for _, want := range []string{"State: ↻ Live", "Group: ↻ None"} {
		idx := strings.Index(toolbar, want)
		if idx <= last {
			t.Fatalf("80-column toolbar missing or out of order %q: %q", want, toolbar)
		}
		last = idx
	}
	for _, width := range []int{80, 40} {
		p.sc.cols = width
		header = view.StripANSI(p.frameLines()[0])
		if view.Width(header) != width {
			t.Fatalf("header width mismatch (%d): %q", width, header)
		}
	}
}

func TestRowAndColumnNavigationKeys(t *testing.T) {
	p := newTestPicker([]session.Session{{Details: session.Details{ID: "a"}}, {Details: session.Details{ID: "b"}}}, nil)
	for _, key := range []rune{'j', 'k', 'l', 'h'} {
		p.handle(ev{t: evRune, r: key})
		switch key {
		case 'j':
			if p.cursor != 1 {
				t.Fatal("j did not move down")
			}
		case 'k':
			if p.cursor != 0 {
				t.Fatal("k did not move up")
			}
		case 'l':
			if p.selCol != 1 {
				t.Fatal("l did not move right")
			}
		case 'h':
			if p.selCol != 0 {
				t.Fatal("h did not move left")
			}
		}
	}
	p.handle(ev{t: evRight})
	if p.selCol != 1 {
		t.Fatal("right arrow did not select next column")
	}
	p.handle(ev{t: evLeft})
	if p.selCol != 0 {
		t.Fatal("left arrow did not select previous column")
	}
	for _, key := range []string{"A", "'", "w", "ctrl-a"} {
		if p.km.Lookup(key) != "" {
			t.Fatalf("retired default binding %q remains", key)
		}
	}
	if p.km.Lookup("T") != keys.Label {
		t.Fatal("tagging no longer accessible")
	}
}

func runViewKeys(t *testing.T, p *picker, open string, input ...string) string {
	t.Helper()
	out, err := os.CreateTemp(t.TempDir(), "terminal")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	key := func(name string) ev {
		e, ok := keyEvent(name)
		if !ok {
			t.Fatalf("unknown key %q", name)
		}
		return e
	}
	p.sc = &screen{out: out, rows: 24, cols: 120, events: make(chan ev, len(input)+1)}
	for _, name := range input {
		p.sc.events <- key(name)
	}
	p.sc.events <- ev{t: evCtrlC} // fail rather than block if the popup didn't close
	if p.handle(key(open)) || len(p.sc.events) != 1 {
		t.Fatalf("%s %v did not close just the popup", open, input)
	}
	return view.StripANSI(strings.Join(p.sc.lastFrame, "\n"))
}

func TestStateHotkeyCyclesAndPreviews(t *testing.T) {
	p := newTestPicker(
		[]session.Session{{Details: session.Details{ID: "one"}}, {Details: session.Details{ID: "two"}}},
		map[string]view.RowMeta{"one": {Runtime: state.Runtime{State: state.Live}}, "two": {Runtime: state.Runtime{State: state.Live}}},
	)
	p.scope, p.archive, p.cursor = scopeMain, retention.ActiveOnly, 1
	frame := runViewKeys(t, p, "t", "esc")
	for _, want := range []string{"State: ↻ Live top-level", "› Live top-level", "t cycle", "i search", "Esc close"} {
		if !strings.Contains(frame, want) {
			t.Fatalf("opening toggle missing %q:\n%s", want, frame)
		}
	}
	if p.stateLabel() != "Live top-level" {
		t.Fatalf("Esc lost opening toggle: %s", p.stateLabel())
	}
	// Cycle through empty views and wrap without losing the cursor.
	runViewKeys(t, p, "t", "t", "t", "t", "t", "t", "t", "t", "esc")
	if p.stateLabel() != "Top-level" || p.cursor != 1 {
		t.Fatalf("after wrap: state=%s cursor=%d", p.stateLabel(), p.cursor)
	}
	p.locations.scope = "tmux:test"
	p.scope, p.archive = scopeAll, retention.ArchivedOnly
	p.km = keys.Build(map[string][]string{"scope": {"j"}, "archive": {"ctrl-y"}})
	frame = runViewKeys(t, p, "ctrl-y", "t", "esc")
	if p.stateLabel() != "Top-level" || !strings.Contains(frame, "j cycle") {
		t.Fatalf("custom bindings or wrap missing:\n%s", frame)
	}
	runViewKeys(t, p, "j", "j", "ctrl-y", "esc")
	if p.stateLabel() != "Working" {
		t.Fatalf("remapped cycle keys: %s", p.stateLabel())
	}
}

func TestGroupHotkeyCyclesAndSearches(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := newTestPicker([]session.Session{{Details: session.Details{ID: "one", Labels: []string{"build=abc"}}}}, nil)
	p.groupBy, p.collapsed["old"] = "run", true
	// newTestPicker enables the "status" column, so cycling from "run" visits "state", "status", then "tag:build".
	runViewKeys(t, p, "b", "b", "b", "esc")
	if p.groupBy != "tag:build" || loadPrefs().groupBy() != p.groupBy || len(p.collapsed) != 0 {
		t.Fatalf("group=%q prefs=%+v folds=%v", p.groupBy, loadPrefs(), p.collapsed)
	}
	runViewKeys(t, p, "b", "x", "j", "esc")
	if p.groupBy != "" || loadPrefs().groupBy() != "" {
		t.Fatal("Esc should keep the wrapped toggle, not apply a browsed row")
	}
	frame := runViewKeys(t, p, "b", "i", "b", "u", "esc", "enter")
	if !strings.Contains(frame, "❯ bu") || p.groupBy != "tag:build" {
		t.Fatalf("cycle key was not literal in INSERT:\n%s", frame)
	}
	runViewKeys(t, p, "b", "b", "i", "x", "ctrl-c")
	if p.groupBy != "tag:build" || loadPrefs().groupBy() != p.groupBy {
		t.Fatal("Ctrl-C saved a preview")
	}
}

func TestPlainViewPopupKeepsTypeAhead(t *testing.T) {
	p := newTestPicker(nil, nil)
	p.Config.PopupVim = new(bool)
	p.scope, p.archive = scopeMain, retention.ActiveOnly
	runViewKeys(t, p, "t", "esc")
	if p.stateLabel() != "Top-level" {
		t.Fatal("plain popup toggled on cancel")
	}
	runViewKeys(t, p, "t", "w", "o", "enter")
	if p.stateLabel() != "Working" {
		t.Fatal("plain popup lost type-ahead")
	}
}

func TestUngroupedViewPersists(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := newTestPicker(nil, nil)
	p.groupBy = "dir"
	chooseViewForTest(t, p, keys.GroupBy, "None")
	if p.groupBy != "" || loadPrefs().groupBy() != "" {
		t.Fatal("None grouping did not survive reopen")
	}
}
