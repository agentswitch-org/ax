package app

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
)

func TestOMPGuardedRelaunch(t *testing.T) {
	root := isolate(t)
	t.Setenv("PATH", root)
	h := harnessByName(config.Default().Harnesses)["omp"]
	s := session.Session{Details: session.Details{Harness: "omp", ID: "20000000-0000-4000-8000-000000000001", Dir: root}, File: filepath.Join(root, "saved file.jsonl"), Managed: true}
	route := axdir.StatePath("omp-tui", "route.ts")
	argv := []string{"omp", "--session-id", s.ID, "--extension", route, "--auto-approve", "--approval-mode", "yolo", "--approval-mode=yolo", "--thinking", "high", "--model=vendor/model", "--system-prompt", "--auto-approve", "--offline"}
	extra, ok := ompRestartArgs(h, s, argv)
	want := []string{"--thinking", "high", "--model=vendor/model", "--system-prompt", "--auto-approve", "--offline"}
	if !ok || !slices.Equal(extra, want) {
		t.Fatalf("lost unrelated options: %q", extra)
	}
	for _, guarded := range []string{"--approval-mode=always-ask", "--approval-mode always-ask-cached"} {
		h.GuardedPermissions = guarded
		p, _, err := permissionPlanWithExtra(h, s, "off", extra)
		if err != nil || !slices.Equal(p.Argv, append(append([]string{"omp", "--resume", s.File}, want...), strings.Fields(guarded)...)) {
			t.Fatalf("guarded %q: %q %v", guarded, p.Argv, err)
		}
	}
	for _, bad := range [][]string{
		{"omp", "--resume", "other", "--extension", route},
		{"omp", "--session-id", "other", "--extension", route},
		{"omp", "--session-id", s.ID, "--extension", "other"},
		append(slices.Clone(argv), "--resume=other"),
		append(slices.Clone(argv), "--profile", "other"),
		append(slices.Clone(argv), "--", "original prompt"),
		append(slices.Clone(argv), "original prompt"),
	} {
		if _, ok := ompRestartArgs(h, s, bad); ok {
			t.Fatalf("accepted unsafe replay %q", bad)
		}
	}
	s.Managed = false
	h.Args = "--auto-approve --thinking high"
	h.GuardedPermissions = "--approval-mode=always-ask"
	p, _, err := permissionPlan(h, s, "off")
	if err != nil || !slices.Equal(p.Argv, []string{"omp", "--resume", s.File, "--thinking", "high", "--approval-mode=always-ask"}) {
		t.Fatalf("saved Session: %q %v", p.Argv, err)
	}
	for _, bad := range []string{"", "--auto-approve", "--approval-mode yolo", "--approval-mode write --auto-approve"} {
		h.GuardedPermissions = bad
		if _, _, err := permissionPlan(h, s, "off"); err == nil {
			t.Fatalf("unsafe guarded config accepted: %q", bad)
		}
	}
}

func TestPermissionPlans(t *testing.T) {
	hs := harnessByName(config.Default().Harnesses)
	for _, name := range []string{"grok", "claude", "codex", "agy", "antigravity", "opencode"} {
		t.Run(name, func(t *testing.T) {
			h := hs[name]
			h.Args = h.SkipPermissions // E's configured default must not leak into Off
			s := session.Session{Details: session.Details{Harness: name, ID: "conversation", Dir: t.TempDir()}, File: "session file"}
			empty := ""
			base := resumeArgv(h, s, &empty)
			if h.Format == "codex" {
				base = append(base, "-c", "check_for_update_on_startup=false")
			}
			for _, mode := range []string{"on", "off"} {
				plan, flags, err := permissionPlan(h, s, mode)
				if err != nil {
					t.Fatal(err)
				}
				words, err := shell.Split(flags)
				if err != nil || !slices.Equal(plan.Argv, append(slices.Clone(base), words...)) || (mode == "off" && slices.Contains(plan.Argv, h.SkipPermissions)) {
					t.Fatal(plan)
				}
				if !ordinaryModeLaunch(h, s, live.Entry{Cmd: nativeShellCommand(plan.Argv)}) {
					t.Fatal("can't switch back", mode, plan)
				}
			}
			if ordinaryModeLaunch(h, s, live.Entry{Cmd: nativeShellCommand(append(base, "--deny", "Edit"))}) {
				t.Fatal("would discard custom launch arguments")
			}
			s.Host = "remote"
			if _, _, err := permissionPlan(h, s, "on"); err == nil {
				t.Fatal("remote Session accepted")
			}
		})
	}
	if _, _, err := permissionPlan(hs["pi"], session.Session{Details: session.Details{Harness: "pi", ID: "id"}}, "on"); err == nil {
		t.Fatal("pi should not be toggleable")
	}
	// Custom harness where guarded mode is omitting skip_permissions.
	custom := config.Harness{
		Name:            "custom",
		Format:          "opencode",
		ResumeArgv:      []string{"opencode", "--session", "{id}"},
		SkipPermissions: "--auto",
	}
	s := session.Session{Details: session.Details{Harness: "custom", ID: "ses_1", Dir: t.TempDir()}}
	offPlan, offFlags, err := permissionPlan(custom, s, "off")
	if err != nil || offFlags != "" || slices.Contains(offPlan.Argv, "--auto") {
		t.Fatalf("empty guarded_permissions failed: plan=%+v flags=%q err=%v", offPlan, offFlags, err)
	}
}

func TestAntigravityGuardedModeIsNotPlan(t *testing.T) {
	hs := harnessByName(config.Default().Harnesses)
	h := hs["agy"]
	s := session.Session{Details: session.Details{Harness: "agy", ID: "conv-1", Dir: t.TempDir()}}
	plan, flags, err := permissionPlan(h, s, "off")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(flags, "plan") || slices.Contains(plan.Argv, "plan") {
		t.Fatalf("antigravity guarded mode must not force read-only plan mode: %q %v", flags, plan.Argv)
	}
}

func TestNativeArgvAppendsLiteralArgsWithoutShellWrapper(t *testing.T) {
	hs := harnessByName(config.Default().Harnesses)
	h := hs["claude"]
	dir := t.TempDir()
	s := session.Session{Details: session.Details{Harness: "claude", ID: "abc", Dir: dir}, File: filepath.Join(dir, "abc.jsonl")}
	yolo := h.SkipPermissions
	argv := resumeArgv(h, s, &yolo)
	if len(argv) == 0 || argv[0] != "claude" || !slices.Contains(argv, "--dangerously-skip-permissions") {
		t.Fatalf("expected direct claude argv without sh -c wrapper, got %q", argv)
	}
	if !ordinaryModeLaunch(h, s, live.Entry{Cmd: nativeShellCommand(argv)}) {
		t.Fatalf("literal yolo resume must be toggleable: %q", argv)
	}
}

func TestPreservedPermissionArgsUnwrapsLegacyShellAndKeepsSafeOptions(t *testing.T) {
	hs := harnessByName(config.Default().Harnesses)
	grok := hs["grok"]
	s := session.Session{Details: session.Details{Harness: "grok", ID: "fddb966d-972b-4aec-a85c-516baa1e6d1f", Dir: t.TempDir()}}
	legacy := `'sh' '-c' ''\''grok'\'' '\''--resume'\'' '\''fddb966d-972b-4aec-a85c-516baa1e6d1f'\'' --model grok-4.7 --reasoning-effort xhigh --no-memory --no-subagents --disable-web-search --sandbox enabled --permission-mode acceptEdits --tools read_file,list_dir,grep,search_replace,write --no-plan'`
	extra, ok := preservedPermissionArgs(grok, s, live.Entry{Cmd: legacy})
	if !ok {
		t.Fatalf("expected legacy sh -c grok launch to be accepted")
	}
	wantExtra := []string{
		"--model", "grok-4.7",
		"--reasoning-effort", "xhigh",
		"--no-memory",
		"--no-subagents",
		"--disable-web-search",
		"--sandbox", "enabled",
		"--tools", "read_file,list_dir,grep,search_replace,write",
		"--no-plan",
	}
	if !slices.Equal(extra, wantExtra) {
		t.Fatalf("extra = %q, want %q", extra, wantExtra)
	}
	plan, _, err := permissionPlanWithExtra(grok, s, "on", extra)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(plan.Argv, "--model") || !slices.Contains(plan.Argv, "--always-approve") || slices.Contains(plan.Argv, "acceptEdits") {
		t.Fatalf("unexpected plan argv: %q", plan.Argv)
	}
	// Versioned grok binary must also be accepted.
	versioned := `'/Users/test/.grok/downloads/grok-1.0.106-macos-aarch64' '--session-id' 'fddb966d-972b-4aec-a85c-516baa1e6d1f' '--model' 'grok-4.7'`
	extra2, ok := preservedPermissionArgs(grok, s, live.Entry{Cmd: versioned})
	if !ok || !slices.Equal(extra2, []string{"--model", "grok-4.7"}) {
		t.Fatalf("versioned grok failed: ok=%v extra=%q", ok, extra2)
	}
	// Shell metacharacters or deny rules must still be rejected.
	if _, ok := preservedPermissionArgs(grok, s, live.Entry{Cmd: `'sh' '-c' 'grok --resume id && echo hi'`}); ok {
		t.Fatal("compound shell command should be rejected")
	}
	if _, ok := preservedPermissionArgs(grok, s, live.Entry{Cmd: `'grok' '--resume' 'id' '--disallowed-tools' 'bash'`}); ok {
		t.Fatal("disallowed-tools restriction should be rejected")
	}
}

func TestSetSessionPermissionsRefusesServerExecWithoutMux(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := config.Default()
	dir := t.TempDir()
	s := session.Session{
		Details: session.Details{ID: "dormant-1", Harness: "claude", Dir: dir},
		Format:  "claude",
	}
	err := SetSessionPermissions(t.Context(), cfg, mux.New("none"), s, "on")
	if err == nil || !strings.Contains(err.Error(), "server mode") {
		t.Fatalf("SetSessionPermissions without window mux = %v, want server-mode refusal error", err)
	}
}
