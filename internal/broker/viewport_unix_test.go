//go:build darwin || linux

package broker

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"charm.land/cvt"
	"github.com/charmbracelet/x/ansi"
	"github.com/creack/pty"
)

func attachGrid(t testing.TB, d *display, master *os.File, cols, rows uint16) *viewer {
	t.Helper()
	v, err := d.join(nil, 0, request{Cols: cols, Rows: rows}, master)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func nextPaint(t testing.TB, v *viewer) []byte {
	t.Helper()
	if v.out.count == 0 {
		t.Fatal("no viewport update")
	}
	data, _ := v.out.take()
	return data
}

func TestViewportFollowsCursorWithoutWrappingOrRepeatingQueries(t *testing.T) {
	d := newDisplay(120, 40)
	defer d.vt.Close()
	first := attachGrid(t, d, nil, 120, 40)
	nextPaint(t, first)
	d.output([]byte("\x1b[?1049h\x1b[?1h\x1b[?2004h\x1b[?1004h\x1b[1;1Hhome\x1b[29;92Hanchor\x1b[40;85H\x1b[32m" + strings.Repeat("x", 30) + "界abcd"))
	nextPaint(t, first)
	phone := attachGrid(t, d, nil, 36, 12)
	term := cvt.NewEmulator(36, 12)
	defer term.Close()
	frame := nextPaint(t, phone)
	if strings.Contains(string(frame), "\x1b[?1004h") || !bytes.Contains(frame, []byte("\x1b[?1h")) || !bytes.Contains(frame, []byte("\x1b[?2004h")) {
		t.Fatalf("unexpected keyboard or focus modes: %q", frame)
	}
	term.Write(frame)
	if !term.IsAltScreen() || term.CellAt(7, 0).Content != "a" || term.CellAt(30, 11).Content != "界" || term.CellAt(35, 11).Content != "d" || term.CellAt(35, 11).Style.IsZero() {
		t.Fatalf("right margin wrapped or lost style: %q", term.String())
	}
	for _, chunk := range []string{"\x1b]52;c;private", "payload\a\x1b[6", "n\x1b[?2004l\x1b[40;118H!\x1b[K"} {
		d.output([]byte(chunk))
		if got := string(nextPaint(t, first)); got != chunk {
			t.Fatalf("primary lost native controls: %q", got)
		}
	}
	frame = nextPaint(t, phone)
	for _, bad := range []string{"\x1b]", "private", "payload", "\x1b[6n", "anchor", "\x1b[2J"} {
		if bytes.Contains(frame, []byte(bad)) {
			t.Fatalf("unrelated redraw or control replay: %q", frame)
		}
	}
	if !bytes.Contains(frame, []byte("\x1b[?2004l")) || phone.out.count != 0 {
		t.Fatalf("lost mode change or spurious output: %q", frame)
	}
	term.Write(frame)
	if term.CellAt(33, 11).Content != "!" || term.CellAt(35, 11).Content != " " || term.CellAt(7, 0).Content != "a" {
		t.Fatalf("stale or misplaced cells: %q", term.String())
	}
	d.output([]byte("\x1b[H"))
	term.Write(nextPaint(t, phone))
	if !strings.HasPrefix(term.String(), "home") || strings.Contains(term.String(), "anchor") {
		t.Fatalf("did not pan back: %q", term.String())
	}
	d.output([]byte("\x1b[?1049lmain"))
	term.Write(nextPaint(t, phone))
	if term.IsAltScreen() || strings.TrimRight(term.String(), "\n") != "main" {
		t.Fatalf("did not restore main screen: %q", term.String())
	}
}

func TestViewportFollowsOutputAboveStationaryCursor(t *testing.T) {
	d := newDisplay(96, 32)
	defer d.vt.Close()
	first := attachGrid(t, d, nil, 96, 32)
	nextPaint(t, first)
	d.output([]byte("\x1b[32;1Hstatus\x1b[30;1Hedit"))
	nextPaint(t, first)
	small := attachGrid(t, d, nil, 40, 12)
	term := cvt.NewEmulator(40, 12)
	defer term.Close()
	term.Write(nextPaint(t, small))

	// Row 19 and the cursor just fit. The footer and row 18 do not.
	d.output([]byte("\x1b[18;1Hold\x1b[19;1H\x1b[32mreply界\x1b[m\x1b[30;5H"))
	nextPaint(t, first)
	check := func(v *viewer, screen *cvt.Emulator) {
		t.Helper()
		frame := nextPaint(t, v)
		screen.Write(frame)
		pos := screen.CursorPosition()
		if pos.X != 4 || pos.Y != 11 || screen.CellAt(5, 0).Content != "界" || screen.CellAt(5, 0).Style.IsZero() ||
			!strings.HasPrefix(screen.String(), "reply界") || !strings.HasSuffix(screen.String(), "edit") {
			t.Fatalf("cursor %v, grid %q, frame %q", pos, screen.String(), frame)
		}
	}
	check(small, term)
	late := attachGrid(t, d, nil, 40, 12)
	other := cvt.NewEmulator(40, 12)
	defer other.Close()
	check(late, other)

	// A separate cursor restore must recover the same crop.
	d.output([]byte("\x1b[32;1Hupdated"))
	nextPaint(t, first)
	term.Write(nextPaint(t, small))
	d.output([]byte("\x1b[30;5H"))
	nextPaint(t, first)
	check(small, term)

	if err := d.resize(small, nil, 96, 32); err != nil {
		t.Fatal(err)
	}
	term.Resize(96, 32)
	term.Write(nextPaint(t, small))
	if term.String() != d.vt.String() || term.CursorPosition() != d.vt.CursorPosition() {
		t.Fatalf("expanded viewport differs from primary: %q", term.String())
	}
}

func TestViewportSynchronizedRedraw(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	d := newDisplay(40, 8)
	defer d.vt.Close()
	join := func(cols, rows uint16) *viewer {
		t.Helper()
		v, err := d.join(nil, 1, request{Viewport: true, Cols: cols, Rows: rows}, master)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	owner := join(48, 10)
	nextPaint(t, owner)
	const stable = "\x1b[7;1Hstable界"
	const draft = "\x1b[10;1Hdraft> abc"
	d.output([]byte("header" + stable + "\x1b[8;1Hbusy\x1b[9;1Hold" + draft))
	nextPaint(t, owner)
	desktop, small := join(48, 10), join(18, 4)
	a, b := cvt.NewEmulator(48, 10), cvt.NewEmulator(18, 4)
	defer a.Close()
	defer b.Close()
	a.Write(nextPaint(t, desktop))
	b.Write(nextPaint(t, small))

	// A clear, temporary cursor excursion, and final prompt are separate
	// PTY reads. Only the responder may receive the query during the frame.
	send := func(chunk string) {
		t.Helper()
		d.output([]byte(chunk))
		if raw := string(nextPaint(t, owner)); raw != chunk {
			t.Fatalf("responder got %q, want %q", raw, chunk)
		}
	}
	for _, chunk := range []string{"\x1b[?20", "26h\x1b[?25l\x1b[2J\x1b[H", "\x1b[1;43Htemp\x1b[6n", "\x1b[1;1H\x1b[Kheader" + stable, "\x1b[8;1H\x1b[32mbusy\x1b[m", draft + "\x1b[?25h\x1b[?202"} {
		send(chunk)
		if desktop.out.count != 0 || small.out.count != 0 {
			t.Fatalf("published an intermediate grid after %q", chunk)
		}
	}
	late := join(18, 4)
	if late.out.count != 0 {
		t.Fatal("joined a partial frame")
	}
	send("6l")
	for v, term := range map[*viewer]*cvt.Emulator{desktop: a, small: b} {
		frame := string(nextPaint(t, v))
		if v.out.count != 0 || !strings.HasPrefix(frame, ansi.SetModeSynchronizedOutput) || !strings.HasSuffix(frame, ansi.ResetModeSynchronizedOutput) {
			t.Fatalf("expected one synchronized update, got %q", frame)
		}
		for _, stale := range []string{"\x1b[2J", "\x1b[6n", "temp", "stable", "header", "draft"} {
			if strings.Contains(frame, stale) {
				t.Fatalf("unnecessary redraw or leaked query: %q", frame)
			}
		}
		term.WriteString(frame)
		pos := term.CursorPosition()
		if term.CursorHidden() || pos.X != 10 || pos.Y != term.Height()-1 || term.CellAt(0, pos.Y-2).Style.IsZero() ||
			!strings.HasSuffix(term.String(), "stable界\nbusy\n\ndraft> abc") {
			t.Fatalf("stale row, style or cursor: %v, %q", pos, term.String())
		}
	}
	if a.String() != d.vt.String() || !bytes.Contains(nextPaint(t, late), []byte("draft> abc")) {
		t.Fatal("completed frame differs across attachments")
	}
	if size, err := pty.GetsizeFull(slave); err != nil || size.Cols != 48 || size.Rows != 10 {
		t.Fatalf("projection resized shared PTY: %+v, %v", size, err)
	}

	d.scroll(small, 2)
	b.Write(nextPaint(t, small))
	if !b.CursorHidden() || strings.Contains(b.String(), "draft") {
		t.Fatalf("history did not stay local: %q", b.String())
	}
	// The next clear shares a read with the previous commit. A scrolled
	// terminal returning live must wait for the second complete draft.
	d.output([]byte(ansi.SetModeSynchronizedOutput + "d" + ansi.ResetModeSynchronizedOutput + ansi.SetModeSynchronizedOutput + "\x1b[H\x1b[2J"))
	a.Write(nextPaint(t, desktop))
	if desktop.out.count != 0 || !strings.HasSuffix(a.String(), "draft> abcd") || small.out.count != 0 {
		t.Fatalf("coalesced commits or disturbed history: %q", a.String())
	}
	d.scroll(small, 0)
	if small.out.count != 0 {
		t.Fatal("returned live onto the incomplete clear")
	}
	d.output([]byte(stable + draft + "de" + ansi.ResetModeSynchronizedOutput))
	b.Write(nextPaint(t, small))
	if b.CursorHidden() || b.CursorPosition().X != 12 || !strings.HasSuffix(b.String(), "draft> abcde") {
		t.Fatalf("lost draft on return: %q", b.String())
	}
}

func TestViewportAbandonedSynchronizedUpdate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := newDisplay(48, 10)
		defer d.vt.Close()
		attachGrid(t, d, nil, 48, 10)
		peer := attachGrid(t, d, nil, 48, 10)
		nextPaint(t, peer)
		d.output([]byte(ansi.SetModeSynchronizedOutput + "working"))
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if !bytes.Contains(nextPaint(t, peer), []byte("working")) {
			t.Fatal("missing DECRST froze the terminal")
		}
		d.output([]byte(" again"))
		if !bytes.Contains(nextPaint(t, peer), []byte("working again")) {
			t.Fatal("terminal did not resume incremental output")
		}
	})
}

func TestViewportPromotionAndHeadlessRecovery(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	d := newDisplay(80, 24)
	defer d.vt.Close()
	check := func(cols, rows uint16) {
		t.Helper()
		ws, err := pty.GetsizeFull(slave)
		if err != nil || ws.Cols != cols || ws.Rows != rows || d.vt.Width() != int(cols) || d.vt.Height() != int(rows) {
			t.Fatalf("expected %dx%d; PTY %+v, grid %v, err %v", cols, rows, ws, d.vt.Bounds(), err)
		}
	}
	desktop := attachGrid(t, d, master, 138, 48)
	phone := attachGrid(t, d, master, 37, 27)
	third := attachGrid(t, d, master, 102, 33)
	check(138, 48)
	if err := d.resize(phone, master, 46, 14); err != nil {
		t.Fatal(err)
	}
	if err := d.resize(third, master, 111, 35); err != nil {
		t.Fatal(err)
	}
	check(138, 48)
	if err := d.resize(desktop, master, 130, 41); err != nil {
		t.Fatal(err)
	}
	if err := d.resize(desktop, master, 0, 0); err != nil {
		t.Fatal(err)
	}
	check(130, 41)
	d.output([]byte("\x1b[41;117Hprompt\x1b]52;c;hidden"))
	for phone.out.count != 0 {
		nextPaint(t, phone)
	}
	d.leave(desktop, master)
	check(46, 14)
	d.output([]byte("suffix\a"))
	for range 2 {
		frame := string(nextPaint(t, phone))
		if strings.Contains(frame, "suffix") || !strings.Contains(frame, "prompt") {
			t.Fatalf("unsafe or missing prompt after promotion: %q", frame)
		}
	}
	d.output([]byte("\x1b[6n"))
	if got := string(nextPaint(t, phone)); got != "\x1b[6n" {
		t.Fatalf("promoted viewer did not become responder: %q", got)
	}
	d.leave(third, master)
	check(46, 14)
	d.leave(phone, master)
	d.output([]byte("\x1b[14;32Hheadless"))
	check(46, 14)
	rejoined := attachGrid(t, d, master, 28, 8)
	check(28, 8)
	if got := string(nextPaint(t, rejoined)); !strings.Contains(got, "headless") || strings.Contains(got, "\x1b[6n") {
		t.Fatalf("lost detached output or replayed request: %q", got)
	}
}

func TestViewportNativeResizeAndSharedInput(t *testing.T) {
	i := start(t, isolate(t))
	desktop, err := Open(t.Context(), i.ID, i.RunID, 132, 41)
	if err != nil {
		t.Fatal(err)
	}
	defer desktop.Close()
	until(t, desktop, "ready")
	cmd := exec.CommandContext(t.Context(), os.Args[0], "viewer", i.ID, i.RunID)
	tty, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: 38, Rows: 22})
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	until(t, tty, "ready")
	if err := pty.Setsize(tty, &pty.Winsize{Cols: 42, Rows: 16}); err != nil {
		t.Fatal(err)
	}
	if got := until(t, tty, "\x1b[?6l\x1b[r\x1b[?7h"); strings.Contains(got, "\x1b[2J") {
		t.Fatalf("full viewport repaint emitted destructive ED2: %q", got)
	}
	if _, err := desktop.Write([]byte("si")); err != nil {
		t.Fatal(err)
	}
	tty.Write([]byte("ze\r"))
	until(t, desktop, "41 132")
	until(t, tty, "41 132")
	desktop.Close()
	if got := until(t, tty, "\x1b[?6l\x1b[r\x1b[?7h"); strings.Contains(got, "\x1b[2J") {
		t.Fatalf("full viewport repaint emitted destructive ED2: %q", got)
	}
	tty.Write([]byte("size\r"))
	until(t, tty, "16 42")
	if err := pty.Setsize(tty, &pty.Winsize{Cols: 65, Rows: 25}); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		tty.Write([]byte("size\r"))
		return strings.Contains(until(t, tty, "\n"), "25 65")
	})
	tty.Write([]byte{0x1d})
	io.Copy(io.Discard, tty)
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	until(t, open(t, i), "25 65")
}

func BenchmarkViewportOutput(b *testing.B) {
	for _, name := range []string{"desktop", "desktop+phone"} {
		b.Run(name, func(b *testing.B) {
			d := newDisplay(160, 48)
			defer d.vt.Close()
			d.output([]byte(strings.Repeat("x", 160*48)))
			first := attachGrid(b, d, nil, 160, 48)
			nextPaint(b, first)
			var phone *viewer
			if name == "desktop+phone" {
				phone = attachGrid(b, d, nil, 38, 18)
				nextPaint(b, phone)
			}
			data := []byte("\x1b[48;150Ha")
			var sent int
			b.ReportAllocs()
			for b.Loop() {
				data[len(data)-1] ^= 1
				d.output(data)
				frame, _ := first.out.take()
				sent += len(frame)
				if phone != nil {
					frame, _ = phone.out.take()
					sent += len(frame)
				}
			}
			b.ReportMetric(float64(sent)/float64(b.N), "wire-B/op")
		})
	}
}
