package harness

import (
	"testing"

	"github.com/agentswitch-org/ax/internal/session"
)

func TestParseLiveScreenStatusAndMerge(t *testing.T) {
	codexScreen := `
Some output line above
• Exploring 4 files (14s • esc to interrupt)
  ↳ also check mobile breakpoints after tests
  ↳ update the docs when done
  ↳ Option+Up to edit all queued messages
────────────────────────────
› 
  gpt-6.2-astra xhigh · 64% context left
`
	st := ParseLiveScreenStatus("codex", codexScreen)
	if st.Phase != "working" || st.Summary != "Exploring 4 files" {
		t.Fatalf("unexpected screen status: %+v", st)
	}
	if len(st.Queued) != 2 || st.Queued[0] != "also check mobile breakpoints after tests" {
		t.Fatalf("unexpected queued messages: %+v", st.Queued)
	}

	tr := session.LiveStatus{
		Phase:   "working",
		Tool:    "Bash",
		Summary: "Running: go test ./...",
		Source:  "transcript",
	}
	merged := MergeLiveStatus(tr, st, "live", "working", "")
	if merged.Summary != "Running: go test ./..." || len(merged.Queued) != 2 {
		t.Fatalf("unexpected merged status: %+v", merged)
	}

	idleMerged := MergeLiveStatus(session.LiveStatus{}, session.LiveStatus{}, "stopped", "idle", "")
	if !idleMerged.Empty() {
		t.Fatalf("expected empty status for stopped session, got %+v", idleMerged)
	}

	abortedMerged := MergeLiveStatus(tr, session.LiveStatus{}, "live", "idle", "")
	if !abortedMerged.Empty() {
		t.Fatalf("expected empty status for idle session without screen spinner, got %+v", abortedMerged)
	}

	queuedIdle := MergeLiveStatus(tr, session.LiveStatus{Queued: []string{"next task"}, Source: "screen"}, "live", "idle", "")
	if queuedIdle.Phase != "" || queuedIdle.Summary != "" || len(queuedIdle.Queued) != 1 || queuedIdle.Queued[0] != "next task" {
		t.Fatalf("expected queued-only status when idle, got %+v", queuedIdle)
	}
}
