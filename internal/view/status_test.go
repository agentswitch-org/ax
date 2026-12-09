package view

import (
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
)

func TestStatusCellStates(t *testing.T) {
	cases := []struct {
		name string
		m    RowMeta
		want string
	}{
		{"working", RowMeta{Runtime: state.Runtime{State: state.Live, Activity: state.Working}}, "working"},
		{"needs you", RowMeta{Runtime: state.Runtime{State: state.Live, Waiting: "input"}}, "needs you"},
		{"done", RowMeta{Runtime: state.Runtime{State: state.Live, Done: true}}, "done"},
		{"detached", RowMeta{Runtime: state.Runtime{State: state.Live}, Detached: true}, "detached"},
		{"idle", RowMeta{Runtime: state.Runtime{State: state.Live}}, "idle"},
	}
	for _, c := range cases {
		got := StripANSI(statusCell(c.m, 0))
		if !strings.Contains(got, c.want) {
			t.Errorf("%s: statusCell = %q, want it to contain %q", c.name, got, c.want)
		}
	}

	done := StripANSI(statusCell(RowMeta{Runtime: state.Runtime{State: state.Live, Activity: state.Idle, Done: true}}, 0))
	if done == "idle" || !strings.Contains(done, "done") {
		t.Fatalf("done worker rendered as %q, want a distinct done state", done)
	}
}

func TestLifecycleCellDisplayPhase(t *testing.T) {
	got := StripANSI(lifecycleCell(state.DisplayLiveDoneResident))
	if got != "done-resident" {
		t.Fatalf("done resident lifecycle cell = %q, want done-resident", got)
	}
	row := StripANSI(Row(config.Config{Columns: []string{"lifecycle"}}, nil, session.Session{Details: session.Details{ID: "s1"}}, RowMeta{
		Lifecycle: state.LifecycleLive, DisplayPhase: state.DisplayLiveDoneResident,
	}, 0))
	if !strings.Contains(row, "done-resident") || strings.Contains(row, " live ") {
		t.Fatalf("row lifecycle display is not honest: %q", row)
	}
}

func TestFooterReportsFailedSessions(t *testing.T) {
	m := RowMeta{Runtime: state.Runtime{State: state.Live, Failed: true}}
	if got := StripANSI(FooterState(m, 0)); got != "failed" {
		t.Fatalf("failed session footer = %q", got)
	}
	if got := StripANSI(statusCell(m, 0)); !strings.Contains(got, "failed") {
		t.Fatalf("failed session row = %q", got)
	}
}
