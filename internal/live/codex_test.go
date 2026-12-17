package live

import (
	"github.com/agentswitch-org/ax/internal/config"
	"path/filepath"
	"testing"
)

func TestCodexFileOwnerRequiresBothHandles(t *testing.T) {
	root := t.TempDir()
	const id = "01a26931-327c-79f2-8e36-31915f0a477d"
	h := config.Harness{Format: "codex", Stores: []config.Store{{Glob: filepath.Join(root, "sessions", "*", "*", "*", "rollout-*.jsonl")}}}
	r := filepath.Join(root, "sessions", "2026", "12", "12", "rollout-date-"+id+".jsonl")
	l := filepath.Join(root, "thread-writer-locks", id+".lock")
	for _, tc := range []struct {
		paths []string
		want  string
	}{{[]string{l, r}, id}, {[]string{r}, ""}, {[]string{l}, ""}, {[]string{r, filepath.Join(root, "elsewhere", "thread-writer-locks", id+".lock")}, ""}, {[]string{l, r, filepath.Join(root, "thread-writer-locks", "other.lock")}, ""}} {
		if got := codexFileOwner(h, tc.paths); got != tc.want {
			t.Fatalf("%v: %q", tc, got)
		}
	}

	alias := config.Harness{Name: "cx", Format: "codex", Launch: "cx", Stores: h.Stores}
	batch := map[int]ProcOpenFiles{4242: {Comm: "cx", Files: []string{l, r}}}
	if got := CodexOwnedSessionFromBatch(alias, 4242, batch); got != id {
		t.Fatalf("expected Codex alias cx comm to pass FD verification, got %q", got)
	}
	if got := CodexOwnedSessionFromBatch(alias, 4242, map[int]ProcOpenFiles{4242: {Comm: "vim", Files: []string{l, r}}}); got != "" {
		t.Fatalf("expected unrelated comm vim to be rejected, got %q", got)
	}
	if got := codexOwnedSessionFromMap(alias, 4242, nil); got != "" {
		t.Fatalf("expected nil batch map to return empty without recursing, got %q", got)
	}
	if got := CodexOwnedSessionFromBatch(alias, 99999999, nil); got != "" {
		t.Fatalf("expected nil batch for nonexistent PID to return empty without recursing, got %q", got)
	}
}
