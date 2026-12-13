package harness

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/shell"
)

// TestHarnessCanary verifies that locally installed built-in harness CLIs still
// advertise the flags and subcommands that AX's built-in adapters depend on.
// Run via `make canary` or `AX_TEST_CANARY=1 go test -v ./internal/harness -run TestHarnessCanary`.
func TestHarnessCanary(t *testing.T) {
	if os.Getenv("AX_TEST_CANARY") != "1" {
		t.Skip("set AX_TEST_CANARY=1 (or run `make canary`) to check installed harness CLIs")
	}

	// Optional per-harness secondary help subcommands (e.g. `codex resume --help`).
	extraHelp := map[string][][]string{
		"codex": {{"resume", "--help"}},
	}

	// Flags that are accepted by a CLI but intentionally hidden from `--help`
	// or expressed via a parent boolean flag (e.g. `--foo=false` documented as `--foo`).
	aliases := map[string]map[string]string{
		"opencode": {"--auto": "--auto"},
		"agy":      {"--dangerously-skip-permissions": "--dangerously-skip-permissions"},
	}

	for _, h := range config.Default().Harnesses {
		h := h
		t.Run(h.Name, func(t *testing.T) {
			if len(h.LaunchArgv) == 0 {
				t.Fatalf("built-in harness %q has empty launch_argv", h.Name)
			}
			bin := h.LaunchArgv[0]
			path, err := exec.LookPath(bin)
			if err != nil {
				t.Skipf("%s not installed in PATH", bin)
			}

			if ver, err := runCanaryCLI(path, "--version"); err == nil && strings.TrimSpace(ver) != "" {
				t.Logf("%s version: %s", bin, firstLine(ver))
			}

			helpText, err := runCanaryCLI(path, "--help")
			if err != nil && strings.TrimSpace(helpText) == "" {
				t.Fatalf("%s --help failed: %v", bin, err)
			}
			var combined strings.Builder
			combined.WriteString(helpText)
			for _, sub := range extraHelp[h.Name] {
				if subHelp, subErr := runCanaryCLI(path, sub...); subErr == nil || strings.TrimSpace(subHelp) != "" {
					combined.WriteByte('\n')
					combined.WriteString(subHelp)
				}
			}
			help := combined.String()

			flags := requiredFlagsForHarness(h)
			for _, flag := range flags {
				needle := flag
				if m := aliases[h.Name]; m != nil && m[flag] != "" {
					needle = m[flag]
				}
				if !strings.Contains(help, needle) {
					t.Errorf("%s --help no longer mentions expected flag %q (upstream CLI drift?)", bin, needle)
				}
			}
			t.Logf("verified %d contract flags for %s (%v)", len(flags), bin, flags)
		})
	}
}

func requiredFlagsForHarness(h config.Harness) []string {
	var out []string
	add := func(tok string) {
		tok = strings.TrimSpace(tok)
		if !strings.HasPrefix(tok, "-") || strings.Contains(tok, "{") {
			return
		}
		if base, _, ok := strings.Cut(tok, "="); ok {
			tok = base
		}
		if !slices.Contains(out, tok) {
			out = append(out, tok)
		}
	}
	for _, arg := range h.LaunchArgv[1:] {
		add(arg)
	}
	if len(h.ResumeArgv) > 1 {
		if sub := strings.TrimSpace(h.ResumeArgv[1]); sub != "" && !strings.HasPrefix(sub, "-") && !strings.Contains(sub, "{") {
			if !slices.Contains(out, sub) {
				out = append(out, sub)
			}
		}
		for _, arg := range h.ResumeArgv[1:] {
			add(arg)
		}
	}
	for _, raw := range []string{h.SkipPermissions, h.GuardedPermissions, h.IsolationArg} {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		if words, err := shell.SplitPosix(raw); err == nil {
			for _, w := range words {
				add(w)
			}
		}
	}
	return out
}

func runCanaryCLI(bin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
	return string(out), err
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if line, _, ok := strings.Cut(s, "\n"); ok {
		return strings.TrimSpace(line)
	}
	return s
}
