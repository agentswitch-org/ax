//go:build darwin || linux

package broker

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"charm.land/cvt"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/creack/pty"
)

// assertNoOpenLink replays frame into a fresh emulator and verifies no OSC 8
// span leaks onto a trailing unlinked sentinel character.
func assertNoOpenLink(t testing.TB, cols, rows int, frame []byte) *cvt.Emulator {
	t.Helper()
	emu := cvt.NewEmulator(cols, rows)
	t.Cleanup(func() { emu.Close() })
	if _, err := emu.Write(frame); err != nil {
		t.Fatalf("replay write failed: %v", err)
	}
	// Probe cursor link state without altering rendered grid rows of interest
	// by writing into a separate clone of the same playback.
	probe := cvt.NewEmulator(cols, rows)
	defer probe.Close()
	_, _ = probe.Write(frame)
	_, _ = probe.Write([]byte(ansi.CursorPosition(1, rows) + "Z"))
	if got := probe.CellAt(0, rows-1).Link; got.URL != "" || got.Params != "" {
		t.Fatalf("frame left OSC 8 link open (%+v): %q", got, frame)
	}
	return emu
}

func assertCellLink(t testing.TB, emu *cvt.Emulator, x, y int, wantContent, wantURL, wantParams string) {
	t.Helper()
	c := emu.CellAt(x, y)
	if c == nil {
		t.Fatalf("cell (%d,%d) is nil", x, y)
	}
	if c.Content != wantContent {
		t.Fatalf("cell (%d,%d) content=%q, want %q (grid=%q)", x, y, c.Content, wantContent, emu.String())
	}
	if c.Link.URL != wantURL || c.Link.Params != wantParams {
		t.Fatalf("cell (%d,%d) link=%+v, want {URL:%q Params:%q}", x, y, c.Link, wantURL, wantParams)
	}
}

func TestOSC8LinksAcrossAllRenderPaths(t *testing.T) {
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
	nextPaint(t, owner)

	// Row 0: OSC 8 with URL + params + linked space + mixed SGR + wide glyph.
	// Row 1: adjacent distinct links + same URL with distinct id params + unlinked space segmentation.
	// Row 2: >=8 consecutive linked spaces + space-only linked row on row 3.
	const (
		urlA = "https://example.com/docs?q=1&k=2#top"
		parA = "id=doc1:tag=main"
		urlB = "https://other.example/path"
		par1 = "id=seg1"
		par2 = "id=seg2"
	)
	var content bytes.Buffer
	content.WriteString("\x1b]8;" + parA + ";" + urlA + "\x1b\\")
	content.WriteString("\x1b[32mhello \x1b[1m界\x1b[0m world")
	content.WriteString("\x1b]8;;\x1b\\\r\n")

	content.WriteString("\x1b]8;" + par1 + ";" + urlA + "\x1b\\AA\x1b]8;;\x1b\\")
	content.WriteString("\x1b]8;" + par2 + ";" + urlA + "\x1b\\BB\x1b]8;;\x1b\\")
	content.WriteString("\x1b]8;;" + urlB + "\x1b\\CC\x1b]8;;\x1b\\ ")
	content.WriteString("\x1b]8;;" + urlB + "\x1b\\DD\x1b]8;;\x1b\\\r\n")

	content.WriteString("\x1b]8;id=widegap;" + urlB + "\x1b\\L" + strings.Repeat(" ", 10) + "R\x1b]8;;\x1b\\\r\n")
	content.WriteString("\x1b]8;id=spaces;" + urlA + "\x1b\\   \x1b]8;;\x1b\\")

	d.output(content.Bytes())
	nextPaint(t, owner)

	verifyFull60 := func(label string, frame []byte) {
		t.Helper()
		emu := assertNoOpenLink(t, 60, 10, frame)
		// Row 0: "hello 界 world" -> cols: h(0)e(1)l(2)l(3)o(4) (5)界(6,7) (8)w(9)o(10)r(11)l(12)d(13)
		assertCellLink(t, emu, 0, 0, "h", urlA, parA)
		assertCellLink(t, emu, 5, 0, " ", urlA, parA)
		assertCellLink(t, emu, 6, 0, "界", urlA, parA)
		assertCellLink(t, emu, 8, 0, " ", urlA, parA)
		assertCellLink(t, emu, 13, 0, "d", urlA, parA)
		assertCellLink(t, emu, 14, 0, " ", "", "")
		if emu.CellAt(0, 0).Style.IsZero() || emu.CellAt(6, 0).Style.Attrs&uv.AttrBold == 0 || !emu.CellAt(9, 0).Style.IsZero() {
			t.Fatalf("%s: lost SGR style transitions inside link", label)
		}

		// Row 1: AA(id=seg1) BB(id=seg2) CC(urlB) ' '(unlinked) DD(urlB)
		assertCellLink(t, emu, 0, 1, "A", urlA, par1)
		assertCellLink(t, emu, 2, 1, "B", urlA, par2)
		assertCellLink(t, emu, 4, 1, "C", urlB, "")
		assertCellLink(t, emu, 6, 1, " ", "", "") // unlinked separator must NOT inherit urlB
		assertCellLink(t, emu, 7, 1, "D", urlB, "")

		// Row 2: L + 10 linked spaces + R (must NOT break at >=8 spaces with CUP)
		assertCellLink(t, emu, 0, 2, "L", urlB, "id=widegap")
		for x := 1; x <= 10; x++ {
			assertCellLink(t, emu, x, 2, " ", urlB, "id=widegap")
		}
		assertCellLink(t, emu, 11, 2, "R", urlB, "id=widegap")
		assertCellLink(t, emu, 12, 2, " ", "", "")

		// Row 3: space-only link row must be occupied and linked.
		for x := 0; x < 3; x++ {
			assertCellLink(t, emu, x, 3, " ", urlA, "id=spaces")
		}
		assertCellLink(t, emu, 3, 3, " ", "", "")
	}

	// 1. Passive projection (same width 60x10).
	passiveSame, err := d.join(nil, 2, request{Viewport: true, Cols: 60, Rows: 10}, master)
	if err != nil {
		t.Fatal(err)
	}
	verifyFull60("passive-same-initial", nextPaint(t, passiveSame))

	// Incremental passive update adding another link on row 4 must not disturb rows 0..3.
	d.output([]byte("\x1b[5;1H\x1b]8;id=inc;https://inc.example\x1b\\inc link\x1b]8;;\x1b\\"))
	nextPaint(t, owner)
	incFrame := nextPaint(t, passiveSame)
	if !bytes.Contains(incFrame, []byte("\x1b]8;id=inc;https://inc.example\x1b\\inc link\x1b]8;;\x1b\\")) {
		t.Fatalf("incremental passive update dropped OSC 8 or linked space: %q", incFrame)
	}
	// Re-emitting identical content on row 4 must stay a no-op on passive projection.
	d.output([]byte("\x1b[5;1H\x1b]8;id=inc;https://inc.example\x1b\\inc link\x1b]8;;\x1b\\"))
	nextPaint(t, owner)
	if passiveSame.out.count != 0 {
		t.Fatalf("identical linked repaint emitted redundant passive frame: %q", nextPaint(t, passiveSame))
	}

	// 2. Cropped narrower passive projection (7 cols wide cuts right through wide glyph '界' at col 6..7).
	passiveCrop, err := d.join(nil, 3, request{Viewport: true, Cols: 7, Rows: 10}, master)
	if err != nil {
		t.Fatal(err)
	}
	cropFrame := nextPaint(t, passiveCrop)
	cropEmu := assertNoOpenLink(t, 7, 10, cropFrame)
	assertCellLink(t, cropEmu, 0, 0, "h", urlA, parA)
	assertCellLink(t, cropEmu, 5, 0, " ", urlA, parA)
	// Col 6 held the left half of 2-wide '界' which does not fit in 7 cols; must be clipped cleanly.
	assertCellLink(t, cropEmu, 6, 0, " ", "", "")
	assertCellLink(t, cropEmu, 6, 1, " ", "", "")

	// 3. Promotion (passiveSame -> primary) and full replay.
	if err := d.activate(passiveSame, master); err != nil {
		t.Fatal(err)
	}
	verifyFull60("promotion-primary", nextPaint(t, passiveSame))
	verifyFull60("demoted-owner", nextPaint(t, owner))
	if passiveCrop.out.count > 0 {
		nextPaint(t, passiveCrop)
	}

	// 4. Redraw / picker return (syncModes = true + refresh).
	d.Lock()
	passiveSame.alt = false
	passiveSame.syncModes = true
	passiveSame.history = nil
	d.refresh(passiveSame)
	d.Unlock()
	verifyFull60("redraw-picker-return", nextPaint(t, passiveSame))

	// 5. Scrollback + reflow (push rows into main scrollback, then scroll & reflow at 60 and 8 cols).
	for i := range 12 {
		d.output([]byte(fmt.Sprintf("\r\nfiller-%02d", i)))
		nextPaint(t, passiveSame)
	}
	d.scroll(passiveSame, 20)
	histFrame := nextPaint(t, passiveSame)
	histEmu := assertNoOpenLink(t, 60, 10, histFrame)
	assertCellLink(t, histEmu, 0, 0, "h", urlA, parA)
	assertCellLink(t, histEmu, 5, 0, " ", urlA, parA)
	assertCellLink(t, histEmu, 6, 0, "界", urlA, parA)
	assertCellLink(t, histEmu, 8, 0, " ", urlA, parA)
	assertCellLink(t, histEmu, 13, 0, "d", urlA, parA)
	assertCellLink(t, histEmu, 6, 1, " ", "", "")
	assertCellLink(t, histEmu, 7, 1, "D", urlB, "")
	for x := 1; x <= 10; x++ {
		assertCellLink(t, histEmu, x, 2, " ", urlB, "id=widegap")
	}
	for x := 0; x < 3; x++ {
		assertCellLink(t, histEmu, x, 3, " ", urlA, "id=spaces")
	}

	// Reflow scrollback on a narrower 7-col viewer: "hello 界 world" wraps BEFORE '界' (cols 0..5 = "hello ", row 1 = "界 world").
	for passiveCrop.out.count > 0 {
		nextPaint(t, passiveCrop)
	}
	d.scroll(passiveCrop, 100)
	narrowHist := assertNoOpenLink(t, 7, 10, nextPaint(t, passiveCrop))
	assertCellLink(t, narrowHist, 0, 0, "h", urlA, parA)
	assertCellLink(t, narrowHist, 5, 0, " ", urlA, parA)
	assertCellLink(t, narrowHist, 0, 1, "界", urlA, parA)
	assertCellLink(t, narrowHist, 2, 1, " ", urlA, parA)
	assertCellLink(t, narrowHist, 3, 1, "w", urlA, parA)
	assertCellLink(t, narrowHist, 0, 2, "d", urlA, parA)
	// Return to live restores full screen with links intact.
	d.scroll(passiveSame, 0)
	liveBack := assertNoOpenLink(t, 60, 10, nextPaint(t, passiveSame))
	if !strings.Contains(liveBack.String(), "filler-11") {
		t.Fatalf("scroll return lost live content: %q", liveBack.String())
	}

	// 6. Alt-screen scrollback preserves OSC 8 too.
	d.output([]byte("\x1b[?1049h\x1b]8;id=alt1;https://alt.example/1\x1b\\alt link\x1b]8;;\x1b\\"))
	nextPaint(t, passiveSame)
	for i := range 12 {
		d.output([]byte(fmt.Sprintf("\r\nalt-%02d", i)))
		nextPaint(t, passiveSame)
	}
	d.scroll(passiveSame, 20)
	altHist := assertNoOpenLink(t, 60, 10, nextPaint(t, passiveSame))
	assertCellLink(t, altHist, 0, 0, "a", "https://alt.example/1", "id=alt1")
	assertCellLink(t, altHist, 3, 0, " ", "https://alt.example/1", "id=alt1")
	assertCellLink(t, altHist, 7, 0, "k", "https://alt.example/1", "id=alt1")
	assertCellLink(t, altHist, 8, 0, " ", "", "")
}

func TestOSC8FragmentedCancelledResetAndClose(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()

	d := newDisplay(50, 8)
	defer d.vt.Close()
	primary, err := d.join(nil, 1, request{Viewport: true, Cols: 50, Rows: 8}, master)
	if err != nil {
		t.Fatal(err)
	}
	passive, err := d.join(nil, 2, request{Viewport: true, Cols: 50, Rows: 8}, master)
	if err != nil {
		t.Fatal(err)
	}
	pTerm := cvt.NewEmulator(50, 8)
	defer pTerm.Close()
	sTerm := cvt.NewEmulator(50, 8)
	defer sTerm.Close()
	pTerm.Write(nextPaint(t, primary))
	sTerm.Write(nextPaint(t, passive))

	feedBytes := func(seq string) {
		for i := range len(seq) {
			d.output([]byte{seq[i]})
			for primary.out.count > 0 {
				pTerm.Write(nextPaint(t, primary))
			}
			for passive.out.count > 0 {
				sTerm.Write(nextPaint(t, passive))
			}
		}
	}

	// 1. Byte-by-byte fragmented ST, BEL, and 8-bit OSC 8, plus empty-URL-with-params close.
	feedBytes("\x1b]8;id=f1;https://frag.example/st\x1b\\st link\x1b]8;id=stale;\x1b\\ ")
	feedBytes("\x1b]8;id=f2;https://frag.example/bel\x07bel\x1b]8;;\x07 ")
	feedBytes("\x9d8;id=f3;https://frag.example/c1\x9cc1\x9d8;;\x9c\r\n")

	// 2. Cancelled OSC 8 via CAN (\x18) and SUB (\x1a) must never activate a link.
	feedBytes("\x1b]8;id=bad;https://cancel.example/1\x18no-can ")
	feedBytes("\x1b]8;id=bad;https://cancel.example/2\x1ano-sub\r\n")

	// 3. Unclosed OSC 8 followed by fragmented DECSTR (\x1b[!p) must close link.
	feedBytes("\x1b]8;id=d1;https://decstr.example\x1b\\before\x1b[!pafter\r\n")

	for name, emu := range map[string]*cvt.Emulator{"passive": sTerm} {
		assertCellLink(t, emu, 0, 0, "s", "https://frag.example/st", "id=f1")
		assertCellLink(t, emu, 2, 0, " ", "https://frag.example/st", "id=f1")
		assertCellLink(t, emu, 7, 0, " ", "", "")
		assertCellLink(t, emu, 8, 0, "b", "https://frag.example/bel", "id=f2")
		assertCellLink(t, emu, 11, 0, " ", "", "")
		assertCellLink(t, emu, 12, 0, "c", "https://frag.example/c1", "id=f3")
		assertCellLink(t, emu, 0, 1, "n", "", "")
		assertCellLink(t, emu, 7, 1, "n", "", "")
		assertCellLink(t, emu, 0, 2, "b", "https://decstr.example", "id=d1")
		assertCellLink(t, emu, 5, 2, "e", "https://decstr.example", "id=d1")
		assertCellLink(t, emu, 6, 2, "a", "", "")
		if !strings.Contains(emu.String(), "no-can no-sub") {
			t.Fatalf("%s: cancelled OSC 8 corrupted text: %q", name, emu.String())
		}
	}

	// 4. Primary receives an UNCLOSED OSC 8 in raw mode, then gets demoted (or
	// redrawn/scrolled): paint must emit \x1b]8;;\x1b\\ before drawing so the
	// stale raw link NEVER bleeds onto unlinked cells on primary's terminal!
	d.output([]byte("\x1b[4;1Hplain-row\x1b[5;1H\x1b]8;id=unclosed;https://open.example\x1b\\still-open"))
	pTerm.Write(nextPaint(t, primary))
	for passive.out.count > 0 {
		sTerm.Write(nextPaint(t, passive))
	}
	// Promote passive -> demotes primary and sends full paint(primary, true).
	if err := d.activate(passive, master); err != nil {
		t.Fatal(err)
	}
	nextPaint(t, passive)
	demoteFrame := nextPaint(t, primary)
	pTerm.Write(demoteFrame)
	assertCellLink(t, pTerm, 0, 3, "p", "", "")
	assertCellLink(t, pTerm, 0, 4, "s", "https://open.example", "id=unclosed")
	assertCellLink(t, pTerm, 10, 4, " ", "", "")

	// Also verify unclosed raw link -> scrollback closes stale link before painting history.
	if err := d.activate(primary, master); err != nil {
		t.Fatal(err)
	}
	pTerm.Write(nextPaint(t, primary))
	nextPaint(t, passive)
	for i := range 10 {
		d.output([]byte(fmt.Sprintf("\r\nh%02d", i)))
		pTerm.Write(nextPaint(t, primary))
		for passive.out.count > 0 {
			nextPaint(t, passive)
		}
	}
	d.output([]byte("\x1b]8;id=open2;https://leak.example\x1b\\raw-open"))
	pTerm.Write(nextPaint(t, primary))
	d.scroll(primary, 10)
	pTerm.Write(nextPaint(t, primary))
	// Row 1 of history is "no-can no-sub" (unlinked) — must NOT inherit leak.example!
	assertCellLink(t, pTerm, 0, 1, "n", "", "")

	// 5. RIS (\x1bc) resets active link completely.
	d.scroll(primary, 0)
	pTerm.Write(nextPaint(t, primary))
	d.output([]byte("\x1b]8;id=pre;https://pre.example\x1b\\pre\x1bcpost"))
	pTerm.Write(nextPaint(t, primary))
	for passive.out.count > 0 {
		sTerm.Write(nextPaint(t, passive))
	}
	assertCellLink(t, sTerm, 0, 0, "p", "", "")
}

func TestOSC8MaliciousSanitizationAndNoSideEffects(t *testing.T) {
	// Unit checks on sanitizeLink for all control-injection vectors.
	badLinks := []uv.Link{
		{URL: "", Params: "id=orphan"},
		{URL: "   ", Params: "id=blank"},
		{URL: "https://evil.example/\x07\x1b]52;c;YQ==\x07"},
		{URL: "https://evil.example/\x1b[31m"},
		{URL: "https://evil.example/\x00null"},
		{URL: "https://evil.example/\nline"},
		{URL: "https://evil.example/\x7fdel"},
		{URL: "https://evil.example/\x9b31m"},
		{URL: "https://evil.example/\x9c\x1b]52;c;YQ==\x07"},
		{URL: "https://evil.example/\x9d52;c;YQ==\x07"},
		{URL: "https://evil.example/\xc2\x9c52;c;YQ=="},
		{URL: "https://evil.example/Ü"}, // contains UTF-8 continuation byte 0x9C
		{URL: "https://good.example", Params: "id=1;https://evil.example"},
		{URL: "https://good.example", Params: "id=1\x9d52;c;YQ=="},
		{URL: "https://good.example", Params: "id=1\x7f"},
		{URL: "https://example.com/" + strings.Repeat("a", maxLinkURLLen)},
		{URL: "https://example.com/", Params: "id=" + strings.Repeat("a", maxLinkParamsLen)},
	}
	for _, bad := range badLinks {
		if got := sanitizeLink(bad); got != (uv.Link{}) {
			t.Fatalf("sanitizeLink(%+v) = %+v, want empty", bad, got)
		}
	}
	good := uv.Link{URL: "https://example.com/a?b=1&c=2#frag", Params: "id=ok-1:tag=v2"}
	if got := sanitizeLink(good); got != good {
		t.Fatalf("sanitizeLink(%+v) = %+v, want unchanged", good, got)
	}

	// Verify writeCell sanitizes raw C1/invalid UTF-8/control/oversized cell content.
	for _, badContent := range []string{"\x9b31m", "\x9d52;c;YQ==\x07", "\x1b[31m", "\x00", "\xff", strings.Repeat("a", 129)} {
		var buf bytes.Buffer
		var st uv.Style
		var lk uv.Link
		writeCell(&buf, &st, &lk, &uv.Cell{Content: badContent, Width: 1})
		if got := buf.String(); got != string(unicodeReplacement()) {
			t.Fatalf("writeCell(%q) = %q, want replacement char", badContent, got)
		}
	}

	// End-to-end display check: malicious OSC 8 payloads + side effects (OSC 52,
	// OSC 1337 File/MultipartFile, invalid OSC 7, OSC 10 query, CSI 6n, DA1) interleaved
	// with valid OSC 8 links.
	d := newDisplay(60, 8)
	defer d.vt.Close()
	owner, err := d.join(nil, 1, request{Viewport: true, Cols: 60, Rows: 8}, nil)
	if err != nil {
		t.Fatal(err)
	}
	passive, err := d.join(nil, 2, request{Viewport: true, Cols: 60, Rows: 8}, nil)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, owner)
	nextPaint(t, passive)

	const safeURL = "https://safe.example/ok"
	var stream bytes.Buffer
	stream.WriteString("\x1b]52;c;c2VjcmV0\x07")
	stream.WriteString("\x1b]1337;File=inline=1:c2VjcmV0\x07")
	stream.WriteString("\x1b]1337;MultipartFile=inline=1\x1b\\")
	// Only validated file:// working directories are mirrored as terminal state.
	stream.WriteString("\x1b]7;https://example.org/private/dir\x1b\\")
	stream.WriteString("\x1b]10;?\x07\x1b[6n\x1b[c")
	// Valid link followed immediately by malicious C1-smuggling link (must NOT inherit valid link or emit malicious one).
	stream.WriteString("\x1b]8;id=ok;" + safeURL + "\x1b\\SAFE\x1b]8;;https://evil.example/\x9d52;c;cHdu\x1b\\EVIL1\x1b]8;;\x1b\\\r\n")
	// Malicious DEL and oversized URL.
	stream.WriteString("\x1b]8;;https://evil.example/\x7f\x1b\\EVIL2\x1b]8;;\x1b\\ ")
	stream.WriteString("\x1b]8;;https://evil.example/" + strings.Repeat("x", 5000) + "\x1b\\BIG\x1b]8;;\x1b\\")

	d.output(stream.Bytes())
	nextPaint(t, owner)

	checkClean := func(label string, frame []byte) {
		t.Helper()
		for _, forbidden := range []string{"]52;", "1337;File", "MultipartFile", "c2VjcmV0", "cHdu", "evil.example", "/private/dir", "]7;", "]10;", "\x1b[6n", "\x1b[c", "\x9d", "\x9b", "\x7f"} {
			if bytes.Contains(frame, []byte(forbidden)) {
				t.Fatalf("%s: leaked forbidden sequence %q in %q", label, forbidden, frame)
			}
		}
		emu := assertNoOpenLink(t, 60, 8, frame)
		assertCellLink(t, emu, 0, 0, "S", safeURL, "id=ok")
		assertCellLink(t, emu, 3, 0, "E", safeURL, "id=ok")
		// EVIL1, EVIL2, BIG text stays visible but strictly unlinked.
		assertCellLink(t, emu, 4, 0, "E", "", "")
		assertCellLink(t, emu, 0, 1, "E", "", "")
		assertCellLink(t, emu, 6, 1, "B", "", "")
	}

	// Passive projection.
	checkClean("passive", nextPaint(t, passive))

	// Full replay on fresh joiner.
	late, err := d.join(nil, 3, request{Viewport: true, Cols: 60, Rows: 8}, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkClean("full-replay", nextPaint(t, late))

	// Scrollback.
	for i := range 10 {
		d.output([]byte(fmt.Sprintf("\r\npad-%02d", i)))
		nextPaint(t, owner)
		if passive.out.count > 0 {
			nextPaint(t, passive)
		}
		if late.out.count > 0 {
			nextPaint(t, late)
		}
	}
	d.scroll(passive, 20)
	checkClean("history", nextPaint(t, passive))
}

func unicodeReplacement() rune { return '\uFFFD' }

// replayWithWraps feeds ANSI bytes through a fresh cvt.Emulator and wrapTracker
// so tests can inspect both rendered cells and exact soft-wrap continuation bits.
func replayWithWraps(t testing.TB, cols, rows int, frames ...[]byte) (*cvt.Emulator, *wrapTracker) {
	t.Helper()
	emu := cvt.NewEmulator(cols, rows)
	t.Cleanup(func() { emu.Close() })
	wt := newWrapTracker(cols, rows)
	for _, f := range frames {
		wt.write(f)
		_, _ = emu.Write(f)
		wt.reconcile(emu.CursorPosition(), emu.IsAltScreen())
	}
	return emu, wt
}

func TestSoftWrapPlainURLAndHardLinePreservation(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()

	const cols, rows = 20, 10
	d := newDisplay(cols, rows)
	defer d.vt.Close()

	owner, err := d.join(nil, 1, request{Viewport: true, Cols: cols, Rows: rows}, master)
	if err != nil {
		t.Fatal(err)
	}
	samePassive, err := d.join(nil, 2, request{Viewport: true, Cols: cols, Rows: rows}, master)
	if err != nil {
		t.Fatal(err)
	}
	narrowPassive, err := d.join(nil, 3, request{Viewport: true, Cols: 12, Rows: rows}, master)
	if err != nil {
		t.Fatal(err)
	}
	widePassive, err := d.join(nil, 4, request{Viewport: true, Cols: 35, Rows: rows}, master)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, owner)
	sameInit := nextPaint(t, samePassive)
	narrowInit := nextPaint(t, narrowPassive)
	wideInit := nextPaint(t, widePassive)

	// 1. Plain wrapped URL spanning 3 rows (49 chars at 20 cols: 20 + 20 + 9).
	const longURL = "https://example.com/alpha/beta/gamma?foo=1&bar=22"
	// 2. Exact-width hard line (20 chars + \r\n + next line): MUST NEVER join!
	const exactHard1 = "https://hardline.io/"
	const exactHard2 = "separate-hard-row"
	// 3. Soft-wrapped line with trailing spaces before wrap: "head" + 16 spaces + "tail"
	const spacedWrap = "head" + "                " + "tail"
	// 4. Wide glyph early wrap at col 19: 19 ASCII + "界" + "end"
	const wideWrap = "1234567890123456789界end"

	// Stream the first URL in two chunks across the exact wrap boundary (20 chars
	// then remainder) to exercise incremental passive wrap-bit updates!
	d.output([]byte(longURL[:20]))
	nextPaint(t, owner)
	sameChunk1 := nextPaint(t, samePassive)
	narrowChunk1 := nextPaint(t, narrowPassive)
	wideChunk1 := nextPaint(t, widePassive)

	d.output([]byte(longURL[20:] + "\r\n" + exactHard1 + "\r\n" + exactHard2 + "\r\n" + spacedWrap + "\r\n" + wideWrap))
	nextPaint(t, owner)
	sameChunk2 := nextPaint(t, samePassive)
	narrowChunk2 := nextPaint(t, narrowPassive)
	wideChunk2 := nextPaint(t, widePassive)

	// Verify same-width incremental passive projection preserved EXACT wrap bits!
	sameEmu, sameWT := replayWithWraps(t, cols, rows, sameInit, sameChunk1, sameChunk2)
	// Rows 0->1->2: wrapped URL; Row 2: hard break; Row 3 (exactHard1): hard break!; Row 4 (exactHard2): hard break;
	// Row 5->6 (spacedWrap): wrapped!; Row 7->8 (wideWrap): wrapped with wrapCols=19!
	wantWrapped := []bool{true, true, false, false, false, true, false, true, false, false}
	for y, want := range wantWrapped {
		if got := sameWT.rowAt(y).wrapped; got != want {
			t.Fatalf("same-width passive row %d wrapped=%v, want %v (grid=%q)", y, got, want, sameEmu.String())
		}
	}
	if got := sameWT.rowAt(7).wrapCols; got != 19 {
		t.Fatalf("same-width passive wide-wrap row 7 wrapCols=%d, want 19", got)
	}
	if termLine(sameEmu, 8) != "界end" {
		t.Fatalf("wide wrap continuation corrupted: %q", termLine(sameEmu, 8))
	}

	// Verify narrower passive projection losslessly wraps normal streamed text at 12 cols
	// (anchored to bottom 10 visual rows, preserving exact soft-wrap bits without joining
	// hard lines or splitting wide glyphs), while wider passive projection reflows at 35 cols.
	narrowEmu, narrowWT := replayWithWraps(t, 12, rows, narrowInit, narrowChunk1, narrowChunk2)
	// 13 total wrapped visual rows at 12 cols:
	// longURL(5: 0..4), exactHard1(2: 5..6), exactHard2(2: 7..8), spacedWrap(2: 9..10), wideWrap(2: 11..12).
	// Bottom 10 visible rows are visual rows 3..12 -> wrap bits: T, F, T, F, T, F, T, F, T, F.
	wantNarrowLive := []bool{true, false, true, false, true, false, true, false, true, false}
	for y, want := range wantNarrowLive {
		if got := narrowWT.rowAt(y).wrapped; got != want {
			t.Fatalf("narrow passive stream row %d wrapped=%v, want %v (grid=%q)", y, got, want, narrowEmu.String())
		}
	}
	if got := termLine(narrowEmu, 2) + termLine(narrowEmu, 3); got != exactHard1 {
		t.Fatalf("narrow passive stream corrupted exactHard1: %q", got)
	}
	if got := termLine(narrowEmu, 4) + termLine(narrowEmu, 5); got != exactHard2 {
		t.Fatalf("narrow passive stream corrupted exactHard2: %q", got)
	}
	if got := termLine(narrowEmu, 8) + termLine(narrowEmu, 9); got != wideWrap {
		t.Fatalf("narrow passive stream corrupted wideWrap: %q", got)
	}

	wideEmu, wideWT := replayWithWraps(t, 35, rows, wideInit, wideChunk1, wideChunk2)
	// At 35 cols: longURL wraps 35+14 (T, F); exactHard1, exactHard2, spacedWrap, wideWrap each fit on 1 row (F).
	wantWideLive := []bool{true, false, false, false, false, false, false, false, false, false}
	for y, want := range wantWideLive {
		if got := wideWT.rowAt(y).wrapped; got != want {
			t.Fatalf("wide passive stream row %d wrapped=%v, want %v (grid=%q)", y, got, want, wideEmu.String())
		}
	}
	if got := termLine(wideEmu, 0) + termLine(wideEmu, 1); got != longURL {
		t.Fatalf("wide passive stream corrupted longURL: %q", got)
	}
	if got := termLine(wideEmu, 2); got != exactHard1 {
		t.Fatalf("wide passive stream joined exactHard1: %q", got)
	}
	if got := termLine(wideEmu, 3); got != exactHard2 {
		t.Fatalf("wide passive stream shifted exactHard2: %q", got)
	}
	if got := termLine(wideEmu, 4); got != spacedWrap {
		t.Fatalf("wide passive stream lost spaces on spacedWrap: %q", got)
	}
	if got := termLine(wideEmu, 5); got != wideWrap {
		t.Fatalf("wide passive stream corrupted wideWrap: %q", got)
	}

	// Verify cropped narrower and wider passive projections of cursor-positioned
	// grids still NEVER emit fake soft wraps.
	dc := newDisplay(cols, rows)
	defer dc.vt.Close()
	cOwner, _ := dc.join(nil, 1, request{Viewport: true, Cols: cols, Rows: rows}, nil)
	cNarrow, _ := dc.join(nil, 2, request{Viewport: true, Cols: 12, Rows: rows}, nil)
	cWide, _ := dc.join(nil, 3, request{Viewport: true, Cols: 35, Rows: rows}, nil)
	nextPaint(t, cOwner)
	cNarrowInit := nextPaint(t, cNarrow)
	cWideInit := nextPaint(t, cWide)
	dc.output([]byte("\x1b[2;1H" + longURL))
	nextPaint(t, cOwner)
	_, cNarrowWT := replayWithWraps(t, 12, rows, cNarrowInit, nextPaint(t, cNarrow))
	for y := range rows {
		if cNarrowWT.rowAt(y).wrapped {
			t.Fatalf("cropped narrower passive grid faked soft-wrap on row %d", y)
		}
	}
	_, cWideWT := replayWithWraps(t, 35, rows, cWideInit, nextPaint(t, cWide))
	for y := range rows {
		if cWideWT.rowAt(y).wrapped {
			t.Fatalf("wider mismatched passive grid faked soft-wrap on row %d", y)
		}
	}

	// Verify full replay (fresh same-width joiner), promotion, and redraw all preserve exact wrap bits.
	fresh, err := d.join(nil, 5, request{Viewport: true, Cols: cols, Rows: rows}, master)
	if err != nil {
		t.Fatal(err)
	}
	_, freshWT := replayWithWraps(t, cols, rows, nextPaint(t, fresh))
	for y, want := range wantWrapped {
		if got := freshWT.rowAt(y).wrapped; got != want {
			t.Fatalf("full replay row %d wrapped=%v, want %v", y, got, want)
		}
	}

	// Promotion of samePassive -> primary.
	if err := d.activate(samePassive, master); err != nil {
		t.Fatal(err)
	}
	_, promoWT := replayWithWraps(t, cols, rows, nextPaint(t, samePassive))
	for y, want := range wantWrapped {
		if got := promoWT.rowAt(y).wrapped; got != want {
			t.Fatalf("promotion row %d wrapped=%v, want %v", y, got, want)
		}
	}
	for _, v := range []*viewer{owner, narrowPassive, widePassive, fresh} {
		for v.out.count > 0 {
			nextPaint(t, v)
		}
	}

	// Redraw / picker return.
	d.Lock()
	samePassive.alt = false
	samePassive.syncModes = true
	d.refresh(samePassive)
	d.Unlock()
	_, redrawWT := replayWithWraps(t, cols, rows, nextPaint(t, samePassive))
	for y, want := range wantWrapped {
		if got := redrawWT.rowAt(y).wrapped; got != want {
			t.Fatalf("redraw row %d wrapped=%v, want %v", y, got, want)
		}
	}

	// Push rows into main scrollback (including scrolling row 0 of a wrapped line off the top).
	for i := range 6 {
		d.output([]byte(fmt.Sprintf("\r\nbottom-%d", i)))
		nextPaint(t, samePassive)
	}

	// Scrollback on WIDER viewer (60 cols):
	// - longURL unwraps into ONE unbroken line
	// - exactHard1 and exactHard2 stay TWO separate hard lines (NEVER joined!)
	// - spacedWrap unwraps with ALL 16 spaces preserved ("head                tail")
	// - wideWrap unwraps WITHOUT inserting a bogus space ("1234567890123456789界end")
	wideScroll, err := d.join(nil, 6, request{Viewport: true, Cols: 60, Rows: 10}, master)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, wideScroll)
	d.scroll(wideScroll, 50)
	wideHistEmu, wideHistWT := replayWithWraps(t, 60, 10, nextPaint(t, wideScroll))
	if got := termLine(wideHistEmu, 0); got != longURL {
		t.Fatalf("wider scrollback did not unwrap URL: got %q, want %q", got, longURL)
	}
	if got := termLine(wideHistEmu, 1); got != exactHard1 {
		t.Fatalf("wider scrollback joined exact-width hard line: row 1=%q", got)
	}
	if got := termLine(wideHistEmu, 2); got != exactHard2 {
		t.Fatalf("wider scrollback shifted hard line 2: row 2=%q", got)
	}
	if got := termLine(wideHistEmu, 3); got != spacedWrap {
		t.Fatalf("wider scrollback lost trailing spaces on wrapped row: got %q, want %q", got, spacedWrap)
	}
	if got := termLine(wideHistEmu, 4); got != wideWrap {
		t.Fatalf("wider scrollback inserted bogus space on wide wrap: got %q, want %q", got, wideWrap)
	}
	for y := range 5 {
		if wideHistWT.rowAt(y).wrapped {
			t.Fatalf("wider scrollback row %d unexpectedly wrapped", y)
		}
	}

	// Scrollback on NARROWER viewer (15 cols):
	// - longURL (49 chars) reflows into 4 soft-wrapped rows (15+15+15+4), wrap bits: T, T, T, F!
	// - exactHard1 (20 chars) reflows into 2 soft-wrapped rows (15+5), wrap bits: T, F (NEVER joins exactHard2!).
	narrowScroll, err := d.join(nil, 7, request{Viewport: true, Cols: 15, Rows: 10}, master)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, narrowScroll)
	d.scroll(narrowScroll, 100)
	narrowHistEmu, narrowHistWT := replayWithWraps(t, 15, 10, nextPaint(t, narrowScroll))
	wantNarrowWraps := []bool{true, true, true, false, true, false}
	for y, want := range wantNarrowWraps {
		if got := narrowHistWT.rowAt(y).wrapped; got != want {
			t.Fatalf("narrow scrollback row %d wrapped=%v, want %v (grid=%q)", y, got, want, narrowHistEmu.String())
		}
	}
	joinedURL := termLine(narrowHistEmu, 0) + termLine(narrowHistEmu, 1) + termLine(narrowHistEmu, 2) + termLine(narrowHistEmu, 3)
	if joinedURL != longURL {
		t.Fatalf("narrow scrollback reflow corrupted URL: got %q, want %q", joinedURL, longURL)
	}
	if got := termLine(narrowHistEmu, 4) + termLine(narrowHistEmu, 5); got != exactHard1 {
		t.Fatalf("narrow scrollback corrupted exactHard1: %q", got)
	}

	// Verify wrapped OSC 8 links preserve single contiguous span across soft-wrap
	// boundary (including leading linked space vs leading unlinked space on row 1).
	dw := newDisplay(10, 4)
	defer dw.vt.Close()
	pw, _ := dw.join(nil, 1, request{Viewport: true, Cols: 10, Rows: 4}, nil)
	sw, _ := dw.join(nil, 2, request{Viewport: true, Cols: 10, Rows: 4}, nil)
	nextPaint(t, pw)
	swInit := nextPaint(t, sw)
	dw.output([]byte("\x1b]8;id=w1;https://wrap.example/a\x1b\\0123456789 tail\x1b]8;;\x1b\\\r\n\x1b]8;id=w2;https://wrap.example/b\x1b\\abcdefghij\x1b]8;;\x1b\\ plain"))
	nextPaint(t, pw)
	swUpdate := nextPaint(t, sw)
	if bytes.Count(swUpdate, []byte("https://wrap.example/a")) != 1 {
		t.Fatalf("wrapped OSC 8 link broke into multiple spans across soft wrap: %q", swUpdate)
	}
	wEmu, wWT := replayWithWraps(t, 10, 4, swInit, swUpdate)
	if !wWT.rowAt(0).wrapped || !wWT.rowAt(2).wrapped {
		t.Fatalf("expected wrapped rows 0 and 2, got %+v / %+v", wWT.rowAt(0), wWT.rowAt(2))
	}
	assertCellLink(t, wEmu, 9, 0, "9", "https://wrap.example/a", "id=w1")
	assertCellLink(t, wEmu, 0, 1, " ", "https://wrap.example/a", "id=w1")
	assertCellLink(t, wEmu, 4, 1, "l", "https://wrap.example/a", "id=w1")
	assertCellLink(t, wEmu, 9, 2, "j", "https://wrap.example/b", "id=w2")
	assertCellLink(t, wEmu, 0, 3, " ", "", "")
	assertCellLink(t, wEmu, 1, 3, "p", "", "")
}

func TestSoftWrapNeverJoinsExplicitCUPOrDECAWMOffOrClearedBoundary(t *testing.T) {
	d := newDisplay(10, 4)
	defer d.vt.Close()
	owner, err := d.join(nil, 1, request{Viewport: true, Cols: 10, Rows: 4}, nil)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, owner)

	// 1. Explicit CUP filling full rows must NOT set wrapped.
	d.output([]byte("\x1b[1;1H0123456789\x1b[2;1Habcdefghij\x1b[3;1Hklmnopqrst"))
	nextPaint(t, owner)
	for y := range 4 {
		if d.wrap.rowAt(y).wrapped {
			t.Fatalf("explicit CUP row %d falsely marked wrapped", y)
		}
	}

	// 2. DECAWM off (?7l) writing past margin must NOT set wrapped.
	d.output([]byte("\x1b[2J\x1b[H\x1b[?7l0123456789XYZ\x1b[?7h"))
	nextPaint(t, owner)
	if d.wrap.rowAt(0).wrapped {
		t.Fatal("DECAWM-off write falsely marked row 0 wrapped")
	}

	// 3. Soft wrap across scrollback boundary followed by ED 2 must break wrap
	// so old scrolled-off line NEVER glues onto new row 0.
	d.output([]byte("\x1b[2J\x1b[H" + strings.Repeat("A", 15) + "\r\n" + strings.Repeat("B", 15) + "\r\n" + strings.Repeat("C", 15)))
	nextPaint(t, owner)
	// Row 0 of "A" scrolled off with wrapped=true; now clear display and draw fresh row 0.
	d.output([]byte("\x1b[2J\x1b[HFRESH-TOP"))
	nextPaint(t, owner)
	sv := d.snapshot()
	for _, line := range sv.source {
		s := line.String()
		if strings.Contains(s, "A") && strings.Contains(s, "FRESH-TOP") {
			t.Fatalf("ED 2 failed to break scrollback wrap boundary: %q", s)
		}
	}

	// 4. Wide glyph at end of scrolled-off wrapped row (where cvt Scrollback.pushRow
	// trims zero-width placeholder) must keep placeholder intact on reflow!
	d2 := newDisplay(10, 2)
	defer d2.vt.Close()
	v2, err := d2.join(nil, 1, request{Viewport: true, Cols: 10, Rows: 2}, nil)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, v2)
	// Row 0 = "12345678界" (8 ASCII + 2-wide '界' = 10 cols), wrapping onto "TAIL" on row 1, then scrolling row 0 off!
	d2.output([]byte("12345678界TAIL\r\nline2\r\nline3"))
	nextPaint(t, v2)
	d2.scroll(v2, 10)
	hEmu := assertNoOpenLink(t, 10, 2, nextPaint(t, v2))
	if got := termLine(hEmu, 0); got != "12345678界" {
		t.Fatalf("scrolled wide-end row corrupted: %q", got)
	}
	if got := termLine(hEmu, 1); got != "TAIL" {
		t.Fatalf("scrolled wide-end continuation corrupted: %q", got)
	}

	// 5. Incremental passive repaint with BCE background + stale tail on continuation row.
	d3 := newDisplay(10, 3)
	defer d3.vt.Close()
	p3, _ := d3.join(nil, 1, request{Viewport: true, Cols: 10, Rows: 3}, nil)
	s3, _ := d3.join(nil, 2, request{Viewport: true, Cols: 10, Rows: 3}, nil)
	emu3 := cvt.NewEmulator(10, 3)
	defer emu3.Close()
	nextPaint(t, p3)
	emu3.Write(nextPaint(t, s3))
	// Paint stale text across rows 0..1.
	d3.output([]byte("ZZZZZZZZZZ\r\nYYYYYYYYYY"))
	nextPaint(t, p3)
	emu3.Write(nextPaint(t, s3))
	// Overwrite with colored wide-char wrap leaving short continuation + gap spaces on row 1.
	d3.output([]byte("\x1b[H\x1b[44m123456789界\x1b[0m  x\x1b[K"))
	nextPaint(t, p3)
	emu3.Write(nextPaint(t, s3))
	if got := termLine(emu3, 0); got != "123456789" {
		t.Fatalf("stale col 9 not cleared on wide-char wrap: %q", got)
	}
	if c := emu3.CellAt(9, 0); !c.Style.IsZero() {
		t.Fatalf("BCE painted padding col 9: %+v", c.Style)
	}
	if got := termLine(emu3, 1); got != "界  x" {
		t.Fatalf("stale tail remained on continuation row: %q", got)
	}
}

func TestWrapTrackerCursorParityWithCVT(t *testing.T) {
	d := newDisplay(16, 6)
	defer d.vt.Close()

	// Exercise cursor, tabs, margins, IL/DL/SU/SD, RI/IND, ED/EL/ECH, REP,
	// DECSC/DECRC, alt screen, combining marks, wide glyphs, and split UTF-8.
	chunks := []string{
		"0123456789abcdefWRAP",
		"\t\x1b[2I\x1b[Z",
		"\x1b7\x1b[3;5H\x1b[4b\x1b8",
		"\x1b[2;5r\x1b[5;1Hscroll1\nscroll2\x1bM\x1b[L\x1b[M\x1b[2S\x1b[T\x1b[r",
		"e\u0301" + strings.Repeat("x", 14) + "\xe7", // split '界' across chunks
		"\x95\x8cafter",
		"\x1b[?1049h\x1b[1;1Halt-wrapped-line-past-sixteen\x1b[2;1H\x1b[K\x1b[?1049l",
		"\x1b[2;1H\x1b[1K\x1b[3;4H\x1b[5X\x1b[2A\x1b[3C\x1b[1B\x1b[2D\x1b[1E\x1b[1F",
		"\x1bcreset-ok",
	}
	for i, ch := range chunks {
		d.wrap.sync(d.vt.Width(), d.vt.Height(), d.vt.IsAltScreen())
		d.wrap.write([]byte(ch))
		_, _ = d.vt.Write([]byte(ch))
		gotPos := uv.Pos(d.wrap.scr().x, d.wrap.scr().y)
		wantPos := d.vt.CursorPosition()
		if gotPos != wantPos || d.wrap.alt != d.vt.IsAltScreen() {
			t.Fatalf("chunk %d (%q): tracker=(%v, alt=%v), cvt=(%v, alt=%v)",
				i, ch, gotPos, d.wrap.alt, wantPos, d.vt.IsAltScreen())
		}
		d.wrap.reconcile(wantPos, d.vt.IsAltScreen())
	}
}

func TestRealTmuxSoftWrapAndHardLinePlayback(t *testing.T) {
	tmuxPath, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}
	sockDir, err := os.MkdirTemp("/tmp", "ax-wrap-tm-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "s")
	t.Cleanup(func() {
		_ = exec.Command(tmuxPath, "-S", sock, "kill-server").Run()
	})

	// Build a display with a wrapped plain URL, an exact-width hard line,
	// a wide-glyph wrapped line, and an OSC 8 link with linked spaces.
	const cols, rows = 20, 10
	d := newDisplay(cols, rows)
	defer d.vt.Close()
	owner, _ := d.join(nil, 1, request{Viewport: true, Cols: cols, Rows: rows}, nil)
	nextPaint(t, owner)

	const (
		longURL    = "https://example.com/wrapped/plain/url/12345"
		exactHard1 = "12345678901234567890"
		exactHard2 = "NEXT-HARD-LINE"
		wideWrap   = "1234567890123456789界tail"
	)
	d.output([]byte(longURL + "\r\n" + exactHard1 + "\r\n" + exactHard2 + "\r\n" + wideWrap + "\r\n\x1b]8;id=t1;https://tmux.example\x1b\\link space\x1b]8;;\x1b\\"))
	nextPaint(t, owner)

	// Capture a full-replay frame (fresh viewer) AND a scrolled history frame.
	fresh, _ := d.join(nil, 2, request{Viewport: true, Cols: cols, Rows: rows}, nil)
	replayFrame := nextPaint(t, fresh)

	cleanEnv := make([]string, 0, len(os.Environ())+4)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "TMUX=") || strings.HasPrefix(kv, "TMUX_PANE=") {
			continue
		}
		cleanEnv = append(cleanEnv, kv)
	}
	cleanEnv = append(cleanEnv, "TERM=xterm-256color", "LANG=en_US.UTF-8", "LC_ALL=en_US.UTF-8")

	frameFile := filepath.Join(sockDir, "frame.bin")
	if err := os.WriteFile(frameFile, replayFrame, 0o600); err != nil {
		t.Fatal(err)
	}
	mk := exec.CommandContext(t.Context(), tmuxPath, "-f", "/dev/null", "-S", sock,
		"new-session", "-d", "-x", "20", "-y", "10", "-s", "w",
		"/bin/sh", "-c", fmt.Sprintf("cat %q; sleep 30", frameFile))
	mk.Env = cleanEnv
	if out, err := mk.CombinedOutput(); err != nil {
		if strings.Contains(string(out), "operation not permitted") || strings.Contains(err.Error(), "operation not permitted") {
			t.Skipf("tmux blocked by sandbox: %v (%s)", err, out)
		}
		t.Fatalf("tmux new-session failed: %v (%s)", err, out)
	}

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

	var joined string
	eventually(t, func() bool {
		joined = tmuxOut("capture-pane", "-p", "-J", "-t", "w:0.0")
		return strings.Contains(joined, "link space")
	})
	lines := strings.Split(strings.TrimRight(joined, "\n"), "\n")
	if len(lines) < 5 {
		t.Fatalf("unexpected tmux joined capture (%d lines): %q", len(lines), joined)
	}
	if lines[0] != longURL {
		t.Fatalf("tmux capture-pane -J broke wrapped URL: got %q, want %q", lines[0], longURL)
	}
	if lines[1] != exactHard1 || lines[2] != exactHard2 {
		t.Fatalf("tmux capture-pane -J falsely joined exact-width hard lines: %q / %q", lines[1], lines[2])
	}
	if lines[3] != wideWrap {
		t.Fatalf("tmux capture-pane -J corrupted wide-glyph soft wrap: got %q, want %q", lines[3], wideWrap)
	}
	if lines[4] != "link space" {
		t.Fatalf("tmux capture-pane -J lost linked text: %q", lines[4])
	}

	// Also verify reflowed paintHistory() at narrower width (15 cols) inside tmux.
	for i := range 12 {
		d.output([]byte(fmt.Sprintf("\r\npad-%02d", i)))
		nextPaint(t, owner)
	}
	narrow, _ := d.join(nil, 3, request{Viewport: true, Cols: 15, Rows: 10}, nil)
	nextPaint(t, narrow)
	d.scroll(narrow, 100)
	histFrame := nextPaint(t, narrow)
	histFile := filepath.Join(sockDir, "hist.bin")
	if err := os.WriteFile(histFile, histFrame, 0o600); err != nil {
		t.Fatal(err)
	}
	tmuxOut("new-session", "-d", "-x", "15", "-y", "10", "-s", "h", "/bin/sh", "-c", fmt.Sprintf("cat %q; sleep 30", histFile))
	var histJoined string
	eventually(t, func() bool {
		histJoined = tmuxOut("capture-pane", "-p", "-J", "-t", "h:0.0")
		return strings.Contains(histJoined, exactHard2)
	})
	histLines := strings.Split(strings.TrimRight(histJoined, "\n"), "\n")
	if len(histLines) < 5 || histLines[0] != longURL || histLines[1] != exactHard1 || histLines[2] != exactHard2 || histLines[3] != wideWrap || histLines[4] != "link space" {
		t.Fatalf("tmux reflowed history capture-pane -J mismatch: %q", histLines)
	}
}

func TestSizeShrinkThenGrowClearsStaleWrapMetadata(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()

	d := newDisplay(100, 30)
	defer d.vt.Close()
	primary, err := d.join(nil, 1, request{Viewport: true, Cols: 100, Rows: 30}, master)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, primary)

	// Build 100x30 grid:
	// - rows 2->3: soft-wrapped (both evicted into d.main when dy=6)
	// - rows 5->6: soft-wrapped (row 5 evicted at boundary dy-1, row 6 shifts to visible row 0)
	// - rows 10->11: soft-wrapped (shifts to visible rows 4->5)
	// - rows 12..25: distinct hard lines (old rows 11..12 and 16..17 land on visible rows 5..6 and 10..11!)
	var init bytes.Buffer
	init.WriteString("\x1b[1;1Hrow-00\r\nrow-01\r\n")
	init.WriteString("WRAP23-" + strings.Repeat("a", 93) + "CONT23\r\n") // rows 2->3
	init.WriteString("row-04\r\n")                                       // row 4
	init.WriteString("WRAP56-" + strings.Repeat("b", 93) + "CONT56\r\n") // rows 5->6
	init.WriteString("row-07\r\nrow-08\r\nrow-09\r\n")                   // rows 7..9
	init.WriteString("WRAP10-" + strings.Repeat("c", 93) + "CONT10\r\n") // rows 10->11
	for y := 12; y <= 25; y++ {
		if y < 25 {
			fmt.Fprintf(&init, "HARD-%02d\r\n", y)
		} else {
			fmt.Fprintf(&init, "HARD-%02d", y)
		}
	}
	d.output(init.Bytes())
	nextPaint(t, primary)

	if !d.wrap.rowAt(2).wrapped || !d.wrap.rowAt(5).wrapped || !d.wrap.rowAt(10).wrapped {
		t.Fatalf("setup missing expected wraps: r2=%+v r5=%+v r10=%+v", d.wrap.rowAt(2), d.wrap.rowAt(5), d.wrap.rowAt(10))
	}

	// Zoom in: 100x30 -> 100x20 (dy = 6). Live primary skips d.refresh().
	if err := d.resize(primary, master, 100, 20); err != nil {
		t.Fatal(err)
	}
	if primary.out.count != 0 {
		t.Fatalf("live primary shrink emitted unexpected snapshot: %q", nextPaint(t, primary))
	}
	if got, want := uv.Pos(d.wrap.scr().x, d.wrap.scr().y), d.vt.CursorPosition(); got != want {
		t.Fatalf("after shrink wrap cursor=%v, cvt=%v", got, want)
	}

	// Zoom right back out before any new harness output: 100x20 -> 100x30.
	if err := d.resize(primary, master, 100, 30); err != nil {
		t.Fatal(err)
	}
	if got, want := uv.Pos(d.wrap.scr().x, d.wrap.scr().y), d.vt.CursorPosition(); got != want {
		t.Fatalf("after grow wrap cursor=%v, cvt=%v", got, want)
	}

	// No visible row may carry pre-shrink stale wrap bits (especially rows 5 and 10!).
	for y := range 30 {
		if d.wrap.rowAt(y).wrapped {
			t.Fatalf("stale visible wrap survived shrink-then-grow on row %d: %+v", y, d.wrap.rowAt(y))
		}
	}

	// Evicted boundary row 5 in d.main must have wrapped=false, while rows 2->3
	// evicted together remain logically joined inside d.main.
	sv := d.snapshot()
	var lines []string
	for _, l := range sv.source {
		lines = append(lines, l.String())
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "WRAP23-"+strings.Repeat("a", 93)+"CONT23") {
		t.Fatalf("evicted wrapped pair 2->3 lost in d.main: %q", joined)
	}
	for _, l := range lines {
		if strings.Contains(l, "WRAP56-") && strings.Contains(l, "CONT56") {
			t.Fatalf("evicted boundary row 5 retained stale wrapped=true across shrink: %q", l)
		}
		if strings.Contains(l, "HARD-16") && strings.Contains(l, "HARD-17") {
			t.Fatalf("stale wrap falsely joined distinct shifted hard lines 16 and 17: %q", l)
		}
		if strings.Contains(l, "CONT10") && strings.Contains(l, "HARD-12") {
			t.Fatalf("stale wrap falsely joined shifted rows 5 and 6: %q", l)
		}
	}

	// Joining a secondary viewer must also observe zero stale wraps on shifted rows.
	peer, err := d.join(nil, 2, request{Viewport: true, Cols: 100, Rows: 30}, master)
	if err != nil {
		t.Fatal(err)
	}
	_, peerWT := replayWithWraps(t, 100, 30, nextPaint(t, peer))
	for y := range 30 {
		if peerWT.rowAt(y).wrapped {
			t.Fatalf("secondary paint after shrink-then-grow emitted stale wrap on row %d", y)
		}
	}

	// Alt-screen shrink-then-grow must also break d.alt boundary wrap and clear alt wrap flags.
	d.output([]byte("\x1b[?1049h\x1b[1;1Halt0\r\n" + "ALT12-" + strings.Repeat("z", 94) + "ALTCONT\r\nalt3\r\nalt4\r\nalt5"))
	nextPaint(t, primary)
	nextPaint(t, peer)
	if !d.wrap.rowAt(1).wrapped {
		t.Fatal("expected alt row 1 wrapped")
	}
	if err := d.resize(primary, master, 100, 4); err != nil {
		t.Fatal(err)
	}
	if err := d.resize(primary, master, 100, 30); err != nil {
		t.Fatal(err)
	}
	for y := range 30 {
		if d.wrap.rowAt(y).wrapped {
			t.Fatalf("stale alt wrap survived shrink-then-grow on row %d", y)
		}
	}
	altSV := d.snapshot()
	for _, l := range altSV.source {
		if s := l.String(); strings.Contains(s, "ALT12-") && strings.Contains(s, "ALTCONT") {
			t.Fatalf("alt evicted boundary row retained stale wrapped=true: %q", s)
		}
	}
}

func TestWrapTrackerPerfInvariantsAndWriteGridFastPaths(t *testing.T) {
	// 1. Oversized grapheme cluster does not pin backing capacity after flush.
	w := newWrapTracker(80, 24)
	w.write([]byte("e" + strings.Repeat("\u0301", 2000)))
	if got := cap(w.grapheme); got > maxGraphemeCap {
		t.Fatalf("grapheme backing capacity leaked: cap=%d > %d", got, maxGraphemeCap)
	}

	// 2. scrolledMain head index reuses backing slice with zero capacity leak / allocs.
	d := newDisplay(40, 4)
	defer d.vt.Close()
	line := []byte("012345678901234567890123456789\r\n")
	for range 20 {
		d.writeGrid(line)
	}
	allocs := testing.AllocsPerRun(200, func() {
		d.wrap.write(line)
		_ = d.wrap.popScrolledMain()
		d.wrap.reconcile(uv.Pos(d.wrap.scr().x, d.wrap.scr().y), d.wrap.alt)
	})
	if allocs != 0 {
		t.Fatalf("steady-state wrapTracker scroll allocated %.2f allocs/run, want 0", allocs)
	}
	if cap(d.wrap.scrolledMain) > 8 {
		t.Fatalf("scrolledMain capacity leaked on steady scrolling: cap=%d", cap(d.wrap.scrolledMain))
	}

	// 3. isolatedRune + clusterWidths cache matches cvt exactly and stays bounded.
	d2 := newDisplay(16, 8)
	defer d2.vt.Close()
	samples := []string{
		"╭──────────────╮",
		"│ ⠋⠙⠹⠸ ████████│",
		"123456789012345界next",
		"123456789012345한글ok",
		"e\u0301a\u0308→✓•界─│",
	}
	for i, s := range samples {
		chunk := []byte("\x1b[2J\x1b[H" + s)
		d2.wrap.sync(d2.vt.Width(), d2.vt.Height(), d2.vt.IsAltScreen())
		d2.wrap.write(chunk)
		_, _ = d2.vt.Write(chunk)
		gotPos := uv.Pos(d2.wrap.scr().x, d2.wrap.scr().y)
		wantPos := d2.vt.CursorPosition()
		if gotPos != wantPos {
			t.Fatalf("sample %d (%q): wrap cursor=%v, cvt=%v", i, s, gotPos, wantPos)
		}
		d2.wrap.reconcile(wantPos, d2.vt.IsAltScreen())
	}
	// Verify cache bound when >maxWrapClusters distinct CJK runes arrive.
	var many bytes.Buffer
	for r := rune(0x4E00); r < 0x4E00+maxWrapClusters+200; r++ {
		many.WriteRune(r)
	}
	d2.wrap.write(many.Bytes())
	if got := len(d2.wrap.clusterWidths); got > maxWrapClusters {
		t.Fatalf("clusterWidths exceeded bound: %d > %d", got, maxWrapClusters)
	}

	// 4. Mid-chunk main->alt switch with newlines in one writeGrid call still
	// captures alt-screen scrollback rows accurately; literal 'J' does not clear erasing.
	d3 := newDisplay(20, 3)
	defer d3.vt.Close()
	owner, _ := d3.join(nil, 1, request{Viewport: true, Cols: 20, Rows: 3}, nil)
	nextPaint(t, owner)
	d3.output([]byte("Java JSON main\r\n\x1b[?1049halt-line-1\r\nalt-line-2\r\nalt-line-3\r\nalt-line-4"))
	nextPaint(t, owner)
	d3.scroll(owner, 10)
	altFrame := assertNoOpenLink(t, 20, 3, nextPaint(t, owner))
	if !strings.Contains(altFrame.String(), "alt-line-1") {
		t.Fatalf("mid-chunk main->alt lost alt scrollback line 1: %q", altFrame.String())
	}

	// 5. Split UTF-8 across writeGrid chunks must still hold passive viewport
	// until the UTF-8 rune completes (d.boundary must NOT skip partial UTF-8).
	d4 := newDisplay(20, 4)
	defer d4.vt.Close()
	p4, _ := d4.join(nil, 1, request{Viewport: true, Cols: 20, Rows: 4}, nil)
	s4, _ := d4.join(nil, 2, request{Viewport: true, Cols: 20, Rows: 4}, nil)
	nextPaint(t, p4)
	nextPaint(t, s4)
	d4.output([]byte("ok\xe7\x95")) // first 2 bytes of '界'
	nextPaint(t, p4)
	if s4.out.count != 0 {
		t.Fatalf("passive viewport flushed mid-UTF-8 rune: %q", nextPaint(t, s4))
	}
	d4.output([]byte("\x8c!"))
	nextPaint(t, p4)
	s4Emu := assertNoOpenLink(t, 20, 4, nextPaint(t, s4))
	if got := termLine(s4Emu, 0); got != "ok界!" {
		t.Fatalf("split UTF-8 did not complete cleanly: %q", got)
	}
}

func BenchmarkWriteGridAndWrapTracker(b *testing.B) {
	// 1. Dense Unicode TUI chrome (box drawing, blocks, Braille spinners, CJK, SGR).
	var tui bytes.Buffer
	tui.WriteString(ansi.SetModeSynchronizedOutput + "\x1b[?25l\x1b[H")
	border := "╭" + strings.Repeat("─", 158) + "╮"
	tui.WriteString("\x1b[38;2;120;180;255m" + border + "\x1b[0m")
	spinners := []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧"}
	for y := 2; y <= 46; y++ {
		fmt.Fprintf(&tui, "\x1b[%d;1H│ %s \x1b[38;2;180;230;170m任务-%02d ████████ %s\x1b[0m │",
			y, spinners[y%len(spinners)], y, strings.Repeat("─界", 65))
	}
	tui.WriteString("\x1b[47;1H╰" + strings.Repeat("─", 158) + "╯\x1b[?25h" + ansi.ResetModeSynchronizedOutput)
	tuiBytes := tui.Bytes()

	// 2. High-volume main-screen scrolling burst (200 lines of diff/log output).
	var scroll bytes.Buffer
	for i := range 200 {
		fmt.Fprintf(&scroll, "+[%04d] func handleLine(x int) { // diff log line with URL https://example.com/item/%04d and Java/JSON text }\r\n", i, i)
	}
	scrollBytes := scroll.Bytes()

	// 3. Wrapped ASCII + CJK lines without CSI escapes.
	wrappedBytes := []byte(strings.Repeat("https://example.com/a/b/c/d/e/f/g/h/i/j/k/l/m/n/o/p/q/r/s/t/u/v/w/x/y/z ", 40) + "\r\n")

	cases := []struct {
		name string
		data []byte
	}{
		{"unicode-tui-frame", tuiBytes},
		{"main-scroll-200lines", scrollBytes},
		{"ascii-wrapped-burst", wrappedBytes},
	}

	for _, tc := range cases {
		b.Run("writeGrid/"+tc.name, func(b *testing.B) {
			d := newDisplay(160, 48)
			defer d.vt.Close()
			b.ReportAllocs()
			b.SetBytes(int64(len(tc.data)))
			b.ResetTimer()
			for b.Loop() {
				for rest := tc.data; len(rest) > 0; {
					n := d.writeGrid(rest)
					rest = rest[n:]
				}
			}
		})
		b.Run("wrapTracker/"+tc.name, func(b *testing.B) {
			w := newWrapTracker(160, 48)
			b.ReportAllocs()
			b.SetBytes(int64(len(tc.data)))
			b.ResetTimer()
			for b.Loop() {
				w.write(tc.data)
				w.reconcile(uv.Pos(w.scr().x, w.scr().y), w.alt)
			}
		})
	}
}
