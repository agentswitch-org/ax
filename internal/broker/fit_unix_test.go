//go:build darwin || linux

package broker

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"charm.land/cvt"
	"github.com/charmbracelet/x/ansi"
	"github.com/creack/pty"
	"golang.org/x/term"
)

func TestFitExactSizesSplitAndGenuineFocusHandoff(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()

	checkSize := func(label string, cols, rows uint16) {
		t.Helper()
		ws, err := pty.GetsizeFull(slave)
		if err != nil || ws.Cols != cols || ws.Rows != rows {
			t.Fatalf("%s: PTY=%+v want %dx%d (err=%v)", label, ws, cols, rows, err)
		}
	}

	d := newDisplay(80, 24)
	defer d.vt.Close()
	checkAll := func(label string, owner *viewer, cols, rows uint16) {
		t.Helper()
		checkSize(label, cols, rows)
		if d.viewers[0] != owner || d.vt.Width() != int(cols) || d.vt.Height() != int(rows) {
			t.Fatalf("%s: owner=%p want %p, grid=%dx%d want %dx%d",
				label, d.viewers[0], owner, d.vt.Width(), d.vt.Height(), cols, rows)
		}
	}

	// Tern (225x63) joins first. Joining larger Rex (269x78) or a popup/hidden
	// launch must NOT optimistically steal PTY ownership.
	tern, err := d.join(nil, 1, request{Viewport: true, Cols: 225, Rows: 63}, master)
	if err != nil {
		t.Fatal(err)
	}
	ternInit := nextPaint(t, tern)
	if !bytes.Contains(ternInit, []byte(ansi.SetModeFocusEvent)) || bytes.Contains(ternInit, []byte(ansi.ResetModeFocusEvent)) {
		t.Fatalf("tern join must enable ?1004h without toggling off: %q", ternInit)
	}
	checkAll("tern-join", tern, 225, 63)

	rex, err := d.join(nil, 2, request{Viewport: true, Cols: 269, Rows: 78}, master)
	if err != nil {
		t.Fatal(err)
	}
	rexInit := nextPaint(t, rex)
	if !bytes.Contains(rexInit, []byte(ansi.SetModeFocusEvent)) || bytes.Contains(rexInit, []byte(ansi.ResetModeFocusEvent)) {
		t.Fatalf("rex join must enable ?1004h without toggling off: %q", rexInit)
	}
	checkAll("rex-passive-join-no-steal", tern, 225, 63)

	popup, err := d.join(nil, 3, request{Viewport: true, PopupSource: strings.Repeat("a", 64), Cols: 280, Rows: 80}, master)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, popup)
	checkAll("popup-join-no-steal", tern, 225, 63)

	// Genuine focus-in on Rex records focus state without resizing the PTY,
	// stealing ownership, or repainting any viewer.
	if out, err := d.input(rex, master, request{Op: "write", Data: []byte("\x1b[I")}, false); err != nil || len(out) != 0 {
		t.Fatalf("rex focus-in: out=%q err=%v", out, err)
	}
	if !rex.focused {
		t.Fatal("rex focus-in did not mark rex focused")
	}
	checkAll("rex-focus-in-stable", tern, 225, 63)
	for name, v := range map[string]*viewer{"rex": rex, "tern": tern, "popup": popup} {
		if v.out.count != 0 {
			t.Fatalf("%s focus-in emitted unexpected repaint: %q", name, nextPaint(t, v))
		}
	}

	// Genuine native resize/zoom on focused Rex (269x78 -> 260x76) promotes Rex
	// without toggling ?1004 on demoted Tern or promoted Rex.
	if err := d.resize(rex, master, 260, 76); err != nil {
		t.Fatal(err)
	}
	checkAll("rex-focused-resize", rex, 260, 76)
	for name, v := range map[string]*viewer{"rex": rex, "tern": tern, "popup": popup} {
		frame := nextPaint(t, v)
		if bytes.Contains(frame, []byte(ansi.ResetModeFocusEvent)) || bytes.Contains(frame, []byte(ansi.SetModeFocusEvent)) {
			t.Fatalf("%s promotion/demotion must not toggle ?1004: %q", name, frame)
		}
	}

	// Rex splits 260x76 -> 132x78 even if focus-out (\x1b[O) arrives first
	// (split moved focus to the new right pane). Background Tern (225x63) has
	// larger area (14175 > 10296) and must NOT steal!
	if out, err := d.input(rex, master, request{Op: "write", Data: []byte("\x1b[O")}, false); err != nil || len(out) != 0 {
		t.Fatalf("rex focus-out: out=%q err=%v", out, err)
	}
	if err := d.resize(rex, master, 132, 78); err != nil {
		t.Fatal(err)
	}
	checkAll("rex-split-132x78", rex, 132, 78)
	if rex.out.count != 0 {
		t.Fatalf("live primary split emitted stale snapshot: %q", nextPaint(t, rex))
	}
	nextPaint(t, tern)
	nextPaint(t, popup)

	// Background Tern and popup resizes must never touch PTY size.
	if err := d.resize(tern, master, 240, 68); err != nil {
		t.Fatal(err)
	}
	if err := d.resize(popup, master, 300, 90); err != nil {
		t.Fatal(err)
	}
	checkAll("background-resizes-ignored", rex, 132, 78)
	nextPaint(t, tern)
	nextPaint(t, popup)

	// Transient focus-in immediately followed by focus-out in one chunk must not steal.
	if out, err := d.input(tern, master, request{Op: "write", Data: []byte("\x1b[I\x1b[O")}, false); err != nil || len(out) != 0 {
		t.Fatalf("transient focus blink: out=%q err=%v", out, err)
	}
	if tern.focused {
		t.Fatal("transient focus blink left tern focused")
	}
	checkAll("transient-blink-no-steal", rex, 132, 78)

	// Genuine focus-in and passive left-click on Tern must NOT resize PTY or steal ownership.
	if out, err := d.input(tern, master, request{Op: "write", Data: []byte("\x1b[I")}, false); err != nil || len(out) != 0 {
		t.Fatalf("tern focus-in: out=%q err=%v", out, err)
	}
	if !tern.focused {
		t.Fatal("tern focus-in did not mark tern focused")
	}
	checkAll("tern-focus-in-stable", rex, 132, 78)
	if out, err := d.input(tern, master, request{Op: "mouse", Data: []byte("\x1b[<0;12;5M")}, true); err != nil || len(out) != 0 {
		t.Fatalf("tern passive click: out=%q err=%v", out, err)
	}
	checkAll("tern-passive-click-stable", rex, 132, 78)
	for name, v := range map[string]*viewer{"rex": rex, "tern": tern, "popup": popup} {
		if v.out.count != 0 {
			t.Fatalf("%s focus/click emitted unexpected repaint: %q", name, nextPaint(t, v))
		}
	}

	// Meaningful input on passive Tern activates Tern (240x68) and preserves input.
	if out, err := d.input(tern, master, request{Op: "write", Data: []byte("hi")}, true); err != nil || string(out) != "hi" {
		t.Fatalf("tern input: out=%q err=%v", out, err)
	}
	checkAll("tern-input", tern, 240, 68)
	nextPaint(t, tern)
	nextPaint(t, rex)
	nextPaint(t, popup)

	// On disconnect of primary Tern, prefer a remaining genuinely focused viewer
	// (popup) over unfocused Rex; then disconnecting popup promotes Rex (132x78).
	popup.focused = true
	rex.focused = false
	d.leave(tern, master)
	checkAll("disconnect-prefers-focused", popup, 300, 90)
	nextPaint(t, popup)
	nextPaint(t, rex)

	d.leave(popup, master)
	checkAll("disconnect-fallback-rex", rex, 132, 78)
	nextPaint(t, rex)

	// Web/legacy (!viewport) primary ownership must not be stolen by physical focus-in.
	dw := newDisplay(100, 30)
	defer dw.vt.Close()
	web := attachGrid(t, dw, master, 100, 30)
	nextPaint(t, web)
	phys, err := dw.join(nil, 4, request{Viewport: true, Cols: 132, Rows: 78}, master)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, phys)
	if out, err := dw.input(phys, master, request{Op: "write", Data: []byte("\x1b[I")}, false); err != nil || len(out) != 0 {
		t.Fatalf("web ownership focus-in: out=%q err=%v", out, err)
	}
	if dw.viewers[0] != web || dw.vt.Width() != 100 || dw.vt.Height() != 30 {
		t.Fatalf("physical focus-in stole Web/legacy ownership: grid=%dx%d", dw.vt.Width(), dw.vt.Height())
	}
}

func TestFitFocusModeTogglesSuppressionStaleRepliesAndScroll(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()

	d := newDisplay(132, 78)
	defer d.vt.Close()
	a, err := d.join(nil, 1, request{Viewport: true, Cols: 132, Rows: 78}, master)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, a)
	b, err := d.join(nil, 2, request{Viewport: true, Cols: 225, Rows: 63}, master)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, b)

	// 1. Harness has NOT requested ?1004h: focus events must be suppressed from
	// PTY, while mixed user input and bracketed paste pass cleanly.
	if out, err := d.input(a, master, request{Op: "write", Data: []byte("\x1b[I")}, false); err != nil || len(out) != 0 {
		t.Fatalf("unexpected injected focus-in: %q, %v", out, err)
	}
	if out, err := d.input(a, master, request{Op: "write", Data: []byte("\x1b[Ihello")}, true); err != nil || string(out) != "hello" {
		t.Fatalf("mixed focus-in + input: got %q, %v", out, err)
	}
	const pasted = "\x1b[200~\x1b[I\x1b[O\x1b[201~"
	if out, err := d.input(a, master, request{Op: "write", Data: []byte(pasted)}, true); err != nil || string(out) != pasted {
		t.Fatalf("bracketed paste corrupted: got %q, %v", out, err)
	}

	// 2. Mode toggles on primary raw stream (?1004l, combined ?1000;1004l, split
	// ?100 + 4l, RIS ESC c, DECSTR CSI ! p) must immediately restore ?1004h.
	for _, seq := range [][]string{
		{"\x1b[?1004l"},
		{"\x1b[?1000;1004l"},
		{"\x1b[?100", "4l"},
		{"\x1bc"},
		{"\x1b[!p"},
	} {
		var combined bytes.Buffer
		for _, part := range seq {
			d.output([]byte(part))
			combined.Write(nextPaint(t, a))
		}
		if !bytes.HasSuffix(combined.Bytes(), []byte(ansi.SetModeFocusEvent)) {
			t.Fatalf("sequence %q did not restore ?1004h on primary: %q", seq, combined.String())
		}
		for b.out.count > 0 {
			nextPaint(t, b)
		}
	}

	// 3. Harness requests ?1004h: forward focus transitions ONCE, suppress
	// duplicate/synthetic replies even after redundant ?1004h, and suppress
	// passive viewer focus-out so it cannot blur the active primary's app.
	d.output([]byte("\x1b[?1004h"))
	nextPaint(t, a)
	if out, err := d.input(a, master, request{Op: "write", Data: []byte("\x1b[I")}, false); err != nil || string(out) != "\x1b[I" {
		t.Fatalf("app-requested focus-in not forwarded: %q, %v", out, err)
	}
	// Duplicate focus-in and redundant ?1004h + synthetic focus-in must not loop.
	if out, err := d.input(a, master, request{Op: "write", Data: []byte("\x1b[I")}, false); err != nil || len(out) != 0 {
		t.Fatalf("duplicate focus-in looped: %q, %v", out, err)
	}
	d.output([]byte("\x1b[?1004h"))
	nextPaint(t, a)
	if out, err := d.input(a, master, request{Op: "write", Data: []byte("\x1b[I")}, false); err != nil || len(out) != 0 {
		t.Fatalf("redundant ?1004h triggered synthetic focus-in loop: %q, %v", out, err)
	}
	// Passive focus-out must not reach the app while primary is active.
	if out, err := d.input(b, master, request{Op: "write", Data: []byte("\x1b[O")}, false); err != nil || len(out) != 0 {
		t.Fatalf("passive focus-out leaked to app: %q, %v", out, err)
	}
	// Primary focus-out forwarded once; duplicate suppressed.
	if out, err := d.input(a, master, request{Op: "write", Data: []byte("\x1b[O")}, false); err != nil || string(out) != "\x1b[O" {
		t.Fatalf("primary focus-out not forwarded: %q, %v", out, err)
	}
	if out, err := d.input(a, master, request{Op: "write", Data: []byte("\x1b[O")}, false); err != nil || len(out) != 0 {
		t.Fatalf("duplicate focus-out leaked: %q, %v", out, err)
	}
	// Harness turns off ?1004l: restores ?1004h on physical terminal AND
	// suppresses further app focus events.
	d.output([]byte("\x1b[?1004l"))
	if raw := nextPaint(t, a); !bytes.HasSuffix(raw, []byte(ansi.SetModeFocusEvent)) {
		t.Fatalf("?1004l did not restore ?1004h: %q", raw)
	}
	if out, err := d.input(a, master, request{Op: "write", Data: []byte("\x1b[I")}, false); err != nil || len(out) != 0 {
		t.Fatalf("focus-in leaked after harness disabled ?1004l: %q, %v", out, err)
	}

	// 4. Stale protocol replies from passive viewer (complete and split) must be
	// dropped while primary replies pass through.
	for _, chunks := range [][]string{
		{"\x1b[12;42R"},
		{"\x1b[?62;1c"},
		{"\x1b[12;", "42R"},
		{"\x1b]10;rgb:ffff", "/ffff/ffff\a"},
	} {
		for _, c := range chunks {
			if out, err := d.input(b, master, request{Op: "write", Data: []byte(c)}, false); err != nil || len(out) != 0 {
				t.Fatalf("passive stale reply %q leaked: %q, %v", chunks, out, err)
			}
		}
	}
	if out, err := d.input(a, master, request{Op: "write", Data: []byte("\x1b[12;42R")}, false); err != nil || string(out) != "\x1b[12;42R" {
		t.Fatalf("primary reply dropped: %q, %v", out, err)
	}

	// 5. Focus-in and resizing while scrolled in local history keep scrollback
	// intact and never steal PTY ownership from the live primary.
	var hist bytes.Buffer
	for i := range 90 {
		fmt.Fprintf(&hist, "line-%02d\r\n", i)
	}
	d.output(hist.Bytes())
	nextPaint(t, a)
	for b.out.count > 0 {
		nextPaint(t, b)
	}
	d.scroll(b, 15)
	if b.history == nil {
		t.Fatal("expected b scrolled in history")
	}
	nextPaint(t, b)
	if out, err := d.input(b, master, request{Op: "write", Data: []byte("\x1b[I")}, false); err != nil || len(out) != 0 {
		t.Fatalf("scrolled focus-in failed: %q, %v", out, err)
	}
	if !b.focused || d.viewers[0] != a || b.history == nil || d.vt.Width() != 132 || d.vt.Height() != 78 {
		t.Fatalf("scrolled focus-in disturbed history or stole PTY: focused=%v owner=%v hist=%v grid=%dx%d",
			b.focused, d.viewers[0] == a, b.history != nil, d.vt.Width(), d.vt.Height())
	}
	if err := d.resize(b, master, 200, 60); err != nil {
		t.Fatal(err)
	}
	if d.viewers[0] != a || b.history == nil || d.vt.Width() != 132 || d.vt.Height() != 78 {
		t.Fatalf("scrolled focused resize stole PTY: owner=%v hist=%v grid=%dx%d",
			d.viewers[0] == a, b.history != nil, d.vt.Width(), d.vt.Height())
	}
}

func TestFitPassiveLeftAnchoredStabilityAndSplitANSI(t *testing.T) {
	// Tern 225x63 active primary with
	// passive Rex 132x78 (narrower, taller) and passive 132x50 (narrower, shorter).
	d := newDisplay(225, 63)
	defer d.vt.Close()
	tern, err := d.join(nil, 1, request{Viewport: true, Cols: 225, Rows: 63}, nil)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, tern)

	// Populate OMP-style screen with left margin, wide chars right on the 132-col
	// boundary (col 131-132), editor prompt at row 61 (0-based 60), divider at 61,
	// and status bar at 62.
	var init bytes.Buffer
	init.WriteString(ansi.SetModeSynchronizedOutput + "\x1b[?25l\x1b[H")
	for y := range 60 {
		left := fmt.Sprintf("L%02d | ", y)
		pad := strings.Repeat("a", 131-len(left))
		fmt.Fprintf(&init, "\x1b[%d;1H\x1b[K%s%s界RIGHT-%02d", y+1, left, pad, y)
	}
	init.WriteString("\x1b[61;1H\x1b[Kprompt> 界edit")
	init.WriteString("\x1b[62;1H\x1b[K" + strings.Repeat("─", 225))
	init.WriteString("\x1b[63;1H\x1b[KSTATUS-LEFT" + strings.Repeat(" ", 180) + "STATUS-RIGHT")
	init.WriteString("\x1b[61;15H\x1b[?25h" + ansi.ResetModeSynchronizedOutput)
	d.output(init.Bytes())
	nextPaint(t, tern)

	rex, err := d.join(nil, 2, request{Viewport: true, Cols: 132, Rows: 78}, nil)
	if err != nil {
		t.Fatal(err)
	}
	short, err := d.join(nil, 3, request{Viewport: true, Cols: 132, Rows: 50}, nil)
	if err != nil {
		t.Fatal(err)
	}
	rexTerm := cvt.NewEmulator(132, 78)
	defer rexTerm.Close()
	shortTerm := cvt.NewEmulator(132, 50)
	defer shortTerm.Close()
	rexTerm.Write(nextPaint(t, rex))
	shortTerm.Write(nextPaint(t, short))

	if rex.origin.X != 0 || rex.origin.Y != 0 {
		t.Fatalf("rex 132x78 initial origin=%v, want (0,0)", rex.origin)
	}
	if short.origin.X != 0 || short.origin.Y != 13 {
		t.Fatalf("short 132x50 initial origin=%v, want (0,13)", short.origin)
	}

	// Sweep VISIBLE cursor past col 144 (old follow() 45-col jump!), col 224,
	// top-row spinner sweeps, status flicker, and split non-sync ANSI chunks.
	sweeps := [][]string{
		{"\x1b[10;145Hvisible-at-145"},
		{"\x1b[63;210H12.4s"},
		{"\x1b[2;1H\x1b[KL01 | ⠋ spinning"},
		{"\x1b[63;1H\x1b[K"},
		{"\x1b[63;1H\x1b[KSTATUS-LEFT" + strings.Repeat(" ", 180) + "STATUS-RIGHT"},
		{"\x1b[H\x1b[?25", "l\x1b[1;1H\x1b[KL00 | synced-split\x1b[61;15H\x1b[?25h"},
		{ansi.SetModeSynchronizedOutput + "\x1b[61;15H!\x1b[63;220H*", ansi.ResetModeSynchronizedOutput},
	}
	for step, chunks := range sweeps {
		for ci, chunk := range chunks {
			d.output([]byte(chunk))
			nextPaint(t, tern)
			// Mid-split chunk (before final chunk) must not flush passive viewport.
			if ci < len(chunks)-1 && (rex.out.count != 0 || short.out.count != 0) {
				t.Fatalf("step %d chunk %d flushed mid-sequence", step, ci)
			}
		}
		for _, pair := range []struct {
			name string
			v    *viewer
			emu  *cvt.Emulator
			want int
		}{
			{"rex-132x78", rex, rexTerm, 0},
			{"short-132x50", short, shortTerm, 13},
		} {
			for pair.v.out.count > 0 {
				frame := nextPaint(t, pair.v)
				if bytes.Contains(frame, []byte("\x1b[2J")) {
					t.Fatalf("step %d %s emitted ED2: %q", step, pair.name, frame)
				}
				pair.emu.Write(frame)
			}
			if pair.v.origin.X != 0 || pair.v.origin.Y != pair.want {
				t.Fatalf("step %d %s origin=%v, want (0,%d)", step, pair.name, pair.v.origin, pair.want)
			}
		}
	}

	// Left margin, editor, status bar, and wide char boundary must all be intact.
	if got := termLine(rexTerm, 0); !strings.HasPrefix(got, "L00 | synced-split") {
		t.Fatalf("rex top left margin lost: %q", got)
	}
	if got := termLine(rexTerm, 1); !strings.HasPrefix(got, "L01 | ⠋ spinning") {
		t.Fatalf("rex spinner row lost: %q", got)
	}
	if got := termLine(rexTerm, 60); !strings.HasPrefix(got, "prompt> 界edit!") {
		t.Fatalf("rex editor prompt lost: %q", got)
	}
	if got := termLine(rexTerm, 62); !strings.HasPrefix(got, "STATUS-LEFT") {
		t.Fatalf("rex status bar lost: %q", got)
	}
	// Col 131 had the first half of wide char '界'; it must not split across col 131.
	if c := rexTerm.CellAt(131, 5); c.Content == "界" {
		t.Fatalf("wide char split across right boundary of 132-col projection: %+v", c)
	}
	if got := termLine(shortTerm, 47); !strings.HasPrefix(got, "prompt> 界edit!") {
		t.Fatalf("short 132x50 editor lost: %q", got)
	}
	if got := termLine(shortTerm, 49); !strings.HasPrefix(got, "STATUS-LEFT") {
		t.Fatalf("short 132x50 status bar lost: %q", got)
	}
}

func TestFitTerminalInputFocusFraming(t *testing.T) {
	// Focus events split across reads emit complete CSI I/O without breaking
	// a pending Ctrl-S prefix; adjacent focus events in one read stay batched
	// in a single write so server-side coalescing still sees the full pair.
	seq := "\x13\x1b[O\x1b[Ia"
	for split := range len(seq) + 1 {
		in := terminalInput{localScroll: true, rows: 24}
		var writes []string
		var action string
		for _, chunk := range []string{seq[:split], seq[split:]} {
			a, err := in.feed([]byte(chunk), func(req request) error {
				if req.Op != "write" {
					t.Fatalf("unexpected op %+v", req)
				}
				writes = append(writes, string(req.Data))
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			action += a
		}
		if action != "pick" {
			t.Fatalf("split %d: action=%q writes=%v", split, action, writes)
		}
		joined := strings.Join(writes, "")
		if joined != "\x1b[O\x1b[I" {
			t.Fatalf("split %d: writes=%v", split, writes)
		}
		if (split == 0 || split == 1 || split == len(seq)) && len(writes) != 1 {
			t.Fatalf("split %d: adjacent focus pair in one read was split across %d writes: %v", split, len(writes), writes)
		}
	}

	// Single physical read with \x1b[I\x1b[O piped through terminalInput -> display.input
	// must emit one coalesced write and NEVER steal PTY ownership from the primary.
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	d := newDisplay(80, 24)
	defer d.vt.Close()
	primary, err := d.join(nil, 1, request{Viewport: true, Cols: 132, Rows: 78}, master)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, primary)
	passive, err := d.join(nil, 2, request{Viewport: true, Cols: 225, Rows: 63}, master)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, passive)

	in := terminalInput{localScroll: true, rows: 63}
	var batched []string
	if _, err := in.feed([]byte("\x1b[I\x1b[O"), func(req request) error {
		batched = append(batched, string(req.Data))
		meaningful := passive.intent.feed(req.Data)
		out, err := d.input(passive, master, req, meaningful)
		if err != nil || len(out) != 0 {
			t.Fatalf("coalesced blink: out=%q err=%v", out, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(batched) != 1 || batched[0] != "\x1b[I\x1b[O" {
		t.Fatalf("expected single coalesced focus write, got %q", batched)
	}
	if d.viewers[0] != primary || d.vt.Width() != 132 || d.vt.Height() != 78 {
		t.Fatalf("single-read focus blink stole PTY: owner=%v grid=%dx%d", d.viewers[0] == primary, d.vt.Width(), d.vt.Height())
	}

	// Reverse pair \x1b[O\x1b[I in one physical read marks passive focused cleanly
	// without stealing PTY ownership or resizing the PTY.
	batched = nil
	if _, err := in.feed([]byte("\x1b[O\x1b[I"), func(req request) error {
		batched = append(batched, string(req.Data))
		meaningful := passive.intent.feed(req.Data)
		out, err := d.input(passive, master, req, meaningful)
		if err != nil || len(out) != 0 {
			t.Fatalf("coalesced focus-in: out=%q err=%v", out, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(batched) != 1 || batched[0] != "\x1b[O\x1b[I" {
		t.Fatalf("expected single coalesced focus-in write, got %q", batched)
	}
	if !passive.focused || d.viewers[0] != primary || d.vt.Width() != 132 || d.vt.Height() != 78 {
		t.Fatalf("single-read \\x1b[O\\x1b[I state wrong: focused=%v primary=%v grid=%dx%d", passive.focused, d.viewers[0] == primary, d.vt.Width(), d.vt.Height())
	}

	// Ordering across mixed plain text + adjacent focus pair + plain text.
	var mixed []string
	if _, err := in.feed([]byte("a\x1b[I\x1b[Ob"), func(req request) error {
		mixed = append(mixed, string(req.Data))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(mixed, "|") != "a|\x1b[I\x1b[O|b" {
		t.Fatalf("mixed ordering broken: %q", mixed)
	}

	var got bytes.Buffer
	if _, err := in.feed([]byte("\x1b[200~\x1b[I\x1b[O\x1b[201~"), func(req request) error {
		got.Write(req.Data)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got.String() != "\x1b[200~\x1b[I\x1b[O\x1b[201~" {
		t.Fatalf("paste corrupted: %q", got.String())
	}
}

func TestFitSplitBracketedPasteEndAndSubsequentFocus(t *testing.T) {
	// Regression: partial paste end (e.g. "\x1b[20") followed by plain no-ESC
	// chunk ("1~") must NOT take the no-ESC fast path and reset pasteEnd=0
	// leaving v.inPaste stuck true forever.
	const pasted = "\x1b[200~hello\x1b[I\x1b[O\x1b[20x\x1b[201~"

	runCase := func(t *testing.T, chunks []string) {
		t.Helper()
		master, slave, err := pty.Open()
		if err != nil {
			t.Fatal(err)
		}
		defer master.Close()
		defer slave.Close()
		d := newDisplay(80, 24)
		defer d.vt.Close()
		a, err := d.join(nil, 1, request{Viewport: true, Cols: 132, Rows: 78}, master)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, a)
		b, err := d.join(nil, 2, request{Viewport: true, Cols: 225, Rows: 63}, master)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, b)

		var delivered bytes.Buffer
		for _, ch := range chunks {
			meaningful := a.intent.feed([]byte(ch))
			out, err := d.input(a, master, request{Op: "write", Data: []byte(ch)}, meaningful)
			if err != nil {
				t.Fatalf("chunk %q: %v", ch, err)
			}
			delivered.Write(out)
		}
		if delivered.String() != pasted {
			t.Fatalf("pasted bytes altered: got %q want %q", delivered.String(), pasted)
		}
		if a.inPaste || a.pasteEnd != 0 || a.intent.inPaste {
			t.Fatalf("paste state stuck after split end: inPaste=%v pasteEnd=%d intentInPaste=%v", a.inPaste, a.pasteEnd, a.intent.inPaste)
		}

		// Subsequent focus-out on a and focus-in on b -> back to a must NOT leak
		// into the harness (app did not request ?1004h), must track focus state,
		// and must NOT steal PTY size from a.
		if out, err := d.input(a, master, request{Op: "write", Data: []byte("\x1b[O")}, a.intent.feed([]byte("\x1b[O"))); err != nil || len(out) != 0 {
			t.Fatalf("post-paste focus-out leaked: out=%q err=%v", out, err)
		}
		if out, err := d.input(b, master, request{Op: "write", Data: []byte("\x1b[I")}, b.intent.feed([]byte("\x1b[I"))); err != nil || len(out) != 0 {
			t.Fatalf("post-paste b focus-in leaked: out=%q err=%v", out, err)
		}
		if a.focused || !b.focused || d.viewers[0] != a || d.vt.Width() != 132 || d.vt.Height() != 78 {
			t.Fatalf("post-paste b focus-in state wrong: aFocused=%v bFocused=%v owner=%v grid=%dx%d", a.focused, b.focused, d.viewers[0] == a, d.vt.Width(), d.vt.Height())
		}
		if out, err := d.input(a, master, request{Op: "write", Data: []byte("\x1b[I")}, a.intent.feed([]byte("\x1b[I"))); err != nil || len(out) != 0 {
			t.Fatalf("post-paste a focus-in leaked: out=%q err=%v", out, err)
		}
		if !a.focused || d.viewers[0] != a || d.vt.Width() != 132 || d.vt.Height() != 78 {
			t.Fatalf("post-paste a focus-in state wrong: aFocused=%v owner=%v grid=%dx%d", a.focused, d.viewers[0] == a, d.vt.Width(), d.vt.Height())
		}
	}

	// Explicit split right after \x1b[20 followed by plain "1~" (plus false \x1b[20 + "x").
	t.Run("exact-ESC[20-then-1~", func(t *testing.T) {
		runCase(t, []string{"\x1b[200~hello\x1b[I\x1b[O\x1b[20", "x\x1b[20", "1~"})
	})
	t.Run("byte-by-byte-body-and-end", func(t *testing.T) {
		body := pasted[len(ansi.BracketedPasteStart):]
		parts := make([]string, 0, 1+len(body))
		parts = append(parts, ansi.BracketedPasteStart)
		for i := range body {
			parts = append(parts, body[i:i+1])
		}
		runCase(t, parts)
	})
	t.Run("every-two-way-split-from-csi", func(t *testing.T) {
		for i := 2; i < len(pasted); i++ {
			runCase(t, []string{pasted[:i], pasted[i:]})
		}
	})
	// End-to-end through terminalInput.feed at EVERY byte split (including after ESC),
	// verifying paste containing \x1b[I\x1b[O followed by genuine \x1b[I after paste.
	t.Run("terminalInput-every-split-paste-then-focus", func(t *testing.T) {
		full := pasted + "\x1b[I"
		for split := range len(full) + 1 {
			master, slave, err := pty.Open()
			if err != nil {
				t.Fatal(err)
			}
			d := newDisplay(80, 24)
			a, err := d.join(nil, 1, request{Viewport: true, Cols: 132, Rows: 78}, master)
			if err != nil {
				t.Fatal(err)
			}
			nextPaint(t, a)
			b, err := d.join(nil, 2, request{Viewport: true, Cols: 225, Rows: 63}, master)
			if err != nil {
				t.Fatal(err)
			}
			nextPaint(t, b)

			in := terminalInput{localScroll: true, rows: 63}
			var delivered bytes.Buffer
			for _, chunk := range []string{full[:split], full[split:]} {
				if _, err := in.feed([]byte(chunk), func(req request) error {
					out, err := d.input(b, master, req, b.intent.feed(req.Data))
					if err != nil {
						return err
					}
					delivered.Write(out)
					return nil
				}); err != nil {
					t.Fatalf("split %d: %v", split, err)
				}
			}
			if delivered.String() != pasted {
				t.Fatalf("split %d: got %q want %q", split, delivered.String(), pasted)
			}
			if b.inPaste || b.pasteEnd != 0 || !b.focused || d.viewers[0] != b || d.vt.Width() != 225 || d.vt.Height() != 63 {
				t.Fatalf("split %d: post-paste focus failed: inPaste=%v pasteEnd=%d focused=%v owner=%v grid=%dx%d",
					split, b.inPaste, b.pasteEnd, b.focused, d.viewers[0] == b, d.vt.Width(), d.vt.Height())
			}
			d.vt.Close()
			master.Close()
			slave.Close()
		}
	})
	// Paste end + immediate focus-in in the same no-prefix chunk ("1~\x1b[I").
	t.Run("paste-end-and-focus-same-write", func(t *testing.T) {
		master, slave, err := pty.Open()
		if err != nil {
			t.Fatal(err)
		}
		defer master.Close()
		defer slave.Close()
		d := newDisplay(80, 24)
		defer d.vt.Close()
		a, err := d.join(nil, 1, request{Viewport: true, Cols: 132, Rows: 78}, master)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, a)
		b, err := d.join(nil, 2, request{Viewport: true, Cols: 225, Rows: 63}, master)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, b)

		// Put b in partial paste end "\x1b[20" after pasting focus-like bytes,
		// then finish with "1~\x1b[O" followed by focus-in on a and b.
		c1 := "\x1b[200~\x1b[I\x1b[20"
		out1, err := d.input(b, master, request{Op: "write", Data: []byte(c1)}, b.intent.feed([]byte(c1)))
		if err != nil || string(out1) != c1 || !b.inPaste || b.pasteEnd != 4 {
			t.Fatalf("chunk1: out=%q inPaste=%v pasteEnd=%d err=%v", out1, b.inPaste, b.pasteEnd, err)
		}
		c2 := "1~\x1b[O"
		out2, err := d.input(b, master, request{Op: "write", Data: []byte(c2)}, b.intent.feed([]byte(c2)))
		if err != nil || string(out2) != "1~" || b.inPaste || b.pasteEnd != 0 || b.focused {
			t.Fatalf("chunk2: out=%q inPaste=%v pasteEnd=%d focused=%v err=%v", out2, b.inPaste, b.pasteEnd, b.focused, err)
		}
	})
}

// A trapped SIGWINCH interrupts dash's read builtin and ends a while-read
// loop. Keep resize delivery independent of input, including partial lines.
func runResizeHarness(ready string, resize func(cols, rows int), command func(string, int, int)) int {
	old, err := term.MakeRaw(0)
	if err != nil {
		return 1
	}
	defer term.Restore(0, old)
	winch := make(chan os.Signal, 1)
	signal.Notify(winch, syscall.SIGWINCH)
	defer signal.Stop(winch)
	fmt.Print(ready)

	lines := make(chan string)
	go func() {
		defer close(lines)
		var line strings.Builder
		var buf [4096]byte
		for {
			n, err := os.Stdin.Read(buf[:])
			for _, b := range buf[:n] {
				if b == '\r' || b == '\n' {
					lines <- line.String()
					line.Reset()
				} else {
					line.WriteByte(b)
				}
			}
			if err != nil {
				return
			}
		}
	}()
	for {
		select {
		case <-winch:
			cols, rows, err := term.GetSize(0)
			if err != nil {
				return 1
			}
			resize(cols, rows)
		case line, ok := <-lines:
			if !ok || line == "quit" {
				return 0
			}
			if command != nil {
				cols, rows, err := term.GetSize(0)
				if err != nil {
					return 1
				}
				command(line, cols, rows)
			}
		}
	}
}

func runFitFocusHarness() int {
	return runResizeHarness("\x1b[?2004hREADY", func(cols, rows int) {
		fmt.Printf("\r\nSIZE:%d %d\r\n", rows, cols)
	}, func(line string, _, _ int) {
		fmt.Printf("\r\nLEAK:<%s>\r\n", line)
	})
}

func TestFitFocusHandoffDoesNotCountAsTypingOrVisit(t *testing.T) {
	spec := isolate(t)
	spec.Cols, spec.Rows = 225, 63
	spec.Argv = []string{os.Args[0], "fit-focus-harness"}
	inst := start(t, spec)

	startSized := func(cols, rows uint16, env ...string) (*exec.Cmd, *os.File) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), os.Args[0], "viewer", inst.ID, inst.RunID)
		cmd.Env = fixtureTerminalEnv(append([]string{"TERM=xterm-256color"}, env...)...)
		f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: cols, Rows: rows})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = f.Close()
			if cmd.ProcessState == nil && cmd.Process != nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		})
		return cmd, f
	}

	ternCmd, ternTTY := startSized(225, 63, "TERM_PROGRAM=tern")
	until(t, ternTTY, "READY")

	rexCmd, rexTTY := startSized(132, 78, "TERM_PROGRAM=rex")
	until(t, rexTTY, "READY")

	beforeReg := registryFor(t, inst)
	beforeReady, err := Readiness(t.Context(), inst.ID, inst.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if beforeReg.LastInteraction != nil || beforeReady.InputSeq != 0 || beforeReady.UnsubmittedDraft || !beforeReady.LastInputAt.IsZero() {
		t.Fatalf("unexpected initial interaction/ready: reg=%+v ready=%+v", beforeReg, beforeReady)
	}

	checkNoInputOrVisit := func(stage string) {
		t.Helper()
		ready, err := Readiness(t.Context(), inst.ID, inst.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if ready.InputSeq != 0 || ready.UnsubmittedDraft || !ready.LastInputAt.IsZero() {
			t.Fatalf("%s: focus/resize affected readiness: %+v", stage, ready)
		}
		reg := registryFor(t, inst)
		if reg.LastVisit == nil || *reg.LastVisit != *beforeReg.LastVisit {
			t.Fatalf("%s: focus/resize recorded a new visit: before=%+v after=%+v", stage, beforeReg.LastVisit, reg.LastVisit)
		}
		if reg.LastInteraction != nil {
			t.Fatalf("%s: focus/resize counted as interaction: %+v", stage, reg.LastInteraction)
		}
	}

	// Deterministic FIFO barrier: toggle local wheel capture twice so the
	// supervisor is guaranteed to have processed prior focus writes before
	// sending an out-of-band SIGWINCH via pty.Setsize.
	syncViewer := func(f *os.File) {
		t.Helper()
		_, _ = f.WriteString("\x13w")
		until(t, f, wheelMode)
		_, _ = f.WriteString("\x13w")
		until(t, f, "\x1b[?1000l")
	}

	// Genuine focus-in on Rex (132x78) must NOT leak \x1b[I], must NOT resize
	// the PTY, and must NOT record typing/visit/draft.
	_, _ = ternTTY.WriteString("\x1b[O")
	syncViewer(ternTTY)
	_, _ = rexTTY.WriteString("\x1b[I")
	syncViewer(rexTTY)
	// Focused native resize on Rex (132x78 -> 130x76) DOES resize PTY cleanly
	// via SIGWINCH without leaking \x1b[I] or recording typing/visit/draft.
	if err := pty.Setsize(rexTTY, &pty.Winsize{Cols: 130, Rows: 76}); err != nil {
		t.Fatal(err)
	}
	if out := until(t, rexTTY, "SIZE:76 130"); strings.Contains(out, "LEAK:") || strings.Contains(out, "SIZE:78 132") {
		t.Fatalf("focus-in leaked bytes or resized before native resize: %q", out)
	}
	checkNoInputOrVisit("rex-focused-resize")

	// Focus back to Tern (225x63) without typing/resizing: PTY stays 76x130,
	// then native resize on focused Tern promotes cleanly without counting as typing/visit.
	_, _ = rexTTY.WriteString("\x1b[O")
	syncViewer(rexTTY)
	_, _ = ternTTY.WriteString("\x1b[I")
	syncViewer(ternTTY)
	if err := pty.Setsize(ternTTY, &pty.Winsize{Cols: 224, Rows: 62}); err != nil {
		t.Fatal(err)
	}
	if out := until(t, ternTTY, "SIZE:62 224"); strings.Contains(out, "LEAK:") || strings.Contains(out, "SIZE:63 225") {
		t.Fatalf("tern focus-in leaked bytes or resized before native resize: %q", out)
	}
	checkNoInputOrVisit("tern-focused-resize")

	// Disconnect Tern: Rex (130x76) is promoted automatically without counting as typing/visit.
	_, _ = ternTTY.Write([]byte{0x1d})
	drainViewer(t, ternCmd, ternTTY, true)
	until(t, rexTTY, "SIZE:76 130")
	checkNoInputOrVisit("disconnect-promote")

	_, _ = rexTTY.Write([]byte{0x1d})
	drainViewer(t, rexCmd, rexTTY, true)
}

func runFitHarness() int {
	fd := int(os.Stdin.Fd())
	old, err := term.MakeRaw(fd)
	if err != nil {
		return 1
	}
	defer term.Restore(fd, old)

	draw := func() {
		c, r, err := term.GetSize(fd)
		if err != nil || c <= 0 || r <= 0 {
			return
		}
		frame := fmt.Sprintf(
			"\x1b[?2026h\x1b[?25l\x1b[2J\x1b[H\x1b[1;1HLEFT-TOP %dx%d\x1b[%d;1Hprompt> NATIVE-%dx%d\x1b[%d;1HSTATUS-LEFT %dx%d\x1b[%d;15H\x1b[?25h\x1b[?2026l",
			c, r, r-1, c, r, r, c, r, r-1,
		)
		_, _ = os.Stdout.WriteString(frame)
	}
	winch := make(chan os.Signal, 4)
	signal.Notify(winch, syscall.SIGWINCH)
	defer signal.Stop(winch)
	draw()

	cmds := make(chan []byte, 8)
	go func() {
		defer close(cmds)
		var buf [4096]byte
		for {
			n, err := os.Stdin.Read(buf[:])
			if n > 0 {
				cmds <- bytes.Clone(buf[:n])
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
			draw()
		case chunk, ok := <-cmds:
			if !ok {
				return 0
			}
			pending = append(pending, chunk...)
			for {
				idx := bytes.IndexByte(pending, '\n')
				if idx < 0 {
					break
				}
				cmd := strings.TrimSuffix(string(pending[:idx]), "\r")
				pending = pending[idx+1:]
				switch cmd {
				case "draw":
					draw()
				case "sweep":
					_, _ = os.Stdout.WriteString("\x1b[2;145HVISIBLE-RIGHT\x1b[1;1HLEFT-SWEEP")
				case "quit":
					return 0
				default:
					_, _ = fmt.Fprintf(os.Stdout, "\x1b[3;1HLEAK:%s", cmd)
				}
			}
		}
	}
}

func TestFitIsolatedTmuxFocusSplitResizeAndDisconnect(t *testing.T) {
	tmuxPath, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}
	sockDir, err := os.MkdirTemp("/tmp", "ax-tm-fit-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "s")
	t.Cleanup(func() {
		_ = exec.Command(tmuxPath, "-S", sock, "kill-server").Run()
	})

	spec := isolate(t)
	spec.Cols, spec.Rows = 225, 63
	spec.Argv = []string{os.Args[0], "fit-harness"}
	inst := start(t, spec)
	t.Cleanup(func() { _ = Stop(context.Background(), inst.ID, inst.RunID) })

	// Tern-sized physical viewer (225x63) attaches first.
	ternCmd := exec.CommandContext(t.Context(), os.Args[0], "viewer", inst.ID, inst.RunID)
	ternCmd.Env = append(os.Environ(), "TERM=xterm-256color", "TERM_PROGRAM=tern", "OSC7577_TOKEN=")
	ternTTY, err := pty.StartWithSize(ternCmd, &pty.Winsize{Cols: 225, Rows: 63})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = ternTTY.Close()
		if ternCmd.Process != nil {
			_ = ternCmd.Process.Kill()
			_ = ternCmd.Wait()
		}
	})
	until(t, ternTTY, "NATIVE-225x63")
	go io.Copy(io.Discard, ternTTY)

	cleanEnv := make([]string, 0, len(os.Environ())+4)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "TMUX=") || strings.HasPrefix(kv, "TMUX_PANE=") {
			continue
		}
		cleanEnv = append(cleanEnv, kv)
	}
	cleanEnv = append(cleanEnv, "AX_TEST_HELPER=1", "TERM=xterm-256color", "LANG=en_US.UTF-8", "LC_ALL=en_US.UTF-8")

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

	// Start isolated tmux (269x79 -> 269x78 pane with 1-row status) with focus-events on.
	// Start on window 0 (unrelated shell) and launch the viewer in a background
	// window 1 (-d) so we verify hidden-tab join does NOT steal from 225x63 Tern.
	tmuxOut("-f", "/dev/null", "new-session", "-d", "-x", "269", "-y", "78", "-s", "fit", "/bin/sh", "-c", "sleep 30")
	tmuxOut("set-option", "-g", "focus-events", "on")

	attach := exec.CommandContext(t.Context(), tmuxPath, "-S", sock, "attach-session", "-t", "fit")
	attach.Env = cleanEnv
	clientTTY, err := pty.StartWithSize(attach, &pty.Winsize{Cols: 269, Rows: 79})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = clientTTY.Close()
		_ = attach.Process.Kill()
		_ = attach.Wait()
	})
	go io.Copy(io.Discard, clientTTY)

	eventually(t, func() bool {
		return strings.TrimSpace(tmuxOut("list-clients")) != ""
	})
	tmuxOut("new-window", "-d", "-t", "fit:", os.Args[0], "viewer", inst.ID, inst.RunID)

	// 1. Background tmux tab joins as 269x78 passive; must NOT steal from 225x63 Tern.
	eventually(t, func() bool {
		return strings.Contains(tmuxOut("capture-pane", "-p", "-t", "fit:1.0"), "NATIVE-225x63")
	})

	// 2. Selecting window 1 sends genuine focus-in (\x1b[I) -> must NOT resize
	// PTY or leak bytes; typing in window 1 promotes cleanly to 269x78!
	tmuxOut("select-window", "-t", "fit:1")
	time.Sleep(100 * time.Millisecond)
	if cap := tmuxOut("capture-pane", "-p", "-t", "fit:1.0"); strings.Contains(cap, "LEAK:") || !strings.Contains(cap, "NATIVE-225x63") {
		t.Fatalf("window select resized PTY or leaked bytes: %q", cap)
	}
	_, _ = clientTTY.WriteString("draw\n")
	eventually(t, func() bool {
		cap := tmuxOut("capture-pane", "-p", "-t", "fit:1.0")
		return strings.Contains(cap, "NATIVE-269x78") && strings.Contains(cap, "STATUS-LEFT 269x78")
	})
	if cap := tmuxOut("capture-pane", "-p", "-t", "fit:1.0"); strings.Contains(cap, "LEAK:") {
		t.Fatalf("typing handoff leaked stray bytes to harness: %q", cap)
	}

	// 3. Split tmux horizontally: left pane shrinks to ~134x78 AND receives
	// focus-out (\x1b[O) as right pane takes focus. Left pane must keep ownership
	// and drive native PTY size (background 225x63 Tern must NOT steal!).
	tmuxOut("split-window", "-h", "-t", "fit:1.0", "/bin/sh", "-c", "sleep 30")
	splitSize := strings.TrimSpace(tmuxOut("display-message", "-p", "-t", "fit:1.0", "#{pane_width}x#{pane_height}"))
	wStr, hStr, ok := strings.Cut(splitSize, "x")
	if !ok {
		t.Fatalf("unexpected tmux pane size %q", splitSize)
	}
	w, _ := strconv.Atoi(wStr)
	h, _ := strconv.Atoi(hStr)
	if w >= 200 || h != 78 {
		t.Fatalf("expected split left pane <200 cols and 78 rows, got %dx%d", w, h)
	}
	wantNative := fmt.Sprintf("NATIVE-%dx%d", w, h)
	eventually(t, func() bool {
		cap := tmuxOut("capture-pane", "-p", "-t", "fit:1.0")
		return strings.Contains(cap, wantNative) && strings.Contains(cap, fmt.Sprintf("STATUS-LEFT %dx%d", w, h))
	})
	cap := tmuxOut("capture-pane", "-p", "-t", "fit:1.0")
	lines := strings.Split(strings.TrimSuffix(cap, "\n"), "\n")
	if len(lines) != 78 || !strings.HasPrefix(lines[0], fmt.Sprintf("LEFT-TOP %dx%d", w, h)) ||
		!strings.HasPrefix(lines[77], fmt.Sprintf("STATUS-LEFT %dx%d", w, h)) {
		t.Fatalf("split pane did not fill all 78 rows left-anchored: rows=%d top=%q bot=%q", len(lines), lines[0], lines[len(lines)-1])
	}

	// 4. Focus-in on Tern (225x63) keeps split tmux size stable; typing on Tern
	// switches PTY to 225x63 and visible cursor sweep past col 144 must keep
	// passive tmux left pane left-anchored!
	_, _ = ternTTY.WriteString("\x1b[I")
	time.Sleep(100 * time.Millisecond)
	if cap := tmuxOut("capture-pane", "-p", "-t", "fit:1.0"); !strings.Contains(cap, wantNative) {
		t.Fatalf("tern focus-in stole split tmux PTY: %q", cap)
	}
	_, _ = ternTTY.WriteString("draw\n")
	eventually(t, func() bool {
		return strings.Contains(tmuxOut("capture-pane", "-p", "-t", "fit:1.0"), "NATIVE-225x63")
	})
	if err := Send(t.Context(), inst.ID, inst.RunID, "sweep\n", false, false); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(3 * time.Second); !strings.Contains(tmuxOut("capture-pane", "-p", "-t", "fit:1.0"), "LEFT-SWEEP"); {
		if time.Now().After(deadline) {
			cap := tmuxOut("capture-pane", "-p", "-t", "fit:1.0")
			t.Fatalf("timeout waiting for LEFT-SWEEP: row0=%q cap=%q", strings.Split(cap, "\n")[0], strings.TrimSpace(cap))
		}
		time.Sleep(10 * time.Millisecond)
	}
	cap = tmuxOut("capture-pane", "-p", "-t", "fit:1.0")
	lines = strings.Split(strings.TrimSuffix(cap, "\n"), "\n")
	if !strings.HasPrefix(lines[0], "LEFT-SWEEP") || !strings.HasPrefix(lines[61], "prompt> NATIVE-225x63") {
		t.Fatalf("passive tmux pane clipped left margin on visible cursor sweep: row0=%q row61=%q", lines[0], lines[61])
	}

	// 5. Return focus to left tmux pane via native select-pane -L: focus alone
	// keeps Tern's 225x63 stable; typing in left tmux pane refits back to split size!
	tmuxOut("select-pane", "-L", "-t", "fit:1")
	time.Sleep(100 * time.Millisecond)
	if cap := tmuxOut("capture-pane", "-p", "-t", "fit:1.0"); !strings.Contains(cap, "NATIVE-225x63") {
		t.Fatalf("select-pane -L unexpectedly resized PTY on focus: %q", cap)
	}
	_, _ = clientTTY.WriteString("draw\n")
	eventually(t, func() bool {
		return strings.Contains(tmuxOut("capture-pane", "-p", "-t", "fit:1.0"), wantNative)
	})

	// Also verify OS window blur + focus-in round trip stays stable without resizing,
	// while disconnecting active Tern after typing hands off cleanly to focused tmux.
	_, _ = clientTTY.WriteString("\x1b[O")
	_, _ = ternTTY.WriteString("\x1b[I")
	time.Sleep(100 * time.Millisecond)
	if cap := tmuxOut("capture-pane", "-p", "-t", "fit:1.0"); !strings.Contains(cap, wantNative) {
		t.Fatalf("OS blur/focus round trip resized PTY: %q", cap)
	}
	_, _ = ternTTY.WriteString("draw\n")
	eventually(t, func() bool {
		return strings.Contains(tmuxOut("capture-pane", "-p", "-t", "fit:1.0"), "NATIVE-225x63")
	})
	_, _ = clientTTY.WriteString("\x1b[I")
	time.Sleep(100 * time.Millisecond)
	if cap := tmuxOut("capture-pane", "-p", "-t", "fit:1.0"); !strings.Contains(cap, "NATIVE-225x63") {
		t.Fatalf("OS focus-in resized PTY: %q", cap)
	}
	_, _ = clientTTY.WriteString("draw\n")
	eventually(t, func() bool {
		return strings.Contains(tmuxOut("capture-pane", "-p", "-t", "fit:1.0"), wantNative)
	})

	// 6. Verify AX stays sole harness owner, then disconnect cleanly.
	info, ok := Lookup(inst.ID)
	if !ok || info.PID != inst.PID || len(info.Clients) != 2 {
		t.Fatalf("unexpected owner/clients: ok=%v info=%+v", ok, info)
	}
	_, _ = ternTTY.Write([]byte{0x1d})
	eventually(t, func() bool {
		now, ok := Lookup(inst.ID)
		return ok && len(now.Clients) == 1
	})
	_ = Send(t.Context(), inst.ID, inst.RunID, "quit\n", false, false)
	eventually(t, func() bool {
		return len(List()) == 0
	})
}
