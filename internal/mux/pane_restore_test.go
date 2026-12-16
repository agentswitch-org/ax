package mux

import (
	"testing"
	"time"
)

func TestRememberLocationsCrashSafePaneOccupancy(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	scope := "tmux:/tmp/test-crash.sock"
	now := time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC)

	w1 := Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "ax"}
	w2 := Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@2", Window: "api"}

	// 1. Complete snapshot on Instance 100 with two windows and three active panes.
	inv1 := Inventory{
		Scope:    scope,
		Complete: true,
		Windows:  map[string]LocationRecord{},
	}
	inv1.RecordPaneBinding(Pane{Location: w1, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: "/repo/ax", Title: "claude"}, "sess-1", "claude", true, now)
	inv1.RecordPaneBinding(Pane{Location: w1, WindowIndex: 1, PaneIndex: 1, ID: "%2", Cwd: "/repo/ax", Title: "codex"}, "sess-2", "codex", false, now)
	inv1.RecordPaneBinding(Pane{Location: w2, WindowIndex: 2, PaneIndex: 0, ID: "%3", Cwd: "/repo/api", Title: "pi"}, "sess-3", "pi", false, now)

	if _, err := RememberLocations(inv1); err != nil {
		t.Fatalf("RememberLocations(inv1): %v", err)
	}

	// 2. Clean exit of sess-2 in w1 and clean close of w2 on the SAME Instance 100.
	inv2 := Inventory{
		Scope:    scope,
		Complete: true,
		Windows:  map[string]LocationRecord{},
	}
	inv2.RecordPaneBinding(Pane{Location: w1, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: "/repo/ax", Title: "claude"}, "sess-1", "claude", true, now.Add(time.Minute))
	if _, err := RememberLocations(inv2); err != nil {
		t.Fatalf("RememberLocations(inv2): %v", err)
	}
	disk, err := EditLocationHistory(scope, nil)
	if err != nil {
		t.Fatalf("EditLocationHistory: %v", err)
	}
	if got := disk[w1.Key()].Panes; len(got) != 1 || got[0].SessionID != "sess-1" || !got[0].Yolo {
		t.Fatalf("w1 panes after clean exit = %+v, want only sess-1(yolo=true)", got)
	}
	if got := disk[w2.Key()].Panes; len(got) != 0 {
		t.Fatalf("w2 panes after clean window close on same instance = %+v, want empty", got)
	}
	// Agents/Latest history on w2 must still be retained for `o` history view.
	if len(disk[w2.Key()].Agents) != 1 || disk[w2.Key()].Agents[0] != "sess-3" {
		t.Fatalf("w2 history lost after clean close: %+v", disk[w2.Key()])
	}

	// 3. Server 100 crashes; new server 200 starts via tmux-resurrect with empty shells.
	w1New := Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@0", Window: "ax"}
	invAfterReboot := Inventory{
		Scope:    scope,
		Complete: true,
		Windows: map[string]LocationRecord{
			w1New.Key(): {Location: w1New, WindowIndex: 1, Dirs: []string{"/repo/ax"}},
		},
	}
	if _, err := RememberLocations(invAfterReboot); err != nil {
		t.Fatalf("RememberLocations(invAfterReboot): %v", err)
	}

	diskAfter, err := EditLocationHistory(scope, nil)
	if err != nil {
		t.Fatalf("EditLocationHistory after reboot: %v", err)
	}
	if got := diskAfter[w1.Key()].Panes; len(got) != 1 || got[0].SessionID != "sess-1" || !got[0].Yolo {
		t.Fatalf("prior instance crash snapshot clobbered after reboot: %+v", got)
	}
}

func TestRememberCompositePreservesPaneRecords(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	now := time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC)

	rawLoc := Location{Instance: "100:1700000100", SessionID: "$1", Session: "dev", WindowID: "@3", Window: "main"}
	wrapped := wrapCompositeLocation("tmux", rawLoc)
	inv := Inventory{
		Scope:          "composite:tmux+herdr",
		Complete:       true,
		memberScopes:   map[string]string{"tmux": "tmux:/tmp/comp.sock"},
		memberComplete: map[string]bool{"tmux": true},
		Windows:        map[string]LocationRecord{},
	}
	inv.RecordPaneBinding(Pane{
		Location:    wrapped,
		WindowIndex: 3,
		PaneIndex:   2,
		ID:          wrapComposite("tmux", "%9"),
		Cwd:         "/src/app",
		Title:       "codex",
	}, "sess-comp", "codex", true, now)

	if _, err := RememberLocations(inv); err != nil {
		t.Fatalf("RememberLocations composite: %v", err)
	}
	// On native tmux disk scope, PaneID should be unwrapped ("%9").
	native, err := EditLocationHistory("tmux:/tmp/comp.sock", nil)
	if err != nil {
		t.Fatalf("EditLocationHistory native: %v", err)
	}
	rec := native[rawLoc.Key()]
	if len(rec.Panes) != 1 || rec.Panes[0].PaneID != "%9" || rec.Panes[0].PaneIndex != 2 || !rec.Panes[0].Yolo || rec.WindowIndex != 3 {
		t.Fatalf("native pane record mismatch: %+v", rec)
	}

	// Reading back via composite scope wraps PaneID again ("tmux::%9").
	combined, err := EditLocationHistory(inv.Scope, nil)
	if err != nil {
		t.Fatalf("EditLocationHistory composite: %v", err)
	}
	crec := combined[wrapped.Key()]
	if len(crec.Panes) != 1 || crec.Panes[0].PaneID != "tmux::%9" || crec.Panes[0].SessionID != "sess-comp" {
		t.Fatalf("composite pane record mismatch: %+v", crec)
	}
}

func TestTTYShellIdleAndParseTmuxInstanceTime(t *testing.T) {
	if !ttyShellIdle([]ttyProc{{pid: 42, ppid: 1, pgid: 42, tpgid: 42, stat: "Ss+", args: "-zsh"}}, 42) {
		t.Fatal("expected single sleeping interactive shell owning tpgid to be idle")
	}
	if !ttyShellIdle([]ttyProc{{pid: 42, ppid: 1, pgid: 42, tpgid: 42, stat: "Is+", args: "/bin/bash --login"}}, 42) {
		t.Fatal("expected login bash shell to be idle")
	}
	if ttyShellIdle([]ttyProc{{pid: 42, ppid: 1, pgid: 42, tpgid: 42, stat: "Rs+", args: "-zsh"}}, 42) {
		t.Fatal("expected running shell loop to be busy")
	}
	if ttyShellIdle([]ttyProc{{pid: 42, ppid: 1, pgid: 42, tpgid: 42, stat: "Ss+", args: "/bin/sh -c read x"}}, 42) {
		t.Fatal("expected non-interactive -c shell to be busy")
	}
	if ttyShellIdle([]ttyProc{
		{pid: 42, ppid: 1, pgid: 42, tpgid: 99, stat: "Ss", args: "-zsh"},
		{pid: 99, ppid: 42, pgid: 99, tpgid: 99, stat: "S+", args: "sleep 30"},
	}, 42) {
		t.Fatal("expected shell with active child process to be busy")
	}
	if ttyShellIdle([]ttyProc{
		{pid: 42, ppid: 1, pgid: 42, tpgid: 42, stat: "Ss+", args: "-zsh"},
		{pid: 77, ppid: 42, pgid: 77, tpgid: 42, stat: "S", args: "sleep 30"},
	}, 42) {
		t.Fatal("expected shell with background child process to be busy")
	}
	if ttyShellIdle(nil, 42) {
		t.Fatal("expected empty tty proc list to not claim idle")
	}

	if got := ParseTmuxInstanceTime("3021:1797268688"); got != 1797268688 {
		t.Fatalf("ParseTmuxInstanceTime plain = %d, want 1797268688", got)
	}
	if got := ParseTmuxInstanceTime("tmux::3021:1797268688"); got != 1797268688 {
		t.Fatalf("ParseTmuxInstanceTime composite = %d, want 1797268688", got)
	}
	if got := ParseTmuxInstanceTime("not-a-tmux-instance"); got != 0 {
		t.Fatalf("ParseTmuxInstanceTime invalid = %d, want 0", got)
	}

	if !tmuxPromptConfirmed("1700000100", "0", "", "", "0", "0", "0") {
		t.Fatal("expected initial OSC 133 prompt to be confirmed")
	}
	if !tmuxPromptConfirmed("1700000105", "0", "1700000101", "1700000104", "0", "0", "0") {
		t.Fatal("expected post-command OSC 133 prompt to be confirmed")
	}
	if tmuxPromptConfirmed("", "0", "", "", "0", "0", "0") {
		t.Fatal("expected missing OSC 133 prompt time to be unconfirmed")
	}
	if tmuxPromptConfirmed("1700000100", "1", "1700000101", "", "0", "0", "0") {
		t.Fatal("expected running command (133;C) to be unconfirmed")
	}
	if tmuxPromptConfirmed("1700000100", "0", "1700000101", "1700000102", "0", "0", "0") {
		t.Fatal("expected prompt older than command end to be unconfirmed")
	}
	if tmuxPromptConfirmed("1700000105", "0", "", "", "1", "0", "0") {
		t.Fatal("expected copy-mode pane to be unconfirmed")
	}
	if tmuxPromptConfirmed("1700000105", "0", "", "", "0", "1", "0") {
		t.Fatal("expected alternate screen pane to be unconfirmed")
	}
}
