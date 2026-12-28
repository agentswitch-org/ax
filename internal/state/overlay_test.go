package state_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	_ "github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
)

func TestCodexAndGrokRuntimeOverlaysViaHarnessObserver(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	start := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
	old := start.Add(-time.Hour)
	fresh := start.Add(5 * time.Second)

	t.Run("codex dormant and live bypass", func(t *testing.T) {
		dormant := session.Session{
			Details:  session.Details{ID: "codex-dormant", Harness: "codex"},
			Format:   "codex",
			Bypass:   true,
			BypassAt: old,
		}
		if r := state.ComputeAll([]session.Session{dormant}, nil)[dormant.ID]; !r.Yolo || r.State == state.Live {
			t.Fatalf("dormant codex bypass lost: %+v", r)
		}

		run := &broker.Info{ID: "codex-live", Harness: "codex", RunID: "run-1", PID: os.Getpid(), Started: start}
		staleLive := session.Session{
			Details:    session.Details{ID: run.ID, Harness: "codex"},
			Format:     "codex",
			Managed:    true,
			ManagedRun: run,
			Bypass:     true,
			BypassAt:   old,
		}
		if r := state.ComputeAll([]session.Session{staleLive}, nil)[run.ID]; r.Yolo {
			t.Fatalf("stale codex bypass leaked across owner start: %+v", r)
		}

		freshLive := staleLive
		freshLive.BypassAt = fresh
		if r := state.ComputeAll([]session.Session{freshLive}, nil)[run.ID]; !r.Yolo {
			t.Fatalf("fresh codex bypass ignored: %+v", r)
		}
	})

	t.Run("grok permission yolo and legacy block clearing", func(t *testing.T) {
		const id = "11111111-2222-4333-8444-555555555555"
		dir := filepath.Join(t.TempDir(), id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		eventsPath := filepath.Join(dir, "events.jsonl")
		writeEvents := func(lines ...string) {
			t.Helper()
			var body string
			for _, ln := range lines {
				body += ln + "\n"
			}
			if err := os.WriteFile(eventsPath, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		run := &broker.Info{ID: id, Harness: "grok", RunID: "run-g", PID: os.Getpid(), Started: start}
		s := session.Session{
			Details:    session.Details{ID: id, Harness: "grok"},
			Format:     "grok",
			File:       filepath.Join(dir, "updates.jsonl"),
			Managed:    true,
			ManagedRun: run,
			TurnState:  "working",
			TurnAt:     fresh.Add(10 * time.Second),
		}

		// Stale events before owner start must be ignored.
		writeEvents(
			fmt.Sprintf(`{"type":"yolo_toggled","ts":%q,"enabled":true}`, old.Format(time.RFC3339Nano)),
			fmt.Sprintf(`{"type":"permission_requested","ts":%q,"tool_name":"edit"}`, old.Format(time.RFC3339Nano)),
		)
		if r := state.ComputeAll([]session.Session{s}, nil)[id]; r.Yolo || r.Waiting != "" || r.PendingPermission {
			t.Fatalf("stale grok events applied: %+v", r)
		}

		// Fresh permission + yolo override even a newer parallel working turn.
		writeEvents(
			fmt.Sprintf(`{"type":"yolo_toggled","ts":%q,"enabled":true}`, fresh.Format(time.RFC3339Nano)),
			fmt.Sprintf(`{"type":"permission_requested","ts":%q,"tool_name":"edit"}`, fresh.Add(time.Second).Format(time.RFC3339Nano)),
		)
		if r := state.ComputeAll([]session.Session{s}, nil)[id]; !r.Yolo || r.Waiting != "input" || !r.PendingPermission || r.Activity != state.Idle {
			t.Fatalf("fresh grok permission/yolo not applied: %+v", r)
		}

		// Legacy blocked hook is cleared when Grok reports turn_ended.
		if err := state.WriteHook(id, "blocked"); err != nil {
			t.Fatal(err)
		}
		endedAt := fresh.Add(20 * time.Second)
		writeEvents(
			fmt.Sprintf(`{"type":"turn_ended","ts":%q}`, endedAt.Format(time.RFC3339Nano)),
		)
		s.TurnState = "working"
		s.TurnAt = fresh.Add(5 * time.Second)
		if r := state.ComputeAll([]session.Session{s}, nil)[id]; r.Waiting != "" || r.PendingPermission || r.Activity != state.Idle || !r.StoppedAt.Equal(endedAt) {
			t.Fatalf("grok turn_ended did not clear legacy block: %+v", r)
		}
	})
}

func TestStateRuntimeOverlayNoDriftFallback(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	start := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
	fresh := start.Add(5 * time.Second)

	const grokID = "22222222-3333-4444-8555-666666666666"
	dir := filepath.Join(t.TempDir(), grokID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(fmt.Sprintf(
		`{"type":"yolo_toggled","ts":%q,"enabled":true}`+"\n"+
			`{"type":"permission_requested","ts":%q,"tool_name":"bash"}`+"\n",
		fresh.Format(time.RFC3339Nano), fresh.Add(time.Second).Format(time.RFC3339Nano),
	)), 0o600); err != nil {
		t.Fatal(err)
	}

	codex := session.Session{
		Details:  session.Details{ID: "codex-no-obs", Harness: "codex"},
		Format:   "codex",
		Bypass:   true,
		BypassAt: fresh,
	}
	grokRun := &broker.Info{ID: grokID, Harness: "grok", RunID: "run-g2", PID: os.Getpid(), Started: start}
	grok := session.Session{
		Details:    session.Details{ID: grokID, Harness: "grok"},
		Format:     "grok",
		File:       filepath.Join(dir, "updates.jsonl"),
		Managed:    true,
		ManagedRun: grokRun,
		TurnState:  "working",
		TurnAt:     fresh,
	}

	t.Run("nil observer preserves base fallbacks without hidden codex/grok inference", func(t *testing.T) {
		defer state.SwapRuntimeObserverForTest(nil)()

		rt := state.ComputeAll([]session.Session{codex, grok}, nil)
		if rt[codex.ID].Yolo {
			t.Fatalf("nil observer ran drifted codex bypass fallback: %+v", rt[codex.ID])
		}
		if rt[grok.ID].Yolo || rt[grok.ID].Waiting != "" || rt[grok.ID].PendingPermission || rt[grok.ID].State != state.Live || rt[grok.ID].Activity != state.Working {
			t.Fatalf("nil observer drifted or broke base working fallback: %+v", rt[grok.ID])
		}
		if err := state.WriteHook(grokID, "input"); err != nil {
			t.Fatal(err)
		}
		if r := state.ComputeAll([]session.Session{grok}, nil)[grokID]; r.Waiting != "input" || r.Activity != state.Idle {
			t.Fatalf("base hookstate fallback broken with nil observer: %+v", r)
		}
	})

	t.Run("registered observer returning false is not overridden", func(t *testing.T) {
		calls := 0
		defer state.SwapRuntimeObserverForTest(func(config.Config, session.Session, int, time.Time) (state.RuntimeOverlay, bool) {
			calls++
			return state.RuntimeOverlay{}, false
		})()

		rt := state.ComputeAll([]session.Session{codex, grok}, nil)
		if calls != 2 || rt[codex.ID].Yolo || rt[grok.ID].Yolo || rt[grok.ID].PendingPermission {
			t.Fatalf("observer decline overridden: calls=%d codex=%+v grok=%+v", calls, rt[codex.ID], rt[grok.ID])
		}
	})
}
