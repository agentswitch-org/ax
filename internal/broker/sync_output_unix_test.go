//go:build darwin || linux

package broker

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"charm.land/cvt"
	"github.com/charmbracelet/x/ansi"
	"github.com/creack/pty"
)

type paintRecorder struct {
	w      io.Writer
	writes []int
}

func (r *paintRecorder) Write(p []byte) (int, error) {
	r.writes = append(r.writes, len(p))
	return r.w.Write(p)
}

func TestPrimarySyncTerminalWrites(t *testing.T) {
	// Exercise the real server writer, framed socket, terminal client and a
	// private PTY. A terminal may consume one write in multiple reads; count
	// AX's writes, not the kernel's read boundaries.
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	d := newDisplay(240, 96)
	defer d.vt.Close()
	join := func(pid int) *viewer {
		v, err := d.join(nil, pid, request{Viewport: true, Cols: 240, Rows: 96}, master)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, v)
		return v
	}
	owner, peer := join(1), join(2)
	var frame strings.Builder
	frame.WriteString(ansi.SetModeSynchronizedOutput + "\x1b[?25l\x1b[H\x1b[2J")
	for row := 1; row <= 96; row++ {
		fmt.Fprintf(&frame, "\x1b[%d;1Hrow %02d %s", row, row, strings.Repeat("界", 100))
	}
	frame.WriteString("\x1b[?25h" + ansi.ResetModeSynchronizedOutput)
	want := frame.String()
	for _, chunk := range []string{want[:24], want[24:4096], want[4096:16384], want[16384 : len(want)-2], want[len(want)-2:]} {
		d.output([]byte(chunk))
	}
	projection := cvt.NewEmulator(240, 96)
	defer projection.Close()
	projection.Write(nextPaint(t, peer))
	if peer.out.count != 0 || projection.String() != d.vt.String() {
		t.Fatal("projected terminal did not receive one complete redraw")
	}
	server, client := net.Pipe()
	owner.conn = server
	owner.out.finish()
	go owner.writeOutput()
	c := newClient(t.Context(), client, true, true)
	defer c.Close()
	got := make([]byte, len(want))
	read := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(master, got)
		read <- err
	}()
	recorder := &paintRecorder{w: slave}
	if err := (*viewerProgram)(nil).copy(t.Context(), recorder, c); err != nil {
		t.Fatal(err)
	}
	<-owner.done
	t.Logf("primary terminal writes (bytes): %v; projected frames: 1", recorder.writes)
	select {
	case err := <-read:
		if err != nil || !bytes.Equal(got, []byte(want)) {
			t.Fatalf("terminal bytes changed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("incomplete terminal output")
	}
	if len(recorder.writes) != 1 {
		t.Fatal("AX exposed intermediate clears or rows to the primary terminal")
	}
}

func TestPrimarySyncBoundaries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &Client{viewport: true, data: make(chan []byte), err: io.EOF}
		var dst bytes.Buffer
		out := &paintRecorder{w: &dst}
		done := make(chan error, 1)
		go func() { done <- (*viewerProgram)(nil).copy(t.Context(), out, c) }()
		send := func(data string) {
			c.data <- []byte(data)
			synctest.Wait()
		}
		check := func(want string, writes int) {
			t.Helper()
			if len(out.writes) != writes || dst.String() != want {
				t.Fatalf("writes %v, got %d bytes, want %d writes and %d bytes", out.writes, dst.Len(), writes, len(want))
			}
			dst.Reset()
			out.writes = nil
		}
		const begin, end = ansi.SetModeSynchronizedOutput, ansi.ResetModeSynchronizedOutput
		const body = "\x1b[?25l\x1b[2J\x1b[H\x1b[38;2;12;34;56m界\x1b[0m\x1b[?25h"
		const draw = begin + body + end
		send("ordinary")
		check("ordinary", 1)
		// Neither UTF-8 nor the mode delimiters are guaranteed to be whole.
		for i := range len(draw) - 1 {
			send(draw[i : i+1])
		}
		check("", 0)
		time.Sleep(500 * time.Millisecond)
		send(draw[len(draw)-1:])
		check(draw, 1)

		send("prefix" + begin + body)
		check("prefix", 1)
		send(end + begin + "next")
		check(draw, 1)
		send(end)
		check(begin+"next"+end, 1)

		// The responder must see every query in context, without waiting
		// for a close that may itself depend on the reply.
		for _, query := range []string{
			"\x1b[6n", "\x1b[?2026$p", "\x1b[?u", "\x1b[?4m", "\x1b[>c", "\x1b[18t", "\x1b[?2048h",
			"\x1b[?2048;2026h", "\x1b[?2026;2048h",
			"\x1b]11;?\x1b\\", "\x1b]52;c;?\a", "\x1bP+q544e\x1b\\", "\x1b_Ga=q,i=31;AAAA\x1b\\",
			"\x1bc", "\x1b[!p", terminalReset,
		} {
			send(begin + body)
			send(query[:len(query)-1])
			send(query[len(query)-1:])
			if dst.String() != begin+body+query {
				t.Fatalf("delayed or changed query/reset %q: %q", query, dst.String())
			}
			dst.Reset()
			out.writes = nil
			send("stream" + end)
			check("stream"+end, 1)
		}

		send(begin + "slow")
		time.Sleep(600 * time.Millisecond)
		send("er")
		time.Sleep(401 * time.Millisecond)
		synctest.Wait()
		check(begin+"slower", 1)
		send("still flowing")
		check("still flowing", 1)
		send(end)
		check(end, 1)

		full := begin + strings.Repeat("x", maxTerminalPaint-len(begin))
		send(full)
		check("", 0)
		send("overflow")
		check(full+"overflow", 2)
		send("tail" + end)
		check("tail"+end, 1)
		send(begin + body)
		send(end)
		check(draw, 1)

		send(begin + "abandoned")
		close(c.data)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		check(begin+"abandoned", 1)
	})
}
