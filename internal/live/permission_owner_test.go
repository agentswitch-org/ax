package live

import (
	"fmt"
	"github.com/agentswitch-org/ax/internal/config"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestNulArgs(t *testing.T) {
	b := []byte("claude\x00--resume\x00with spaces\x00\x00")
	if got := nulArgs(b, 3); !slices.Equal(got, []string{"claude", "--resume", "with spaces"}) {
		t.Fatal(got)
	}
	if got := nulArgs(b, -1); len(got) != 4 || got[3] != "" {
		t.Fatal(got)
	}
	if got := nulArgs(b, 7); got != nil {
		t.Fatal(got)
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
