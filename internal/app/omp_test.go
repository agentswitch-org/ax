package app

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/google/uuid"
)

func TestOMPNewAndNativeLaunch(t *testing.T) {
	home := isolate(t)
	old := execNativeFn
	t.Cleanup(func() { execNativeFn = old })
	var id string
	var plan nativeCommand
	execNativeFn = func(key string, p nativeCommand) error { id, plan = key, p; return nil }
	a := App{find: scriptedFinder{chooseItem: "omp", dir: home}, dirs: staticDirs{home}}
	args := []string{"--model", "local/example", "two words"}
	check := func() {
		t.Helper()
		if uuid.Validate(id) != nil || !slices.Equal(plan.Argv, append([]string{"omp", "--session-id", id}, args...)) {
			t.Fatalf("launch %s: %+v", id, plan)
		}
	}
	a.LaunchNative("omp", args)
	check()
	original := id
	if err := a.newLocalSession("", false, args, sessionDestination{}); err != nil {
		t.Fatal(err)
	}
	check()
	if id == original || plan.Dir != home {
		t.Fatalf("new Session %s in %q", id, plan.Dir)
	}
	placed := id
	t.Setenv("AX_SESSION_ID", placed)
	if err := ExecOMPLaunch(config.Default(), append([]string{placed}, args...)); err != nil {
		t.Fatal(err)
	}
	check()
	if id != placed {
		t.Fatal("child replaced the placed Session ID")
	}
	if err := ExecOMPLaunch(config.Default(), []string{original}); err == nil {
		t.Fatal("accepted a mismatched launch identity")
	}
	if err := prepareOMPRoute(&plan); err != nil {
		t.Fatal(err)
	}
	if plan.Argv[3] != "--extension" || !slices.Equal(plan.Argv[5:], args) {
		t.Fatalf("extension displaced user arguments: %q", plan.Argv)
	}
	info, err := os.Stat(plan.Argv[4])
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("missing extension file: %v, %v", info, err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		t.Fatalf("nonprivate extension: %v", info.Mode())
	}
}

func TestOMPReopenRequiresInstrumentedInteractiveParent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ax", "omp-tui", "route.ts")
	file := filepath.Join(t.TempDir(), "saved session.jsonl")
	for _, flag := range []string{"--restore", "--resume"} {
		args := []string{"omp", flag, file, "--extension", path}
		if !ompReopenArgs(args, path) {
			t.Fatalf("rejected %v", args)
		}
		for _, bad := range [][]string{
			args[:3],
			{"sh", flag, file, "--extension", path},
			{"omp", flag, "relative.jsonl", "--extension", path},
			{"omp", "--session-id", file, "--extension", path},
			{"omp", "--", flag, file, "--extension", path},
			{"omp", flag, file, "--extension", filepath.Join(t.TempDir(), "omp-tui", "route.ts")},
			append(args, "--print"),
			append(args, "--no-tools"),
			append(args, "--mode=rpc"),
			append(args, "-e", path),
		} {
			if ompReopenArgs(bad, path) {
				t.Fatalf("accepted unverified reopen: %q", bad)
			}
		}
	}
}

func TestOMPRouteRefresh(t *testing.T) {
	home := isolate(t)
	path := axdir.StatePath("omp-tui", "route.ts")
	if err := RefreshOMPRoute(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("refresh provisioned an extension before first launch")
	}
	axdir.State("omp-tui")
	if err := os.WriteFile(path, []byte("old extension"), 0600); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(home, "installed ax", "ax")
	if err := writeOMPRoute(path, exe); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil || before.Size() <= int64(len(ompRouteExtension)) {
		t.Fatalf("missing installed reopen configuration: %v, %v", before, err)
	}
	for _, binary := range []string{exe, ""} {
		if err := writeOMPRoute(path, binary); err != nil {
			t.Fatal(err)
		}
		if after, err := os.Stat(path); err != nil || !os.SameFile(before, after) {
			t.Fatalf("unchanged refresh or temporary launch displaced installed extension: %v", err)
		}
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString("throw new Error('not the AX extension')\n")
	if closeErr := f.Close(); err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	if err := writeOMPRoute(path, ""); err != nil {
		t.Fatal(err)
	}
	if after, err := os.Stat(path); err != nil || after.Size() != int64(len(ompRouteExtension)) {
		t.Fatalf("expected a clean extension after tampering: %v, %v", after, err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(path, 0644); err != nil {
			t.Fatal(err)
		}
		if err := installOMPRoute(path, false); err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("matching extension not made private: %v, %v", info, err)
		}
		other := filepath.Join(home, "other")
		if err := os.Rename(path, other); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(other, path); err != nil {
			t.Fatal(err)
		}
		if err := RefreshOMPRoute(); err == nil {
			t.Fatal("followed a symlink in place of the installed extension")
		}
	}
}

type ompKillMux struct{ killMux }

func (m *ompKillMux) Inventory() (mux.Inventory, error) {
	return mux.Inventory{Scope: "tmux:test", Complete: true, Panes: m.Panes()}, nil
}

func TestOMPRejectsFocusAndScreenOfReplacement(t *testing.T) {
	home := isolate(t)
	id := uuid.NewString()
	release, err := live.ClaimOMP(id)
	if err != nil {
		t.Fatal(err)
	}
	release()
	cfg := config.Default()
	m := &ompKillMux{}
	m.panes = []mux.Pane{{ID: "%2", Locator: "fixture:1.0", Cmd: "cat", Tag: id, Cwd: home}}
	a := App{mux: m}
	saved := session.Session{Details: session.Details{ID: id, Harness: "omp", Dir: home}}
	find, err := a.sessionWindows(cfg, []session.Session{saved})
	if err != nil {
		t.Fatal(err)
	}
	if got := find(saved, ""); got != "" {
		t.Fatalf("stale tag selected %q", got)
	}
	for _, state := range []string{os.Getenv("XDG_STATE_HOME"), t.TempDir()} {
		t.Setenv("XDG_STATE_HOME", state)
		if _, ok := a.readLivePaneFallback(cfg, id); ok {
			t.Fatal("read replacement screen as an unsaved omp Session")
		}
	}
}

func TestOMPKillRejectsReplacedPane(t *testing.T) {
	home := isolate(t)
	const id = "10000000-0000-4000-8000-000000000001"
	for _, saved := range []bool{false, true} {
		rows := []session.Session{}
		if saved {
			rows = append(rows, session.Session{Details: session.Details{ID: id, Harness: "omp", Dir: home}})
		}
		for _, binding := range []string{"", id} {
			m := &ompKillMux{}
			m.panes = []mux.Pane{{
				ID: "%1", Locator: "test:1.0", Cmd: "cat", Cwd: home, Tag: id, SessionID: binding,
				Location: mux.Location{SessionID: "$1", WindowID: "@1"},
			}}
			err := (App{}).killLocalWithMux(config.Default(), m, rows, id)
			if err == nil || len(m.closed) != 0 {
				t.Fatalf("saved=%t binding=%q: err=%v closed=%v", saved, binding, err, m.closed)
			}
		}
	}
}

type ompAttachMux struct {
	recordingWindowMux
	scope string
}

func (m *ompAttachMux) Inventory() (mux.Inventory, error) {
	return mux.Inventory{Scope: m.scope, Complete: true, Panes: m.Panes()}, nil
}

func TestAttachPreSaveOMPFocusesViaInventory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("omp route uses Unix process birth tokens")
	}
	home := isolate(t)
	for _, k := range []string{"SSH_TTY", "TMUX", "ZELLIJ", "HERDR_SOCKET", "HC_TERMINAL_ID", "TERN_PANE", "TERN_PANE_SOCKET", "TERM_PROGRAM"} {
		t.Setenv(k, "")
	}
	pid := os.Getpid()
	if live.ProcessStartedAt(pid).IsZero() {
		t.Skip("requires process birth tokens")
	}
	const (
		launchID = "10000000-0000-4000-8000-000000000041"
		activeID = "10000000-0000-4000-8000-000000000042"
	)
	ompDir := axdir.State("omp-tui")
	if err := live.StartOMP(launchID, pid); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ompDir, fmt.Sprint(pid)), []byte(launchID+"\t"+activeID), 0600); err != nil {
		t.Fatal(err)
	}
	loc := mux.Location{Instance: "tern:win1", SessionID: "1", WindowID: "2"}
	m := &ompAttachMux{
		scope: "tern:win1",
		recordingWindowMux: recordingWindowMux{
			panes: []mux.Pane{{
				ID:              "tern:win1-3",
				Locator:         "tern:win1-3",
				PID:             pid,
				Agent:           "omp",
				Cmd:             "omp",
				Cwd:             home,
				SessionID:       activeID,
				SessionVerified: true,
				Location:        loc,
			}},
		},
	}
	expectExit(t, -1)
	(App{mux: m}).Attach([]string{activeID})
	if !slices.Equal(m.focuses, []string{"tern:win1-3"}) {
		t.Fatalf("expected pre-save omp attach to focus Tern pane, focuses=%v", m.focuses)
	}

	// Stale launch UUID after /new must not focus the pane.
	expectExit(t, 1)
	(App{mux: m}).Attach([]string{launchID})
	if len(m.focuses) != 1 {
		t.Fatalf("stale launch ID focused pane: %v", m.focuses)
	}
}
