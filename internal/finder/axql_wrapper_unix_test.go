//go:build unix

package finder

import (
	"bufio"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/shell"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

func TestAXQLWrapperTerminationPTY(t *testing.T) {
	if _, err := exec.LookPath("vim"); err != nil {
		t.Skip("Vim not installed")
	}
	runTerminalFixture(t, "TestAXQLWrapperProcess")
}

func TestAXQLWrapperProcess(t *testing.T) {
	if os.Getenv("AX_TERMINAL_FIXTURE") != "1" {
		return
	}
	p := newAXQLFixture(t, nil, nil).picker
	t.Setenv("TERM", "xterm-256color")
	dir := t.TempDir()
	fifo := filepath.Join(dir, "watch")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_EDITOR_FIFO", fifo)
	wrapper := filepath.Join(dir, "editor wrapper")
	// Descriptor 9 remains open in both processes. Vim reports readiness
	// itself, after initialization, not just after the wrapper has started.
	if err := os.WriteFile(wrapper, []byte(`#!/bin/sh
exec 9>"$AX_EDITOR_FIFO"
printf '%s\n%s\n' "$$" "$1" >&9
vim -N -u NONE -n -i NONE -c 'call writefile([string(getpid())], $AX_EDITOR_FIFO)' "$1"
exit $?
`), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VISUAL", shell.QuotePosix(wrapper))
	initial, err := term.GetState(0)
	if err != nil {
		t.Fatal(err)
	}
	sc, err := openScreen()
	if err != nil {
		t.Fatal(err)
	}
	defer ShutdownInputForExec()
	defer sc.close()
	p.sc = sc
	openInlineAXQL(p, "SELECT name FROM sessions")
	// Keep the PTY session leader alive after AX returns. Otherwise SIGHUP
	// on terminal close could hide an editor left running by cancellation.
	exited := make(chan error, 1)
	var path string
	go func() {
		f, err := os.Open(fifo)
		if err != nil {
			exited <- err
			return
		}
		defer f.Close()
		r := bufio.NewReader(f)
		line := func() string {
			v, _, _ := r.ReadLine()
			return string(v)
		}
		leader, _ := strconv.Atoi(line())
		path = line()
		vim, _ := strconv.Atoi(line())
		group, groupErr := unix.Getpgid(vim)
		foreground, fgErr := unix.IoctlGetInt(0, unix.TIOCGPGRP)
		if leader <= 1 || vim <= 1 || vim == leader || groupErr != nil || fgErr != nil || group != leader || foreground != leader || group == unix.Getpgrp() {
			t.Errorf("wrapper %d, Vim %d, group %d (%v), foreground %d (%v)", leader, vim, group, groupErr, foreground, fgErr)
		}
		if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
			exited <- err
			return
		}
		_, err = io.Copy(io.Discard, r)
		exited <- err
	}()
	if !p.handle(ev{t: evCtrl, r: 'x'}) {
		t.Fatalf("SIGTERM returned to picker: %s", p.axql.errText)
	}
	select {
	case err := <-exited:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("wrapper or Vim still alive after picker termination")
	}
	if _, err := os.Stat(filepath.Dir(path)); path == "" || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary worksheet directory not removed: %q: %v", path, err)
	}
	if current, err := term.GetState(0); err != nil || *current != *initial {
		t.Fatalf("terminal mode not restored: %v", err)
	}
	if fg, err := unix.IoctlGetInt(0, unix.TIOCGPGRP); err != nil || fg != unix.Getpgrp() {
		t.Fatalf("picker group not restored: %d, %v", fg, err)
	}
}

func TestAXQLForeignForegroundPTY(t *testing.T) {
	runTerminalFixture(t, "TestAXQLForeignForegroundProcess")
}

func TestAXQLForeignForegroundProcess(t *testing.T) {
	if os.Getenv("AX_TERMINAL_FIXTURE") != "1" {
		return
	}
	other := exec.CommandContext(t.Context(), "sleep", "10")
	other.SysProcAttr = &syscall.SysProcAttr{Foreground: true, Ctty: 0}
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { other.Process.Kill(); other.Wait() }()
	cmd := exec.CommandContext(t.Context(), "true")
	if err := runTerminalEditor(cmd, os.Stdin); !errors.Is(err, errEditorTerminalLost) || cmd.Process != nil {
		t.Fatalf("unexpected editor start: %v", err)
	}
	if fg, err := unix.IoctlGetInt(0, unix.TIOCGPGRP); err != nil || fg != other.Process.Pid {
		t.Fatalf("foreign group lost terminal: %d, %v", fg, err)
	}
}
