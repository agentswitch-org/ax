package mux

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
)

func TestTernTargetIdentity(t *testing.T) {
	// The daemon issues 64-bit IDs. Visible tab positions, names and titles
	// can all be equal in different parents and can change during a move.
	s := ternSnapshot{instance: "socket-a"}
	if err := json.Unmarshal([]byte(`{"sessions":[{"id":1,"name":"a","tabs":[{"id":2,"name":"dev","number":1,"blocks":[{"id":3,"live":true,"focused":true}]}]},{"id":4294967297,"name":"b","tabs":[{"id":4294967298,"name":"dev","number":1,"blocks":[{"id":9007199254740993,"live":true,"focused":true}]}]}]}`), &s); err != nil {
		t.Fatal(err)
	}
	target, _, err := s.find("socket-a-9007199254740993")
	if err != nil {
		t.Fatal(err)
	}
	target.Window = "old"
	_, tab, err := s.lookup(target)
	if err != nil {
		t.Fatal(err)
	}
	if id, err := tab.anchor(); err != nil || id != "9007199254740993" {
		t.Fatal(id, err)
	}
	other := target
	other.SessionID = "1"
	if _, _, err = s.lookup(other); err == nil {
		t.Fatal("accepted the right tab in the wrong parent")
	}
	tab.Blocks[0].Hibernated = true
	if _, err := tab.anchor(); err == nil {
		t.Fatal("selected hibernated block")
	}
	s.instance = "socket-b"
	if _, _, err = s.lookup(target); err == nil {
		t.Fatal("followed recycled tab ID")
	}
	if _, _, err = s.find("socket-a-3"); err == nil {
		t.Fatal("followed recycled block ID")
	}
}

func TestTernCallerScope(t *testing.T) {
	for _, k := range []string{"TMUX", "ZELLIJ", "HERDR_SOCKET", "HC_TERMINAL_ID", "TERN_PANE_SOCKET"} {
		t.Setenv(k, "")
	}
	t.Setenv("TERM_PROGRAM", "tern")
	t.Setenv("TERN_PANE", "3")
	t.Setenv("TERN_WINDOW_KEY", "")
	if New("tern").Active() {
		t.Fatal("Tern without a scoped socket")
	}
	t.Setenv("TERN_PANE_SOCKET", t.TempDir()+"/daemon.sock")
	m := currentTern()
	if !m.Active() {
		t.Fatal("first window not recognized")
	}
	t.Setenv("TERN_WINDOW_KEY", "2")
	if m.Active() || m.scope() == currentTern().scope() {
		t.Fatal("Tern windows share routing state")
	}
	t.Setenv("TERN_PANE", "@focused")
	if currentTern().Active() {
		t.Fatal("relative selector recognized as caller ID")
	}
}

func TestTernForegroundOMPAndPi(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Tern integration is Unix-only")
	}
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", root)
	t.Setenv("XDG_CONFIG_HOME", root)
	for _, k := range []string{"TMUX", "ZELLIJ", "HERDR_SOCKET", "HC_TERMINAL_ID"} {
		t.Setenv(k, "")
	}
	pid := os.Getpid()
	ternBin := filepath.Join(root, "fake-tern")
	script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = process ]; then printf '{\"pane\":3,\"group\":%d}\\n'; exit 0; fi\nexit 1\n", pid)
	if err := os.WriteFile(ternBin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TERM_PROGRAM", "tern")
	t.Setenv("TERN_PANE", "3")
	t.Setenv("TERN_WINDOW_KEY", "")
	t.Setenv("TERN_PANE_SOCKET", filepath.Join(root, "daemon.sock"))
	t.Setenv("TERN_EXE", ternBin)

	cfg := config.Default()
	names := cfg.HarnessNames()
	oldArgv := processArgvFn
	t.Cleanup(func() { processArgvFn = oldArgv })
	registered := map[int]ternOwner{
		pid: {id: "10000000-0000-4000-8000-000000000099", entry: live.Entry{PID: pid, Cmd: "omp --session-id 10000000-0000-4000-8000-000000000099"}},
	}

	inspect := func(argv []string) Pane {
		processArgvFn = func(got int) []string {
			if got == pid {
				return argv
			}
			return nil
		}
		p := Pane{ID: "tern:fixture-3", Location: Location{Instance: "tern:fixture", SessionID: "1", WindowID: "2"}}
		currentTern().foreground(context.Background(), "3", &p, cfg, names, registered)
		return p
	}

	// Direct omp binary sets Agent="omp" from live foreground observation without tagging.
	p := inspect([]string{"/opt/homebrew/bin/omp", "--session-id", "10000000-0000-4000-8000-000000000099"})
	if p.PID != pid || p.Cmd != "omp" || p.Agent != "omp" || p.Tag != "" {
		t.Fatalf("direct omp foreground = %+v", p)
	}

	// Interpreter-wrapped omp resolves to Agent="omp" without tagging.
	p = inspect([]string{"bun", "/usr/local/bin/omp", "--session-id", "10000000-0000-4000-8000-000000000099"})
	if p.PID != pid || p.Cmd != "omp" || p.Agent != "omp" || p.Tag != "" {
		t.Fatalf("interpreter omp foreground = %+v", p)
	}

	// Replaced foreground process or shell must never carry omp identity or stale tag.
	for _, argv := range [][]string{{"-zsh"}, {"cat", "file.txt"}} {
		p = inspect(argv)
		if p.Agent != "" || p.Tag != "" || IsOMPPane(p) {
			t.Fatalf("replacement %v leaked omp identity: %+v", argv, p)
		}
	}

	// Interpreter-wrapped Pi resolves Cmd="pi" for PiRoute identification.
	p = inspect([]string{"node", "/usr/local/bin/pi", "--session-id", "10000000-0000-4000-8000-000000000088"})
	if p.PID != pid || p.Cmd != "pi" || !IsPiPaneForConfig(p, names, cfg.Harnesses) {
		t.Fatalf("interpreter pi foreground = %+v", p)
	}
}

func TestTernFocusSessionSafety(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Tern integration is Unix-only")
	}
	root := t.TempDir()
	for _, k := range []string{"TMUX", "ZELLIJ", "HERDR_SOCKET", "HC_TERMINAL_ID"} {
		t.Setenv(k, "")
	}
	t.Setenv("TERM_PROGRAM", "tern")
	t.Setenv("TERN_PANE", "3")
	t.Setenv("TERN_WINDOW_KEY", "win-1")
	t.Setenv("TERN_PANE_SOCKET", filepath.Join(root, "daemon.sock"))
	tm := currentTern()

	stub := &stubCompositeMux{active: true}
	// Native Tern target delegates directly to m.Focus without tmux viewer lookup.
	if err := FocusSession(stub, nil, "tern::tern:abc-1-3"); err != nil {
		t.Fatalf("native Tern focus failed: %v", err)
	}
	if len(stub.focused) != 1 || stub.focused[0] != "tern::tern:abc-1-3" {
		t.Fatalf("focused = %v", stub.focused)
	}

	loc := Location{Instance: "tmux::100:200", SessionID: "$1", WindowID: "@2", Session: "work", Window: "dev"}
	baseInv := func(p Pane) *Inventory {
		return &Inventory{
			Scope:        "composite:tern+tmux",
			memberScopes: map[string]string{"tern": tm.scope(), "tmux": "tmux:/tmp/tmux-test.sock"},
			Windows:      map[string]LocationRecord{loc.Key(): {Location: loc}},
			Panes:        []Pane{p},
		}
	}
	// Reject stale Tern scope, invalid tmux IDs, dead panes, shells, locked Codex, missing rootPID.
	if err := FocusSession(stub, nil, "tmux::%5"); err == nil {
		t.Fatal("accepted tmux target without inventory")
	}
	if err := FocusSession(stub, &Inventory{Scope: "composite:tern+tmux", memberScopes: map[string]string{"tern": "tern:other"}}, "tmux::%5"); err == nil {
		t.Fatal("accepted tmux target with mismatched Tern window scope")
	}
	for _, tc := range []struct {
		name   string
		target string
		pane   Pane
	}{
		{"invalid id", "tmux::notapane", Pane{ID: "tmux::notapane", Location: loc, Cmd: "omp", rootPID: 42}},
		{"dead pane", "tmux::%5", Pane{ID: "tmux::%5", Location: loc, Cmd: "omp", Dead: true, rootPID: 42}},
		{"shell pane", "tmux::%5", Pane{ID: "tmux::%5", Location: loc, Cmd: "zsh", rootPID: 42}},
		{"codex elsewhere", "tmux::%5", Pane{ID: "tmux::%5", Location: loc, Cmd: "codex", CodexOpenElsewhere: true, rootPID: 42}},
		{"missing root pid", "tmux::%5", Pane{ID: "tmux::%5", Location: loc, Cmd: "omp", rootPID: 0}},
		{"missing pane", "tmux::%9", Pane{ID: "tmux::%5", Location: loc, Cmd: "omp", rootPID: 42}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := FocusSession(stub, baseInv(tc.pane), tc.target); err == nil {
				t.Fatalf("accepted unsafe tmux viewer target %s", tc.name)
			}
		})
	}

	viewerPane := Pane{
		ID:       "%5",
		rootPID:  4242,
		Cmd:      "resolved-not-used",
		rawCmd:   "omp",
		Tag:      "sess-1",
		Location: Location{Instance: "100:200", SessionID: "$1", WindowID: "@2"},
	}
	args := ternViewerArgs("/tmp/tmux-test.sock", viewerPane)
	if len(args) != 10 || args[7] != ternViewerCondition(viewerPane) {
		t.Fatalf("unexpected ternViewerArgs shape: %q", args)
	}
	cond, commands := args[7], args[8]
	for _, want := range []string{
		"#{==:#{pane_dead},0}",
		"#{==:#{pane_pid},4242}",
		"#{!=:#{pane_current_command},zsh}",
		"#{==:#{pane_current_command},omp}",
		"#{==:#{@ax_session},sess-1}",
		"#{==:#{session_id},$1}",
		"#{==:#{window_id},@2}",
		"#{==:#{pid}:#{start_time} #{pane_id} #{synchronize-panes},100:200 %5 0}",
	} {
		if !strings.Contains(cond, want) {
			t.Fatalf("ternViewerCondition missing %q in %q", want, cond)
		}
	}
	if strings.Contains(cond, "resolved-not-used") {
		t.Fatalf("ternViewerCondition used Cmd instead of rawCmd: %q", cond)
	}
	joined := strings.Join(args[:7], " ")
	if joined != "-N -S /tmp/tmux-test.sock if-shell -F -t $1:@2.%5" {
		t.Fatalf("unexpected tmux target prefix: %q", joined)
	}
	for _, want := range []string{
		"new-session -E -f ignore-size -t $1 -s " + ternViewerPrefix,
		"destroy-unattached on",
		"@ax_viewer 1",
		"status off",
		"select-window -t " + ternViewerPrefix,
		"select-pane -Z -t " + ternViewerPrefix,
		":@2.%5",
	} {
		if !strings.Contains(commands, want) {
			t.Fatalf("ternViewerArgs commands missing %q in %q", want, commands)
		}
	}
}
