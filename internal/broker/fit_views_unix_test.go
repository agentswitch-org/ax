//go:build darwin || linux

package broker

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/cvt"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/creack/pty"
)

// trackedStreamTerminal replays broker output into a real cvt.Emulator and
// parallel wrapTracker, capturing native scrollback lines with exact soft-wrap
// metadata and verifying zero destructive ED2 clears.
type trackedStreamTerminal struct {
	emu        *cvt.Emulator
	wt         *wrapTracker
	scrollback []historyLine
	ed2Count   int
}

func newTrackedStreamTerminal(t testing.TB, cols, rows int) *trackedStreamTerminal {
	t.Helper()
	tt := &trackedStreamTerminal{
		emu: cvt.NewEmulator(cols, rows),
		wt:  newWrapTracker(cols, rows),
	}
	go io.Copy(io.Discard, tt.emu)
	t.Cleanup(func() { tt.emu.Close() })
	tt.emu.Scrollback().SetSink(func(line uv.Line) {
		tt.scrollback = append(tt.scrollback, makeHistoryLine(line, tt.wt.popScrolledMain()))
	})
	return tt
}

func (tt *trackedStreamTerminal) feed(frame []byte) {
	tt.ed2Count += bytes.Count(frame, []byte("\x1b[2J"))
	tt.wt.write(frame)
	if tt.wt.breakMainBefore && len(tt.scrollback) > 0 {
		tt.scrollback[len(tt.scrollback)-1].wrapped = false
		tt.wt.breakMainBefore = false
	}
	_, _ = tt.emu.Write(frame)
	tt.wt.reconcile(tt.emu.CursorPosition(), tt.emu.IsAltScreen())
}

func (tt *trackedStreamTerminal) drain(t testing.TB, v *viewer) int {
	t.Helper()
	n := 0
	for v.out.count > 0 {
		tt.feed(nextPaint(t, v))
		n++
	}
	return n
}

// joinedLogicalLines reconstructs the full logical stream from native
// scrollback + visible rows using only explicit DECAWM soft-wrap bits.
func (tt *trackedStreamTerminal) joinedLogicalLines() []string {
	raw := make([]historyLine, 0, len(tt.scrollback)+tt.emu.Height())
	raw = append(raw, tt.scrollback...)
	h := tt.emu.Height()
	w := tt.emu.Width()
	last := -1
	for y := h - 1; y >= 0; y-- {
		for x := range w {
			c := tt.emu.CellAt(x, y)
			if c.Width > 0 && (c.Content != " " || !c.Style.IsZero() || sanitizeLink(c.Link).URL != "") {
				last = y
				break
			}
		}
		if last >= 0 {
			break
		}
	}
	for y := 0; y <= last; y++ {
		rw := tt.wt.rowAt(y)
		if y == last {
			rw.wrapped = false
			rw.wrapCols = 0
		}
		var cells uv.Line
		if rw.wrapped && int(rw.wrapCols) > 0 && int(rw.wrapCols) <= w {
			cells = make(uv.Line, int(rw.wrapCols))
			for x := range cells {
				cells[x] = *tt.emu.CellAt(x, y)
			}
		} else {
			end := w
			for end > 0 && isEmptyDisplayCell(tt.emu.CellAt(end-1, y)) {
				end--
			}
			cells = make(uv.Line, end)
			for x := range cells {
				cells[x] = *tt.emu.CellAt(x, y)
			}
		}
		raw = append(raw, historyLine{cells: cells, wrapped: rw.wrapped})
	}
	var out []string
	for i := 0; i < len(raw); {
		var sb strings.Builder
		j := i
		for {
			for x := 0; x < len(raw[j].cells); {
				c := raw[j].cells[x]
				if c.Width <= 0 {
					x++
					continue
				}
				sb.WriteString(c.Content)
				x = nextCellIndex(raw[j].cells, x)
			}
			if !raw[j].wrapped || j+1 >= len(raw) {
				break
			}
			j++
		}
		out = append(out, sb.String())
		i = j + 1
	}
	return out
}

func TestFitViewsSimultaneousSizesLosslessStreamWrapAndNativeScrollback(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	if err := pty.Setsize(master, &pty.Winsize{Cols: 120, Rows: 24}); err != nil {
		t.Fatal(err)
	}

	d := newDisplay(120, 24)
	defer d.vt.Close()

	primary, err := d.join(nil, 1, request{Viewport: true, Cols: 120, Rows: 24}, master)
	if err != nil {
		t.Fatal(err)
	}
	narrow, err := d.join(nil, 2, request{Viewport: true, Cols: 40, Rows: 10}, master)
	if err != nil {
		t.Fatal(err)
	}
	wider, err := d.join(nil, 3, request{Viewport: true, Cols: 160, Rows: 30}, master)
	if err != nil {
		t.Fatal(err)
	}

	narrowTerm := newTrackedStreamTerminal(t, 40, 10)
	widerTerm := newTrackedStreamTerminal(t, 160, 30)
	nextPaint(t, primary)
	narrowTerm.drain(t, narrow)
	widerTerm.drain(t, wider)

	// Confirm focused PTY geometry authority stays at 120x24.
	if ws, err := pty.GetsizeFull(slave); err != nil || ws.Cols != 120 || ws.Rows != 24 {
		t.Fatalf("initial PTY=%+v want 120x24 (err=%v)", ws, err)
	}

	const (
		linkURL = "https://example.test/docs/reflow?item=42#section"
		linkPar = "id=doc42"
	)

	// Stream 8 rich logical lines (fits easily inside 120x24 primary without
	// scrolling primary, while wrapping to >10 visual rows on 40x10 narrow!).
	expected := []string{
		"L00: " + strings.Repeat("a", 34) + "界-WRAP-EARLY-TAIL00",
		"L01: cafe\u0301 naio\u0302\u0323ve styled-green-line-past-col-40-END01",
		"L02: " + linkURL + " after-link-END02",
		strings.Repeat("H", 40), // exact 40-col hard line: MUST NEVER join L04!
		"L04: separate-hard-line-after-exact-40-cols-END04",
		"L05: " + strings.Repeat("한글", 12) + " cjk-tail-END05",
		"L06: " + strings.Repeat("x", 125) + " OVER-120-PRIMARY-WRAP-END06",
		"L07: prompt> final-line-with-styled-tail-END07",
	}

	streamChunks := []string{
		expected[0] + "\r\n",
		"\x1b[38;2;90;220;140m" + expected[1] + "\x1b[0m\r\n",
		"L02: \x1b]8;" + linkPar + ";" + linkURL + "\x1b\\" + linkURL + "\x1b]8;;\x1b\\ after-link-END02\r\n",
		expected[3] + "\r\n",
		expected[4] + "\r\n",
		expected[5] + "\r\n",
		expected[6] + "\r\n",
		"\x1b[1;33m" + expected[7] + "\x1b[0m",
	}

	for i, ch := range streamChunks {
		d.output([]byte(ch))
		if raw := string(nextPaint(t, primary)); raw != ch {
			t.Fatalf("chunk %d: primary raw passthrough altered: got %q want %q", i, raw, ch)
		}
		narrowTerm.drain(t, narrow)
		widerTerm.drain(t, wider)
		if narrow.origin.X != 0 || wider.origin.X != 0 {
			t.Fatalf("chunk %d: sideways shift detected: narrow=%v wider=%v", i, narrow.origin, wider.origin)
		}
	}

	if narrowTerm.ed2Count != 0 || widerTerm.ed2Count != 0 {
		t.Fatalf("stream projection emitted destructive ED2: narrow=%d wider=%d", narrowTerm.ed2Count, widerTerm.ed2Count)
	}
	if len(narrowTerm.scrollback) == 0 {
		t.Fatalf("smaller passive terminal (40x10) did not populate native scrollback while wrapping 8 long lines")
	}

	// Reconstructing native scrollback + visible screen on narrow 40x10 must
	// recover ALL 8 logical lines losslessly with ZERO cropping and ZERO hard-line joins!
	gotNarrow := narrowTerm.joinedLogicalLines()
	if len(gotNarrow) != len(expected) {
		t.Fatalf("narrow 40x10 logical lines count=%d want %d:\ngot=%q", len(gotNarrow), len(expected), gotNarrow)
	}
	for i, want := range expected {
		if gotNarrow[i] != want {
			t.Fatalf("narrow 40x10 logical line %d mismatch:\n got=%q\nwant=%q", i, gotNarrow[i], want)
		}
	}

	// Wider passive (160x30) must unwrap L06 (158 chars, wrapped on 120-col primary)
	// into ONE unbroken line while keeping exact hard lines separate!
	gotWider := widerTerm.joinedLogicalLines()
	if len(gotWider) != len(expected) {
		t.Fatalf("wider 160x30 logical lines count=%d want %d:\ngot=%q", len(gotWider), len(expected), gotWider)
	}
	for i, want := range expected {
		if gotWider[i] != want {
			t.Fatalf("wider 160x30 logical line %d mismatch:\n got=%q\nwant=%q", i, gotWider[i], want)
		}
	}
	// On 160x30, L06 (158 chars) must sit on a SINGLE unwrapped row!
	if widerTerm.wt.rowAt(6).wrapped {
		t.Fatalf("wider 160x30 failed to unwrap 158-char L06 onto single row")
	}

	// Verify styled tail on narrow visible bottom row AND no open OSC 8 link leak.
	if narrowTerm.emu.CellAt(0, 9).Style.IsZero() {
		t.Fatalf("narrow passive lost bold/yellow SGR on wrapped bottom line: %q", narrowTerm.emu.String())
	}
	if !strings.Contains(narrowTerm.emu.String(), "END07") {
		t.Fatalf("narrow passive cropped readable tail END07:\n%s", narrowTerm.emu.String())
	}

	// Verify AX broker scrollback on narrow (40x10) is anchored to narrow's OWN
	// height (zero blank trailing rows from primary's 24-row grid!) and retains
	// styles, OSC 8 links, combining clusters, and wide glyphs.
	// L07 wraps to 2 rows, so scrolling up 2 lines lands L06's tail right on bottom row 9!
	d.scroll(narrow, 2)
	if narrow.history == nil {
		t.Fatal("narrow passive could not scroll back through wrapped lines")
	}
	hist1 := assertNoOpenLink(t, 40, 10, nextPaint(t, narrow))
	if got := termLine(hist1, 9); !strings.Contains(got, "OVER-120-PRIMARY-WRAP-END06") {
		t.Fatalf("narrow scrollback jumped into primary blank rows instead of anchoring to own size (row 9=%q):\n%s", got, hist1.String())
	}
	d.scroll(narrow, 1)
	hist2 := assertNoOpenLink(t, 40, 10, nextPaint(t, narrow))
	if got := termLine(hist2, 0); !strings.HasPrefix(got, "L02: https://example.test/docs/reflow?it") {
		t.Fatalf("narrow scrollback +1 did not advance cleanly to L02 (row 0=%q):\n%s", got, hist2.String())
	}

	// Scroll to top of narrow scrollback: verify L00 wide early wrap, L01 combining
	// + truecolor SGR, and L02 OSC 8 link spanning across wrap boundary!
	d.scroll(narrow, 100)
	histTop := assertNoOpenLink(t, 40, 10, nextPaint(t, narrow))
	// L00 = "L00: " (5) + 34 'a's = 39 cols, followed by 2-wide '界' -> wraps BEFORE '界' to row 1 col 0!
	if c := histTop.CellAt(39, 0); c.Content != " " || !c.Style.IsZero() {
		t.Fatalf("L00 wide early-wrap padding col 39 corrupted: %+v", c)
	}
	if c := histTop.CellAt(0, 1); c.Content != "界" || c.Width != 2 {
		t.Fatalf("L00 wide glyph '界' not cleanly wrapped to (0,1): %+v", c)
	}
	// L01 starts at row 2: check combining clusters 'e\u0301' and 'o\u0302\u0323' and truecolor style!
	if c := histTop.CellAt(8, 2); c.Content != "e\u0301" || c.Style.IsZero() {
		t.Fatalf("L01 combining cluster e+acute lost style or split: %+v", c)
	}
	if c := histTop.CellAt(13, 2); c.Content != "o\u0302\u0323" || c.Style.IsZero() {
		t.Fatalf("L01 multi-combining cluster lost style or split: %+v", c)
	}
	// L02 starts at row 4: "L02: " (5 chars) + linkURL (48 chars) -> cols 5..39 on row 4 AND cols 0..12 on row 5!
	assertCellLink(t, histTop, 5, 4, "h", linkURL, linkPar)
	assertCellLink(t, histTop, 39, 4, "t", linkURL, linkPar)
	assertCellLink(t, histTop, 0, 5, "e", linkURL, linkPar)
	assertCellLink(t, histTop, 12, 5, "n", linkURL, linkPar)
	assertCellLink(t, histTop, 13, 5, " ", "", "")

	// Return to live cleanly.
	d.scroll(narrow, 0)
	nextPaint(t, narrow)
	if narrow.history != nil {
		t.Fatal("narrow did not return to live")
	}

	// Background resize of narrow (40x10 -> 32x12 -> 40x10) must NEVER resize PTY.
	if err := d.resize(narrow, master, 32, 12); err != nil {
		t.Fatal(err)
	}
	if ws, err := pty.GetsizeFull(slave); err != nil || ws.Cols != 120 || ws.Rows != 24 {
		t.Fatalf("passive background resize altered PTY size: %+v (err=%v)", ws, err)
	}
	frame32 := nextPaint(t, narrow)
	if bytes.Contains(frame32, []byte("\x1b[2J")) {
		t.Fatalf("passive resize emitted ED2: %q", frame32)
	}
	emu32 := assertNoOpenLink(t, 32, 12, frame32)
	if !strings.Contains(emu32.String(), "END07") || !strings.Contains(emu32.String(), "OVER-120-PRIMARY-WRAP-END06") {
		t.Fatalf("resized 32x12 passive cropped text:\n%s", emu32.String())
	}
}

func TestFitViewsFocusChangesLosslessReflowAndPTYAuthority(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	if err := pty.Setsize(master, &pty.Winsize{Cols: 120, Rows: 24}); err != nil {
		t.Fatal(err)
	}

	checkPTY := func(label string, cols, rows uint16) {
		t.Helper()
		ws, err := pty.GetsizeFull(slave)
		if err != nil || ws.Cols != cols || ws.Rows != rows {
			t.Fatalf("%s: PTY=%+v want %dx%d (err=%v)", label, ws, cols, rows, err)
		}
	}

	d := newDisplay(120, 24)
	defer d.vt.Close()

	wide, err := d.join(nil, 1, request{Viewport: true, Cols: 120, Rows: 24}, master)
	if err != nil {
		t.Fatal(err)
	}
	narrow, err := d.join(nil, 2, request{Viewport: true, Cols: 40, Rows: 12}, master)
	if err != nil {
		t.Fatal(err)
	}

	wideTerm := newTrackedStreamTerminal(t, 120, 24)
	narrowTerm := newTrackedStreamTerminal(t, 40, 12)
	wideTerm.drain(t, wide)
	narrowTerm.drain(t, narrow)
	checkPTY("initial-wide", 120, 24)

	const url = "https://example.test/focus/roundtrip"
	var initialLines []string
	for i := range 8 {
		var raw string
		if i == 5 {
			raw = fmt.Sprintf("F%02d: \x1b[36me\u0301 界 \x1b]8;id=f5;%s\x1b\\%s\x1b]8;;\x1b\\ %s END%02d\x1b[0m\r\n",
				i, url, url, strings.Repeat("q", 24), i)
			initialLines = append(initialLines, fmt.Sprintf("F%02d: e\u0301 界 %s %s END%02d", i, url, strings.Repeat("q", 24), i))
		} else {
			plain := fmt.Sprintf("F%02d: %s END%02d", i, strings.Repeat("w", 64), i)
			raw = plain + "\r\n"
			initialLines = append(initialLines, plain)
		}
		d.output([]byte(raw))
		wideTerm.drain(t, wide)
		narrowTerm.drain(t, narrow)
	}

	// 1. Focus-in alone on narrow (40x12) must NOT resize PTY or emit repaints;
	// typing on narrow hands off PTY to 40x12 with lossless reflow.
	if out, err := d.input(narrow, master, request{Op: "write", Data: []byte("\x1b[I")}, false); err != nil || len(out) != 0 {
		t.Fatalf("narrow focus-in: out=%q err=%v", out, err)
	}
	checkPTY("focus-narrow-stable", 120, 24)
	if narrow.out.count != 0 || wide.out.count != 0 {
		t.Fatalf("focus-in emitted unexpected repaints: narrow=%d wide=%d", narrow.out.count, wide.out.count)
	}
	if out, err := d.input(narrow, master, request{Op: "write", Data: []byte("a")}, true); err != nil || string(out) != "a" {
		t.Fatalf("narrow typing handoff: out=%q err=%v", out, err)
	}
	checkPTY("type-narrow", 40, 12)
	if d.viewers[0] != narrow || d.vt.Width() != 40 || d.vt.Height() != 12 {
		t.Fatalf("narrow not active owner: owner=%v grid=%dx%d", d.viewers[0] == narrow, d.vt.Width(), d.vt.Height())
	}
	narrowPromo := nextPaint(t, narrow)
	wideDemo := nextPaint(t, wide)
	if bytes.Contains(narrowPromo, []byte("\x1b[2J")) || bytes.Contains(wideDemo, []byte("\x1b[2J")) {
		t.Fatalf("focus switch emitted ED2")
	}
	narrowTerm.feed(narrowPromo)
	wideTerm.feed(wideDemo)
	if wide.origin.X != 0 {
		t.Fatalf("demoted wide shifted sideways: %v", wide.origin)
	}

	// Verify promoted narrow screen retains F05's link, combining mark, wide char, style, and END05..END07!
	if s := narrowTerm.emu.String(); !strings.Contains(s, "END05") || !strings.Contains(s, "END06") || !strings.Contains(s, "END07") {
		t.Fatalf("focusing narrow cropped text on promotion:\n%s", s)
	}
	// Verify OSC 8 link and combining mark survived reflowMainGrid into d.vt!
	foundLink := false
	foundCombining := false
	for y := range d.vt.Height() {
		for x := range d.vt.Width() {
			c := d.vt.CellAt(x, y)
			if c.Link.URL == url && c.Link.Params == "id=f5" {
				foundLink = true
			}
			if c.Content == "e\u0301" && !c.Style.IsZero() {
				foundCombining = true
			}
		}
	}
	if !foundLink || !foundCombining {
		t.Fatalf("reflowMainGrid lost OSC8 or combining+style: link=%v combining=%v", foundLink, foundCombining)
	}

	// 2. Stream 2 more 80-char lines while narrow (40x12) owns the PTY.
	for i := 8; i <= 9; i++ {
		plain := fmt.Sprintf("F%02d: %s END%02d", i, strings.Repeat("n", 64), i)
		initialLines = append(initialLines, plain)
		d.output([]byte(plain + "\r\n"))
		narrowTerm.drain(t, narrow)
		wideTerm.drain(t, wide)
	}
	// Passive wide (120x24) must unwrap F08 & F09 into unbroken single lines!
	gotWidePassive := wideTerm.joinedLogicalLines()
	for i, want := range initialLines {
		if i >= len(gotWidePassive) || gotWidePassive[i] != want {
			t.Fatalf("passive wide mismatch at line %d:\n got=%q\nwant=%q", i, gotWidePassive, initialLines)
		}
	}

	// 3. Focus-in on wide (120x24) keeps PTY stable; typing on wide hands off
	// PTY back to 120x24 and reflowMainGrid must unwrap F00..F09 back onto
	// 120-col rows (including lines that had overflowed into d.main!).
	if out, err := d.input(wide, master, request{Op: "write", Data: []byte("\x1b[I")}, false); err != nil || len(out) != 0 {
		t.Fatalf("wide focus-in: out=%q err=%v", out, err)
	}
	checkPTY("focus-back-wide-stable", 40, 12)
	if out, err := d.input(wide, master, request{Op: "write", Data: []byte("b")}, true); err != nil || string(out) != "b" {
		t.Fatalf("wide typing handoff: out=%q err=%v", out, err)
	}
	checkPTY("type-back-wide", 120, 24)
	wideTerm.drain(t, wide)
	narrowTerm.drain(t, narrow)
	for i, want := range initialLines {
		if got := termLine(d.vt, i); got != want {
			t.Fatalf("focus-back wide d.vt row %d did not unwrap losslessly:\n got=%q\nwant=%q", i, got, want)
		}
	}

	// 4. Stream another 80-char line on wide (120x24): passive narrow (40x12) must
	// STILL wrap it losslessly at 40 cols and scroll into native scrollback!
	sbBefore := len(narrowTerm.scrollback)
	extra := fmt.Sprintf("F10: %s END10", strings.Repeat("z", 64))
	d.output([]byte(extra + "\r\n"))
	wideTerm.drain(t, wide)
	narrowTerm.drain(t, narrow)
	if len(narrowTerm.scrollback) <= sbBefore {
		t.Fatalf("narrow passive stopped scrolling into native scrollback after focus round-trip: before=%d after=%d", sbBefore, len(narrowTerm.scrollback))
	}
	if !strings.Contains(narrowTerm.emu.String(), "END10") {
		t.Fatalf("narrow passive cropped new text after focus round-trip:\n%s", narrowTerm.emu.String())
	}
	if narrowTerm.ed2Count != 0 || wideTerm.ed2Count != 0 {
		t.Fatalf("focus round-trip emitted ED2: narrow=%d wide=%d", narrowTerm.ed2Count, wideTerm.ed2Count)
	}
}

func TestFitViewsNeverReflowsTUIOrGridsOrAltScreenOrSplitsGraphemes(t *testing.T) {
	t.Run("cursor-positioned TUI and sync-ED2 frame stay left-anchored and never reflow", func(t *testing.T) {
		d := newDisplay(100, 20)
		defer d.vt.Close()
		owner, _ := d.join(nil, 1, request{Viewport: true, Cols: 100, Rows: 20}, nil)
		narrow, _ := d.join(nil, 2, request{Viewport: true, Cols: 36, Rows: 10}, nil)
		nextPaint(t, owner)
		nt := newTrackedStreamTerminal(t, 36, 10)
		nt.drain(t, narrow)

		// Synchronized ED2 + CUP(1,1) full-screen frame WITHOUT any other CUP:
		// must STILL be treated as TUI, never reflowed or pushed to scrollback.
		var frame bytes.Buffer
		frame.WriteString(ansi.SetModeSynchronizedOutput + "\x1b[?25l\x1b[2J\x1b[H")
		for y := range 18 {
			fmt.Fprintf(&frame, "ROW%02d | %s | RIGHT%02d\r\n", y, strings.Repeat("─", 70), y)
		}
		frame.WriteString("prompt> tui-draft\r\nSTATUS-LEFT " + strings.Repeat(" ", 60) + "STATUS-RIGHT")
		frame.WriteString("\x1b[?25h" + ansi.ResetModeSynchronizedOutput)
		d.output(frame.Bytes())
		nextPaint(t, owner)
		nt.drain(t, narrow)

		if len(nt.scrollback) != 0 {
			t.Fatalf("TUI frame polluted passive native scrollback: %d lines", len(nt.scrollback))
		}
		if narrow.origin.X != 0 {
			t.Fatalf("TUI passive shifted sideways: %v", narrow.origin)
		}
		for y := range 10 {
			if nt.wt.rowAt(y).wrapped {
				t.Fatalf("TUI frame falsely soft-wrapped row %d", y)
			}
		}
		if got := termLine(nt.emu, 8); !strings.HasPrefix(got, "prompt> tui-draft") {
			t.Fatalf("TUI prompt row misplaced by reflow: %q", got)
		}
		if got := termLine(nt.emu, 9); !strings.HasPrefix(got, "STATUS-LEFT") {
			t.Fatalf("TUI status row misplaced by reflow: %q", got)
		}

		// AX scrollback of TUI rows must also NOT reflow them.
		d.scroll(narrow, 10)
		hEmu := assertNoOpenLink(t, 36, 10, nextPaint(t, narrow))
		if got := termLine(hEmu, 0); !strings.HasPrefix(got, "ROW00 |") || strings.Contains(got, "RIGHT00") {
			t.Fatalf("TUI scrollback reflowed row 0: %q", got)
		}
		if got := termLine(hEmu, 1); !strings.HasPrefix(got, "ROW01 |") {
			t.Fatalf("TUI scrollback shifted row 1 by reflowing row 0: %q", got)
		}
		d.scroll(narrow, 0)
		nextPaint(t, narrow)

		// Plain clear (\x1b[2J\x1b[H outside sync) returns cleanly to normal
		// streamed wrapping without dragging pre-clear TUI lines onto live view.
		d.output([]byte("\x1b[2J\x1b[HSTREAM-AFTER-CLEAR " + strings.Repeat("m", 40) + " TAIL-OK"))
		nextPaint(t, owner)
		nt.drain(t, narrow)
		if !strings.Contains(nt.emu.String(), "TAIL-OK") || strings.Contains(nt.emu.String(), "ROW00") {
			t.Fatalf("post-clear stream did not resume lossless wrapping cleanly:\n%s", nt.emu.String())
		}
	})

	t.Run("alternate screen never reflows live or scrollback and restores main stream", func(t *testing.T) {
		d := newDisplay(80, 12)
		defer d.vt.Close()
		owner, _ := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 12}, nil)
		narrow, _ := d.join(nil, 2, request{Viewport: true, Cols: 30, Rows: 8}, nil)
		nextPaint(t, owner)
		nt := newTrackedStreamTerminal(t, 30, 8)
		nt.drain(t, narrow)

		// Normal streamed text on main screen first.
		d.output([]byte("MAIN-STREAM " + strings.Repeat("a", 30) + " MAIN-TAIL\r\n"))
		nextPaint(t, owner)
		nt.drain(t, narrow)
		if !strings.Contains(nt.emu.String(), "MAIN-TAIL") {
			t.Fatalf("main stream did not wrap before alt screen:\n%s", nt.emu.String())
		}

		// Enter alt screen and emit wide grid lines: must NOT reflow live or in alt scrollback!
		var alt bytes.Buffer
		alt.WriteString("\x1b[?1049h")
		for i := range 16 {
			fmt.Fprintf(&alt, "ALT%02d %s ALTEND%02d\r\n", i, strings.Repeat("b", 40), i)
		}
		d.output(alt.Bytes())
		nextPaint(t, owner)
		nt.drain(t, narrow)
		if !nt.emu.IsAltScreen() {
			t.Fatal("passive did not enter alt screen")
		}
		for y := range 8 {
			if nt.wt.rowAt(y).wrapped {
				t.Fatalf("alt screen falsely wrapped row %d", y)
			}
		}
		if strings.Contains(nt.emu.String(), "ALTEND") {
			t.Fatalf("alt screen grid was reflowed instead of left-anchored:\n%s", nt.emu.String())
		}
		d.scroll(narrow, 100)
		altHist := assertNoOpenLink(t, 30, 8, nextPaint(t, narrow))
		if !strings.HasPrefix(termLine(altHist, 0), "ALT00 ") || !strings.HasPrefix(termLine(altHist, 1), "ALT01 ") {
			t.Fatalf("alt screen scrollback reflowed grid rows:\n%s", altHist.String())
		}
		d.scroll(narrow, 0)
		nextPaint(t, narrow)

		// Exit alt screen: main screen resumes lossless stream wrapping!
		d.output([]byte("\x1b[?1049lSECOND-MAIN " + strings.Repeat("c", 30) + " SECOND-TAIL"))
		nextPaint(t, owner)
		nt.drain(t, narrow)
		if nt.emu.IsAltScreen() || !strings.Contains(nt.emu.String(), "SECOND-TAIL") {
			t.Fatalf("returning from alt screen did not restore main stream wrapping:\n%s", nt.emu.String())
		}
	})

	t.Run("DECAWM off, partial scroll margins, and 1-col wide/combining grapheme safety", func(t *testing.T) {
		d := newDisplay(40, 8)
		defer d.vt.Close()
		owner, _ := d.join(nil, 1, request{Viewport: true, Cols: 40, Rows: 8}, nil)
		oneCol, _ := d.join(nil, 2, request{Viewport: true, Cols: 1, Rows: 6}, nil)
		nextPaint(t, owner)
		nextPaint(t, oneCol)

		// Degenerate 1-col passive terminal with 2-wide CJK + combining cluster:
		// must never panic, infinite-loop, or leave open links.
		d.output([]byte("a界e\u0301b"))
		nextPaint(t, owner)
		_ = assertNoOpenLink(t, 1, 6, nextPaint(t, oneCol))

		// Verify scrollback wrap on 1-col also never splits or hangs.
		d.scroll(oneCol, 10)
		if oneCol.out.count > 0 {
			_ = assertNoOpenLink(t, 1, 6, nextPaint(t, oneCol))
		}
		d.scroll(oneCol, 0)
		if oneCol.out.count > 0 {
			nextPaint(t, oneCol)
		}

		// DECAWM off (?7l) disables stream reflow.
		d2 := newDisplay(40, 6)
		defer d2.vt.Close()
		o2, _ := d2.join(nil, 1, request{Viewport: true, Cols: 40, Rows: 6}, nil)
		n2, _ := d2.join(nil, 2, request{Viewport: true, Cols: 15, Rows: 6}, nil)
		nextPaint(t, o2)
		t2 := newTrackedStreamTerminal(t, 15, 6)
		t2.drain(t, n2)
		d2.output([]byte("\x1b[?7l" + strings.Repeat("Z", 35) + "NO-WRAP-TAIL"))
		nextPaint(t, o2)
		t2.drain(t, n2)
		if strings.Contains(t2.emu.String(), "NO-WRAP-TAIL") || t2.wt.rowAt(0).wrapped {
			t.Fatalf("DECAWM-off output was reflowed:\n%s", t2.emu.String())
		}

		// Partial DECSTBM scroll region disables stream reflow.
		d3 := newDisplay(40, 6)
		defer d3.vt.Close()
		o3, _ := d3.join(nil, 1, request{Viewport: true, Cols: 40, Rows: 6}, nil)
		n3, _ := d3.join(nil, 2, request{Viewport: true, Cols: 15, Rows: 6}, nil)
		nextPaint(t, o3)
		t3 := newTrackedStreamTerminal(t, 15, 6)
		t3.drain(t, n3)
		d3.output([]byte("\x1b[2;5r" + strings.Repeat("M", 25) + "MARGIN-TAIL"))
		nextPaint(t, o3)
		t3.drain(t, n3)
		if strings.Contains(t3.emu.String(), "MARGIN-TAIL") || t3.wt.rowAt(0).wrapped {
			t.Fatalf("DECSTBM scroll-region output was reflowed:\n%s", t3.emu.String())
		}
	})
}

func TestFitViewsRealTmuxAndNativeSimultaneousSizesAndFocus(t *testing.T) {
	tmuxPath, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}
	sockDir, err := os.MkdirTemp("/tmp", "ax-fitviews-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "s")
	t.Cleanup(func() {
		_ = exec.Command(tmuxPath, "-S", sock, "kill-server").Run()
	})

	script := `
stty -echo -opost
trap 'printf "WINCH:%s\r\n" "$(stty size)"' WINCH
printf 'READY\r\n'
while IFS= read -r cmd; do
  case "$cmd" in
    size:*)
      printf 'SZ-%s:%s\r\n' "${cmd#size:}" "$(stty size)"
      ;;
    stream1)
      i=1
      while [ "$i" -le 18 ]; do
        printf '\033[32mLINE%02d-PREFIX-%s-界-e\314\201-END%02d\033[0m\r\n' "$i" "01234567890123456789012345678901234567890123456789" "$i"
        i=$((i + 1))
      done
      printf '123456789012345678901234567890123456789012345678\r\n'
      printf 'HARD-AFTER-48\r\n'
      printf 'STREAM1-DONE\r\n'
      ;;
    stream2)
      printf 'AFTER-FOCUS-%s-TAIL2\r\n' "abcdefghijklmnopqrstuvwxyz0123456789abcdefghijklmnopqrstuvwxyz"
      ;;
    tui)
      printf '\033[?2026h\033[?25l\033[2J\033[H\033[1;1HTUI-HEADER-%s-RIGHT\033[14;1HTUI-FOOTER\033[?25h\033[?2026l' "============================================================"
      ;;
    quit)
      exit 0
      ;;
  esac
done
`
	spec := isolate(t)
	spec.Cols, spec.Rows = 120, 28
	spec.Argv = []string{"/bin/sh", "-c", script}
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

	// 1. Focused wide viewer (120x28).
	wideCmd := exec.CommandContext(t.Context(), os.Args[0], "viewer", inst.ID, inst.RunID)
	wideCmd.Env = append(append([]string(nil), cleanEnv...), "TERM_PROGRAM=tern", "OSC7577_TOKEN=")
	wideTTY, err := pty.StartWithSize(wideCmd, &pty.Winsize{Cols: 120, Rows: 28})
	if err != nil {
		t.Fatal(err)
	}
	var wideMu sync.Mutex
	wideEmu := cvt.NewEmulator(120, 28)
	go io.Copy(io.Discard, wideEmu)
	wideDone := make(chan struct{})
	go func() {
		defer close(wideDone)
		var buf [16384]byte
		for {
			n, err := wideTTY.Read(buf[:])
			if n > 0 {
				wideMu.Lock()
				_, _ = wideEmu.Write(buf[:n])
				wideMu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		_, _ = wideTTY.Write([]byte{0x1d})
		time.Sleep(30 * time.Millisecond)
		_ = wideTTY.Close()
		if wideCmd.Process != nil {
			_ = wideCmd.Process.Kill()
			_ = wideCmd.Wait()
		}
		<-wideDone
		wideEmu.Close()
	})
	wideText := func() string {
		wideMu.Lock()
		defer wideMu.Unlock()
		return wideEmu.String()
	}
	eventually(t, func() bool { return strings.Contains(wideText(), "READY") })

	// 2. Simultaneous smaller passive tmux pane (48x14 pane inside 48x15 client).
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
	tmuxOut("-f", "/dev/null", "new-session", "-d", "-x", "48", "-y", "14", "-s", "fv", "/bin/sh", "-c", "sleep 60")
	tmuxOut("set-option", "-g", "status-position", "top")
	tmuxOut("set-option", "-g", "focus-events", "on")

	attach := exec.CommandContext(t.Context(), tmuxPath, "-S", sock, "attach-session", "-t", "fv")
	attach.Env = cleanEnv
	clientTTY, err := pty.StartWithSize(attach, &pty.Winsize{Cols: 48, Rows: 15})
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
			strings.TrimSpace(tmuxOut("display-message", "-p", "-t", "fv:0.0", "#{pane_width}x#{pane_height}")) == "48x14"
	})
	_, _ = clientTTY.WriteString("\x1b[O")
	eventually(t, func() bool {
		attached, focused := clientFocused()
		return attached && !focused
	})
	tmuxOut("respawn-pane", "-k", "-t", "fv:0.0", os.Args[0], "viewer", inst.ID, inst.RunID)
	eventually(t, func() bool {
		return strings.Contains(tmuxOut("capture-pane", "-p", "-t", "fv:0.0"), "READY")
	})

	histSize := func() int {
		t.Helper()
		n, err := strconv.Atoi(strings.TrimSpace(tmuxOut("display-message", "-p", "-t", "fv:0.0", "#{history_size}")))
		if err != nil {
			t.Fatalf("invalid history_size: %v", err)
		}
		return n
	}

	// Ensure wide (120x28) owns PTY.
	_, _ = wideTTY.WriteString("\x1b[I")
	if err := Send(t.Context(), inst.ID, inst.RunID, "size:init\n", false, false); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return strings.Contains(wideText(), "SZ-init:28 120") })

	// 3. Stream 18 long (~78-col) lines + exact 48-col hard line while wide owns PTY.
	if err := Send(t.Context(), inst.ID, inst.RunID, "stream1\n", false, false); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		return strings.Contains(tmuxOut("capture-pane", "-p", "-J", "-t", "fv:0.0"), "STREAM1-DONE")
	})
	if h := histSize(); h == 0 {
		t.Fatalf("passive 48x14 tmux native scrollback stayed empty (history_size=0)")
	}
	fullJoined := tmuxOut("capture-pane", "-S", "-", "-p", "-J", "-t", "fv:0.0")
	for i := 1; i <= 18; i++ {
		want := fmt.Sprintf("LINE%02d-PREFIX-01234567890123456789012345678901234567890123456789-界-e\u0301-END%02d", i, i)
		if c := strings.Count(fullJoined, want); c != 1 {
			t.Fatalf("tmux native scrollback+screen line %02d count=%d (want 1):\n%s", i, c, fullJoined)
		}
	}
	if !strings.Contains(fullJoined, "123456789012345678901234567890123456789012345678\nHARD-AFTER-48\n") {
		t.Fatalf("tmux capture-pane -J falsely joined exact 48-col hard line:\n%s", fullJoined)
	}

	// 4. Passive background resize of tmux (48x14 -> 56x14 -> 48x14) must NOT
	// resize PTY or duplicate scrollback lines.
	hBeforeResize := histSize()
	if err := pty.Setsize(clientTTY, &pty.Winsize{Cols: 56, Rows: 15}); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		return strings.TrimSpace(tmuxOut("display-message", "-p", "-t", "fv:0.0", "#{pane_width}")) == "56"
	})
	if err := pty.Setsize(clientTTY, &pty.Winsize{Cols: 48, Rows: 15}); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		return strings.TrimSpace(tmuxOut("display-message", "-p", "-t", "fv:0.0", "#{pane_width}")) == "48"
	})
	// Let tmux's internal pane-resize timer deliver the final background
	// TIOCSWINSZ (48x14) while tmux is still blurred before Step 5 begins.
	time.Sleep(350 * time.Millisecond)
	if err := Send(t.Context(), inst.ID, inst.RunID, "size:after-bg\n", false, false); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		return strings.Contains(wideText(), "SZ-after-bg:28 120")
	})
	if got := histSize(); got > hBeforeResize+2 {
		t.Fatalf("passive tmux resize duplicated native scrollback: before=%d after=%d", hBeforeResize, got)
	}

	// 5. Focus-in on tmux (48x14) must NOT resize PTY; typing in tmux hands off
	// PTY to 14x48, then focus-in on wide keeps 14x48 stable and typing on wide
	// returns PTY to 28x120 while new wide line wraps on passive tmux!
	_, _ = wideTTY.WriteString("\x1b[O")
	_, _ = clientTTY.WriteString("\x1b[I")
	if err := Send(t.Context(), inst.ID, inst.RunID, "size:after-focus\n", false, false); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		return strings.Contains(tmuxOut("capture-pane", "-p", "-t", "fv:0.0"), "SZ-after-focus:28 120")
	})
	_, _ = clientTTY.WriteString("size:tmux\n")
	for deadline := time.Now().Add(3 * time.Second); ; {
		cap := tmuxOut("capture-pane", "-p", "-t", "fv:0.0")
		if strings.Contains(cap, "WINCH:14 48") && strings.Contains(cap, "SZ-tmux:14 48") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for tmux typing handoff:\nCAP=%q\nWIDE=%q", cap, wideText())
		}
		time.Sleep(15 * time.Millisecond)
	}

	_, _ = clientTTY.WriteString("\x1b[O")
	_, _ = wideTTY.WriteString("\x1b[I")
	if err := Send(t.Context(), inst.ID, inst.RunID, "size:after-wide-focus\n", false, false); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		return strings.Contains(wideText(), "SZ-after-wide-focus:14 48")
	})
	_, _ = wideTTY.WriteString("size:wide\n")
	eventually(t, func() bool {
		s := wideText()
		return strings.Contains(s, "WINCH:28 120") && strings.Contains(s, "SZ-wide:28 120")
	})
	if err := Send(t.Context(), inst.ID, inst.RunID, "stream2\n", false, false); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		return strings.Contains(tmuxOut("capture-pane", "-p", "-J", "-t", "fv:0.0"), "AFTER-FOCUS-abcdefghijklmnopqrstuvwxyz0123456789abcdefghijklmnopqrstuvwxyz-TAIL2")
	})

	// 6. Switching to cursor-positioned TUI frame on same session must NOT
	// reflow or grow tmux scrollback.
	hBeforeTUI := histSize()
	if err := Send(t.Context(), inst.ID, inst.RunID, "tui\n", false, false); err != nil {
		t.Fatal(err)
	}
	var tuiCap string
	eventually(t, func() bool {
		tuiCap = tmuxOut("capture-pane", "-p", "-t", "fv:0.0")
		return strings.Contains(tuiCap, "TUI-HEADER-") && strings.Contains(tuiCap, "TUI-FOOTER")
	})
	if strings.Contains(tuiCap, "RIGHT") {
		t.Fatalf("cursor-positioned TUI frame reflowed onto passive tmux:\n%s", tuiCap)
	}
	if got := histSize(); got != hBeforeTUI {
		t.Fatalf("cursor-positioned TUI frame grew passive tmux scrollback: before=%d after=%d", hBeforeTUI, got)
	}

	_ = Send(t.Context(), inst.ID, inst.RunID, "quit\n", false, false)
}

// seedUnbrokenMegaStream populates d.main to full historyLimit (2000 rows x 512
// cols = 1,024,000 cells) as a single unbroken soft-wrapped logical line, plus
// live rows on d.vt, in milliseconds without running 1M bytes through cvt.
func seedUnbrokenMegaStream(d *display) {
	row := make(uv.Line, 512)
	for x := range row {
		row[x] = uv.Cell{Content: string(byte('a' + (x % 26))), Width: 1}
	}
	for range historyLimit {
		d.main.push(historyLine{cells: row, wrapped: true})
	}
	d.output([]byte(strings.Repeat("m", 512) + "TAIL-\x1b[32m\x1b]8;id=m1;https://mega.example/tail\x1b\\e\u0301界link\x1b]8;;\x1b\\\x1b[0m"))
}

func TestFitViewsBoundedLongUnbrokenStreamAndReflowStress(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	if err := pty.Setsize(master, &pty.Winsize{Cols: 512, Rows: 24}); err != nil {
		t.Fatal(err)
	}

	d := newDisplay(512, 24)
	defer d.vt.Close()
	owner, err := d.join(nil, 1, request{Viewport: true, Cols: 512, Rows: 24}, master)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, owner)

	seedUnbrokenMegaStream(d)
	nextPaint(t, owner)
	if d.main.count != historyLimit {
		t.Fatalf("expected full historyLimit=%d, got %d", historyLimit, d.main.count)
	}

	oneCol, err := d.join(nil, 2, request{Viewport: true, Cols: 1, Rows: 20}, master)
	if err != nil {
		t.Fatal(err)
	}
	narrow, err := d.join(nil, 3, request{Viewport: true, Cols: 40, Rows: 12}, master)
	if err != nil {
		t.Fatal(err)
	}
	oneTerm := newTrackedStreamTerminal(t, 1, 20)
	narrowTerm := newTrackedStreamTerminal(t, 40, 12)
	oneTerm.drain(t, oneCol)
	narrowTerm.drain(t, narrow)

	// Verify tail OSC 8 link, style, wide glyph, and combining cluster survived on 40x12.
	foundLink, foundWide, foundComb := false, false, false
	for y := range 12 {
		for x := range 40 {
			c := narrowTerm.emu.CellAt(x, y)
			if c.Link.URL == "https://mega.example/tail" && c.Link.Params == "id=m1" {
				foundLink = true
			}
			if c.Content == "界" && c.Width == 2 && !c.Style.IsZero() {
				foundWide = true
			}
			if c.Content == "e\u0301" && !c.Style.IsZero() {
				foundComb = true
			}
		}
	}
	if !foundLink || !foundWide || !foundComb {
		t.Fatalf("40x12 passive lost tail fidelity on unbroken mega-stream: link=%v wide=%v comb=%v\n%s",
			foundLink, foundWide, foundComb, narrowTerm.emu.String())
	}

	// Stream 20 small chunks onto the 1,024,000-cell unbroken line and verify
	// both 1x20 and 40x12 stay strictly bounded and preserve tail text/cursor.
	for i := range 20 {
		ch := fmt.Sprintf("+%02d", i)
		d.output([]byte(ch))
		nextPaint(t, owner)
		oneTerm.drain(t, oneCol)
		narrowTerm.drain(t, narrow)
		if oneCol.streamRing.count > 20+maxNativeScroll {
			t.Fatalf("1-col ring exceeded budget: count=%d", oneCol.streamRing.count)
		}
		if narrow.streamRing.count > 12+maxNativeScroll {
			t.Fatalf("40x12 ring exceeded budget: count=%d", narrow.streamRing.count)
		}
	}
	if !strings.Contains(narrowTerm.emu.String(), "+19") {
		t.Fatalf("40x12 passive missed streamed suffix +19:\n%s", narrowTerm.emu.String())
	}

	// Verify steady-state unchanged paintStreamBody and buildStreamVisuals do
	// not allocate unboundedly or clone unchanged row fingerprints.
	var scratch bytes.Buffer
	pos := d.vt.CursorPosition()
	hidden := d.vt.CursorHidden()
	// Warm up once, then measure.
	scratch.Reset()
	d.paintStreamBody(&scratch, narrow, false, false, pos, hidden)
	allocsUnchanged := testing.AllocsPerRun(50, func() {
		scratch.Reset()
		d.paintStreamBody(&scratch, narrow, false, false, pos, hidden)
	})
	if allocsUnchanged > 4 {
		t.Fatalf("unchanged paintStreamBody on 1M-cell stream allocated %.1f allocs/op, want <= 4", allocsUnchanged)
	}
	allocsOneCol := testing.AllocsPerRun(50, func() {
		d.buildStreamVisuals(&oneCol.streamRing, 1, 20, 20+maxNativeScroll, oneCol.streamIDs[0].lineKey, true, pos, hidden)
	})
	if allocsOneCol > 4 {
		t.Fatalf("1-col buildStreamVisuals on 1M-cell stream allocated %.1f allocs/op, want <= 4", allocsOneCol)
	}

	// Scrollback wrap on 1-col viewer over 1M-cell stream must stay capped at maxScrollWrapped.
	d.scroll(oneCol, 10)
	if oneCol.history != nil && len(oneCol.history.wrapped) > maxScrollWrapped {
		t.Fatalf("1-col scrollView exceeded cap: len=%d > %d", len(oneCol.history.wrapped), maxScrollWrapped)
	}
	if oneCol.out.count > 0 {
		nextPaint(t, oneCol)
	}
	d.scroll(oneCol, 0)
	if oneCol.out.count > 0 {
		nextPaint(t, oneCol)
	}

	// Reflow stress via typing handoff (after confirming focus alone stays stable):
	// 512x24 -> 1x20 -> 40x12 -> 512x24 on 1M-cell stream must stay bounded and
	// preserve tail content + OSC 8 link + wide/combining cells!
	if _, err := d.input(oneCol, master, request{Op: "write", Data: []byte("\x1b[I")}, false); err != nil {
		t.Fatal(err)
	}
	if d.vt.Width() != 512 || d.vt.Height() != 24 {
		t.Fatalf("focus-in resized 1M-cell stream PTY: grid=%dx%d", d.vt.Width(), d.vt.Height())
	}
	if _, err := d.input(oneCol, master, request{Op: "write", Data: []byte("a")}, true); err != nil {
		t.Fatal(err)
	}
	if d.vt.Width() != 1 || d.vt.Height() != 20 {
		t.Fatalf("typing handoff 1x20 failed: grid=%dx%d", d.vt.Width(), d.vt.Height())
	}
	for _, v := range []*viewer{owner, oneCol, narrow} {
		for v.out.count > 0 {
			nextPaint(t, v)
		}
	}
	if _, err := d.input(narrow, master, request{Op: "write", Data: []byte("b")}, true); err != nil {
		t.Fatal(err)
	}
	if d.vt.Width() != 40 || d.vt.Height() != 12 {
		t.Fatalf("typing handoff 40x12 failed: grid=%dx%d", d.vt.Width(), d.vt.Height())
	}
	if !strings.Contains(d.vt.String(), "+19") {
		t.Fatalf("reflow 512x24 -> 1x20 -> 40x12 lost tail +19:\n%s", d.vt.String())
	}
	if _, err := d.input(owner, master, request{Op: "write", Data: []byte("c")}, true); err != nil {
		t.Fatal(err)
	}
	if d.vt.Width() != 512 || d.vt.Height() != 24 || !strings.Contains(d.vt.String(), "+19") {
		t.Fatalf("reflow back to 512x24 lost tail +19: grid=%dx%d", d.vt.Width(), d.vt.Height())
	}
}

func BenchmarkFitViewsLongUnbrokenStreamPassivePaint(b *testing.B) {
	b.Run("buildStreamVisuals-1x20-1M-cells", func(b *testing.B) {
		d := newDisplay(512, 24)
		defer d.vt.Close()
		owner, _ := d.join(nil, 1, request{Viewport: true, Cols: 512, Rows: 24}, nil)
		nextPaint(b, owner)
		seedUnbrokenMegaStream(d)
		nextPaint(b, owner)
		oneCol, _ := d.join(nil, 2, request{Viewport: true, Cols: 1, Rows: 20}, nil)
		nextPaint(b, oneCol)

		pos := d.vt.CursorPosition()
		hidden := d.vt.CursorHidden()
		wantKey := oneCol.streamIDs[0].lineKey
		d.buildStreamVisuals(&oneCol.streamRing, 1, 20, 20+maxNativeScroll, wantKey, true, pos, hidden)
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			d.buildStreamVisuals(&oneCol.streamRing, 1, 20, 20+maxNativeScroll, wantKey, true, pos, hidden)
		}
	})

	b.Run("paintStreamBody-40x12-unchanged-1M-cells", func(b *testing.B) {
		d := newDisplay(512, 24)
		defer d.vt.Close()
		owner, _ := d.join(nil, 1, request{Viewport: true, Cols: 512, Rows: 24}, nil)
		nextPaint(b, owner)
		seedUnbrokenMegaStream(d)
		nextPaint(b, owner)
		narrow, _ := d.join(nil, 2, request{Viewport: true, Cols: 40, Rows: 12}, nil)
		nextPaint(b, narrow)

		pos := d.vt.CursorPosition()
		hidden := d.vt.CursorHidden()
		var out bytes.Buffer
		d.paintStreamBody(&out, narrow, false, false, pos, hidden)
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			out.Reset()
			d.paintStreamBody(&out, narrow, false, false, pos, hidden)
		}
	})

	b.Run("small-chunk-40x12-and-1x20-1M-cells", func(b *testing.B) {
		d := newDisplay(512, 24)
		defer d.vt.Close()
		owner, _ := d.join(nil, 1, request{Viewport: true, Cols: 512, Rows: 24}, nil)
		nextPaint(b, owner)
		seedUnbrokenMegaStream(d)
		nextPaint(b, owner)
		narrow, _ := d.join(nil, 2, request{Viewport: true, Cols: 40, Rows: 12}, nil)
		oneCol, _ := d.join(nil, 3, request{Viewport: true, Cols: 1, Rows: 20}, nil)
		nextPaint(b, narrow)
		nextPaint(b, oneCol)

		chunk := []byte("abcd")
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			d.output(chunk)
			nextPaint(b, owner)
			if narrow.out.count > 0 {
				nextPaint(b, narrow)
			}
			if oneCol.out.count > 0 {
				nextPaint(b, oneCol)
			}
		}
	})

	b.Run("reflowMainGrid-512x24-to-1x24-1M-cells", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			b.StopTimer()
			d := newDisplay(512, 24)
			seedUnbrokenMegaStream(d)
			b.StartTimer()
			d.reflowMainGrid(1, 24)
			b.StopTimer()
			d.vt.Close()
		}
	})

	b.Run("reflowMainGrid-512x24-to-40x12-1M-cells", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			b.StopTimer()
			d := newDisplay(512, 24)
			seedUnbrokenMegaStream(d)
			b.StartTimer()
			d.reflowMainGrid(40, 12)
			b.StopTimer()
			d.vt.Close()
		}
	})
}
