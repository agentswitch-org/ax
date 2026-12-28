//go:build darwin || linux

package broker

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/creack/pty"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

func hasAnyMouseEnable(b []byte) bool {
	for _, seq := range []string{
		"\x1b[?9h", "\x1b[?1000h", "\x1b[?1002h", "\x1b[?1003h",
		"\x1b[?1005h", "\x1b[?1006h", "\x1b[?1015h",
	} {
		if bytes.Contains(b, []byte(seq)) {
			return true
		}
	}
	return false
}

func TestMouseDefaultOffAcrossLifecycle(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()

	d := newDisplay(80, 24)
	defer d.vt.Close()

	primary, err := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, master)
	if err != nil {
		t.Fatal(err)
	}
	if frame := nextPaint(t, primary); hasAnyMouseEnable(frame) || !bytes.Contains(frame, []byte(mouseReset)) {
		t.Fatalf("primary attach forced mouse mode: %q", frame)
	}

	passive, err := d.join(nil, 2, request{Viewport: true, Cols: 60, Rows: 20}, master)
	if err != nil {
		t.Fatal(err)
	}
	if frame := nextPaint(t, passive); hasAnyMouseEnable(frame) || !bytes.Contains(frame, []byte(mouseReset)) {
		t.Fatalf("passive attach forced mouse mode: %q", frame)
	}

	// Non-tracking output including mouse-off, alt-screen, RIS, DECSTR, and scrollback rows.
	var lines bytes.Buffer
	for i := range 40 {
		fmt.Fprintf(&lines, "row-%02d\r\n", i)
	}
	for _, chunk := range [][]byte{
		lines.Bytes(),
		[]byte("\x1b[?1000l"),
		[]byte("\x1b[?1049h\x1b[?1000lalt-text\r\n"),
		[]byte("\x1b[?1049l"),
		[]byte("\x1bc"),
		[]byte("\x1b[!p"),
		lines.Bytes(),
	} {
		d.output(chunk)
		if frame := nextPaint(t, primary); hasAnyMouseEnable(frame) {
			t.Fatalf("primary raw output after %q forced mouse mode: %q", chunk, frame)
		}
		for passive.out.count > 0 {
			if frame := nextPaint(t, passive); hasAnyMouseEnable(frame) {
				t.Fatalf("passive output after %q forced mouse mode: %q", chunk, frame)
			}
		}
	}

	// Scrollback (paintHistory) must keep mouse tracking OFF so plain selection & links work.
	d.scroll(primary, 10)
	if frame := nextPaint(t, primary); hasAnyMouseEnable(frame) || !bytes.Contains(frame, []byte(mouseReset)) {
		t.Fatalf("primary scrollback forced mouse mode: %q", frame)
	}
	d.scroll(primary, 0)
	if frame := nextPaint(t, primary); hasAnyMouseEnable(frame) {
		t.Fatalf("returning live from scrollback forced mouse mode: %q", frame)
	}

	// Redraw (picker return / catch-up) and promotion must keep mouse tracking OFF.
	primary.alt, primary.focusMode, primary.syncModes = false, false, true
	d.refresh(primary)
	if frame := nextPaint(t, primary); hasAnyMouseEnable(frame) {
		t.Fatalf("primary redraw forced mouse mode: %q", frame)
	}
	// Focus-in alone emits zero repaints; typing promotion keeps mouse tracking OFF.
	if _, err := d.input(passive, master, request{Op: "write", Data: []byte("\x1b[I")}, false); err != nil {
		t.Fatal(err)
	}
	if passive.out.count != 0 || primary.out.count != 0 {
		t.Fatalf("focus-in emitted unexpected repaints: passive=%d primary=%d", passive.out.count, primary.out.count)
	}
	if _, err := d.input(passive, master, request{Op: "write", Data: []byte("a")}, true); err != nil {
		t.Fatal(err)
	}
	if frame := nextPaint(t, passive); hasAnyMouseEnable(frame) {
		t.Fatalf("promotion forced mouse mode: %q", frame)
	}
	if frame := nextPaint(t, primary); hasAnyMouseEnable(frame) {
		t.Fatalf("demotion forced mouse mode: %q", frame)
	}
}

func TestMouseDeterministicMirrorAndEncodings(t *testing.T) {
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
	passive, err := d.join(nil, 2, request{Viewport: true, Cols: 70, Rows: 20}, master)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, passive)

	cases := []struct {
		name     string
		seq      string
		want     string
		bad      []string
		validEvt []byte
		wrongEvt []byte
		isOp     bool
	}{
		{
			name:     "button-event-sgr-after-normal",
			seq:      "\x1b[?1000h\x1b[?1002h\x1b[?1006h",
			want:     "\x1b[?1002h\x1b[?1006h",
			bad:      []string{"\x1b[?1000h", "\x1b[?1003h"},
			validEvt: []byte("\x1b[<32;15;8M"),
			wrongEvt: []byte("\x1b[32;15;8M"),
			isOp:     true,
		},
		{
			name:     "any-event-sgr-combined-params",
			seq:      "\x1b[?1000;1003;1006h",
			want:     "\x1b[?1003h\x1b[?1006h",
			bad:      []string{"\x1b[?1000h", "\x1b[?1002h"},
			validEvt: []byte("\x1b[<80;15;8M"), // Ctrl+wheel up
			wrongEvt: []byte("\x1b[96;15;8M"),
			isOp:     true,
		},
		{
			name:     "x10-without-sgr",
			seq:      "\x1b[?1003l\x1b[?1006l\x1b[?1000h",
			want:     "\x1b[?1000h",
			bad:      []string{"\x1b[?1006h", "\x1b[?1002h"},
			validEvt: []byte("\x1b[M !*"),
			wrongEvt: []byte("\x1b[<0;1;1M"),
			isOp:     false,
		},
		{
			name:     "x10-press-only-mode-9",
			seq:      "\x1b[?9h",
			want:     "\x1b[?9h",
			bad:      []string{"\x1b[?1000h", "\x1b[?1006h"},
			validEvt: []byte("\x1b[M !*"),
			wrongEvt: []byte("\x1b[<0;1;1M"),
			isOp:     false,
		},
		{
			name:     "utf8-encoding-1005",
			seq:      "\x1b[?1002h\x1b[?1005h",
			want:     "\x1b[?1002h\x1b[?1005h",
			bad:      []string{"\x1b[?1006h", "\x1b[?1015h"},
			validEvt: []byte("\x1b[M \xc2\x84\xc3\x80"),
			wrongEvt: []byte("\x1b[<0;100;160M"),
			isOp:     false,
		},
		{
			name:     "urxvt-encoding-1015",
			seq:      "\x1b[?1003h\x1b[?1015h",
			want:     "\x1b[?1003h\x1b[?1015h",
			bad:      []string{"\x1b[?1006h", "\x1b[?1005h"},
			validEvt: []byte("\x1b[112;15;8M"), // Ctrl+wheel up in URXVT
			wrongEvt: []byte("\x1b[<80;15;8M"),
			isOp:     true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Feed output byte-by-byte to exercise split DECSET/DECRST parsing.
			for i := range tc.seq {
				d.output([]byte(tc.seq[i : i+1]))
				for primary.out.count > 0 {
					nextPaint(t, primary)
				}
			}
			for passive.out.count > 0 {
				if frame := nextPaint(t, passive); hasAnyMouseEnable(frame) {
					t.Fatalf("passive viewer received harness mouse mode: %q", frame)
				}
			}

			// Repeated full repaints on live primary must be 100% deterministic.
			for range 25 {
				d.refresh(primary)
				frame := nextPaint(t, primary)
				if !bytes.Contains(frame, []byte(mouseReset)) || !bytes.Contains(frame, []byte(tc.want)) {
					t.Fatalf("primary paint missing %q: %q", tc.want, frame)
				}
				for _, b := range tc.bad {
					if bytes.Contains(frame, []byte(b)) {
						t.Fatalf("primary paint emitted stale/clobbered mode %q: %q", b, frame)
					}
				}
			}

			// Passive full repaint must keep mouse tracking OFF.
			d.refresh(passive)
			if frame := nextPaint(t, passive); hasAnyMouseEnable(frame) {
				t.Fatalf("passive full repaint leaked mouse mode: %q", frame)
			}

			// Valid event forwarded verbatim on live primary; wrong encoding dropped.
			op := "write"
			if tc.isOp {
				op = "mouse"
			}
			parts, err := d.inputParts(primary, master, request{Op: op, Data: tc.validEvt}, primary.intent.feed)
			if err != nil || len(parts) != 1 || !parts[0].mouse || !bytes.Equal(parts[0].data, tc.validEvt) {
				t.Fatalf("valid mouse not forwarded: parts=%+v err=%v", parts, err)
			}
			wrongOp := "mouse"
			parts, err = d.inputParts(primary, master, request{Op: wrongOp, Data: tc.wrongEvt}, primary.intent.feed)
			if err != nil || len(parts) != 0 {
				t.Fatalf("mismatched encoding %q was not dropped: parts=%+v err=%v", tc.wrongEvt, parts, err)
			}
		})
	}

	// DECSTR and RIS must clear both tracking and non-cvt encodings (1005/1015) even in one chunk.
	for _, resetSeq := range []string{"\x1b[?1002h\x1b[?1015h\x1b[!p", "\x1b[?1002h\x1b[?1005h\x1bc"} {
		d.output([]byte(resetSeq))
		nextPaint(t, primary)
		d.refresh(primary)
		if frame := nextPaint(t, primary); hasAnyMouseEnable(frame) {
			t.Fatalf("reset %q left mouse mode enabled: %q", resetSeq, frame)
		}
	}

	// Application wheel with modifiers (Shift/Alt/Ctrl/horizontal) forwarded verbatim when tracking.
	d.output([]byte("\x1b[?1002h\x1b[?1006h"))
	nextPaint(t, primary)
	for _, wheel := range [][]byte{
		[]byte("\x1b[<64;10;5M"),
		[]byte("\x1b[<65;10;5M"),
		[]byte("\x1b[<66;10;5M"),
		[]byte("\x1b[<67;10;5M"),
		[]byte("\x1b[<68;10;5M"), // Shift+wheel up
		[]byte("\x1b[<72;10;5M"), // Alt+wheel up
		[]byte("\x1b[<80;10;5M"), // Ctrl+wheel up
		[]byte("\x1b[<84;10;5M"), // Ctrl+Shift+wheel up
	} {
		parts, err := d.inputParts(primary, master, request{Op: "mouse", Data: wheel}, primary.intent.feed)
		if err != nil || len(parts) != 1 || !parts[0].mouse || !bytes.Equal(parts[0].data, wheel) {
			t.Fatalf("app wheel %q dropped or mutated: parts=%+v err=%v", wheel, parts, err)
		}
	}

	// Entering scrollback disables harness mouse tracking; returning live restores it.
	var hist bytes.Buffer
	for i := range 40 {
		fmt.Fprintf(&hist, "h-%02d\r\n", i)
	}
	d.output(hist.Bytes())
	nextPaint(t, primary)
	d.scroll(primary, 5)
	if frame := nextPaint(t, primary); hasAnyMouseEnable(frame) || !bytes.Contains(frame, []byte(mouseReset)) {
		t.Fatalf("scrollback did not disable harness mouse mode: %q", frame)
	}
	d.scroll(primary, 0)
	if frame := nextPaint(t, primary); !bytes.Contains(frame, []byte("\x1b[?1002h\x1b[?1006h")) {
		t.Fatalf("returning live did not restore harness mouse mode: %q", frame)
	}
}

func TestMouseOptInPerTerminalWheelCapture(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()

	d := newDisplay(80, 24)
	defer d.vt.Close()
	primary, err := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, master)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, primary)
	passive, err := d.join(nil, 2, request{Viewport: true, Cols: 60, Rows: 16}, master)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, passive)

	var lines bytes.Buffer
	for i := range 50 {
		fmt.Fprintf(&lines, "line-%02d\r\n", i)
	}
	d.output(lines.Bytes())
	nextPaint(t, primary)
	nextPaint(t, passive)

	// Toggle wheel capture ON for passive ONLY: no ED2, primary untouched.
	d.toggleWheelCapture(passive)
	if frame := nextPaint(t, passive); !bytes.Contains(frame, []byte(wheelMode)) || bytes.Contains(frame, []byte("\x1b[2J")) {
		t.Fatalf("passive opt-in bad frame: %q", frame)
	}
	if primary.out.count != 0 {
		t.Fatalf("passive opt-in disturbed primary: %q", nextPaint(t, primary))
	}

	// Wheel scrolls passive history without stealing PTY size or primary ownership.
	if parts, err := d.inputParts(passive, master, request{Op: "mouse", Data: []byte("\x1b[<64;5;5M")}, passive.intent.feed); err != nil || len(parts) != 0 {
		t.Fatalf("passive wheel leaked to PTY: %+v, %v", parts, err)
	}
	if passive.history == nil || d.viewers[0] != primary || d.vt.Width() != 80 {
		t.Fatalf("passive wheel failed or stole ownership: hist=%v owner=%v width=%d", passive.history != nil, d.viewers[0] == primary, d.vt.Width())
	}
	if frame := nextPaint(t, passive); !bytes.Contains(frame, []byte(wheelMode)) {
		t.Fatalf("opted-in scrollback dropped wheelMode: %q", frame)
	}

	// Toggle wheel capture OFF on passive while in scrollback: immediately resets mouse mode.
	d.toggleWheelCapture(passive)
	if frame := nextPaint(t, passive); hasAnyMouseEnable(frame) || !bytes.Contains(frame, []byte(mouseReset)) {
		t.Fatalf("passive opt-out did not disable mouse mode: %q", frame)
	}
	d.scroll(passive, 0)
	nextPaint(t, passive)

	// Opt-in on live primary yields cleanly to X10 harness (?1000h without ?1006h), then restores on ?1000l.
	d.toggleWheelCapture(primary)
	if frame := nextPaint(t, primary); !bytes.Contains(frame, []byte(wheelMode)) || bytes.Contains(frame, []byte("\x1b[2J")) {
		t.Fatalf("primary opt-in bad frame: %q", frame)
	}
	d.output([]byte("\x1b[?1000h"))
	frame := nextPaint(t, primary)
	if !bytes.HasSuffix(frame, []byte(mouseReset+"\x1b[?1000h")) {
		t.Fatalf("opted-in primary failed to clear stale ?1006h for X10 harness: %q", frame)
	}
	// X10 wheel goes to harness while harness tracks.
	if parts, err := d.inputParts(primary, master, request{Op: "write", Data: []byte("\x1b[M`!*")}, primary.intent.feed); err != nil || len(parts) != 1 || !parts[0].mouse {
		t.Fatalf("X10 app wheel did not reach harness: parts=%+v err=%v", parts, err)
	}
	// Harness disables mouse -> opted-in primary re-enables wheelMode.
	d.output([]byte("\x1b[?1000l"))
	if frame := nextPaint(t, primary); !bytes.HasSuffix(frame, []byte(mouseReset+wheelMode)) {
		t.Fatalf("opted-in primary did not restore wheelMode after ?1000l: %q", frame)
	}
	// Toggle OFF -> mouseReset, no wheelMode.
	d.toggleWheelCapture(primary)
	if frame := nextPaint(t, primary); hasAnyMouseEnable(frame) || !bytes.Contains(frame, []byte(mouseReset)) {
		t.Fatalf("primary opt-out failed: %q", frame)
	}
}

func TestMouseNoStaleClicksOnPromotion(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()

	d := newDisplay(120, 40)
	defer d.vt.Close()
	a, err := d.join(nil, 1, request{Viewport: true, Cols: 120, Rows: 40}, master)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, a)
	b, err := d.join(nil, 2, request{Viewport: true, Cols: 80, Rows: 24}, master)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, b)
	d.output([]byte("\x1b[?1002h\x1b[?1006h"))
	nextPaint(t, a)

	// 1. Passive left-click on b must NOT promote b or leak press; after typing
	// promotes b, trailing drag + release from the passive press are STILL dropped.
	if parts, err := d.inputParts(b, master, request{Op: "mouse", Data: []byte("\x1b[<0;12;5M")}, b.intent.feed); err != nil || len(parts) != 0 {
		t.Fatalf("passive press leaked: %+v, %v", parts, err)
	}
	if d.viewers[0] != a || d.vt.Width() != 120 || !b.dropRelease {
		t.Fatalf("passive click stole ownership or missed dropRelease: ownerA=%v width=%d dropRelease=%v", d.viewers[0] == a, d.vt.Width(), b.dropRelease)
	}
	if parts, err := d.inputParts(b, master, request{Op: "write", Data: []byte("x")}, b.intent.feed); err != nil || len(parts) != 1 || string(parts[0].data) != "x" {
		t.Fatalf("typing promotion on b failed: %+v, %v", parts, err)
	}
	if d.viewers[0] != b || d.vt.Width() != 80 {
		t.Fatalf("typing did not promote b: owner=%v width=%d", d.viewers[0] == b, d.vt.Width())
	}
	nextPaint(t, b)
	nextPaint(t, a)
	if parts, err := d.inputParts(b, master, request{Op: "mouse", Data: []byte("\x1b[<32;13;5M")}, b.intent.feed); err != nil || len(parts) != 0 {
		t.Fatalf("stale drag after passive press + promotion leaked: %+v, %v", parts, err)
	}
	if parts, err := d.inputParts(b, master, request{Op: "mouse", Data: []byte("\x1b[<0;13;5m")}, b.intent.feed); err != nil || len(parts) != 0 {
		t.Fatalf("orphan release after passive press + promotion leaked: %+v, %v", parts, err)
	}
	// Next genuine click on live foreground b is forwarded cleanly (press + drag + release).
	for _, ev := range [][]byte{[]byte("\x1b[<0;20;8M"), []byte("\x1b[<32;21;8M"), []byte("\x1b[<0;21;8m")} {
		parts, err := d.inputParts(b, master, request{Op: "mouse", Data: ev}, b.intent.feed)
		if err != nil || len(parts) != 1 || !parts[0].mouse || !bytes.Equal(parts[0].data, ev) {
			t.Fatalf("genuine click %q after promotion dropped: %+v, %v", ev, parts, err)
		}
	}

	// 2. Focus-in paired with click on passive a stays passive and drops click;
	// typing paired with click in same read promotes passive a and drops stale press + release.
	if parts, err := d.inputParts(a, master, request{Op: "write", Data: []byte("\x1b[I\x1b[<0;10;4M")}, a.intent.feed); err != nil || len(parts) != 0 {
		t.Fatalf("same-read focus+click on passive leaked: %+v, %v", parts, err)
	}
	if d.viewers[0] != b || d.vt.Width() != 80 {
		t.Fatalf("focus+click stole ownership from b: ownerB=%v width=%d", d.viewers[0] == b, d.vt.Width())
	}
	if parts, err := d.inputParts(a, master, request{Op: "mouse", Data: []byte("\x1b[<0;10;4m")}, a.intent.feed); err != nil || len(parts) != 0 {
		t.Fatalf("passive release leaked: %+v, %v", parts, err)
	}
	if parts, err := d.inputParts(a, master, request{Op: "write", Data: []byte("y\x1b[<0;10;4M")}, a.intent.feed); err != nil || len(parts) != 1 || string(parts[0].data) != "y" {
		t.Fatalf("same-read typing+click on passive leaked click: %+v, %v", parts, err)
	}
	if d.viewers[0] != a || d.vt.Width() != 120 {
		t.Fatalf("typing did not promote a")
	}
	nextPaint(t, a)
	nextPaint(t, b)
	if parts, err := d.inputParts(a, master, request{Op: "mouse", Data: []byte("\x1b[<0;10;4m")}, a.intent.feed); err != nil || len(parts) != 0 {
		t.Fatalf("trailing release from typing+click promotion leaked: %+v, %v", parts, err)
	}

	// Same-read focus-in + click on ALREADY-primary a preserves genuine click.
	if parts, err := d.inputParts(a, master, request{Op: "write", Data: []byte("\x1b[I\x1b[<0;10;4M")}, a.intent.feed); err != nil || len(parts) != 1 || !bytes.Equal(parts[0].data, []byte("\x1b[<0;10;4M")) {
		t.Fatalf("already-primary focus+click dropped: %+v, %v", parts, err)
	}
	if parts, err := d.inputParts(a, master, request{Op: "mouse", Data: []byte("\x1b[<0;10;4m")}, a.intent.feed); err != nil || len(parts) != 1 || !bytes.Equal(parts[0].data, []byte("\x1b[<0;10;4m")) {
		t.Fatalf("already-primary release dropped: %+v, %v", parts, err)
	}

	// 3. Promoted viewer while pending (mid-sync) drops mouse press and suppresses release.
	d.output([]byte(ansi.SetModeSynchronizedOutput + "updating"))
	nextPaint(t, a)
	if _, err := d.inputParts(b, master, request{Op: "write", Data: []byte("z")}, b.intent.feed); err != nil {
		t.Fatal(err)
	}
	if !b.pending {
		t.Fatal("expected b pending mid-sync")
	}
	if parts, err := d.inputParts(b, master, request{Op: "mouse", Data: []byte("\x1b[<0;5;5M")}, b.intent.feed); err != nil || len(parts) != 0 {
		t.Fatalf("pending viewer click leaked: %+v, %v", parts, err)
	}
	d.output([]byte(ansi.ResetModeSynchronizedOutput))
	nextPaint(t, b)
	if parts, err := d.inputParts(b, master, request{Op: "mouse", Data: []byte("\x1b[<0;5;5m")}, b.intent.feed); err != nil || len(parts) != 0 {
		t.Fatalf("orphan release after pending press leaked: %+v, %v", parts, err)
	}

	// 4. Stale in-flight X10 click from passive a must drop, not leak as user text or steal ownership.
	d.output([]byte("\x1b[?1002l\x1b[?1006l\x1b[?1000h"))
	nextPaint(t, b)
	if parts, err := d.inputParts(a, master, request{Op: "write", Data: []byte("\x1b[M !*")}, a.intent.feed); err != nil || len(parts) != 0 {
		t.Fatalf("stale passive X10 click leaked: %+v, %v", parts, err)
	}
	if d.viewers[0] != b {
		t.Fatal("stale passive X10 click stole ownership")
	}
}

func TestMouseFragmentedParsersAndDraftProtection(t *testing.T) {
	encodings := []struct {
		name     string
		modeSeq  string
		encoding ansi.DECMode
		events   [][]byte
	}{
		{
			name:     "sgr",
			modeSeq:  "\x1b[?1002h\x1b[?1006h",
			encoding: ansi.ModeMouseExtSgr,
			events: [][]byte{
				[]byte("\x1b[<0;10;5M"),
				[]byte("\x1b[<32;11;5M"),
				[]byte("\x1b[<0;11;5m"),
				[]byte("\x1b[<68;11;5M"),
			},
		},
		{
			name:     "x10",
			modeSeq:  "\x1b[?1000h",
			encoding: 0,
			events: [][]byte{
				[]byte("\x1b[M !*"),
				[]byte("\x1b[M \x7f\xc0"), // col 95 (DEL) + row 160 (>= 0x80)
				[]byte("\x1b[M`!*"),       // wheel up
				[]byte("\x1b[Mp!*"),       // Ctrl+wheel up
			},
		},
		{
			name:     "utf8",
			modeSeq:  "\x1b[?1002h\x1b[?1005h",
			encoding: ansi.DECMode(1005),
			events: [][]byte{
				[]byte("\x1b[M !*"),
				[]byte("\x1b[M \xc2\x84\xc3\x80"), // 2-byte UTF-8 coords
			},
		},
		{
			name:     "urxvt",
			modeSeq:  "\x1b[?1003h\x1b[?1015h",
			encoding: ansi.DECMode(1015),
			events: [][]byte{
				[]byte("\x1b[32;10;5M"),
				[]byte("\x1b[112;10;5M"),
			},
		},
	}

	for _, enc := range encodings {
		t.Run("splits-"+enc.name, func(t *testing.T) {
			for _, evt := range enc.events {
				// 1. End-to-end client terminalInput -> server display.inputParts across EVERY
				//    deterministic partition (including 1-byte chunks splitting ESC and CSI).
				for pIdx, parts := range deterministicPartitions(evt) {
					d := newDisplay(80, 24)
					v, err := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, nil)
					if err != nil {
						t.Fatal(err)
					}
					nextPaint(t, v)
					d.output([]byte(enc.modeSeq))
					for v.out.count > 0 {
						nextPaint(t, v)
					}

					in := terminalInput{localScroll: true, mouseRouting: true, rows: 24}
					var got []byte
					var sawNonMouse bool
					for _, chunk := range parts {
						if _, err := in.feed(chunk, func(req request) error {
							outParts, err := d.inputParts(v, nil, req, v.intent.feed)
							if err != nil {
								return err
							}
							for _, op := range outParts {
								if !op.mouse {
									sawNonMouse = true
								}
								got = append(got, op.data...)
							}
							return nil
						}); err != nil {
							t.Fatalf("e2e partition %d chunk %q: %v", pIdx, chunk, err)
						}
					}
					if sawNonMouse || !bytes.Equal(got, evt) || len(v.replyBuf) != 0 {
						t.Fatalf("e2e event %q partition %d: got=%q nonMouse=%v replyBuf=%q", evt, pIdx, got, sawNonMouse, v.replyBuf)
					}
					d.vt.Close()
				}

				// 2. Direct server Op:"write" splits from CSI onward (len >= 2).
				for split := 2; split <= len(evt); split++ {
					d := newDisplay(80, 24)
					v, err := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, nil)
					if err != nil {
						t.Fatal(err)
					}
					nextPaint(t, v)
					d.output([]byte(enc.modeSeq))
					for v.out.count > 0 {
						nextPaint(t, v)
					}
					var got []byte
					var sawNonMouse bool
					for _, chunk := range [][]byte{evt[:split], evt[split:]} {
						if len(chunk) == 0 {
							continue
						}
						outParts, err := d.inputParts(v, nil, request{Op: "write", Data: chunk}, v.intent.feed)
						if err != nil {
							t.Fatalf("direct split %d chunk %q: %v", split, chunk, err)
						}
						for _, op := range outParts {
							if !op.mouse {
								sawNonMouse = true
							}
							got = append(got, op.data...)
						}
					}
					if sawNonMouse || !bytes.Equal(got, evt) || len(v.replyBuf) != 0 {
						t.Fatalf("direct event %q split %d: got=%q nonMouse=%v replyBuf=%q", evt, split, got, sawNonMouse, v.replyBuf)
					}
					d.vt.Close()
				}
			}
		})
	}

	// Forged Op:"mouse" payloads must never write bytes or alter drafts.
	d := newDisplay(80, 24)
	defer d.vt.Close()
	v, err := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, nil)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, v)
	d.output([]byte("\x1b[?1002h\x1b[?1006h"))
	nextPaint(t, v)
	for _, forged := range [][]byte{
		nil,
		[]byte("ls\r"),
		[]byte("\r"),
		[]byte("\x03"),
		[]byte("\x1b[<0;10;5M\r"),
		[]byte("\x1b[<0;10;5Mextra"),
		[]byte("\x1b[<0;;5M"),
		[]byte("\x1b[<0;10;5;1M"),
		[]byte("\x1b[<999;10;5M"),
		[]byte("\x1b[<-1;10;5M"),
		[]byte("\x1b[<0;10;5M\x1b[<0;10;5m"),
		[]byte("\x1b[M\r\r\r"),
		[]byte("\x1b[10;10;5M"), // URXVT btn < 32
	} {
		if parts, err := d.inputParts(v, nil, request{Op: "mouse", Data: forged}, v.intent.feed); err != nil || len(parts) != 0 {
			t.Fatalf("forged Op:mouse %q was not rejected: parts=%+v err=%v", forged, parts, err)
		}
	}

	// Malformed mouse prefixes in Op:"write" must never swallow CR or subsequent focus-in.
	d.output([]byte("\x1b[?1006l\x1b[?1002l\x1b[?1000h")) // X10
	nextPaint(t, v)
	for _, bad := range [][]byte{
		[]byte("\x1b[M \r"),
		[]byte("\x1b[<0;10;\r"),
	} {
		var got []byte
		for i := range bad {
			parts, err := d.inputParts(v, nil, request{Op: "write", Data: bad[i : i+1]}, v.intent.feed)
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range parts {
				if p.mouse {
					t.Fatalf("malformed %q classified as mouse", bad)
				}
				got = append(got, p.data...)
			}
		}
		if !bytes.Equal(got, bad) {
			t.Fatalf("malformed %q lost bytes: got %q", bad, got)
		}
	}

	// Malformed UTF-8 mouse prefix followed by CR unwinds cleanly.
	d.output([]byte("\x1b[?1005h"))
	nextPaint(t, v)
	badUTF8 := []byte("\x1b[M \xc2\r")
	var gotUTF8 []byte
	for i := range badUTF8 {
		parts, err := d.inputParts(v, nil, request{Op: "write", Data: badUTF8[i : i+1]}, v.intent.feed)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range parts {
			gotUTF8 = append(gotUTF8, p.data...)
		}
	}
	if !bytes.Equal(gotUTF8, badUTF8) {
		t.Fatalf("malformed UTF-8 mouse lost bytes: got %q want %q", gotUTF8, badUTF8)
	}

	// Malformed mouse prefix immediately followed by focus-in must not swallow focus-in.
	{
		master, slave, err := pty.Open()
		if err != nil {
			t.Fatal(err)
		}
		defer master.Close()
		defer slave.Close()
		d2 := newDisplay(80, 24)
		defer d2.vt.Close()
		v1, err := d2.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, master)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, v1)
		v2, err := d2.join(nil, 2, request{Viewport: true, Cols: 60, Rows: 20}, master)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, v2)
		parts, err := d2.inputParts(v2, master, request{Op: "write", Data: []byte("\x1b[<0;10;\x1b[I")}, v2.intent.feed)
		if err != nil {
			t.Fatal(err)
		}
		var got []byte
		for _, p := range parts {
			got = append(got, p.data...)
		}
		if string(got) != "\x1b[<0;10;" || !v2.focused || d2.viewers[0] != v2 {
			t.Fatalf("malformed prefix swallowed focus-in: got=%q focused=%v owner=%v", got, v2.focused, d2.viewers[0] == v2)
		}
	}

	// Mouse part must never be written into the PTY while another client holds an open paste/escape sequence.
	{
		master, slave, err := pty.Open()
		if err != nil {
			t.Fatal(err)
		}
		defer master.Close()
		defer slave.Close()
		slaveFD := int(slave.Fd())
		if err := unix.SetNonblock(slaveFD, true); err != nil {
			t.Fatal(err)
		}
		sup := &supervisor{master: master, exited: make(chan struct{})}
		sup.noteViewerWrite([]byte("\x1b[200~open-paste"))
		if !sup.viewer.pendingSequence() {
			t.Fatal("expected pending bracketed paste")
		}
		if err := sup.writeViewerParts(&viewer{}, []inputPart{{data: []byte("\x1b[<0;10;5M"), mouse: true}}); err != nil {
			t.Fatal(err)
		}
		var probe [32]byte
		if n, rErr := unix.Read(slaveFD, probe[:]); n > 0 || rErr != unix.EAGAIN {
			t.Fatalf("mouse bytes leaked into open paste PTY: n=%d data=%q err=%v", n, probe[:max(0, n)], rErr)
		}
		if !sup.viewer.inPaste || !sup.viewer.hasDraft() || sup.inputSeq != 1 {
			t.Fatalf("mouse during open paste altered readiness: inPaste=%v draft=%v seq=%d", sup.viewer.inPaste, sup.viewer.hasDraft(), sup.inputSeq)
		}
	}

	// Web/Open noteViewerWriteMouse: fails closed mid-fragment, never corrupts clean state,
	// never clears real drafts, and rejects non-matching encodings.
	for pIdx, parts := range deterministicPartitions([]byte("\x1b[<0;10;5M")) {
		var s supervisor
		for i, ch := range parts {
			s.noteViewerWriteMouse(ch, ansi.ModeMouseButtonEvent, ansi.ModeMouseExtSgr)
			if i < len(parts)-1 && (!s.viewer.hasDraft() || s.inputSeq != 0) {
				t.Fatalf("mid-fragment SGR partition %d step %d: draft=%v seq=%d", pIdx, i, s.viewer.hasDraft(), s.inputSeq)
			}
		}
		if s.viewer.hasDraft() || s.inputSeq != 0 {
			t.Fatalf("completed SGR partition %d dirtied readiness: draft=%v seq=%d", pIdx, s.viewer.hasDraft(), s.inputSeq)
		}
	}
	var s supervisor
	s.noteViewerWrite([]byte("line\\"))
	s.noteViewerWriteMouse([]byte("\x1b[<0;10;5M"), ansi.ModeMouseButtonEvent, ansi.ModeMouseExtSgr)
	s.noteViewerWrite([]byte("\r"))
	if !s.viewer.hasDraft() {
		t.Fatal("mouse click bypassed trailing backslash draft continuation")
	}
	// Mismatched encoding on raw write MUST count as user input (not ignored).
	var s2 supervisor
	s2.noteViewerWriteMouse([]byte("\x1b[<0;10;5M"), ansi.ModeMouseNormal, 0)
	if !s2.viewer.hasDraft() || s2.inputSeq == 0 {
		t.Fatalf("mismatched SGR on X10 raw write was ignored: draft=%v seq=%d", s2.viewer.hasDraft(), s2.inputSeq)
	}
}

func runMouseHarness(logPath string) int {
	fd := int(os.Stdin.Fd())
	old, err := term.MakeRaw(fd)
	if err != nil {
		return 1
	}
	defer term.Restore(fd, old)

	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return 1
	}
	defer f.Close()

	_, _ = os.Stdout.WriteString("\x1b[?2004hREADY\r\n")
	var pending []byte
	var buf [4096]byte
	for {
		n, err := os.Stdin.Read(buf[:])
		if n > 0 {
			chunk := buf[:n]
			_, _ = f.WriteString(hex.EncodeToString(chunk) + "\n")
			_ = f.Sync()
			pending = append(pending, chunk...)
			for {
				idx := bytes.IndexAny(pending, "\r\n")
				if idx < 0 {
					break
				}
				line := string(pending[:idx])
				pending = pending[idx+1:]
				switch {
				case strings.Contains(line, "CMD:sgr-on"):
					_, _ = os.Stdout.WriteString("\x1b[?1002h\x1b[?1006hSGR-ON\r\n")
				case strings.Contains(line, "CMD:x10-on"):
					_, _ = os.Stdout.WriteString("\x1b[?1002l\x1b[?1006l\x1b[?1000hX10-ON\r\n")
				case strings.Contains(line, "CMD:mouse-off"):
					_, _ = os.Stdout.WriteString("\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1006lMOUSE-OFF\r\n")
				case strings.Contains(line, "CMD:lines"):
					var out bytes.Buffer
					for i := 1; i <= 50; i++ {
						fmt.Fprintf(&out, "hist-%02d\r\n", i)
					}
					out.WriteString("LINES-DONE\r\n")
					_, _ = os.Stdout.Write(out.Bytes())
				case strings.Contains(line, "CMD:quit"):
					return 0
				}
			}
			if len(pending) > 2048 {
				pending = pending[len(pending)-512:]
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return 0
			}
			return 1
		}
	}
}

func runForgedMouseClient(id, runID string) int {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dir, err := runtimeDir(false)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	rawConn, rep, err := connectReply(ctx, dir, request{Op: "tty", ID: id, RunID: runID, Cols: 80, Rows: 24, Viewport: true, Mouse: true})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	c := newClient(ctx, rawConn, true, rep.Viewport)
	c.mouseRouting = rep.Mouse
	defer c.Close()
	if err := c.mutate(request{Op: "mouse", Data: []byte("FORGED-WRITE\r")}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Print("FORGED-ACK")
	return 0
}

func TestMousePTYReadinessAndAppWheelEndToEnd(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	spec := isolate(t)
	logPath := filepath.Join(t.TempDir(), "mouse.hex")
	spec.Argv = []string{exe, "mouse-harness", logPath}
	inst := start(t, spec)
	t.Cleanup(func() { _ = Stop(context.Background(), inst.ID, inst.RunID) })

	primaryCmd, primaryTTY := launchViewer(t, inst, "TERM_PROGRAM=rex", "OSC7577_TOKEN=")
	initOut := until(t, primaryTTY, "READY")
	if hasAnyMouseEnable([]byte(initOut)) {
		t.Fatalf("primary attach forced mouse reporting: %q", initOut)
	}
	passiveCmd, passiveTTY := launchViewer(t, inst, "TERM_PROGRAM=tern", "OSC7577_TOKEN=")
	passiveInit := until(t, passiveTTY, "READY")
	if hasAnyMouseEnable([]byte(passiveInit)) {
		t.Fatalf("passive attach forced mouse reporting: %q", passiveInit)
	}
	defer func() {
		_, _ = primaryTTY.Write([]byte{0x1d})
		_, _ = passiveTTY.Write([]byte{0x1d})
		drainViewer(t, primaryCmd, primaryTTY, true)
		drainViewer(t, passiveCmd, passiveTTY, true)
	}()

	eventually(t, func() bool {
		st, err := Readiness(t.Context(), inst.ID, inst.RunID)
		return err == nil && st.PTYReady() && !st.UnsubmittedDraft
	})

	// Harness enables ?1002h + ?1006h via guarded SendReady.
	st, err := Readiness(t.Context(), inst.ID, inst.RunID)
	if err != nil {
		t.Fatal(err)
	}
	seq, err := SendReady(t.Context(), inst.ID, inst.RunID, "CMD:sgr-on", st.InputSeq)
	if err != nil {
		t.Fatalf("SendReady sgr-on: %v", err)
	}
	if got := until(t, primaryTTY, "SGR-ON"); !strings.Contains(got, "\x1b[?1002h\x1b[?1006h") {
		t.Fatalf("primary did not receive harness mouse mode: %q", got)
	}
	if got := until(t, passiveTTY, "SGR-ON"); hasAnyMouseEnable([]byte(got)) {
		t.Fatalf("passive viewer received harness mouse mode: %q", got)
	}

	// Send genuine TUI click, drag, release, and Ctrl+wheel + Shift+wheel from primary viewer.
	events := []string{
		"\x1b[<0;12;5M",
		"\x1b[<32;14;5M",
		"\x1b[<0;14;5m",
		"\x1b[<80;14;5M", // Ctrl+wheel up
		"\x1b[<68;14;5M", // Shift+wheel up
	}
	for _, ev := range events {
		_, _ = primaryTTY.WriteString(ev)
	}
	eventually(t, func() bool {
		raw := readCapturedHex(t, logPath)
		for _, ev := range events {
			if !bytes.Contains(raw, []byte(ev)) {
				return false
			}
		}
		return true
	})

	// Mouse traffic MUST NOT corrupt readiness or bump InputSeq; SendReady must still succeed.
	st, err = Readiness(t.Context(), inst.ID, inst.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if st.UnsubmittedDraft || st.InputSeq != seq {
		t.Fatalf("mouse traffic corrupted readiness: got draft=%v seq=%d, want draft=false seq=%d", st.UnsubmittedDraft, st.InputSeq, seq)
	}

	// Real draft typed on primary + mouse traffic + forged Op:"mouse" over direct socket
	// must NEVER clear the draft or inject forged bytes.
	_, _ = primaryTTY.WriteString("real-draft")
	eventually(t, func() bool {
		st, err := Readiness(t.Context(), inst.ID, inst.RunID)
		return err == nil && st.UnsubmittedDraft && st.InputSeq > seq
	})
	draftSeq := func() uint64 {
		st, err := Readiness(t.Context(), inst.ID, inst.RunID)
		if err != nil {
			t.Fatal(err)
		}
		return st.InputSeq
	}()
	_, _ = primaryTTY.WriteString("\x1b[<0;10;5M\x1b[<0;10;5m")

	// Direct forged Op:"mouse" attempt from a real verified foreground PTY viewer.
	forgedCmd, forgedTTY := launchViewerArgs(t, []string{"forged-mouse", inst.ID, inst.RunID})
	forgedOut := drainViewer(t, forgedCmd, forgedTTY, true)
	if !strings.Contains(forgedOut, "FORGED-ACK") {
		t.Fatalf("forged-mouse helper did not complete cleanly: %q", forgedOut)
	}

	st, err = Readiness(t.Context(), inst.ID, inst.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if !st.UnsubmittedDraft || st.InputSeq != draftSeq {
		t.Fatalf("mouse/forged op disturbed real draft: %+v (want draft=true seq=%d)", st, draftSeq)
	}
	if _, err := SendReady(t.Context(), inst.ID, inst.RunID, "must-block", st.InputSeq); !errors.Is(err, ErrNotReady) {
		t.Fatalf("SendReady bypassed real draft: %v", err)
	}
	if bytes.Contains(readCapturedHex(t, logPath), []byte("FORGED-WRITE")) {
		t.Fatal("forged Op:mouse wrote bytes to PTY")
	}

	// Submit real draft, then switch harness to X10 (?1000h without ?1006h) and verify fragmented X10 click.
	_, _ = primaryTTY.WriteString("\r")
	eventually(t, func() bool {
		st, err := Readiness(t.Context(), inst.ID, inst.RunID)
		return err == nil && !st.UnsubmittedDraft
	})
	st, err = Readiness(t.Context(), inst.ID, inst.RunID)
	if err != nil {
		t.Fatal(err)
	}
	seq, err = SendReady(t.Context(), inst.ID, inst.RunID, "CMD:x10-on", st.InputSeq)
	if err != nil {
		t.Fatal(err)
	}
	until(t, primaryTTY, "X10-ON")
	_, _ = primaryTTY.WriteString("\x1b[M ")
	time.Sleep(15 * time.Millisecond)
	_, _ = primaryTTY.WriteString("!*")
	eventually(t, func() bool {
		return bytes.Contains(readCapturedHex(t, logPath), []byte("\x1b[M !*"))
	})
	st, err = Readiness(t.Context(), inst.ID, inst.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if st.UnsubmittedDraft || st.InputSeq != seq {
		t.Fatalf("fragmented X10 click dirtied readiness: draft=%v seq=%d want false/%d", st.UnsubmittedDraft, st.InputSeq, seq)
	}
}

func TestMouseRealTmuxSelectionAndAppTracking(t *testing.T) {
	tmuxPath, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}
	sockDir, err := os.MkdirTemp("/tmp", "ax-tm-mouse-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "s")
	t.Cleanup(func() {
		_ = exec.Command(tmuxPath, "-S", sock, "kill-server").Run()
	})

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	spec := isolate(t)
	logPath := filepath.Join(t.TempDir(), "tmux-mouse.hex")
	spec.Cols, spec.Rows = 120, 30
	spec.Argv = []string{exe, "mouse-harness", logPath}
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

	tmuxOut("-f", "/dev/null", "new-session", "-d", "-x", "120", "-y", "30", "-s", "m", os.Args[0], "viewer", inst.ID, inst.RunID)
	tmuxOut("set-option", "-g", "mouse", "on")
	tmuxOut("set-option", "-g", "focus-events", "on")

	attach := exec.CommandContext(t.Context(), tmuxPath, "-S", sock, "attach-session", "-t", "m")
	attach.Env = cleanEnv
	clientTTY, err := pty.StartWithSize(attach, &pty.Winsize{Cols: 120, Rows: 31})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = clientTTY.Close()
		_ = attach.Process.Kill()
		_ = attach.Wait()
	})
	go io.Copy(io.Discard, clientTTY)

	flags := func() string {
		t.Helper()
		return strings.TrimSpace(tmuxOut("display-message", "-p", "-t", "m:0.0", "#{mouse_any_flag}:#{mouse_sgr_flag}:#{pane_in_mode}"))
	}

	eventually(t, func() bool {
		return strings.TrimSpace(tmuxOut("list-clients")) != "" &&
			strings.Contains(tmuxOut("capture-pane", "-p", "-t", "m:0.0"), "READY")
	})

	// 1. Default non-tracking harness: mouse_any_flag == 0 and mouse_sgr_flag == 0.
	if got := flags(); got != "0:0:0" {
		t.Fatalf("non-tracking harness forced tmux mouse flags: got %q want 0:0:0", got)
	}
	// Plain mouse drag on tmux client enters native tmux copy-mode and copies text on release.
	// Drag cols 1..6 so "READY" (cols 1..5) is covered under both emacs (end-exclusive) and vi mode-keys.
	_, _ = clientTTY.WriteString("\x1b[<0;1;1M\x1b[<32;6;1M")
	eventually(t, func() bool {
		return flags() == "0:0:1"
	})
	_, _ = clientTTY.WriteString("\x1b[<0;6;1m")
	eventually(t, func() bool {
		return flags() == "0:0:0" && strings.Contains(tmuxOut("show-buffer"), "READY")
	})
	nextIndependentDrag := time.Now().Add(350 * time.Millisecond)

	// 2. Populate scrollback and enter AX Shift-PageUp scrollback: mouse_any_flag stays 0!
	if err := Send(t.Context(), inst.ID, inst.RunID, "CMD:lines", true, false); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		return strings.Contains(tmuxOut("capture-pane", "-p", "-t", "m:0.0"), "LINES-DONE")
	})
	tmuxOut("send-keys", "-t", "m:0.0", "S-PPage")
	eventually(t, func() bool {
		return strings.Contains(tmuxOut("capture-pane", "-p", "-t", "m:0.0"), "hist-01")
	})
	if got := flags(); got != "0:0:0" {
		t.Fatalf("AX scrollback forced tmux mouse flags: got %q want 0:0:0", got)
	}
	tmuxOut("send-keys", "-t", "m:0.0", "S-End")
	eventually(t, func() bool {
		return strings.Contains(tmuxOut("capture-pane", "-p", "-t", "m:0.0"), "LINES-DONE")
	})

	// 3. Explicit per-terminal opt-in capture via Ctrl-s w enables wheelMode, then Ctrl-s w disables it.
	tmuxOut("send-keys", "-t", "m:0.0", "C-s", "w")
	eventually(t, func() bool {
		return flags() == "1:1:0"
	})
	_, _ = clientTTY.WriteString("\x1b[<64;10;5M")
	eventually(t, func() bool {
		return !strings.Contains(tmuxOut("capture-pane", "-p", "-t", "m:0.0"), "LINES-DONE")
	})
	_, _ = clientTTY.WriteString("\x1b[<65;10;5M")
	eventually(t, func() bool {
		return strings.Contains(tmuxOut("capture-pane", "-p", "-t", "m:0.0"), "LINES-DONE")
	})
	tmuxOut("send-keys", "-t", "m:0.0", "C-s", "w")
	eventually(t, func() bool {
		return flags() == "0:0:0"
	})

	// 4. Harness enables ?1002h + ?1006h: mirrored on live foreground tmux pane,
	// genuine click + drag + Shift+wheel reach harness PTY, and OFF on passive demotion!
	if err := Send(t.Context(), inst.ID, inst.RunID, "CMD:sgr-on", true, false); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		return flags() == "1:1:0"
	})
	time.Sleep(time.Until(nextIndependentDrag))
	_, _ = clientTTY.WriteString("\x1b[<0;15;5M\x1b[<32;18;5M\x1b[<0;18;5m\x1b[<68;18;5M")
	eventually(t, func() bool {
		raw := readCapturedHex(t, logPath)
		return bytes.Contains(raw, []byte("\x1b[<0;15;5M")) &&
			bytes.Contains(raw, []byte("\x1b[<32;18;5M")) &&
			bytes.Contains(raw, []byte("\x1b[<68;18;5M"))
	})

	// Second physical viewer joins passively: focus-in alone must NOT demote tmux;
	// typing on Rex promotes Rex -> tmux pane is demoted and gets mouse OFF!
	rexCmd, rexTTY := launchViewer(t, inst, "TERM_PROGRAM=rex", "OSC7577_TOKEN=")
	defer func() {
		_, _ = rexTTY.Write([]byte{0x1d})
		drainViewer(t, rexCmd, rexTTY, true)
	}()
	until(t, rexTTY, "SGR-ON")
	_, _ = rexTTY.WriteString("\x1b[I")
	time.Sleep(100 * time.Millisecond)
	if got := flags(); got != "1:1:0" {
		t.Fatalf("focus-in on passive viewer demoted tmux mouse flags: got %q want 1:1:0", got)
	}
	_, _ = rexTTY.WriteString("\r")
	eventually(t, func() bool {
		return flags() == "0:0:0"
	})
	// Focus-in alone keeps tmux passive; typing in tmux pane restores ?1002h + ?1006h.
	_, _ = clientTTY.WriteString("\x1b[O\x1b[I")
	time.Sleep(100 * time.Millisecond)
	if got := flags(); got != "0:0:0" {
		t.Fatalf("focus-in alone restored tmux mouse flags: got %q want 0:0:0", got)
	}
	_, _ = clientTTY.WriteString("\r")
	eventually(t, func() bool {
		return flags() == "1:1:0"
	})

	// 5. Harness switches to X10 (?1000h without ?1006h): mouse_any_flag == 1, mouse_sgr_flag == 0.
	if err := Send(t.Context(), inst.ID, inst.RunID, "CMD:x10-on", true, false); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		return flags() == "1:0:0"
	})

	// 6. Harness turns mouse off: mouse_any_flag == 0, mouse_sgr_flag == 0.
	if err := Send(t.Context(), inst.ID, inst.RunID, "CMD:mouse-off", true, false); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		return flags() == "0:0:0"
	})

	_ = Send(t.Context(), inst.ID, inst.RunID, "CMD:quit", true, false)
}

func TestMousePreservedAfterStandaloneEscape(t *testing.T) {
	newPipeHarness := func(t *testing.T) (*display, *supervisor, func() []byte) {
		t.Helper()
		pipeR, pipeW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = pipeR.Close()
			_ = pipeW.Close()
		})
		readFD := int(pipeR.Fd())
		if err := unix.SetNonblock(readFD, true); err != nil {
			t.Fatal(err)
		}
		d := newDisplay(80, 24)
		t.Cleanup(func() { _ = d.vt.Close() })
		sup := &supervisor{master: pipeW, display: d, exited: make(chan struct{})}
		drain := func() []byte {
			var out []byte
			var buf [1024]byte
			for {
				n, err := unix.Read(readFD, buf[:])
				if n > 0 {
					out = append(out, buf[:n]...)
				}
				if err == unix.EINTR {
					continue
				}
				break
			}
			return out
		}
		return d, sup, drain
	}

	deliver := func(t *testing.T, d *display, sup *supervisor, v *viewer, req request) []inputPart {
		t.Helper()
		parts, err := d.inputParts(v, nil, req, v.intent.feedComplete)
		if err != nil {
			t.Fatalf("inputParts(%+v): %v", req, err)
		}
		if err := sup.writeViewerParts(v, parts); err != nil {
			t.Fatalf("writeViewerParts(%+v): %v", req, err)
		}
		return parts
	}

	t.Run("standalone-esc-preserves-sgr-and-x10-mouse", func(t *testing.T) {
		d, sup, drain := newPipeHarness(t)
		v, err := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, nil)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, v)
		d.output([]byte("\x1b[?1003h\x1b[?1006h"))
		nextPaint(t, v)

		// 1. Standalone Escape (exact 1-byte write flushed after 75ms in attachTerminal).
		parts := deliver(t, d, sup, v, request{Op: "write", Data: []byte{0x1b}})
		if got := drain(); !bytes.Equal(got, []byte{0x1b}) {
			t.Fatalf("standalone ESC swallowed or altered: got %q", got)
		}
		if len(parts) != 1 || !parts[0].user {
			t.Fatalf("standalone ESC not marked user input: %+v", parts)
		}
		if sup.viewer.pendingSequence() || len(sup.viewer.escBuf) != 0 || len(v.intent.escBuf) != 0 {
			t.Fatalf("standalone ESC left pending escape state: pending=%v supEsc=%q intentEsc=%q",
				sup.viewer.pendingSequence(), sup.viewer.escBuf, v.intent.escBuf)
		}
		if !sup.viewer.hasDraft() || sup.viewer.lastUserByte != 0x1b || sup.inputSeq != 1 {
			t.Fatalf("standalone ESC readiness state wrong: draft=%v last=%#x seq=%d",
				sup.viewer.hasDraft(), sup.viewer.lastUserByte, sup.inputSeq)
		}

		// Enabled SGR mouse click, drag, hover, release, and wheel all work immediately after ESC.
		for _, ev := range [][]byte{
			[]byte("\x1b[<0;10;5M"),
			[]byte("\x1b[<32;11;5M"),
			[]byte("\x1b[<35;12;5M"),
			[]byte("\x1b[<0;11;5m"),
			[]byte("\x1b[<64;10;5M"),
		} {
			deliver(t, d, sup, v, request{Op: "mouse", Data: ev})
			if got := drain(); !bytes.Equal(got, ev) {
				t.Fatalf("mouse event %q blocked after standalone ESC: got %q", ev, got)
			}
		}
		if sup.inputSeq != 1 {
			t.Fatalf("mouse events altered inputSeq: got %d want 1", sup.inputSeq)
		}

		// Direct d.inputParts(..., v.intent.feed) also flushes standalone ESC cleanly.
		feedParts, err := d.inputParts(v, nil, request{Op: "write", Data: []byte{0x1b}}, v.intent.feed)
		if err != nil || len(feedParts) != 1 || !feedParts[0].user || !feedParts[0].flushEsc || len(v.intent.escBuf) != 0 {
			t.Fatalf("direct v.intent.feed standalone ESC failed: parts=%+v escBuf=%q err=%v", feedParts, v.intent.escBuf, err)
		}
		if err := sup.writeViewerParts(v, feedParts); err != nil {
			t.Fatal(err)
		}
		_ = drain()

		// 2. Repeated standalone ESC + Ctrl-s ESC must still preserve mouse.
		deliver(t, d, sup, v, request{Op: "write", Data: []byte{0x1b}})
		deliver(t, d, sup, v, request{Op: "write", Data: []byte{0x1b}})
		deliver(t, d, sup, v, request{Op: "write", Data: []byte{0x13, 0x1b}})
		if got := drain(); !bytes.Equal(got, []byte{0x1b, 0x1b, 0x13, 0x1b}) {
			t.Fatalf("repeated ESC / Ctrl-s ESC altered: got %q", got)
		}
		deliver(t, d, sup, v, request{Op: "mouse", Data: []byte("\x1b[<0;20;8M")})
		if got := drain(); !bytes.Equal(got, []byte("\x1b[<0;20;8M")) {
			t.Fatalf("mouse blocked after repeated ESC / Ctrl-s ESC: got %q", got)
		}

		// 3. Same-read ESC immediately followed by SGR mouse through terminalInput.feed.
		in := terminalInput{localScroll: true, mouseRouting: true, rows: 24}
		if _, err := in.feed([]byte("\x1b\x1b[<0;15;6M"), func(req request) error {
			deliver(t, d, sup, v, req)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if got := drain(); !bytes.Equal(got, []byte("\x1b\x1b[<0;15;6M")) {
			t.Fatalf("same-read ESC+SGR click lost bytes: got %q", got)
		}

		// 4. Same-read ESC immediately followed by X10 mouse click when harness uses X10.
		d.output([]byte("\x1b[?1003l\x1b[?1006l\x1b[?1000h"))
		nextPaint(t, v)
		deliver(t, d, sup, v, request{Op: "write", Data: []byte("\x1b\x1b[M !*")})
		if got := drain(); !bytes.Equal(got, []byte("\x1b\x1b[M !*")) {
			t.Fatalf("same-read ESC+X10 click lost bytes: got %q", got)
		}
	})

	t.Run("esc-draft-alt-enter-and-anti-spoofing", func(t *testing.T) {
		d, sup, drain := newPipeHarness(t)
		v, err := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, nil)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, v)
		d.output([]byte("\x1b[?1002h\x1b[?1006h"))
		nextPaint(t, v)

		// Split Alt+Enter / ESC then Enter keeps draft protection active until a plain Enter.
		deliver(t, d, sup, v, request{Op: "write", Data: []byte{0x1b}})
		if !sup.viewer.hasDraft() {
			t.Fatal("standalone ESC did not mark draft")
		}
		deliver(t, d, sup, v, request{Op: "write", Data: []byte{'\r'}})
		if !sup.viewer.hasDraft() {
			t.Fatal("ESC followed by CR bypassed Alt+Enter draft protection")
		}
		deliver(t, d, sup, v, request{Op: "write", Data: []byte{'\r'}})
		if sup.viewer.hasDraft() {
			t.Fatal("subsequent plain CR did not clear draft")
		}
		_ = drain()

		// Standalone ESC followed by literal "[I" must not spoof focus-in reply.
		seqBefore := sup.inputSeq
		v.focused = false
		deliver(t, d, sup, v, request{Op: "write", Data: []byte{0x1b}})
		deliver(t, d, sup, v, request{Op: "write", Data: []byte("[I")})
		if got := drain(); !bytes.Equal(got, []byte("\x1b[I")) {
			t.Fatalf("ESC + literal [I lost bytes: got %q", got)
		}
		if v.focused || !sup.viewer.hasDraft() || sup.inputSeq != seqBefore+2 {
			t.Fatalf("ESC + literal [I spoofed protocol reply: focused=%v draft=%v seq=%d want=%d",
				v.focused, sup.viewer.hasDraft(), sup.inputSeq, seqBefore+2)
		}

		// Malformed escape prefix before focus-in must not leave pending escBuf blocking mouse.
		deliver(t, d, sup, v, request{Op: "write", Data: []byte("\x1b[?62;1\x1b[I")})
		_ = drain()
		if sup.viewer.pendingSequence() || len(sup.viewer.escBuf) != 0 {
			t.Fatalf("malformed prefix before focus-in stuck escBuf=%q", sup.viewer.escBuf)
		}
		deliver(t, d, sup, v, request{Op: "mouse", Data: []byte("\x1b[<0;8;4M")})
		if got := drain(); !bytes.Equal(got, []byte("\x1b[<0;8;4M")) {
			t.Fatalf("mouse blocked after malformed prefix + focus-in: got %q", got)
		}

		// Open bracketed paste ending in ESC still blocks mouse splicing until paste end.
		deliver(t, d, sup, v, request{Op: "write", Data: []byte("\x1b[200~hello\x1b")})
		_ = drain()
		if !sup.viewer.inPaste || !sup.viewer.pendingSequence() {
			t.Fatalf("open bracketed paste did not stay pending: inPaste=%v pending=%v",
				sup.viewer.inPaste, sup.viewer.pendingSequence())
		}
		deliver(t, d, sup, v, request{Op: "mouse", Data: []byte("\x1b[<0;9;4M")})
		if got := drain(); len(got) != 0 {
			t.Fatalf("mouse leaked into open bracketed paste: got %q", got)
		}
		deliver(t, d, sup, v, request{Op: "write", Data: []byte("[201~")})
		_ = drain()
		if sup.viewer.inPaste || sup.viewer.pendingSequence() {
			t.Fatalf("paste end did not clear pending state: inPaste=%v pending=%v",
				sup.viewer.inPaste, sup.viewer.pendingSequence())
		}
		deliver(t, d, sup, v, request{Op: "mouse", Data: []byte("\x1b[<0;9;4M")})
		if got := drain(); !bytes.Equal(got, []byte("\x1b[<0;9;4M")) {
			t.Fatalf("mouse stayed blocked after paste end: got %q", got)
		}

		// Raw non-viewport split ESC (e.g., Web/Open splitting "\x1b" + "[200~") still fails closed.
		sup.noteViewerWrite([]byte{0x1b})
		if !sup.viewer.pendingSequence() {
			t.Fatal("raw non-viewport ESC failed to stay fail-closed")
		}
		deliver(t, d, sup, v, request{Op: "mouse", Data: []byte("\x1b[<0;9;4M")})
		if got := drain(); len(got) != 0 {
			t.Fatalf("mouse spliced after raw non-viewport split ESC: got %q", got)
		}
		sup.noteViewerWrite([]byte("[24;1R"))
		if sup.viewer.pendingSequence() {
			t.Fatal("completed raw split protocol reply did not clear pendingSequence")
		}
	})

	t.Run("esc-exits-history-and-promotes-passive", func(t *testing.T) {
		d, sup, drain := newPipeHarness(t)
		v1, err := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, nil)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, v1)
		v2, err := d.join(nil, 2, request{Viewport: true, Cols: 80, Rows: 24}, nil)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, v2)

		var lines bytes.Buffer
		for i := range 40 {
			fmt.Fprintf(&lines, "line-%02d\r\n", i)
		}
		lines.WriteString("\x1b[?1003h\x1b[?1006h")
		d.output(lines.Bytes())
		nextPaint(t, v1)
		for v2.out.count > 0 {
			nextPaint(t, v2)
		}

		// Scroll v1 into local history; plain PageUp stays non-meaningful, standalone ESC exits history.
		d.scroll(v1, 10)
		if v1.history == nil {
			t.Fatal("expected v1 in local history")
		}
		nextPaint(t, v1)

		parts := deliver(t, d, sup, v1, request{Op: "write", Data: []byte("\x1b[5~")})
		if len(parts) != 1 || parts[0].user || v1.history == nil {
			t.Fatalf("plain PageUp unexpectedly exited history or marked user: parts=%+v hist=%v", parts, v1.history != nil)
		}
		_ = drain()

		parts = deliver(t, d, sup, v1, request{Op: "write", Data: []byte{0x1b}})
		if got := drain(); !bytes.Equal(got, []byte{0x1b}) {
			t.Fatalf("ESC in history was not delivered to PTY: got %q", got)
		}
		if len(parts) != 1 || !parts[0].user || v1.history != nil {
			t.Fatalf("standalone ESC did not exit history cleanly: parts=%+v hist=%v", parts, v1.history != nil)
		}
		if frame := nextPaint(t, v1); !bytes.Contains(frame, []byte("\x1b[?1003h\x1b[?1006h")) {
			t.Fatalf("returning live via ESC did not restore mouse mode: %q", frame)
		}
		deliver(t, d, sup, v1, request{Op: "mouse", Data: []byte("\x1b[<35;12;6M")})
		if got := drain(); !bytes.Equal(got, []byte("\x1b[<35;12;6M")) {
			t.Fatalf("hover motion blocked after ESC exited history: got %q", got)
		}

		// Standalone ESC on passive v2 promotes v2 to primary and preserves subsequent mouse.
		parts = deliver(t, d, sup, v2, request{Op: "write", Data: []byte{0x1b}})
		if got := drain(); !bytes.Equal(got, []byte{0x1b}) {
			t.Fatalf("ESC on passive viewer was not delivered: got %q", got)
		}
		if len(parts) != 1 || !parts[0].user || d.viewers[0] != v2 {
			t.Fatalf("standalone ESC on passive viewer did not promote: parts=%+v owner=%v", parts, d.viewers[0] == v2)
		}
		nextPaint(t, v2)
		deliver(t, d, sup, v2, request{Op: "mouse", Data: []byte("\x1b[<0;14;7M")})
		if got := drain(); !bytes.Equal(got, []byte("\x1b[<0;14;7M")) {
			t.Fatalf("mouse blocked after ESC promoted passive viewer: got %q", got)
		}
	})
}

func TestMouseDropReleaseClearedOnSuppressedRelease(t *testing.T) {
	setup := func(t *testing.T, modeSeq string) (*display, *viewer, *viewer) {
		t.Helper()
		d := newDisplay(80, 24)
		t.Cleanup(func() { _ = d.vt.Close() })
		v1, err := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, nil)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, v1)
		v2, err := d.join(nil, 2, request{Viewport: true, Cols: 80, Rows: 24}, nil)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, v2)
		var lines bytes.Buffer
		for i := range 40 {
			fmt.Fprintf(&lines, "row-%02d\r\n", i)
		}
		lines.WriteString(modeSeq)
		d.output(lines.Bytes())
		nextPaint(t, v1)
		for v2.out.count > 0 {
			nextPaint(t, v2)
		}
		return d, v1, v2
	}

	t.Run("history-click-release-restores-1003h-hover", func(t *testing.T) {
		d, v1, _ := setup(t, "\x1b[?1003h\x1b[?1006h")
		d.toggleWheelCapture(v1)
		d.scroll(v1, 10)
		if v1.history == nil {
			t.Fatal("expected v1 in local history")
		}
		nextPaint(t, v1)

		// Click and release while in local history.
		if parts, err := d.inputParts(v1, nil, request{Op: "mouse", Data: []byte("\x1b[<0;10;5M")}, v1.intent.feed); err != nil || len(parts) != 0 {
			t.Fatalf("history press leaked: %+v, %v", parts, err)
		}
		if !v1.dropRelease {
			t.Fatal("expected dropRelease set on history press")
		}
		if parts, err := d.inputParts(v1, nil, request{Op: "mouse", Data: []byte("\x1b[<0;10;5m")}, v1.intent.feed); err != nil || len(parts) != 0 {
			t.Fatalf("history release leaked: %+v, %v", parts, err)
		}
		if v1.dropRelease {
			t.Fatal("history release did not clear dropRelease")
		}

		// Return live -> ?1003h hover motion must immediately reach harness.
		d.scroll(v1, 0)
		nextPaint(t, v1)
		hover := []byte("\x1b[<35;12;6M")
		parts, err := d.inputParts(v1, nil, request{Op: "mouse", Data: hover}, v1.intent.feed)
		if err != nil || len(parts) != 1 || !parts[0].mouse || !bytes.Equal(parts[0].data, hover) {
			t.Fatalf("?1003h hover blocked after history click+release: parts=%+v err=%v", parts, err)
		}
	})

	t.Run("history-held-press-still-drops-orphan-drag-and-release", func(t *testing.T) {
		d, v1, _ := setup(t, "\x1b[?1003h\x1b[?1006h")
		d.toggleWheelCapture(v1)
		d.scroll(v1, 10)
		nextPaint(t, v1)

		// Press in history without releasing before returning live.
		if parts, err := d.inputParts(v1, nil, request{Op: "mouse", Data: []byte("\x1b[<0;10;5M")}, v1.intent.feed); err != nil || len(parts) != 0 {
			t.Fatalf("history press leaked: %+v, %v", parts, err)
		}
		d.scroll(v1, 0)
		nextPaint(t, v1)
		if parts, err := d.inputParts(v1, nil, request{Op: "mouse", Data: []byte("\x1b[<32;11;5M")}, v1.intent.feed); err != nil || len(parts) != 0 {
			t.Fatalf("orphan drag after history press leaked: %+v, %v", parts, err)
		}
		if parts, err := d.inputParts(v1, nil, request{Op: "mouse", Data: []byte("\x1b[<0;11;5m")}, v1.intent.feed); err != nil || len(parts) != 0 {
			t.Fatalf("orphan release after history press leaked: %+v, %v", parts, err)
		}
		hover := []byte("\x1b[<35;12;5M")
		parts, err := d.inputParts(v1, nil, request{Op: "mouse", Data: hover}, v1.intent.feed)
		if err != nil || len(parts) != 1 || !parts[0].mouse || !bytes.Equal(parts[0].data, hover) {
			t.Fatalf("hover blocked after orphan release cleared dropRelease: parts=%+v err=%v", parts, err)
		}
	})

	t.Run("pending-sync-click-release-restores-1003h-hover", func(t *testing.T) {
		d, v1, v2 := setup(t, "\x1b[?1003h\x1b[?1006h")
		d.output([]byte(ansi.SetModeSynchronizedOutput + "updating"))
		nextPaint(t, v1)
		if _, err := d.inputParts(v2, nil, request{Op: "write", Data: []byte("x")}, v2.intent.feed); err != nil {
			t.Fatal(err)
		}
		if !v2.pending {
			t.Fatal("expected v2 pending mid-sync")
		}
		if parts, err := d.inputParts(v2, nil, request{Op: "mouse", Data: []byte("\x1b[<0;5;5M")}, v2.intent.feed); err != nil || len(parts) != 0 {
			t.Fatalf("pending press leaked: %+v, %v", parts, err)
		}
		if parts, err := d.inputParts(v2, nil, request{Op: "mouse", Data: []byte("\x1b[<0;5;5m")}, v2.intent.feed); err != nil || len(parts) != 0 {
			t.Fatalf("pending release leaked: %+v, %v", parts, err)
		}
		if v2.dropRelease {
			t.Fatal("pending release did not clear dropRelease")
		}
		d.output([]byte(ansi.ResetModeSynchronizedOutput))
		nextPaint(t, v2)
		hover := []byte("\x1b[<35;8;8M")
		parts, err := d.inputParts(v2, nil, request{Op: "mouse", Data: hover}, v2.intent.feed)
		if err != nil || len(parts) != 1 || !parts[0].mouse || !bytes.Equal(parts[0].data, hover) {
			t.Fatalf("hover blocked after pending press+release: parts=%+v err=%v", parts, err)
		}
	})

	t.Run("promoted-same-read-click-release-restores-1003h-hover", func(t *testing.T) {
		d, _, v2 := setup(t, "\x1b[?1003h\x1b[?1006h")
		if parts, err := d.inputParts(v2, nil, request{Op: "write", Data: []byte("x\x1b[<0;10;4M\x1b[<0;10;4m")}, v2.intent.feed); err != nil || len(parts) != 1 || string(parts[0].data) != "x" {
			t.Fatalf("promoted same-read click+release leaked: %+v, %v", parts, err)
		}
		if d.viewers[0] != v2 || v2.dropRelease {
			t.Fatalf("promoted same-read release left dropRelease=%v owner=%v", v2.dropRelease, d.viewers[0] == v2)
		}
		nextPaint(t, v2)
		hover := []byte("\x1b[<35;11;4M")
		parts, err := d.inputParts(v2, nil, request{Op: "mouse", Data: hover}, v2.intent.feed)
		if err != nil || len(parts) != 1 || !parts[0].mouse || !bytes.Equal(parts[0].data, hover) {
			t.Fatalf("hover blocked after promoted same-read press+release: parts=%+v err=%v", parts, err)
		}
	})

	t.Run("encoding-mismatch-and-passive-release-clears-dropRelease", func(t *testing.T) {
		d, v1, v2 := setup(t, "\x1b[?1003h") // X10 any-event motion (encoding 0)
		d.toggleWheelCapture(v2)
		nextPaint(t, v2)
		// Passive SGR left-click drops press and sets dropRelease without stealing ownership;
		// typing promotes v2 and in-flight SGR release arrives after promotion.
		if parts, err := d.inputParts(v2, nil, request{Op: "mouse", Data: []byte("\x1b[<0;10;5M")}, v2.intent.feed); err != nil || len(parts) != 0 {
			t.Fatalf("passive SGR press leaked: %+v, %v", parts, err)
		}
		if d.viewers[0] != v1 || !v2.dropRelease {
			t.Fatalf("passive click stole ownership or missed dropRelease: ownerV1=%v dropRelease=%v", d.viewers[0] == v1, v2.dropRelease)
		}
		if parts, err := d.inputParts(v2, nil, request{Op: "write", Data: []byte("x")}, v2.intent.feed); err != nil || len(parts) != 1 || string(parts[0].data) != "x" {
			t.Fatalf("typing promotion on v2 failed: %+v, %v", parts, err)
		}
		if d.viewers[0] != v2 || !v2.dropRelease {
			t.Fatalf("expected v2 promoted with dropRelease: owner=%v dropRelease=%v", d.viewers[0] == v2, v2.dropRelease)
		}
		nextPaint(t, v2)
		if parts, err := d.inputParts(v2, nil, request{Op: "mouse", Data: []byte("\x1b[<0;10;5m")}, v2.intent.feed); err != nil || len(parts) != 0 {
			t.Fatalf("in-flight SGR release leaked onto X10 harness: %+v, %v", parts, err)
		}
		if v2.dropRelease {
			t.Fatal("encoding-mismatched release did not clear dropRelease")
		}
		x10Hover := []byte("\x1b[MC!*")
		parts, err := d.inputParts(v2, nil, request{Op: "write", Data: x10Hover}, v2.intent.feed)
		if err != nil || len(parts) != 1 || !parts[0].mouse || !bytes.Equal(parts[0].data, x10Hover) {
			t.Fatalf("X10 ?1003h hover blocked after SGR release: parts=%+v err=%v", parts, err)
		}

		// Release while passive (v != d.viewers[0]) and while d.mouseTrack == 0 also clear dropRelease.
		d2, vA, vB := setup(t, "\x1b[?1003h\x1b[?1006h")
		vB.dropRelease = true
		if parts, err := d2.inputParts(vB, nil, request{Op: "mouse", Data: []byte("\x1b[<0;4;4m")}, vB.intent.feed); err != nil || len(parts) != 0 || vB.dropRelease {
			t.Fatalf("passive release did not clear dropRelease: parts=%+v dropRelease=%v err=%v", parts, vB.dropRelease, err)
		}
		vA.dropRelease = true
		d2.output([]byte("\x1b[?1003l\x1b[?1006l"))
		nextPaint(t, vA)
		if parts, err := d2.inputParts(vA, nil, request{Op: "mouse", Data: []byte("\x1b[<0;4;4m")}, vA.intent.feed); err != nil || len(parts) != 0 || vA.dropRelease {
			t.Fatalf("mouseTrack==0 release did not clear dropRelease: parts=%+v dropRelease=%v err=%v", parts, vA.dropRelease, err)
		}
		d2.output([]byte("\x1b[?1003h\x1b[?1006h"))
		nextPaint(t, vA)
		hover := []byte("\x1b[<35;6;6M")
		parts, err = d2.inputParts(vA, nil, request{Op: "mouse", Data: hover}, vA.intent.feed)
		if err != nil || len(parts) != 1 || !parts[0].mouse || !bytes.Equal(parts[0].data, hover) {
			t.Fatalf("hover blocked after mouseTrack==0 release: parts=%+v err=%v", parts, err)
		}
	})
}
