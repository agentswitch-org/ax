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

func TestExecPiLaunchPreservesServiceIdentity(t *testing.T) {
	const id = "12345678-1234-4321-9876-000000000001"
	t.Setenv("AX_SESSION_ID", id)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TMUX", "fixture")
	for _, key := range []string{"ZELLIJ", "HERDR_PANE_ID", "HERDR_ACTIVE_PANE_ID", "HC_TERMINAL_ID", "TERN_PANE", "TERN_PANE_SOCKET", "TERM_PROGRAM"} {
		t.Setenv(key, "")
	}
	old := execNativeFn
	t.Cleanup(func() { execNativeFn = old })
	calls := 0
	execNativeFn = func(got string, plan nativeCommand) error {
		calls++
		want := []string{"pi", "--session-id", id, "--extension", filepath.Join(os.Getenv("XDG_STATE_HOME"), "ax", "pi-tui", "route.ts"), "--model", "test model", "-e", "user.ts"}
		argv := plannedArgv(t, plan, true)
		if plan.Managed() {
			// The supervised child installs the extension, never the viewer.
			want = slices.Delete(want, 3, 5)
		}
		if got != id || !slices.Equal(argv, want) {
			t.Fatalf("Pi launch = %q %q, want %q %q", got, plan.Argv, id, want)
		}
		return nil
	}
	if err := ExecPiLaunch([]string{id, "--model", "test model", "-e", "user.ts"}); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{nil, {"12345678-1234-4321-9876-000000000002"}, {id, "--session=other"}, {id, "--no-extensions"}} {
		if err := ExecPiLaunch(args); err == nil {
			t.Fatalf("accepted invalid launch: %v", args)
		}
	}
	if calls != 1 {
		t.Fatalf("executed Pi %d times, want once", calls)
	}
}

func TestPreparePiRoute(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state with spaces")
	t.Setenv("XDG_STATE_HOME", root)
	t.Setenv("TMUX", "fixture")
	for _, key := range []string{"ZELLIJ", "HERDR_PANE_ID", "HERDR_ACTIVE_PANE_ID", "HC_TERMINAL_ID", "TERN_PANE", "TERN_PANE_SOCKET", "TERM_PROGRAM"} {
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
	t.Setenv("TERM_PROGRAM", "tern")
	t.Setenv("TERN_PANE", "3")
	t.Setenv("TERN_PANE_SOCKET", filepath.Join(root, "daemon.sock"))
	if got := prepare("pi", "--session-id", "new"); !slices.Equal(got, []string{"pi", "--session-id", "new", "--extension", path}) {
		t.Fatalf("Tern Pi route = %q", got)
	}
	t.Setenv("TERM_PROGRAM", "rex")
	t.Setenv("REX_BLOCK", "block:12345678-1234-4321-9876-000000000001")
	if got := prepare("pi", "--session-id", "new"); !slices.Equal(got, []string{"pi", "--session-id", "new", "--extension", path}) {
		t.Fatalf("Rex Pi route = %q", got)
	}
}
