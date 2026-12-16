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
	shellBin := "/bin/bash"
	if _, err := os.Stat(shellBin); err != nil {
		if z, zErr := exec.LookPath("zsh"); zErr == nil {
			shellBin = z
		} else {
			shellBin = "/bin/sh"
		}
	}
	p0 := tmuxCmd("-f", "/dev/null", "new-session", "-d", "-s", "work", "-n", "dev", "-x", "160", "-y", "48", "-c", workDir, "-P", "-F", "#{pane_id}", shellBin, "--norc")
	p1 := tmuxCmd("split-window", "-h", "-t", p0, "-c", workDir, "-P", "-F", "#{pane_id}", "/bin/sh", "-c", "sleep 30")
	p2 := tmuxCmd("split-window", "-v", "-t", p0, "-c", workDir, "-P", "-F", "#{pane_id}", shellBin, "--norc")
	p3 := tmuxCmd("split-window", "-v", "-t", p1, "-c", workDir, "-P", "-F", "#{pane_id}", shellBin, "--norc")

	time.Sleep(400 * time.Millisecond)
	tmuxCmd("send-keys", "-t", p0, `printf '\033]133;A\007'`, "Enter")
	tmuxCmd("send-keys", "-t", p2, `printf '\033]133;A\007\033]133;C\007'; read -e -p 'answer> ' answer`, "Enter")
	time.Sleep(350 * time.Millisecond)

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
	if len(inv.Panes) != 4 {
		t.Fatalf("expected 4 panes, got %d", len(inv.Panes))
	}
	var pane0, pane1, pane2, pane3 Pane
	for _, p := range inv.Panes {
		switch p.ID {
		case p0:
			pane0 = p
		case p1:
			pane1 = p
		case p2:
			pane2 = p
		case p3:
			pane3 = p
		}
	}

	idle := TmuxIdleShellPanes(inv.Panes)
	if idle[pane1.Target()] {
		t.Fatalf("expected pane1 (%+v running sleep) NOT to be detected as idle shell", pane1)
	}
	if idle[pane2.Target()] {
		t.Fatalf("expected pane2 (%+v running read -e) NOT to be detected as idle shell", pane2)
	}
	if idle[pane3.Target()] {
		t.Fatalf("expected pane3 (%+v without OSC 133 prompt confirmation) NOT to be detected as idle shell", pane3)
	}

	for _, busy := range []Pane{pane1, pane2, pane3} {
		if err := m.RestorePane(busy.Location, busy.ID, busy.PID, AgentPlacement{
			Agent:   "should-fail",
			Dir:     workDir,
			Command: "exec /bin/cat",
		}); err == nil {
			t.Fatalf("expected RestorePane to refuse overwriting unconfirmed/busy pane %s", busy.ID)
		}
	}

	if lpt := tmuxCmd("display-message", "-p", "-t", p0, "#{pane_last_prompt_time}"); lpt == "" {
		t.Skip("tmux build does not expose OSC 133 pane_last_prompt_time")
	}
	if !idle[pane0.Target()] {
		t.Fatalf("expected pane0 (%+v with OSC 133 prompt) to be detected as idle shell", pane0)
	}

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

	panesAfter := strings.Split(tmuxCmd("list-panes", "-t", "work:dev", "-F", "#{pane_id}"), "\n")
	if len(panesAfter) != 4 {
		t.Fatalf("expected 4 panes after in-place restore, got %v", panesAfter)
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
