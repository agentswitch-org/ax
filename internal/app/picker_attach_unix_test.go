//go:build unix

package app

import (
	"bufio"

	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
)

func TestBatchOpeningAdoptsExistingHarnesses(t *testing.T) {
	home := isolate(t)
	setupPickerAttachState(t)
	const id = "10000000-0000-4000-8000-000000000018"
	s := session.Session{Details: session.Details{ID: id, Harness: "claude", Dir: t.TempDir()}, Created: time.Now()}
	other := session.Session{Details: session.Details{ID: "other", Harness: "claude", Dir: s.Dir}, Created: s.Created}
	pid := os.Getpid()
	writeClaudeRegistration(t, home, id, pid, live.ProcessStartedAt(pid))
	choice := nomuxChoice(s, other)
	choice.Config = loadConfig()
	choice.Sessions = choice.Picked
	expectExit(t, 1)
	for _, background := range []bool{false, true} {
		// The writer vetoes a duplicate, but this inventory cannot route it.
		mx := &inspectedPaneMux{}
		mx.panes = []mux.Pane{
			{ID: "%1", Locator: "fixture:0.0", Cmd: "claude", Cwd: s.Dir, PID: pid, Location: mux.Location{SessionID: "$0", WindowID: "@1"}},
			{ID: "%2", Locator: "fixture:1.0", Cmd: "claude", Cwd: s.Dir, Tag: other.ID, SessionID: other.ID, SessionVerified: true, Location: mux.Location{SessionID: "$0", WindowID: "@2"}},
		}
		a := App{mux: mx}
		var failure string
		if background {
			opened, err := a.openWindows(choice.Config, choice.Picked, choice.Sessions, nil)
			if opened != 0 || err == nil {
				t.Fatalf("opened=%d err=%v", opened, err)
			}
			failure = err.Error()
		} else {
			failure = captureStderr(t, func() { a.act(choice) })
		}
		if !strings.Contains(failure, id) || !strings.Contains(failure, "Claude has this Session open") || strings.Contains(failure, other.ID+":") {
			t.Fatalf("background=%v: expected only the unroutable writer to fail: %s", background, failure)
		}
		if mx.reads != 1 || len(mx.opens) != 0 || len(mx.focuses) != 0 {
			t.Fatalf("background=%v: scans=%d opens=%v focuses=%v", background, mx.reads, mx.opens, mx.focuses)
		}
	}
}

func startHarnessStandIn(t *testing.T) int {
	t.Helper()
	c := exec.Command("sleep", "30")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if c.Process != nil {
			_ = c.Process.Kill()
			_, _ = c.Process.Wait()
		}
	})
	return c.Process.Pid
}

func writeRunningLiveRecordForTest(t *testing.T, id string, pid int, cmd string) {
	t.Helper()
	if err := live.StartDirect(id, pid, cmd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { live.Remove(id) })

	e, ok := live.Snapshot()[id]
	if !ok {
		t.Fatalf("live snapshot missing test fixture %q", id)
	}
	if !live.Running(e) {
		t.Fatalf("running fixture did not verify as live: %#v", e)
	}
}

func TestPickerSingleLocalRunningWithoutHolderDoesNotDuplicate(t *testing.T) {
	expectExit(t, 1)
	setupPickerAttachState(t)
	const id = "running-unheld"
	pid := startHarnessStandIn(t)
	writeRunningLiveRecordForTest(t, id, pid, "claude --resume running-unheld")
	mx := &recordingWindowMux{}
	a := App{mux: mx}

	stderr := captureStderr(t, func() {
		a.act(nomuxChoice(session.Session{Details: session.Details{ID: id, Harness: "claude"}}))
	})

	if len(mx.opens) != 0 {
		t.Fatalf("running session without a holder must not open a duplicate window, got %#v", mx.opens)
	}
	if !strings.Contains(stderr, "session is live in another terminal") {
		t.Fatalf("stderr = %q, want clear live/unattachable failure", stderr)
	}
}

func TestAttachDirectRunningWithoutHolderDoesNotDuplicate(t *testing.T) {
	home := isolate(t)
	base, err := os.MkdirTemp("/tmp", "axs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	t.Setenv("XDG_RUNTIME_DIR", base)
	const id = "00000000-0000-0000-0000-00000000a742"
	writeClaudeTranscript(t, home, id, "still running")
	pid := startHarnessStandIn(t)
	writeRunningLiveRecordForTest(t, id, pid, "claude --resume "+id)

	var execs []string
	exitCode := -1
	origHeld, origExit := execSessionFn, exitFn
	execSessionFn = func(h config.Harness, s session.Session, override *string) error {
		execs = append(execs, s.ID+"\x00"+resumeCmd(h, s, override))
		return nil
	}
	exitFn = func(code int) { exitCode = code }
	t.Cleanup(func() {
		execSessionFn = origHeld
		exitFn = origExit
	})

	stderr := captureStderr(t, func() {
		App{mux: inactiveMux{}}.Attach([]string{id})
	})

	if exitCode != 1 {
		t.Fatalf("exit code = %d, want 1", exitCode)
	}
	if len(execs) != 0 {
		t.Fatalf("direct attach must not exec/spawn a duplicate holder, got %#v", execs)
	}
	if !strings.Contains(stderr, "session is live in another terminal") {
		t.Fatalf("stderr = %q, want clear live/unattachable failure", stderr)
	}
}

func TestRelaunchFailurePreservesActivity(t *testing.T) {
	home := isolate(t)
	const id = "00000000-0000-4000-8000-000000000918"
	writeClaudeTranscript(t, home, id, "saved conversation")
	process := exec.Command("sh", "-c", "trap '' TERM; printf 'ready\\n'; exec sleep 30")
	ready, err := process.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { process.Process.Kill(); process.Wait() })
	if line, err := bufio.NewReader(ready).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("stand-in failed to start: %q, %v", line, err)
	}
	writeRunningLiveRecordForTest(t, id, process.Process.Pid, "fixture")
	if err := state.WriteHook(id, "blocked"); err != nil {
		t.Fatal(err)
	}
	oldExit, oldExec := exitFn, execSessionFn
	t.Cleanup(func() { exitFn, execSessionFn = oldExit, oldExec })
	code := 0
	exitFn = func(c int) { code = c }
	execSessionFn = func(config.Harness, session.Session, *string) error {
		t.Fatal("relaunch started before the existing process stopped")
		return nil
	}
	stderr := captureStderr(t, func() { App{mux: inactiveMux{}}.Attach([]string{id, "--yolo"}) })
	if code != 1 || !strings.Contains(stderr, "session did not stop within 5 seconds") {
		t.Errorf("code=%d error=%q", code, stderr)
	}
	if !state.Blocked(id) {
		t.Fatal("failed stop cleared activity")
	}
}
