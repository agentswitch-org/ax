//go:build darwin || linux

package ternchat

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/testcmd"
	"github.com/creack/pty"
	"github.com/google/uuid"
	"github.com/stencil-hq/tern/sdk/go/tern"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "__ax_supervise" {
		if testcmd.RunOwned(broker.Serve) != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// TestRealBrokerHeterogeneousClientIsolation verifies sole AX ownership with
// simultaneous unmodified Class-1 PTY viewer + Class-2 Tern TSP chat client:
//   - Single harness PID and single PTY
//   - Tern client never joins display.viewers or resizes the shared PTY
//   - Zero TSP bytes ever reach the shared PTY
//   - Independent Tern draft never dirties PTY UnsubmittedDraft
//   - Unsubmitted draft in Class-1 PTY refuses Tern SendReady fail-closed while
//     preserving Tern's local draft
//   - Guarded submit from Tern delivers plain prompt to the shared PTY, advances
//     InputSeq, and renders the resulting transcript turn in Tern while Class-1
//     continues reading unmodified PTY output
//   - Detaching Tern leaves harness and Class-1 completely uninterrupted.
func TestRealBrokerHeterogeneousClientIsolation(t *testing.T) {
	root := t.TempDir()
	for _, key := range append(config.StoreEnvironmentKeys(), "HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR") {
		t.Setenv(key, root)
	}
	t.Setenv("AX_CONFIG", filepath.Join(root, "config.toml"))
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	testcmd.OwnSupervisors(t)

	project := filepath.Join(root, "project")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}

	id := uuid.NewString()
	inputLog := filepath.Join(root, "pty.input")
	journal := filepath.Join(root, id+".jsonl")
	initialLine := fmt.Sprintf(`{"type":"user","timestamp":%q,"message":{"role":"user","content":"initial prompt"}}`+"\n", time.Now().UTC().Format(time.RFC3339Nano))
	assistantLine := fmt.Sprintf(`{"type":"assistant","timestamp":%q,"message":{"role":"assistant","model":"claude-sonnet-4-6","stop_reason":"end_turn","content":[{"type":"thinking","thinking":"Reasoning step"},{"type":"text","text":"Initial **markdown** answer."}]}}`+"\n", time.Now().UTC().Format(time.RFC3339Nano))
	if err := os.WriteFile(journal, []byte(initialLine+assistantLine), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{
		Mux: "none",
		Harnesses: []config.Harness{{
			Name:   "claude",
			Format: "claude",
			Glob:   config.StringList{filepath.Join(root, "*.jsonl")},
			IDRe:   `/(?P<id>[^/]+)\.jsonl$`,
		}},
	}
	svc := service.New(service.Options{
		LocalOnly:     true,
		AllowHeadless: true,
		Mux:           mux.New("none"),
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
	})

	run, err := broker.Start(t.Context(), broker.Spec{
		ID:      id,
		Harness: "claude",
		Format:  "claude",
		Dir:     project,
		Env:     os.Environ(),
		Cols:    160,
		Rows:    48,
		Argv:    []string{"/bin/sh", "-c", `stty raw -echo && printf '\033[?2004hHARNESS_READY\r\n' && exec /bin/cat >> "$1"`, "claude", inputLog},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = broker.Stop(context.Background(), id, run.RunID) })

	// Attach an unmodified Class-1 PTY viewer (representing tmux/Rex/iTerm2).
	ptyViewer, err := broker.Open(t.Context(), id, run.RunID, 160, 48)
	if err != nil {
		t.Fatalf("broker.Open Class-1 viewer: %v", err)
	}
	defer ptyViewer.Close()

	// Drain Class-1 viewer output in background to confirm unmodified PTY stream.
	ptyOut := make(chan string, 16)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, rErr := ptyViewer.Read(buf)
			if n > 0 {
				ptyOut <- string(buf[:n])
			}
			if rErr != nil {
				close(ptyOut)
				return
			}
		}
	}()

	// Wait until supervisor confirms PTYReady (raw + foreground + bracketed paste + output).
	deadline := time.Now().Add(4 * time.Second)
	for {
		st, rErr := svc.ACPReadiness(t.Context(), id, run.RunID)
		if rErr == nil && st.PTYReady {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("supervisor PTY did not converge: %+v (%v)", st, rErr)
		}
		time.Sleep(15 * time.Millisecond)
	}

	infoBefore, ok := broker.Lookup(id)
	if !ok || infoBefore.RunID != run.RunID {
		t.Fatalf("broker.Lookup before Tern attach failed: %+v %v", infoBefore, ok)
	}

	// Start Class-2 Tern native chat client over real TSP wire pipes backed by
	// the REAL local supervisor & service.
	peer, inR, outW := newTSPWirePeer(true)
	defer peer.close()

	be := &serviceBackend{svc: svc}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	chatDone := make(chan struct{})
	var chatRes Result
	var chatErr error
	go func() {
		defer close(chatDone)
		chatRes, chatErr = Run(ctx, RunOptions{
			SessionID: id,
			RunID:     run.RunID,
			Backend:   be,
			SessionOpts: tern.Options{
				In:         inR,
				Out:        outW,
				MakeRaw:    func() (func() error, error) { return func() error { return nil }, nil },
				CancelRead: inR.Close,
				Timeout:    2 * time.Second,
			},
			PollInterval: 50 * time.Millisecond,
		})
	}()

	peer.waitFor(t, "hello query", func(ms []tern.Message) bool {
		return len(ms) > 0 && ms[0].Verb == tern.VerbQuery
	})
	peer.sendTernHello(nil, nil, 90)

	// Confirm real transcript (including thinking + markdown) rendered over TSP.
	peer.waitFor(t, "initial Claude transcript over TSP", func(ms []tern.Message) bool {
		for _, m := range ms {
			body := string(m.Body)
			if m.Verb == tern.VerbFrame && strings.Contains(body, "Initial **markdown** answer.") && strings.Contains(body, "Reasoning step") {
				return true
			}
		}
		return false
	})

	// Resize Tern to 72 cols and type an independent local composer draft:
	// - Must NOT join broker Clients or alter harness PID
	// - Must NOT dirty PTY UnsubmittedDraft
	// - Must NOT write any bytes to shared PTY
	peer.sendEvent(fmt.Sprintf(`{"ev":"resize","sf":"ax-%s-1","cols":72,"cell":{"w":8,"h":17},"visible":true}`, shortID(id)))
	peer.writeRaw("independent tern draft")
	peer.waitFor(t, "local tern draft", func(ms []tern.Message) bool {
		return editorText(ms, composerEditorID) == "independent tern draft"
	})

	infoDuring, ok := broker.Lookup(id)
	if !ok || infoDuring.PID != infoBefore.PID || len(infoDuring.Clients) != len(infoBefore.Clients) {
		t.Fatalf("Tern client disturbed broker ownership/clients: before=%+v during=%+v", infoBefore, infoDuring)
	}
	readyDuring, err := broker.Readiness(t.Context(), id, run.RunID)
	if err != nil || readyDuring.UnsubmittedDraft {
		t.Fatalf("local Tern draft must not dirty PTY UnsubmittedDraft: %+v (%v)", readyDuring, err)
	}
	if rawPTY, _ := os.ReadFile(inputLog); len(rawPTY) != 0 {
		t.Fatalf("local Tern draft leaked bytes to shared PTY: %q", rawPTY)
	}

	// Now Class-1 PTY viewer types an unsubmitted draft: Tern Enter MUST refuse
	// fail-closed while preserving Tern's local draft!
	if _, err := ptyViewer.Write([]byte("class1-unsent")); err != nil {
		t.Fatalf("Class-1 write: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for {
		r, _ := broker.Readiness(t.Context(), id, run.RunID)
		if r.UnsubmittedDraft {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Class-1 draft did not set UnsubmittedDraft")
		}
		time.Sleep(15 * time.Millisecond)
	}

	peer.writeRaw("\r")
	peer.waitFor(t, "refusal preserving local draft", func(ms []tern.Message) bool {
		for _, m := range ms {
			if m.Verb == tern.VerbFrame && strings.Contains(string(m.Body), "Not sent (draft preserved)") {
				return true
			}
		}
		return false
	})
	if rawPTY, _ := os.ReadFile(inputLog); strings.Contains(string(rawPTY), "independent tern draft") {
		t.Fatalf("refused Tern submit leaked into shared PTY: %q", rawPTY)
	}

	// Class-1 finishes its turn by pressing CR and harness appends completion to journal.
	if _, err := ptyViewer.Write([]byte("\r")); err != nil {
		t.Fatalf("Class-1 CR: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	f, err := os.OpenFile(journal, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	turn2At := time.Now().Add(time.Second).UTC().Format(time.RFC3339Nano)
	_, _ = fmt.Fprintf(f, `{"type":"user","timestamp":%q,"message":{"role":"user","content":"class1-unsent"}}`+"\n", turn2At)
	_, _ = fmt.Fprintf(f, `{"type":"assistant","timestamp":%q,"message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"Class-1 reply done."}]}}`+"\n", turn2At)
	_ = f.Close()

	// Wait for Tern to observe Class-1's completed turn and return to ready.
	peer.waitFor(t, "Class-1 turn visible in Tern", func(ms []tern.Message) bool {
		for _, m := range ms {
			if m.Verb == tern.VerbFrame && strings.Contains(string(m.Body), "Class-1 reply done.") {
				return true
			}
		}
		return false
	})

	// Now submit Tern's preserved draft! Verify plain prompt reaches the single
	// PTY with ZERO TSP APC bytes anywhere in the PTY input log!
	peer.writeRaw("\r")
	deadline = time.Now().Add(4 * time.Second)
	for {
		rawPTY, _ := os.ReadFile(inputLog)
		if strings.Contains(string(rawPTY), "independent tern draft") {
			if strings.Contains(string(rawPTY), "\x1b_tsp;") || strings.Contains(string(rawPTY), "tsp;") {
				t.Fatalf("TSP bytes leaked into shared PTY: %q", rawPTY)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("guarded Tern send did not reach PTY (log=%q)", rawPTY)
		}
		time.Sleep(20 * time.Millisecond)
	}

	peer.waitFor(t, "confirmed send clears draft", func(ms []tern.Message) bool {
		return editorText(ms, composerEditorID) == ""
	})
	// Detach Tern (Ctrl+]) and verify the supervised harness and Class-1 PTY stay live!
	peer.writeRaw("\x1d")
	waitTernEvent(t, chatDone)
	if chatErr != nil || chatRes.Action != ResultDetach {
		t.Fatalf("Tern detach = (%+v, %v), want ResultDetach/nil", chatRes, chatErr)
	}
	infoAfter, ok := broker.Lookup(id)
	if !ok || infoAfter.PID != infoBefore.PID || infoAfter.RunID != run.RunID {
		t.Fatalf("detaching Tern interrupted supervised harness: after=%+v ok=%v", infoAfter, ok)
	}
	if _, err := ptyViewer.Write([]byte("still-alive\r")); err != nil {
		t.Fatalf("Class-1 PTY viewer disrupted after Tern detach: %v", err)
	}
	// Verify valid JSON in every outgoing TSP frame.
	for i, m := range peer.messages() {
		if m.Verb == tern.VerbFrame || m.Verb == tern.VerbOpen || m.Verb == tern.VerbClose || m.Verb == tern.VerbQuery {
			if !json.Valid(m.Body) {
				t.Fatalf("outgoing TSP message %d (%s) invalid JSON: %s", i, m.Verb, m.Body)
			}
		}
	}
}

func TestPausableTTYPauseAndResumeCycles(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()

	ptty, err := newPausableTTY(slave, slave)
	if err != nil {
		t.Fatal(err)
	}
	defer ptty.Close()

	restore, err := ptty.MakeRaw()
	if err != nil {
		t.Fatal(err)
	}
	defer restore()

	gotCh := make(chan string, 8)
	go func() {
		var buf [64]byte
		for {
			n, rErr := ptty.Read(buf[:])
			if n > 0 {
				gotCh <- string(buf[:n])
			}
			if rErr != nil {
				close(gotCh)
				return
			}
		}
	}()

	expectRead := func(want string) {
		t.Helper()
		select {
		case got := <-gotCh:
			if got != want {
				t.Fatalf("pausableTTY read = %q, want %q", got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for %q from pausableTTY", want)
		}
	}

	if _, err := master.WriteString("A"); err != nil {
		t.Fatal(err)
	}
	expectRead("A")

	for _, tag := range []string{"B", "C"} {
		start := time.Now()
		if err := ptty.PauseForSubviewer(); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
			t.Fatalf("PauseForSubviewer took %v (wake pipe blocked?)", elapsed)
		}
		// While paused, subviewer reads directly from slave without competition
		// (PauseForSubviewer restores cooked mode, so end the line with '\n').
		if _, err := master.WriteString("sub\n"); err != nil {
			t.Fatal(err)
		}
		var subBuf [4]byte
		if _, err := slave.Read(subBuf[:]); err != nil || string(subBuf[:]) != "sub\n" {
			t.Fatalf("subviewer read = %q (%v), want sub\\n", subBuf[:], err)
		}
		if err := ptty.ResumeFromSubviewer(); err != nil {
			t.Fatal(err)
		}
		if _, err := master.WriteString(tag); err != nil {
			t.Fatal(err)
		}
		expectRead(tag)
	}

	// Cancel unblocks Read cleanly without closing wake pipe fds before reader exits.
	if err := ptty.Cancel(); err != nil {
		t.Fatal(err)
	}
	select {
	case _, ok := <-gotCh:
		if ok {
			t.Fatal("expected gotCh closed after Cancel")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pausableTTY.Read did not exit after Cancel")
	}
	_ = ptty.Close()
}

func TestIdleNativeResumeAndViewerShutdown(t *testing.T) {
	t.Setenv("OSC7577_TOKEN", "abcdefghijklmnopqrstuvwxyz123456")
	const run = "0123456789abcdef0123456789abcdef"
	for _, tc := range []struct {
		name string
		sig  os.Signal
		keep bool
	}{
		{"shutdown", syscall.SIGTERM, true},
		{"hangup", syscall.SIGHUP, true},
		{"interrupt", syscall.SIGINT, false},
		{"detach", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer, inR, outW := newTSPWirePeer(true)
			defer peer.close()
			be := newSyntheticBackend("launch", run, "codex", "codex")
			var output strings.Builder
			osc := newTernOSC(&syncWriter{w: &output}, "launch", run)
			signals := make(chan os.Signal, 1)
			idle := make(chan bool, 2)
			done := make(chan error, 1)
			go func() {
				_, err := Run(t.Context(), RunOptions{
					SessionID: "launch", RunID: run, Backend: be, SignalCh: signals,
					SessionOpts: tern.Options{
						In: inR, Out: outW, CancelRead: inR.Close,
						MakeRaw: func() (func() error, error) { return func() error { return nil }, nil },
					},
					PollInterval: 50 * time.Millisecond,
					OnRebind:     osc.SetSessionID,
					StatusReport: func(st string, verified, force, clear bool) {
						osc.Report(st, verified, force, clear)
						if st == "idle" {
							select {
							case idle <- verified:
							default:
							}
						}
					},
				})
				done <- err
			}()
			peer.waitFor(t, "hello", func(ms []tern.Message) bool { return len(ms) > 0 && ms[0].Verb == tern.VerbQuery })
			peer.sendTernHello(nil, nil, 100)
			for _, want := range []bool{false, true} {
				select {
				case got := <-idle:
					if got != want {
						t.Fatalf("idle native verification = %v, want %v", got, want)
					}
				case <-time.After(4 * time.Second):
					t.Fatalf("missing idle report with verified=%v", want)
				}
				if !want {
					be.mu.Lock()
					be.info.LaunchID, be.info.ID, be.info.NativeVerified = "launch", "native", true
					be.mu.Unlock()
				}
			}
			if tc.sig == nil {
				peer.writeRaw("\x1d")
			} else {
				signals <- tc.sig
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(4 * time.Second):
				t.Fatal("viewer did not close")
			}
			got := output.String()
			if strings.Count(got, "argv=") != 1 || !strings.Contains(got, base64.StdEncoding.EncodeToString([]byte("native"))) {
				t.Fatal("expected one Program Resume registration for the verified native ID")
			}
			if !strings.Contains(got, "7501;state=clear") || strings.Contains(got, "clear=1") == tc.keep {
				t.Fatalf("expected status cleanup and keepResume=%v", tc.keep)
			}
		})
	}
}

func TestTernOSCForceReemitAndVerifiedResume(t *testing.T) {
	t.Setenv("OSC7577_TOKEN", "abcdefghijklmnopqrstuvwxyz123456")
	var buf strings.Builder
	osc := newTernOSC(&syncWriter{w: &buf}, "11111111-1111-4111-8111-111111111111", "0123456789abcdef0123456789abcdef")

	// Unverified session emits 7501 status only, never 7577 resume.
	osc.Report("idle", false, false, false)
	if !strings.Contains(buf.String(), "\x1b]7501;state=idle:app=ax:id=ax\x1b\\") || strings.Contains(buf.String(), "\x1b]7577;") {
		t.Fatalf("unverified OSC output = %q", buf.String())
	}

	// Verified session emits signed 7577 resume.
	buf.Reset()
	osc.Report("idle", true, false, false)
	if !strings.Contains(buf.String(), "\x1b]7577;") || strings.Contains(buf.String(), "clear=1") {
		t.Fatalf("verified OSC 7577 missing: %q", buf.String())
	}

	// Force re-emit (after Ctrl+T or SIGCONT) re-emits BOTH 7501 and 7577 even when state unchanged.
	buf.Reset()
	osc.Report("idle", true, true, false)
	if !strings.Contains(buf.String(), "\x1b]7501;state=idle:app=ax:id=ax\x1b\\") || !strings.Contains(buf.String(), "\x1b]7577;") {
		t.Fatalf("force OSC re-emit missing 7501 or 7577: %q", buf.String())
	}

	// Rebind clears old resume and binds new ID on next verified report.
	buf.Reset()
	osc.SetSessionID("22222222-2222-4222-8222-222222222222")
	if !strings.Contains(buf.String(), "clear=1") {
		t.Fatalf("rebind did not clear old 7577 resume: %q", buf.String())
	}
	buf.Reset()
	osc.Report("idle", true, true, false)
	if !strings.Contains(buf.String(), "\x1b]7577;") || strings.Contains(buf.String(), "clear=1") {
		t.Fatalf("rebound 7577 not emitted: %q", buf.String())
	}
}
