package finder

import (
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

func pivotPicker() *picker {
	now := time.Now()
	return &picker{View: View{Sessions: []session.Session{
		{Details: session.Details{ID: "g1", Dir: "/src/blog", Last: now, Labels: []string{"workstream=hd"}}},
		{Details: session.Details{ID: "g2", Dir: "/src/blog", Last: now.Add(-time.Hour), Labels: []string{"workstream=hd"}}},
		{Details: session.Details{ID: "x1", Dir: "/src/ax", Last: now.Add(-2 * time.Hour)}},
	},
		Meta: map[string]view.RowMeta{"g1": {Runtime: state.Runtime{State: state.Live}}}}, collapsed: map[string]bool{},
		marks: map[string]bool{},
		km:    keys.Build[[]string](nil),
	}
}

func TestGroupByDir(t *testing.T) {
	p := pivotPicker()
	p.groupBy = "dir"
	p.recompute()

	want := []int{-1, 0, 1, -2, 2}
	if len(p.matches) != len(want) {
		t.Fatalf("matches = %v", p.matches)
	}
	for i, m := range want {
		if p.matches[i] != m {
			t.Fatalf("matches = %v, want %v", p.matches, want)
		}
	}
	g := p.groupRows[0]
	if len(g.members) != 2 || g.live != 1 || g.label != "/src/blog" {
		t.Fatalf("aggregate wrong: %+v", g)
	}

	p.cursor = 0
	if _, ok := p.cur(); ok {
		t.Fatal("cur() on a header should be false")
	}

	line := view.StripANSI(p.headerLine(g, -1, 120))
	if !strings.Contains(line, "▾ /src/blog") || !strings.Contains(line, "2 sessions") || !strings.Contains(line, "1 live") {
		t.Fatalf("header line: %q", line)
	}
}

func TestGroupByFramePath(t *testing.T) {
	p := pivotPicker()
	p.Meta["g1"] = view.RowMeta{Runtime: state.Runtime{State: state.Live, Activity: state.Working}}
	p.groupBy = "dir"
	p.recompute()
	if !p.working {
		t.Fatal("anyWorking should see the working session past the headers")
	}
	if m := p.summary; m.Sessions != 3 || m.Live != 1 {
		t.Fatalf("metrics = %+v", m)
	}
	for mi := range p.matches {
		p.cursor = mi
		_ = p.rowLine(mi, 120)
		p.cur()
	}
}

func TestGroupByCollapse(t *testing.T) {
	p := pivotPicker()
	p.groupBy = "dir"
	p.recompute()
	p.cursor = 0
	if !p.headerToggle() {
		t.Fatal("headerToggle should report a header")
	}

	if len(p.matches) != 3 || p.matches[0] != -1 || p.matches[1] != -2 || p.matches[2] != 2 {
		t.Fatalf("collapsed matches = %v", p.matches)
	}
	if !p.headerToggle() {
		t.Fatal("expand toggle failed")
	}
	if len(p.matches) != 5 {
		t.Fatalf("expanded matches = %v", p.matches)
	}
}

func TestGroupByCollapseExpandAll(t *testing.T) {
	p := pivotPicker()
	p.groupBy = "dir"
	p.recompute()

	p.setCollapsedAll(true)
	if len(p.matches) != 2 || p.matches[0] != -1 || p.matches[1] != -2 {
		t.Fatalf("collapse-all matches = %v", p.matches)
	}
	if p.cursor != 0 {
		t.Fatalf("collapse-all cursor = %d, want 0", p.cursor)
	}

	p.setCollapsedAll(false)
	if len(p.matches) != 5 {
		t.Fatalf("expand-all matches = %v", p.matches)
	}
	for _, g := range p.groupRows {
		if g.collapsed {
			t.Fatalf("expand-all left group %q folded", g.key)
		}
	}

	p.cursor = 0
	if !p.headerToggle() {
		t.Fatal("single toggle after expand-all should report a header")
	}
	if len(p.matches) != 3 {
		t.Fatalf("single fold after expand-all matches = %v", p.matches)
	}
}

func TestGroupByTagAndCycle(t *testing.T) {
	p := pivotPicker()
	dims := p.groupByDims()

	want := []string{"", "host", "dir", "harness", "location", "model", "run", "state", "tag:workstream"}
	if len(dims) != len(want) {
		t.Fatalf("dims = %v", dims)
	}
	for i := range want {
		if dims[i] != want[i] {
			t.Fatalf("dims = %v, want %v", dims, want)
		}
	}
	p.groupBy = "tag:workstream"
	p.recompute()

	if len(p.groupRows) != 2 {
		t.Fatalf("groupRows = %+v", p.groupRows)
	}
	if p.groupRows[0].label != "workstream=hd" || p.groupRows[1].label != "(untagged)" {
		t.Fatalf("labels = %q / %q", p.groupRows[0].label, p.groupRows[1].label)
	}

	chooseViewForTest(t, p, keys.GroupBy, "None")
	if p.groupBy != "" {
		t.Fatalf("cycle wrap: groupBy=%q", p.groupBy)
	}
}

func hostPivotPicker() *picker {
	now := time.Now()
	return &picker{View: View{Sessions: []session.Session{
		{Details: session.Details{ID: "l1", Last: now}},
		{Details: session.Details{ID: "w1", Last: now.Add(-time.Hour)}, Host: "box01"},
		{Details: session.Details{ID: "r1", Last: now.Add(-2 * time.Hour)}, Host: "box02"},
		{Details: session.Details{ID: "w2", Last: now.Add(-3 * time.Hour)}, Host: "box01"},
	},
		Meta: map[string]view.RowMeta{}}, collapsed: map[string]bool{},
		marks: map[string]bool{},
		km:    keys.Build[[]string](nil),
	}
}

func TestGroupByHost(t *testing.T) {
	p := hostPivotPicker()
	p.groupBy = "host"
	p.recompute()

	if len(p.groupRows) != 3 {
		t.Fatalf("groupRows = %+v", p.groupRows)
	}
	if p.groupRows[0].label != "local" || p.groupRows[1].label != "box01" || p.groupRows[2].label != "box02" {
		t.Fatalf("labels = %q / %q / %q", p.groupRows[0].label, p.groupRows[1].label, p.groupRows[2].label)
	}

	if len(p.groupRows[0].members) != 1 || len(p.groupRows[1].members) != 2 || len(p.groupRows[2].members) != 1 {
		t.Fatalf("counts = %d / %d / %d", len(p.groupRows[0].members), len(p.groupRows[1].members), len(p.groupRows[2].members))
	}

	line := view.StripANSI(p.headerLine(p.groupRows[1], -2, 120))
	if !strings.Contains(line, "▾ box01") {
		t.Fatalf("host header line: %q", line)
	}
}

func TestGroupByHostPersistence(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)

	p := hostPivotPicker()
	p.groupBy = "host"
	p.recompute()
	p.cursor = 0
	if !p.headerToggle() {
		t.Fatal("headerToggle should report a header")
	}

	saved := loadPrefs()
	if saved.GroupBy != "host" || len(saved.Collapsed) != 1 || saved.Collapsed[0] != "\x00local" {
		t.Fatalf("host pivot + fold should persist: %+v", saved)
	}

	p2 := hostPivotPicker()
	prefs := loadPrefs()
	p2.groupBy = prefs.GroupBy
	p2.collapsed = prefs.collapsedFor(p2.groupBy)
	if !p2.collapsed["\x00local"] {
		t.Fatalf("collapse should restore under the host pivot: %v", p2.collapsed)
	}

	p3 := hostPivotPicker()
	p3.groupBy = "dir"
	p3.recompute()
	chooseViewForTest(t, p3, keys.GroupBy, "Host")
	if p3.groupBy != "host" {
		t.Fatalf("cycle dir -> host, got %q", p3.groupBy)
	}
	chooseViewForTest(t, p3, keys.GroupBy, "None")
	if p3.groupBy == "host" {
		t.Fatalf("cycle should leave host, still %q", p3.groupBy)
	}
}

func TestGroupByCollapsePersistence(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)

	p := pivotPicker()
	p.groupBy = "dir"
	p.recompute()
	p.cursor = 0
	if !p.headerToggle() {
		t.Fatal("headerToggle should report a header")
	}

	saved := loadPrefs()
	if saved.GroupBy != "dir" || len(saved.Collapsed) != 1 || saved.Collapsed[0] != "/src/blog" {
		t.Fatalf("headerToggle should persist the collapse: %+v", saved)
	}

	p2 := pivotPicker()
	prefs := loadPrefs()
	p2.groupBy = prefs.GroupBy
	p2.collapsed = prefs.collapsedFor(p2.groupBy)
	if !p2.collapsed["/src/blog"] {
		t.Fatalf("collapse should restore under the matching pivot: %v", p2.collapsed)
	}

	p.setCollapsedAll(false)
	if saved := loadPrefs(); len(saved.Collapsed) != 0 {
		t.Fatalf("expand-all should persist an empty collapse set, got %v", saved.Collapsed)
	}

	p.cursor = 0
	p.headerToggle()
	chooseViewForTest(t, p, keys.GroupBy, "Host")
	if len(p.collapsed) != 0 {
		t.Fatalf("cycleGroupBy should reset in-memory collapse, got %v", p.collapsed)
	}
	saved = loadPrefs()
	if saved.GroupBy != "host" || len(saved.Collapsed) != 0 {
		t.Fatalf("cycleGroupBy should persist an empty collapse set under the new pivot: %+v", saved)
	}
	if set := saved.collapsedFor("dir"); len(set) != 0 {
		t.Fatalf("the old pivot's fold state must not remain reachable: %v", set)
	}
}

func TestCollapsedGroupMetricsIncludeHiddenSessionsOnce(t *testing.T) {
	p := pivotPicker()
	p.Config.Columns = []string{"name", "cost"}
	p.groupBy = "dir"
	for i := range p.Sessions {
		p.Sessions[i].HasCost = true
		p.Sessions[i].Cost = float64(i + 1)
	}
	p.Meta["g1"] = view.RowMeta{Runtime: state.Runtime{State: state.Live, Waiting: "input"}}
	p.Meta["g2"] = view.RowMeta{Runtime: state.Runtime{State: state.Live}}
	p.recompute()
	p.setCollapsedAll(true)
	if len(p.matches) != 3 {
		t.Fatalf("expected two headers and the input-waiting session, got %v", p.matches)
	}
	if got := p.summary; got.Sessions != 3 || got.Live != 2 || got.Cost != 6 {
		t.Fatalf("collapsed totals: %+v", got)
	}
	p.enterAllFilter()
	p.query = "blog"
	p.recompute()
	for _, mode := range []int{mFilter, mNormal} {
		p.mode, p.committed = mode, mFilter
		p.recompute()
		if got := p.summary; got.Sessions != 2 || got.Live != 2 || got.Cost != 3 {
			t.Fatalf("filtered totals in mode %d: %+v", mode, got)
		}
	}
}
