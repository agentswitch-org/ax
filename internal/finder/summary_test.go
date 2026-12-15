package finder

import (
	"testing"

	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestViewSummaryTracksFilterGroupAndRefresh(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := inputPicker()
	p.archive = retention.All
	p.Config.Columns = []string{"name", "cost"}
	p.Meta = map[string]view.RowMeta{
		"a": {Runtime: state.Runtime{State: state.Live, Activity: state.Working}},
		"b": {Runtime: state.Runtime{State: state.Live, Activity: state.Idle, Waiting: "input"}},
	}
	for i := range p.Sessions {
		p.Sessions[i].Cost, p.Sessions[i].HasCost = float64(i+1), true
	}
	p.Sessions[2].Archived = true
	p.updateUnread(false, nil)
	p.recompute()
	check := func(name string, sessions, live int, cost float64, show, working bool, attention int) {
		t.Helper()
		want := view.Metrics{Total: 3, Sessions: sessions, Live: live, Cost: cost, ShowCost: show}
		if got := p.summary; got != want || p.working != working || p.attention != attention {
			t.Fatalf("%s: summary=%+v working=%v attention=%d; want %+v, %v, %d", name, got, p.working, p.attention, want, working, attention)
		}
	}
	check("initial", 3, 2, 6, true, true, 1)
	p.groupBy = "dir"
	p.recompute()
	p.setCollapsedAll(true)
	check("collapsed", 3, 2, 6, true, false, 1)
	p.enterAllFilter()
	for _, r := range "other" {
		p.handle(ev{t: evRune, r: r})
	}
	check("filtered", 1, 0, 3, true, false, 1)
	p.handle(ev{t: evEsc})
	check("cancelled filter", 3, 2, 6, true, false, 1)
	p.resetView()
	check("reset", 2, 2, 3, true, true, 1)
	p.Sessions[2].Archived = false
	p.applyReindex(HostUpdate{Config: p.Config, Sessions: p.Sessions, Meta: map[string]view.RowMeta{
		"a": {Runtime: state.Runtime{State: state.Live, Activity: state.Idle}},
		"b": {Runtime: state.Runtime{State: state.Live, Activity: state.Idle}},
		"c": {Runtime: state.Runtime{State: state.Live, Activity: state.Working}},
	}})
	check("refreshed", 3, 3, 6, true, true, 0)
	rows := p.currentColRows()
	for i := range rows {
		if rows[i].key == "cost" {
			rows[i].visible = false
		}
	}
	p.applyColRows(rows)
	check("cost hidden", 3, 3, 0, false, true, 0)
}
