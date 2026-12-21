package adopt

import (
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/google/uuid"
)

func TestOnlySyntheticLaunchCanFollowNativeID(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, h := range config.Default().Harnesses {
		switch h.Name {
		case "omp", "pi", "claude", "codex":
		default:
			continue
		}
		id := uuid.NewString()
		if err := RecordLaunchHandle(id, h); err != nil {
			t.Fatal(err)
		}
		name := LaunchHarness(id)
		if h.Name != "codex" {
			if name != "" {
				t.Fatalf("real %s Session ID became an alias", h.Name)
			}
			continue
		}
		s := session.Session{Details: session.Details{ID: uuid.NewString(), Harness: "codex"}}
		p := mux.Pane{ID: "%2", Cmd: "codex", Tag: id, SessionID: s.ID, SessionVerified: true}
		inv := &mux.Inventory{LiveSessions: map[string]mux.Pane{s.ID: p}}
		if got, ok := LaunchedSession(inv, []session.Session{s}, id, name); !ok || got.ID != s.ID {
			t.Fatalf("lost synthetic handle for %q: %+v", name, got)
		}
		s.Harness = "claude"
		if _, ok := LaunchedSession(inv, []session.Session{s}, id, name); ok {
			t.Fatal("adopted the wrong harness")
		}
	}
}
