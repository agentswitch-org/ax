//go:build unix

package finder

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
)

func TestTerminalReaderReleasesInputForChild(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	for _, tc := range []struct{ name, pending string }{{"idle", ""}, {"incomplete_utf8", "\xe7"}, {"full_queue", strings.Repeat("x", 1024)}} {
		t.Run(tc.name, func(t *testing.T) {
			tty, err := os.OpenFile(slave.Name(), os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer tty.Close()
			old, err := makeRawInput(tty)
			if err != nil {
				t.Fatal(err)
			}
			defer restoreInput(tty, old)
			out := make(chan ev)
			stop, done := make(chan struct{}), make(chan struct{})
			cancel, err := startInputReader(tty, out, stop, done)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				select {
				case <-stop:
				default:
					close(stop)
					cancel()
				}
			}()
			if err := reRawInput(tty); err != nil {
				t.Fatal(err)
			}
			if _, err := master.WriteString("k"); err != nil {
				t.Fatal(err)
			}
			select {
			case got := <-out:
				if got != (ev{t: evRune, r: 'k'}) {
					t.Fatalf("input = %+v", got)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("reader did not receive input")
			}
			if _, err := master.WriteString(tc.pending); err != nil {
				t.Fatal(err)
			}
			restoreInput(tty, old)
			close(stop)
			cancelled := make(chan struct{})
			go func() { cancel(); close(cancelled) }()
			select {
			case <-cancelled:
			case <-time.After(2 * time.Second):
				t.Fatal("reader cancellation blocked")
			}
			select {
			case <-done:
			default:
				t.Fatal("reader still owns the terminal after cancellation")
			}
			tty.Close()
			ctx, stopChild := context.WithTimeout(context.Background(), 2*time.Second)
			defer stopChild()
			cmd := exec.CommandContext(ctx, "/bin/sh", "-c", "IFS= read -r discarded; IFS= read -r line && printf '%s' \"$line\"")
			cmd.Stdin = slave
			var received bytes.Buffer
			cmd.Stdout, cmd.Stderr = &received, &received
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			literal := "literal $() ; héllo 界"
			_, writeErr := master.WriteString("\n" + literal + "\n")
			err = cmd.Wait()
			if writeErr != nil || err != nil || received.String() != literal {
				t.Fatalf("child input = %q, write = %v, child = %v", received.String(), writeErr, err)
			}
		})
	}
}

func TestTerminalReaderRejectsClosedTTY(t *testing.T) {
	tty, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	tty.Close()
	cancel, err := startInputReader(tty, make(chan ev), make(chan struct{}), make(chan struct{}))
	if err == nil || cancel != nil {
		t.Fatalf("closed terminal: cancel nil = %t, error = %v", cancel == nil, err)
	}
}

func TestTerminalReaderDeadlinesAndBuffering(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	tty, err := os.OpenFile(slave.Name(), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	old, err := makeRawInput(tty)
	if err != nil {
		t.Fatal(err)
	}
	out, stop, done := make(chan ev, 1024), make(chan struct{}), make(chan struct{})
	cancel, err := startInputReader(tty, out, stop, done)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { restoreInput(tty, old); close(stop); cancel() }()
	write := func(text string) {
		t.Helper()
		if _, err := master.WriteString(text); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(want ev) {
		t.Helper()
		if got := recvEv(t, out); got != want {
			t.Fatalf("terminal event = %+v, want %+v", got, want)
		}
	}
	write("\x1b")
	expect(ev{t: evEsc})
	for _, prefix := range []string{"\x1b[1;", "\x1b[M!", "\x1bO", "\x1b]title"} {
		write(prefix)
		time.Sleep(3 * escSeqTimeout)
		write("q")
		expect(ev{t: evRune, r: 'q'})
	}
	for _, r := range "界\U0001f642" {
		for _, b := range []byte(string(r)) {
			write(string([]byte{b}))
			time.Sleep(3 * escSeqTimeout)
		}
		expect(ev{t: evRune, r: r})
	}
	for _, b := range []byte("\x1b[<32;120;40M") {
		write(string([]byte{b}))
		time.Sleep(escSeqTimeout / 4)
	}
	expect(ev{t: evMouse, m: mouseEvent{x: 119, y: 39, action: mouseDrag}})
	burst := strings.Repeat("界\U0001f642\x1b[A", 300)
	write(burst)
	for range 300 {
		expect(ev{t: evRune, r: '界'})
		expect(ev{t: evRune, r: '\U0001f642'})
		expect(ev{t: evUp})
	}
	write("z")
	expect(ev{t: evRune, r: 'z'})
}

func TestPromptReportsMissingTerminal(t *testing.T) {
	if os.Getenv("AX_TEST_PROMPT_NO_TTY") == "1" {
		text, err := New(nil, true).Prompt("fixture", "")
		if err == nil || text != "" {
			t.Fatalf("prompt without terminal: text=%q error=%v", text, err)
		}
		return
	}
	command := exec.Command(os.Args[0], "-test.run=^TestPromptReportsMissingTerminal$")
	command.Env = append(os.Environ(), "AX_TEST_PROMPT_NO_TTY=1")
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("detached prompt: %v: %s", err, output)
	}
}
