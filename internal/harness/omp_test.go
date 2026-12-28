package harness

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestOMPApprovalPlans(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("PATH", root)
	cfg := config.Default()
	h, _ := LookupConfig(cfg.Harnesses, "omp")
	s := session.Session{Details: session.Details{ID: "20000000-0000-4000-8000-000000000001", Harness: "omp", Dir: root}, File: filepath.Join(root, "saved history.jsonl")}
	for _, tc := range []struct {
		raw  string
		yolo bool
		want []string
	}{
		{"--offline", false, []string{"--offline"}},
		{"--thinking high --auto-approve --approval-mode yolo", true, []string{"--thinking", "high", "--approval-mode=yolo"}},
		{"--model vendor/model --approval-mode=always-ask", true, []string{"--model", "vendor/model", "--approval-mode=yolo"}},
		{"--auto-approve --approval-mode always-ask --auto-approve", false, []string{"--approval-mode=always-ask"}},
		{"--system-prompt '--auto-approve' -- --approval-mode yolo", true, []string{"--system-prompt", "--auto-approve", "--approval-mode=yolo", "--", "--approval-mode", "yolo"}},
		{"'explain --auto-approve'", true, []string{"--approval-mode=yolo", "explain --auto-approve"}},
	} {
		p, err := PlanLaunch(cfg, h, LaunchPlanOptions{NewID: s.ID, RawArgs: tc.raw, Yolo: tc.yolo})
		if err != nil || !slices.Equal(p.Argv, append([]string{"omp", "--session-id", s.ID}, tc.want...)) {
			t.Fatalf("launch %q: %q, %v", tc.raw, p.Argv, err)
		}
		p, err = PlanResume(cfg, h, s, ResumePlanOptions{Args: tc.raw, Yolo: tc.yolo})
		if err != nil || !slices.Equal(p.Argv, append([]string{"omp", "--resume", s.File}, tc.want...)) {
			t.Fatalf("resume %q: %q, %v", tc.raw, p.Argv, err)
		}
	}
	h.SkipPermissions = "--auto-approve"
	h.LaunchArgv = append(h.LaunchArgv, "--approval-mode", "always-ask")
	p, err := PlanLaunch(cfg, h, LaunchPlanOptions{NewID: s.ID, Yolo: true})
	if err != nil || !slices.Equal(p.Argv, []string{"omp", "--session-id", s.ID, "--auto-approve"}) {
		t.Fatalf("custom option lost: %q, %v", p.Argv, err)
	}
	h.SkipPermissions = ""
	if _, err := PlanLaunch(cfg, h, LaunchPlanOptions{Yolo: true}); err == nil {
		t.Fatal("silently ignored disabled bypass")
	}
}

func TestOMPResumeExecutablePrecedence(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("managed OMP installations")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", home)
	t.Setenv("PATH", ".")
	h, _ := LookupConfig(config.Default().Harnesses, "omp")
	s := session.Session{Details: session.Details{ID: "20000000-0000-4000-8000-000000000001", Dir: home}, File: filepath.Join(home, "saved.jsonl")}
	if err := os.WriteFile(s.File, []byte(`{"type":"session","id":"`+s.ID+`"}`), 0600); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		err := CheckAttachBusy(h, s)
		if want == "" {
			if err == nil || !strings.Contains(err.Error(), "missing") {
				t.Fatalf("unexpected lease result: %v", err)
			}
			return
		}
		plan, planErr := PlanResume(config.Config{}, h, s, ResumePlanOptions{})
		got, readErr := os.ReadFile(filepath.Join(home, "queried"))
		if err != nil || planErr != nil || readErr != nil || string(got) != want || plan.Argv[0] != want {
			t.Fatalf("lease=%q resume=%q want=%q errors=%v %v %v", got, plan.Argv, want, err, planErr, readErr)
		}
	}
	install := func(path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("#!/bin/sh\nprintf %s \"$0\" > \"$HOME/queried\"\necho '{\"held\":[],\"unknown\":[]}'\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	install(filepath.Join(home, "omp"))
	check("")
	if runtime.GOOS == "darwin" {
		bundled := filepath.Join(home, "Library", "Application Support", "Tern", "omp", "bin", "omp")
		install(bundled)
		check(bundled)
	}
	local := filepath.Join(home, ".local", "bin", "omp")
	install(local)
	check(local)
	mise := filepath.Join(home, "mise")
	t.Setenv("MISE_DATA_DIR", mise)
	shim := filepath.Join(mise, "shims", "omp")
	install(shim)
	t.Setenv("PATH", filepath.Join(mise, "installs", "old", "bin"))
	check(shim)
	t.Setenv("PATH", home)
	check(filepath.Join(home, "omp"))
	h.ResumeArgv[0] = "~/.local/bin/omp"
	check(local)
	h.ResumeArgv[0] = "./missing/omp"
	check("")
}

func TestOMPLaunchAndResume(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("PATH", root)
	t.Setenv("OMP_PROFILE", "work")
	t.Setenv("PI_CODING_AGENT_DIR", "")
	cfg := config.Default()
	config.ResolveStores(&cfg, nil)
	h, ok := LookupConfig(cfg.Harnesses, "omp")
	if !ok || !StockOMPLaunch(h) || !MatchBinary("/bin/omp", h) || MatchBinary("/bin/pi", h) {
		t.Fatal("omp not distinct from pi")
	}
	const id = "20000000-0000-4000-8000-000000000001"
	plan, err := PlanLaunch(cfg, h, LaunchPlanOptions{Dir: root, NewID: id, Model: "vendor/model", Args: []string{"a prompt"}})
	if err != nil || !slices.Equal(plan.Argv, []string{"omp", "--session-id", id, "--model", "vendor/model", "a prompt"}) {
		t.Fatalf("launch: %+v, %v", plan, err)
	}
	if err := WrapRoutedLaunch(&plan); err != nil || !slices.Contains(plan.Env, "OMP_PROFILE=work") || !slices.Contains(plan.Env, "PI_CODING_AGENT_DIR=") {
		t.Fatalf("lost caller's store when placing launch: %+v, %v", plan, err)
	}
	if got := mux.SessionIDFromCmd("omp --session-id "+id, cfg.HarnessNames()); got != "" {
		t.Fatalf("trusted launch argv after /new: %q", got)
	}
	agent := filepath.Join(root, ".omp", "profiles", "work", "agent")
	path := filepath.Join(agent, "sessions", "-repo", "user's file.jsonl")
	s := session.Session{Details: session.Details{ID: id, Dir: root, Harness: "omp"}, File: path}
	plan, err = PlanResume(cfg, h, s, ResumePlanOptions{Args: "--thinking high"})
	if err != nil || plan.Dir != root || !slices.Equal(plan.Argv, []string{"omp", "--resume", path, "--thinking", "high"}) || !slices.Contains(plan.Env, "PI_CODING_AGENT_DIR="+agent) {
		t.Fatalf("resume: %+v, %v", plan, err)
	}
	for _, arg := range []string{"-c", "--resume=other", "--session-id other", "--no-session", "--restore other", "--profile other", "--session-dir=other"} {
		if _, err := PlanResume(cfg, h, s, ResumePlanOptions{Args: arg}); err == nil {
			t.Fatalf("allowed redirect: %s", arg)
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"type":"session","id":"replaced"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := CheckAttachBusy(h, s); err == nil {
		t.Fatal("accepted replacement transcript")
	}
	s.OMPMoved = true
	if _, err := PlanResume(cfg, h, s, ResumePlanOptions{}); err == nil {
		t.Fatal("allowed implicit fork of a moved Session")
	}
	s.OMPMoved = false
	s.File = ""
	if _, err := PlanResume(cfg, h, s, ResumePlanOptions{}); err == nil {
		t.Fatal("fell back to ID for missing transcript")
	}
}
