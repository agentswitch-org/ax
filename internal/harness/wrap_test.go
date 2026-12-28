package harness

import (
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
)

func TestShellNewSession(t *testing.T) {
	for _, name := range []string{"claude", "codex", "omp", "pi", "agy", "grok", "opencode"} {
		for _, args := range [][]string{
			nil, {"--model", "auth", "two words", "", "a'b", "$(literal)"}, {"--", "--resume", "--print", "auth"},
			{"--model", "example", "--", "help", "version", "--single", "--prompt-file", "--prompt-json", "-p", "-v", "--continue"},
		} {
			r, err := ClassifyShell(append([]string{name}, args...), true)
			if err != nil || r.Native || r.Selector != "" || r.Continue || !slices.Equal(r.Args, args) {
				t.Errorf("%s %q: route %+v, %v", name, args, r, err)
			}
		}
	}
	for _, cmd := range []string{
		"codex -p profile -c option=value --model resume prompt", "agy --prompt-interactive hello", "grok --model models prompt",
		"opencode -p auth", "opencode -p=hello", "opencode --prompt hello", "pi help", "pi version", "omp version",
		"claude version", "codex version", "agy version", "opencode help", "opencode version", "grok --model x -- help",
	} {
		argv := strings.Fields(cmd)
		r, err := ClassifyShell(argv, true)
		if err != nil || r.Native || r.Selector != "" || r.Continue || !slices.Equal(r.Args, argv[1:]) {
			t.Errorf("%s: route %+v, %v", cmd, r, err)
		}
	}
}

func TestShellAndManagedPromptModes(t *testing.T) {
	cfg := config.Default()
	for _, tc := range []struct {
		cmd         string
		interactive bool
	}{
		{"opencode -p hello", true}, {"opencode -p=hello", true}, {"opencode --prompt hello", true},
		{"opencode run -p hello", false}, {"claude -p hello", false}, {"grok -p hello", false},
		{"grok --single hello", false}, {"grok --prompt-file=prompt.txt", false}, {"grok --prompt-json {}", false},
		{"grok --model x -- --single", true}, {"pi -- --prompt-file --print", true},
	} {
		argv := strings.Fields(tc.cmd)
		h, _ := LookupConfig(cfg.Harnesses, argv[0])
		route, err := ClassifyShell(slices.Clone(argv), true)
		if err != nil || route.Native == tc.interactive || !slices.Equal(route.Args, argv[1:]) {
			t.Errorf("%s: shell route %+v, %v", tc.cmd, route, err)
		}
		plan, err := PlanLaunch(cfg, h, LaunchPlanOptions{NewID: "fixture", Args: argv[1:]})
		if err != nil || InteractiveCommand(h, plan.Argv) != tc.interactive {
			t.Errorf("%s: direct launch %q, %v", tc.cmd, plan.Argv, err)
			continue
		}
		managed, err := ManagedPlan(h, plan.SessionID, plan)
		args := argv[1:]
		if err != nil || managed.Managed() != (tc.interactive && broker.Available()) ||
			len(managed.Argv) < len(args) || !slices.Equal(managed.Argv[len(managed.Argv)-len(args):], args) {
			t.Errorf("%s: managed plan %q, %v", tc.cmd, managed.Argv, err)
		}
	}
}

func TestShellNativeHelpers(t *testing.T) {
	for _, cmd := range []string{
		"claude auth status", "claude --model sonnet mcp list", "claude -v", "claude --resume old -p prompt",
		"codex --model example exec resume old", "codex login", "codex resume --help", "codex -V", "codex update", "codex help",
		"omp --profile work models", "omp --mode=rpc", "omp -p prompt", "omp session lease", "omp completions zsh",
		"pi auth status", "pi update", "pi --list-models", "pi --export file", "pi -h",
		"agy login", "agy --prompt=one", "agy models", "agy update", "agy --help", "agy help",
		"grok models", "grok agent", "grok version", "grok help",
		"opencode auth login", "opencode run -p prompt", "opencode models", "opencode --version", "opencode service",
	} {
		args := strings.Fields(cmd)
		r, err := ClassifyShell(args, true)
		if err != nil || !r.Native || !slices.Equal(r.Args, args[1:]) {
			t.Errorf("%s: route %+v, %v", cmd, r, err)
		}
	}
	for _, cmd := range []string{"claude", "codex resume", "pi --session file", "opencode -p hello"} {
		r, err := ClassifyShell(strings.Fields(cmd), false)
		if err != nil || !r.Native {
			t.Errorf("pipe %s: route %+v, %v", cmd, r, err)
		}
	}
}

func TestShellSelector(t *testing.T) {
	for _, cmd := range []string{
		"claude --resume=old", "claude -r old", "codex resume old", "omp --restore old", "omp -r old",
		"pi --session old", "pi --session-id=old", "agy --conversation=old", "agy -r old", "grok --resume old", "opencode -s=old",
	} {
		args := []string{"--model", "two words", "", "don't", "$(literal)", "--", "--resume"}
		r, err := ClassifyShell(append(strings.Fields(cmd), args...), true)
		if err != nil || r.Native || r.Selector != "old" || r.Continue || !slices.Equal(r.Args, args) {
			t.Errorf("%s: route %+v, %v", cmd, r, err)
		}
	}
	r, err := ClassifyShell([]string{"codex", "-m", "exec", "resume", "--model", "other", "old", "prompt"}, true)
	if err != nil || r.Native || r.Selector != "old" || !slices.Equal(r.Args, []string{"-m", "exec", "--model", "other", "prompt"}) {
		t.Errorf("codex global options: route %+v, %v", r, err)
	}
	for _, cmd := range []string{"claude -c", "codex resume --last", "omp --continue", "pi -c", "agy -c", "grok -c", "opencode --continue"} {
		r, err := ClassifyShell(strings.Fields(cmd), true)
		if err != nil || !r.Continue || r.Native || len(r.Args) != 0 {
			t.Errorf("%s: route %+v, %v", cmd, r, err)
		}
	}
}

func TestShellRejectsUnverifiableHistory(t *testing.T) {
	for _, cmd := range []string{
		"claude --resume", "claude --session-id new", "claude --continue -r old", "claude --resume old --fork-session",
		"codex resume", "codex resume old --last", "codex fork old", "omp --resume=", "omp --resume A --restore B",
		"pi -r", "pi --session --model x", "agy --conversation", "grok -s new", "grok -rold", "opencode --session old -c",
	} {
		if _, err := ClassifyShell(strings.Fields(cmd), true); err == nil || !strings.Contains(err.Error(), "ax attach") {
			t.Errorf("%s: want attach guidance, got %v", cmd, err)
		}
	}
}
