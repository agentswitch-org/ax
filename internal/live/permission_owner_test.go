package live

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
)

func TestNulArgs(t *testing.T) {
	b := []byte("claude\x00--resume\x00with spaces\x00\x00")
	if got := nulArgs(b, 3); !slices.Equal(got, []string{"claude", "--resume", "with spaces"}) {
		t.Fatal(got)
	}
	if got := nulArgs(b, -1); len(got) != 4 || got[3] != "" {
		t.Fatal(got)
	}
	if got := nulArgs([]byte("claude\x00--resume"), -1); !slices.Equal(got, []string{"claude", "--resume"}) {
		t.Fatalf("unterminated linux cmdline dropped args: %q", got)
	}
	if got := nulArgs(b, 7); got != nil {
		t.Fatal(got)
	}
}

func TestMatchesHarnessBinary(t *testing.T) {
	for _, tc := range []struct {
		argv0, format string
		want          bool
	}{
		{"/Users/a/.grok/downloads/grok-1.0.106-macos-aarch64", "grok", true},
		{"grok", "grok", true},
		{"/Users/a/.opencode/bin/opencode", "opencode", true},
		{"opencode.exe", "opencode", true},
		{"agy", "antigravity", true},
		{"claude", "claude", true},
		{"codex.exe", "codex", true},
		{"node", "claude", false},
	} {
		if _, got := matchesHarnessBinary(tc.argv0, tc.format); got != tc.want {
			t.Fatalf("matchesHarnessBinary(%q, %q) = %v, want %v", tc.argv0, tc.format, got, tc.want)
		}
	}
}

func TestManagedPermissionArgvRequiresExactNodeScript(t *testing.T) {
	root := t.TempDir()
	script := filepath.Join(root, "cli.js")
	node := filepath.Join(root, "node")
	if runtime.GOOS == "windows" {
		node += ".exe"
	}
	other := filepath.Join(root, "other.js")
	for _, path := range []string{node, script, other} {
		if err := os.WriteFile(path, []byte("fixture"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	h := config.Harness{Format: "claude", LaunchArgv: []string{node, script}}
	argv := []string{node, script, "--model", "my model", "--dangerously-skip-permissions"}
	if got := ManagedPermissionArgv(h, argv); !slices.Equal(got, []string{"claude", "--model", "my model", "--dangerously-skip-permissions"}) || argv[1] != script {
		t.Fatalf("explicit Node script lost boundaries or mutated evidence: %q, %q", got, argv)
	}
	for _, bad := range [][]string{
		{node}, {node, "-e", script}, {node, "--", script}, {node, "cli.js"}, {node, root}, {node, other}, {node, filepath.Join(root, "missing")},
	} {
		if got := ManagedPermissionArgv(h, bad); got != nil {
			t.Fatalf("trusted %q as %q", bad, got)
		}
	}
	h.Format = "omp"
	if got := ManagedPermissionArgv(h, argv); got != nil {
		t.Fatalf("broadened interpreter support to OMP: %q", got)
	}
}

func TestPermissionErrorRoundTrip(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	start := time.Now()
	WritePermissionError("sess-1", errors.New("line 1\nline 2"))
	if got := ReadPermissionError("sess-1", start); got != "line 1; line 2" {
		t.Fatalf("ReadPermissionError = %q", got)
	}
	if got := ReadPermissionError("sess-1", start.Add(5*time.Second)); got != "" {
		t.Fatalf("stale error returned: %q", got)
	}
	ClearPermissionError("sess-1")
	if got := ReadPermissionError("sess-1", start); got != "" {
		t.Fatalf("cleared error remained: %q", got)
	}
}
func TestClaudeSessionRequiresCurrentRegistration(t *testing.T) {
	root := t.TempDir()
	h := config.Harness{Format: "claude", Stores: []config.Store{{Glob: filepath.Join(root, "projects", "*", "*.jsonl")}}}
	birth := time.Now()
	const id = "12345678-1234-4123-a123-123456789abc"
	if err := os.Mkdir(filepath.Join(root, "sessions"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		pid  int
		at   int64
		want string
	}{{42, birth.UnixMilli(), id}, {41, birth.UnixMilli(), ""}, {42, birth.UnixMilli() - 1, ""}} {
		if err := os.WriteFile(filepath.Join(root, "sessions", "42.json"), fmt.Appendf(nil, `{"pid":%d,"startedAt":%d,"sessionId":%q}`, tc.pid, tc.at, id), 0600); err != nil {
			t.Fatal(err)
		}
		if got := ClaudeSession(h, 42, birth); got != tc.want {
			t.Fatalf("got %q, want %q", got, tc.want)
		}
	}
}
