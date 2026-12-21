package harness

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestOMPLaunchAndResume(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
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
