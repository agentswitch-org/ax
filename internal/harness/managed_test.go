package harness

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/google/uuid"
)

func TestManagedPlanPreservesIdentityAndArguments(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", root)
	t.Setenv("AX_CONFIG", filepath.Join(root, "ax.toml"))
	t.Setenv("AX_SESSION_ID", "parent")
	t.Setenv("AX_TEST_SECRET", "not-in-mux-command")
	t.Setenv("OMP_PROFILE", "unrelated-profile")
	id := uuid.NewString()
	for _, h := range config.Default().Harnesses {
		t.Run(h.Name, func(t *testing.T) {
			p, err := PlanLaunch(config.Config{}, h, LaunchPlanOptions{NewID: id, Dir: root, Args: []string{"two words", "", "$(false)", "a'b"}})
			if err != nil {
				t.Fatal(err)
			}
			s := session.Session{Details: session.Details{ID: id, Dir: root}, File: filepath.Join(root, "old store", "session.jsonl")}
			r, err := PlanResume(config.Config{}, h, s, ResumePlanOptions{})
			if err != nil {
				t.Fatal(err)
			}
			for _, original := range []CommandPlan{p, r} {
				got, err := ManagedPlan(h, "", original)
				if err != nil {
					t.Fatal(err)
				}
				if !broker.Available() {
					if !reflect.DeepEqual(got, original) {
						t.Fatal("unsupported platform changed native plan")
					}
					continue
				}
				if !got.Managed() || got.SessionID != id || got.Dir != root || !filepath.IsAbs(got.Argv[0]) || !slices.Equal(got.Argv[7:], original.Argv[1:]) {
					t.Fatalf("lost native plan: %q -> %q", original.Argv, got.Argv)
				}
				again, err := ManagedPlan(h, id, got)
				if err != nil || !reflect.DeepEqual(again, got) {
					t.Fatalf("re-wrapped command: %q: %v", again.Argv, err)
				}
				command := RenderShellCommand(got, id)
				if !strings.Contains(command, "exec ") || strings.Contains(command, "not-in-mux-command") || strings.Contains(command, "AX_SESSION_ID='parent'") {
					t.Fatal("viewer did not exec in place or leaked inherited identity/environment")
				}
				if h.Format == "omp" && original.Argv[1] == "--resume" && (!slices.Contains(got.UnsetEnv, "OMP_PROFILE") || slices.Contains(got.Env, "OMP_PROFILE=unrelated-profile")) {
					t.Fatal("inherited profile would override saved OMP store")
				}
			}
		})
	}
}

func TestManagedPlanSkipsNoninteractiveAndRoutingCommands(t *testing.T) {
	for _, test := range []struct {
		format string
		argv   []string
	}{
		{"omp", []string{"omp", "--session-id", "id", "--mode=rpc"}},
		{"omp", []string{"omp", "--session-id", "id", "serve", "--print"}},
		{"omp", []string{"omp", "--resume", "file", "--mode", "json"}},
		{"omp", []string{"omp", "--session-id", "id", "--export", "file"}},
		{"omp", []string{"omp", "session", "lease", "--json"}},
		{"omp", []string{"omp", "--session-id", "id", "session", "lease", "--json"}},
		{"omp", []string{"omp", "--resume", "file", "config", "path"}},
		{"pi", []string{"pi", "--session-id", "id", "-p", "question"}},
		{"claude", []string{"claude", "--print", "message"}},
		{"codex", []string{"codex", "-m", "model", "exec", "review"}},
		{"codex", []string{"codex", "app-server"}},
		{"codex", []string{"codex", "mcp-server"}},
		{"grok", []string{"grok", "--prompt=query"}},
		{"antigravity", []string{"agy", "-p", "text"}},
		{"opencode", []string{"opencode", "run", "text"}},
		{"omp", []string{"/Tern/omp/versions/1.2.3", "--profile", "personal", "session", "lease", "--json"}},
		{"claude", []string{"claude", "--session-id", "id", "--model", "sonnet", "mcp", "list"}},
		{"adapter:custom", []string{"custom", "--help"}},
		{"omp", []string{os.Args[0], "__ax_omp_launch", "id"}},
		{"pi", []string{os.Args[0], "__ax_pi_launch", "id"}},
		{"pi", []string{"ax", "attach", "id"}},
		{"codex", []string{"sh", "-c", "exec codex exec 'one shot'"}},
	} {
		p := CommandPlan{Argv: test.argv}
		got, err := ManagedPlan(config.Harness{Name: test.format, Format: test.format}, "", p)
		if err != nil || !reflect.DeepEqual(got, p) {
			t.Errorf("wrapped %q: %q, %v", test.argv, got.Argv, err)
		}
	}
}

func TestManagedOMPPromptAfterSessionSelector(t *testing.T) {
	if !broker.Available() {
		t.Skip("managed PTY unavailable")
	}
	h, _ := LookupConfig(config.Default().Harnesses, "omp")
	id := uuid.NewString()
	for _, word := range []string{"serve", "export", "rpc", "list", "remove"} {
		for _, selector := range [][]string{{"--session-id", id}, {"--resume", "saved.jsonl"}} {
			p := CommandPlan{Argv: []string{"omp", selector[0], selector[1], word}}
			got, err := ManagedPlan(h, id, p)
			if err != nil || !got.Managed() || got.SessionID != id || !slices.Equal(got.Argv[7:], p.Argv[1:]) {
				t.Errorf("lost supervised prompt %q: %q, %v", p.Argv, got.Argv, err)
			}
		}
	}
}

func TestManagedPlanCustomAndInteractiveFlags(t *testing.T) {
	if !broker.Available() {
		t.Skip("managed PTY unavailable")
	}
	for _, test := range []struct {
		format string
		argv   []string
	}{
		{"adapter:custom", []string{"custom", "--", "--print"}},
		{"codex", []string{"codex", "-p", "profile", "-m", "exec", "prompt"}},
		{"antigravity", []string{"agy", "--prompt-interactive", "hello"}},
		{"codex", []string{"codex", "__ax_prompt"}},
		{"pi", []string{"pi", "--mode", "text"}},
		{"omp", []string{"omp", "--mode=text"}},
		{"opencode", []string{"opencode", "--session", "ses_abc"}},
	} {
		h := config.Harness{Name: "example", Format: test.format}
		p := CommandPlan{Argv: test.argv, Env: []string{"EXTRA=a=b c"}, UnsetEnv: []string{"REMOVE"}}
		got, err := ManagedPlan(h, "", p)
		if err != nil || !got.Managed() || uuid.Validate(got.SessionID) != nil || !slices.Contains(got.Env, "EXTRA=a=b c") || !slices.Contains(got.UnsetEnv, "REMOVE") {
			t.Fatalf("interactive command %q lost identity or environment: %v", test.argv, err)
		}
	}
}
