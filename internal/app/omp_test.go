package app

import (
	"os"
	"runtime"
	"slices"
	"testing"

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
