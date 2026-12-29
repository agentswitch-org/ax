//go:build darwin || linux

package broker

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"charm.land/cvt"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/creack/pty"
	"golang.org/x/term"
)

func TestSplitPaintShrinkVisibleCursorAndWrapReconcile(t *testing.T) {
	t.Run("physical viewport shrink stays left-anchored with visible right-edge cursor", func(t *testing.T) {
		master, slave, err := pty.Open()
		if err != nil {
			t.Fatal(err)
		}
		defer master.Close()
		defer slave.Close()

		d := newDisplay(190, 63)
		defer d.vt.Close()
		wide, err := d.join(nil, 1, request{Viewport: true, Cols: 190, Rows: 63}, master)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, wide)
		narrow, err := d.join(nil, 2, request{Viewport: true, Cols: 114, Rows: 65}, master)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, narrow)

		var init bytes.Buffer
		init.WriteString(ansi.SetModeSynchronizedOutput + "\x1b[?25l\x1b[H")
		init.WriteString("\x1b[1;1HLEFT-TOP-ANCHOR " + strings.Repeat("a", 155) + " RIGHT-TOP")
		init.WriteString("\x1b[2;1HLEFT-BODY-PREFIX " + strings.Repeat("b", 150) + " RIGHT-TAIL-ONLY")
		init.WriteString("\x1b[61;1Hprompt> keep-draft")
		init.WriteString("\x1b[62;1HSTATUS-LEFT " + strings.Repeat("-", 165) + " 272K x1")
		// Park a VISIBLE cursor at col 190 on the status row (simulating non-hidden right-edge cursor).
		init.WriteString("\x1b[62;190H\x1b[?25h" + ansi.ResetModeSynchronizedOutput)
		d.output(init.Bytes())
		nextPaint(t, wide)
		nextPaint(t, narrow)

		// Focus-in on narrow (114x65) must NOT resize PTY or emit repaints.
		if out, err := d.input(narrow, master, request{Op: "write", Data: []byte("\x1b[I")}, false); err != nil || len(out) != 0 {
			t.Fatalf("narrow focus-in: out=%q err=%v", out, err)
		}
		if d.vt.Width() != 190 || d.vt.Height() != 63 || narrow.out.count != 0 || wide.out.count != 0 {
			t.Fatalf("focus-in disturbed grid or repainted: grid=%dx%d narrow=%d wide=%d", d.vt.Width(), d.vt.Height(), narrow.out.count, wide.out.count)
		}
		// Typing on narrow (114x65) promotes narrow: immediate promotion paint must stay left-anchored (no dx shift, no ED2).
		if out, err := d.input(narrow, master, request{Op: "write", Data: []byte("x")}, true); err != nil || string(out) != "x" {
			t.Fatalf("narrow typing handoff: out=%q err=%v", out, err)
		}
		if d.vt.Width() != 114 || d.vt.Height() != 65 {
			t.Fatalf("expected 114x65 grid, got %dx%d", d.vt.Width(), d.vt.Height())
		}
		promoFrame := nextPaint(t, narrow)
		if bytes.Contains(promoFrame, []byte("\x1b[2J")) {
			t.Fatalf("promotion repaint emitted ED2: %q", promoFrame)
		}
		demoFrame := nextPaint(t, wide)
		if bytes.Contains(demoFrame, []byte("\x1b[2J")) {
			t.Fatalf("demotion repaint emitted ED2: %q", demoFrame)
		}

		emu := cvt.NewEmulator(114, 65)
		defer emu.Close()
		go io.Copy(io.Discard, emu)
		_, _ = emu.Write(promoFrame)
		if got := termLine(emu, 0); !strings.HasPrefix(got, "LEFT-TOP-ANCHOR ") {
			t.Fatalf("row 0 shifted horizontally on visible-cursor shrink: %q", got)
		}
		if got := termLine(emu, 1); !strings.HasPrefix(got, "LEFT-BODY-PREFIX ") || strings.Contains(got, "RIGHT-TAIL-ONLY") {
			t.Fatalf("row 1 shifted horizontally on visible-cursor shrink: %q", got)
		}
		if got := termLine(emu, 60); !strings.HasPrefix(got, "prompt> keep-draft") {
			t.Fatalf("prompt row lost on visible-cursor shrink: %q", got)
		}
		if got := termLine(emu, 61); !strings.HasPrefix(got, "STATUS-LEFT ") {
			t.Fatalf("status row shifted horizontally on visible-cursor shrink: %q", got)
		}
	})

	t.Run("wrap tracker cursor reconciles immediately after shrink", func(t *testing.T) {
		master, slave, err := pty.Open()
		if err != nil {
			t.Fatal(err)
		}
		defer master.Close()
		defer slave.Close()

		d := newDisplay(30, 10)
		defer d.vt.Close()
		owner, err := d.join(nil, 1, request{Viewport: true, Cols: 30, Rows: 10}, master)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, owner)

		// Put content through row 8 and park visible cursor at row 7 (1-based 8), col 1.
		var init bytes.Buffer
		for y := 1; y <= 9; y++ {
			fmt.Fprintf(&init, "\x1b[%d;1Hrow-%02d", y, y)
		}
		init.WriteString("\x1b[8;1H\x1b[?25h")
		d.output(init.Bytes())
		nextPaint(t, owner)

		// Shrink 30x10 -> 12x6 (dy=3 pushes rows 0..2; cursor moves 7 -> 4).
		if err := d.resize(owner, master, 12, 6); err != nil {
			t.Fatal(err)
		}
		if pos := d.vt.CursorPosition(); pos.Y != 4 || pos.X != 0 {
			t.Fatalf("unexpected cursor after shrink: %v, want (0,4)", pos)
		}

		// Attach same-width passive viewer (12x6), then emit a relative soft-wrapped
		// write without an explicit CUP. wrapTracker must record wrap on row 4 (not row 0).
		peer, err := d.join(nil, 2, request{Viewport: true, Cols: 12, Rows: 6}, master)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, peer)

		d.output([]byte(strings.Repeat("A", 12) + "TAIL"))
		nextPaint(t, owner)
		frame := nextPaint(t, peer)

		if !d.wrap.rowAt(4).wrapped || d.wrap.rowAt(0).wrapped {
			t.Fatalf("wrapTracker cursor desynced after shrink: row0=%+v row4=%+v", d.wrap.rowAt(0), d.wrap.rowAt(4))
		}
		// Passive same-width repaint must emit the 2-row continuation seamlessly without CUP between row 4 and 5.
		if !bytes.Contains(frame, []byte(strings.Repeat("A", 12)+"TAIL")) {
			t.Fatalf("soft-wrap continuation broken after shrink: %q", frame)
		}
	})
}

func TestSplitPaintInPlaceFullPaintNoED2NoStaleCells(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()

	d := newDisplay(114, 65)
	defer d.vt.Close()
	rex, err := d.join(nil, 1, request{Viewport: true, Cols: 114, Rows: 65}, master)
	if err != nil {
		t.Fatal(err)
	}
	tmux, err := d.join(nil, 2, request{Viewport: true, Cols: 117, Rows: 61}, master)
	if err != nil {
		t.Fatal(err)
	}

	// Pre-dirty both physical terminal emulators with 'X' in every cell so any
	// missed column/row clear immediately surfaces as a stale cell.
	rexEmu := cvt.NewEmulator(114, 65)
	defer rexEmu.Close()
	go io.Copy(io.Discard, rexEmu)
	tmuxEmu := cvt.NewEmulator(117, 61)
	defer tmuxEmu.Close()
	go io.Copy(io.Discard, tmuxEmu)
	dirtyScreen := func(emu *cvt.Emulator, cols, rows int) {
		var b bytes.Buffer
		for y := 1; y <= rows; y++ {
			fmt.Fprintf(&b, "\x1b[%d;1H%s", y, strings.Repeat("X", cols))
		}
		_, _ = emu.Write(b.Bytes())
	}
	dirtyScreen(rexEmu, 114, 65)
	dirtyScreen(tmuxEmu, 117, 61)

	drainNoED2 := func(label string, v *viewer, emu *cvt.Emulator) {
		t.Helper()
		for v.out.count > 0 {
			f := nextPaint(t, v)
			if bytes.Contains(f, []byte("\x1b[2J")) {
				t.Fatalf("%s: emitted destructive ED2: %q", label, f)
			}
			_, _ = emu.Write(f)
		}
	}
	drainNoED2("initial-rex", rex, rexEmu)
	drainNoED2("initial-tmux", tmux, tmuxEmu)

	// Populate 65 rows on Rex (114x65) including OSC 8 link and soft-wrapped line.
	var content bytes.Buffer
	content.WriteString(ansi.SetModeSynchronizedOutput + "\x1b[?25l\x1b[H")
	content.WriteString("\x1b[1;1H\x1b[K\x1b]8;id=s1;https://example.test/a\x1b\\linked-界\x1b]8;;\x1b\\")
	content.WriteString("\x1b[3;1H\x1b[K" + strings.Repeat("W", 114) + "WRAP-CONT")
	for y := 5; y <= 63; y++ {
		fmt.Fprintf(&content, "\x1b[%d;1H\x1b[Krow-%02d %s", y, y, strings.Repeat(".", 90))
	}
	content.WriteString("\x1b[64;1H\x1b[Kprompt> rex-114x65")
	content.WriteString("\x1b[65;1H\x1b[KSTATUS-114x65")
	content.WriteString("\x1b[64;20H\x1b[?25h" + ansi.ResetModeSynchronizedOutput)
	d.output(content.Bytes())
	_, _ = rexEmu.Write(nextPaint(t, rex))
	drainNoED2("initial-content-tmux", tmux, tmuxEmu)

	// Passive tmux (117x61) must have ZERO stale 'X' in cols 114..116.
	for y := range 61 {
		for x := 114; x < 117; x++ {
			if got := tmuxEmu.CellAt(x, y).Content; got != " " {
				t.Fatalf("stale cell at tmux (%d,%d)=%q", x, y, got)
			}
		}
	}

	// Focus-in on tmux (117x61) stays stable; typing promotes tmux (117x61), so
	// Rex (114x65) becomes passive watching 61-row grid.
	// Rows 61..64 of Rex must be completely clean (no stale cells from 65-row view), no ED2!
	if _, err := d.input(tmux, master, request{Op: "write", Data: []byte("\x1b[I")}, false); err != nil {
		t.Fatal(err)
	}
	if d.viewers[0] != rex || tmux.out.count != 0 || rex.out.count != 0 {
		t.Fatalf("focus-in stole ownership or repainted: owner=%v tmux=%d rex=%d", d.viewers[0] == rex, tmux.out.count, rex.out.count)
	}
	if _, err := d.input(tmux, master, request{Op: "write", Data: []byte("x")}, true); err != nil {
		t.Fatal(err)
	}
	drainNoED2("promote-tmux", tmux, tmuxEmu)
	drainNoED2("demote-rex", rex, rexEmu)
	for y := 61; y < 65; y++ {
		if got := strings.TrimSpace(termLine(rexEmu, y)); got != "" {
			t.Fatalf("stale row %d on passive 114x65 Rex after switching to 117x61 tmux: %q", y, got)
		}
	}

	// Passive Rex vertical resize (114x65 -> 114x58 -> 114x65) must emit zero ED2 and zero stale cells.
	if err := d.resize(rex, master, 114, 58); err != nil {
		t.Fatal(err)
	}
	rexEmu.Resize(114, 58)
	drainNoED2("passive-rex-shrink", rex, rexEmu)
	if err := d.resize(rex, master, 114, 65); err != nil {
		t.Fatal(err)
	}
	rexEmu.Resize(114, 65)
	dirtyScreen(rexEmu, 114, 65)
	d.Lock()
	d.refresh(rex)
	d.Unlock()
	drainNoED2("passive-rex-grow", rex, rexEmu)
	for y := 61; y < 65; y++ {
		if got := strings.TrimSpace(termLine(rexEmu, y)); got != "" {
			t.Fatalf("stale row %d on grown passive Rex: %q", y, got)
		}
	}

	// Verify OSC 8 hyperlink survived in-place full paint on passive Rex (shifted up by dy=4 -> row 0? Check tmux row 0).
	// Now rewrite row 1 with a fresh OSC 8 link and confirm passive Rex gets it cleanly with no open link.
	d.output([]byte(ansi.SetModeSynchronizedOutput + "\x1b[1;1H\x1b[K\x1b]8;id=s2;https://example.test/b\x1b\\fresh-link\x1b]8;;\x1b\\" + ansi.ResetModeSynchronizedOutput))
	_, _ = tmuxEmu.Write(nextPaint(t, tmux))
	drainNoED2("link-update-rex", rex, rexEmu)
	assertCellLink(t, rexEmu, 0, 0, "f", "https://example.test/b", "id=s2")
	assertCellLink(t, rexEmu, 10, 0, " ", "", "")
}

func TestNativeScrollbackLateAttachAndGrowth(t *testing.T) {
	for _, positioned := range []bool{false, true} {
		t.Run(fmt.Sprintf("positioned=%v", positioned), func(t *testing.T) {
			master, slave, err := pty.Open()
			if err != nil {
				t.Fatal(err)
			}
			defer master.Close()
			defer slave.Close()
			if _, err := term.MakeRaw(int(slave.Fd())); err != nil {
				t.Fatal(err)
			}
			const cols, rows = 36, 6
			d := newDisplay(cols, rows)
			defer d.vt.Close()
			join := func(pid int) (*viewer, *trackedStreamTerminal) {
				t.Helper()
				v, err := d.join(nil, pid, request{Viewport: true, Cols: cols, Rows: rows}, master)
				if err != nil {
					t.Fatal(err)
				}
				tty := newTrackedStreamTerminal(t, cols, rows)
				tty.drain(t, v)
				return v, tty
			}
			primary, raw := join(1)
			passive, mirror := join(2)
			var lines []string
			output := func(n int) {
				t.Helper()
				var buf strings.Builder
				if positioned {
					buf.WriteString(ansi.SetModeSynchronizedOutput + "\x1b[?7l")
				}
				for range n {
					if len(lines) > 0 {
						buf.WriteString("\r\n")
					}
					line := fmt.Sprintf("row-%03d", len(lines))
					lines = append(lines, line)
					buf.WriteString(line)
				}
				if positioned {
					buf.WriteString("\x1b[?7h" + ansi.ResetModeSynchronizedOutput)
				}
				if _, err := slave.WriteString(buf.String()); err != nil {
					t.Fatal(err)
				}
				data := make([]byte, buf.Len())
				if _, err := io.ReadFull(master, data); err != nil {
					t.Fatal(err)
				}
				for len(data) > 0 {
					n := min(17, len(data))
					d.output(data[:n])
					data = data[n:]
				}
				raw.drain(t, primary)
				mirror.drain(t, passive)
			}
			check := func(label string, tty *trackedStreamTerminal) {
				t.Helper()
				if got := tty.joinedLogicalLines(); strings.Join(got, "\n") != strings.Join(lines, "\n") ||
					len(tty.scrollback) != len(lines)-rows || tty.emu.CursorPosition() != raw.emu.CursorPosition() {
					t.Fatalf("%s: %d saved rows, cursor %v, history + live grid %q; want %q", label, len(tty.scrollback), tty.emu.CursorPosition(), got, lines)
				}
			}
			output(19)
			check("raw", raw)
			check("initial passive", mirror)
			late, joined := join(3)
			check("idle late join", joined)
			d.refresh(late)
			joined.drain(t, late)
			check("repaint", joined)
			output(9)
			joined.drain(t, late)
			check("streaming mirror", mirror)
			check("late growth", joined)
			d.leave(late, master)
			d.leave(passive, master)
			d.leave(primary, master)
			_, reconnected := join(4)
			check("reconnected primary", reconnected)
		})
	}
}

func TestNativeScrollbackShortPositionedViewer(t *testing.T) {
	for _, tc := range []struct{ name, first, third, savedFirst, savedThird string }{
		{"plain", "A", "C", "A", "C"},
		{"wide edge", "abc界z", "xyz界a", "abc", "xyz"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDisplay(8, 6)
			defer d.vt.Close()
			_, err := d.join(nil, 1, request{Viewport: true, Cols: 8, Rows: 6}, nil)
			if err != nil {
				t.Fatal(err)
			}
			const begin = ansi.SetModeSynchronizedOutput + "\x1b[?7l"
			const end = "\x1b[?7h" + ansi.ResetModeSynchronizedOutput
			d.output([]byte(begin + "\x1b[H" + tc.first + "\r\nB\r\n" + tc.third + "\r\nD\r\nE\r\nF\r\nG\r\nH" + end))
			v, err := d.join(nil, 2, request{Viewport: true, Cols: 4, Rows: 4}, nil)
			if err != nil {
				t.Fatal(err)
			}
			tty := newTrackedStreamTerminal(t, 4, 4)
			check := func(stage, grid string, saved int) {
				t.Helper()
				tty.drain(t, v)
				if got := tty.emu.String(); got != grid || len(tty.scrollback) != saved {
					t.Fatalf("%s: grid %q, saved %d; want %q, %d", stage, got, len(tty.scrollback), grid, saved)
				}
			}
			check("late join", "E\nF\nG\nH", 4)
			want := tc.savedFirst + "\nB\n" + tc.savedThird + "\nD\nE\nF\nG\nH"
			if got := strings.Join(tty.joinedLogicalLines(), "\n"); got != want {
				t.Fatalf("history + grid %q, want %q", got, want)
			}
			d.scroll(v, 2)
			check("up", tc.savedThird+"\nD\nE\nF", 4)
			d.scroll(v, 0)
			check("live", "E\nF\nG\nH", 4)
			d.output([]byte("\x1b[3;1H\x1b[J"))
			check("pan up", tc.savedThird+"\nD\n\n", 4)
			d.output([]byte(begin + "\x1b[3;1HE\r\nF\r\nG\r\nH" + end))
			check("pan back", "E\nF\nG\nH", 4)
			resize := func(height int, grid string) {
				t.Helper()
				if err := d.resize(v, nil, 4, uint16(height)); err != nil {
					t.Fatal(err)
				}
				tty.emu.Resize(4, height)
				tty.wt.sync(4, height, false)
				check("resize", grid, 4)
			}
			resize(3, "F\nG\nH")
			resize(4, "E\nF\nG\nH")
			d.output([]byte("\x1b[?1049h\x1b[H" + strings.Repeat("alt\r\n", 9) + "end"))
			check("alternate", "alt\nalt\nalt\nend", 4)
			d.output([]byte("\x1b[?1049l"))
			check("restore", "E\nF\nG\nH", 4)
			d.output([]byte(begin + "\r\nI" + end))
			check("growth", "F\nG\nH\nI", 5)
			if got := strings.Join(tty.joinedLogicalLines(), "\n"); got != want+"\nI" {
				t.Fatalf("after growth history + grid %q, want %q", got, want+"\nI")
			}
			d.scroll(v, 4)
			check("up after growth", "B\n"+tc.savedThird+"\nD\nE", 5)
		})
	}
}

func TestNativeScrollbackDenseLinksKeepLiveFrame(t *testing.T) {
	d := newDisplay(40, 4)
	defer d.vt.Close()
	var body strings.Builder
	body.WriteString("\x1b[?7l")
	for range 12 {
		for j := range 32 {
			fmt.Fprintf(&body, "\x1b]8;;https://example.org/%d/%s\x1b\\x", j, strings.Repeat("a", 900))
		}
		body.WriteString(osc8Reset + "\r\n")
	}
	body.WriteString("latest\r\nanswer\r\nstatus\r\ndraft> \x1b[?7h")
	d.output([]byte(body.String()))
	v, err := d.join(nil, 1, request{Viewport: true, Cols: 40, Rows: 4}, nil)
	if err != nil {
		t.Fatal(err)
	}
	frame := nextPaint(t, v)
	tty := newTrackedStreamTerminal(t, 40, 4)
	tty.feed(frame)
	if bytes.Contains(frame, []byte("example.org")) || tty.emu.String() != "latest\nanswer\nstatus\ndraft>" || tty.emu.CursorPosition() != uv.Pos(7, 3) {
		t.Fatalf("oversize history escaped into live frame (%d bytes), cursor %v, grid %q", len(frame), tty.emu.CursorPosition(), tty.emu.String())
	}
}

func TestSplitPaintPositionedMainFollowsHistory(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	if err := pty.Setsize(master, &pty.Winsize{Cols: 97, Rows: 53}); err != nil {
		t.Fatal(err)
	}
	d := newDisplay(97, 53)
	defer d.vt.Close()
	var lines []string
	for i := range historyLimit + 63 {
		lines = append(lines, fmt.Sprintf("panel-%04d %s", i, strings.Repeat(".", 68)))
	}
	lines = append(lines, "answer-one", "status-one", "draft> a")
	const begin = ansi.SetModeSynchronizedOutput + "\x1b[?25l\x1b[?7l"
	const end = "\x1b[?7h\x1b[9G\x1b[?25h" + ansi.ResetModeSynchronizedOutput
	d.output([]byte(begin + "\x1b[H\x1b[2J\x1b[3J" + strings.Join(lines, "\x1b[K\r\n") + end))
	if d.main.count != historyLimit || d.canReflowStream() {
		t.Fatalf("expected a positioned main screen with full history, got %d rows", d.main.count)
	}
	join := func(id int, cols, rows uint16) (*viewer, *trackedStreamTerminal) {
		t.Helper()
		v, err := d.join(nil, id, request{Viewport: true, Cols: cols, Rows: rows}, master)
		if err != nil {
			t.Fatal(err)
		}
		return v, newTrackedStreamTerminal(t, int(cols), int(rows))
	}
	check := func(label string, v *viewer, term *trackedStreamTerminal, offset int) {
		t.Helper()
		term.drain(t, v)
		rows := int(v.rows)
		got := strings.Split(term.emu.String(), "\n")
		want := lines[len(lines)-offset-rows : len(lines)-offset]
		if len(got) != rows {
			t.Fatalf("%s: got %d rows, want %d", label, len(got), rows)
		}
		for y, line := range want {
			if got[y] != line {
				t.Fatalf("%s: row %d = %q, want %q", label, y+1, got[y], line)
			}
		}
		if pos := term.emu.CursorPosition(); offset == 0 && (term.emu.CursorHidden() || pos.Y != rows-1 || pos.X != 8) {
			t.Fatalf("%s: misplaced editor cursor %v, hidden=%v", label, pos, term.emu.CursorHidden())
		}
		if term.emu.IsAltScreen() || term.ed2Count != 0 || (v.history != nil) != (offset != 0) {
			t.Fatalf("%s: alt=%v ED2=%d history=%v", label, term.emu.IsAltScreen(), term.ed2Count, v.history != nil)
		}
	}
	small, a := join(1, 97, 53)
	check("owner", small, a, 0)
	tall, b := join(2, 103, 58)
	check("late attach", tall, b, 0)
	d.scroll(tall, 1)
	check("local history", tall, b, 1)
	d.output([]byte(begin + "\x1b[2A\ranswer-two\x1b[K\x1b[B\rstreaming\x1b[K"))
	if tall.out.count != 0 {
		t.Fatal("scrolled viewer received a partial update")
	}
	d.output([]byte("\x1b[B\rstatus-two\x1b[K\r\ndraft> b\x1b[K" + end))
	check("frozen history", tall, b, 1)
	lines = append(lines[:len(lines)-3], "answer-two", "streaming", "status-two", "draft> b")
	d.scroll(tall, 0)
	check("return live", tall, b, 0)
	for _, h := range []int{49, 58} {
		if err := d.resize(tall, master, 103, uint16(h)); err != nil {
			t.Fatal(err)
		}
		b.emu.Resize(103, h)
		b.wt.sync(103, h, false)
		check("passive resize", tall, b, 0)
	}
	if size, err := pty.GetsizeFull(slave); err != nil || size.Rows != 53 || size.Cols != 97 || d.viewers[0] != small {
		t.Fatalf("passive activity changed the PTY: %+v, %v", size, err)
	}
	d.output([]byte(begin + "\x1b[2A\rfinished\x1b[K"))
	if tall.out.count != 0 {
		t.Fatal("passive viewer painted mid-sync")
	}
	d.output([]byte("\x1b[B\rstatus-new\x1b[K\x1b[B\rdraft> c\x1b[K" + end))
	lines = append(lines[:len(lines)-3], "finished", "status-new", "draft> c")
	check("relative update", tall, b, 0)
	check("raw update", small, a, 0)
	d.output([]byte(begin + "\x1b[A\rstream-end\x1b[K\x1b[B\rstatus-end\x1b[K\r\ndraft> d" + end))
	lines = append(lines[:len(lines)-2], "stream-end", "status-end", "draft> d")
	check("live scroll", tall, b, 0)
	check("raw scroll", small, a, 0)
	if len(b.scrollback) != maxNativeScroll+1 {
		t.Fatalf("wanted one bounded seed and one live scroll, got %d native rows", len(b.scrollback))
	}
	for _, next := range []*viewer{tall, small} {
		if data, err := d.input(next, master, request{Op: "write", Data: []byte("x")}, true); err != nil || string(data) != "x" {
			t.Fatalf("input handoff: %q, %v", data, err)
		}
		if d.viewers[0] != next || int(d.main.pushed)+d.vt.Height() != len(lines) {
			t.Fatalf("handoff changed the history boundary: %d + %d, want %d", d.main.pushed, d.vt.Height(), len(lines))
		}
		check("handoff small", small, a, 0)
		check("handoff tall", tall, b, 0)
	}
	d.leave(small, master)
	check("owner detach", tall, b, 0)
	d.leave(tall, master)
	d.output([]byte(begin + "\x1b[A\rstatus-last\x1b[K\x1b[B\rdraft> e\x1b[K" + end))
	lines = append(lines[:len(lines)-2], "status-last", "draft> e")
	rejoined, c := join(3, 97, 53)
	check("headless rejoin", rejoined, c, 0)
}

func TestSplitPaintPositionedHistoryBoundaries(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	d := newDisplay(30, 5)
	defer d.vt.Close()
	owner, err := d.join(nil, 1, request{Viewport: true, Cols: 30, Rows: 5}, master)
	if err != nil {
		t.Fatal(err)
	}
	d.output([]byte(strings.Repeat("outdated\r\n", 12)))
	const frame = ansi.SetModeSynchronizedOutput + "\x1b[?7l\x1b[H\x1b[J" +
		"\x1b[32mfirst\x1b[m\r\nsecond\r\nthird\r\nfourth\r\nanswer\r\nstatus\r\ndraft\x1b[?7h" + ansi.ResetModeSynchronizedOutput
	d.output([]byte(frame))
	peer, err := d.join(nil, 2, request{Viewport: true, Cols: 30, Rows: 7}, master)
	if err != nil {
		t.Fatal(err)
	}
	term := newTrackedStreamTerminal(t, 30, 7)
	check := func(want string, row int) {
		t.Helper()
		term.drain(t, peer)
		if got := term.emu.String(); got != want || term.emu.CursorPosition().Y != row || term.ed2Count != 0 || len(term.scrollback) != 0 {
			t.Fatalf("cursor=%v, ED2=%d, native history=%d, grid=%q, want %q", term.emu.CursorPosition(), term.ed2Count, len(term.scrollback), got, want)
		}
	}
	const all = "first\nsecond\nthird\nfourth\nanswer\nstatus\ndraft"
	check(all, 6)
	for _, rows := range []uint16{7, 5, 8, 5, 7, 5} {
		if err := d.resize(owner, master, 30, rows); err != nil {
			t.Fatal(err)
		}
		check(all, 6)
		if term.emu.CellAt(0, 0).Style.IsZero() || d.main.pushed-d.main.clearSeq != uint64(max(0, 7-int(rows))) {
			t.Fatalf("height %d lost history or style, pushed=%d clear=%d", rows, d.main.pushed, d.main.clearSeq)
		}
	}
	d.output([]byte(ansi.SetModeSynchronizedOutput + "\x1b[?25l\x1b[2"))
	if err := d.resize(owner, master, 30, 7); err != nil {
		t.Fatal(err)
	}
	if peer.out.count != 0 {
		t.Fatal("painted before the end of a split cursor movement")
	}
	d.output([]byte("A\rnew-answer\x1b[K\x1b[2B\rnew-draft\x1b[?25h" + ansi.ResetModeSynchronizedOutput))
	if peer.out.count != 1 {
		t.Fatalf("split update sent %d paints", peer.out.count)
	}
	check("first\nsecond\nthird\nfourth\nnew-answer\nstatus\nnew-draft", 6)
	d.output([]byte("\x1b"))
	d.output([]byte("[2"))
	if err := d.resize(owner, master, 30, 5); err != nil {
		t.Fatal(err)
	}
	if peer.out.count != 0 {
		t.Fatal("painted before the end of an unsynchronized split cursor movement")
	}
	d.output([]byte("A\redit\x1b[K\x1b[2B\rprompt\x1b[K"))
	if peer.out.count != 1 {
		t.Fatalf("unsynchronized split update sent %d paints", peer.out.count)
	}
	check("first\nsecond\nthird\nfourth\nedit\nstatus\nprompt", 6)
	d.output([]byte(ansi.SetModeSynchronizedOutput + "\x1b[H\x1b[2Jheader\x1b[5;1Hfooter" + ansi.ResetModeSynchronizedOutput))
	check("header\n\n\n\nfooter\n\n", 4)
	d.output([]byte(frame + "\x1b[3J"))
	check("third\nfourth\nanswer\nstatus\ndraft\n\n", 4)
}

func TestSplitPaintSequentialMainWithoutHistory(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	d := newDisplay(97, 53)
	defer d.vt.Close()
	join := func(id int, cols, rows uint16) *viewer {
		t.Helper()
		v, err := d.join(nil, id, request{Viewport: true, Cols: cols, Rows: rows}, master)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	small := join(1, 97, 53)
	const begin = ansi.SetModeSynchronizedOutput + "\x1b[?7l"
	const end = "\x1b[?7h\x1b[9G\x1b[?25h" + ansi.ResetModeSynchronizedOutput
	body := func(first, rows int) string {
		var b strings.Builder
		for i := first; i < rows-3; i++ {
			fmt.Fprintf(&b, "\x1b[B\rreply-%02d\x1b[K", i)
		}
		return b.String() + "\x1b[B\r\x1b[2K\x1b[B\rstatus\x1b[K\x1b[B\rdraft> a\x1b[K"
	}
	d.output([]byte(strings.Repeat("cleared\r\n", 65)))
	d.output([]byte(begin + "\x1b[H\x1b[2J\x1b[2K\x1b[B\rpartial" + end))
	d.output([]byte(begin + "\rreply-01\x1b[K" + body(2, 53) + end))
	if d.main.count == 0 || d.main.liveRows() != 0 {
		t.Fatal("expected only pre-clear history")
	}
	tall := join(2, 103, 58)
	term := newTrackedStreamTerminal(t, 103, 58)
	var nativeRows, nativeClears int
	check := func(label, prefix string) {
		t.Helper()
		term.drain(t, tall)
		if got := term.emu.String(); got != prefix+d.vt.String() || term.emu.CursorPosition() != uv.Pos(8, 57) || term.emu.CursorHidden() {
			t.Fatalf("%s: cursor %v, origin %v, grid %q", label, term.emu.CursorPosition(), tall.origin, got)
		}
		if d.viewers[0] != small || d.vt.CursorPosition() != uv.Pos(8, 52) || d.vt.Height() != 53 || len(term.scrollback) != nativeRows || term.ed2Count != nativeClears {
			t.Fatalf("%s: canonical cursor %v, native history %d, ED2 %d", label, d.vt.CursorPosition(), len(term.scrollback), term.ed2Count)
		}
	}
	padding := strings.Repeat("\n", 5)
	check("late join", padding)
	web := attachGrid(t, d, master, 103, 58)
	if web.origin.Y != 0 {
		t.Fatalf("moved Web projection: %v", web.origin)
	}
	d.output([]byte("\x1b[?25l\x1b[A\rupdated\x1b[K"))
	term.drain(t, tall)
	if tall.origin.Y != -5 || termLine(term.emu, 56) != "updated" {
		t.Fatalf("cursor excursion moved the grid: %v", tall.origin)
	}
	d.output([]byte("\x1b[B\rdraft> b\x1b[K\x1b[?25h"))
	check("relative edit", padding)
	d.output([]byte("\r\nnext>  a\r\nnext>  b"))
	check("partial history", "\n\n\n\nreply-01\n")
	d.output([]byte("\x1b[3J"))
	check("cleared history", padding)
	d.output([]byte("\x1b[?1049hpreview"))
	entry := nextPaint(t, tall)
	if !bytes.HasPrefix(entry, []byte("\x18"+ansi.SetModeSynchronizedOutput+"\x1b[?1049h")) {
		t.Fatal("unchanged padded main screen was repainted before entering preview")
	}
	term.feed(entry)
	d.output([]byte("\x1b[?1049l"))
	check("bare preview", padding)
	for _, next := range []*viewer{tall, small} {
		key := "z"
		if next == small {
			key = "\x7f"
		}
		if data, err := d.input(next, master, request{Op: "write", Data: []byte(key)}, true); err != nil || string(data) != key || d.viewers[0] != next {
			t.Fatalf("handoff %q: %q, %v", key, data, err)
		}
		term.drain(t, tall)
		d.output([]byte("\x1b[?1049h\x1b[Hpreview"))
		term.drain(t, tall)
		redraw := ansi.SetModeSynchronizedOutput + "\x1b[?1049l\x1b[H\x1b[2J\x1b[3J\x1b[?7l\r\x1b[2K" + body(1, int(next.rows)) + end
		d.output([]byte(redraw))
		if next == tall {
			raw := nextPaint(t, tall)
			if string(raw) != redraw {
				t.Fatal("native viewer lost the raw redraw")
			}
			term.feed(raw)
			if term.emu.String() != d.vt.String() || term.emu.CursorPosition() != uv.Pos(8, 57) || term.ed2Count != 1 {
				t.Fatal("native redraw changed")
			}
			nativeRows, nativeClears = len(term.scrollback), term.ed2Count
		} else {
			check("return after ED3", padding)
		}
	}
	d.output([]byte(begin + "\x1b[H\x1b[Jshort\x1b[B\rdraft> c" + end))
	term.drain(t, tall)
	if tall.origin.Y != 0 || term.emu.CursorPosition() != uv.Pos(8, 1) || strings.TrimSpace(term.emu.String()) != "short\ndraft> c" {
		t.Fatalf("short redraw retained padding: %v %q", tall.origin, term.emu.String())
	}
}

func TestSplitPaintSequentialMainExclusions(t *testing.T) {
	const full = "\x1b[?7lfirst\x1b[B\rsecond\x1b[B\rthird\x1b[B\rstatus\x1b[B\rdraft\x1b[?7h"
	for name, data := range map[string]string{
		"stream":     "first\r\nsecond\r\nthird\r\nstatus\r\ndraft",
		"absolute":   "first\x1b[2;1Hsecond\x1b[3;1Hthird\x1b[4;1Hstatus\x1b[5;1Hdraft",
		"sparse":     "\x1b[?7lfirst\x1b[B\x1b[B\x1b[B\x1b[B\rdraft\x1b[?7h",
		"hidden":     "\x1b[?25l" + full,
		"top cursor": full + "\x1b[H",
		"margins":    "\x1b[2;5r" + full,
		"alternate":  "\x1b[?1049h" + full,
		"graphics":   "\x1b_Ga=t,s=1,v=1,i=7;AAAA/w==\x1b\\" + full,
	} {
		t.Run(name, func(t *testing.T) {
			d := newDisplay(20, 5)
			defer d.vt.Close()
			attachGrid(t, d, nil, 20, 5)
			d.output([]byte(data))
			if name == "graphics" && (d.graphics == nil || len(d.graphics.images) == 0) {
				t.Fatal("missing graphics fixture")
			}
			v, err := d.join(nil, 1, request{Viewport: true, Cols: 20, Rows: 7}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if v.origin.Y != 0 {
				t.Fatalf("unexpected padding: %v", v.origin)
			}
		})
	}
}

func TestSplitPaintResizeDuringAlternateScreen(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	d := newDisplay(42, 12)
	defer d.vt.Close()
	owner, err := d.join(nil, 1, request{Viewport: true, Cols: 42, Rows: 12}, master)
	if err != nil {
		t.Fatal(err)
	}
	peer, err := d.join(nil, 2, request{Viewport: true, Cols: 50, Rows: 15}, master)
	if err != nil {
		t.Fatal(err)
	}
	term := newTrackedStreamTerminal(t, 50, 15)
	var lines []string
	for i := range 23 {
		lines = append(lines, fmt.Sprintf("panel-%02d", i))
	}
	lines = append(lines, "latest answer", "status", "draft> x")
	d.output([]byte("\x1b[?7l" + strings.Join(lines, "\r\n") + "\x1b[?7h"))
	term.drain(t, peer)
	for _, rows := range []uint16{7, 15} {
		d.output([]byte(ansi.SetModeSynchronizedOutput + "\x1b[?1049h\x1b[Hpreview" + ansi.ResetModeSynchronizedOutput))
		term.drain(t, peer)
		if !term.emu.IsAltScreen() || strings.TrimSpace(term.emu.String()) != "preview" || term.emu.CursorPosition().Y != 0 {
			t.Fatalf("main history leaked to alternate: %q", term.emu.String())
		}
		if err := d.resize(owner, master, 42, rows); err != nil {
			t.Fatal(err)
		}
		term.drain(t, peer)
		d.output([]byte(ansi.SetModeSynchronizedOutput + "\x1b[?1049"))
		d.output([]byte("l\x1b[A\rstatus-new\x1b[K\x1b[B\rdraft> y\x1b[K" + ansi.ResetModeSynchronizedOutput))
		term.drain(t, peer)
		lines[len(lines)-2], lines[len(lines)-1] = "status-new", "draft> y"
		if got := d.vt.String(); got != strings.Join(lines[len(lines)-int(rows):], "\n") || d.vt.CursorPosition().Y != int(rows)-1 {
			t.Fatalf("main grid on return at height %d, cursor %v: %q", rows, d.vt.CursorPosition(), got)
		}
		if got := term.emu.String(); got != strings.Join(lines[len(lines)-15:], "\n") || term.emu.CursorPosition().Y != 14 || term.emu.IsAltScreen() {
			t.Fatalf("passive grid on return at height %d, cursor %v: %q", rows, term.emu.CursorPosition(), got)
		}
	}
	d.output([]byte("\x1b[?1049h\x1b[Hpreview"))
	late, err := d.join(nil, 3, request{Viewport: true, Cols: 45, Rows: 17}, master)
	if err != nil {
		t.Fatal(err)
	}
	joined := newTrackedStreamTerminal(t, 45, 17)
	if n := joined.drain(t, late); n != 1 || !joined.emu.IsAltScreen() || strings.TrimSpace(joined.emu.String()) != "preview" || d.viewers[0] != owner {
		t.Fatalf("late join in alternate screen: paints=%d grid=%q", n, joined.emu.String())
	}
	if _, err := d.input(late, master, request{Op: "write", Data: []byte("x")}, true); err != nil {
		t.Fatal(err)
	}
	joined.drain(t, late)
	const resume = ansi.SetModeSynchronizedOutput + "\x1b[?1049l\x1b[A\rupdated\x1b[K\x1b[B\rdraft> z" + ansi.ResetModeSynchronizedOutput + "\x1b[6n"
	d.output([]byte(resume))
	var raw []byte
	for late.out.count > 0 {
		raw = append(raw, nextPaint(t, late)...)
	}
	if string(raw) != resume {
		t.Fatalf("raw return or device query changed: %q", raw)
	}
	joined.feed(raw)
	lines[len(lines)-2], lines[len(lines)-1] = "updated", "draft> z"
	if got := joined.emu.String(); got != strings.Join(lines[len(lines)-17:], "\n") || joined.emu.CursorPosition().Y != 16 || joined.emu.IsAltScreen() || joined.ed2Count != 0 || len(joined.scrollback) != 0 {
		t.Fatalf("late owner returned at %v with grid %q", joined.emu.CursorPosition(), got)
	}
}

func TestSplitPaintReverseHandoffDuringPreview(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		historyRows                  int
		reconcile, erase, sequential bool
	}{
		{name: "bare"},
		{name: "reconcile", historyRows: 7, reconcile: true},
		{name: "erase before switch", historyRows: 7, erase: true},
		{name: "positioned redraw", erase: true, sequential: true},
		{name: "positioned redraw with scrollback", historyRows: 7, erase: true, sequential: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			master, slave, err := pty.Open()
			if err != nil {
				t.Fatal(err)
			}
			defer master.Close()
			defer slave.Close()
			d := newDisplay(97, 53)
			defer d.vt.Close()
			a, err := d.join(nil, 1, request{Viewport: true, Cols: 97, Rows: 53}, master)
			if err != nil {
				t.Fatal(err)
			}
			native := cvt.NewEmulator(97, 53)
			defer native.Close()
			var replies bytes.Buffer
			done := make(chan error, 1)
			go func() {
				_, err := io.Copy(&replies, native)
				done <- err
			}()
			paint := func() string {
				t.Helper()
				if a.out.count != 1 {
					t.Fatalf("expected a single update, got %d", a.out.count)
				}
				frame := nextPaint(t, a)
				if bytes.Contains(frame, []byte("\x1b[2J")) || bytes.Contains(frame, []byte("\x1b[3J")) {
					t.Fatal("unexpected screen or history clear")
				}
				if _, err := native.Write(frame); err != nil {
					t.Fatal(err)
				}
				return string(frame)
			}
			paint()
			var lines []string
			for i := range 50 {
				lines = append(lines, fmt.Sprintf("panel-%02d", i))
			}
			lines = append(lines, "latest reply", "status", "draft> preserved")
			if tc.erase {
				lines[50] = "END_TOK_2"
			}
			body := strings.Repeat("history\r\n", tc.historyRows) + strings.Join(lines, "\r\n")
			if tc.sequential {
				body = "\x1b[2J\x1b[3J\x1b[?7l" + strings.Replace(body, "\r\n", "\x1b[B\r", 52) + "\x1b[?7h"
			} else if tc.erase {
				body = strings.Repeat("history\r\n", 52+tc.historyRows) + "\x1b[H\x1b[J" + strings.Join(lines, "\r\n")
			}
			setup := ansi.SetModeSynchronizedOutput + "\x1b[H" + body + "\x1b[53;17H" + ansi.ResetModeSynchronizedOutput
			d.output([]byte(setup))
			if a.out.count != 1 || string(nextPaint(t, a)) != setup {
				t.Fatal("initial native frame changed")
			}
			if _, err := native.Write([]byte(setup)); err != nil {
				t.Fatal(err)
			}
			if tc.sequential && (!d.wrap.scrs[0].bottomPrompt || d.main.liveRows() != tc.historyRows) {
				t.Fatal("missing positioned bottom prompt or wrong initial history")
			}
			b, err := d.join(nil, 2, request{Viewport: true, Cols: 103, Rows: 58}, master)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := d.input(b, master, request{Op: "write", Data: []byte("z")}, true); err != nil {
				t.Fatal(err)
			}
			paint()
			if d.viewers[0] != b || native.CursorPosition() != uv.Pos(16, 52) || native.String() != strings.Join(lines, "\n") {
				t.Fatalf("before preview, cursor %v, grid %q", native.CursorPosition(), native.String())
			}
			wide := newTrackedStreamTerminal(t, 103, 58)
			wide.drain(t, b)
			prelude := ""
			wantReply := "\x1b[53;17R"
			if tc.erase {
				prelude = "\x1b[?7l\x1b[33A\r\x1b[C\x1b[J\r\x1b[1K\x1b[?7h"
				wantReply = "\x1b[20;1R"
			}
			d.output([]byte(ansi.SetModeSynchronizedOutput + prelude + "\x1b[?1049h\x1b[Hpreview" + ansi.ResetModeSynchronizedOutput))
			wide.drain(t, b)
			entry := paint()
			before, _, switched := strings.Cut(entry, "\x1b[?1049h")
			if !switched || strings.Contains(before, "\x1b[?6l") || strings.Contains(before, "\x1b[r") {
				t.Errorf("main cursor reset before alternate screen save: %q", before)
			}
			if !native.IsAltScreen() || strings.TrimSpace(native.String()) != "preview" || strings.Contains(entry, "latest reply") {
				t.Fatalf("projected preview duplicated or lost content: %q", entry)
			}
			if strings.Contains(before, "panel-00") || strings.Contains(before, "history") || strings.Contains(before, "draft>") {
				t.Fatal("replayed unchanged or erased main rows before preview")
			}
			if !tc.erase && before != "\x18"+ansi.SetModeSynchronizedOutput {
				t.Fatalf("unchanged main was repainted before preview: %q", before)
			}
			a.syncModes = tc.reconcile
			if _, err := d.input(a, master, request{Op: "write", Data: []byte{0x7f}}, true); err != nil {
				t.Fatal(err)
			}
			promotion := paint()
			if saves := strings.Count(entry+promotion, "\x1b[?1049h"); d.viewers[0] != a || !native.IsAltScreen() || saves != 1 {
				t.Errorf("reverse handoff: owner=%t alt=%t cursor saves=%d", d.viewers[0] == a, native.IsAltScreen(), saves)
			}
			const resume = "\x1b[?1049l\x1b[?2004h\x1b[6n"
			d.output([]byte(resume))
			if got := paint(); got != resume {
				t.Fatalf("raw return or query changed: %q", got)
			}
			if native.IsAltScreen() || native.CursorPosition() != d.vt.CursorPosition() || native.String() != d.vt.String() {
				t.Errorf("restored native cursor %v, canonical %v, same rows %t", native.CursorPosition(), d.vt.CursorPosition(), native.String() == d.vt.String())
			}
			lines[51], lines[52] = "new status", "new draft"
			if tc.erase {
				if native.CursorPosition() != uv.Pos(0, 19) || strings.TrimRight(native.String(), "\n") != strings.Join(lines[:19], "\n") {
					t.Errorf("saved main cursor %v, stale reply count %d", native.CursorPosition(), strings.Count(native.String(), "END_TOK_2"))
				}
				d.output([]byte(ansi.SetModeSynchronizedOutput + strings.Join(lines[19:], "\r\n") + ansi.ResetModeSynchronizedOutput))
			} else {
				d.output([]byte("\x1b[A\rnew status\x1b[K\x1b[B\rnew draft\x1b[K"))
			}
			paint()
			wide.drain(t, b)
			if tc.erase && (strings.Count(native.String(), "END_TOK_2") != 1 || strings.Count(wide.emu.String(), "END_TOK_2") != 1) {
				t.Errorf("reply count on narrow %d, wide %d", strings.Count(native.String(), "END_TOK_2"), strings.Count(wide.emu.String(), "END_TOK_2"))
			}
			if tc.sequential {
				prefix := strings.Repeat("\n", 5-min(5, tc.historyRows)) + strings.Repeat("history\n", min(5, tc.historyRows))
				if wide.emu.String() != prefix+strings.Join(lines, "\n") || wide.emu.CursorPosition() != uv.Pos(9, 57) || d.main.liveRows() != tc.historyRows {
					t.Errorf("wide prompt at %v, origin %v, live rows %d", wide.emu.CursorPosition(), b.origin, d.main.liveRows())
				}
			} else if tc.erase && strings.TrimRight(wide.emu.String(), "\n") != strings.Join(lines, "\n") {
				t.Error("wide main rows changed")
			}
			if native.String() != strings.Join(lines, "\n") || native.String() != d.vt.String() || native.CursorPosition() != d.vt.CursorPosition() || native.Scrollback().Len() != tc.historyRows {
				t.Errorf("relative edit at %v, canonical %v, scrollback %d", native.CursorPosition(), d.vt.CursorPosition(), native.Scrollback().Len())
			}
			native.Close()
			if err := <-done; err != nil || replies.String() != wantReply {
				t.Fatalf("cursor report %q, err=%v", replies.String(), err)
			}
		})
	}
}

func TestSplitPaintPreviewJoinWithoutPriorScroll(t *testing.T) {
	for _, tc := range []struct {
		name         string
		panels, rows int
		before       string
	}{
		{"filled", 55, 53, ""},
		{"short", 1, 61, strings.Repeat("cleared\r\n", 70)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			master, slave, err := pty.Open()
			if err != nil {
				t.Fatal(err)
			}
			defer master.Close()
			defer slave.Close()
			d := newDisplay(97, 58)
			defer d.vt.Close()
			join := func(id, cols, rows int) *viewer {
				t.Helper()
				v, err := d.join(nil, id, request{Viewport: true, Cols: uint16(cols), Rows: uint16(rows)}, master)
				if err != nil {
					t.Fatal(err)
				}
				return v
			}
			owner := join(1, 97, 58)
			join(2, 100, 57)
			var lines []string
			for i := range tc.panels {
				lines = append(lines, fmt.Sprintf("panel-%02d", i))
			}
			lines = append(lines, "last-reply", "status", "draft")
			d.output([]byte(tc.before + "\x1b[H\x1b[2J" + strings.Join(lines, "\r\n") + "\x1b[?1049hpreview"))
			late := join(3, 103, tc.rows)
			term := newTrackedStreamTerminal(t, 103, tc.rows)
			if term.drain(t, late) != 1 || !term.emu.IsAltScreen() || d.viewers[0] != owner || d.main.liveRows() != 0 {
				t.Fatal("late join changed ownership, repainted or exposed history")
			}
			if _, err := d.input(late, master, request{Op: "write", Data: []byte("z")}, true); err != nil {
				t.Fatal(err)
			}
			term.drain(t, late)
			d.output([]byte("\x1b[?1049l\rnew-draft\x1b[K"))
			term.drain(t, late)
			lines[len(lines)-1] = "new-draft"
			lines = lines[max(0, len(lines)-tc.rows):]
			want := strings.Join(lines, "\n") + strings.Repeat("\n", tc.rows-len(lines))
			pos := uv.Pos(9, len(lines)-1)
			if term.emu.String() != want || term.emu.CursorPosition() != pos || term.emu.CursorHidden() || term.emu.IsAltScreen() || term.ed2Count != 0 || len(term.scrollback) != 0 {
				t.Fatalf("late terminal at %v, want %v: %q", term.emu.CursorPosition(), pos, term.emu.String())
			}
			if d.vt.String() != want || d.vt.CursorPosition() != pos {
				t.Fatalf("canonical grid at %v, want %v: %q", d.vt.CursorPosition(), pos, d.vt.String())
			}
		})
	}
}

func TestSplitPaintHiddenCursorRelativeShrink(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	d := newDisplay(60, 10)
	defer d.vt.Close()
	owner, err := d.join(nil, 1, request{Viewport: true, Cols: 60, Rows: 10}, master)
	if err != nil {
		t.Fatal(err)
	}
	d.output([]byte("\x1b[?25l" + strings.Repeat("panel\r\n", 14) + "reply\r\ndraft> a\r\nstatus\x1b[A\x1b[9G"))
	if err := d.resize(owner, master, 45, 6); err != nil {
		t.Fatal(err)
	}
	d.output([]byte("b\x1b[?25h"))
	if pos := d.vt.CursorPosition(); pos.X != 9 || pos.Y != 4 || termLine(d.vt, 4) != "draft> ab" || termLine(d.vt, 5) != "status" {
		t.Fatalf("relative edit after hidden resize at %v:\n%s", pos, d.vt.String())
	}
}

func TestSplitPaintBusyDeferralResyncsWithoutED2OrAltReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		master, slave, err := pty.Open()
		if err != nil {
			t.Fatal(err)
		}
		defer master.Close()
		defer slave.Close()

		d := newDisplay(114, 65)
		defer d.vt.Close()
		primary, err := d.join(nil, 1, request{Viewport: true, Cols: 114, Rows: 65}, master)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, primary)

		server, peer := net.Pipe()
		defer peer.Close()
		passive, err := d.join(nil, 2, request{Viewport: true, Cols: 117, Rows: 61}, master)
		if err != nil {
			t.Fatal(err)
		}
		passive.conn = server
		passive.writing = true
		go passive.writeOutput()
		defer func() {
			d.leave(passive, master)
			<-passive.done
		}()

		emu := cvt.NewEmulator(117, 61)
		defer emu.Close()
		go io.Copy(io.Discard, emu)

		// Drain initial join frame.
		initFrame, err := readFrame(peer)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(initFrame, []byte("\x1b[2J")) {
			t.Fatalf("initial join emitted ED2: %q", initFrame)
		}
		_, _ = emu.Write(initFrame)

		// Populate baseline rows, then hold peer unread while streaming 20 rapid
		// ticks so passive.out.busy() triggers deferred flushProjected.
		var base bytes.Buffer
		for y := 1; y <= 60; y++ {
			fmt.Fprintf(&base, "\x1b[%d;1H\x1b[Kstable-row-%02d", y, y)
		}
		d.output(base.Bytes())
		nextPaint(t, primary)
		f, err := readFrame(peer)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = emu.Write(f)

		// Burst 20 ticks without reading peer -> triggers busy deferral (v.resync).
		for i := 1; i <= 20; i++ {
			d.output([]byte(fmt.Sprintf(ansi.SetModeSynchronizedOutput+"\x1b[60;1H\x1b[Ktick-%02d"+ansi.ResetModeSynchronizedOutput, i)))
			nextPaint(t, primary)
		}
		synctest.Wait()

		// Drain passive frames until tick-20 arrives; assert ZERO ED2 and ZERO spurious ?1049l.
		for !strings.Contains(emu.String(), "tick-20") {
			f, err := readFrame(peer)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(f, []byte("\x1b[2J")) {
				t.Fatalf("busy deferral flushProjected emitted ED2: %q", f)
			}
			if bytes.Contains(f, []byte("\x1b[?1049l")) {
				t.Fatalf("busy deferral flushProjected emitted spurious ?1049l: %q", f)
			}
			_, _ = emu.Write(f)
		}
		if !strings.Contains(emu.String(), "stable-row-01") || !strings.Contains(emu.String(), "tick-20") {
			t.Fatalf("passive viewer missed content after busy resync: %q", emu.String())
		}
	})
}

func runSplitPaintHarness() int {
	fd := int(os.Stdin.Fd())
	old, err := term.MakeRaw(fd)
	if err != nil {
		return 1
	}
	defer term.Restore(fd, old)

	writeAll := func(b []byte) {
		for len(b) > 0 {
			n, err := os.Stdout.Write(b)
			if err != nil {
				return
			}
			b = b[n:]
		}
	}

	var mu sync.Mutex
	curCols, curRows, _ := term.GetSize(fd)
	if curCols <= 0 || curRows <= 0 {
		curCols, curRows = 114, 65
	}
	seq := 0

	draw := func(tag string, cols, rows int, splitSync, clearAll bool, parkCol int) {
		mu.Lock()
		seq++
		n := seq
		mu.Unlock()

		var p1, p2 bytes.Buffer
		p1.WriteString("\x1b[?2026h\x1b[?25l")
		if clearAll {
			p1.WriteString("\x1b[2J\x1b[H")
		} else {
			p1.WriteString("\x1b[H")
		}
		put := func(b *bytes.Buffer, y int, s string) {
			if y < 1 || y > rows {
				return
			}
			if len(s) > cols {
				s = s[:cols]
			}
			fmt.Fprintf(b, "\x1b[%d;1H\x1b[0m\x1b[K%s", y, s)
		}
		put(&p1, 1, fmt.Sprintf("HDR [%s #%d %dx%d]", tag, n, cols, rows))
		put(&p1, 2, "LEFT-ANCHOR-LINE "+strings.Repeat("x", max(0, cols-30))+" RIGHT-END")
		mid := min(18, rows-4)
		for y := 3; y <= mid; y++ {
			put(&p1, y, fmt.Sprintf("R%02d [%s #%d] %s", y, tag, n, strings.Repeat(".", max(0, cols-20))))
		}
		for y := mid + 1; y <= rows-3; y++ {
			put(&p2, y, fmt.Sprintf("R%02d [%s #%d] %s", y, tag, n, strings.Repeat(".", max(0, cols-20))))
		}
		put(&p2, rows-2, fmt.Sprintf("STATUS [%s #%d %dx%d]", tag, n, cols, rows))
		put(&p2, rows-1, fmt.Sprintf("prompt> %s-%dx%d", tag, cols, rows))
		put(&p2, rows, "")
		if parkCol > 0 {
			fmt.Fprintf(&p2, "\x1b[%d;%dH\x1b[?25h\x1b[?2026l", rows-2, min(parkCol, cols))
		} else {
			fmt.Fprintf(&p2, "\x1b[%d;9H\x1b[?25h\x1b[?2026l", rows-1)
		}
		if splitSync {
			writeAll(p1.Bytes())
			time.Sleep(25 * time.Millisecond)
			writeAll(p2.Bytes())
			return
		}
		p1.Write(p2.Bytes())
		writeAll(p1.Bytes())
	}

	writeAll([]byte("\x1b[?2004h\x1b[?1004h\x1b[?2048h"))
	draw("INIT", curCols, curRows, false, false, 0)

	winch := make(chan os.Signal, 8)
	signal.Notify(winch, syscall.SIGWINCH)
	defer signal.Stop(winch)

	inCh := make(chan []byte, 16)
	go func() {
		defer close(inCh)
		var buf [4096]byte
		for {
			n, err := os.Stdin.Read(buf[:])
			if n > 0 {
				inCh <- bytes.Clone(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()

	var pending []byte
	for {
		select {
		case <-winch:
			c, r, err := term.GetSize(fd)
			if err == nil && c > 0 && r > 0 {
				mu.Lock()
				curCols, curRows = c, r
				mu.Unlock()
				draw("WINCH", c, r, false, false, 0)
			}
		case chunk, ok := <-inCh:
			if !ok {
				return 0
			}
			pending = append(pending, chunk...)
			// Ignore protocol sequences in this synthetic test command loop.
			for {
				idx := bytes.Index(pending, []byte("\x1b[48;"))
				if idx < 0 {
					break
				}
				end := bytes.IndexByte(pending[idx:], 't')
				if end < 0 {
					break
				}
				pending = append(pending[:idx], pending[idx+end+1:]...)
			}
			pending = bytes.ReplaceAll(pending, []byte("\x1b[I"), nil)
			pending = bytes.ReplaceAll(pending, []byte("\x1b[O"), nil)
			pending = bytes.ReplaceAll(pending, []byte("\x1b[200~"), nil)
			pending = bytes.ReplaceAll(pending, []byte("\x1b[201~"), nil)
			for {
				nl := bytes.IndexAny(pending, "\r\n")
				if nl < 0 {
					break
				}
				cmd := strings.TrimSpace(string(pending[:nl]))
				pending = pending[nl+1:]
				mu.Lock()
				c, r := curCols, curRows
				mu.Unlock()
				switch cmd {
				case "QUIT":
					return 0
				case "TICK":
					draw("TICK", c, r, false, false, 0)
				case "SPLIT":
					draw("SPLIT", c, r, true, true, 0)
				case "BURST":
					for i := 1; i <= 50; i++ {
						draw(fmt.Sprintf("B%02d", i), c, r, false, false, 0)
					}
				case "PARKR":
					draw("PARKR", c, r, false, false, c)
				case "SHORT":
					var b bytes.Buffer
					b.WriteString("\x1b[?2026h\x1b[?25l\x1b[2J\x1b[H")
					for y := 1; y <= 8; y++ {
						fmt.Fprintf(&b, "\x1b[%d;1H\x1b[KSHORT-%02d", y, y)
					}
					b.WriteString("\x1b[9;1H\x1b[Kprompt> short-done\x1b[9;9H\x1b[?25h\x1b[?2026l")
					writeAll(b.Bytes())
				}
			}
		}
	}
}

func TestSplitPaintRealTmuxAndRexUnequalSideBySide(t *testing.T) {
	tmuxPath, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}
	sockDir, err := os.MkdirTemp("/tmp", "ax-tm-sp-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "s")
	t.Cleanup(func() {
		_ = exec.Command(tmuxPath, "-S", sock, "kill-server").Run()
	})

	// Strictly 4 PTYs total: supervisor child + Rex viewer + tmux client + tmux pane.
	spec := isolate(t)
	spec.Cols, spec.Rows = 114, 65
	spec.Argv = []string{os.Args[0], "split-paint-harness"}
	inst := start(t, spec)
	t.Cleanup(func() { _ = Stop(context.Background(), inst.ID, inst.RunID) })

	cleanEnv := make([]string, 0, len(os.Environ())+5)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "TMUX=") || strings.HasPrefix(kv, "TMUX_PANE=") {
			continue
		}
		cleanEnv = append(cleanEnv, kv)
	}
	cleanEnv = append(cleanEnv, "AX_TEST_HELPER=1", "TERM=xterm-256color", "LANG=en_US.UTF-8", "LC_ALL=en_US.UTF-8")

	// 1. Launch Rex-sized viewer (114x65).
	rexCmd := exec.CommandContext(t.Context(), os.Args[0], "viewer", inst.ID, inst.RunID)
	rexCmd.Env = append(append([]string(nil), cleanEnv...), "TERM_PROGRAM=rex", "OSC7577_TOKEN=")
	rexTTY, err := pty.StartWithSize(rexCmd, &pty.Winsize{Cols: 114, Rows: 65})
	if err != nil {
		t.Fatal(err)
	}
	var rexMu sync.Mutex
	rexEmu := cvt.NewEmulator(114, 65)
	go io.Copy(io.Discard, rexEmu)
	rexED2 := 0
	rexDone := make(chan struct{})
	go func() {
		defer close(rexDone)
		var buf [16384]byte
		for {
			n, err := rexTTY.Read(buf[:])
			if n > 0 {
				rexMu.Lock()
				rexED2 += bytes.Count(buf[:n], []byte("\x1b[2J"))
				_, _ = rexEmu.Write(buf[:n])
				rexMu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		_, _ = rexTTY.Write([]byte{0x1d})
		time.Sleep(30 * time.Millisecond)
		_ = rexTTY.Close()
		if rexCmd.Process != nil {
			_ = rexCmd.Process.Kill()
			_ = rexCmd.Wait()
		}
		<-rexDone
		rexEmu.Close()
	})

	rexText := func() string {
		rexMu.Lock()
		defer rexMu.Unlock()
		return rexEmu.String()
	}
	rexLine := func(y int) string {
		rexMu.Lock()
		defer rexMu.Unlock()
		return termLine(rexEmu, y)
	}
	eventually(t, func() bool { return strings.Contains(rexText(), "114x65") })

	// 2. Launch real tmux 3.8 at 117x62 (117x61 pane + top status bar).
	tmuxOut := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), tmuxPath, append([]string{"-S", sock}, args...)...)
		cmd.Env = cleanEnv
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v failed: %v (%s)", args, err, out)
		}
		return string(out)
	}
	tmuxOut("-f", "/dev/null", "new-session", "-d", "-x", "117", "-y", "61", "-s", "sp", "/bin/sh", "-c", "sleep 60")
	tmuxOut("set-option", "-g", "status-position", "top")
	tmuxOut("set-option", "-g", "focus-events", "on")

	attach := exec.CommandContext(t.Context(), tmuxPath, "-S", sock, "attach-session", "-t", "sp")
	attach.Env = cleanEnv
	clientTTY, err := pty.StartWithSize(attach, &pty.Winsize{Cols: 117, Rows: 62})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = clientTTY.Close()
		if attach.Process != nil {
			_ = attach.Process.Kill()
			_ = attach.Wait()
		}
	})
	go io.Copy(io.Discard, clientTTY)

	clientFocused := func() (attached, focused bool) {
		flags := strings.TrimSpace(tmuxOut("list-clients", "-F", "#{client_flags}"))
		if flags == "" {
			return false, false
		}
		return true, strings.Contains(flags, "focused")
	}
	eventually(t, func() bool {
		attached, focused := clientFocused()
		return attached && focused &&
			strings.TrimSpace(tmuxOut("display-message", "-p", "-t", "sp:0.0", "#{pane_width}x#{pane_height}")) == "117x61"
	})
	_, _ = clientTTY.WriteString("\x1b[O")
	eventually(t, func() bool {
		attached, focused := clientFocused()
		return attached && !focused
	})
	tmuxOut("respawn-pane", "-k", "-t", "sp:0.0", os.Args[0], "viewer", inst.ID, inst.RunID)
	eventually(t, func() bool {
		return strings.Contains(tmuxOut("capture-pane", "-p", "-t", "sp:0.0"), "prompt> INIT-114x65")
	})

	histSize := func() int {
		t.Helper()
		n, err := strconv.Atoi(strings.TrimSpace(tmuxOut("display-message", "-p", "-t", "sp:0.0", "#{history_size}")))
		if err != nil {
			t.Fatalf("invalid history_size: %v", err)
		}
		return n
	}

	// Ensure Rex is focused primary (114x65).
	_, _ = rexTTY.WriteString("\x1b[I")
	eventually(t, func() bool { return strings.Contains(rexText(), "114x65") })

	// This harness redraws with CUP, never LF. The 61-row pane ends at
	// prompt row 64. No cropped headers belong in native history, even
	// transiently, and a resize must not lose or duplicate current rows.
	checkProjection := func(tag string) {
		t.Helper()
		prompt := "prompt> " + tag + "-114x65"
		eventually(t, func() bool { return rexLine(63) == prompt })
		all := strings.Split(strings.TrimSuffix(tmuxOut("capture-pane", "-p", "-S", "-", "-t", "sp:0.0"), "\n"), "\n")
		if len(all) != 61 || histSize() != 0 {
			t.Fatalf("%s: expected 61 visible rows without history, got %d total starting with %q", tag, len(all), all[0])
		}
		for i, row := range all {
			if want := rexLine(i + 3); row != want {
				t.Fatalf("%s: tmux row %d = %q, want Rex row %d = %q", tag, i+1, row, i+4, want)
			}
		}
	}
	// 3. Split-chunk ?2026h sync clear+redraw must NOT pollute passive tmux scrollback.
	hBefore := histSize()
	checkProjection("INIT")
	if err := Send(t.Context(), inst.ID, inst.RunID, "SPLIT", true, false); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		return strings.Contains(tmuxOut("capture-pane", "-p", "-t", "sp:0.0"), "prompt> SPLIT-114x65")
	})
	if got := histSize(); got != hBefore {
		t.Fatalf("split-sync redraw polluted passive tmux scrollback: before=%d after=%d", hBefore, got)
	}

	checkProjection("SPLIT")
	// 4. Passive tmux vertical resize burst (117x61 -> 117x57 -> 117x61 x3) must NOT
	// force Rex's size or pollute tmux scrollback with ED2 dumps.
	hBefore = histSize()
	for range 3 {
		if err := pty.Setsize(clientTTY, &pty.Winsize{Cols: 117, Rows: 58}); err != nil {
			t.Fatal(err)
		}
		eventually(t, func() bool {
			return strings.TrimSpace(tmuxOut("display-message", "-p", "-t", "sp:0.0", "#{pane_height}")) == "57"
		})
		if err := Send(t.Context(), inst.ID, inst.RunID, "TICK", true, false); err != nil {
			t.Fatal(err)
		}
		if err := pty.Setsize(clientTTY, &pty.Winsize{Cols: 117, Rows: 62}); err != nil {
			t.Fatal(err)
		}
		eventually(t, func() bool {
			return strings.TrimSpace(tmuxOut("display-message", "-p", "-t", "sp:0.0", "#{pane_height}")) == "61"
		})
	}
	// Let tmux's internal pane-resize timer deliver the final background
	// TIOCSWINSZ (117x61) while tmux is still blurred before checking stability.
	time.Sleep(350 * time.Millisecond)
	checkProjection("TICK")
	if got := histSize(); got != hBefore {
		t.Fatalf("passive tmux resize polluted scrollback: before=%d after=%d", hBefore, got)
	}
	if !strings.Contains(rexText(), "114x65") {
		t.Fatalf("passive tmux resize disturbed active Rex 114x65 size")
	}

	// 5. 50-frame streaming burst (triggers busy deferral on passive tmux) must add 0 scrollback.
	hBefore = histSize()
	if err := Send(t.Context(), inst.ID, inst.RunID, "BURST", true, false); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		return strings.Contains(tmuxOut("capture-pane", "-p", "-t", "sp:0.0"), "B50")
	})
	if got := histSize(); got != hBefore {
		t.Fatalf("streaming burst polluted passive tmux scrollback: before=%d after=%d", hBefore, got)
	}

	// 6. Rapid focus alternation Rex (114x65) <-> tmux (117x61) must cause ZERO
	// PTY resize, ZERO scrollback pollution, and ZERO broker ED2; then explicit
	// typing alternation with right-parked visible cursor verifies zero horizontal
	// shift, zero stale rows on Rex (61..64), zero stale cols on tmux (114..116).
	hBefore = histSize()
	rexMu.Lock()
	rexED2 = 0
	rexMu.Unlock()
	for range 3 {
		_, _ = rexTTY.WriteString("\x1b[O")
		_, _ = clientTTY.WriteString("\x1b[I")
		time.Sleep(40 * time.Millisecond)
		_, _ = clientTTY.WriteString("\x1b[O")
		_, _ = rexTTY.WriteString("\x1b[I")
		time.Sleep(40 * time.Millisecond)
	}
	if rt, tm := rexText(), tmuxOut("capture-pane", "-p", "-t", "sp:0.0"); !strings.Contains(rt, "114x65") || strings.Contains(tm, "WINCH-117x61") {
		t.Fatalf("focus alternation resized PTY between unequal clients:\nREX=%q\nTMUX=%q", rt[:min(len(rt), 300)], tm[:min(len(tm), 300)])
	}
	// Typing promotes the viewer, but the harness selects independently
	// between stdin and SIGWINCH. Wait for its resize redraw before Enter
	// so a late WINCH cannot overwrite TICK drawn at the previous size.
	typeTick := func(tty *os.File, screen func() string, size string) {
		t.Helper()
		if _, err := tty.WriteString("TICK"); err != nil {
			t.Fatal(err)
		}
		eventually(t, func() bool { return strings.Contains(screen(), "prompt> WINCH-"+size) })
		if _, err := tty.WriteString("\n"); err != nil {
			t.Fatal(err)
		}
		eventually(t, func() bool { return strings.Contains(screen(), "prompt> TICK-"+size) })
	}
	tmuxText := func() string { return tmuxOut("capture-pane", "-p", "-t", "sp:0.0") }
	for round := range 2 {
		_, _ = rexTTY.WriteString("\x1b[O")
		_, _ = clientTTY.WriteString("\x1b[I")
		typeTick(clientTTY, tmuxText, "117x61")
		// Park visible cursor on far right col 117 before switching back to 114-col Rex.
		if err := Send(t.Context(), inst.ID, inst.RunID, "PARKR", true, false); err != nil {
			t.Fatal(err)
		}
		eventually(t, func() bool {
			return strings.Contains(tmuxOut("capture-pane", "-p", "-t", "sp:0.0"), "prompt> PARKR-117x61")
		})
		eventually(t, func() bool {
			return strings.Contains(rexText(), "prompt> PARKR-117x61")
		})
		for y := 61; y < 65; y++ {
			if got := strings.TrimSpace(rexLine(y)); got != "" {
				t.Fatalf("round %d: stale row %d on passive 114x65 Rex: %q", round, y, got)
			}
		}

		_, _ = clientTTY.WriteString("\x1b[O")
		_, _ = rexTTY.WriteString("\x1b[I")
		typeTick(rexTTY, rexText, "114x65")
		if got := rexLine(1); !strings.HasPrefix(got, "LEFT-ANCHOR-LINE ") {
			t.Fatalf("round %d: Rex shifted horizontally after handoff from 117x61: %q", round, got)
		}
		eventually(t, func() bool {
			return strings.Contains(tmuxOut("capture-pane", "-p", "-t", "sp:0.0"), "prompt> TICK-114x65")
		})
		cap := tmuxOut("capture-pane", "-p", "-t", "sp:0.0")
		for rowIdx, line := range strings.Split(strings.TrimSuffix(cap, "\n"), "\n") {
			if len(line) > 114 && strings.TrimSpace(line[114:]) != "" {
				t.Fatalf("round %d: stale cols 114..116 on passive tmux row %d: %q", round, rowIdx, line)
			}
		}
	}
	if got := histSize(); got != hBefore {
		t.Fatalf("focus/typing alternation polluted tmux scrollback: before=%d after=%d", hBefore, got)
	}
	rexMu.Lock()
	gotED2 := rexED2
	rexMu.Unlock()
	if gotED2 != 0 {
		t.Fatalf("focus/typing alternation emitted %d broker ED2 clears on Rex", gotED2)
	}

	// 7. Content shrink/clear leaves zero stale rows below row 8 on passive tmux.
	if err := Send(t.Context(), inst.ID, inst.RunID, "SHORT", true, false); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		return strings.Contains(tmuxOut("capture-pane", "-p", "-t", "sp:0.0"), "prompt> short-done")
	})
	capShort := tmuxOut("capture-pane", "-p", "-t", "sp:0.0")
	for rowIdx, line := range strings.Split(strings.TrimSuffix(capShort, "\n"), "\n") {
		if rowIdx >= 10 && strings.TrimSpace(line) != "" {
			t.Fatalf("stale row %d on passive tmux after content clear: %q", rowIdx, line)
		}
	}

	// 8. Readiness stayed clean (focus/resize events and Enter-terminated commands never left a dangling draft).
	st, err := Readiness(t.Context(), inst.ID, inst.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if st.UnsubmittedDraft {
		t.Fatalf("focus/resize flow dirtied draft readiness: %+v", st)
	}

	_ = Send(t.Context(), inst.ID, inst.RunID, "QUIT", true, false)
}

func TestSplitPaintActiveSyncStreamNoMidFrameExpiry(t *testing.T) {
	t.Run("active sync stream past 1s emits single atomic passive frame", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			master, slave, err := pty.Open()
			if err != nil {
				t.Fatal(err)
			}
			defer master.Close()
			defer slave.Close()

			d := newDisplay(239, 65)
			defer d.vt.Close()
			primary, err := d.join(nil, 1, request{Viewport: true, Cols: 239, Rows: 65}, master)
			if err != nil {
				t.Fatal(err)
			}
			nextPaint(t, primary)
			rex, err := d.join(nil, 2, request{Viewport: true, Cols: 269, Rows: 78}, master)
			if err != nil {
				t.Fatal(err)
			}
			nextPaint(t, rex)
			tern, err := d.join(nil, 3, request{Viewport: true, Cols: 210, Rows: 59}, master)
			if err != nil {
				t.Fatal(err)
			}
			nextPaint(t, tern)

			// Stream an active ?2026h frame across 2.4s (> 1s idle timeout, < 30s hard cap).
			head := ansi.SetModeSynchronizedOutput + "\x1b[?25l\x1b[2J\x1b[H\x1b[3J"
			d.output([]byte(head))
			if got := string(nextPaint(t, primary)); got != head {
				t.Fatalf("primary did not receive raw head verbatim: %q", got)
			}
			for i := 1; i <= 12; i++ {
				time.Sleep(200 * time.Millisecond)
				synctest.Wait()
				chunk := fmt.Sprintf("chunk-%02d %s\r\n", i, strings.Repeat(".", 120))
				d.output([]byte(chunk))
				if got := string(nextPaint(t, primary)); got != chunk {
					t.Fatalf("chunk %d: primary raw passthrough altered: %q", i, got)
				}
				if rex.out.count != 0 || tern.out.count != 0 {
					t.Fatalf("chunk %d (t=%dms): syncTimer expired mid-active-stream: rex=%d tern=%d", i, i*200, rex.out.count, tern.out.count)
				}
			}
			tail := "\x1b[65;1H\x1b[Kprompt> final-after-2.4s\x1b[?25h" + ansi.ResetModeSynchronizedOutput
			d.output([]byte(tail))
			if got := string(nextPaint(t, primary)); got != tail {
				t.Fatalf("primary did not receive raw tail verbatim: %q", got)
			}
			if rex.out.count != 1 || tern.out.count != 1 {
				t.Fatalf("expected exactly 1 atomic passive paint each, got rex=%d tern=%d", rex.out.count, tern.out.count)
			}
			for name, v := range map[string]*viewer{"rex": rex, "tern": tern} {
				f := nextPaint(t, v)
				if bytes.Contains(f, []byte("\x1b[2J")) {
					t.Fatalf("%s passive paint emitted ED2: %q", name, f)
				}
				if !bytes.Contains(f, []byte("prompt> final-after-2.4s")) {
					t.Fatalf("%s passive paint missing final prompt: %q", name, f)
				}
			}
		})
	})

	t.Run("idle abandoned sync still expires at 1s and trickling never-closed sync hits hard cap", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			d := newDisplay(80, 24)
			defer d.vt.Close()
			primary, err := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, nil)
			if err != nil {
				t.Fatal(err)
			}
			nextPaint(t, primary)
			peer, err := d.join(nil, 2, request{Viewport: true, Cols: 80, Rows: 24}, nil)
			if err != nil {
				t.Fatal(err)
			}
			nextPaint(t, peer)

			// Idle abandoned sync expires after 1s.
			d.output([]byte(ansi.SetModeSynchronizedOutput + "idle-abandoned"))
			nextPaint(t, primary)
			time.Sleep(1100 * time.Millisecond)
			synctest.Wait()
			if peer.out.count == 0 || !bytes.Contains(nextPaint(t, peer), []byte("idle-abandoned")) {
				t.Fatal("idle abandoned sync did not expire after 1s")
			}

			// Continuously trickling never-closed sync must still unfreeze at syncMaxHold.
			d.output([]byte(ansi.SetModeSynchronizedOutput + "\x1b[2J\x1b[Htrickle-start"))
			nextPaint(t, primary)
			for i := 1; i <= 62; i++ {
				time.Sleep(500 * time.Millisecond)
				synctest.Wait()
				d.output([]byte(fmt.Sprintf("\x1b[2;1H\x1b[Ktrickle-%02d", i)))
				nextPaint(t, primary)
			}
			if peer.out.count == 0 {
				t.Fatal("continuously trickling unclosed sync froze passive viewer past syncMaxHold")
			}
			var combined bytes.Buffer
			for peer.out.count > 0 {
				combined.Write(nextPaint(t, peer))
			}
			if !bytes.Contains(combined.Bytes(), []byte("trickle-62")) {
				t.Fatalf("passive viewer did not recover after hard cap: %q", combined.String())
			}
		})
	})
}

func TestSplitPaintPrimaryAndPassiveConvergenceOnOMPSigwinchClear(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()

	d := newDisplay(117, 61)
	defer d.vt.Close()
	tmux, err := d.join(nil, 1, request{Viewport: true, Cols: 117, Rows: 61}, master)
	if err != nil {
		t.Fatal(err)
	}
	rex, err := d.join(nil, 2, request{Viewport: true, Cols: 114, Rows: 65}, master)
	if err != nil {
		t.Fatal(err)
	}

	type trackedTerm struct {
		emu     *cvt.Emulator
		parser  *ansi.Parser
		syncing bool
		ed2     int
	}
	newTracked := func(cols, rows int) *trackedTerm {
		tt := &trackedTerm{
			emu:    cvt.NewEmulator(cols, rows),
			parser: ansi.NewParser(),
		}
		go io.Copy(io.Discard, tt.emu)
		tt.parser.SetHandler(ansi.Handler{
			HandleCsi: func(cmd ansi.Cmd, params ansi.Params) {
				if cmd.Prefix() == '?' && cmd.Intermediate() == 0 && (cmd.Final() == 'h' || cmd.Final() == 'l') {
					on := cmd.Final() == 'h'
					for _, raw := range params {
						if !raw.HasMore() && raw.Param(-1) == int(ansi.ModeSynchronizedOutput) {
							tt.syncing = on
						}
					}
				}
			},
		})
		return tt
	}
	feed := func(tt *trackedTerm, data []byte) {
		tt.ed2 += bytes.Count(data, []byte("\x1b[2J"))
		for _, b := range data {
			tt.parser.Advance(b)
		}
		_, _ = tt.emu.Write(data)
	}
	drain := func(v *viewer, tt *trackedTerm) int {
		n := 0
		for v.out.count > 0 {
			feed(tt, nextPaint(t, v))
			n++
		}
		return n
	}

	tmuxTerm := newTracked(117, 61)
	defer tmuxTerm.emu.Close()
	rexTerm := newTracked(114, 65)
	defer rexTerm.emu.Close()
	drain(tmux, tmuxTerm)
	drain(rex, rexTerm)

	buildOMPFrame := func(tag string, cols, rows int) (head, body string) {
		head = ansi.SetModeSynchronizedOutput + "\x1b[?25l\x1b[2J\x1b[H\x1b[3J"
		var b strings.Builder
		fmt.Fprintf(&b, "HDR [%s %dx%d] LEFT-ANCHOR %s", tag, cols, rows, strings.Repeat(".", max(0, cols-35)))
		for y := 2; y <= rows-2; y++ {
			fmt.Fprintf(&b, "\r\nR%02d [%s %dx%d] %s", y, tag, cols, rows, strings.Repeat("-", max(0, cols-25)))
		}
		fmt.Fprintf(&b, "\r\nSTATUS [%s %dx%d]\r\nprompt> %s-%dx%d\x1b[%d;10H\x1b[?25h%s",
			tag, cols, rows, tag, cols, rows, rows, ansi.ResetModeSynchronizedOutput)
		return head, b.String()
	}

	// 1. Initial 117x61 frame on tmux primary.
	h1, b1 := buildOMPFrame("INIT", 117, 61)
	d.output([]byte(h1 + b1))
	drain(tmux, tmuxTerm)
	drain(rex, rexTerm)
	if !strings.Contains(termLine(rexTerm.emu, 60), "prompt> INIT-117x61") {
		t.Fatalf("passive Rex missed initial prompt: %q", termLine(rexTerm.emu, 60))
	}

	// 2. Focus-in alone on Rex stays stable; typing promotes Rex (114x65) and
	// split-chunk OMP SIGWINCH clear (?2026h+2J+H+3J ... body+?2026l) converges cleanly.
	if _, err := d.input(rex, master, request{Op: "write", Data: []byte("\x1b[I")}, false); err != nil {
		t.Fatal(err)
	}
	if d.viewers[0] != tmux || rex.out.count != 0 || tmux.out.count != 0 {
		t.Fatalf("focus-in stole ownership or repainted: owner=%v rex=%d tmux=%d", d.viewers[0] == tmux, rex.out.count, tmux.out.count)
	}
	if _, err := d.input(rex, master, request{Op: "write", Data: []byte("a")}, true); err != nil {
		t.Fatal(err)
	}
	tmuxTerm.ed2 = 0
	drain(rex, rexTerm)
	drain(tmux, tmuxTerm)

	h2, b2 := buildOMPFrame("WINCH", 114, 65)
	d.output([]byte(h2))
	drain(rex, rexTerm)
	if !rexTerm.syncing {
		t.Fatal("primary Rex not sync-protected (?2026h) during split OMP SIGWINCH clear")
	}
	if tmux.out.count != 0 {
		t.Fatalf("passive tmux painted mid-sync clear: count=%d", tmux.out.count)
	}
	// Passive tmux stays frozen on previous content (never blanked).
	if !strings.Contains(termLine(tmuxTerm.emu, 60), "prompt> INIT-117x61") {
		t.Fatalf("passive tmux lost previous frame during split clear: %q", termLine(tmuxTerm.emu, 60))
	}

	d.output([]byte(b2))
	drain(rex, rexTerm)
	drain(tmux, tmuxTerm)
	if rexTerm.syncing || tmuxTerm.syncing {
		t.Fatalf("sync left open after WINCH frame: rex=%v tmux=%v", rexTerm.syncing, tmuxTerm.syncing)
	}
	if tmuxTerm.ed2 != 0 {
		t.Fatalf("passive tmux received %d ED2 clears on WINCH", tmuxTerm.ed2)
	}
	if got := termLine(rexTerm.emu, 0); !strings.HasPrefix(got, "HDR [WINCH 114x65] LEFT-ANCHOR") {
		t.Fatalf("primary Rex row 0 did not converge left-anchored: %q", got)
	}
	if got := termLine(rexTerm.emu, 64); !strings.Contains(got, "prompt> WINCH-114x65") {
		t.Fatalf("primary Rex prompt did not converge: %q", got)
	}
	if got := termLine(tmuxTerm.emu, 60); !strings.Contains(got, "prompt> WINCH-114x65") {
		t.Fatalf("passive tmux prompt did not converge: %q", got)
	}
	for y := range 61 {
		for x := 114; x < 117; x++ {
			if c := tmuxTerm.emu.CellAt(x, y).Content; c != " " {
				t.Fatalf("passive tmux stale cell at (%d,%d)=%q", x, y, c)
			}
		}
	}

	// 3. Mid-sync ownership handoff: Rex receives ?2026h+2J+H+3J, then user types
	// in tmux (117x61) BEFORE body+?2026l arrives. Both halves must converge cleanly
	// with ?2026h closed and zero stale rows on demoted Rex.
	h3, b3 := buildOMPFrame("STALE", 114, 65)
	d.output([]byte(h3))
	drain(rex, rexTerm)
	if !rexTerm.syncing {
		t.Fatal("primary Rex expected ?2026h open before mid-sync steal")
	}
	rexTerm.ed2 = 0
	if _, err := d.input(tmux, master, request{Op: "write", Data: []byte("b")}, true); err != nil {
		t.Fatal(err)
	}
	// Neither viewer should paint mid-sync before the in-flight frame closes.
	if tmux.out.count != 0 || rex.out.count != 0 {
		t.Fatalf("mid-sync focus steal painted prematurely: tmux=%d rex=%d", tmux.out.count, rex.out.count)
	}
	// Complete in-flight frame, then emit tmux's 117x61 SIGWINCH redraw.
	d.output([]byte(b3))
	drain(tmux, tmuxTerm)
	drain(rex, rexTerm)
	h4, b4 := buildOMPFrame("STEAL", 117, 61)
	d.output([]byte(h4 + b4))
	drain(tmux, tmuxTerm)
	drain(rex, rexTerm)
	if rexTerm.syncing || tmuxTerm.syncing {
		t.Fatalf("sync left open after mid-sync focus steal: rex=%v tmux=%v", rexTerm.syncing, tmuxTerm.syncing)
	}
	if rexTerm.ed2 != 0 {
		t.Fatalf("demoted passive Rex received %d ED2 clears", rexTerm.ed2)
	}
	if got := termLine(tmuxTerm.emu, 60); !strings.Contains(got, "prompt> STEAL-117x61") {
		t.Fatalf("promoted tmux primary missed STEAL prompt: %q", got)
	}
	if got := termLine(rexTerm.emu, 60); !strings.Contains(got, "prompt> STEAL-117x61") {
		t.Fatalf("demoted Rex passive missed STEAL prompt: %q", got)
	}
	for y := 61; y < 65; y++ {
		if got := strings.TrimSpace(termLine(rexTerm.emu, y)); got != "" {
			t.Fatalf("demoted Rex passive has stale row %d: %q", y, got)
		}
	}
}
