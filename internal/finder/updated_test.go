package finder

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestUpdatedColumnAndSortUseTheSameClock(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	now := time.Now()
	ss := []session.Session{
		{Details: session.Details{ID: "saved", Last: now.Add(-5 * time.Hour)}, LastOpened: now, TranscriptAt: now},
		{Details: session.Details{ID: "created"}, Created: now.Add(-4 * time.Hour)},
		{Details: session.Details{ID: "remote"}, Host: "host"},
		{Details: session.Details{ID: "log"}, TranscriptAt: now.Add(-2 * time.Hour)},
		{Details: session.Details{ID: "turn"}, TurnAt: now.Add(-time.Hour)},
		{Details: session.Details{ID: "live", Last: now}, LivePane: "pane"},
	}
	cfg := config.Config{Columns: []string{"updated"}}
	rows := BuildMeta(ss, map[string]string{"live": "address"}, map[string]state.Runtime{"host/remote": {StoppedAt: now.Add(-3 * time.Hour)}})
	if rows["live"].Activity != state.Idle {
		t.Fatal("terminal output alone marked a Session working")
	}
	view.Sort(cfg, ss, nil, 0, true, rows)
	for i, want := range []string{"now", "1h", "2h", "3h", "4h", "5h"} {
		s := ss[i]
		m := rows[session.Key(s)]
		cell := view.StripANSI(view.Row(cfg, nil, s, m, 0))
		filter := view.ColumnFilterText(cfg, nil, s, m, 0)
		if cell != want || filter != want {
			t.Fatalf("%s at %d: cell %q, filter %q, want %q", s.ID, i, cell, filter, want)
		}
	}
}

func TestUpdatedOrderKeepsShellOutputBehindSessions(t *testing.T) {
	now := time.Now()
	rows := []session.Session{
		{Details: session.Details{ID: "shell", Dir: "old", Last: now.Add(time.Hour)}, NonAgent: true},
		{Details: session.Details{ID: "pane", Dir: "tools", Last: now.Add(2 * time.Hour)}, NonAgent: true},
		{Details: session.Details{ID: "old", Dir: "old", Last: now.Add(-time.Hour)}},
		{Details: session.Details{ID: "new", Dir: "new", Last: now}},
		{Details: session.Details{ID: "tie", Dir: "new", Last: now}},
	}
	p := newTestPicker(rows, nil)
	p.Config.Columns = []string{"age"}
	p.groupBy = "dir"
	for _, desc := range []bool{true, false} {
		p.sortDesc = desc
		p.applySort()
		p.recompute()
		want := []string{"new", "tie", "old", "shell", "pane"}
		if !desc {
			want = []string{"old", "shell", "new", "tie", "pane"}
		}
		if ids := testMatchIDs(p); !slices.Equal(ids, want) || p.summary.Panes != 2 {
			t.Fatalf("descending=%t: got %v, want %v", desc, ids, want)
		}
	}
}

func TestUpdatedClocklessSessionKeepsFirstObservation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ss := []session.Session{{Details: session.Details{ID: "no-clock"}}}
	first := BuildMeta(ss, nil, nil)["no-clock"]
	second := BuildMeta(ss, nil, nil)["no-clock"]
	if first.SeenAt.IsZero() || !first.SeenAt.Equal(second.SeenAt) || !ss[0].Last.IsZero() || !second.SignalAt.IsZero() {
		t.Fatal("first sighting advanced on refresh or became a turn signal", first, second)
	}
	cfg := config.Config{Columns: []string{"age", "opened"}}
	if got := view.StripANSI(view.Row(cfg, nil, ss[0], second, 0)); !strings.HasPrefix(got, "seen now") || !strings.HasSuffix(got, "?") {
		t.Fatalf("Updated and Last opened must stay distinct: %q", got)
	}
}
