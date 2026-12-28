package finder

import (
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestEmptyStateFilterDoesNotBroadenResults(t *testing.T) {
	for _, tc := range []struct {
		name     string
		scope    scopeMode
		archive  retention.ArchiveFilter
		archived bool
	}{
		{"Live top-level", scopeLive, retention.ActiveOnly, false},
		{"Live + subagents", scopeLiveAll, retention.ActiveOnly, false},
		{"Subagents", scopeSubagents, retention.ActiveOnly, false},
		{"Needs you", scopeNeedsYou, retention.ActiveOnly, false},
		{"Working", scopeWorking, retention.ActiveOnly, false},
		{"Idle", scopeIdle, retention.ActiveOnly, false},
		{"Archived", scopeAll, retention.ArchivedOnly, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			p := newTestPicker([]session.Session{{Details: session.Details{ID: "one", Archived: tc.archived}}}, nil)
			p.scope, p.archive = tc.scope, tc.archive
			p.recompute()
			p.handle(ev{t: evDown})
			if len(p.matches) != 0 {
				t.Fatal("empty state filter showed sessions outside that state")
			}
			p.sc = &screen{cols: 100, rows: 24}
			frame := view.StripANSI(strings.Join(p.frameLines(), "\n"))
			for _, want := range []string{tc.name, "0/1 sessions", "No matching sessions"} {
				if !strings.Contains(frame, want) {
					t.Fatalf("missing %q: %s", want, frame)
				}
			}
			if strings.Contains(frame, "ctrl-r reset view") {
				t.Fatal("empty table shows reset instructions")
			}
			p.resetView()
			if len(p.matches) != 1 || p.stateLabel() != "Top-level" {
				t.Fatal("reset did not restore all sessions")
			}
		})
	}
}
