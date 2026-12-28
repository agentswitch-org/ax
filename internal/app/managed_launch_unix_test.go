//go:build unix

package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/agentswitch-org/ax/internal/testcmd"
	"github.com/creack/pty"
	"github.com/google/uuid"
)

// The supervisor and child re-exec the current binary, here app.test.
func init() {
	if len(os.Args) < 2 {
		return
	}
	var err error
	switch os.Args[1] {
	case "__ax_supervise":
		err = testcmd.RunOwned(broker.Serve)
	case "__ax_run":
		err = harness.RunManaged(context.Background(), os.Args[2:], ManagedViewer{})
	case "__ax_child":
		err = ExecManagedChild(os.Args[2:])
	case "__ax_omp_launch":
		err = ExecOMPLaunch(config.Default(), os.Args[2:])
	case "__ax_pi_launch":
		err = ExecPiLaunch(os.Args[2:])
	default:
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func runManagedViewer(t *testing.T, command, dir, id string) broker.Info {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
	cmd.Dir = dir
	if strings.Contains(command, "__ax_run") {
		// A long-running Rex server can predate the harness installation.
		cmd.Env = shell.MergeEnv(os.Environ(), []string{"PATH=/usr/bin:/bin", "TERM_PROGRAM=rex", "REX_BLOCK=stale", "TMUX=stale", "TERN_PANE_SOCKET=stale", "ZELLIJ_SESSION_NAME=stale", "HC_TERMINAL_ID=stale", "HERDR_PANE_ID=stale", "OSC7577_TOKEN=dummy-token-replace-me"})
	} else {
		cmd.Env = shell.MergeEnv(os.Environ(), nil, "TERM_PROGRAM", "TMUX", "REX_BLOCK", "TERN_PANE_SOCKET", "ZELLIJ", "HC_TERMINAL_ID", "HERDR_PANE_ID")
	}
	tty, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 37, Cols: 111})
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	defer func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	}()
	var out bytes.Buffer
	buf := make([]byte, 4096)
	for !bytes.Contains(out.Bytes(), []byte("READY")) {
		n, err := tty.Read(buf)
		out.Write(buf[:n])
		if err != nil {
			t.Fatalf("no harness readiness: %v: %q", err, out.String())
		}
	}
	if id == "" {
		runs := broker.List()
		if len(runs) != 1 {
			t.Fatalf("expected one new supervised Session, got %+v", runs)
		}
		id = runs[0].ID
	}
	info, ok := broker.Lookup(id)
	if !ok || info.PID == cmd.Process.Pid || !slices.Contains(info.Clients, cmd.Process.Pid) {
		t.Fatalf("viewer PID %d is not distinct from verified owner: %+v", cmd.Process.Pid, info)
	}
	if _, err := tty.Write([]byte{0x1d}); err != nil {
		t.Fatal(err)
	}
	// Darwin waits for the terminal reset sequence to drain on exit.
	io.Copy(io.Discard, tty)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("detach: %v", err)
	}
	return info
}

func TestManagedStandaloneNativeResume(t *testing.T) {
	if !broker.Available() {
		t.Skip("managed PTY unavailable")
	}
	home := isolate(t)
	t.Setenv("AX_NATIVE_DIR", home)
	t.Setenv("AX_NATIVE_FIXTURE", "1")
	t.Setenv("AX_MANAGED_FIXTURE", "1")
	command := nativeExecCommand([]string{os.Args[0], "-test.run=^TestNativeLauncherProcess$"})
	info := runManagedViewer(t, command, home, "native-fixture")
	defer broker.Stop(t.Context(), info.ID, info.RunID)
	if current, ok := broker.Lookup(info.ID); !ok || current.RunID != info.RunID || len(current.Clients) != 0 {
		t.Fatalf("terminal detach did not leave exactly the same headless run: %+v", current)
	}
}

func TestManagedLaunchReattachAndSwitchedOwner(t *testing.T) {
	if !broker.Available() {
		t.Skip("managed PTY unavailable")
	}
	for _, name := range []string{"pi", "omp"} {
		t.Run(name, func(t *testing.T) {
			home := isolate(t)
			bin := filepath.Join(home, "bin with spaces")
			if err := os.Mkdir(bin, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(config.Path(), []byte("auto_stores=false\nshell='sh -c'\n"), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+":/bin:/usr/bin")
			t.Setenv("PI_TUI_NATIVE", "1")
			const script = `#!/bin/sh
set -eu
test -z "${REX_BLOCK-}${TMUX-}${TERM_PROGRAM-}${TERN_PANE_SOCKET-}${ZELLIJ_SESSION_NAME-}${HERDR_PANE_ID-}${HC_TERMINAL_ID-}"
test -z "${OSC7577_TOKEN+present}"
case "${0##*/}" in
  omp) test "$PI_TUI_NATIVE" = 0 ;;
  pi) test "$PI_TUI_NATIVE" = 1 ;;
esac
test "$1" = --session-id && test "$2" = "$AX_SESSION_ID"
test "$3" = --extension && test -f "$4"
test "$5" = 'literal $(false)' && test -z "$6"
test "$PATH" = "$HOME/bin with spaces:/bin:/usr/bin"
printf '%s\n' "$$" >> "$HOME/launches"
printf 'READY\n'
read -r line
`
			if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			id := uuid.NewString()
			h, _ := harness.LookupConfig(config.Default().Harnesses, name)
			p, err := harness.ManagedPlan(h, "", nativeCommand{Argv: []string{name, "--session-id", id, "literal $(false)", ""}})
			if err != nil {
				t.Fatal(err)
			}
			cmd := harness.RenderShellCommand(p, id)
			first := runManagedViewer(t, cmd, home, id)
			defer func() {
				for _, info := range broker.List() {
					if info.LaunchID == id {
						broker.Stop(t.Context(), info.ID, info.RunID)
					}
				}
			}()
			if second := runManagedViewer(t, cmd, home, id); second.RunID != first.RunID || second.PID != first.PID {
				t.Fatalf("replayed launch replaced owner: %+v -> %+v", first, second)
			}
			active := uuid.NewString()
			route := axdir.StatePath(name+"-tui", fmt.Sprint(first.PID))
			if err := os.WriteFile(route, []byte(id+"\t"+active), 0600); err != nil {
				t.Fatal(err)
			}
			if info, ok := broker.Lookup(active); !ok || info.PID != first.PID {
				t.Fatalf("child birth record did not verify switched Session: %+v", info)
			}
			// A distinct explicit resume can claim A. The old launch command
			// must neither create A again nor attach to this other generation.
			fresh, err := harness.StartDetached(t.Context(), h, id, home, nativeCommand{Argv: []string{"/bin/sh", "-c", "read -r line"}})
			if err != nil || fresh.RunID == first.RunID {
				t.Fatalf("clean resume of original Session: %+v, %v", fresh, err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			stale := exec.CommandContext(ctx, "/bin/sh", "-c", cmd)
			stale.Dir = home
			tty, err := pty.Start(stale)
			if err != nil {
				t.Fatal(err)
			}
			defer tty.Close()
			out, _ := io.ReadAll(tty)
			if err := stale.Wait(); err == nil || ctx.Err() != nil || !bytes.Contains(out, []byte("changed since launch")) {
				t.Fatalf("stale restart: %v, %s", err, out)
			}
			data, err := os.ReadFile(filepath.Join(home, "launches"))
			if err != nil || string(data) != fmt.Sprintln(first.PID) {
				t.Fatalf("unexpected harness starts: %q, %v", data, err)
			}
		})
	}
}

func TestOMPResumeUsesSavedStoreAndExecutable(t *testing.T) {
	if !broker.Available() {
		t.Skip("managed PTY unavailable")
	}
	home := isolate(t)
	t.Setenv("PATH", "/usr/bin:/bin")
	t.Setenv("OMP_PROFILE", "other")
	t.Setenv("PI_PROFILE", "wrong")
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(home, "wrong"))
	dir, store := filepath.Join(home, "work dir"), filepath.Join(home, "saved store")
	bin := filepath.Join(dir, "custom", "omp")
	file := filepath.Join(store, "sessions", "-project", "saved.jsonl")
	for _, path := range []string{bin, file} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
	}
	id := uuid.NewString()
	if err := os.WriteFile(file, []byte(fmt.Sprintf(`{"type":"session","id":%q}`, id)), 0600); err != nil {
		t.Fatal(err)
	}
	const script = `#!/bin/sh
set -eu
# A fresh shell can report /private/var for a /var working directory.
test . -ef "$HOME/work dir"
test "$PI_CODING_AGENT_DIR" = "$HOME/saved store"
test -z "${OMP_PROFILE-}${PI_PROFILE-}"
printf '%s\n' "$1" >> "$HOME/actions"
case "$1" in
session) echo '{"held":[],"unknown":[]}' ;;
--resume) test "$2" = "$HOME/saved store/sessions/-project/saved.jsonl"; echo READY; read -r line ;;
*) exit 1 ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	cfg := fmt.Sprintf("offline=true\nmux='none'\n[[harness]]\nname='omp'\nglob=[%q]\nresume_argv=['./custom/omp','--resume','{transcript}']\n", filepath.Join(store, "sessions", "*", "*.jsonl"))
	if err := os.WriteFile(config.Path(), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	h, _ := harness.LookupConfig(c.Harnesses, "omp")
	s := session.Session{Details: session.Details{ID: id, Harness: "omp", Dir: dir}, File: file}
	if err := localAttachPreflight(h, s, resumeCmd(h, s, nil)); err != nil {
		t.Fatal(err)
	}
	plan, err := resumePlan(h, s, nil)
	if err != nil {
		t.Fatal(err)
	}
	plan, err = harness.ManagedPlan(h, id, plan)
	if err != nil {
		t.Fatal(err)
	}
	info := runManagedViewer(t, harness.RenderShellCommand(plan, id), dir, id)
	defer broker.Stop(t.Context(), id, info.RunID)
	if got, err := os.ReadFile(filepath.Join(home, "actions")); err != nil || string(got) != "session\nsession\n--resume\n" {
		t.Fatalf("expected both lease checks and one resume: %q, %v", got, err)
	}
}

func TestRestoredOMPLaunchUsesSupervisor(t *testing.T) {
	if !broker.Available() {
		t.Skip("managed PTY unavailable")
	}
	home := isolate(t)
	t.Setenv("PATH", home+":/bin:/usr/bin")
	id := uuid.NewString()
	t.Setenv("AX_SESSION_ID", id)
	const script = `#!/bin/sh
set -eu
test "$1" = --session-id && test "$2" = "$AX_SESSION_ID"
test "$3" = --extension && test -f "$4" && test "$5" = list
printf 'READY\n'
read -r line
`
	if err := os.WriteFile(filepath.Join(home, "omp"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	cmd := nativeExecCommand([]string{os.Args[0], "__ax_omp_launch", id, "list"})
	info := runManagedViewer(t, cmd, home, id)
	defer broker.Stop(t.Context(), id, info.RunID)
	if current, ok := broker.Lookup(id); !ok || current.RunID != info.RunID || len(current.Clients) != 0 {
		t.Fatalf("restored OMP did not survive viewer detach: %+v", current)
	}
}

func TestManagedDetachedLegacyShell(t *testing.T) {
	if !broker.Available() {
		t.Skip("managed PTY unavailable")
	}
	home := isolate(t)
	t.Setenv("PATH", "/bin:/usr/bin")
	t.Setenv("REX_BLOCK", "stale")
	h := config.Harness{Name: "custom", Format: "adapter:custom"}
	plan := nativeCommand{ShellCmd: `printf '%s\n' "$AX_SESSION_ID:$CUSTOM:${REX_BLOCK-unset}"; read -r line`, Env: []string{"CUSTOM=one two"}}
	info, err := harness.StartDetached(t.Context(), h, "saved", home, plan)
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Stop(t.Context(), info.ID, info.RunID)
	if info.ID != "saved" || len(info.Clients) != 0 {
		t.Fatalf("bad detached identity: %+v", info)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, err := broker.Open(ctx, info.ID, info.RunID, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	var screen strings.Builder
	buf := make([]byte, 2048)
	for !strings.Contains(screen.String(), "saved:one two:unset") {
		n, err := client.Read(buf)
		screen.Write(buf[:n])
		if err != nil {
			t.Fatalf("legacy command did not inherit prepared environment: %v: %q", err, screen.String())
		}
	}
}

func TestStartManagedResumeGuardsAndArgs(t *testing.T) {
	home := isolate(t)
	h := config.Harness{
		Name:       "claude",
		Format:     "claude",
		Args:       "--configured-arg",
		ResumeArgv: []string{"/bin/sh", "-c", `printf 'ARGS=%s READY\n' "$*"; exec /bin/cat`, "fixture"},
	}
	cfg := config.Config{Harnesses: []config.Harness{h}}
	row := session.Session{Details: session.Details{ID: "11111111-1111-4111-8111-111111111111", Harness: "claude", Dir: home}}
	batch := &service.OpenBatch{Config: cfg, Mux: &recordingWindowMux{}, Sessions: []session.Session{row}, Focus: true}

	// 1. Observed-only session must be rejected without starting a supervisor.
	obs := row
	obs.ObservedOnly = true
	if _, err := startManagedResume(t.Context(), batch, h, obs, nil); !errors.Is(err, service.ErrObservedOnly) {
		t.Fatalf("observed-only resume err=%v, want ErrObservedOnly", err)
	}
	if len(broker.List()) != 0 {
		t.Fatalf("observed-only started supervisor: %+v", broker.List())
	}

	// 2. Non-interactive command returns mux.ErrResumeNotManaged without starting a supervisor.
	nonInt := config.Harness{Name: "claude", Format: "claude", ResumeArgv: []string{"claude", "--print", "hi"}}
	if _, err := startManagedResume(t.Context(), batch, nonInt, row, nil); !errors.Is(err, mux.ErrResumeNotManaged) {
		t.Fatalf("non-interactive err=%v, want ErrResumeNotManaged", err)
	}
	if len(broker.List()) != 0 {
		t.Fatalf("non-interactive started supervisor: %+v", broker.List())
	}

	readUntil := func(info broker.Info, want string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		client, err := broker.Open(ctx, info.ID, info.RunID, 80, 24)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		var out strings.Builder
		buf := make([]byte, 2048)
		for !strings.Contains(out.String(), want) {
			n, err := client.Read(buf)
			out.Write(buf[:n])
			if err != nil {
				t.Fatalf("waiting for %q: %v (%q)", want, err, out.String())
			}
		}
		return out.String()
	}

	// 3. Enter (override = "") strips configured h.Args and starts one supervised run.
	empty := ""
	cleanInfo, err := startManagedResume(t.Context(), batch, h, row, &empty)
	if err != nil {
		t.Fatalf("Enter clean startManagedResume: %v", err)
	}
	cleanOut := readUntil(cleanInfo, "READY")
	if !strings.Contains(cleanOut, "ARGS= READY") || strings.Contains(cleanOut, "--configured-arg") {
		t.Fatalf("Enter did not strip configured args: %q", cleanOut)
	}

	// 4. Starting again while already managed fails closed without spawning a second harness.
	if _, err := startManagedResume(t.Context(), batch, h, row, &empty); err == nil {
		t.Fatal("duplicate startManagedResume succeeded while already managed")
	}
	if len(broker.List()) != 1 {
		t.Fatalf("expected single supervisor, got %+v", broker.List())
	}
	if err := broker.Stop(t.Context(), cleanInfo.ID, cleanInfo.RunID); err != nil {
		t.Fatal(err)
	}

	// 5. E (override = nil) applies configured h.Args.
	argsInfo, err := startManagedResume(t.Context(), batch, h, row, nil)
	if err != nil {
		t.Fatalf("E args startManagedResume: %v", err)
	}
	defer broker.Stop(t.Context(), argsInfo.ID, argsInfo.RunID)
	argsOut := readUntil(argsInfo, "READY")
	if !strings.Contains(argsOut, "ARGS=--configured-arg READY") {
		t.Fatalf("E did not apply configured args: %q", argsOut)
	}
}
