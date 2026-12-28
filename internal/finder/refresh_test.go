package finder

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestRefreshRecognizesHarnessExecutable(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const id = "10000000-0000-4000-8000-000000000042"
	cfg := config.Default()
	dir := t.TempDir()
	saved := session.Session{Details: session.Details{ID: id, Harness: "antigravity", Dir: dir}, Created: time.Now()}
	dst := mux.Location{Instance: "fixture", SessionID: "$1", WindowID: "@1"}
	refresh := func(start string) HostUpdate {
		t.Helper()
		p := newTestPicker(nil, nil)
		p.Config, p.mx = cfg, &catalogMux{}
		p.Reindex = func() HostUpdate {
			// A mux without a foreground PID can identify an explicit resume,
			// but the executable and directory alone cannot identify a Session.
			inv := mux.Inventory{Complete: true, Windows: map[string]mux.LocationRecord{dst.Key(): {Location: dst}}}
			inv.FinalizeForConfig([]mux.Pane{{ID: "%42", Locator: "%42", Location: dst, Cwd: dir, Cmd: "agy", Start: start}}, cfg)
			return HostUpdate{Config: cfg, Sessions: []session.Session{saved}, Inventory: &inv}
		}
		p.reindexReady = make(chan HostUpdate, 1)
		p.kickReindex()
		select {
		case update := <-p.reindexReady:
			if len(update.Targets.Keys[id]) != 0 {
				t.Fatalf("startup command granted a verified Target: %v", update.Targets.Keys)
			}
			return update
		case <-time.After(3 * time.Second):
			t.Fatal("metadata refresh did not complete")
			return HostUpdate{}
		}
	}

	linked := refresh("agy --conversation " + id)
	if row := linked.Meta[id]; row.Locator != "%42" || row.LocationKey != dst.Key() || row.State != state.Live {
		t.Fatalf("refreshed Antigravity Session = %+v, want live at %%42", row)
	}
	unlinked := refresh("agy")
	if row, ok := unlinked.Meta[id]; !ok || row.Locator != "" || row.State == state.Live {
		t.Fatalf("unlinked agy pane claimed saved Session: %+v", unlinked.Meta)
	}
	if !slices.ContainsFunc(unlinked.Sessions, func(s session.Session) bool {
		return s.LivePane == "%42" && s.Harness == "agy" && unlinked.Meta[s.ID].Locator == "%42"
	}) {
		t.Fatalf("missing native agy pane: %+v", unlinked.Sessions)
	}
}

func newTestPicker(sessions []session.Session, meta map[string]view.RowMeta) *picker {
	p := &picker{View: View{Config: config.Config{Columns: []string{"status", "name", "title"}},
		Sessions: sessions,
		Meta:     meta}, collapsed: map[string]bool{},
		marks:  map[string]bool{},
		visual: -1,
		km:     keys.Build[[]string](nil),
	}
	p.recompute()
	return p
}

func testMatchIDs(p *picker) []string {
	var out []string
	for mi := range p.matches {
		if s, ok := p.rowSession(mi); ok {
			out = append(out, s.ID)
		}
	}
	return out
}

func TestStateSelection(t *testing.T) {
	p := newTestPicker([]session.Session{
		{Details: session.Details{ID: "work"}},
		{Details: session.Details{ID: "need"}},
		{Details: session.Details{ID: "idle"}},
		{Details: session.Details{ID: "dead"}},
		{Details: session.Details{ID: "sub", Subagent: true}},
		{Details: session.Details{ID: "worker", Labels: []string{"ax.parent=work"}}},
		{Details: session.Details{ID: "remote", Labels: []string{"ax.parent=unknown"}}, Host: "peer"},
		{Details: session.Details{ID: "stopped", Labels: []string{"ax.parent=work"}}},
		{Details: session.Details{ID: "old", Archived: true, Labels: []string{"ax.parent=work"}}},
	}, map[string]view.RowMeta{
		"work":        {Runtime: state.Runtime{State: state.Live, Activity: state.Working}},
		"need":        {Runtime: state.Runtime{State: state.Live, Waiting: "input"}},
		"idle":        {Runtime: state.Runtime{State: state.Live, Activity: state.Idle}},
		"sub":         {Runtime: state.Runtime{State: state.Live, Activity: state.Idle}},
		"worker":      {Runtime: state.Runtime{State: state.Live, Waiting: "auth"}},
		"peer/remote": {Runtime: state.Runtime{State: state.Live, Activity: state.Working}},
	})
	for i, tc := range []struct {
		label string
		ids   string
		live  int
	}{
		{"Top-level", "work need idle dead", 3},
		{"Live top-level", "work need idle", 3},
		{"Needs you", "need worker", 2},
		{"Working", "work remote", 2},
		{"Idle", "idle sub", 2},
		{"All + subagents", "work need idle dead sub worker remote stopped", 6},
		{"Live + subagents", "work need idle sub worker remote", 6},
		{"Subagents", "sub worker remote stopped", 3},
		{"Archived", "old", 0},
	} {
		chooseViewForTest(t, p, keys.Scope, tc.label)
		ids := testMatchIDs(p)
		if strings.Join(ids, " ") != tc.ids || p.stateLabel() != tc.label || stateChoices[i].label != tc.label {
			t.Fatalf("selected %s: state %s, rows %v, menu item %d = %s", tc.label, p.stateLabel(), ids, i, stateChoices[i].label)
		}
		if m := p.summary; m.Sessions != len(ids) || m.Live != tc.live || m.Total != 9 {
			t.Fatalf("%s: counts %+v, rows %v", tc.label, m, ids)
		}
		if !strings.Contains(view.StripANSI(p.frameLines()[p.geometry().toolbar.y]), tc.label) {
			t.Fatalf("toolbar does not identify %s", tc.label)
		}
	}
}

func TestDelegationRefreshKeepsVisibleSelection(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sessions := []session.Session{
		{Details: session.Details{ID: "worker", Parent: "fork-source"}},
		{Details: session.Details{ID: "root"}},
	}
	p := newTestPicker(sessions, map[string]view.RowMeta{
		"worker": {Runtime: state.Runtime{State: state.Live}},
		"root":   {Runtime: state.Runtime{State: state.Live}},
	})
	chooseViewForTest(t, p, keys.Scope, "Live top-level")
	p.marks["worker"], p.marks["root"] = true, true
	p.toggleVisual()
	refresh := func(label string) {
		t.Helper()
		next := append([]session.Session(nil), sessions...)
		if label != "" {
			next[0].Labels = []string{label}
		}
		p.applyReindex(HostUpdate{Config: p.Config, Sessions: next, Meta: p.Meta, metadataApplied: true})
	}
	refresh("ax.parent=one")
	if cur, ok := p.cur(); !ok || cur.ID != "root" || p.stateLabel() != "Live top-level" || p.visual != -1 || !p.marks["worker"] || !p.marks["root"] {
		t.Fatalf("stale Live top-level selection: current=%s marks=%v visual=%d", cur.ID, p.marks, p.visual)
	}
	chooseViewForTest(t, p, keys.Scope, "Subagents")
	if cur, ok := p.cur(); !ok || cur.ID != "worker" || cur.Subagent || cur.Parent != "fork-source" || len(p.selection()) != 2 {
		t.Fatalf("switching scope changed lineage or lost marks: %+v, %v", cur, p.marks)
	}
	refresh("ax.parent=two")
	if cur, ok := p.cur(); !ok || cur.ID != "worker" || !p.marks["worker"] || p.stateLabel() != "Subagents" {
		t.Fatalf("lost visible worker after relabel: %+v, %v", cur, p.marks)
	}
	refresh("")
	if _, ok := p.cur(); ok || len(p.matches) != 0 || len(p.selection()) != 2 {
		t.Fatal("removing the label should clear the child cursor but keep explicit marks")
	}
	chooseViewForTest(t, p, keys.Scope, "Live top-level")
	if p.summary.Sessions != 2 || p.matchIndexOf("worker") < 0 {
		t.Fatal("former worker did not return to Live top-level")
	}
}

func TestStateMarksSpanSubagentsAndArchived(t *testing.T) {
	p := newTestPicker([]session.Session{
		{Details: session.Details{ID: "worker", Labels: []string{"ax.parent=root"}}},
		{Details: session.Details{ID: "old", Archived: true}},
	}, nil)
	chooseViewForTest(t, p, keys.Scope, "Subagents")
	p.dispatch(keys.Mark)
	chooseViewForTest(t, p, keys.Scope, "Archived")
	p.dispatch(keys.Mark)
	if got := p.selection(); len(got) != 2 || got[0].ID != "worker" || got[1].ID != "old" {
		t.Fatalf("mixed active and archived selection = %+v", got)
	}
}

func TestDelegationTagEditSearchAndGroup(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := newTestPicker([]session.Session{{Details: session.Details{ID: "worker"}}}, nil)
	p.Config.Columns = []string{"tags", "name"}
	p.applyLabelEdit(p.selection(), "ax.parent=one")
	if len(p.matches) != 0 {
		t.Fatal("tagged worker still visible in All")
	}
	chooseViewForTest(t, p, keys.Scope, "All + subagents")
	chooseViewForTest(t, p, keys.GroupBy, "Tag: ax.parent")
	if len(p.groupRows) != 1 || p.groupRows[0].label != "ax.parent=one" || loadPrefs().groupBy() != "tag:ax.parent" {
		t.Fatalf("missing saved delegation group: %+v", p.groupRows)
	}
	typeFilter(p, "ax.parent=one")
	p.handle(ev{t: evEnter})
	if p.summary.Sessions != 1 {
		t.Fatal("exact delegation tag search hid the worker")
	}
	p.applyLabelEdit(p.Sessions, "ax.parent=two")
	if p.summary.Sessions != 0 {
		t.Fatal("old tag still matched after relabel")
	}
	p.handle(ev{t: evEsc})
	if len(p.groupRows) != 1 || p.groupRows[0].label != "ax.parent=two" {
		t.Fatalf("stale delegation group: %+v", p.groupRows)
	}
	chooseViewForTest(t, p, keys.Scope, "Subagents")
	p.applyLabelEdit(p.Sessions, "-ax.parent")
	if p.summary.Sessions != 0 || p.open() {
		t.Fatal("untagged worker was still selectable in Subagents")
	}
}

func chooseViewForTest(t *testing.T, p *picker, action keys.Action, label string) {
	t.Helper()
	out, err := os.CreateTemp(t.TempDir(), "terminal")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { out.Close() })
	p.sc = &screen{out: out, cols: 160, rows: 24, events: make(chan ev, len(label)+2)}
	if label != "" && p.Config.PopupVimOn() {
		p.sc.events <- ev{t: evRune, r: 'i'}
	}
	for _, r := range label {
		p.sc.events <- ev{t: evRune, r: r}
	}
	if label == "" {
		p.sc.events <- ev{t: evCtrlC}
	} else {
		p.sc.events <- ev{t: evEnter}
	}
	p.dispatch(action)
}

func TestViewSelectionCanCancel(t *testing.T) {
	p := newTestPicker(nil, nil)
	p.scope, p.archive, p.groupBy = scopeWorking, retention.All, "host"
	chooseViewForTest(t, p, keys.Scope, "")
	chooseViewForTest(t, p, keys.GroupBy, "")
	if p.scope != scopeWorking || p.archive != retention.All || p.groupBy != "host" {
		t.Fatal("cancel changed the view")
	}
}

func TestMetaRefreshRecomputesAllScopeInsertFilter(t *testing.T) {
	sessions := []session.Session{
		{Details: session.Details{ID: "left", Name: "left"}},
		{Details: session.Details{ID: "right", Name: "right"}},
	}

	for _, tc := range []struct {
		name      string
		committed bool
	}{
		{name: "open filter"},
		{name: "committed filter", committed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPicker(sessions, map[string]view.RowMeta{
				"left":  {Runtime: state.Runtime{State: state.Live, Activity: state.Working}},
				"right": {Runtime: state.Runtime{State: state.Live, Activity: state.Idle}},
			})
			p.Config.Columns = []string{"activity", "name"}
			p.selCol = 0
			p.recompute()

			typeFilter(p, "working")
			if got := testMatchIDs(p); len(got) != 1 || got[0] != "left" {
				t.Fatalf("initial activity filter = %v, want left", got)
			}
			if tc.committed {
				p.handle(ev{t: evEnter})
				if p.mode != mNormal || p.committed != mFilter {
					t.Fatalf("filter did not commit: mode=%d committed=%d", p.mode, p.committed)
				}
			}
			if p.scope != scopeMain {
				t.Fatalf("test requires Main scope, got %v", p.scope)
			}

			p.applyTestMetadata(map[string]view.RowMeta{
				"left":  {Runtime: state.Runtime{State: state.Live, Activity: state.Idle}},
				"right": {Runtime: state.Runtime{State: state.Live, Activity: state.Working}},
			})
			if got := testMatchIDs(p); len(got) != 1 || got[0] != "right" {
				t.Fatalf("activity filter after metadata refresh = %v, want right", got)
			}
		})
	}
}

func TestCommittedFilterRefreshKeepsCursorOnHighlightedSession(t *testing.T) {
	sessions := []session.Session{
		{Details: session.Details{ID: "left", Name: "left"}},
		{Details: session.Details{ID: "picked", Name: "picked"}},
		{Details: session.Details{ID: "right", Name: "right"}},
	}
	p := newTestPicker(sessions, map[string]view.RowMeta{
		"left":   {Runtime: state.Runtime{State: state.Live, Activity: state.Working}},
		"picked": {Runtime: state.Runtime{State: state.Live, Activity: state.Working}},
		"right":  {Runtime: state.Runtime{State: state.Live, Activity: state.Idle}},
	})
	p.Config.Columns = []string{"activity", "name"}
	p.selCol = 0
	p.recompute()
	typeFilter(p, "working")
	p.handle(ev{t: evEnter})
	p.cursor = 1

	p.applyTestMetadata(map[string]view.RowMeta{
		"left":   {Runtime: state.Runtime{State: state.Live, Activity: state.Idle}},
		"picked": {Runtime: state.Runtime{State: state.Live, Activity: state.Working}},
		"right":  {Runtime: state.Runtime{State: state.Live, Activity: state.Working}},
	})

	if s, ok := p.cur(); !ok || s.ID != "picked" {
		t.Fatalf("cursor after filtered refresh = ok=%v session=%+v, want picked", ok, s)
	}
	if !p.open() {
		t.Fatal("Enter did not pick the highlighted session")
	}
	if got := p.choice.Picked; len(got) != 1 || got[0].ID != "picked" {
		t.Fatalf("picked after filtered refresh = %+v, want picked", got)
	}
}

func TestSortKeepsCursorOnHighlightedSession(t *testing.T) {
	p := newTestPicker([]session.Session{
		{Details: session.Details{ID: "picked", Name: "picked", Cost: 10, HasCost: true}},
		{Details: session.Details{ID: "rich", Name: "rich", Cost: 100, HasCost: true}},
		{Details: session.Details{ID: "cheap", Name: "cheap", Cost: 1, HasCost: true}},
	}, map[string]view.RowMeta{})
	p.Config.Columns = []string{"cost", "name"}
	p.selCol = 0
	p.cursor = 0

	p.sortBy(0)

	if s, ok := p.cur(); !ok || s.ID != "picked" {
		t.Fatalf("cursor after sort = ok=%v session=%+v, want picked", ok, s)
	}
}

func TestArchiveFilterCycle(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	p := newTestPicker([]session.Session{
		{Details: session.Details{ID: "active"}},
		{Details: session.Details{ID: "archived", Archived: true}},
	}, map[string]view.RowMeta{})

	ids := func() []string {
		var out []string
		for mi := range p.matches {
			if s, ok := p.rowSession(mi); ok {
				out = append(out, s.ID)
			}
		}
		return out
	}
	if got := ids(); len(got) != 1 || got[0] != "active" {
		t.Fatalf("default archive filter should show active only, got %v", got)
	}
	chooseViewForTest(t, p, keys.Archive, "Archived")
	if p.archive != retention.ArchivedOnly {
		t.Fatalf("after archive cycle, got %v", p.archive)
	}
	if got := ids(); len(got) != 1 || got[0] != "archived" {
		t.Fatalf("archived-only filter should show archived row, got %v", got)
	}
	chooseViewForTest(t, p, keys.Archive, "Top-level")
	if p.archive != retention.ActiveOnly {
		t.Fatalf("returning to Top-level should restore active-only filter, got %v", p.archive)
	}
	if got := ids(); len(got) != 1 || got[0] != "active" {
		t.Fatalf("Top-level should show active row only, got %v", got)
	}
}

func TestStateHeaderMatchesMenu(t *testing.T) {
	p := newTestPicker(nil, nil)
	for _, choice := range stateChoices {
		chooseViewForTest(t, p, keys.Scope, choice.label)
		want := "State: ↻ " + choice.label + "  Group: ↻ None"
		if got := view.StripANSI(p.sessionsToolbarSegment()); got != want {
			t.Fatalf("selected %s: toolbar %q, want %q", choice.label, got, want)
		}
		if strings.Contains(view.StripANSI(p.sessionsToolbarSegment()), "…") {
			t.Fatalf("toolbar truncated option %s with ellipsis: %q", choice.label, view.StripANSI(p.sessionsToolbarSegment()))
		}
	}
	// Long group labels must not be truncated with an ellipsis either.
	p.groupBy = "tag:environment"
	if got := view.StripANSI(p.sessionsToolbarSegment()); !strings.Contains(got, "Group: ↻ Tag: environment") || strings.Contains(got, "…") {
		t.Fatalf("group toolbar truncated: %q", got)
	}
}

func rejectArchivePrompt(t *testing.T) func(string) bool {
	return func(msg string) bool {
		t.Fatalf("unexpected archive prompt: %s", msg)
		return false
	}
}

func TestToggleArchivedArchivesSelectionAndHidesFromActiveView(t *testing.T) {
	p := newTestPicker([]session.Session{{Details: session.Details{ID: "active"}}}, map[string]view.RowMeta{"active": {}})
	var got []ArchiveChange
	p.confirmFn = rejectArchivePrompt(t)
	p.OnArchive = func(changes []ArchiveChange) map[string]error {
		got = append(got, changes...)
		return nil
	}

	p.dispatch(keys.ToggleArchived)
	if got := view.StripANSI(p.notice); got != "archived 1 session" {
		t.Fatalf("archive notice: %q", got)
	}
	if len(got) != 1 || got[0].Session.ID != "active" || !got[0].Archived {
		t.Fatalf("archive changes = %+v, want active -> archived", got)
	}
	if !p.Sessions[0].Archived || !p.Meta["active"].Archived {
		t.Fatalf("successful archive did not update picker state: session=%+v meta=%+v", p.Sessions[0], p.Meta["active"])
	}
	if ids := testMatchIDs(p); len(ids) != 0 {
		t.Fatalf("archived row should leave active-only view, got %v", ids)
	}
	p.archive = retention.ArchivedOnly
	p.recompute()
	if ids := testMatchIDs(p); len(ids) != 1 || ids[0] != "active" {
		t.Fatalf("archived row should appear in archived view, got %v", ids)
	}
}

func TestToggleArchivedMixedLiveSelectionWithoutPrompt(t *testing.T) {
	const pane = "pane-0123456789abcdef01234567"
	p := newTestPicker([]session.Session{
		{Details: session.Details{ID: pane}, LivePane: "block"},
		{Details: session.Details{ID: "live", Archived: true}},
		{Details: session.Details{ID: "saved"}},
	}, map[string]view.RowMeta{
		pane:   {Runtime: state.Runtime{State: state.Live}},
		"live": {Runtime: state.Runtime{State: state.Live}, Archived: true},
	})
	p.archive = retention.All
	p.recompute()
	p.confirmFn = rejectArchivePrompt(t)
	p.OnArchive = func(changes []ArchiveChange) map[string]error {
		if len(changes) != 3 || !changes[0].Archived || changes[1].Archived || !changes[2].Archived {
			t.Fatalf("mixed archive changes: %+v", changes)
		}
		return nil
	}
	for range 3 {
		p.toggleMark()
	}
	p.handle(ev{t: evRune, r: 'D'})
	if !p.Meta[pane].Archived || p.Meta["live"].Archived || !p.Meta["saved"].Archived || len(p.marks) != 0 {
		t.Fatalf("mixed selection: %+v, marks=%v", p.Meta, p.marks)
	}
	if got := view.StripANSI(p.notice); got != "archived 2 sessions  ·  unarchived 1 session" {
		t.Fatalf("mixed notice: %q", got)
	}
}

func TestToggleArchivedLastLivePane(t *testing.T) {
	const id = "pane-0123456789abcdef01234567"
	for _, group := range []string{"", "dir"} {
		t.Run("group="+group, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			row := session.Session{Details: session.Details{ID: id, Dir: t.TempDir(), Harness: "omp"}, LivePane: "block", ArchiveOwner: "first"}
			p := newTestPicker([]session.Session{row}, map[string]view.RowMeta{id: {Runtime: state.Runtime{State: state.Live}}})
			p.sc = &screen{cols: 120, rows: 30}
			p.groupBy = group
			p.confirmFn = rejectArchivePrompt(t)
			p.OnArchive = func([]ArchiveChange) map[string]error { return nil }
			for _, filter := range []retention.ArchiveFilter{retention.ActiveOnly, retention.ArchivedOnly} {
				p.archive = filter
				p.recompute()
				p.cursor = p.matchIndexOf(id)
				p.handle(ev{t: evRune, r: 'D'})
				frame := view.StripANSI(strings.Join(p.frameLines(), "\n"))
				if len(p.matches) != 0 || p.cursor != 0 || !strings.Contains(frame, "No matching sessions") {
					t.Fatalf("last row in filter %v: cursor=%d\n%s", filter, p.cursor, frame)
				}
			}
			p.archive = retention.ActiveOnly
			p.recompute()
			p.cursor = p.matchIndexOf(id)
			p.dispatch(keys.ToggleArchived)
			p.applyReindex(HostUpdate{Config: p.Config, Sessions: []session.Session{row}})
			if len(p.matches) != 0 {
				t.Fatal("in-flight reindex resurrected the archived pane")
			}
			row.ArchiveOwner = "second"
			p.applyReindex(HostUpdate{Config: p.Config, Sessions: []session.Session{row}})
			if p.matchIndexOf(id) < 0 || p.Meta[id].Archived {
				t.Fatal("old picker edit hid a different conversation in the same pane")
			}
		})
	}
}

func TestToggleArchivedNextRefreshHonorsExternalChange(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	row := session.Session{Details: session.Details{ID: "saved"}}
	p := newTestPicker([]session.Session{row}, map[string]view.RowMeta{"saved": {}})
	p.OnArchive = func([]ArchiveChange) map[string]error { return nil }
	p.dispatch(keys.ToggleArchived)
	p.Reindex = func() HostUpdate { return HostUpdate{Config: p.Config, Sessions: []session.Session{row}} }
	p.reindexReady = make(chan HostUpdate, 1)
	p.kickReindex()
	select {
	case update := <-p.reindexReady:
		p.applyReindex(update)
	case <-time.After(3 * time.Second):
		t.Fatal("refresh did not complete")
	}
	if p.matchIndexOf("saved") < 0 || p.Meta["saved"].Archived {
		t.Fatal("stale picker edit overrode newer unarchive")
	}
}

func TestToggleArchivedArchivesVisualSelectionAndHidesFromActiveView(t *testing.T) {
	sessions := make([]session.Session, 8)
	meta := map[string]view.RowMeta{}
	for i := range sessions {
		id := fmt.Sprintf("session-%d", i+1)
		sessions[i] = session.Session{Details: session.Details{ID: id}}
		meta[id] = view.RowMeta{}
	}
	p := newTestPicker(sessions, meta)
	p.confirmFn = rejectArchivePrompt(t)
	var got []ArchiveChange
	p.OnArchive = func(changes []ArchiveChange) map[string]error {
		got = append(got, changes...)
		return nil
	}

	p.dispatch(keys.Visual)
	p.move(6)
	p.dispatch(keys.ToggleArchived)

	if len(got) != 7 {
		t.Fatalf("visual archive changes = %d, want 7: %+v", len(got), got)
	}
	for i, ch := range got {
		wantID := fmt.Sprintf("session-%d", i+1)
		if ch.Session.ID != wantID || !ch.Archived {
			t.Fatalf("visual archive change %d = %+v, want %s archived", i, ch, wantID)
		}
	}
	if ids := testMatchIDs(p); len(ids) != 1 || ids[0] != "session-8" {
		t.Fatalf("visual archived rows should leave active-only view, got %v", ids)
	}
	if s, ok := p.cur(); !ok || s.ID != "session-8" {
		t.Fatalf("cursor after visual archive = ok=%v session=%+v, want session-8", ok, s)
	}
	if len(p.marks) != 0 || p.visual != -1 {
		t.Fatalf("selection should clear after visual archive: marks=%v visual=%d", p.marks, p.visual)
	}
}

func TestToggleArchivedHidesRowAndMovesSelectionToVisibleSession(t *testing.T) {
	p := newTestPicker([]session.Session{
		{Details: session.Details{ID: "first"}},
		{Details: session.Details{ID: "second"}},
		{Details: session.Details{ID: "third"}},
	}, map[string]view.RowMeta{"first": {}, "second": {}, "third": {}})
	p.cursor = 1
	p.confirmFn = rejectArchivePrompt(t)
	p.OnArchive = func(changes []ArchiveChange) map[string]error { return nil }

	p.dispatch(keys.ToggleArchived)

	ids := testMatchIDs(p)
	if len(ids) != 2 || ids[0] != "first" || ids[1] != "third" {
		t.Fatalf("archived row should leave unarchived view immediately, got %v", ids)
	}
	if s, ok := p.cur(); !ok || s.ID != "third" {
		t.Fatalf("cursor should move to a visible remaining row, got ok=%v session=%+v", ok, s)
	}
	if !p.Sessions[1].Archived || !p.Meta["second"].Archived {
		t.Fatalf("archive state mismatch after success: session=%+v meta=%+v", p.Sessions[1], p.Meta["second"])
	}
}

func TestToggleArchivedUnarchivesSelectionAndRestoresActiveView(t *testing.T) {
	p := newTestPicker(
		[]session.Session{{Details: session.Details{ID: "restored", Archived: true}}},
		map[string]view.RowMeta{"restored": {Archived: true}},
	)
	p.archive = retention.ArchivedOnly
	p.recompute()
	if ids := testMatchIDs(p); len(ids) != 1 || ids[0] != "restored" {
		t.Fatalf("archived-only view should start on archived row, got %v", ids)
	}
	var got []ArchiveChange
	p.confirmFn = rejectArchivePrompt(t)
	p.OnArchive = func(changes []ArchiveChange) map[string]error {
		got = append(got, changes...)
		return nil
	}

	p.dispatch(keys.ToggleArchived)
	if len(got) != 1 || got[0].Session.ID != "restored" || got[0].Archived {
		t.Fatalf("archive changes = %+v, want restored -> unarchived", got)
	}
	if p.Sessions[0].Archived || p.Meta["restored"].Archived {
		t.Fatalf("successful unarchive did not update picker state: session=%+v meta=%+v", p.Sessions[0], p.Meta["restored"])
	}
	if ids := testMatchIDs(p); len(ids) != 0 {
		t.Fatalf("unarchived row should leave archived-only view, got %v", ids)
	}
	p.archive = retention.ActiveOnly
	p.recompute()
	if ids := testMatchIDs(p); len(ids) != 1 || ids[0] != "restored" {
		t.Fatalf("unarchived row should return to active-only view, got %v", ids)
	}
}

func TestArchiveSelectionSkipsCollapsedGroupHeaders(t *testing.T) {
	for _, tc := range []struct{ selected, want string }{{"first", "third"}, {"third", "first"}} {
		t.Run(tc.selected, func(t *testing.T) {
			p := newTestPicker([]session.Session{
				{Details: session.Details{ID: "first", Dir: "/projects/first"}},
				{Details: session.Details{ID: "middle", Dir: "/projects/middle"}},
				{Details: session.Details{ID: "third", Dir: "/projects/third"}},
			}, map[string]view.RowMeta{})
			p.groupBy = "dir"
			p.collapsed["/projects/middle"] = true
			p.confirmFn = rejectArchivePrompt(t)
			p.OnArchive = func([]ArchiveChange) map[string]error { return nil }
			p.recompute()
			p.cursor = p.matchIndexOf(tc.selected)
			p.dispatch(keys.ToggleArchived)
			if s, ok := p.cur(); !ok || s.ID != tc.want {
				t.Fatalf("archiving %s selected %+v (session=%t), want %s", tc.selected, s, ok, tc.want)
			}
			if !p.collapsed["/projects/middle"] {
				t.Fatal("archiving changed the collapsed group")
			}
		})
	}
}

func TestToggleArchivedFailedArchiveHidesLocally(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := newTestPicker([]session.Session{{Details: session.Details{ID: "live"}}}, map[string]view.RowMeta{"live": {Runtime: state.Runtime{State: state.Live}}})
	p.confirmFn = rejectArchivePrompt(t)
	p.OnArchive = func([]ArchiveChange) map[string]error {
		return map[string]error{"live": errors.New("metadata: permission denied")}
	}

	p.dispatch(keys.ToggleArchived)
	if p.Sessions[0].Archived || p.Meta["live"].Archived {
		t.Fatalf("failed archive changed picker state: session=%+v meta=%+v", p.Sessions[0], p.Meta["live"])
	}
	p.applyReindex(HostUpdate{Sessions: slices.Clone(p.Sessions), Config: p.Config})
	if ids := testMatchIDs(p); len(ids) != 0 {
		t.Fatalf("failed archive resurfaced after refresh: %v", ids)
	}
	if got := view.StripANSI(p.notice); !strings.Contains(got, "failed 1: metadata: permission denied") {
		t.Fatalf("notice = %q, want failure detail", got)
	}
	p.resetView()
	if ids := testMatchIDs(p); !slices.Equal(ids, []string{"live"}) {
		t.Fatalf("reset lost locally hidden row: %v", ids)
	}
}

func TestToggleArchivedMixedFailureHidesEntireSelection(t *testing.T) {
	p := newTestPicker([]session.Session{
		{Details: session.Details{ID: "live"}},
		{Details: session.Details{ID: "done"}},
	}, map[string]view.RowMeta{"live": {Runtime: state.Runtime{State: state.Live}}, "done": {}})
	p.marks["live"] = true
	p.marks["done"] = true
	p.confirmFn = rejectArchivePrompt(t)
	p.OnArchive = func([]ArchiveChange) map[string]error {
		return map[string]error{"live": errors.New("metadata: permission denied")}
	}

	p.dispatch(keys.ToggleArchived)

	if ids := testMatchIDs(p); len(ids) != 0 {
		t.Fatalf("selection resurfaced after partial failure: %v", ids)
	}
	if p.Sessions[0].Archived {
		t.Fatalf("failed live row should not be archived: %+v", p.Sessions[0])
	}
	if !p.Sessions[1].Archived {
		t.Fatalf("successful done row should be archived: %+v", p.Sessions[1])
	}
	got := view.StripANSI(p.notice)
	if !strings.Contains(got, "archived 1 session") || !strings.Contains(got, "failed 1: metadata: permission denied") {
		t.Fatalf("notice = %q, want success count and failure detail", got)
	}
}

func TestToggleArchivedSurvivesStaleReindex(t *testing.T) {
	p := newTestPicker([]session.Session{
		{Details: session.Details{ID: "first"}},
		{Details: session.Details{ID: "second"}},
		{Details: session.Details{ID: "third"}},
	}, map[string]view.RowMeta{"first": {}, "second": {}, "third": {}})
	p.confirmFn = rejectArchivePrompt(t)
	p.OnArchive = func([]ArchiveChange) map[string]error { return nil }

	p.dispatch(keys.Visual)
	p.move(1)
	p.dispatch(keys.ToggleArchived)
	if ids := testMatchIDs(p); len(ids) != 1 || ids[0] != "third" {
		t.Fatalf("archived rows should hide before reindex, got %v", ids)
	}

	p.applyReindex(HostUpdate{
		Sessions: []session.Session{{Details: session.Details{ID: "first"}}, {Details: session.Details{ID: "second"}}, {Details: session.Details{ID: "third"}}},
		Config:   p.Config,
	})

	if ids := testMatchIDs(p); len(ids) != 1 || ids[0] != "third" {
		t.Fatalf("stale reindex resurrected archived rows, got %v", ids)
	}
	if !p.Sessions[0].Archived || !p.Sessions[1].Archived || p.Sessions[2].Archived {
		t.Fatalf("archive overlay after stale reindex = %+v", p.Sessions)
	}
}

func TestToggleArchivedBulkSelectionBatchesStateMutation(t *testing.T) {
	const selected = 600
	const total = 750
	sessions := make([]session.Session, total)
	meta := make(map[string]view.RowMeta, total)
	for i := range sessions {
		id := fmt.Sprintf("bulk-%04d", i)
		sessions[i] = session.Session{Details: session.Details{ID: id}}
		meta[id] = view.RowMeta{}
	}
	p := newTestPicker(sessions, meta)
	for i := 0; i < selected; i++ {
		p.marks[sessions[i].ID] = true
	}
	p.confirmFn = rejectArchivePrompt(t)
	var calls int
	p.OnArchive = func(changes []ArchiveChange) map[string]error {
		calls++
		if len(changes) != selected {
			t.Fatalf("archive callback got %d changes, want %d", len(changes), selected)
		}
		return nil
	}

	p.dispatch(keys.ToggleArchived)

	if calls != 1 {
		t.Fatalf("archive callback calls = %d, want 1", calls)
	}
	if ids := testMatchIDs(p); len(ids) != total-selected {
		t.Fatalf("visible rows after bulk archive = %d, want %d", len(ids), total-selected)
	}
	for i := 0; i < selected; i++ {
		if !p.Sessions[i].Archived {
			t.Fatalf("selected row %d was not archived: %+v", i, p.Sessions[i])
		}
	}
	if len(p.marks) != 0 || p.visual != -1 {
		t.Fatalf("bulk archive should clear selection: marks=%d visual=%d", len(p.marks), p.visual)
	}
}

func TestOldFilterPreferencesAreNotSaved(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := os.MkdirAll(filepath.Dir(prefsPath()), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(prefsPath(), []byte(`{"scope":2,"archive":2,"activeOnly":true,"groupBy":"host"}`), 0600); err != nil {
		t.Fatal(err)
	}
	prefs := loadPrefs()
	if prefs.groupBy() != "host" {
		t.Fatal("lost grouping preference")
	}
	savePrefs(prefs)
	data, err := os.ReadFile(prefsPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"scope", "archive", "activeOnly"} {
		if strings.Contains(string(data), key) {
			t.Fatalf("retained narrowing preference %s", key)
		}
	}
}

func TestPrefsDefaultGroupByDir(t *testing.T) {
	if got := (uiPrefs{}).groupBy(); got != "dir" {
		t.Fatalf("default groupBy = %q, want dir", got)
	}
}

func TestLoadPrefsDefaultsAllScope(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	got := loadPrefs()
	if got.groupBy() != "dir" {
		t.Fatalf("missing prefs default groupBy = %q, want dir", got.groupBy())
	}
}

func TestPrefsGroupByRoundTrip(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)

	savePrefs(uiPrefs{GroupBy: "dir"})
	got := loadPrefs()
	if got.GroupBy != "dir" {
		t.Fatalf("GroupBy should round-trip as 'dir', got %q", got.GroupBy)
	}

	savePrefs(uiPrefs{GroupBy: got.GroupBy})
	got2 := loadPrefs()
	if got2.GroupBy != "dir" {
		t.Fatalf("GroupBy should survive scope-only save, got %q", got2.GroupBy)
	}

	savePrefs(uiPrefs{GroupBy: ""})
	got3 := loadPrefs()
	if got3.GroupBy != "" {
		t.Fatalf("empty GroupBy should round-trip as empty string, got %q", got3.GroupBy)
	}
}

func TestPrefsCollapsedRoundTrip(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)

	savePrefs(uiPrefs{GroupBy: "dir", Collapsed: []string{"/src/blog", "/src/ax"}})
	got := loadPrefs()
	if got.GroupBy != "dir" {
		t.Fatalf("GroupBy should round-trip, got %q", got.GroupBy)
	}

	set := got.collapsedFor("dir")
	if len(set) != 2 || !set["/src/blog"] || !set["/src/ax"] {
		t.Fatalf("collapsedFor(matching pivot) = %v", set)
	}

	if set := got.collapsedFor("run"); len(set) != 0 {
		t.Fatalf("collapsedFor(different pivot) should be empty, got %v", set)
	}
}

func TestFilterMatchesSessionID(t *testing.T) {
	sessions := []session.Session{
		{Details: session.Details{ID: "abc12345-0000-0000-0000-000000000000", Title: "alpha"}},
		{Details: session.Details{ID: "def67890-0000-0000-0000-000000000000", Title: "beta"}},
		{Details: session.Details{ID: "abc99999-0000-0000-0000-000000000000", Title: "gamma"}},
	}
	p := newTestPicker(sessions, map[string]view.RowMeta{})
	p.Config.Columns = []string{"id", "name", "title"}
	p.selCol = 0
	p.recompute()

	matchIDs := func(pp *picker) []string {
		var out []string
		for mi := range pp.matches {
			if s, ok := pp.rowSession(mi); ok {
				out = append(out, s.ID)
			}
		}
		return out
	}

	p.enter(mFilter)
	for _, r := range "abc12345" {
		p.handle(ev{t: evRune, r: r})
	}
	got := matchIDs(p)
	if len(got) != 1 || got[0] != "abc12345-0000-0000-0000-000000000000" {
		t.Fatalf("id prefix filter should return exactly the matching session, got %v", got)
	}

	p.enter(mFilter)
	for _, r := range "abc" {
		p.handle(ev{t: evRune, r: r})
	}
	got2 := matchIDs(p)
	if len(got2) != 2 {
		t.Fatalf("shared id prefix 'abc' should match 2 sessions, got %v", got2)
	}
}

func TestReindexAddsSessionPreservesCursor(t *testing.T) {
	p := newTestPicker([]session.Session{{Details: session.Details{ID: "a", Title: "alpha"}}}, map[string]view.RowMeta{})

	if s, ok := p.cur(); !ok || s.ID != "a" {
		t.Fatalf("cursor should start on a")
	}

	rr := HostUpdate{
		Sessions: []session.Session{{Details: session.Details{ID: "b", Title: "beta"}}, {Details: session.Details{ID: "a", Title: "alpha"}}},
		Config:   p.Config,
	}
	p.applyReindex(rr)

	seen := map[string]bool{}
	for _, mi := range p.matches {
		if s, ok := p.rowSession(mi); ok {
			seen[s.ID] = true
		}
	}
	if !seen["b"] {
		t.Fatalf("newly created session b should appear after reindex; matches=%v", p.matches)
	}
	if s, ok := p.cur(); !ok || s.ID != "a" {
		t.Fatalf("cursor should stay on session a after reindex, got %v", s.ID)
	}
}

func TestOpenUsesHighlightedSessionAfterReindexChurn(t *testing.T) {
	p := newTestPicker([]session.Session{
		{Details: session.Details{ID: "left", Title: "left"}},
		{Details: session.Details{ID: "weyoun-6", Title: "target"}},
		{Details: session.Details{ID: "right", Title: "right"}},
	}, map[string]view.RowMeta{})
	p.cursor = 1

	p.applyReindex(HostUpdate{Sessions: []session.Session{
		{Details: session.Details{ID: "right", Title: "right"}},
		{Details: session.Details{ID: "left", Title: "left"}},
		{Details: session.Details{ID: "weyoun-6", Title: "target"}},
	}, Config: p.Config})
	p.applyReindex(HostUpdate{Sessions: []session.Session{
		{Details: session.Details{ID: "left", Title: "left"}},
		{Details: session.Details{ID: "weyoun-6", Title: "target"}},
		{Details: session.Details{ID: "right", Title: "right"}},
	}, Config: p.Config})

	if s, ok := p.cur(); !ok || s.ID != "weyoun-6" {
		t.Fatalf("cursor after churn = ok=%v session=%+v, want weyoun-6", ok, s)
	}
	if !p.open() {
		t.Fatal("Enter did not produce a choice")
	}
	if got := p.choice.Picked; len(got) != 1 || got[0].ID != "weyoun-6" {
		t.Fatalf("picked after churn = %+v, want weyoun-6", got)
	}
}

func TestReindexRemovesAndGuardsEmpty(t *testing.T) {
	p := newTestPicker([]session.Session{{Details: session.Details{ID: "a"}}, {Details: session.Details{ID: "b"}}}, map[string]view.RowMeta{})

	p.applyReindex(HostUpdate{Sessions: []session.Session{{Details: session.Details{ID: "a"}}}, Config: p.Config})
	for _, mi := range p.matches {
		if s, ok := p.rowSession(mi); ok && s.ID == "b" {
			t.Fatalf("removed session b should be gone after reindex")
		}
	}

	before := len(p.matches)
	p.applyReindex(HostUpdate{Sessions: nil, Config: p.Config})
	if len(p.matches) != before {
		t.Fatalf("empty scan should be ignored, matches changed from %d to %d", before, len(p.matches))
	}
}

func (p *picker) applyTestMetadata(rows map[string]view.RowMeta) {
	p.applyReindex(HostUpdate{Sessions: append([]session.Session(nil), p.Sessions...), Config: p.Config, Meta: rows})
}

func TestRefreshFailurePreservesView(t *testing.T) {
	p := newTestPicker([]session.Session{{Details: session.Details{ID: "current"}}}, nil)
	p.applyReindex(HostUpdate{Err: errors.New("invalid layout")})
	if s, ok := p.cur(); !ok || s.ID != "current" || p.notice != "invalid layout" {
		t.Fatalf("refresh failure lost the view or error: session=%+v notice=%q", s, p.notice)
	}
}
