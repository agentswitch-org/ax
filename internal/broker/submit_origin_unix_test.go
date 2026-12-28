//go:build darwin || linux

package broker

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/messageorigin"
	"github.com/agentswitch-org/ax/internal/testcmd"
	"github.com/google/uuid"
)

func TestInteractiveSubmitTrackerStateMachine(t *testing.T) {
	t.Run("normal keystroke sequence then Enter", func(t *testing.T) {
		var tr interactiveSubmitTracker
		for _, ch := range []byte("hello world") {
			if tr.feedPhysicalUser("tty-1", []byte{ch}, true) {
				t.Fatalf("unexpected early submit on %q", ch)
			}
		}
		if !tr.feedPhysicalUser("tty-1", []byte{'\r'}, true) {
			t.Fatal("expected clean interactive submit on Enter")
		}
		// Immediately following bare Enter must not submit again.
		if tr.feedPhysicalUser("tty-1", []byte{'\r'}, true) {
			t.Fatal("bare second Enter must not submit")
		}
	})

	t.Run("kitty Enter and Shift+Enter continuation", func(t *testing.T) {
		var tr interactiveSubmitTracker
		if tr.feedPhysicalUser("tty-1", []byte("line 1"), true) {
			t.Fatal("unexpected submit before Enter")
		}
		// Shift+Enter (mods=2) and Kitty release (:3) are not submits.
		if tr.feedPhysicalUser("tty-1", []byte("\x1b[13;2u"), true) {
			t.Fatal("Shift+Enter must not submit")
		}
		if tr.feedPhysicalUser("tty-1", []byte("\x1b[13;1:3u"), true) {
			t.Fatal("Kitty key release must not submit")
		}
		if tr.feedPhysicalUser("tty-1", []byte("line 2"), true) {
			t.Fatal("unexpected submit on line 2")
		}
		if !tr.feedPhysicalUser("tty-1", []byte("\x1b[13u"), true) {
			t.Fatal("expected submit on unmodified Kitty Enter")
		}
	})

	t.Run("backslash and Alt+Enter continuations", func(t *testing.T) {
		var tr interactiveSubmitTracker
		tr.feedPhysicalUser("tty-1", []byte("line1\\"), true)
		if tr.feedPhysicalUser("tty-1", []byte("\r"), true) {
			t.Fatal("backslash+Enter must not submit")
		}
		tr.feedPhysicalUser("tty-1", []byte("line2"), true)
		tr.feedPhysicalUser("tty-1", []byte{0x1b}, true)
		if tr.feedPhysicalUser("tty-1", []byte("\r"), true) {
			t.Fatal("Alt+Enter must not submit")
		}
		tr.feedPhysicalUser("tty-1", []byte("line3"), true)
		if !tr.feedPhysicalUser("tty-1", []byte("\r"), true) {
			t.Fatal("expected final Enter submit")
		}
	})

	t.Run("bracketed paste with embedded CR and empty paste", func(t *testing.T) {
		var tr interactiveSubmitTracker
		// Empty paste + Enter must not submit.
		if tr.feedPhysicalUser("tty-1", []byte("\x1b[200~\x1b[201~"), true) {
			t.Fatal("empty paste must not submit")
		}
		if tr.feedPhysicalUser("tty-1", []byte("\r"), true) {
			t.Fatal("Enter after empty paste must not submit")
		}
		// Multi-line paste with embedded CR must not submit until trailing Enter.
		if tr.feedPhysicalUser("tty-1", []byte("\x1b[200~first\rsecond\x1b[201~"), true) {
			t.Fatal("embedded CR inside bracketed paste must not submit")
		}
		if !tr.feedPhysicalUser("tty-1", []byte("\r"), true) {
			t.Fatal("Enter after non-empty bracketed paste must submit")
		}
	})

	t.Run("control traffic arrows and slash commands rejected", func(t *testing.T) {
		var tr interactiveSubmitTracker
		// Arrow keys, Home/End, bare ESC + Enter: no content.
		tr.feedPhysicalUser("tty-1", []byte("\x1b[A\x1b[B\x1b[H"), true)
		if tr.feedPhysicalUser("tty-1", []byte("\r"), true) {
			t.Fatal("arrow navigation + Enter must not submit")
		}
		// Slash command rejected.
		tr.feedPhysicalUser("tty-1", []byte("  /status"), true)
		if tr.feedPhysicalUser("tty-1", []byte("\r"), true) {
			t.Fatal("slash command must not emit human message submit")
		}
		// Ctrl-C clears draft.
		tr.feedPhysicalUser("tty-1", []byte("aborted prompt"), true)
		tr.feedPhysicalUser("tty-1", []byte{0x03}, true)
		if tr.feedPhysicalUser("tty-1", []byte("\r"), true) {
			t.Fatal("Enter after Ctrl-C must not submit")
		}
	})

	t.Run("unbracketed batch pipe and trailing bytes rejected", func(t *testing.T) {
		var tr interactiveSubmitTracker
		if tr.feedPhysicalUser("tty-1", []byte("line1\rline2\r"), true) {
			t.Fatal("multi-CR unbracketed batch must not submit")
		}
		if tr.feedPhysicalUser("tty-1", []byte("line1\rtrailing"), true) {
			t.Fatal("CR with trailing bytes in same write must not submit")
		}
	})

	t.Run("machine staging and ambiguous client taint draft", func(t *testing.T) {
		var tr interactiveSubmitTracker
		// Machine staged text (enter=false) taints draft even if human hits Enter.
		tr.onMachineInput(false)
		if tr.feedPhysicalUser("tty-1", []byte("\r"), true) {
			t.Fatal("Enter after machine-staged draft must not emit human submit")
		}
		// Clean subsequent draft succeeds.
		tr.feedPhysicalUser("tty-1", []byte("fresh human input"), true)
		if !tr.feedPhysicalUser("tty-1", []byte("\r"), true) {
			t.Fatal("expected clean draft after reset to submit")
		}

		// Ambiguous non-physical write taints draft until submitted.
		tr.onAmbiguousWrite([]byte("browser draft"))
		tr.feedPhysicalUser("tty-1", []byte(" edit"), true)
		if tr.feedPhysicalUser("tty-1", []byte("\r"), true) {
			t.Fatal("Enter on ambiguous-tainted draft must not emit human submit")
		}

		// Different actor continuing draft taints draft.
		tr.feedPhysicalUser("tty-1", []byte("part 1"), true)
		tr.feedPhysicalUser("tty-2", []byte("part 2"), true)
		if tr.feedPhysicalUser("tty-2", []byte("\r"), true) {
			t.Fatal("draft edited by two actors must not emit human submit")
		}

		// Ambiguous full submit clears taint for a later clean single-viewer draft.
		tr.onAmbiguousWrite([]byte("browser full\r"))
		tr.feedPhysicalUser("tty-1", []byte("clean after browser"), true)
		if !tr.feedPhysicalUser("tty-1", []byte("\r"), true) {
			t.Fatal("clean single-viewer draft after ambiguous submit should succeed")
		}
	})
}

func TestIsUnambiguousPhysicalViewer(t *testing.T) {
	phys1 := &viewer{pid: 1001, viewport: true, actor: ClientRecord{ClientOrigin: ClientOrigin{Kind: "tty", ID: "actor-1"}, PID: 1001}}
	phys2 := &viewer{pid: 1002, viewport: true, actor: ClientRecord{ClientOrigin: ClientOrigin{Kind: "tty", ID: "actor-2"}, PID: 1002}}
	web := &viewer{pid: 0, viewport: false, actor: ClientRecord{ClientOrigin: ClientOrigin{Kind: "web", ID: "web-1"}}}
	spoofKind := &viewer{pid: 1003, viewport: true, actor: ClientRecord{ClientOrigin: ClientOrigin{Kind: "mcp", ID: "mcp-1"}, PID: 1003}}

	sup := &supervisor{display: &display{viewers: []*viewer{phys1}}}
	if !sup.isUnambiguousPhysicalViewer(phys1) {
		t.Fatal("sole physical tty viewer should be unambiguous")
	}

	// Non-tty origin kind rejected.
	sup.display.viewers = []*viewer{spoofKind}
	if sup.isUnambiguousPhysicalViewer(spoofKind) {
		t.Fatal("non-tty origin kind must not be treated as physical human viewer")
	}

	// Browser open viewer rejected.
	sup.display.viewers = []*viewer{web}
	if sup.isUnambiguousPhysicalViewer(web) {
		t.Fatal("web/open viewer must not be treated as physical human viewer")
	}

	// Multiple attached physical viewers -> ambiguous.
	sup.display.viewers = []*viewer{phys1, phys2}
	if sup.isUnambiguousPhysicalViewer(phys1) {
		t.Fatal("multiple physical viewers must be ambiguous")
	}

	// Physical + web viewer attached simultaneously -> ambiguous.
	sup.display.viewers = []*viewer{phys1, web}
	if sup.isUnambiguousPhysicalViewer(phys1) {
		t.Fatal("physical + web viewer must be ambiguous")
	}

	// Physical viewer + distinct native client -> ambiguous.
	sup.display.viewers = []*viewer{phys1}
	sup.nativeClients = []*nativeClient{{pid: 2002, actor: ClientRecord{ClientOrigin: ClientOrigin{Kind: "tty", ID: "actor-native"}, PID: 2002}}}
	if sup.isUnambiguousPhysicalViewer(phys1) {
		t.Fatal("physical viewer + distinct native client must be ambiguous")
	}
}

func TestBrokerSendReadyOriginAttribution(t *testing.T) {
	dir := t.TempDir()
	testcmd.OwnSupervisors(t)
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("AX_ORIGIN_CLIENT", "")

	id := uuid.NewString()
	// Start a minimal raw-mode bracketed-paste fixture matching ready_unix_test.go.
	script := `stty raw -echo
printf '\033[?2004hREADY\n'
exec /bin/cat >/dev/null`
	info, err := Start(t.Context(), Spec{
		ID:      id,
		Harness: "fixture",
		Format:  "fixture",
		Dir:     dir,
		Env:     os.Environ(),
		Argv:    []string{"/bin/sh", "-c", script},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = Stop(context.Background(), info.ID, info.RunID) })

	// Wait for PTY to enter raw mode + bracketed paste + output.
	var st ReadyStatus
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st, err = Readiness(t.Context(), id, info.RunID)
		if err == nil && st.PTYReady() {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !st.PTYReady() {
		t.Fatalf("fixture PTY never became ready: %+v err=%v", st, err)
	}

	// 1. Refused SendReady (mismatched InputSeq) must record NOTHING.
	if _, err := SendReady(WithClientOrigin(t.Context(), ClientOrigin{Kind: "acp", ID: "acp-bridge"}), id, info.RunID, "refused message", st.InputSeq+99); err == nil {
		t.Fatal("expected ErrNotReady for stale InputSeq")
	}

	// 2. Confirmed ACP SendReady records automation (digest only, no raw text on disk).
	const acpPrompt = "ACP-SECRET-AUTOMATION-PROMPT-7741"
	acpSent := time.Now().UTC()
	nextSeq, err := SendReady(WithClientOrigin(t.Context(), ClientOrigin{Kind: "acp", ID: "acp-bridge"}), id, info.RunID, acpPrompt, st.InputSeq)
	if err != nil {
		t.Fatalf("ACP SendReady: %v", err)
	}

	// 3. Confirmed SendReadyAllowError (non-ACP) records conservative unknown suppressor.
	const otherPrompt = "NON-ACP-GUARDED-PROMPT-9912"
	otherSent := time.Now().UTC()
	if _, err := SendReadyAllowError(WithClientOrigin(t.Context(), ClientOrigin{Kind: "tty", ID: "native-1"}), id, info.RunID, otherPrompt, nextSeq); err != nil {
		t.Fatalf("SendReadyAllowError: %v", err)
	}

	// Stop supervisor cleanly so originCh drains before checking persisted files.
	if err := Stop(t.Context(), info.ID, info.RunID); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	// Verify no raw prompt text was written to state dir.
	originDir := filepath.Join(dir, "ax", "message-origin")
	entries, err := os.ReadDir(originDir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", originDir, err)
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(originDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), acpPrompt) || strings.Contains(string(raw), otherPrompt) || strings.Contains(string(raw), "refused message") {
			t.Fatalf("raw prompt text leaked into %s: %s", e.Name(), raw)
		}
	}

	ov := messageorigin.Load()
	if o, s := ov.Lookup(id, 1, acpSent.Add(100*time.Millisecond), "refused message"); o != "" || s != "" {
		t.Fatalf("refused SendReady attributed: (%q, %q)", o, s)
	}
	if o, s := ov.Lookup(id, 2, acpSent.Add(150*time.Millisecond), acpPrompt); o != messageorigin.OriginAutomation || s != "" {
		t.Fatalf("ACP SendReady attributed (%q, %q), want (automation, '')", o, s)
	}
	if o, s := ov.Lookup(id, 3, otherSent.Add(150*time.Millisecond), otherPrompt); o != "" || s != "" {
		t.Fatalf("SendReadyAllowError attributed (%q, %q), want conservative empty", o, s)
	}
}

func TestSupervisorNativeSubmitRecorderAndAmbiguity(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)

	// Open a lightweight pipe as master fd so writePTY succeeds without allocating a host PTY.
	rPipe, wPipe, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = rPipe.Close()
		_ = wPipe.Close()
	})
	go func() {
		var buf [4096]byte
		for {
			if _, err := rPipe.Read(buf[:]); err != nil {
				return
			}
		}
	}()

	id := uuid.NewString()
	runID := strings.Repeat("a", 32)
	disp := newDisplay(80, 24)
	t.Cleanup(func() { disp.vt.Close() })

	phys1 := &viewer{
		pid:      1001,
		viewport: true,
		actor:    ClientRecord{ClientOrigin: ClientOrigin{Kind: "tty", ID: "tty-actor-1"}, PID: 1001},
	}
	web := &viewer{
		pid:      0,
		viewport: false,
		actor:    ClientRecord{ClientOrigin: ClientOrigin{Kind: "web", ID: "web-actor-1"}},
	}

	sup := &supervisor{
		master:  wPipe,
		exited:  make(chan struct{}),
		display: disp,
		claimed: id,
		info:    Info{ID: id, RunID: runID},
	}
	sup.startOriginRecorder()

	// 1. Sole unambiguous physical viewer submits interactive text -> records native submit marker.
	disp.viewers = []*viewer{phys1}
	tClean := time.Now().UTC()
	const secretTyped = "TYPED-PRIVATE-HUMAN-TEXT-4411"
	if err := sup.writeViewerParts(phys1, []inputPart{
		{data: []byte("\x1b[I"), protocol: true, focus: true},
		{data: []byte(secretTyped), user: true, flushEsc: true},
		{data: []byte("\r"), user: true, flushEsc: true},
	}); err != nil {
		t.Fatalf("writeViewerParts clean: %v", err)
	}

	// 2. Ambiguous multi-client (physical + web) must NOT record native submit.
	disp.viewers = []*viewer{phys1, web}
	if err := sup.writeViewerParts(phys1, []inputPart{
		{data: []byte("ambiguous text"), user: true, flushEsc: true},
		{data: []byte("\r"), user: true, flushEsc: true},
	}); err != nil {
		t.Fatalf("writeViewerParts ambiguous: %v", err)
	}

	// 3. Machine-staged draft followed by sole physical viewer Enter must NOT record native submit.
	disp.viewers = []*viewer{phys1}
	if err := sup.send(request{Op: "send", ID: id, RunID: runID, Data: []byte("staged"), Enter: false}); err != nil {
		t.Fatalf("stage send: %v", err)
	}
	if err := sup.writeViewerParts(phys1, []inputPart{
		{data: []byte("\r"), user: true, flushEsc: true},
	}); err != nil {
		t.Fatalf("writeViewerParts after stage: %v", err)
	}

	// Flush recorder cleanly.
	sup.control.Lock()
	done := sup.closeOriginRecorderLocked()
	sup.control.Unlock()
	<-done

	// Verify ZERO keystrokes/raw text appear in persisted files.
	originDir := filepath.Join(dir, "ax", "message-origin")
	entries, err := os.ReadDir(originDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(originDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), secretTyped) || strings.Contains(string(raw), "ambiguous") || strings.Contains(string(raw), "staged") {
			t.Fatalf("native submit file leaked keystrokes: %s", raw)
		}
	}

	ov := messageorigin.Load()
	// Turn 1 matches the single clean submit -> human.
	if o, s := ov.Lookup(id, 1, tClean.Add(100*time.Millisecond), secretTyped); o != messageorigin.OriginHuman || s != "" {
		t.Fatalf("turn 1 = (%q, %q), want (human, '')", o, s)
	}
	// Turn 2 has NO second submit marker (ambiguous + staged were suppressed!) -> empty.
	if o, s := ov.Lookup(id, 2, tClean.Add(200*time.Millisecond), "ambiguous text"); o != "" || s != "" {
		t.Fatalf("turn 2 unexpectedly attributed: (%q, %q)", o, s)
	}
	if o, s := ov.Lookup(id, 3, tClean.Add(300*time.Millisecond), "staged"); o != "" || s != "" {
		t.Fatalf("turn 3 unexpectedly attributed: (%q, %q)", o, s)
	}
}
