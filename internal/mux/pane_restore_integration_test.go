//go:build unix

package mux

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTmuxRestorePaneInPlaceIntegration(t *testing.T) {
	if os.Getenv("AX_TEST_TMUX") != "1" {
		t.Skip("AX_TEST_TMUX=1 enables the isolated tmux server")
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	binary, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatal(err)
	}
	socket := fmt.Sprintf("ax-restore-test-%d-%d", os.Getpid(), time.Now().UnixNano())
	tmuxCmd := func(args ...string) string {
		t.Helper()
		out, err := exec.Command(binary, append([]string{"-L", socket}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	t.Cleanup(func() { _ = exec.Command(binary, "-L", socket, "kill-server").Run() })

	workDir := t.TempDir()
	// Start pane 0 as an idle interactive POSIX shell, pane 1 as a busy shell running sleep.
	p0 := tmuxCmd("-f", "/dev/null", "new-session", "-d", "-s", "work", "-n", "dev", "-c", workDir, "-P", "-F", "#{pane_id}", "/bin/sh")
	p1 := tmuxCmd("split-window", "-h", "-t", p0, "-c", workDir, "-P", "-F", "#{pane_id}", "/bin/sh", "-c", "sleep 30")

	// Give the shells a brief moment to spawn their foreground processes.
	time.Sleep(250 * time.Millisecond)

	binDir := t.TempDir()
	proxy := fmt.Sprintf("#!/bin/sh\nexec %q -L %q \"$@\"\n", binary, socket)
	if err := os.WriteFile(filepath.Join(binDir, "tmux"), []byte(proxy), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "absent.toml"))
	t.Setenv("TMUX", "")

	m := tmux{}
	inv, err := m.Inventory()
	if err != nil {
		t.Fatalf("Inventory: %v", err)
	}
	if len(inv.Panes) != 2 {
		t.Fatalf("expected 2 panes, got %d", len(inv.Panes))
	}
	var pane0, pane1 Pane
	for _, p := range inv.Panes {
		if p.ID == p0 {
			pane0 = p
		} else if p.ID == p1 {
			pane1 = p
		}
	}

	idle := TmuxIdleShellPanes(inv.Panes)
	if !idle[pane0.Target()] {
		t.Fatalf("expected pane0 (%+v) to be detected as idle shell", pane0)
	}
	if idle[pane1.Target()] {
		t.Fatalf("expected pane1 (%+v running sleep) NOT to be detected as idle shell", pane1)
	}

	// Attempting RestorePane on busy pane1 must fail safely.
	if err := m.RestorePane(pane1.Location, pane1.ID, pane1.PID, AgentPlacement{
		Agent:   "should-fail",
		Dir:     workDir,
		Command: "exec /bin/cat",
	}); err == nil {
		t.Fatal("expected RestorePane to refuse overwriting busy pane1")
	}

	// Restoring into idle pane0 succeeds in place, preserving pane count = 2.
	if err := m.RestorePane(pane0.Location, pane0.ID, pane0.PID, AgentPlacement{
		Agent:   "sess-restored",
		Dir:     workDir,
		Title:   "restored-agent",
		Harness: "claude",
		Yolo:    true,
		Command: "printf 'AX_RESTORE_OK\\n'; exec /bin/cat",
	}); err != nil {
		t.Fatalf("RestorePane(pane0): %v", err)
	}

	// Verify pane count is still 2 (in-place replacement, no duplicate split).
	panesAfter := strings.Split(tmuxCmd("list-panes", "-t", "work:dev", "-F", "#{pane_id}"), "\n")
	if len(panesAfter) != 2 {
		t.Fatalf("expected 2 panes after in-place restore, got %v", panesAfter)
	}
	// Wait briefly for the respawned process to run its setup + printf.
	deadline := time.Now().Add(3 * time.Second)
	var scrollback string
	for time.Now().Before(deadline) {
		sb, _ := m.ReadScrollback(p0, 50)
		if strings.Contains(sb, "AX_RESTORE_OK") {
			scrollback = sb
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(scrollback, "AX_RESTORE_OK") {
		t.Fatalf("expected restored command output in scrollback, got %q", scrollback)
	}
	if tag := tmuxCmd("show-options", "-pv", "-t", p0, "@ax_session"); tag != "sess-restored" {
		t.Fatalf("@ax_session = %q, want sess-restored", tag)
	}
	if remain := tmuxCmd("show-options", "-pv", "-t", p0, "remain-on-exit"); remain != "on" {
		t.Fatalf("remain-on-exit = %q, want on", remain)
	}

	// Verify persisted LocationHistory recorded the new PaneRecord with Yolo=true.
	recs, err := EditLocationHistory(inv.Scope, nil)
	if err != nil {
		t.Fatalf("EditLocationHistory: %v", err)
	}
	rec := recs[pane0.Location.Key()]
	if len(rec.Panes) != 1 || rec.Panes[0].SessionID != "sess-restored" || !rec.Panes[0].Yolo || rec.Panes[0].Harness != "claude" {
		t.Fatalf("persisted PaneRecord mismatch: %+v", rec)
	}
}
