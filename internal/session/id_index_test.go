package session

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
)

func TestIndexSkipsUnsafeLocalIDs(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	good := filepath.Join(dir, "good.jsonl")
	bad := filepath.Join(dir, "bad.jsonl")
	body := func(id string) string {
		return `{"type":"user","sessionId":"` + id + `","cwd":"/work","timestamp":"2026-12-07T12:00:00Z","message":{"content":"hello"}}` + "\n"
	}
	if err := os.WriteFile(good, []byte(body("good-id")), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte(body("host/secret")), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Harnesses: []config.Harness{{
		Name: "claude", Format: "claude", IDRe: `/(?P<id>[^/]+)\.jsonl$`,
		Glob: config.StringList{filepath.Join(dir, "*.jsonl")},
	}}}
	got := Index(cfg)
	if len(got) != 1 || got[0].ID != "good-id" {
		t.Fatalf("index = %+v, want only good-id", got)
	}
}
