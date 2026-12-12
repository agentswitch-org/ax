package state

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestFileActivityHookPrecedence(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)

	tf := filepath.Join(dir, "transcript.jsonl")
	if err := os.WriteFile(tf, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(tf, old, old); err != nil {
		t.Fatal(err)
	}
	s := session.Session{Details: session.Details{ID: "sess-1"}, File: tf}

	if got := activityOf(s, readHook(s.ID)); got != Idle {
		t.Fatalf("no hook: FileActivity = %q, want %q", got, Idle)
	}

	if err := WriteHook(s.ID, "working"); err != nil {
		t.Fatal(err)
	}
	if got := activityOf(s, readHook(s.ID)); got != Working {
		t.Fatalf("fresh working hook: FileActivity = %q, want %q", got, Working)
	}

	if err := WriteHook(s.ID, "blocked"); err != nil {
		t.Fatal(err)
	}
	if got := activityOf(s, readHook(s.ID)); got != Idle {
		t.Fatalf("blocked hook: FileActivity = %q, want %q", got, Idle)
	}
	if !Blocked(s.ID) {
		t.Fatal("Blocked = false for a blocked hook, want true")
	}

	if err := WriteHook(s.ID, "working"); err != nil {
		t.Fatal(err)
	}
	hp := filepath.Join(hookStateDir(), s.ID)
	staleT := time.Now().Add(-HookFresh - time.Minute)
	if err := os.Chtimes(hp, staleT, staleT); err != nil {
		t.Fatal(err)
	}
	if got := activityOf(s, readHook(s.ID)); got != Idle {
		t.Fatalf("stale working hook + old mtime: FileActivity = %q, want %q", got, Idle)
	}

	now := time.Now()
	if err := os.Chtimes(tf, now, now); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(hp, staleT, staleT); err != nil {
		t.Fatal(err)
	}
	if got := activityOf(s, readHook(s.ID)); got != Working {
		t.Fatalf("stale hook + fresh mtime: FileActivity = %q, want %q", got, Working)
	}
}

func TestTerminalMarker(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	id := "sess-done"

	if Terminal(id) {
		t.Fatal("no hook: Done = true, want false")
	}
	for _, st := range []string{"working", "idle", "blocked"} {
		if err := WriteHook(id, st); err != nil {
			t.Fatal(err)
		}
		if Terminal(id) {
			t.Fatalf("%q hook: Done = true, want false", st)
		}
	}
	if err := WriteHook(id, "done"); err != nil {
		t.Fatal(err)
	}
	if !Terminal(id) {
		t.Fatal("done hook: Done = false, want true")
	}

	hp := filepath.Join(hookStateDir(), id)
	staleT := time.Now().Add(-HookFresh - time.Minute)
	if err := os.Chtimes(hp, staleT, staleT); err != nil {
		t.Fatal(err)
	}
	if !Terminal(id) {
		t.Fatal("stale done hook: Done = false, want true (not aged out)")
	}

	rt := ComputeAll([]session.Session{{Details: session.Details{ID: id}}}, nil)
	if !rt[id].Done {
		t.Fatal("ComputeAll did not set Runtime.Done for a done hook")
	}
}

func TestInvalidLiveProcessDoesNotProduceWorkingRuntime(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	id := "dead-live"
	tf := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(tf, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := os.Chtimes(tf, now, now); err != nil {
		t.Fatal(err)
	}
	if err := WriteHook(id, "working"); err != nil {
		t.Fatal(err)
	}
	writeLiveRecordForTest(t, id, now, -1)

	rt := ComputeAll([]session.Session{{Details: session.Details{ID: id}, File: tf}}, nil)
	if rt[id].State == Live {
		t.Fatalf("invalid pid heartbeat classified as live: %+v", rt[id])
	}
	if rt[id].Activity == Working {
		t.Fatalf("invalid pid heartbeat classified as working: %+v", rt[id])
	}
	if live.LiveIDs()[id] {
		t.Fatal("invalid pid heartbeat appeared in LiveIDs")
	}
}

func TestOldOwnerCannotKeepLiveColumnsActive(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	pid := os.Getpid()
	start := live.ProcessStartedAt(pid)
	if start.IsZero() {
		t.Fatal("missing process start")
	}
	old := start.Add(-time.Second)
	for _, h := range []string{"claude", "codex", "pi", "grok", "antigravity", "opencode", "custom"} {
		for _, signal := range []string{"blocked", "working"} {
			s := session.Session{Details: session.Details{ID: h, Harness: h, Last: old}, TurnState: signal, TurnAt: old}
			if err := WriteHook(h, signal); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(filepath.Join(hookStateDir(), h), old, old); err != nil {
				t.Fatal(err)
			}
			r := ComputeWithOwners([]session.Session{s}, map[string]string{h: "pane"}, map[string]int{h: pid})[h]
			if r.State != Live || r.Activity != Idle || r.Waiting != "" || !r.StoppedAt.IsZero() {
				t.Errorf("%s inherited old %s: %+v", h, signal, r)
			}
		}
	}
}

func TestNotificationPrecedence(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s := session.Session{Details: session.Details{ID: "thread", Harness: "custom"}, Format: "claude", TurnAt: time.Now().Add(-time.Minute), TurnState: "stop"}
	for _, tc := range []struct {
		hook string
		wait bool
	}{{"blocked", false}, {"input", true}} {
		if err := WriteHook(s.ID, tc.hook); err != nil {
			t.Fatal(err)
		}
		r := ComputeAll([]session.Session{s}, map[string]string{s.ID: "pane"})[s.ID]
		if (r.Waiting == "input") != tc.wait || r.StoppedAt.IsZero() {
			t.Fatalf("after %q: %+v", tc.hook, r)
		}
	}
	s.TurnState = "blocked"
	if err := WriteHook(s.ID, "idle"); err != nil {
		t.Fatal(err)
	}
	if r := ComputeAll([]session.Session{s}, map[string]string{s.ID: "pane"})[s.ID]; r.Waiting != "input" {
		t.Fatalf("subagent idle hid pending user question: %+v", r)
	}
}

func TestLaterNativeTurnSupersedesTerminalMarker(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, v := range []string{"done", "failed"} {
		if err := WriteHook(v, v); err != nil {
			t.Fatal(err)
		}
		s := session.Session{Details: session.Details{ID: v}, TurnState: "working", TurnAt: time.Now().Add(time.Second)}
		r := ComputeAll([]session.Session{s}, map[string]string{v: "pane"})[v]
		if r.Done || r.Failed || !r.TerminalAt.IsZero() || r.Activity != Working {
			t.Fatal(r)
		}
	}
}

func writeLiveRecordForTest(t *testing.T, id string, lastOutput time.Time, pid int) {
	t.Helper()
	path := filepath.Join(axdir.State("live"), id)
	data := []byte(fmt.Sprintf("%d\t%d\tax run", lastOutput.Unix(), pid))
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := os.Chtimes(path, now, now); err != nil {
		t.Fatal(err)
	}
}
