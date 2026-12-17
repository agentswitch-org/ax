//go:build unix

package mux

import (
	"errors"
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
		shellBin = "/bin/sh"
	}
	p0 := tmuxCmd("-f", "/dev/null", "new-session", "-d", "-s", "work", "-n", "dev", "-x", "160", "-y", "48", "-c", workDir, "-P", "-F", "#{pane_id}", "/bin/sh", "-c", "sleep 30")
	tmuxCmd("set-option", "-p", "-t", p0, "remain-on-exit", "on")
	tmuxCmd("respawn-pane", "-k", "-t", p0, "/bin/sh", "-c", "exit 0")
	p1 := tmuxCmd("split-window", "-h", "-t", p0, "-c", workDir, "-P", "-F", "#{pane_id}", "/bin/sh", "-c", "sleep 30")
	p2 := tmuxCmd("split-window", "-v", "-t", p0, "-c", workDir, "-P", "-F", "#{pane_id}", shellBin, "--norc")
	p3 := tmuxCmd("split-window", "-v", "-t", p1, "-c", workDir, "-P", "-F", "#{pane_id}", shellBin, "--norc")

	time.Sleep(400 * time.Millisecond)
	tmuxCmd("send-keys", "-t", p2, `read -e -p 'answer> ' answer`, "Enter")
	time.Sleep(300 * time.Millisecond)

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
	if len(inv.Panes) != 3 || len(inv.DeadPanes) != 1 || inv.DeadPanes[0].ID != p0 {
		t.Fatalf("expected 3 live panes and 1 dead pane (%s), got live=%d dead=%+v", p0, len(inv.Panes), inv.DeadPanes)
	}
	pane0 := inv.DeadPanes[0]
	var pane1, pane2, pane3 Pane
	for _, p := range inv.Panes {
		switch p.ID {
		case p1:
			pane1 = p
		case p2:
			pane2 = p
		case p3:
			pane3 = p
		}
	}

	for _, livePane := range []Pane{pane1, pane2, pane3} {
		if err := m.RestorePane(livePane.Location, livePane.ID, livePane.PID, AgentPlacement{
			Agent:   "should-fail",
			Dir:     workDir,
			Command: "exec /bin/cat",
		}); err == nil {
			t.Fatalf("expected RestorePane to refuse overwriting live pane %s", livePane.ID)
		}
	}

	movedDst := pane0.Location
	movedDst.WindowID = "@999"
	if err := m.RestorePane(movedDst, pane0.ID, pane0.PID, AgentPlacement{
		Agent:   "wrong-window",
		Dir:     workDir,
		Command: "exec /bin/cat",
	}); err == nil {
		t.Fatal("expected RestorePane to atomically reject moved/mismatched WindowID")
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

	wrongInst := pane0.Location
	wrongInst.Instance = "999999:1000000000"
	if err := m.RestoreSplit(wrongInst, AgentPlacement{
		Agent:   "sess-split-bad",
		Dir:     workDir,
		Command: "exec /bin/cat",
	}); err == nil {
		t.Fatal("expected RestoreSplit to atomically reject replacement server Instance")
	}

	if err := m.RestoreSplit(pane0.Location, AgentPlacement{
		Agent:   "sess-split-ok",
		Dir:     workDir,
		Title:   "split-agent",
		Harness: "codex",
		Command: "printf 'AX_SPLIT_OK\\n'; exec /bin/cat",
	}); err != nil {
		t.Fatalf("RestoreSplit(pane0.Location): %v", err)
	}
	panesAfterSplit := strings.Split(tmuxCmd("list-panes", "-t", "work:dev", "-F", "#{pane_id}"), "\n")
	if len(panesAfterSplit) != 5 {
		t.Fatalf("expected 5 panes after atomic RestoreSplit, got %v", panesAfterSplit)
	}
	if err := m.RestoreSplit(pane0.Location, AgentPlacement{
		Agent:   "sess-split-ok",
		Dir:     workDir,
		Title:   "split-agent",
		Harness: "codex",
		Command: "printf 'AX_SPLIT_DUP\\n'; exec /bin/cat",
	}); !errors.Is(err, ErrAlreadyLive) {
		t.Fatalf("duplicate RestoreSplit(sess-split-ok) err = %v, want ErrAlreadyLive", err)
	}
	panesAfterDup := strings.Split(tmuxCmd("list-panes", "-t", "work:dev", "-F", "#{pane_id}"), "\n")
	if len(panesAfterDup) != 5 {
		t.Fatalf("expected duplicate RestoreSplit not to create a second pane, got %v", panesAfterDup)
	}
	if sockPath := strings.TrimPrefix(inv.Scope, "tmux:"); sockPath != "" {
		if gotEmpty, gotSock := resolvedTmuxRestoreLockPath(""), resolvedTmuxRestoreLockPath(sockPath); gotEmpty != gotSock {
			t.Fatalf("restore lock paths diverged with TMUX unset: %q vs %q", gotEmpty, gotSock)
		}
	}

	tmuxCmd("new-session", "-d", "-s", "other", "/bin/sh", "-c", "sleep 30")
	tmuxCmd("link-window", "-s", pane0.Location.SessionID+":"+pane0.Location.WindowID, "-t", "other:")
	if err := m.RestoreSplit(pane0.Location, AgentPlacement{
		Agent:   "sess-linked-split",
		Dir:     workDir,
		Title:   "linked-agent",
		Harness: "codex",
		Command: "printf 'AX_LINKED_OK\\n'; exec /bin/cat",
	}); err != nil {
		t.Fatalf("RestoreSplit on linked window: %v", err)
	}
	panesAfterLink := strings.Split(tmuxCmd("list-panes", "-t", "work:dev", "-F", "#{pane_id}"), "\n")
	if len(panesAfterLink) != 6 {
		t.Fatalf("expected 6 panes after linked-window RestoreSplit, got %v", panesAfterLink)
	}
}
