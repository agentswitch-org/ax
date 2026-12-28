package harness

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/agentswitch-org/ax/internal/axdir"
)

func TestFilterUpgradeArgsPreservesModesAndSafeOptions(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	id := "11111111-1111-4111-8111-111111111111"
	file := filepath.Join(t.TempDir(), id+".jsonl")
	work := t.TempDir()
	ompRoute, err := filepath.Abs(axdir.StatePath("omp-tui", "route.ts"))
	if err != nil {
		t.Fatal(err)
	}
	piRoute, err := filepath.Abs(axdir.StatePath("pi-tui", "route.ts"))
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		format   string
		id       string
		file     string
		args     []string
		want     []string
		isolated bool
	}{
		{
			name:   "claude initial launch preserves yolo and model",
			format: "claude", id: id, file: file,
			args: []string{"--session-id", id, "--dangerously-skip-permissions", "--model", "opus", "--effort", "high"},
			want: []string{"--dangerously-skip-permissions", "--model", "opus", "--effort", "high"},
		},
		{
			name:   "claude resumed preserves guarded permission mode",
			format: "claude", id: id, file: file,
			args: []string{"--resume", file, "--permission-mode", "manual", "--add-dir", work},
			want: []string{"--permission-mode", "manual", "--add-dir", work},
		},
		{
			name:   "codex launch strips ax config and preserves sandbox and approval",
			format: "codex", id: id, file: file,
			args: []string{"-c", "check_for_update_on_startup=false", "-c", `tui.status_line=["thread-id"]`, "--sandbox", "workspace-write", "--ask-for-approval", "on-request", "--model", "o3"},
			want: []string{"--sandbox", "workspace-write", "--ask-for-approval", "on-request", "--model", "o3"},
		},
		{
			name:   "codex resume preserves bypass mode",
			format: "codex", id: id, file: file,
			args: []string{"resume", id, "-c", "check_for_update_on_startup=false", "--dangerously-bypass-approvals-and-sandbox", "--search"},
			want: []string{"--dangerously-bypass-approvals-and-sandbox", "--search"},
		},
		{
			name:   "opencode preserves standalone and auto mode",
			format: "opencode", id: "ses_abc123",
			args:     []string{"--session", "ses_abc123", "--standalone", "--auto", "--model", "sonnet"},
			want:     []string{"--auto", "--model", "sonnet"},
			isolated: true,
		},
		{
			name:   "grok preserves always-approve and sandbox",
			format: "grok", id: id,
			args: []string{"--session-id", id, "--always-approve", "--sandbox", "enabled", "--no-memory"},
			want: []string{"--always-approve", "--sandbox", "enabled", "--no-memory"},
		},
		{
			name:   "antigravity preserves skip-permissions and sandbox",
			format: "antigravity", id: id,
			args: []string{"--conversation", id, "--dangerously-skip-permissions=false", "--sandbox", "--mode", "plan"},
			want: []string{"--dangerously-skip-permissions=false", "--sandbox", "--mode", "plan"},
		},
		{
			name:   "omp preserves approval mode, no-tools, no-extensions, and safe options",
			format: "omp", id: id, file: file,
			args: []string{"--session-id", id, "--extension", ompRoute, "--approval-mode=always-ask", "--thinking", "high", "--offline", "--no-tools", "--no-extensions"},
			want: []string{"--approval-mode=always-ask", "--thinking", "high", "--offline", "--no-tools", "--no-extensions"},
		},
		{
			name:   "pi strips ax route extension and preserves model, thinking, and no-tools",
			format: "pi", id: id, file: file,
			args: []string{"--session", file, "--extension", piRoute, "--model", "opus", "--thinking", "high", "--no-tools", "--mode", "text"},
			want: []string{"--model", "opus", "--thinking", "high", "--no-tools", "--mode", "text"},
		},
		{
			name:   "claude preserves no-tools",
			format: "claude", id: id, file: file,
			args: []string{"--session-id", id, "--no-tools", "--model", "sonnet"},
			want: []string{"--no-tools", "--model", "sonnet"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := FilterUpgradeArgs(tc.format, tc.id, tc.file, tc.args)
			if !ok {
				t.Fatalf("expected args %q to be preserved", tc.args)
			}
			if !slices.Equal(got.Extra, tc.want) || got.Isolated != tc.isolated {
				t.Fatalf("got extra=%q isolated=%v, want extra=%q isolated=%v", got.Extra, got.Isolated, tc.want, tc.isolated)
			}
		})
	}
}

func TestFilterUpgradeArgsRejectsUnsafeOrMismatchedArgs(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	id := "11111111-1111-4111-8111-111111111111"
	other := "22222222-2222-4222-8222-222222222222"
	file := filepath.Join(t.TempDir(), id+".jsonl")
	ompRoute, _ := filepath.Abs(axdir.StatePath("omp-tui", "route.ts"))

	rejected := []struct {
		name   string
		format string
		args   []string
	}{
		{"claude mismatched session-id", "claude", []string{"--session-id", other}},
		{"claude unknown restrictive flag", "claude", []string{"--session-id", id, "--deny", "Edit"}},
		{"claude positional prompt", "claude", []string{"--session-id", id, "fix tests"}},
		{"claude continue", "claude", []string{"--continue"}},
		{"claude ambiguous selector", "claude", []string{"--session-id", id, "--resume", file}},
		{"claude hidden continue", "claude", []string{"--model", "--continue"}},
		{"codex hidden last", "codex", []string{"--sandbox", "--last"}},
		{"opencode repeated selector", "opencode", []string{"--session", id, "-s", id}},
		{"grok repeated selector", "grok", []string{"--resume", id, "-s", id}},
		{"agy repeated selector", "antigravity", []string{"--conversation", id, "-r", id}},
		{"omp hidden resume", "omp", []string{"--session-id", id, "--extension", ompRoute, "--model", "--resume=other"}},
		{"pi hidden fork", "pi", []string{"--session", file, "--model", "--fork"}},
		{"codex mismatched resume id", "codex", []string{"resume", other}},
		{"codex custom config", "codex", []string{"-c", "sandbox_mode=read-only"}},
		{"codex last", "codex", []string{"resume", "--last"}},
		{"opencode mismatched session", "opencode", []string{"--session", "ses_other"}},
		{"opencode fork", "opencode", []string{"--session", id, "--fork"}},
		{"grok prompt flag", "grok", []string{"--session-id", id, "--prompt", "hi"}},
		{"agy mismatched conversation", "antigravity", []string{"--conversation", other}},
		{"omp missing route extension", "omp", []string{"--session-id", id, "--approval-mode=yolo"}},
		{"omp profile override", "omp", []string{"--session-id", id, "--extension", ompRoute, "--profile", "alt"}},
		{"omp positional prompt", "omp", []string{"--session-id", id, "--extension", ompRoute, "hello"}},
		{"pi mismatched file", "pi", []string{"--session", filepath.Join(filepath.Dir(file), other+".jsonl")}},
		{"pi json mode", "pi", []string{"--session-id", id, "--mode", "json"}},
		{"pi no-extensions", "pi", []string{"--session-id", id, "--no-extensions"}},
		{"unsupported format", "custom", []string{"--model", "foo"}},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			if got, ok := FilterUpgradeArgs(tc.format, id, file, tc.args); ok {
				t.Fatalf("expected refusal for %s (%q), got %+v", tc.name, tc.args, got)
			}
		})
	}
}
