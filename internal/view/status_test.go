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

func TestStatusIconPriorityAndWidth(t *testing.T) {
	old := colorEnabled
	defer func() { colorEnabled = old }()
	colorEnabled = true
	cfg := config.Config{Columns: []string{"spin"}}
	red, yellow := ANSI("1;31", "●"), ANSI("1;33", "●")
	for _, tc := range []struct {
		name   string
		unread bool
		rt     state.Runtime
		want   string
	}{
		{"input", true, state.Runtime{Waiting: "input", Activity: state.Working}, red},
		{"auth", true, state.Runtime{Waiting: "auth"}, red},
		{"done", true, state.Runtime{Done: true}, yellow},
		{"review", true, state.Runtime{Waiting: "done"}, yellow},
		{"failed", true, state.Runtime{Failed: true}, yellow},
		{"stopped", true, state.Runtime{}, yellow},
		{"unread while working", true, state.Runtime{Activity: state.Working}, yellow},
		{"working", false, state.Runtime{Activity: state.Working}, ANSI("1;32", spinner[1])},
		{"seen", false, state.Runtime{Waiting: "input"}, ""},
		{"idle", false, state.Runtime{Activity: state.Idle}, ""},
		{"stopped and seen", false, state.Runtime{Done: true}, ""},
	} {
		got := Row(cfg, nil, session.Session{}, RowMeta{Runtime: tc.rt, Unread: tc.unread}, len(spinner)+1)
		if got != tc.want || Width(got) > 1 {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestSpinSortOnlyRanksActivity(t *testing.T) {
	cfg := config.Config{Columns: []string{"spin"}}
	rows := []session.Session{{Details: session.Details{ID: "idle"}}, {Details: session.Details{ID: "unread"}}, {Details: session.Details{ID: "working"}}}
	meta := map[string]RowMeta{
		"idle":    {Runtime: state.Runtime{Activity: state.Idle}},
		"unread":  {Runtime: state.Runtime{Activity: state.Idle, Waiting: "input"}, Unread: true},
		"working": {Runtime: state.Runtime{Activity: state.Working}},
	}
	Sort(cfg, rows, nil, 0, false, meta)
	if rows[0].ID != "working" || rows[1].ID != "idle" || rows[2].ID != "unread" {
		t.Fatalf("spin sort changed activity order: %v", rows)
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
