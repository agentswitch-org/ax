//go:build unix

package finder

import (
	"context"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

func TestResizeDuringTerminalHandoff(t *testing.T) { runTerminalFixture(t, "TestResizeHandoffProcess") }

func TestBindingFailureReturnsToPicker(t *testing.T) {
	runTerminalFixture(t, "TestBindingFailureProcess")
}

func TestControllingTerminalWithRedirectedIO(t *testing.T) {
	runTerminalFixture(t, "TestControllingTerminalProcess")
}

func TestControllingTerminalProcess(t *testing.T) {
	if os.Getenv("AX_TERMINAL_FIXTURE") != "1" {
		return
	}
	output, err := unix.Dup(1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { unix.Dup2(output, 1); unix.Dup2(output, 2); unix.Close(output) }()
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	for _, fd := range []int{0, 1, 2} {
		if err := unix.Dup2(int(null.Fd()), fd); err != nil {
			t.Fatal(err)
		}
	}
	tty, err := openTTY()
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	if err := tty.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
}

func runTerminalFixture(t *testing.T, name string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+name+"$")
	cmd.Env = append(os.Environ(), "AX_TERMINAL_FIXTURE=1")
	tty, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 30, Cols: 100})
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	output := make(chan []byte, 1)
	go func() { data, _ := io.ReadAll(tty); output <- data }()
	err = cmd.Wait()
	tty.Close()
	if data := <-output; err != nil {
		t.Fatalf("terminal handoff: %v\n%s", err, data)
	}
}

func TestResizeHandoffProcess(t *testing.T) {
	if os.Getenv("AX_TERMINAL_FIXTURE") != "1" {
		return
	}
	sc, err := openScreen()
	if err != nil {
		t.Fatal(err)
	}
	defer ShutdownInputForExec()
	defer sc.close()
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				syscall.Kill(os.Getpid(), syscall.SIGWINCH)
			}
		}
	}()
	defer func() { close(done); <-stopped }()
	for range 40 {
		sc.suspend()
		if err := sc.resume(); err != nil {
			t.Fatal(err)
		}
		select {
		case event := <-sc.events:
			if event.t != evResize {
				t.Fatalf("after resume: %+v", event)
			}
		case <-time.After(time.Second):
			t.Fatal("resize stopped after resume")
		}
	}
}

func TestBindingFailureProcess(t *testing.T) {
	if os.Getenv("AX_TERMINAL_FIXTURE") != "1" {
		return
	}
	sc, err := openScreen()
	if err != nil {
		t.Fatal(err)
	}
	defer ShutdownInputForExec()
	defer sc.close()
	p := &picker{sc: sc}
	if p.runBind(config.Bind{Run: "exit 23"}) {
		t.Fatal("failed command closed the picker")
	}
	if !strings.Contains(p.notice, "exit status 23") {
		t.Fatalf("command failure was not reported: %q", p.notice)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGWINCH); err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-sc.events:
		if e.t != evResize {
			t.Fatalf("after failed binding: %+v", e)
		}
	case <-time.After(time.Second):
		t.Fatal("picker did not receive resize after failed binding")
	}
}
