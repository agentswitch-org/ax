//go:build unix

package app

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
)

func TestPreparePiRoute(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state with spaces")
	t.Setenv("XDG_STATE_HOME", root)
	t.Setenv("TMUX", "fixture")
	for _, key := range []string{"ZELLIJ", "HERDR_PANE_ID", "HERDR_ACTIVE_PANE_ID", "HC_TERMINAL_ID"} {
		t.Setenv(key, "")
	}
	h := config.Harness{Format: "pi"}
	prepare := func(args ...string) []string {
		p := nativeCommand{Argv: slices.Clone(args)}
		preparePiRoute(h, "new", "session with spaces.jsonl", &p)
		return p.Argv
	}
	path := filepath.Join(root, "ax", "pi-tui", "route.ts")
	if got := prepare("pi", "--session-id", "new", "-e", "mine.ts", "hello"); !slices.Equal(got, []string{"pi", "--session-id", "new", "--extension", path, "-e", "mine.ts", "hello"}) {
		t.Fatal(got)
	}
	if got := prepare("pi", "--session", "session with spaces.jsonl"); !slices.Equal(got, []string{"pi", "--session", "session with spaces.jsonl", "--extension", path}) {
		t.Fatal(got)
	}
	if data, err := os.ReadFile(path); err != nil || !bytes.Equal(data, piRouteExtension) {
		t.Fatalf("missing or changed extension: %v", err)
	}
	unchanged := func(args ...string) {
		t.Helper()
		if got := prepare(args...); !slices.Equal(got, args) {
			t.Fatalf("modified %q to %q", args, got)
		}
	}
	for _, arg := range []string{"--no-extensions", "-ne", "--print", "--no-session", "--mode", "--session", "--session-id", "-r"} {
		unchanged("pi", "--session-id", "new", arg)
	}
	unchanged("pi", "--session", "different.jsonl")
	unchanged("wrapper", "--session-id", "new")
	unchanged("pi", "--session-id", "other")
	t.Setenv("TMUX", "")
	unchanged("pi", "--session-id", "new")
}
