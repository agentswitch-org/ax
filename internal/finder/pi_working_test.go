package finder

import (
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"testing"
	"time"
)

func TestPiLivePaneSpinnerWithoutTranscript(t *testing.T) {
	now := time.Now()
	s := session.Session{Details: session.Details{Harness: "pi", ID: "pane-fixture"}, LivePane: "%1"}
	inv := &mux.Inventory{LiveSessions: map[string]mux.Pane{s.ID: {ID: "%1", AgentStatus: "idle", ScreenWorkingAt: now, ScreenContext: "74%/32k"}}}
	meta := func() string {
		return BuildMeta([]session.Session{s}, map[string]string{s.ID: "%1"}, nil, inv)[s.ID].Activity
	}
	if meta() != state.Working {
		t.Fatal("missing spinner on native-only Pi")
	}
	p := inv.LiveSessions[s.ID]
	p.ScreenWorkingAt = time.Time{}
	inv.LiveSessions[s.ID] = p
	if meta() == state.Working {
		t.Fatal("loader remained after it disappeared")
	}
	s.TurnState, s.TurnAt = "working", now
	if meta() != state.Working {
		t.Fatal("untimestamped idle hid active turn")
	}
	p.ScreenWorkingAt = now
	inv.LiveSessions[s.ID] = p
	s.TurnState, s.TurnAt = "stop", now.Add(time.Second)
	if meta() == state.Working {
		t.Fatal("cached loader overrode later stop")
	}
}
