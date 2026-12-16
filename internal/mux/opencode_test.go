package mux

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/live"
)

func TestOpenCodeClientRouteOverridesLaunchIdentity(t *testing.T) {
	pid := os.Getpid()
	if live.ProcessStartedAt(pid).IsZero() {
		t.Skip("requires a verifiable process start time")
	}
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", root)
	dir := filepath.Join(root, "ax", "opencode-tui")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	const original = "ses_original"
	p := Pane{Cmd: "opencode", PID: pid, Tag: original, Start: "opencode --session " + original}
	names := map[string]bool{"opencode": true}
	check := func(want string) {
		t.Helper()
		if got := paneSessionID(p, names, true); got != want {
			t.Fatalf("active OpenCode tab = %q, want %q", got, want)
		}
	}
	check(original) // no plugin: preserve explicit native resume
	if err := live.StartDirect(original, pid, p.Start); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, strconv.Itoa(pid))
	write := func(id string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(id), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(original)
	check(original)
	write("ses_next")
	check("ses_next")
	if _, ok := live.Snapshot()[original]; ok || !live.OpenCodeSessions()["ses_next"] {
		t.Fatal("switch left the old launch active or lost the new route")
	}
	write("") // /new, before the first message
	check("")
	write("ses_bad/other")
	check("")
	write("ses_next")
	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	check("")
	if live.OpenCodeSessions()["ses_next"] {
		t.Fatal("stale TUI heartbeat still live")
	}

	zellijPane := Pane{Cmd: "opencode", PID: 0, Tag: original, Start: "opencode --session " + original}
	write(original)
	if got := paneSessionID(zellijPane, names, true); got != original {
		t.Fatalf("zellij active OpenCode tab = %q, want %q", got, original)
	}
	write("")
	if got := paneSessionID(zellijPane, names, true); got != "" {
		t.Fatalf("zellij OpenCode home screen = %q, want empty", got)
	}
	write("ses_next")
	if got := paneSessionID(zellijPane, names, true); got != "" {
		t.Fatalf("zellij OpenCode switched session = %q, want empty for stale tag", got)
	}
}

func TestOpenCodeShortSessionFlag(t *testing.T) {
	names := map[string]bool{"opencode": true, "codex": true}
	if got := sessionIDFromCmd("opencode -s ses_test", names); got != "ses_test" {
		t.Fatalf("short resume ID: %q", got)
	}
	if got := sessionIDFromCmd("codex -s read-only", names); got != "" {
		t.Fatalf("unrelated sandbox option interpreted as a Session ID: %q", got)
	}
}
