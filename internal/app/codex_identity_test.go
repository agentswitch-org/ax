package app

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestCodexIdentityKeepsConfiguredItems(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".codex")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMUX", "fixture")
	t.Setenv("CODEX_HOME", root)
	for _, tc := range []struct {
		conf string
		argv []string
		want bool
	}{{"[tui]\nstatus_line=['model','context-used']", []string{"codex"}, true}, {"[tui]\nstatus_line=['model','context-used']", []string{"codex", "-c", "check_for_update_on_startup=false"}, true}, {"[tui]\nstatus_line=[]", []string{"codex"}, false}, {"", []string{"codex", "exec", "hello"}, false}, {"", []string{"codex", "-c", "tui.status_line=[]"}, false}} {
		if err := os.WriteFile(filepath.Join(root, "config.toml"), []byte(tc.conf), 0600); err != nil {
			t.Fatal(err)
		}
		p := nativeCommand{Argv: tc.argv, Dir: filepath.Join(home, "project")}
		prepareCodexIdentity(config.Harness{Format: "codex"}, &p)
		if got := strings.Contains(strings.Join(p.Argv, " "), `["thread-id","model","context-used","provider"]`); got != tc.want {
			t.Fatal(p.Argv)
		}
	}
}

func TestManagedCodexReportsIdentityWithoutMux(t *testing.T) {
	for _, key := range []string{"TMUX", "HC_TERMINAL_ID", "ZELLIJ"} {
		t.Setenv(key, "")
	}
	root := t.TempDir()
	t.Setenv("CODEX_HOME", root)
	h := config.Harness{Format: "codex"}
	p := nativeCommand{Argv: []string{"codex"}, Dir: root}
	prepareCodexIdentity(h, &p)
	if len(p.Argv) != 1 {
		t.Fatal("legacy standalone launch modified", p.Argv)
	}
	prepareManagedCodexIdentity(h, &p)
	prepareManagedCodexIdentity(h, &p)
	if strings.Count(strings.Join(p.Argv, " "), `"thread-id"`) != 1 {
		t.Fatal("missing or repeated supervised identity", p.Argv)
	}
}

func TestManagedCodexIdentityPlannedOptions(t *testing.T) {
	root := isolate(t)
	t.Setenv("CODEX_HOME", root)
	h := harnessByName(config.Default().Harnesses)["codex"]
	s := session.Session{Details: session.Details{Dir: root, ID: "019a0000-0000-7000-8000-000000000001", Harness: h.Name}, Managed: true}
	for _, opts := range []harness.LaunchPlanOptions{
		{Dir: root, Model: "exec"},
		{Dir: root, Yolo: true},
		{Dir: root, Model: "gpt-5", Yolo: true},
	} {
		launch, err := harness.PlanLaunch(config.Config{}, h, opts)
		if err != nil {
			t.Fatal(err)
		}
		resume, err := harness.PlanResume(config.Config{}, h, s, harness.ResumePlanOptions{Model: opts.Model, Yolo: opts.Yolo})
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range []nativeCommand{launch, resume} {
			before := slices.Clone(p.Argv)
			prepareManagedCodexIdentity(h, &p)
			prepareManagedCodexIdentity(h, &p)
			if len(p.Argv) != len(before)+2 || !slices.Equal(p.Argv[:len(before)], before) || p.Argv[len(before)] != "-c" ||
				!strings.HasPrefix(p.Argv[len(before)+1], `tui.status_line=["thread-id",`) {
				t.Fatalf("lost options or missing/duplicate status item: %q -> %q", before, p.Argv)
			}
		}
	}
	for _, args := range [][]string{
		{"--model=review", "--yolo"}, {"-m", "exec", "resume", s.ID, "--config=check_for_update_on_startup=false"},
		{"resume", s.ID, "-m=example", "--sandbox", "workspace-write", "--ask-for-approval=on-request"},
	} {
		p := nativeCommand{Dir: root, Argv: append([]string{"codex"}, args...)}
		prepareManagedCodexIdentity(h, &p)
		if !strings.Contains(p.Argv[len(p.Argv)-1], `"thread-id"`) {
			t.Errorf("no probe: %q", p.Argv)
		}
	}
}

func TestManagedCodexIdentitySkipsOverridesAndHelpers(t *testing.T) {
	root := isolate(t)
	t.Setenv("CODEX_HOME", root)
	h := config.Harness{Format: "codex"}
	unchanged := func(args ...string) {
		t.Helper()
		want := append([]string{"codex"}, args...)
		p := nativeCommand{Dir: root, Argv: slices.Clone(want)}
		prepareManagedCodexIdentity(h, &p)
		if !slices.Equal(p.Argv, want) {
			t.Errorf("modified %q: %q", want, p.Argv)
		}
	}
	for _, args := range [][]string{
		{"--model", "example", "exec"}, {"--yolo", "app-server"}, {"-m=example", "review"}, {"--model", "--help"},
		{"--model"}, {"--model="}, {"resume", "bad-id"}, {"--", "exec"}, {"--profile", "work"}, {"--cd", root},
		{"--model", "example", "--config=tui.status_line=[]"}, {"--yolo", "-c", "profile='work'"},
	} {
		unchanged(args...)
	}
	for _, conf := range []string{
		"profile='work'", "[tui]\nstatus_line=[]", "[tui]\nstatus_line_provider='custom'",
		"[tui]\nstatus_line=['thread-title','thread-id']", "malformed=[",
	} {
		if err := os.WriteFile(filepath.Join(root, "config.toml"), []byte(conf), 0600); err != nil {
			t.Fatal(err)
		}
		unchanged("--model=gpt-5", "--yolo")
	}
	if err := os.Remove(filepath.Join(root, "config.toml")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, ".codex"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".codex", "config.toml"), []byte("[tui]\nstatus_line=[]"), 0600); err != nil {
		t.Fatal(err)
	}
	unchanged("--model=gpt-5", "--yolo")
}

func TestPermissionRestartWaitsForCurrentTurnOnly(t *testing.T) {
	birth := time.Now()
	s := session.Session{TurnState: "working", TurnAt: birth}
	if !permissionTurnBusy(s, birth) {
		t.Fatal("interrupted turn")
	}
	s.TurnState = "blocked"
	if !permissionTurnBusy(s, birth) {
		t.Fatal("interrupted approval")
	}
	s.TurnAt = birth.Add(-time.Second)
	if permissionTurnBusy(s, birth) {
		t.Fatal("wait from different process")
	}
	s.TurnState, s.TurnAt = "stop", birth
	if permissionTurnBusy(s, birth) {
		t.Fatal("wait after stop")
	}
}
