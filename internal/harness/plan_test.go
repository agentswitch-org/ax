package harness

import (
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestPlanLaunchAndResumeCanonicalParity(t *testing.T) {
	accountDir := filepath.Join(t.TempDir(), "accounts", "work")
	repo := t.TempDir()
	h := config.Harness{
		Name:            "claude",
		Format:          "claude",
		LaunchArgv:      []string{"claude", "--session-id", "{newid}"},
		ResumeArgv:      []string{"claude", "--resume", "{id}"},
		SkipPermissions: "--dangerously-skip-permissions",
		IsolationArg:    "--worktree",
		Stores:          []config.Store{{Glob: filepath.Join(accountDir, "projects", "*", "*.jsonl")}},
	}

	lp, err := PlanLaunch(config.Config{}, h, LaunchPlanOptions{
		Dir:   repo,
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
	wantEnv := "export AX_SESSION_ID='abc-123'"
	if runtime.GOOS == "windows" {
		wantEnv = "$env:AX_SESSION_ID = 'abc-123'"
	}
	if !strings.Contains(renderedLaunch, wantEnv) {
		t.Fatalf("rendered launch missing AX_SESSION_ID: %q", renderedLaunch)
	}

	rp, err := PlanResume(config.Config{}, h, session.Session{
		Details:  session.Details{ID: "sess-1", Dir: repo},
		File:     filepath.Join(accountDir, "projects", "repo", "sess-1.jsonl"),
		Isolated: true,
	}, ResumePlanOptions{Model: "opus", Yolo: true, Args: "--debug"})
	if err != nil {
		t.Fatalf("PlanResume: %v", err)
	}
	if !slices.Contains(rp.Argv, "--model") || !slices.Contains(rp.Argv, "opus") || !slices.Contains(rp.Argv, "--dangerously-skip-permissions") || !slices.Contains(rp.Argv, "--debug") {
		t.Fatalf("resume argv missing flags: %v", rp.Argv)
	}
	if !slices.Contains(rp.Env, "CLAUDE_CONFIG_DIR="+accountDir) {
		t.Fatalf("resume env missing TranscriptEnv: %v", rp.Env)
	}
	renderedResume := RenderShellCommand(rp, "sess-1")
	if !strings.Contains(renderedResume, "CLAUDE_CONFIG_DIR") {
		t.Fatalf("rendered resume missing CLAUDE_CONFIG_DIR: %q", renderedResume)
	}
}

func TestCodexPlansSuppressStartupUpdatePopup(t *testing.T) {
	repo := t.TempDir()
	h := config.Harness{
		Name:            "codex",
		Format:          "codex",
		LaunchArgv:      []string{"codex"},
		ResumeArgv:      []string{"codex", "resume", "{id}"},
		SkipPermissions: "--dangerously-bypass-approvals-and-sandbox",
	}

	lp, err := PlanLaunch(config.Config{}, h, LaunchPlanOptions{Dir: repo, Yolo: true})
	if err != nil {
		t.Fatalf("PlanLaunch: %v", err)
	}
	wantLaunch := []string{"codex", "-c", "check_for_update_on_startup=false", "--dangerously-bypass-approvals-and-sandbox"}
	if !slices.Equal(lp.Argv, wantLaunch) {
		t.Fatalf("launch argv = %v, want %v", lp.Argv, wantLaunch)
	}

	rp, err := PlanResume(config.Config{}, h, session.Session{
		Details: session.Details{ID: "019a0000-0000-7000-8000-000000000001", Dir: repo},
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
		Dir:  repo,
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

func TestCodexNodeResumeKeepsScriptFirst(t *testing.T) {
	h := config.Harness{Name: "codex", Format: "codex", ResumeArgv: []string{"node", "/opt/cli.js", "resume", "{id}"}}
	p, err := PlanResume(config.Config{}, h, session.Session{Details: session.Details{ID: "thread"}}, ResumePlanOptions{})
	if err != nil || !slices.Equal(p.Argv, []string{"node", "/opt/cli.js", "resume", "thread"}) {
		t.Fatalf("Codex options redirected the interpreter: %q %v", p.Argv, err)
	}
}

func TestCodexGlobalFlagsBeforeSubcommand(t *testing.T) {
	h := config.Harness{Name: "codex", Format: "codex", LaunchArgv: []string{"codex"}}
	for _, args := range [][]string{
		{"--model", "example", "exec", "review these files"},
		{"-m", "example", "-c", "key=value", "-C", "work", "-s", "read-only", "-a", "never", "-p", "prod", "review"},
		{"--model=example", "--profile", "prod", "--cd", "work", "--search", "e"},
		{"--enable", "feature", "--add-dir", "work", "mcp", "list"},
		{"--remote", "fixture", "--remote-auth-token-env", "FIXTURE", "--env", "test", "exec"},
	} {
		plan, err := PlanLaunch(config.Config{}, h, LaunchPlanOptions{Args: args})
		if err != nil || !slices.Equal(plan.Argv, append([]string{"codex"}, args...)) {
			t.Errorf("args %q: got %q, %v", args, plan.Argv, err)
		}
	}
	for _, args := range [][]string{{"-m", "exec", "prompt"}, {"--", "exec"}, {"prompt", "review"}} {
		plan, err := PlanLaunch(config.Config{}, h, LaunchPlanOptions{Args: args})
		if err != nil || !slices.Contains(plan.Argv, "check_for_update_on_startup=false") {
			t.Errorf("interactive args %q: got %q, %v", args, plan.Argv, err)
		}
	}
}

func TestNativeSelectorsCannotRedirectStart(t *testing.T) {
	cfg := config.Default()
	for _, tc := range []struct {
		name string
		args string
	}{
		{"claude", "--resume=other"}, {"pi", "--session other"}, {"grok", "-s other"},
		{"opencode", "-s=other"}, {"agy", "--conversation other"},
		{"claude", "--fork-session"}, {"opencode", "--fork"},
	} {
		h, _ := LookupConfig(cfg.Harnesses, tc.name)
		if _, err := PlanLaunch(cfg, h, LaunchPlanOptions{RawArgs: tc.args}); err == nil {
			t.Errorf("%s launch allowed %q", tc.name, tc.args)
		}
		if _, err := PlanResume(cfg, h, session.Session{Details: session.Details{ID: "saved"}}, ResumePlanOptions{Args: tc.args}); err == nil {
			t.Errorf("%s resume allowed %q", tc.name, tc.args)
		}
	}
	h, _ := LookupConfig(cfg.Harnesses, "codex")
	for _, args := range [][]string{{"--model", "resume", "prompt"}, {"--", "resume"}, {"exec", "resume", "id"}, {"resume", "--help"}} {
		plan, err := PlanLaunch(cfg, h, LaunchPlanOptions{Args: args})
		if err != nil || !slices.Equal(plan.Argv[len(plan.Argv)-len(args):], args) {
			t.Fatalf("lost Codex argument or helper: %q, %v", plan.Argv, err)
		}
	}
}

func TestPlanLaunchAndResumeRejectShellInjectionArgs(t *testing.T) {
	hArgv := config.Harness{
		Name:       "codex",
		Format:     "codex",
		LaunchArgv: []string{"codex"},
		ResumeArgv: []string{"codex", "resume", "{id}"},
	}
	if _, err := PlanLaunch(config.Config{}, hArgv, LaunchPlanOptions{RawArgs: `--flag "unterminated`}); err == nil {
		t.Fatal("expected PlanLaunch to reject malformed RawArgs")
	}
	if _, err := PlanResume(config.Config{}, hArgv, session.Session{Details: session.Details{ID: "s1"}}, ResumePlanOptions{Args: `--flag "unterminated`}); err == nil {
		t.Fatal("expected PlanResume to reject malformed Args")
	}

	hLegacy := config.Harness{
		Name:   "custom",
		Format: "codex",
		Launch: "custom-bin {args}",
		Resume: "custom-bin resume {id} {args}",
	}
	lp, err := PlanLaunch(config.Config{}, hLegacy, LaunchPlanOptions{RawArgs: `--msg '; id'`})
	if err != nil {
		t.Fatalf("PlanLaunch legacy: %v", err)
	}
	if strings.Contains(lp.ShellCmd, " --msg ; id") || !strings.Contains(lp.ShellCmd, `'; id'`) {
		t.Fatalf("legacy launch command did not quote args safely: %q", lp.ShellCmd)
	}
	rp, err := PlanResume(config.Config{}, hLegacy, session.Session{Details: session.Details{ID: "s1"}}, ResumePlanOptions{Args: `--msg '; id'`})
	if err != nil {
		t.Fatalf("PlanResume legacy: %v", err)
	}
	if strings.Contains(rp.ShellCmd, " --msg ; id") || !strings.Contains(rp.ShellCmd, `'; id'`) {
		t.Fatalf("legacy resume command did not quote args safely: %q", rp.ShellCmd)
	}
}
