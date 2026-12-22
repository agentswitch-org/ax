//go:build unix

package mux

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
)

func TestTernSSHExecTransition(t *testing.T) {
	dir := t.TempDir()
	tm := ternMux{socket: filepath.Join(dir, "isolated.sock"), exe: filepath.Join(dir, "tern")}
	if err := os.WriteFile(tm.exe, []byte(`#!/bin/sh
[ "$1" = process ] || exit 1
echo '{"pane":5,"group":123}'
`), 0700); err != nil {
		t.Fatal(err)
	}
	original := processArgvFn
	t.Cleanup(func() { processArgvFn = original })
	ssh := []string{"ssh", "-t", "box", "'ax'", "'attach'", "'chat'"}
	launch := append([]string{"/usr/bin/env", "TERM=xterm-256color"}, ssh...)
	for _, tc := range []struct {
		name string
		next []string
		want bool
	}{
		{"exec ssh", ssh, true},
		{"wrong endpoint", []string{"ssh", "-t", "other", "'ax'", "'attach'", "'chat'"}, false},
		{"wrong Session", []string{"ssh", "-t", "box", "'ax'", "'attach'", "'chat2'"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := true
			processArgvFn = func(int) []string {
				if first {
					first = false
					return launch
				}
				return tc.next
			}
			pid, err := tm.waitSSHProcess("5", launch, ssh)
			if (err == nil) != tc.want || tc.want && pid != 123 {
				t.Fatalf("SSH ownership after env exec: pid=%d err=%v", pid, err)
			}
		})
	}
}

func TestTernCheckedInput(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	// Keep the Unix socket name short even on macOS runners.
	ln, err := net.Listen("unix", "tern.sock")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	for _, k := range []string{"TMUX", "ZELLIJ", "HERDR_SOCKET", "HC_TERMINAL_ID", "AX_ORIGIN_TERN_PANE", "AX_CONFIG"} {
		t.Setenv(k, "")
	}
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("TERM_PROGRAM", "tern")
	t.Setenv("TERN_PANE_SOCKET", filepath.Join(dir, "tern.sock"))
	t.Setenv("TERN_PANE", "3")
	t.Setenv("TERN_WINDOW_KEY", "win")
	t.Setenv("TERN_EXE", filepath.Join(dir, "tern"))
	const script = `#!/bin/sh
set -eu
[ "$2 $3 $4" = "--window win --json" ]
case "$1" in
ls) echo '{"sessions":[{"id":1,"name":"fixture","tabs":[{"id":2,"name":"tab","blocks":[{"id":3,"live":true},{"id":4,"live":true}]}]}],"detached":[]}' ;;
process) echo "{\"pane\":$5,\"group\":$5}" ;;
send|close)
  [ "$5" = 4 ]
  verb=$1
  shift 4
  printf '%s\000' "$verb" "$@" >> actions
  echo '{"block":4}' ;;
*) exit 1 ;;
esac
`
	if err := os.WriteFile(os.Getenv("TERN_EXE"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	old := processArgvFn
	t.Cleanup(func() { processArgvFn = old })
	processArgvFn = func(pid int) []string { return []string{"claude"} }
	paneIdentifierMu.Lock()
	previous := paneIdentifier
	paneIdentifierMu.Unlock()
	t.Cleanup(func() { SetPaneIdentifier(previous) })
	owner := "session-1"
	SetPaneIdentifier(func(panes []Pane, _ []config.Harness) {
		for i := range panes {
			if panes[i].PID == 4 {
				panes[i].SessionID = owner
			}
		}
	})
	tm := currentTern()
	inst, err := tm.instance()
	if err != nil {
		t.Fatal(err)
	}
	m := newCompositeMembers([]compositeMember{{name: "tern", backend: tm}})
	target := "tern::" + inst + "-4"
	verify := func(p Pane) error {
		if p.ID != target || p.SessionID != "session-1" {
			return fmt.Errorf("wrong Session %q on %q", p.SessionID, p.ID)
		}
		return nil
	}
	const literal = "--help\n  indented '$x'  \n"
	if err := m.SendChecked(target, owner, literal, false, verify); err != nil {
		t.Fatal(err)
	}
	if err := m.SendChecked(target, owner, "--window", true, verify); err != nil {
		t.Fatal(err)
	}
	if err := m.InterruptChecked(target, owner, verify); err != nil {
		t.Fatal(err)
	}
	if err := CloseChecked(m, target, owner, verify); err != nil {
		t.Fatal(err)
	}
	if err := m.SendChecked(target, owner, "staged", true, func(p Pane) error {
		owner = "session-2"
		return verify(p)
	}); !errors.Is(err, ErrTextStaged) {
		t.Fatalf("switch between paste and enter: %v", err)
	}
	if m.SendChecked(target, "session-1", "stale", true, nil) == nil || m.InterruptChecked(target, "session-1", nil) == nil || CloseChecked(m, target, "session-1", verify) == nil {
		t.Fatal("acted on a switched Session")
	}
	processArgvFn = func(int) []string { return []string{"-zsh"} }
	if m.SendChecked(target, owner, "shell", true, nil) == nil || m.CloseWindow(target) == nil {
		t.Fatal("acted on a shell")
	}
	data, err := os.ReadFile("actions")
	want := strings.Join([]string{"send", "4", "paste", "--", literal, "send", "4", "paste", "--", "--window", "send", "4", "keys", "enter", "send", "4", "keys", "ctrl+c", "close", "4", "send", "4", "paste", "--", "staged", ""}, "\x00")
	if err != nil || string(data) != want {
		t.Fatalf("actions = %q, %v; want %q", data, err, want)
	}
}
