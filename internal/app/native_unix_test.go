//go:build unix

package app

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/creack/pty"
	"golang.org/x/term"
)

func TestNewPiSessionFromStaleMuxPath(t *testing.T) {
	home := isolate(t)
	t.Setenv("MISE_DATA_DIR", "")
	t.Setenv("XDG_DATA_HOME", "")
	mise := filepath.Join(home, ".local", "share", "mise")
	shims := filepath.Join(mise, "shims")
	if err := os.MkdirAll(shims, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shims, "pi"), []byte("#!/bin/sh\nprintf '%s\\n' \"$AX_SESSION_ID\" \"$@\" > \"$HOME/pi.args\"\nprintf 'READY\\n'\nread -r line\n"), 0700); err != nil {
		t.Fatal(err)
	}
	// A hotkey starts AX with the mux server's PATH from before the upgrade.
	stale := filepath.Join(mise, "installs", "npm-pi", "removed", "node_modules", ".bin")
	t.Setenv("PATH", stale+":/bin:/usr/bin")
	m := &recordingWindowMux{}
	a := App{mux: m, find: scriptedFinder{chooseItem: "pi", dir: home}, dirs: staticDirs{home}}
	if err := a.newLocalSession("", false, nil, sessionDestination{}); err != nil {
		t.Fatal(err)
	}
	if len(m.opens) != 1 || m.opens[0].sessionID == "" {
		t.Fatalf("expected one Pi launch, got %+v", m.opens)
	}
	launch := m.opens[0]
	if !broker.Available() {
		t.Skip("managed PTY unavailable")
	}
	info := runManagedViewer(t, launch.cmd, launch.dir, launch.sessionID)
	defer broker.Stop(t.Context(), info.ID, info.RunID)
	data, err := os.ReadFile(filepath.Join(home, "pi.args"))
	want := launch.sessionID + "\n--session-id\n" + launch.sessionID + "\n--extension\n" + axdir.StatePath("pi-tui", "route.ts") + "\n"
	if err != nil || string(data) != want {
		t.Fatalf("Pi launch: %v: %s", err, data)
	}
}

func TestMuxLaunchPathOnlyFallsBackForStaleMiseInstalls(t *testing.T) {
	mise := filepath.Join(t.TempDir(), "custom mise")
	t.Setenv("MISE_DATA_DIR", mise)
	current := filepath.Join(mise, "installs", "tool", "current", "bin")
	stale := filepath.Join(mise, "installs", "tool", "removed", "bin") + ":/usr/bin"
	shims := filepath.Join(mise, "shims")
	if got := harness.MuxLaunchPath(stale); got != stale {
		t.Fatalf("added missing shims directory: %q", got)
	}
	for _, dir := range []string{current, shims} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{"", "/usr/bin", current, shims + ":" + stale} {
		if got := harness.MuxLaunchPath(path); got != path {
			t.Errorf("unexpected change from %q to %q", path, got)
		}
	}
	if got := harness.MuxLaunchPath(stale); got != stale+":"+shims {
		t.Errorf("expected shims after existing PATH entries, got %q", got)
	}
}

func TestRemoteNewFailureWaitsInItsOwnTerminal(t *testing.T) {
	const failure = `sh -c 'echo "fixture: model unavailable" >&2; exit 5'`
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", holdRemoteLaunchFailure(failure))
	tty, err := pty.Start(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	reader := bufio.NewReader(tty)
	var screen strings.Builder
	for !strings.Contains(screen.String(), "Press Enter to dismiss.") {
		b, err := reader.ReadByte()
		if err != nil {
			t.Fatalf("missing prompt: %q, %v", screen.String(), err)
		}
		screen.WriteByte(b)
	}
	if !strings.Contains(screen.String(), "fixture: model unavailable") || !strings.Contains(screen.String(), "status 5") {
		t.Fatal(screen.String())
	}
	go io.Copy(io.Discard, reader) // drain the remaining PTY output while the shell exits
	if _, err := tty.WriteString("\r"); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil || cmd.ProcessState.ExitCode() != 5 {
		t.Fatalf("lost remote exit status: %v", err)
	}
	for _, tc := range []struct {
		command string
		code    int
	}{{"true", 0}, {failure, 5}} {
		cmd := shell.Command(holdRemoteLaunchFailure(tc.command))
		out, _ := cmd.CombinedOutput()
		if cmd.ProcessState.ExitCode() != tc.code || strings.Contains(string(out), "Press Enter") || (tc.code == 0 && len(out) != 0) {
			t.Fatalf("redirected command: %q, %v", out, cmd.ProcessState)
		}
	}
}

func TestNativeLauncherProcess(t *testing.T) {
	if os.Getenv("AX_NATIVE_FIXTURE") != "1" {
		return
	}
	h := config.Harness{Name: "fixture", ResumeArgv: []string{os.Args[0], "-test.run=^TestNativeHarnessProcess$", "--", "{id}", "{transcript}"}}
	s := session.Session{Details: session.Details{ID: "native-fixture", Dir: os.Getenv("AX_NATIVE_DIR")}, File: "literal ' $(not-a-command) 界"}
	if os.Getenv("AX_MANAGED_FIXTURE") == "1" {
		if err := execSession(h, s, nil); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(99)
	}
	// Exercise the direct handoff independently of managed PTY support.
	plan, err := resumePlan(h, s, nil)
	if err == nil {
		err = execNative(s.ID, plan)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(99)
}

func TestNativeHarnessProcess(t *testing.T) {
	if os.Getenv("AX_NATIVE_FIXTURE") != "1" {
		return
	}
	cols, rows, err := term.GetSize(int(os.Stdin.Fd()))
	if err != nil {
		panic(err)
	}
	cwd, _ := os.Getwd()
	old, err := term.MakeRaw(int(os.Stdin.Fd()))
	if err != nil {
		panic(err)
	}
	data, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "session_id": os.Getenv("AX_SESSION_ID"), "cwd": cwd, "cols": cols, "rows": rows, "args": os.Args[3:]})
	fmt.Printf("READY %s\n", data)
	b := make([]byte, 1024)
	for {
		n, err := os.Stdin.Read(b)
		if err != nil {
			panic(err)
		}
		if n == 1 && b[0] == 3 {
			term.Restore(int(os.Stdin.Fd()), old)
			os.Exit(17)
		}
		if n == 1 && b[0] == 'r' {
			cols, rows, _ = term.GetSize(int(os.Stdin.Fd()))
			fmt.Printf("SIZE %d %d\n", cols, rows)
			continue
		}
		fmt.Printf("INPUT %s\n", hex.EncodeToString(b[:n]))
	}
}

func TestNativeTerminalOwnershipAndDuplicateGuard(t *testing.T) {
	if os.Getenv("AX_NATIVE_FIXTURE") == "1" {
		return
	}
	for _, quotedShell := range []bool{false, true} {
		t.Run(fmt.Sprintf("quoted_shell=%t", quotedShell), func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("XDG_STATE_HOME", root)
			configPath := filepath.Join(root, "config.toml")
			shellSetting := ""
			if quotedShell {
				path := filepath.Join(root, "shell with spaces")
				if err := os.Symlink("/bin/sh", path); err != nil {
					t.Fatal(err)
				}
				shellSetting = shell.QuotePosix(path) + " -c"
			}
			if err := os.WriteFile(configPath, []byte(fmt.Sprintf("offline=true\nauto_stores=false\nshell=%q\n", shellSetting)), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("AX_CONFIG", configPath)
			t.Setenv("AX_NATIVE_FIXTURE", "1")
			t.Setenv("AX_NATIVE_DIR", root)
			t.Setenv("AX_SESSION_ID", "stale-parent")
			cmd := exec.Command(os.Args[0], "-test.run=^TestNativeLauncherProcess$")
			tty, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 37, Cols: 111})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				tty.Close()
				if cmd.ProcessState == nil {
					cmd.Process.Kill()
					cmd.Wait()
				}
			})
			lines := make(chan string, 32)
			go func() {
				defer close(lines)
				scan := bufio.NewScanner(tty)
				for scan.Scan() {
					lines <- scan.Text()
				}
			}()
			next := func(prefix string) string {
				t.Helper()
				select {
				case line, ok := <-lines:
					if !ok || !strings.HasPrefix(line, prefix) {
						t.Fatalf("want %s, got %q", prefix, line)
					}
					return strings.TrimPrefix(line, prefix)
				case <-time.After(5 * time.Second):
					t.Fatalf("timed out waiting for %s", prefix)
				}
				return ""
			}
			var ready struct {
				PID       int      `json:"pid"`
				SessionID string   `json:"session_id"`
				Cwd       string   `json:"cwd"`
				Cols      int      `json:"cols"`
				Rows      int      `json:"rows"`
				Args      []string `json:"args"`
			}
			if err := json.Unmarshal([]byte(next("READY ")), &ready); err != nil {
				t.Fatal(err)
			}
			canonical, _ := filepath.EvalSymlinks(root)
			if ready.SessionID != "native-fixture" || ready.PID != cmd.Process.Pid || ready.Cwd != canonical || ready.Cols != 111 || ready.Rows != 37 {
				t.Fatalf("handoff changed process/terminal: %+v, launch pid %d", ready, cmd.Process.Pid)
			}
			if len(ready.Args) != 2 || ready.Args[0] != "native-fixture" || ready.Args[1] != "literal ' $(not-a-command) 界" {
				t.Fatalf("argv changed: %q", ready.Args)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			probe := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestNativeOpenedWriterProcess$")
			out, probeErr := probe.CombinedOutput()
			cancel()
			if probeErr != nil {
				t.Fatalf("native exec retained the timestamp lock: %v: %s", probeErr, out)
			}
			e, ok := live.Snapshot()["native-fixture"]
			if !ok || !live.Running(e) {
				t.Fatalf("native process not tracked: %+v", e)
			}
			old := time.Now().Add(-24 * time.Hour)
			if err := os.Chtimes(filepath.Join(axdir.StatePath("live"), "native-fixture"), old, old); err != nil {
				t.Fatal(err)
			}
			if !live.Running(live.Snapshot()["native-fixture"]) {
				t.Fatal("native identity incorrectly requires heartbeat")
			}
			second := exec.Command(os.Args[0], "-test.run=^TestNativeLauncherProcess$")
			if out, err := second.CombinedOutput(); err == nil || !strings.Contains(string(out), "already running") {
				t.Fatalf("duplicate launch result: %v: %s", err, out)
			}
			payload := []byte("\x1b[A\x1b[200~héllo 界\nsecond line\x1b[201~\x01d\x01a")
			if _, err := tty.Write(payload); err != nil {
				t.Fatal(err)
			}
			var input []byte
			for len(input) < len(payload) {
				part, err := hex.DecodeString(next("INPUT "))
				if err != nil {
					t.Fatal(err)
				}
				input = append(input, part...)
			}
			if string(input) != string(payload) {
				t.Fatalf("terminal bytes changed: %q", input)
			}
			if err := pty.Setsize(tty, &pty.Winsize{Rows: 42, Cols: 132}); err != nil {
				t.Fatal(err)
			}
			tty.Write([]byte("r"))
			if got := next("SIZE "); got != "132 42" {
				t.Fatalf("resize = %q", got)
			}
			tty.Write([]byte{3})
			if err := cmd.Wait(); err == nil || cmd.ProcessState.ExitCode() != 17 {
				t.Fatalf("exit status = %v / %v", err, cmd.ProcessState)
			}
			if live.Running(e) {
				t.Fatal("exited native harness still reported running")
			}
			if state.ComputeAll([]session.Session{{Details: session.Details{ID: "native-fixture"}}}, nil)["native-fixture"].State == state.Crash {
				t.Fatal("native exit reported as a crash")
			}
			if meta.OpenedAt("native-fixture").IsZero() {
				t.Fatal("native resume did not record last opened")
			}
			io.Copy(io.Discard, tty)
		})
	}
}

func TestStandalonePickerHandsTerminalToHarness(t *testing.T) {
	candidate := os.Getenv("AX_TEST_BINARY")
	if candidate == "" {
		t.Skip("requires AX_TEST_BINARY")
	}
	root := t.TempDir()
	id := "11111111-2222-4333-8444-555555555555"
	transcript := filepath.Join(root, id+".jsonl")
	cfg := filepath.Join(root, "config.toml")
	configText := fmt.Sprintf("offline=true\nauto_stores=false\n[[harness]]\nname='claude'\nglob=[%q]\nresume_argv=[%q,'-test.run=^TestNativeHarnessProcess$','--','{id}','{transcript}']\n[[harness]]\nname='codex'\nglob=[]\n[[harness]]\nname='pi'\nglob=[]\n[[harness]]\nname='opencode'\ndb=[]\n", transcript, os.Args[0])
	record := fmt.Sprintf(`{"type":"user","timestamp":"2026-12-08T00:00:00Z","cwd":%q,"message":{"content":"standalone session"}}`+"\n", root)
	for path, data := range map[string]string{cfg: configText, transcript: record} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(candidate, "pick")
	cmd.Env = shell.MergeEnv(os.Environ(), []string{"TMUX=", "TMUX_PANE=", "ZELLIJ=", "PATH=" + t.TempDir(), "HOME=" + root, "XDG_STATE_HOME=" + filepath.Join(root, "state"), "AX_CONFIG=" + cfg, "AX_NATIVE_FIXTURE=1", "TERM=xterm-256color"})
	tty, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 40, Cols: 120})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		tty.Close()
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	})
	output, err := os.CreateTemp(root, "terminal")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { output.Close() })
	go io.Copy(output, tty)
	waitOutput := func(want string) string {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			data, err := os.ReadFile(output.Name())
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(data), want) {
				return string(data)
			}
			if time.Now().After(deadline) {
				t.Fatalf("standalone picker did not reach %q: %s", want, data)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitOutput("standalone session")
	if _, err := tty.Write([]byte("j\r")); err != nil {
		t.Fatal(err)
	}
	frame := waitOutput("}\n")
	start := strings.LastIndex(frame, "READY ")
	if start < 0 {
		t.Fatalf("missing native readiness: %s", frame)
	}
	var ready struct {
		PID       int      `json:"pid"`
		SessionID string   `json:"session_id"`
		Cwd       string   `json:"cwd"`
		Cols      int      `json:"cols"`
		Rows      int      `json:"rows"`
		Args      []string `json:"args"`
	}
	if err := json.NewDecoder(strings.NewReader(frame[start+len("READY "):])).Decode(&ready); err != nil {
		t.Fatal(err)
	}
	canonical, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	if (ready.PID == cmd.Process.Pid) == broker.Available() || ready.SessionID != id || ready.Cwd != canonical || ready.Cols != 120 || ready.Rows != 40 || len(ready.Args) != 2 || ready.Args[0] != id || ready.Args[1] != transcript {
		t.Fatalf("picker failed native handoff: %+v, picker PID %d", ready, cmd.Process.Pid)
	}
	if _, err := tty.Write([]byte{1, 'a'}); err != nil {
		t.Fatal(err)
	}
	waitOutput("INPUT 0161")
	if _, err := tty.Write([]byte{3}); err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()
	if broker.Available() {
		if err != nil {
			t.Fatalf("viewer exit: %v", err)
		}
	} else if err == nil || cmd.ProcessState.ExitCode() != 17 {
		t.Fatalf("native exit status was not preserved: %v / %v", err, cmd.ProcessState)
	}
}

func TestClaudeResumeLeavesTranscriptAndSidecarsInPlace(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	t.Setenv("AX_CONFIG", filepath.Join(root, "absent.toml"))
	dir := filepath.Join(root, "new-project")
	transcript := filepath.Join(root, ".claude", "projects", "old-project", "chat's $(false).jsonl")
	sidecar := strings.TrimSuffix(transcript, ".jsonl") + "/subagents/agent.jsonl"
	for _, path := range []string{transcript, sidecar} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("synthetic history\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	h := harnessByName(config.Default().Harnesses)["claude"]
	h.ResumeArgv[0] = os.Args[0]
	old := execNativeFn
	t.Cleanup(func() { execNativeFn = old })
	called := false
	execNativeFn = func(id string, plan nativeCommand) error {
		called = true
		argv := plannedArgv(t, plan, true)
		if len(argv) != 3 || argv[1] != "--resume" || argv[2] != transcript {
			t.Fatalf("resume argv = %q", argv)
		}
		for _, path := range []string{transcript, sidecar} {
			if data, err := os.ReadFile(path); err != nil || string(data) != "synthetic history\n" {
				t.Fatalf("resume modified history at %s: %q / %v", path, data, err)
			}
		}
		entries, err := os.ReadDir(filepath.Dir(filepath.Dir(transcript)))
		if err != nil || len(entries) != 1 || entries[0].Name() != "old-project" {
			t.Fatalf("resume created a replacement project store: %v / %v", entries, err)
		}
		return nil
	}
	if err := execSession(h, session.Session{Details: session.Details{ID: "chat", Dir: dir}, File: transcript}, nil); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("native handoff did not execute")
	}
}

func TestFailedNativeExecPreservesLastOpened(t *testing.T) {
	for _, previous := range []time.Time{{}, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)} {
		t.Run(previous.String(), func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("XDG_STATE_HOME", root)
			writeAppCfg(t, "offline=true\nauto_stores=false\n")
			path := filepath.Join(root, "invalid-executable")
			if err := os.WriteFile(path, []byte("invalid executable format\n"), 0700); err != nil {
				t.Fatal(err)
			}
			if !previous.IsZero() {
				if err := meta.SaveOpened("failed-exec", previous); err != nil {
					t.Fatal(err)
				}
			}
			if err := execNative("failed-exec", nativeCommand{Argv: []string{path}}); err == nil {
				t.Fatal("invalid executable launched")
			}
			if _, ok := live.Snapshot()["failed-exec"]; ok {
				t.Fatal("failed exec left a live record")
			}
			if got := meta.OpenedAt("failed-exec"); !got.Equal(previous) {
				t.Fatalf("failed exec changed last opened from %v to %v", previous, got)
			}
		})
	}
}

func TestNativeOpenedWriterProcess(t *testing.T) {
	if os.Getenv("AX_NATIVE_FIXTURE") != "1" {
		return
	}
	if err := meta.SaveOpened("native-fixture", time.Now()); err != nil {
		t.Fatal(err)
	}
}
