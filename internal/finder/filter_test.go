package finder

import (
	"slices"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

func labelFilter(t *testing.T, query string, sessions []session.Session) []string {
	t.Helper()

	p := &picker{View: View{Config: config.Config{Columns: []string{"tags", "title"}},
		Sessions: sessions,
		Meta:     map[string]view.RowMeta{}}, collapsed: map[string]bool{},
		marks:  map[string]bool{},
		visual: -1,
		km:     keys.Build[[]string](nil),
	}
	p.recompute()
	p.query = query
	p.mode = mFilter
	p.filterCol = 0
	p.filterKey = view.ColumnKey(p.Config, 0)
	p.recompute()
	var ids []string
	for mi := range p.matches {
		if s, ok := p.rowSession(mi); ok {
			ids = append(ids, s.ID)
		}
	}
	return ids
}

func filterMatchIDs(p *picker) []string {
	var ids []string
	for mi := range p.matches {
		if s, ok := p.rowSession(mi); ok {
			ids = append(ids, s.ID)
		}
	}
	return ids
}

func typeFilter(p *picker, q string) {
	p.enter(mFilter)
	for _, r := range q {
		p.handle(ev{t: evRune, r: r})
	}
}

func TestInsertFilterUsesSelectedNameColumn(t *testing.T) {
	p := &picker{View: View{Config: config.Config{Columns: []string{"status", "name", "run", "title"}},
		Sessions: []session.Session{
			{Details: session.Details{ID: "relay-5", Name: "Relay 5", Group: "alpha", Title: "status report"}},
			{Details: session.Details{ID: "relay-6", Name: "Relay 6", Group: "beta", Title: "handoff note"}},
			{Details: session.Details{ID: "title-only", Name: "Archive", Group: "gamma", Title: "Relay mentioned here"}},
		},
		Meta: map[string]view.RowMeta{}}, collapsed: map[string]bool{},
		marks:  map[string]bool{},
		visual: -1,
		km:     keys.Build[[]string](nil),
		selCol: 1,
	}
	p.recompute()
	typeFilter(p, "Relay")

	got := filterMatchIDs(p)
	if len(got) != 2 || got[0] != "relay-5" || got[1] != "relay-6" {
		t.Fatalf("NAME filter returned %v, want only Relay-named sessions", got)
	}
}

func TestInsertFilterUsesSelectedNonNameColumn(t *testing.T) {
	p := &picker{View: View{Config: config.Config{Columns: []string{"name", "run", "title"}},
		Sessions: []session.Session{
			{Details: session.Details{ID: "run-hit", Name: "Damar", Group: "gamma", Title: "ordinary"}},
			{Details: session.Details{ID: "name-only", Name: "Gamma Ray", Group: "alpha", Title: "ordinary"}},
			{Details: session.Details{ID: "title-only", Name: "Kira", Group: "beta", Title: "gamma analysis"}},
		},
		Meta: map[string]view.RowMeta{}}, collapsed: map[string]bool{},
		marks:  map[string]bool{},
		visual: -1,
		km:     keys.Build[[]string](nil),
		selCol: 1,
	}
	p.recompute()
	typeFilter(p, "gamma")

	got := filterMatchIDs(p)
	if len(got) != 1 || got[0] != "run-hit" {
		t.Fatalf("RUN filter returned %v, want only the gamma run", got)
	}
}

func TestInsertFilterCapturesSelectedColumn(t *testing.T) {
	p := &picker{View: View{Config: config.Config{Columns: []string{"name", "run", "title"}},
		Sessions: []session.Session{
			{Details: session.Details{ID: "name-hit", Name: "Relay", Group: "alpha", Title: "ordinary"}},
			{Details: session.Details{ID: "run-hit", Name: "Archive", Group: "Relay", Title: "ordinary"}},
		},
		Meta: map[string]view.RowMeta{}}, collapsed: map[string]bool{},
		marks:  map[string]bool{},
		visual: -1,
		km:     keys.Build[[]string](nil),
		selCol: 0,
	}
	p.recompute()
	typeFilter(p, "Relay")
	p.handle(ev{t: evEnter})
	p.dispatch(keys.ColNext)
	p.recompute()

	got := filterMatchIDs(p)
	if len(got) != 1 || got[0] != "name-hit" {
		t.Fatalf("committed filter retargeted after H/L: got %v", got)
	}
}

func TestLabelFilterReturnsAll(t *testing.T) {
	sessions := []session.Session{

		{Details: session.Details{ID: "short", Title: "s", Labels: []string{"project=ax"}}},

		{Details: session.Details{ID: "long", Title: "l", Labels: []string{"project=agentswitch"}}},

		{Details: session.Details{ID: "extra", Title: "e", Labels: []string{"env=prod", "project=agentswitch"}}},

		{Details: session.Details{ID: "other", Title: "o", Labels: []string{"project=blogwork"}}},

		{Details: session.Details{ID: "longer", Title: "x", Labels: []string{"project=agentswitch-extra"}}},

		{Details: session.Details{ID: "none", Title: "n"}},
	}

	got := labelFilter(t, "project=agentswitch", sessions)
	want := map[string]bool{"long": true, "extra": true}
	if len(got) != 2 {
		t.Fatalf("label filter returned %v, want exactly long and extra", got)
	}
	for _, id := range got {
		if !want[id] {
			t.Fatalf("unexpected session %q in label filter results", id)
		}
	}
}

func TestTagColumnMatchesWholeLabel(t *testing.T) {
	p := &picker{View: View{Config: config.Config{Columns: []string{"tag:project", "title"}},
		Sessions: []session.Session{
			{Details: session.Details{ID: "exact", Labels: []string{"project=agentswitch"}}},
			{Details: session.Details{ID: "longer", Title: "project=agentswitch", Labels: []string{"project=agentswitch-extra"}}},
			{Details: session.Details{ID: "other", Labels: []string{"project=other"}}},
		},
		Meta: map[string]view.RowMeta{}}, collapsed: map[string]bool{},
		marks: map[string]bool{}, visual: -1, km: keys.Build[[]string](nil),
	}
	p.recompute()
	p.mode = mFilter
	p.query = "project=agentswitch"
	p.filterCol = 0
	p.filterKey = "tag:project"
	p.recompute()
	got := filterMatchIDs(p)
	if len(got) != 1 || got[0] != "exact" {
		t.Fatalf("tag filter returned %v, want exact", got)
	}
	p.query = "agentswitch"
	p.recompute()
	if !slices.Contains(filterMatchIDs(p), "exact") {
		t.Fatal("plain tag text filter dropped the exact row")
	}
}

func TestFilterAfterPreviewClickReturnsToSessions(t *testing.T) {
	p := mousePicker(t, "stacked")
	g := p.geometry()
	click(p, g.preview.x+3, g.preview.y+1)
	if !p.previewFocused {
		t.Fatal("preview not focused")
	}
	p.handle(ev{t: evRune, r: 'i'})
	if p.mode != mFilter || p.previewFocused {
		t.Fatal("filter did not take focus")
	}
	p.handle(ev{t: evEsc})
	p.handle(ev{t: evDown})
	if p.mode != mNormal || p.cursor != 1 {
		t.Fatalf("mode %d cursor %d", p.mode, p.cursor)
	}
}

func TestCommittedFilterExactAndSorted(t *testing.T) {
	p := &picker{View: View{Config: config.Config{Columns: []string{"tags", "cost", "title"}},
		Sessions: []session.Session{
			{Details: session.Details{ID: "cheap", Title: "blog work", Labels: []string{"project=blog"}, Cost: 1, HasCost: true}},
			{Details: session.Details{ID: "leak", Title: "project=dotfiles gpt engineer", Labels: []string{"project=dotfiles"}, Cost: 99, HasCost: true}},
			{Details: session.Details{ID: "rich", Title: "blog hd", Labels: []string{"project=blog"}, Cost: 300, HasCost: true}},
		},
		Meta: map[string]view.RowMeta{}}, collapsed: map[string]bool{},
		marks:  map[string]bool{},
		visual: -1,
		km:     keys.Build[[]string](nil),
	}
	p.enter(mFilter)
	for _, r := range "project=blog" {
		p.handle(ev{t: evRune, r: r})
	}
	p.handle(ev{t: evEnter})
	if len(p.matches) != 2 {
		t.Fatalf("exact filter should keep 2 blog rows, got %v", p.matches)
	}
	for _, mi := range p.matches {
		if p.Sessions[mi].ID == "leak" {
			t.Fatal("fuzzy leak: project=dotfiles matched project=blog")
		}
	}

	if p.Sessions[p.matches[0]].ID != "cheap" || p.Sessions[p.matches[1]].ID != "rich" {
		t.Fatalf("committed filter broke sort order: %v %v",
			p.Sessions[p.matches[0]].ID, p.Sessions[p.matches[1]].ID)
	}
}

func TestEditingFilterSelectsBestMatchWithoutChangingRefreshSelection(t *testing.T) {
	p := &picker{View: View{Config: config.Config{Columns: []string{"name"}},
		Sessions: []session.Session{{Details: session.Details{ID: "exact", Name: "alpha"}}, {Details: session.Details{ID: "previous", Name: "alphabet soup"}}},
		Meta:     map[string]view.RowMeta{}}, collapsed: map[string]bool{}, marks: map[string]bool{}, visual: -1,
		km: keys.Build[[]string](nil), mode: mFilter, query: "alph", filterKey: "name",
	}
	p.recompute()
	p.cursor, p.top = 1, 1
	p.handle(ev{t: evRune, r: 'a'})
	if s, ok := p.cur(); !ok || s.ID != "exact" || p.top != 0 {
		t.Fatalf("query kept stale selection or viewport: current=%+v cursor=%d top=%d", s, p.cursor, p.top)
	}
	p.move(1)
	p.recompute()
	if s, ok := p.cur(); !ok || s.ID != "previous" {
		t.Fatalf("refresh replaced explicit selection: %+v", s)
	}
	p.handle(ev{t: evEnter})
	if s, ok := p.cur(); !ok || s.ID != "previous" {
		t.Fatalf("committing filter replaced explicit selection: %+v", s)
	}
}

func TestQueuedFilterInputCommitsLatestMatch(t *testing.T) {
	p := &picker{View: View{Config: config.Config{Columns: []string{"name"}},
		Sessions: []session.Session{{Details: session.Details{ID: "first", Name: "alpha"}}, {Details: session.Details{ID: "second", Name: "beta"}}},
		Meta:     map[string]view.RowMeta{}}, collapsed: map[string]bool{}, marks: map[string]bool{}, visual: -1,
		km: keys.Build[[]string](nil), mode: mFilter, filterKey: "name",
		sc: &screen{events: make(chan ev, 8)},
	}
	p.recompute()
	for _, r := range "eta" {
		p.sc.events <- ev{t: evRune, r: r}
	}
	p.sc.events <- ev{t: evBack}
	p.sc.events <- ev{t: evRune, r: 'a'}
	p.sc.events <- ev{t: evEnter}
	if p.handleInputBatch(ev{t: evRune, r: 'b'}) {
		t.Fatal("committing a filter exited the picker")
	}
	if p.query != "beta" || p.mode != mNormal || p.committed != mFilter || p.filterDirty || p.batchInput {
		t.Fatalf("queued filter was not committed: query=%q mode=%d dirty=%v", p.query, p.mode, p.filterDirty)
	}
	if s, ok := p.cur(); !ok || s.ID != "second" {
		t.Fatalf("Enter kept a stale match: %+v", s)
	}
}

func TestProgressiveTypingUnicodeAndPreviewCopyIsolation(t *testing.T) {
	sessions := []session.Session{
		{Details: session.Details{ID: "exact", Name: "parser", Title: "界 Unicode exact"}},
		{Details: session.Details{ID: "word", Name: "refactor", Title: "fix the parser in café 界"}},
		{Details: session.Details{ID: "kelvin", Name: "metrics", Title: "KELVIN \u212a \u0130ndex parser"}},
		{Details: session.Details{ID: "miss", Name: "other", Title: "unrelated 界"}},
	}
	meta := map[string]view.RowMeta{
		"exact":  {Runtime: state.Runtime{State: state.Live, Activity: state.Working}},
		"word":   {Runtime: state.Runtime{State: state.Live, Activity: state.Idle}},
		"kelvin": {},
		"miss":   {},
	}
	p := newTestPicker(sessions, meta)
	p.Config.Columns = []string{"name", "title"}
	p.recompute()
	p.enterAllFilter()

	// Progressive typing followed by backspace and clearing to empty query.
	steps := []struct {
		ev       ev
		wantQ    string
		wantTop  string
		wantLen  int
		wantLive int
	}{
		{ev{t: evRune, r: 'p'}, "p", "exact", 3, 2},
		{ev{t: evRune, r: 'a'}, "pa", "exact", 3, 2},
		{ev{t: evRune, r: 'r'}, "par", "exact", 3, 2},
		{ev{t: evRune, r: 's'}, "pars", "exact", 3, 2},
		{ev{t: evRune, r: 'e'}, "parse", "exact", 3, 2},
		{ev{t: evRune, r: 'r'}, "parser", "exact", 3, 2},
		{ev{t: evRune, r: 'z'}, "parserz", "", 0, 0},
		{ev{t: evBack}, "parser", "exact", 3, 2},
	}
	for _, st := range steps {
		p.handle(st.ev)
		if p.query != st.wantQ {
			t.Fatalf("query = %q, want %q", p.query, st.wantQ)
		}
		got := filterMatchIDs(p)
		if len(got) != st.wantLen {
			t.Fatalf("query %q: matches = %v, want len %d", st.wantQ, got, st.wantLen)
		}
		if st.wantTop != "" && got[0] != st.wantTop {
			t.Fatalf("query %q: top = %q, want %q (all=%v)", st.wantQ, got[0], st.wantTop, got)
		}
		if p.summary.Live != st.wantLive || p.summary.Sessions != st.wantLen || p.summary.Total != len(sessions) {
			t.Fatalf("query %q: summary = %+v, want live=%d sessions=%d total=%d",
				st.wantQ, p.summary, st.wantLive, st.wantLen, len(sessions))
		}
	}

	// Verify previewCopy does not alias reusable match/base buffers.
	before := slices.Clone(filterMatchIDs(p))
	preview := p.previewCopy()
	preview.query = "café"
	preview.recompute()
	if got := filterMatchIDs(&preview); !slices.Equal(got, []string{"word"}) {
		t.Fatalf("unicode preview filter = %v, want [word]", got)
	}
	if after := filterMatchIDs(p); !slices.Equal(after, before) {
		t.Fatalf("previewCopy mutated parent matches: got %v, want %v", after, before)
	}

	// Verify case-folding of İ/K and clearing back to empty query restores all rows.
	p.query = "ki"
	p.recompute()
	if got := filterMatchIDs(p); !slices.Equal(got, []string{"kelvin"}) {
		t.Fatalf("query %q = %v, want [kelvin]", p.query, got)
	}
	p.query = ""
	p.recompute()
	if got := filterMatchIDs(p); !slices.Equal(got, []string{"exact", "word", "kelvin", "miss"}) {
		t.Fatalf("empty query = %v, want all sessions in original order", got)
	}
}
