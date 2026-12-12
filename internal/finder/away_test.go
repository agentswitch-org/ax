package finder

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

func awayPicker(sessions []session.Session, meta map[string]view.RowMeta) *picker {
	return &picker{View: View{Config: config.Config{Columns: []string{"status", "name", "title"}},
		Sessions: sessions,
		Meta:     meta}, collapsed: map[string]bool{},
		marks:        map[string]bool{},
		visual:       -1,
		km:           keys.Build[[]string](nil),
		previewCache: map[previewID]previewResult{},
		fetching:     map[previewID]bool{},
		rowText:      map[columnTextKey]string{},
	}
}

func TestComputeAway(t *testing.T) {
	now := time.Now()
	sessions := []session.Session{
		{Details: session.Details{ID: "fresh-done", Last: now}},
		{Details: session.Details{ID: "old-done", Last: now.Add(-3 * time.Hour)}},
		{Details: session.Details{ID: "needs", Last: now}},
		{Details: session.Details{ID: "quiet", Last: now}},
	}
	meta := map[string]view.RowMeta{
		"fresh-done": {Runtime: state.Runtime{Done: true, TerminalAt: now.Add(-time.Minute)}},
		"old-done":   {Runtime: state.Runtime{Done: true, TerminalAt: now.Add(-3 * time.Hour)}},
		"needs":      {Runtime: state.Runtime{State: state.Live, Waiting: "input"}},
		"quiet":      {Runtime: state.Runtime{State: state.Live}},
	}
	p := awayPicker(sessions, meta)
	p.prevOpen = now.Add(-time.Hour)
	p.updateUnread(true, nil)

	if p.unread["fresh-done"].IsZero() || p.unread["needs"].IsZero() {
		t.Fatalf("fresh conclusions/attention not marked: %v", p.unread)
	}
	if !p.unread["old-done"].IsZero() || !p.unread["quiet"].IsZero() {
		t.Fatalf("stale/quiet sessions marked: %v", p.unread)
	}
	if p.notice == "" {
		t.Fatal("no while-you-were-away digest")
	}

	loc := mux.Location{SessionID: "work", WindowID: "done"}
	row := locationRow{Location: loc}
	p.locations.records = map[string]mux.LocationRecord{loc.Key(): {Location: loc, Agents: []string{"fresh-done"}, Latest: []string{"fresh-done"}}}
	p.chooseLocation(row)
	p.cursor = p.matchIndexOf("fresh-done")
	p.buildPreview()
	if !strings.Contains(p.rowLine(p.cursor, 80), "●") || p.locations.activityDot(row) == "" {
		t.Fatal("browsing or previewing cleared the unread circle")
	}

	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p.openStamp = now.Unix()
	if !p.saveCurrentPrefs() {
		t.Fatal(p.notice)
	}
	reopened := awayPicker(sessions, map[string]view.RowMeta{}) // hooks have gone idle
	prefs := loadPrefs()
	reopened.prevOpen, reopened.unread = time.Unix(prefs.LastOpen, 0), prefs.Unread
	reopened.updateUnread(true, nil)
	if len(reopened.unread) != 2 || reopened.notice != "" {
		t.Fatal("reopening the picker lost unread events or repeated the digest")
	}
	reopened.Sessions[0].LastOpened = now
	reopened.updateUnread(false, nil)
	if !reopened.unread["fresh-done"].IsZero() || reopened.unread["needs"].IsZero() {
		t.Fatal("entering one session must clear only that session's circle")
	}
	reopened.Meta["fresh-done"] = view.RowMeta{Runtime: state.Runtime{Done: true, TerminalAt: now.Add(time.Minute)}}
	reopened.updateUnread(false, nil)
	if reopened.unread["fresh-done"].IsZero() {
		t.Fatal("new activity after entry was not marked")
	}
}

func TestCircleTracksReportedStopsAndResumes(t *testing.T) {
	p := mousePicker(t, "stacked")
	now := time.Now()
	p.openStamp = now.Unix()
	dst := mux.Location{SessionID: "s", WindowID: "tab"}
	row := locationRow{Location: dst}
	s := session.Session{Details: session.Details{ID: "a", Last: now.Add(-time.Minute)}}
	ss := []session.Session{s}
	refresh := func(status string, turn uint64, at time.Time, want bool) {
		t.Helper()
		inv := &mux.Inventory{Scope: "herdr-app:test", Windows: map[string]mux.LocationRecord{dst.Key(): {Location: dst}}, LiveSessions: map[string]mux.Pane{
			"a": {Location: dst, ID: "t1", AgentStatus: status, CompletedTurns: turn, StatusAt: at},
		}}
		p.applyReindex(HostUpdate{Inventory: inv, Sessions: ss, Config: p.Config, Meta: BuildMeta(ss, nil, nil, inv)})
		p.chooseLocation(row)
		p.buildPreview()
		if got := strings.Contains(p.rowLine(p.cursor, 80), "●"); got != want || (p.locations.activityDot(row) != "") != want || !loadPrefs().Unread["a"].IsZero() != want {
			t.Fatalf("%s turn %d: session dot %t, location dot %q, pending %v; want %t", status, turn, got, p.locations.activityDot(row), p.unread, want)
		}
	}
	refresh("idle", 0, now, false) // just launched, never worked
	refresh("working", 0, now, false)
	refresh("idle", 1, now.Add(time.Second), true)
	refresh("working", 1, now.Add(2*time.Second), false) // no visit required
	refresh("blocked", 2, now.Add(3*time.Second), true)
	refresh("working", 2, now.Add(4*time.Second), false)
	refresh("error", 3, now.Add(5*time.Second), true)
	ss[0].LastOpened = now.Add(6 * time.Second)
	refresh("error", 3, now.Add(5*time.Second), false)
	// Backends without a turn clock can still report working → idle.
	refresh("working", 0, time.Time{}, false)
	ss[0].LastOpened = now.Add(-time.Second)
	refresh("idle", 0, time.Time{}, true)
	refresh("idle", 0, time.Time{}, true)
}

func TestPinAttention(t *testing.T) {
	sessions := []session.Session{
		{Details: session.Details{ID: "a"}}, {Details: session.Details{ID: "b"}}, {Details: session.Details{ID: "c"}},
	}
	meta := map[string]view.RowMeta{
		"a": {Runtime: state.Runtime{State: state.Live}},
		"b": {Runtime: state.Runtime{State: state.Live, Waiting: "input"}},
		"c": {Runtime: state.Runtime{Done: true}},
	}
	p := awayPicker(sessions, meta)
	p.recompute()
	ids := testMatchIDs(p)
	if len(ids) != 3 || ids[0] != "b" {
		t.Fatalf("attention row not pinned first: %v", ids)
	}
}

func TestGlobalFilter(t *testing.T) {
	sessions := []session.Session{
		{Details: session.Details{ID: "x", Title: "fix the flaky test", Dir: "/src/blog"}},
		{Details: session.Details{ID: "y", Title: "write docs", Dir: "/src/site"}},
	}
	meta := map[string]view.RowMeta{"x": {}, "y": {}}
	p := awayPicker(sessions, meta)
	p.rowText = map[columnTextKey]string{}
	p.enterAllFilter()
	p.query = "blog"
	p.recompute()
	ids := testMatchIDs(p)
	if len(ids) != 1 || ids[0] != "x" {
		t.Fatalf("global filter on dir text = %v, want [x]", ids)
	}
	if p.filterColumnLabel() != "all" {
		t.Fatalf("filter label = %q, want all", p.filterColumnLabel())
	}
}

func TestPinAttentionKeepsStableRowsAndInput(t *testing.T) {
	p := awayPicker([]session.Session{
		{Details: session.Details{ID: "quiet"}},
		{Details: session.Details{ID: "input"}},
		{Details: session.Details{ID: "auth"}},
	}, map[string]view.RowMeta{
		"input": {Runtime: state.Runtime{Waiting: "input"}},
		"auth":  {Runtime: state.Runtime{Waiting: "auth"}},
	})
	for _, tc := range []struct{ input, want []int }{
		{nil, nil}, {[]int{}, []int{}}, {[]int{-1, 0, -2}, []int{-1, 0, -2}},
		{[]int{0, 2, -1, 1, 2, -2, 0}, []int{2, 1, 2, 0, -1, -2, 0}},
		{[]int{2, 1, 2}, []int{2, 1, 2}},
	} {
		original := slices.Clone(tc.input)
		got := p.pinAttention(tc.input)
		if !slices.Equal(got, tc.want) || !slices.Equal(tc.input, original) || (got == nil) != (tc.want == nil) {
			t.Fatalf("input=%v result=%v want=%v", tc.input, got, tc.want)
		}
	}
}
