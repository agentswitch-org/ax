package finder

import (
	"slices"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/keys"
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
	p.computeAway()

	if !p.newKeys["fresh-done"] || !p.newKeys["needs"] {
		t.Fatalf("fresh conclusions/attention not marked: %v", p.newKeys)
	}
	if p.newKeys["old-done"] || p.newKeys["quiet"] {
		t.Fatalf("stale/quiet sessions marked: %v", p.newKeys)
	}
	if p.notice == "" {
		t.Fatal("no while-you-were-away digest")
	}

	p.recompute()
	p.cursor = p.matchIndexOf("fresh-done")
	p.buildPreview()
	if p.newKeys["fresh-done"] {
		t.Fatal("previewing did not clear the mark")
	}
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
