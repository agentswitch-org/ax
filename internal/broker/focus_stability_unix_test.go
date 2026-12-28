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
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"charm.land/cvt"
	"github.com/charmbracelet/x/ansi"
	"github.com/creack/pty"
	"golang.org/x/term"
)

func TestFocusStabilityUnequalAndEqualRapidSwitches(t *testing.T) {
	t.Run("unequal clients rapid focus and click switches never resize or repaint", func(t *testing.T) {
		for _, tc := range []struct {
			name             string
			ownerCols, rows  uint16
			otherCols, oRows uint16
		}{
			{name: "wide-owner-112x52-vs-narrow-95x44", ownerCols: 112, rows: 52, otherCols: 95, oRows: 44},
			{name: "narrow-owner-95x44-vs-wide-112x52", ownerCols: 95, rows: 44, otherCols: 112, oRows: 52},
		} {
			t.Run(tc.name, func(t *testing.T) {
				master, slave, err := pty.Open()
				if err != nil {
					t.Fatal(err)
				}
				defer master.Close()
				defer slave.Close()
				if err := pty.Setsize(master, &pty.Winsize{Cols: tc.ownerCols, Rows: tc.rows}); err != nil {
					t.Fatal(err)
				}

				d := newDisplay(tc.ownerCols, tc.rows)
				defer d.vt.Close()
				owner, err := d.join(nil, 1, request{Viewport: true, Cols: tc.ownerCols, Rows: tc.rows}, master)
				if err != nil {
					t.Fatal(err)
				}
				nextPaint(t, owner)
				other, err := d.join(nil, 2, request{Viewport: true, Cols: tc.otherCols, Rows: tc.oRows}, master)
				if err != nil {
					t.Fatal(err)
				}
				nextPaint(t, other)

				// Populate a positioned TUI frame with header, OSC 8 link, and bottom status bar.
				var frame bytes.Buffer
				frame.WriteString(ansi.SetModeSynchronizedOutput + "\x1b[?25l\x1b[H")
				fmt.Fprintf(&frame, "\x1b[1;1H\x1b[KHDR %dx%d \x1b]8;id=f1;https://example.test/doc\x1b\\docs\x1b]8;;\x1b\\", tc.ownerCols, tc.rows)
				fmt.Fprintf(&frame, "\x1b[%d;1H\x1b[KSTATUS %dx%d -- 34%%", tc.rows-1, tc.ownerCols, tc.rows)
				fmt.Fprintf(&frame, "\x1b[%d;1H\x1b[Kprompt> stable\x1b[%d;15H\x1b[?25h%s", tc.rows, tc.rows, ansi.ResetModeSynchronizedOutput)
				d.output(frame.Bytes())
				nextPaint(t, owner)
				nextPaint(t, other)

				for round := range 20 {
					// Alternate blur/focus, passive clicks, focus blinks, and bare modifiers.
					if parts, err := d.inputParts(owner, master, request{Op: "write", Data: []byte("\x1b[O")}, owner.intent.feed); err != nil || len(parts) != 0 {
						t.Fatalf("round %d owner blur: parts=%+v err=%v", round, parts, err)
					}
					if parts, err := d.inputParts(other, master, request{Op: "write", Data: []byte("\x1b[I")}, other.intent.feed); err != nil || len(parts) != 0 {
						t.Fatalf("round %d other focus-in: parts=%+v err=%v", round, parts, err)
					}
					for _, ev := range [][]byte{[]byte("\x1b[<0;12;5M"), []byte("\x1b[<32;14;5M"), []byte("\x1b[<0;14;5m")} {
						if parts, err := d.inputParts(other, master, request{Op: "mouse", Data: ev}, other.intent.feed); err != nil || len(parts) != 0 {
							t.Fatalf("round %d passive mouse %q: parts=%+v err=%v", round, ev, parts, err)
						}
					}
					// Bare Kitty modifier + key-release (:3) on passive viewer must stay inert.
					if parts, err := d.inputParts(other, master, request{Op: "write", Data: []byte("\x1b[57441u\x1b[97;1:3u\x1b[I\x1b[O")}, other.intent.feed); err != nil || len(parts) != 0 {
						t.Fatalf("round %d passive modifier/blink: parts=%+v err=%v", round, parts, err)
					}
					if parts, err := d.inputParts(other, master, request{Op: "write", Data: []byte("\x1b[O")}, other.intent.feed); err != nil || len(parts) != 0 {
						t.Fatalf("round %d other blur: parts=%+v err=%v", round, parts, err)
					}
					if parts, err := d.inputParts(owner, master, request{Op: "write", Data: []byte("\x1b[I")}, owner.intent.feed); err != nil || len(parts) != 0 {
						t.Fatalf("round %d owner focus-in: parts=%+v err=%v", round, parts, err)
					}

					ws, err := pty.GetsizeFull(slave)
					if err != nil || ws.Cols != tc.ownerCols || ws.Rows != tc.rows {
						t.Fatalf("round %d: PTY resized on focus/click: got %+v want %dx%d (err=%v)", round, ws, tc.ownerCols, tc.rows, err)
					}
					if d.viewers[0] != owner || d.vt.Width() != int(tc.ownerCols) || d.vt.Height() != int(tc.rows) {
						t.Fatalf("round %d: ownership or grid changed on focus/click: owner=%v grid=%dx%d", round, d.viewers[0] == owner, d.vt.Width(), d.vt.Height())
					}
					if owner.out.count != 0 || other.out.count != 0 {
						t.Fatalf("round %d: focus/click emitted unexpected repaints: owner=%d other=%d", round, owner.out.count, other.out.count)
					}
				}
			})
		}
	})

	t.Run("equal clients rapid focus switches emit zero repaints, mode resets, or graphics redraws", func(t *testing.T) {
		master, slave, err := pty.Open()
		if err != nil {
			t.Fatal(err)
		}
		defer master.Close()
		defer slave.Close()
		if err := pty.Setsize(master, &pty.Winsize{Cols: 100, Rows: 40}); err != nil {
			t.Fatal(err)
		}

		d := newDisplay(100, 40)
		defer d.vt.Close()
		v1, err := d.join(nil, 1, request{Viewport: true, Cols: 100, Rows: 40}, master)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, v1)
		v2, err := d.join(nil, 2, request{Viewport: true, Cols: 100, Rows: 40}, master)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, v2)
		v3, err := d.join(nil, 3, request{Viewport: true, Cols: 100, Rows: 40}, master)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, v3)

		// Arm Kitty keyboard stack, ?2048h, ?5522h, mouse tracking, and active Kitty graphics.
		d.output([]byte("\x1b[>5u\x1b[?2048h\x1b[?5522h\x1b[?1002h\x1b[?1006h\x1b_Ga=T,f=100,i=1;QUFB\x1b\\hello"))
		nextPaint(t, v1)
		for _, v := range []*viewer{v2, v3} {
			for v.out.count > 0 {
				nextPaint(t, v)
			}
		}

		for round := range 20 {
			for _, pair := range [][2]*viewer{{v1, v2}, {v2, v3}, {v3, v1}} {
				if parts, err := d.inputParts(pair[0], master, request{Op: "write", Data: []byte("\x1b[O")}, pair[0].intent.feed); err != nil || len(parts) != 0 {
					t.Fatalf("round %d blur: parts=%+v err=%v", round, parts, err)
				}
				if parts, err := d.inputParts(pair[1], master, request{Op: "write", Data: []byte("\x1b[I")}, pair[1].intent.feed); err != nil || len(parts) != 0 {
					t.Fatalf("round %d focus: parts=%+v err=%v", round, parts, err)
				}
				if pair[1] != v1 {
					if parts, err := d.inputParts(pair[1], master, request{Op: "mouse", Data: []byte("\x1b[<0;10;5M")}, pair[1].intent.feed); err != nil || len(parts) != 0 {
						t.Fatalf("round %d passive click leaked: parts=%+v err=%v", round, parts, err)
					}
					if parts, err := d.inputParts(pair[1], master, request{Op: "mouse", Data: []byte("\x1b[<0;10;5m")}, pair[1].intent.feed); err != nil || len(parts) != 0 {
						t.Fatalf("round %d passive release leaked: parts=%+v err=%v", round, parts, err)
					}
				}
			}
			if d.viewers[0] != v1 || d.caps.redrawNeeded {
				t.Fatalf("round %d: equal-size focus swapped owner or armed graphics SIGWINCH: owner=%v redraw=%v",
					round, d.viewers[0] == v1, d.caps.redrawNeeded)
			}
			if v1.out.count != 0 || v2.out.count != 0 || v3.out.count != 0 {
				t.Fatalf("round %d: equal-size focus emitted repaints: v1=%d v2=%d v3=%d", round, v1.out.count, v2.out.count, v3.out.count)
			}
		}

		// Typing on equal-sized v2 promotes v2, reconciles modes on v2 and demoted v1,
		// arms same-size graphics redraw, and emits ZERO redundant repaints to untouched v3.
		parts, err := d.inputParts(v2, master, request{Op: "write", Data: []byte("x")}, v2.intent.feed)
		if err != nil || len(parts) != 1 || string(parts[0].data) != "x" {
			t.Fatalf("equal-size typing promotion failed: parts=%+v err=%v", parts, err)
		}
		if d.viewers[0] != v2 || !d.caps.redrawNeeded {
			t.Fatalf("typing handoff did not promote v2 or arm graphics redraw: owner=%v redraw=%v", d.viewers[0] == v2, d.caps.redrawNeeded)
		}
		if f2 := string(nextPaint(t, v2)); !strings.Contains(f2, "\x1b[?2048h") || !strings.Contains(f2, "\x1b[?5522h") || !strings.Contains(f2, "\x1b[?1002h") {
			t.Fatalf("promoted v2 missing primary modes: %q", f2)
		}
		if f1 := string(nextPaint(t, v1)); !strings.Contains(f1, "\x1b[?2048l") || !strings.Contains(f1, "\x1b[?5522l") || !strings.Contains(f1, mouseReset) {
			t.Fatalf("demoted v1 missing passive mode cleanup: %q", f1)
		}
		if v3.out.count != 0 {
			t.Fatalf("untouched passive v3 received redundant repaint on same-size handoff: %q", nextPaint(t, v3))
		}
	})
}

func TestFocusVsResizeZoomTypingAttachDetachAndDeviceReplies(t *testing.T) {
	t.Run("focused resize promotes while unfocused and scrolled resizes stay passive", func(t *testing.T) {
		master, slave, err := pty.Open()
		if err != nil {
			t.Fatal(err)
		}
		defer master.Close()
		defer slave.Close()
		if err := pty.Setsize(master, &pty.Winsize{Cols: 120, Rows: 40}); err != nil {
			t.Fatal(err)
		}

		checkPTY := func(label string, cols, rows uint16) {
			t.Helper()
			ws, err := pty.GetsizeFull(slave)
			if err != nil || ws.Cols != cols || ws.Rows != rows {
				t.Fatalf("%s: PTY=%+v want %dx%d (err=%v)", label, ws, cols, rows, err)
			}
		}

		d := newDisplay(120, 40)
		defer d.vt.Close()
		a, _ := d.join(nil, 1, request{Viewport: true, Cols: 120, Rows: 40}, master)
		nextPaint(t, a)
		b, _ := d.join(nil, 2, request{Viewport: true, Cols: 90, Rows: 30}, master)
		nextPaint(t, b)
		c, _ := d.join(nil, 3, request{Viewport: true, Cols: 100, Rows: 35}, master)
		nextPaint(t, c)

		// Unfocused background resize on b must never steal from a.
		if err := d.resize(b, master, 80, 24); err != nil {
			t.Fatal(err)
		}
		checkPTY("unfocused-b-resize", 120, 40)
		if d.viewers[0] != a {
			t.Fatal("unfocused resize stole primary ownership")
		}
		nextPaint(t, b)

		// Focus b -> no resize; then native resize/zoom on focused b -> promotes b cleanly.
		_, _ = d.input(a, master, request{Op: "write", Data: []byte("\x1b[O")}, false)
		_, _ = d.input(b, master, request{Op: "write", Data: []byte("\x1b[I")}, false)
		checkPTY("focused-b-before-resize", 120, 40)
		if a.out.count != 0 || b.out.count != 0 || c.out.count != 0 {
			t.Fatalf("focus-in emitted unexpected repaints: a=%d b=%d c=%d", a.out.count, b.out.count, c.out.count)
		}
		if err := d.resize(b, master, 84, 26); err != nil {
			t.Fatal(err)
		}
		checkPTY("focused-b-native-resize", 84, 26)
		if d.viewers[0] != b {
			t.Fatal("focused native resize did not promote b")
		}
		for _, v := range []*viewer{a, b, c} {
			for v.out.count > 0 {
				nextPaint(t, v)
			}
		}

		// Disconnect of owner b prefers the most recently focused surviving viewer (c over a).
		_, _ = d.input(a, master, request{Op: "write", Data: []byte("\x1b[I")}, false)
		_, _ = d.input(c, master, request{Op: "write", Data: []byte("\x1b[I")}, false)
		d.leave(b, master)
		checkPTY("disconnect-most-recent-focused-c", 100, 35)
		if d.viewers[0] != c {
			t.Fatalf("disconnect did not prefer most recently focused viewer c: owner=%p", d.viewers[0])
		}

		// Web/legacy (!viewport) primary is never stolen by physical focus or focused resize.
		dw := newDisplay(100, 30)
		defer dw.vt.Close()
		web := attachGrid(t, dw, master, 100, 30)
		nextPaint(t, web)
		phys, _ := dw.join(nil, 4, request{Viewport: true, Cols: 120, Rows: 40}, master)
		nextPaint(t, phys)
		_, _ = dw.input(phys, master, request{Op: "write", Data: []byte("\x1b[I")}, false)
		if err := dw.resize(phys, master, 130, 42); err != nil {
			t.Fatal(err)
		}
		if dw.viewers[0] != web || dw.vt.Width() != 100 || dw.vt.Height() != 30 {
			t.Fatalf("focused physical resize stole Web/legacy primary: grid=%dx%d", dw.vt.Width(), dw.vt.Height())
		}
	})

	t.Run("no device reply leakage across focused passive clients or same-read promotion", func(t *testing.T) {
		master, slave, err := pty.Open()
		if err != nil {
			t.Fatal(err)
		}
		defer master.Close()
		defer slave.Close()
		if err := pty.Setsize(master, &pty.Winsize{Cols: 100, Rows: 30}); err != nil {
			t.Fatal(err)
		}

		d := newDisplay(100, 30)
		defer d.vt.Close()
		a, _ := d.join(nil, 1, request{Viewport: true, Cols: 100, Rows: 30}, master)
		nextPaint(t, a)
		b, _ := d.join(nil, 2, request{Viewport: true, Cols: 80, Rows: 24}, master)
		nextPaint(t, b)
		d.output([]byte("\x1b[?2048h\x1b[?5522h"))
		nextPaint(t, a)
		for b.out.count > 0 {
			nextPaint(t, b)
		}

		// Focus passive b, then fire every class of terminal device/capability reply.
		if parts, err := d.inputParts(b, master, request{Op: "write", Data: []byte("\x1b[I")}, b.intent.feed); err != nil || len(parts) != 0 {
			t.Fatalf("focus-in leaked: parts=%+v err=%v", parts, err)
		}
		replies := [][]byte{
			[]byte("\x1b[?62;1c"),
			[]byte("\x1b[12;42R"),
			[]byte("\x1b]10;rgb:ffff/ffff/ffff\a"),
			[]byte("\x1b]11;rgb:0000/0000/0000\x1b\\"),
			[]byte("\x1b[?2048;2$y"),
			[]byte("\x1b[48;24;80;480;640t"),
			[]byte("\x1b_Gi=7;OK\x1b\\"),
			[]byte("\x1b]5522;type=read:status=OK;\x1b\\"),
			[]byte("\x1b[I\x1b[12;42R"),
		}
		for _, rep := range replies {
			if parts, err := d.inputParts(b, master, request{Op: "write", Data: rep}, b.intent.feed); err != nil || len(parts) != 0 {
				t.Fatalf("focused passive reply %q leaked: parts=%+v err=%v", rep, parts, err)
			}
			if d.viewers[0] != a {
				t.Fatalf("focused passive reply %q stole primary ownership", rep)
			}
		}

		// Same-chunk typing promotion + stale pre-promotion device reply: deliver user byte, drop stale reply.
		parts, err := d.inputParts(b, master, request{Op: "write", Data: []byte("a\x1b[12;42R")}, b.intent.feed)
		if err != nil || len(parts) != 1 || string(parts[0].data) != "a" || !parts[0].user {
			t.Fatalf("same-chunk promotion leaked stale reply: parts=%+v err=%v", parts, err)
		}
		if d.viewers[0] != b {
			t.Fatal("typing did not promote b")
		}
		nextPaint(t, b)
		nextPaint(t, a)

		// Subsequent genuine device reply on already-primary b passes cleanly as protocol-only.
		parts, err = d.inputParts(b, master, request{Op: "write", Data: []byte("\x1b[12;42R")}, b.intent.feed)
		if err != nil || len(parts) != 1 || string(parts[0].data) != "\x1b[12;42R" || !parts[0].protocol || parts[0].user {
			t.Fatalf("genuine primary device reply dropped or misclassified: parts=%+v err=%v", parts, err)
		}
	})

	t.Run("session-level app ?1004h focus reporting suppresses blur while peer focused and handles passive detach", func(t *testing.T) {
		master, slave, err := pty.Open()
		if err != nil {
			t.Fatal(err)
		}
		defer master.Close()
		defer slave.Close()
		if err := pty.Setsize(master, &pty.Winsize{Cols: 80, Rows: 24}); err != nil {
			t.Fatal(err)
		}

		d := newDisplay(80, 24)
		defer d.vt.Close()
		a, _ := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, master)
		nextPaint(t, a)
		b, _ := d.join(nil, 2, request{Viewport: true, Cols: 80, Rows: 24}, master)
		nextPaint(t, b)
		d.output([]byte("\x1b[?1004h"))
		nextPaint(t, a)

		if out, err := d.input(a, master, request{Op: "write", Data: []byte("\x1b[I")}, false); err != nil || string(out) != "\x1b[I" {
			t.Fatalf("initial focus-in: out=%q err=%v", out, err)
		}
		// Peer focuses while a is still focused -> no duplicate \x1b[I].
		if out, err := d.input(b, master, request{Op: "write", Data: []byte("\x1b[I")}, false); err != nil || len(out) != 0 {
			t.Fatalf("peer focus-in duplicated \\x1b[I]: out=%q err=%v", out, err)
		}
		// Primary blurs while peer b is still focused -> no premature \x1b[O].
		if out, err := d.input(a, master, request{Op: "write", Data: []byte("\x1b[O")}, false); err != nil || len(out) != 0 || d.appFocus != 1 {
			t.Fatalf("primary blur while peer focused emitted premature blur: out=%q appFocus=%d err=%v", out, d.appFocus, err)
		}
		// Passive focused peer b disconnects while primary a is explicitly blurred -> emits \x1b[O].
		focusSeq, redraw := d.leaveSync(b, master)
		if string(focusSeq) != "\x1b[O" || redraw || d.appFocus != -1 {
			t.Fatalf("focused passive detach did not sync blur: seq=%q redraw=%v appFocus=%d", focusSeq, redraw, d.appFocus)
		}
	})
}

func TestFocusStabilityMousePressReleaseScrollAndLinks(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()

	d := newDisplay(100, 30)
	defer d.vt.Close()
	primary, _ := d.join(nil, 1, request{Viewport: true, Cols: 100, Rows: 30}, master)
	nextPaint(t, primary)
	passive, _ := d.join(nil, 2, request{Viewport: true, Cols: 76, Rows: 22}, master)
	nextPaint(t, passive)

	// Populate scrollback + OSC 8 link + app mouse tracking.
	var out bytes.Buffer
	for i := range 50 {
		fmt.Fprintf(&out, "row-%02d \x1b]8;id=r%d;https://example.test/row/%d\x1b\\link-%02d\x1b]8;;\x1b\\\r\n", i, i, i, i)
	}
	out.WriteString("\x1b[?1002h\x1b[?1006h")
	d.output(out.Bytes())
	nextPaint(t, primary)
	for passive.out.count > 0 {
		nextPaint(t, passive)
	}

	// Opt-in wheel capture on passive viewer enables local wheel scroll without stealing PTY on clicks.
	d.toggleWheelCapture(passive)
	nextPaint(t, passive)
	if parts, err := d.inputParts(passive, master, request{Op: "mouse", Data: []byte("\x1b[<64;10;5M")}, passive.intent.feed); err != nil || len(parts) != 0 {
		t.Fatalf("passive wheel up leaked: parts=%+v err=%v", parts, err)
	}
	if passive.history == nil || d.viewers[0] != primary || d.vt.Width() != 100 {
		t.Fatalf("passive wheel did not stay local: history=%v owner=%v width=%d", passive.history != nil, d.viewers[0] == primary, d.vt.Width())
	}
	nextPaint(t, passive)
	// Return passive live via wheel down / scroll live.
	d.scroll(passive, 0)
	if passive.history != nil {
		t.Fatal("passive did not return live")
	}
	nextPaint(t, passive)

	// Focus passive + click press/drag/release on passive: zero PTY resize, zero leaked mouse, dropRelease cleaned on release.
	_, _ = d.inputParts(passive, master, request{Op: "write", Data: []byte("\x1b[I")}, passive.intent.feed)
	if parts, err := d.inputParts(passive, master, request{Op: "mouse", Data: []byte("\x1b[<0;12;5M")}, passive.intent.feed); err != nil || len(parts) != 0 || !passive.dropRelease {
		t.Fatalf("passive press wrong: parts=%+v dropRelease=%v err=%v", parts, passive.dropRelease, err)
	}
	if parts, err := d.inputParts(passive, master, request{Op: "mouse", Data: []byte("\x1b[<32;14;5M")}, passive.intent.feed); err != nil || len(parts) != 0 {
		t.Fatalf("passive drag leaked: parts=%+v err=%v", parts, err)
	}
	if parts, err := d.inputParts(passive, master, request{Op: "mouse", Data: []byte("\x1b[<0;14;5m")}, passive.intent.feed); err != nil || len(parts) != 0 || passive.dropRelease {
		t.Fatalf("passive release wrong: parts=%+v dropRelease=%v err=%v", parts, passive.dropRelease, err)
	}
	if d.viewers[0] != primary || d.vt.Width() != 100 || primary.out.count != 0 || passive.out.count != 0 {
		t.Fatalf("passive click disturbed primary or repainted: owner=%v width=%d primaryOut=%d passiveOut=%d",
			d.viewers[0] == primary, d.vt.Width(), primary.out.count, passive.out.count)
	}

	// Primary genuine click press/drag/release still forwards intact and OSC 8 link remains intact in grid.
	for _, ev := range [][]byte{[]byte("\x1b[<0;20;8M"), []byte("\x1b[<32;21;8M"), []byte("\x1b[<0;21;8m")} {
		parts, err := d.inputParts(primary, master, request{Op: "mouse", Data: ev}, primary.intent.feed)
		if err != nil || len(parts) != 1 || !parts[0].mouse || !bytes.Equal(parts[0].data, ev) {
			t.Fatalf("primary click %q failed: parts=%+v err=%v", ev, parts, err)
		}
	}
	foundLink := false
	for y := range d.vt.Height() {
		for x := range d.vt.Width() {
			if strings.HasPrefix(d.vt.CellAt(x, y).Link.URL, "https://example.test/row/") {
				foundLink = true
				break
			}
		}
	}
	if !foundLink {
		t.Fatal("OSC 8 link lost from grid")
	}
}

func runFocusStabilityHarness() int {
	fd := int(os.Stdin.Fd())
	old, err := term.MakeRaw(fd)
	if err != nil {
		return 1
	}
	defer term.Restore(fd, old)

	var (
		mu         sync.Mutex
		winchCount int
		draft      string
		leaked     string
	)
	draw := func(reason string) {
		c, r, err := term.GetSize(fd)
		if err != nil || c <= 0 || r <= 0 {
			return
		}
		mu.Lock()
		wc, dStr, lk := winchCount, draft, leaked
		mu.Unlock()

		var b bytes.Buffer
		b.WriteString("\x1b[?2026h\x1b[?25l\x1b[2J\x1b[H")
		fmt.Fprintf(&b, "\x1b[1;1H\x1b[38;2;120;200;255mHDR %s WINCH#%d %dx%d\x1b[0m", reason, wc, c, r)
		fmt.Fprintf(&b, "\x1b[2;1H\x1b]8;id=fs1;https://example.test/focus\x1b\\link-focus\x1b]8;;\x1b\\ LEAK:%s", lk)
		for y := 3; y <= r-2; y++ {
			fmt.Fprintf(&b, "\x1b[%d;1H| row-%02d %s |", y, y, strings.Repeat(".", max(0, c-11)))
		}
		left := fmt.Sprintf("STATUS %dx%d W#%d ", c, r, wc)
		right := " 34% END"
		fill := max(0, c-len(left)-len(right))
		status := left + strings.Repeat("-", fill) + right
		if len(status) > c {
			status = status[:c]
		}
		prompt := "draft> " + dStr
		if len(prompt) > c {
			prompt = prompt[:c]
		}
		fmt.Fprintf(&b, "\x1b[%d;1H\x1b[38;2;100;230;160m%s\x1b[0m\x1b[%d;1H%s\x1b[%d;%dH\x1b[?25h\x1b[?2026l",
			r-1, status, r, prompt, r, min(c, len(prompt)+1))
		_, _ = os.Stdout.Write(b.Bytes())
	}

	_, _ = os.Stdout.WriteString("\x1b[?2004h\x1b[?2048h")
	draw("INIT")

	winch := make(chan os.Signal, 16)
	signal.Notify(winch, syscall.SIGWINCH)
	defer signal.Stop(winch)

	inCh := make(chan []byte, 32)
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

	for {
		select {
		case <-winch:
			mu.Lock()
			winchCount++
			mu.Unlock()
			draw("WINCH")
		case chunk, ok := <-inCh:
			if !ok {
				return 0
			}
			// Ignore valid CSI 48 in-band resize reports from primary ?2048h.
			for len(chunk) > 0 {
				if idx := bytes.Index(chunk, []byte("\x1b[48;")); idx == 0 {
					if end := bytes.IndexByte(chunk, 't'); end > 0 {
						chunk = chunk[end+1:]
						continue
					}
				}
				b := chunk[0]
				chunk = chunk[1:]
				switch {
				case b == 0x04: // Ctrl-D quit
					return 0
				case b == 0x1b:
					mu.Lock()
					leaked += "ESC"
					mu.Unlock()
					draw("LEAK")
				case b >= 0x20 && b <= 0x7e:
					mu.Lock()
					draft += string(b)
					mu.Unlock()
					draw("TYPE")
				}
			}
		}
	}
}

func TestFocusStabilityRealPTYRedrawProofUnequalAndEqual(t *testing.T) {
	spec := isolate(t)
	spec.Cols, spec.Rows = 112, 36
	spec.Argv = []string{os.Args[0], "focus-stability-harness"}
	inst := start(t, spec)
	t.Cleanup(func() { _ = Stop(context.Background(), inst.ID, inst.RunID) })

	type trackedViewer struct {
		cmd     *exec.Cmd
		tty     *os.File
		mu      sync.Mutex
		emu     *cvt.Emulator
		bytesIn atomic.Int64
		ed2     atomic.Int64
		done    chan struct{}
	}
	startTracked := func(cols, rows uint16, termProg string) *trackedViewer {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), os.Args[0], "viewer", inst.ID, inst.RunID)
		cmd.Env = append(os.Environ(), "TERM=xterm-256color", "TERM_PROGRAM="+termProg, "OSC7577_TOKEN=")
		f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: cols, Rows: rows})
		if err != nil {
			t.Fatal(err)
		}
		tv := &trackedViewer{
			cmd:  cmd,
			tty:  f,
			emu:  cvt.NewEmulator(int(cols), int(rows)),
			done: make(chan struct{}),
		}
		go io.Copy(io.Discard, tv.emu)
		go func() {
			defer close(tv.done)
			var buf [16384]byte
			for {
				n, err := f.Read(buf[:])
				if n > 0 {
					tv.bytesIn.Add(int64(n))
					tv.ed2.Add(int64(bytes.Count(buf[:n], []byte("\x1b[2J"))))
					tv.mu.Lock()
					_, _ = tv.emu.Write(buf[:n])
					tv.mu.Unlock()
				}
				if err != nil {
					return
				}
			}
		}()
		t.Cleanup(func() {
			_ = f.Close()
			if cmd.ProcessState == nil && cmd.Process != nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
			<-tv.done
			tv.emu.Close()
		})
		return tv
	}
	screenOf := func(tv *trackedViewer) string {
		tv.mu.Lock()
		defer tv.mu.Unlock()
		return tv.emu.String()
	}
	rowOf := func(tv *trackedViewer, y int) string {
		tv.mu.Lock()
		defer tv.mu.Unlock()
		return termLine(tv.emu, y)
	}
	resizeTracked := func(tv *trackedViewer, cols, rows uint16) {
		t.Helper()
		tv.mu.Lock()
		tv.emu.Resize(int(cols), int(rows))
		tv.mu.Unlock()
		if err := pty.Setsize(tv.tty, &pty.Winsize{Cols: cols, Rows: rows}); err != nil {
			t.Fatal(err)
		}
	}

	// Phase 1: Unequal side-by-side clients (112x36 wide primary vs 95x32 narrow passive:
	// exact 17-column and 4-row geometry difference matching the reported symptom).
	wide := startTracked(112, 36, "rex")
	eventually(t, func() bool { return strings.Contains(screenOf(wide), "STATUS 112x36 W#0") })
	narrow := startTracked(95, 32, "tern")
	eventually(t, func() bool { return strings.Contains(screenOf(narrow), "STATUS 112x36 W#0") })

	// Stage a live draft on wide primary.
	const draft = "keep-draft-42"
	if _, err := wide.tty.WriteString(draft); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		return strings.Contains(rowOf(wide, 35), "draft> "+draft) &&
			strings.Contains(rowOf(narrow, 31), "draft> "+draft)
	})

	readyBefore, err := Readiness(t.Context(), inst.ID, inst.RunID)
	if err != nil {
		t.Fatal(err)
	}
	wideSnapBefore := screenOf(wide)
	narrowSnapBefore := screenOf(narrow)
	wideStatusBefore := rowOf(wide, 34)
	narrowStatusBefore := rowOf(narrow, 30)
	wideBytesBefore := wide.bytesIn.Load()
	narrowBytesBefore := narrow.bytesIn.Load()

	// Rapidly click & switch focus 10x between unequal wide and narrow clients,
	// also injecting stray passive device replies and SGR clicks.
	for range 10 {
		_, _ = wide.tty.WriteString("\x1b[O")
		_, _ = narrow.tty.WriteString("\x1b[I\x1b[<0;12;5M\x1b[<0;12;5m\x1b[12;42R\x1b[?62;1c")
		time.Sleep(15 * time.Millisecond)
		_, _ = narrow.tty.WriteString("\x1b[O")
		_, _ = wide.tty.WriteString("\x1b[I")
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)

	// Real redraw proof: ZERO SIGWINCH (still W#0), ZERO bytes sent to either viewer,
	// ZERO status-bar row/col movement, ZERO leaked ESC/replies, draft and InputSeq unchanged!
	if wide.bytesIn.Load() != wideBytesBefore || narrow.bytesIn.Load() != narrowBytesBefore {
		t.Fatalf("unequal focus/click storm emitted unexpected terminal bytes: wide +%d narrow +%d",
			wide.bytesIn.Load()-wideBytesBefore, narrow.bytesIn.Load()-narrowBytesBefore)
	}
	if rowOf(wide, 34) != wideStatusBefore || rowOf(narrow, 30) != narrowStatusBefore {
		t.Fatalf("status bar moved/resized on focus/click:\nwide before=%q after=%q\nnarrow before=%q after=%q",
			wideStatusBefore, rowOf(wide, 34), narrowStatusBefore, rowOf(narrow, 30))
	}
	if screenOf(wide) != wideSnapBefore || screenOf(narrow) != narrowSnapBefore {
		t.Fatalf("screen content changed on unequal focus/click")
	}
	if strings.Contains(screenOf(wide), "LEAK:ESC") {
		t.Fatalf("focus or passive device reply leaked into harness:\n%s", screenOf(wide))
	}
	readyAfter, err := Readiness(t.Context(), inst.ID, inst.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if readyAfter.InputSeq != readyBefore.InputSeq || !readyAfter.UnsubmittedDraft {
		t.Fatalf("focus/click storm corrupted readiness: before=%+v after=%+v", readyBefore, readyAfter)
	}

	// Phase 2: Equal-sized client joins (112x36) + rapid equal-size focus/click switches.
	equalPeer := startTracked(112, 36, "equal")
	eventually(t, func() bool { return strings.Contains(rowOf(equalPeer, 35), "draft> "+draft) })
	wideBytesEq := wide.bytesIn.Load()
	eqBytesEq := equalPeer.bytesIn.Load()
	narrowBytesEq := narrow.bytesIn.Load()
	for range 10 {
		_, _ = wide.tty.WriteString("\x1b[O")
		_, _ = equalPeer.tty.WriteString("\x1b[I\x1b[<0;20;10M\x1b[<0;20;10m")
		time.Sleep(15 * time.Millisecond)
		_, _ = equalPeer.tty.WriteString("\x1b[O")
		_, _ = wide.tty.WriteString("\x1b[I")
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if wide.bytesIn.Load() != wideBytesEq || equalPeer.bytesIn.Load() != eqBytesEq || narrow.bytesIn.Load() != narrowBytesEq {
		t.Fatalf("equal-size focus/click storm emitted unexpected bytes: wide +%d eq +%d narrow +%d",
			wide.bytesIn.Load()-wideBytesEq, equalPeer.bytesIn.Load()-eqBytesEq, narrow.bytesIn.Load()-narrowBytesEq)
	}
	if !strings.Contains(rowOf(wide, 34), "STATUS 112x36 W#0") || !strings.Contains(rowOf(equalPeer, 34), "STATUS 112x36 W#0") {
		t.Fatalf("equal-size focus/click triggered SIGWINCH: wide=%q eq=%q", rowOf(wide, 34), rowOf(equalPeer, 34))
	}

	// Phase 3: Actual native resize/zoom on focused narrow (95x32 -> 90x30) promotes
	// and reflows cleanly with draft intact and InputSeq unchanged!
	_, _ = wide.tty.WriteString("\x1b[O")
	_, _ = equalPeer.tty.WriteString("\x1b[O")
	_, _ = narrow.tty.WriteString("\x1b[I")
	time.Sleep(50 * time.Millisecond)
	resizeTracked(narrow, 90, 30)
	eventually(t, func() bool {
		return strings.Contains(rowOf(narrow, 28), "STATUS 90x30 W#1") &&
			strings.Contains(rowOf(narrow, 29), "draft> "+draft)
	})
	if st, err := Readiness(t.Context(), inst.ID, inst.RunID); err != nil || st.InputSeq != readyBefore.InputSeq {
		t.Fatalf("focused native resize mutated InputSeq: before=%d after=%+v err=%v", readyBefore.InputSeq, st, err)
	}

	// Phase 4: Focusing wide stays at 90x30 (still W#1); typing "!" on wide promotes wide to 112x36 (W#2).
	_, _ = narrow.tty.WriteString("\x1b[O")
	_, _ = wide.tty.WriteString("\x1b[I")
	time.Sleep(80 * time.Millisecond)
	if !strings.Contains(rowOf(narrow, 28), "STATUS 90x30 W#1") {
		t.Fatalf("focusing wide after resize triggered unexpected SIGWINCH: %q", rowOf(narrow, 28))
	}
	if _, err := wide.tty.WriteString("!"); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		return strings.Contains(rowOf(wide, 34), "STATUS 112x36 W#2") &&
			strings.Contains(rowOf(wide, 35), "draft> "+draft+"!")
	})

	// Phase 5: Detach wide while narrow (90x30) is focused -> disconnect promotes focused narrow (W#3).
	_, _ = wide.tty.WriteString("\x1b[O")
	_, _ = narrow.tty.WriteString("\x1b[I")
	time.Sleep(50 * time.Millisecond)
	_, _ = wide.tty.Write([]byte{0x1d})
	eventually(t, func() bool {
		return strings.Contains(rowOf(narrow, 28), "STATUS 90x30 W#3") &&
			strings.Contains(rowOf(narrow, 29), "draft> "+draft+"!")
	})
	if strings.Contains(screenOf(narrow), "LEAK:ESC") {
		t.Fatalf("unexpected leaked ESC in harness:\n%s", screenOf(narrow))
	}

	// Clean detach remaining viewers and exit harness.
	_, _ = equalPeer.tty.Write([]byte{0x1d})
	_, _ = narrow.tty.Write([]byte{0x04})
	eventually(t, func() bool { return len(List()) == 0 })
}

func TestFocusBarrierOrderingWithInFlightAndCoalescedResize(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			mu          sync.Mutex
			curW, curH  = 112, 36
			events      []string
			applyEnter  = make(chan struct{}, 4)
			applyGate   = make(chan struct{})
			blockApply  atomic.Bool
			stop        = make(chan struct{})
			winch       = make(chan os.Signal, 1)
			recheck     = make(chan struct{}, 1)
			syncResize  = make(chan chan error)
			syncReply   = make(chan error, 1)
			resized     = make(chan error, 1)
			barrierHits atomic.Int64
		)
		setSize := func(w, h int) {
			mu.Lock()
			curW, curH = w, h
			mu.Unlock()
		}
		record := func(ev string) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		}
		getEvents := func() []string {
			mu.Lock()
			defer mu.Unlock()
			out := make([]string, len(events))
			copy(out, events)
			return out
		}

		go func() {
			defer close(resized)
			if err := new(Client).runResizeLoop(
				stop, winch, recheck, syncResize, curW, curH,
				func() (int, int, error) {
					mu.Lock()
					defer mu.Unlock()
					return curW, curH, nil
				},
				func(w, h int) error {
					if blockApply.Load() {
						applyEnter <- struct{}{}
						<-applyGate
					}
					record(fmt.Sprintf("resize:%dx%d", w, h))
					return nil
				},
			); err != nil {
				resized <- err
			}
		}()
		defer func() {
			close(stop)
			<-resized
		}()
		synctest.Wait()

		syncResizeNow := func() error {
			barrierHits.Add(1)
			select {
			case syncResize <- syncReply:
				return <-syncReply
			case err := <-resized:
				return err
			}
		}
		in := terminalInput{localScroll: true, mouseRouting: true, rows: 36, beforeFocus: syncResizeNow}
		send := func(req request) error {
			record(fmt.Sprintf("%s:%q", req.Op, req.Data))
			return nil
		}

		// 1. In-flight resize already consumed <-winch and is blocked inside apply:
		// a split focus-in ("\x1b[" + "I") MUST wait for apply to complete before sending \x1b[I].
		blockApply.Store(true)
		setSize(95, 32)
		winch <- syscall.SIGWINCH
		<-applyEnter
		synctest.Wait()

		focusDone := make(chan error, 1)
		go func() {
			if _, err := in.feed([]byte("\x1b["), send); err != nil {
				focusDone <- err
				return
			}
			_, err := in.feed([]byte("I"), send)
			focusDone <- err
		}()
		synctest.Wait()
		// Focus-in must still be blocked behind the in-flight resize.
		select {
		case err := <-focusDone:
			t.Fatalf("focus-in overtook in-flight resize: err=%v events=%v", err, getEvents())
		default:
		}
		blockApply.Store(false)
		close(applyGate)
		if err := <-focusDone; err != nil {
			t.Fatal(err)
		}
		if got := getEvents(); len(got) != 2 || got[0] != "resize:95x32" || got[1] != `write:"\x1b[I"` {
			t.Fatalf("in-flight resize/focus ordering broken: %v", got)
		}

		// 2. Coalesced burst: normal typing, focus-out, transient blink, and bracketed paste
		// containing literal \x1b[I must NOT invoke the barrier or flush the coalescing timer!
		hitsBefore := barrierHits.Load()
		setSize(90, 30)
		winch <- syscall.SIGWINCH
		synctest.Wait()
		for _, chunk := range []string{"hello", "\x1b[O", "\x1b[I\x1b[O", "\x1b[200~\x1b[I\x1b[201~"} {
			if _, err := in.feed([]byte(chunk), send); err != nil {
				t.Fatalf("feed %q: %v", chunk, err)
			}
		}
		if barrierHits.Load() != hitsBefore {
			t.Fatalf("non-focus-in input invoked resize barrier: before=%d after=%d", hitsBefore, barrierHits.Load())
		}
		for _, ev := range getEvents() {
			if ev == "resize:90x30" {
				t.Fatalf("non-focus-in input broke burst coalescing: %v", getEvents())
			}
		}

		// 3. Genuine coalesced focus-in ("\x1b[O\x1b[I") flushes the pending 90x30 resize
		// strictly BEFORE forwarding "\x1b[O\x1b[I".
		if _, err := in.feed([]byte("\x1b[O\x1b[I"), send); err != nil {
			t.Fatal(err)
		}
		got := getEvents()
		n := len(got)
		if n < 2 || got[n-2] != "resize:90x30" || got[n-1] != `write:"\x1b[O\x1b[I"` {
			t.Fatalf("coalesced resize did not flush before focus-in: %v", got)
		}
	})
}
