package harness

import (
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestPlanLaunchAndResumeCanonicalParity(t *testing.T) {
	h := config.Harness{
		Name:            "claude",
		Format:          "claude",
		LaunchArgv:      []string{"claude", "--session-id", "{newid}"},
		ResumeArgv:      []string{"claude", "--resume", "{id}"},
		SkipPermissions: "--dangerously-skip-permissions",
		IsolationArg:    "--worktree",
		Stores:          []config.Store{{Glob: "/accounts/work/projects/*/*.jsonl"}},
	}

	lp, err := PlanLaunch(config.Config{}, h, LaunchPlanOptions{
		Dir:   "/tmp/repo",
		NewID: "abc-123",
		Model: "sonnet",
		Yolo:  true,
		Args:  []string{"--verbose"},
	})
	if err != nil {
		t.Fatalf("PlanLaunch: %v", err)
	}
	wantLaunch := []string{"claude", "--session-id", "abc-123", "--model", "sonnet", "--dangerously-skip-permissions", "--verbose"}
	if !slices.Equal(lp.Argv, wantLaunch) {
		t.Fatalf("launch argv = %v, want %v", lp.Argv, wantLaunch)
	}
	renderedLaunch := RenderShellCommand(lp, "abc-123")
	if !strings.Contains(renderedLaunch, "AX_SESSION_ID=abc-123") && !strings.Contains(renderedLaunch, "AX_SESSION_ID='abc-123'") {
		t.Fatalf("rendered launch missing AX_SESSION_ID: %q", renderedLaunch)
	}

	rp, err := PlanResume(config.Config{}, h, session.Session{
		Details:  session.Details{ID: "sess-1", Dir: "/tmp/repo"},
		File:     "/accounts/work/projects/repo/sess-1.jsonl",
		Isolated: true,
	}, ResumePlanOptions{Yolo: true, Args: "--debug"})
	if err != nil {
		t.Fatalf("PlanResume: %v", err)
	}
	if !slices.Contains(rp.Argv, "--dangerously-skip-permissions") || !slices.Contains(rp.Argv, "--debug") {
		t.Fatalf("resume argv missing flags: %v", rp.Argv)
	}
	if !slices.Contains(rp.Env, "CLAUDE_CONFIG_DIR=/accounts/work") {
		t.Fatalf("resume env missing TranscriptEnv: %v", rp.Env)
	}
	renderedResume := RenderShellCommand(rp, "sess-1")
	if !strings.Contains(renderedResume, "CLAUDE_CONFIG_DIR") {
		t.Fatalf("rendered resume missing CLAUDE_CONFIG_DIR: %q", renderedResume)
	}
}

func TestCodexPlansSuppressStartupUpdatePopup(t *testing.T) {
	h := config.Harness{
		Name:            "codex",
		Format:          "codex",
		LaunchArgv:      []string{"codex"},
		ResumeArgv:      []string{"codex", "resume", "{id}"},
		SkipPermissions: "--dangerously-bypass-approvals-and-sandbox",
	}

	lp, err := PlanLaunch(config.Config{}, h, LaunchPlanOptions{Dir: "/tmp/repo", Yolo: true})
	if err != nil {
		t.Fatalf("PlanLaunch: %v", err)
	}
	wantLaunch := []string{"codex", "-c", "check_for_update_on_startup=false", "--dangerously-bypass-approvals-and-sandbox"}
	if !slices.Equal(lp.Argv, wantLaunch) {
		t.Fatalf("launch argv = %v, want %v", lp.Argv, wantLaunch)
	}

	rp, err := PlanResume(config.Config{}, h, session.Session{
		Details: session.Details{ID: "019a0000-0000-7000-8000-000000000001", Dir: "/tmp/repo"},
	}, ResumePlanOptions{Yolo: true})
	if err != nil {
		t.Fatalf("PlanResume: %v", err)
	}
	wantResume := []string{"codex", "resume", "019a0000-0000-7000-8000-000000000001", "-c", "check_for_update_on_startup=false", "--dangerously-bypass-approvals-and-sandbox"}
	if !slices.Equal(rp.Argv, wantResume) {
		t.Fatalf("resume argv = %v, want %v", rp.Argv, wantResume)
	}

	// Explicit user override must be respected without duplication.
	override, err := PlanLaunch(config.Config{}, h, LaunchPlanOptions{
		Dir:  "/tmp/repo",
		Args: []string{"-c", "check_for_update_on_startup=true"},
	})
	if err != nil {
		t.Fatalf("PlanLaunch override: %v", err)
	}
	if slices.Contains(override.Argv, "check_for_update_on_startup=false") {
		t.Fatalf("explicit override was shadowed: %v", override.Argv)
	}

	// FilterPermissionArgs must strip check_for_update_on_startup= cleanly.
	kept, ok := FilterPermissionArgs("codex", []string{"resume", "019a0000-0000-7000-8000-000000000001", "-c", "check_for_update_on_startup=false", "--model", "gpt-5"}, []string{"--dangerously-bypass-approvals-and-sandbox"}, nil)
	if !ok || !slices.Equal(kept, []string{"--model", "gpt-5"}) {
		t.Fatalf("FilterPermissionArgs = (%v, %v), want ([--model gpt-5], true)", kept, ok)
	}
}
