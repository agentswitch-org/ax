//go:build darwin || linux

package broker

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"charm.land/cvt"
	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/charmbracelet/x/ansi"
	"github.com/creack/pty"
	"golang.org/x/term"
)

func init() {
	if len(os.Args) == 2 && os.Args[1] == "__ax_test_inband2048_harness" {
		os.Exit(runInBand2048Harness())
	}
}

func runInBand2048Harness() int {
	fd := int(os.Stdin.Fd())
	old, err := term.MakeRaw(fd)
	if err != nil {
		return 1
	}
	defer term.Restore(fd, old)

	_, _ = os.Stdout.WriteString("\x1b[?2004h\x1b[?2048$p\x1b[?2048hREADY\r\n")
	var (
		esc  []byte
		line []byte
		buf  [4096]byte
	)
	for {
		n, err := os.Stdin.Read(buf[:])
		for _, ch := range buf[:n] {
			if len(esc) > 0 {
				esc = append(esc, ch)
				switch ch {
				case 't':
					if len(esc) >= 2 {
						fmt.Fprintf(os.Stdout, "INBAND:%s\r\n", esc[2:])
					}
					esc = esc[:0]
				case 'y', '~', 'I', 'O':
					esc = esc[:0]
				}
				continue
			}
			if ch == 0x1b {
				esc = append(esc[:0], ch)
				continue
			}
			if ch == '\r' {
				fmt.Fprintf(os.Stdout, "MSG:%s\r\n", line)
				line = line[:0]
			} else {
				line = append(line, ch)
			}
		}
		if err != nil {
			return 0
		}
	}
}

func TestTTYCapsExtendedKeyboardKeypadCursorStyle(t *testing.T) {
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
	initFrame := nextPaint(t, primary)
	// Plain session without extended modes emits zero Kitty/modifyOtherKeys/keypad/cursor/title/CWD noise.
	for _, unexpected := range []string{"\x1b[>", "\x1b[=", "\x1b[<", "\x1b=", "\x1b>", " q", "\x1b[?2048", "\x1b[?5522", "\x1b]"} {
		if bytes.Contains(initFrame, []byte(unexpected)) {
			t.Fatalf("clean initial paint emitted unexpected sequence %q: %q", unexpected, initFrame)
		}
	}

	// Enable Kitty stack on main screen ([base=0, pushed=[1, 3]] -> OR 4 -> [1, 7]),
	// modifyOtherKeys=2, DECKPAM, and steady bar cursor (6 q), fed byte-by-byte.
	setupSeq := "\x1b[>1u\x1b[>3u\x1b[=4;2u\x1b[>4;2m\x1b=\x1b[6 q"
	for i := range setupSeq {
		d.output([]byte(setupSeq[i : i+1]))
		for primary.out.count > 0 {
			nextPaint(t, primary)
		}
	}

	// Secondary viewer inherits extended keyboard, keypad, and cursor style.
	secondary, err := d.join(nil, 2, request{Viewport: true, Cols: 80, Rows: 24}, master)
	if err != nil {
		t.Fatal(err)
	}
	secFrame := nextPaint(t, secondary)
	for _, want := range []string{"\x1b[>1u\x1b[>7u", "\x1b[>4;2m", "\x1b=", "\x1b[6 q"} {
		if !bytes.Contains(secFrame, []byte(want)) {
			t.Fatalf("secondary attach missing %q: %q", want, secFrame)
		}
	}

	// Simulated picker round-trip (terminalReset + Op:"redraw") restores all tracked modes cleanly.
	primary.alt, primary.focusMode, primary.syncModes = false, false, true
	primary.caps.resetTerminalState()
	d.refresh(primary)
	redrawFrame := nextPaint(t, primary)
	for _, want := range []string{"\x1b[>1u\x1b[>7u", "\x1b[>4;2m", "\x1b=", "\x1b[6 q"} {
		if !bytes.Contains(redrawFrame, []byte(want)) {
			t.Fatalf("primary redraw missing %q: %q", want, redrawFrame)
		}
	}

	// Alt screen has an independent Kitty stack; exiting alt restores main stack [1, 7].
	d.output([]byte("\x1b[?1049h\x1b[>5u\x1b[4 q"))
	nextPaint(t, primary)
	altSec := nextPaint(t, secondary)
	if !bytes.Contains(altSec, []byte("\x1b[?1049h")) || !bytes.Contains(altSec, []byte("\x1b[>5u")) || !bytes.Contains(altSec, []byte("\x1b[4 q")) {
		t.Fatalf("alt screen secondary missing alt Kitty/cursor: %q", altSec)
	}
	d.output([]byte("\x1b[?1049l"))
	nextPaint(t, primary)
	mainSec := nextPaint(t, secondary)
	if !bytes.Contains(mainSec, []byte("\x1b[?1049l")) || !bytes.Contains(mainSec, []byte("\x1b[>1u\x1b[>7u")) {
		t.Fatalf("exiting alt screen did not restore main Kitty stack: %q", mainSec)
	}

	// Pop 1 -> [1]; pop 1 again -> empty; reset modifyOtherKeys, keypad, cursor style.
	d.output([]byte("\x1b[<1u\x1b[<u\x1b[>4m\x1b>\x1b[0 q"))
	nextPaint(t, primary)
	clearedSec := nextPaint(t, secondary)
	for _, want := range []string{kittyStackResetSeq, "\x1b[>4;0m", "\x1b>", "\x1b[0 q"} {
		if !bytes.Contains(clearedSec, []byte(want)) {
			t.Fatalf("mode clear did not update secondary with %q: %q", want, clearedSec)
		}
	}

	// Bounded Kitty stack depth (> maxKittyStackDepth) never grows unbounded.
	for i := range 40 {
		d.output([]byte(fmt.Sprintf("\x1b[>%du", (i%31)+1)))
		nextPaint(t, primary)
		for secondary.out.count > 0 {
			nextPaint(t, secondary)
		}
	}
	if len(d.caps.mainKitty.pushed) != maxKittyStackDepth {
		t.Fatalf("kitty stack depth = %d, want bounded %d", len(d.caps.mainKitty.pushed), maxKittyStackDepth)
	}

	// DECSTR resets active keyboard/keypad/cursor modes; RIS resets everything.
	d.output([]byte("\x1b[>4;2m\x1b=\x1b[5 q\x1b[!p"))
	nextPaint(t, primary)
	if !d.caps.mainKitty.isZero() || d.caps.modifyOtherKeys != 0 || d.caps.appKeypad || d.caps.cursorStyle != 0 {
		t.Fatalf("DECSTR left extended modes set: %+v", d.caps)
	}

	// Verify terminalReset resets both alt and main Kitty stacks, cursor style, ?2048l, ?5522l, and OSC 8.
	for _, want := range []string{kittyStackResetSeq, "\x1b[>4;0m", "\x1b>", "\x1b[?2048l", "\x1b[?5522l", "\x1b[?1049l" + kittyStackResetSeq, "\x1b[0 q", "\x1b]8;;\x1b\\"} {
		if !strings.Contains(terminalReset, want) {
			t.Fatalf("terminalReset missing %q: %q", want, terminalReset)
		}
	}

	// Native AX shortcuts still work under Kitty event-types + associated-text flags.
	for _, tc := range []struct{ keys, forwarded, actions string }{
		{"\x1b[93;5:1u", "", "detach"},
		{"\x1b[115;5:1u\x1b[115;5:3u\x1b[97;1:1u", "", "pick"},
		{"\x1b[115;5:1u\x1b[57442;1:3u\x1b[97;1:1;97u", "", "pick"},
		{"\x1b[115;5:1u\x1b[115;5:3u\x1b[119;1:1;119u", "", "wheel"},
		{"\x1b[115;5:1u\x1b[115;5:3u\x1b[115;5:1u", "\x1b[115;5:1u", ""},
	} {
		for split := range len(tc.keys) + 1 {
			in := terminalInput{localScroll: true, mouseRouting: true, rows: 24}
			var fwd, act strings.Builder
			for _, chunk := range []string{tc.keys[:split], tc.keys[split:]} {
				a, err := in.feed([]byte(chunk), func(req request) error {
					if req.Op == "write" {
						fwd.Write(req.Data)
					} else {
						act.WriteString(req.Op)
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				act.WriteString(a)
			}
			if fwd.String() != tc.forwarded || act.String() != tc.actions {
				t.Fatalf("kitty shortcut %q split %d: fwd=%q act=%q, want %q / %q", tc.keys, split, fwd.String(), act.String(), tc.forwarded, tc.actions)
			}
		}
	}
}

func runTTYCapsHarness(mode string) int {
	if mode == "graphics" {
		const image = "\x1b_Ga=T,f=100,i=1;QUFB\x1b\\\r\n"
		count := 0
		return runResizeHarness("\x1b[?2004hREADY"+image, func(_, _ int) {
			count++
			fmt.Printf("REDRAW:%d%s", count, image)
		}, nil)
	}

	// These protocols have no newline terminator. Read bytes directly rather
	// than relying on the non-POSIX read -n builtin.
	old, err := term.MakeRaw(0)
	if err != nil {
		return 1
	}
	defer term.Restore(0, old)
	switch mode {
	case "startup":
		fmt.Print("\x1b[?2004h\x1b[?u\x1b]11;?\x1b\\\x1b[c")
	case "focus":
		fmt.Print("\x1b[?2004h\x1b[?1004hREADY")
	default:
		return 1
	}
	var reply strings.Builder
	var buf [4096]byte
	for {
		n, err := os.Stdin.Read(buf[:])
		for _, b := range buf[:n] {
			switch mode {
			case "startup":
				reply.WriteByte(b)
				if b == 'c' {
					fmt.Printf("GOT_REPLIES:%s:END\r\n", reply.String())
					mode = "done"
				}
			case "focus":
				if b == 'I' {
					fmt.Print("FOCUS_IN\r\n")
				} else if b == 'O' {
					fmt.Print("FOCUS_OUT\r\n")
				}
			}
		}
		if err != nil {
			return 0
		}
	}
}

func TestTTYCapsStartupQueryHandlingNoDuplicateOrStaleReplies(t *testing.T) {
	t.Run("dedup allowlist single responder and no unsafe replay", func(t *testing.T) {
		now := time.Unix(1_700_000_000, 0)
		d := newDisplay(80, 24)
		defer d.vt.Close()
		d.caps.now = func() time.Time { return now }

		// Pre-attach startup probes (including duplicate DA1 + unsafe probes that must never replay).
		d.output([]byte(
			"\x1b[c" +
				"\x1b[?u" +
				"\x1b[?4m" +
				"\x1b[?2026$p" +
				"\x1b[?5522$p" +
				"\x1b[?996n" +
				"\x1b]10;?\x07" +
				"\x1b]11;?\x1b\\" +
				"\x1b]4;1;?\x1b\\" +
				"\x1bP+q544e\x1b\\" +
				"\x1bP$qm\x1b\\" +
				"\x1b_Gi=31,s=1,v=1,a=q,t=d,f=24;AAAA\x1b\\" +
				"\x1b]52;c;?\x07" +
				"\x1b]1337;File=inline=1;size=0:\x07" +
				"\x1b]9;notify\x07" +
				"\x1b_Gi=99,a=q,t=f;L2V0Yy9wYXNzd2Q=\x1b\\" +
				"\x1b[0c", // duplicate DA1 moves fence to end
		))

		v1, err := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, nil)
		if err != nil {
			t.Fatal(err)
		}
		f1 := string(nextPaint(t, v1))
		wantSuffix := "\x1b[?u\x1b[?4m\x1b[?2026$p\x1b[?5522$p\x1b[?996n\x1b]10;?\x1b\\\x1b]11;?\x1b\\\x1b]4;1;?\x1b\\\x1bP+q544e\x1b\\\x1bP$qm\x1b\\\x1b_Gi=31,s=1,v=1,a=q,t=d,f=24;AAAA\x1b\\\x1b[c"
		if !strings.HasSuffix(f1, ansi.ResetModeSynchronizedOutput+wantSuffix) {
			t.Fatalf("first responder missing expected startup queries:\ngot:  %q\nwant suffix: %q", f1, wantSuffix)
		}
		if strings.Count(f1, "\x1b[c") != 1 {
			t.Fatalf("DA1 duplicated in first responder frame: %q", f1)
		}
		for _, forbidden := range []string{"52;c;?", "1337;File", "]9;notify", "t=f"} {
			if strings.Contains(f1, forbidden) {
				t.Fatalf("unsafe startup sequence %q replayed: %q", forbidden, f1)
			}
		}

		// Secondary viewer and subsequent reattach after v1 leaves must receive ZERO startup queries.
		v2, err := d.join(nil, 2, request{Viewport: true, Cols: 80, Rows: 24}, nil)
		if err != nil {
			t.Fatal(err)
		}
		f2 := string(nextPaint(t, v2))
		for _, q := range []string{"\x1b[?u", "\x1b]11;?", "\x1b[c", "\x1b[?2026$p"} {
			if strings.Contains(f2, q) {
				t.Fatalf("secondary viewer received startup query %q: %q", q, f2)
			}
		}
		d.leave(v1, nil)
		d.leave(v2, nil)
		d.output([]byte("\x1b[?u\x1b[c")) // post-startup query while headless must NOT replay later
		v3, err := d.join(nil, 3, request{Viewport: true, Cols: 80, Rows: 24}, nil)
		if err != nil {
			t.Fatal(err)
		}
		f3 := string(nextPaint(t, v3))
		if strings.Contains(f3, "\x1b[?u") || strings.Contains(f3, "\x1b[c") {
			t.Fatalf("later reattach replayed stale query: %q", f3)
		}
	})

	t.Run("expired and mid-sync startup queries", func(t *testing.T) {
		now := time.Unix(1_700_000_000, 0)
		d := newDisplay(80, 24)
		defer d.vt.Close()
		d.caps.now = func() time.Time { return now }

		d.output([]byte("\x1b[?u\x1b]11;?\x1b\\\x1b[c"))
		now = now.Add(startupQueryTTL + time.Millisecond)
		v, err := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if f := string(nextPaint(t, v)); strings.Contains(f, "\x1b[?u") || strings.Contains(f, "\x1b]11;?") || strings.Contains(f, "\x1b[c") {
			t.Fatalf("expired startup queries leaked: %q", f)
		}

		// Mid-sync join delivers queries once synchronized update completes.
		d2 := newDisplay(80, 24)
		defer d2.vt.Close()
		d2.output([]byte(ansi.SetModeSynchronizedOutput + "boot\x1b[?u\x1b[c"))
		vSync, err := d2.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if vSync.out.count != 0 {
			t.Fatalf("flushed mid-sync before reset: %q", nextPaint(t, vSync))
		}
		d2.output([]byte(ansi.ResetModeSynchronizedOutput))
		f := string(nextPaint(t, vSync))
		if !strings.HasSuffix(f, ansi.ResetModeSynchronizedOutput+"\x1b[?u\x1b[c") {
			t.Fatalf("mid-sync startup queries not flushed cleanly: %q", f)
		}
	})

	t.Run("real PTY startup query round-trip without bogus capability replies", func(t *testing.T) {
		spec := isolate(t)
		// Echo the actual reply bytes through DA1 ('c').
		spec.Argv = []string{os.Args[0], "ttycaps-harness", "startup"}
		info := start(t, spec)
		// Give the harness a moment to emit its startup queries while headless.
		eventually(t, func() bool {
			st, err := Readiness(t.Context(), info.ID, info.RunID)
			return err == nil && st.PTYReady()
		})

		cmd, master := launchViewer(t, info, "TERM_PROGRAM=rex", "OSC7577_TOKEN=")
		out := until(t, master, "\x1b[c")
		if !strings.Contains(out, "\x1b[?u") || !strings.Contains(out, "\x1b]11;?") {
			t.Fatalf("attaching terminal missed buffered startup queries: %q", out)
		}
		// Simulate a non-Kitty terminal: answer OSC 11 and DA1 only (ignore ?u).
		if _, err := master.WriteString("\x1b]11;rgb:1111/2222/3333\x1b\\\x1b[?62;1c"); err != nil {
			t.Fatal(err)
		}
		replyOut := until(t, master, ":END")
		if !strings.Contains(replyOut, "rgb:1111/2222/3333") || !strings.Contains(replyOut, "?62;1c") {
			t.Fatalf("harness did not receive authentic terminal replies: %q", replyOut)
		}
		if strings.Contains(replyOut, "?0u") || strings.Contains(replyOut, "?1u") {
			t.Fatalf("bogus Kitty keyboard reply fabricated for non-Kitty terminal: %q", replyOut)
		}
		st, err := Readiness(t.Context(), info.ID, info.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if st.UnsubmittedDraft || st.InputSeq != 0 {
			t.Fatalf("startup replies corrupted readiness: %+v", st)
		}
		_, _ = master.Write([]byte{0x1d})
		drainViewer(t, cmd, master, true)
	})
}

func TestTTYCapsSafeMetadataAndNoUnsafeReplay(t *testing.T) {
	d := newDisplay(80, 24)
	defer d.vt.Close()
	primary, err := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, nil)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, primary)

	// Safe title (including semicolon) and safe OSC 7 CWD.
	d.output([]byte("\x1b]2;Agent;Work\x1b\\\x1b]7;file://devbox.local/Users/dev/proj%201\x1b\\"))
	nextPaint(t, primary)

	// Direct sanitizer rejects C0/C1 controls, ESC, DEL, invalid UTF-8, and oversized titles.
	for _, badTitle := range [][]byte{
		[]byte("evil\x01title"),
		[]byte("evil\x1btitle"),
		[]byte("evil\x7ftitle"),
		[]byte("evil\xc2\x85title"),
		{0xff, 0xfe},
		bytes.Repeat([]byte("x"), maxTitleBytes+1),
	} {
		if _, ok := sanitizeTitle(badTitle); ok {
			t.Fatalf("sanitizeTitle accepted unsafe title %q", badTitle)
		}
	}

	// Unsafe titles (C1 control U+0085, oversized, invalid UTF-8), CWD URIs, clipboard,
	// notifications, and iTerm2 file probes must NOT stick or replay.
	d.output([]byte(
		"\x1b]2;evil\xc2\x85title\x1b\\" +
			"\x1b]0;" + strings.Repeat("x", maxTitleBytes+10) + "\x07" +
			"\x1b]7;http://example.com/bad\x1b\\" +
			"\x1b]7;file://user@host/etc/passwd\x1b\\" +
			"\x1b]7;file://host/path?query=1\x1b\\" +
			"\x1b]7;file://host/space path\x1b\\" +
			"\x1b]52;c;c2VjcmV0\x07" +
			"\x1b]9;desktop-alert\x07" +
			"\x1b]99;i=1;kitty-notify\x1b\\" +
			"\x1b]777;notify;title;body\x07" +
			"\x1b]1337;File=inline=1:c2VjcmV0\x07",
	))
	rawPrimary := string(nextPaint(t, primary))
	if strings.Contains(rawPrimary, "1337;File") {
		t.Fatalf("fileFilter bypassed on live primary: %q", rawPrimary)
	}

	secondary, err := d.join(nil, 2, request{Viewport: true, Cols: 80, Rows: 24}, nil)
	if err != nil {
		t.Fatal(err)
	}
	secFrame := string(nextPaint(t, secondary))
	if !strings.Contains(secFrame, "\x1b]2;Agent;Work\x1b\\") || !strings.Contains(secFrame, "\x1b]7;file://devbox.local/Users/dev/proj%201\x1b\\") {
		t.Fatalf("safe title/CWD missing on secondary: %q", secFrame)
	}
	for _, bad := range []string{"evil", "http://", "user@host", "query=1", "c2VjcmV0", "52;c;", "]9;", "]99;", "]777;", "1337;File"} {
		if strings.Contains(secFrame, bad) {
			t.Fatalf("unsafe metadata %q leaked to secondary: %q", bad, secFrame)
		}
	}

	// Clearing title propagates to secondary; redraw restores current safe title/CWD on primary.
	d.output([]byte("\x1b]2;\x1b\\"))
	nextPaint(t, primary)
	if cleared := string(nextPaint(t, secondary)); !strings.Contains(cleared, "\x1b]2;\x1b\\") {
		t.Fatalf("cleared title did not propagate to secondary: %q", cleared)
	}
	primary.caps.resetTerminalState()
	d.refresh(primary)
	if redraw := string(nextPaint(t, primary)); !strings.Contains(redraw, "\x1b]7;file://devbox.local/Users/dev/proj%201\x1b\\") {
		t.Fatalf("redraw lost safe OSC 7 CWD: %q", redraw)
	}
}

func TestTTYCapsOSC5522AndReplyClassifiers(t *testing.T) {
	t.Run("mode 5522 primary-only and demotion cleanup", func(t *testing.T) {
		master, slave, err := pty.Open()
		if err != nil {
			t.Fatal(err)
		}
		defer master.Close()
		defer slave.Close()

		d := newDisplay(100, 30)
		defer d.vt.Close()
		v1, err := d.join(nil, 1, request{Viewport: true, Cols: 100, Rows: 30}, master)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, v1)
		v2, err := d.join(nil, 2, request{Viewport: true, Cols: 80, Rows: 24}, master)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, v2)

		d.output([]byte("\x1b[?5522h"))
		nextPaint(t, v1)
		for v2.out.count > 0 {
			if f := string(nextPaint(t, v2)); strings.Contains(f, "\x1b[?5522h") {
				t.Fatalf("secondary enabled ?5522h: %q", f)
			}
		}

		// Redraw on primary restores ?5522h.
		v1.caps.resetTerminalState()
		d.refresh(v1)
		if f := string(nextPaint(t, v1)); !strings.Contains(f, "\x1b[?5522h") {
			t.Fatalf("primary redraw lost ?5522h: %q", f)
		}

		// Focus-in alone must NOT toggle ?5522; typing promotes v2, enabling
		// ?5522h on v2 and disabling ?5522l on demoted v1.
		if _, err := d.input(v2, master, request{Op: "write", Data: []byte("\x1b[I")}, false); err != nil {
			t.Fatal(err)
		}
		if d.viewers[0] != v1 || v1.out.count != 0 || v2.out.count != 0 {
			t.Fatalf("focus-in toggled ?5522 or repainted: ownerV1=%v v1=%d v2=%d", d.viewers[0] == v1, v1.out.count, v2.out.count)
		}
		if _, err := d.input(v2, master, request{Op: "write", Data: []byte("x")}, true); err != nil {
			t.Fatal(err)
		}
		if f2 := string(nextPaint(t, v2)); !strings.Contains(f2, "\x1b[?5522h") {
			t.Fatalf("promoted primary missing ?5522h: %q", f2)
		}
		if f1 := string(nextPaint(t, v1)); !strings.Contains(f1, "\x1b[?5522l") || strings.Contains(f1, "\x1b[?5522h") {
			t.Fatalf("demoted viewer did not disable ?5522l: %q", f1)
		}
	})

	t.Run("extended reply classifiers across arbitrary splits", func(t *testing.T) {
		replies := [][]byte{
			[]byte("\x1b[>4;0m"),
			[]byte("\x1b[>4;2m"),
			[]byte("\x1b_Gi=31;OK\x1b\\"),
			[]byte("\x1b_Gi=31,p=2;EINVAL:bad\x1b\\"),
			[]byte("\x1b]5522;type=write:status=OK\x1b\\"),
			[]byte("\x1b]5522;type=alive:status=OK\x1b\\"),
			[]byte("\x1b]5522;type=read:status=OK:pw=abc123\x1b\\"),
			[]byte("\x1b]5522;type=read:status=OK;\x1b\\"),
			[]byte("\x1b]5522;type=read:status=DONE:pw=abc123\x1b\\"),
			[]byte("\x1b]5522;type=read:status=EPERM\x1b\\"),
		}
		for _, rep := range replies {
			if !isTerminalProtocolReply(rep) {
				t.Fatalf("expected protocol reply %q to be recognized", rep)
			}
			for pIdx, parts := range deterministicPartitions(rep) {
				var s supervisor
				for _, ch := range parts {
					s.noteViewerWrite(ch)
				}
				if s.viewer.hasDraft() || s.inputSeq != 0 {
					t.Fatalf("reply %q partition %d dirtied draft=%v seq=%d", rep, pIdx, s.viewer.hasDraft(), s.inputSeq)
				}
			}
		}

		// Invalid replies and OSC 5522 DATA must NOT be ignored as no-op protocol replies.
		for _, notReply := range [][]byte{
			[]byte("\x1b_Gnosemicolon\x1b\\"),
			[]byte("\x1b_Gi=1;bad\r\x1b\\"),
			[]byte("\x1b]5522;type=read:status=DATA:mime=dGV4dC9wbGFpbg==;aGVsbG8=\x1b\\"),
			[]byte("\x1b]5522;badmeta\x1b\\"),
		} {
			if isTerminalProtocolReply(notReply) {
				t.Fatalf("unexpectedly treated %q as no-op protocol reply", notReply)
			}
		}
	})

	t.Run("OSC 5522 paste data guards drafts on primary and drops on passive", func(t *testing.T) {
		small := []byte("\x1b]5522;type=read:status=DATA:mime=dGV4dC9wbGFpbg==;aGVsbG8=\x1b\\")
		large := append([]byte("\x1b]5522;type=read:status=DATA:mime=aW1hZ2UvcG5n;"), bytes.Repeat([]byte("QUFB"), 1200)...)
		large = append(large, "\x1b\\"...)

		// 1. Primary draft guard: sets draft + bumps inputSeq, and subsequent plain CR clears draft.
		for pIdx, parts := range deterministicPartitions(small) {
			var s supervisor
			for _, ch := range parts {
				s.noteViewerWrite(ch)
			}
			if !s.viewer.hasDraft() || s.inputSeq == 0 {
				t.Fatalf("small OSC 5522 paste partition %d failed draft guard: draft=%v seq=%d", pIdx, s.viewer.hasDraft(), s.inputSeq)
			}
			s.noteViewerWrite([]byte("\r"))
			if s.viewer.hasDraft() {
				t.Fatalf("plain CR after OSC 5522 ST left draft stuck (partition %d)", pIdx)
			}
		}

		// 2. Viewport routing: primary receives large chunked OSC 5522 verbatim; passive drops 100% without stealing.
		master, slave, err := pty.Open()
		if err != nil {
			t.Fatal(err)
		}
		defer master.Close()
		defer slave.Close()
		d := newDisplay(80, 24)
		defer d.vt.Close()
		v1, err := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, master)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, v1)
		v2, err := d.join(nil, 2, request{Viewport: true, Cols: 60, Rows: 20}, master)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, v2)

		var primaryGot []byte
		for pos := 0; pos < len(large); pos += 137 {
			end := min(len(large), pos+137)
			parts, err := d.inputParts(v1, master, request{Op: "write", Data: large[pos:end]}, v1.intent.feed)
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range parts {
				primaryGot = append(primaryGot, p.data...)
			}
		}
		if !bytes.Equal(primaryGot, large) {
			t.Fatalf("primary large OSC 5522 corrupted: got len=%d want len=%d", len(primaryGot), len(large))
		}

		// Passive viewer sending OSC 5522 paste data across arbitrary end-to-end
		// client->server splits (including 1-byte chunks splitting ESC and ST) must drop completely.
		for pIdx, parts := range deterministicPartitions(small) {
			in := terminalInput{localScroll: true, mouseRouting: true, rows: 20}
			for _, ch := range parts {
				if _, err := in.feed(ch, func(req request) error {
					out, err := d.inputParts(v2, master, req, v2.intent.feed)
					if err != nil || len(out) != 0 {
						t.Fatalf("passive OSC 5522 leaked via terminalInput (partition %d, ch=%q): out=%+v err=%v", pIdx, ch, out, err)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if d.viewers[0] != v1 {
				t.Fatalf("passive OSC 5522 stole primary ownership (partition %d)", pIdx)
			}
		}
		// Direct server Op:"write" splits from OSC introducer onward (len >= 2) also drop completely.
		for split := 2; split <= len(small); split++ {
			for _, ch := range [][]byte{small[:split], small[split:]} {
				if len(ch) == 0 {
					continue
				}
				out, err := d.inputParts(v2, master, request{Op: "write", Data: ch}, v2.intent.feed)
				if err != nil || len(out) != 0 {
					t.Fatalf("passive OSC 5522 direct split %d leaked (%q): out=%+v err=%v", split, ch, out, err)
				}
			}
		}

		// Aborted OSC 5522 followed by focus-in must not swallow focus-in and must not steal ownership.
		aborted := []byte("\x1b]5522;type=read:status=DATA:mime=dGV4dC9wbGFpbg==;abc\x1b[I")
		if _, err := d.inputParts(v2, master, request{Op: "write", Data: aborted}, v2.intent.feed); err != nil {
			t.Fatal(err)
		}
		if !v2.focused || d.viewers[0] != v1 {
			t.Fatalf("aborted OSC 5522 focus state wrong: focused=%v ownerV1=%v", v2.focused, d.viewers[0] == v1)
		}
	})
}

func TestOSC5522AtomicViewerPackets(t *testing.T) {
	const start = "\x1b]5522;type=read:status=DATA;"
	const end = "\x1b\\"
	const payload = "c2VjcmV0"
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	d := newDisplay(80, 24)
	defer d.vt.Close()
	join := func(pid int) *viewer {
		t.Helper()
		v, err := d.join(nil, pid, request{Viewport: true, Cols: 80, Rows: 24}, master)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, v)
		return v
	}
	a, b := join(1), join(2)
	write := func(v *viewer, chunk, want string) {
		t.Helper()
		got, err := d.input(v, master, request{Op: "write", Data: []byte(chunk)}, true)
		if err != nil || string(got) != want {
			t.Fatalf("viewer %d: %v, received %d bytes, want %d; prefix %q", v.pid, err, len(got), len(want), got[:min(len(got), 32)])
		}
	}
	focus := func(v *viewer) {
		t.Helper()
		write(v, "\x1b[I", "")
		if err := d.activate(v, master); err != nil {
			t.Fatalf("activate viewer %d: %v", v.pid, err)
		}
		if d.viewers[0] != v {
			t.Fatalf("viewer %d did not become primary", v.pid)
		}
	}
	// Handoff during the introducer, metadata, payload and ST. Re-promoting
	// the original viewer before completion must not resurrect the packet.
	packet := start + payload + end
	for _, split := range []int{2, 5, len(start) - 1, len(start) + 2, len(packet) - 1} {
		write(a, packet[:split], "")
		focus(b)
		write(a, packet[split:], "")
		if d.viewers[0] != b {
			t.Fatal("discarded paste stole focus")
		}
		write(a, packet[:split], "")
		// Disconnecting the primary promotes the passive sender without
		// injecting an explicit focus event into its pending input.
		d.leaveSync(b, master)
		write(a, packet[split:], "")
		b = join(2)
	}
	write(a, start+payload[:3], "")
	focus(b)
	d.leaveSync(b, master)
	write(a, payload[3:]+end, "")
	b = join(2)
	for _, v := range []*viewer{a, b} {
		for _, bad := range []string{
			"\x1b]5522;badmeta;" + payload,
			"\x1b]5522;" + strings.Repeat("X", maxEscBuf) + ";" + payload,
			start + "abc\r" + payload,
			start + "abc!" + payload,
			start + "abc\x1bX" + payload,
			start + strings.Repeat("A", maxOSC5522DataBytes+1) + payload,
		} {
			for _, term := range []string{end, "\a"} {
				write(v, bad, "")
				write(v, term, "")
				if d.viewers[0] != a {
					t.Fatal("invalid clipboard input promoted passive viewer")
				}
				write(a, "ok", "ok")
			}
		}
	}
	for _, term := range []string{end, "\a"} {
		full := start + strings.Repeat("A", maxOSC5522DataBytes)
		write(a, full, "")
		write(a, term+"!", full+term+"!")
	}
	d.output(bytes.Repeat([]byte("scrollback\r\n"), 40))
	write(a, start+payload, "")
	d.scroll(a, 4)
	if a.history == nil {
		t.Fatal("did not enter history")
	}
	d.scroll(a, 0)
	write(a, end, "")
	write(a, start+payload, "")
	s := supervisor{display: d, master: master}
	if !s.readyStatus(Info{}).UnsubmittedDraft {
		t.Fatal("pending primary paste allowed guarded mutation")
	}
	s.closeViewerPendingSequences(a)
	d.leaveSync(a, master)
	write(b, "next", "next")
	if s.readyStatus(Info{}).UnsubmittedDraft || s.viewer.pendingSequence() {
		t.Fatal("disconnect left surviving viewer blocked")
	}
}

func TestOSC5522WebViewerDisconnect(t *testing.T) {
	info, logPath := startReadyHarness(t, "raw-bp", "")
	a, b := open(t, info), open(t, info)
	until(t, a, "READY")
	until(t, b, "READY")
	const header = "\x1b]5522;type=read:status=DATA;"
	const packet = header + "YQ==\x1b\\"
	write := func(v *Client, data string) {
		t.Helper()
		if _, err := v.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	write(b, packet)
	write(a, header+"YW")
	st, err := Readiness(t.Context(), info.ID, info.RunID)
	if err != nil || !st.UnsubmittedDraft || st.InputSeq != 0 {
		t.Fatalf("partial reply leaked or lacked draft guard: %+v %v", st, err)
	}
	if err := StopForPermissions(t.Context(), info, st.InputSeq); err == nil {
		t.Fatal("stopped during buffered paste")
	}
	if _, err := InterruptReady(t.Context(), info.ID, info.RunID, st.InputSeq); err == nil {
		t.Fatal("interrupted during buffered paste")
	}
	a.Close()
	eventually(t, func() bool {
		st, err := Readiness(t.Context(), info.ID, info.RunID)
		return err == nil && !st.UnsubmittedDraft && st.InputSeq == 0
	})
	write(b, header+"YQ")
	write(b, "==\x1b")
	write(b, "\\")
	st, err = Readiness(t.Context(), info.ID, info.RunID)
	if err != nil || !st.UnsubmittedDraft || st.InputSeq != 1 {
		t.Fatalf("completed paste not guarded: %+v %v", st, err)
	}
	write(b, "\r")
	if _, err := SendReady(t.Context(), info.ID, info.RunID, "after", 2); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		return string(readCapturedHex(t, logPath)) == packet+"\r\x1b[200~after\x1b[201~\r"
	})
}

func TestTTYCapsOSC7501HarnessIdentity(t *testing.T) {
	for _, tc := range []struct {
		harness, format, want string
	}{
		{"claude", "claude", "claude"},
		{"codex", "codex", "codex"},
		{"omp", "omp", "omp"},
		{"opencode", "opencode", "opencode"},
		{"pi", "pi", "pi"},
		{"grok", "grok", "grok"},
		{"agy", "antigravity", "agy"},
		{"custom-agy", "antigravity", "agy"},
		{"fixture", "", "ax"},
		{"", "", "ax"},
		{"evil:id=other\x1b\\", "", "ax"},
	} {
		if got := programAppKey(tc.harness, tc.format); got != tc.want {
			t.Fatalf("programAppKey(%q, %q) = %q, want %q", tc.harness, tc.format, got, tc.want)
		}
	}

	// End-to-end viewer test for verified built-in harness ("pi") preserving AX id=ax and OSC 7577 resume.
	spec := isolate(t)
	spec.Harness = "pi"
	spec.Format = "pi"
	i := start(t, spec)
	if err := live.StartPi(i.ID, i.PID); err != nil {
		t.Fatal(err)
	}
	identityFile(t, axdir.StatePath("pi-tui", strconv.Itoa(i.PID)), i.ID+"\t"+i.ID)
	cmd, master := launchViewer(t, i)
	reg := readRegistration(t, master)
	checkResume(t, reg, cmd.Process.Pid, i, false)
	hook := axdir.StatePath("hookstate", i.ID)
	identityFile(t, hook, "working")
	after := i.Started.Add(time.Second)
	if err := os.Chtimes(hook, after, after); err != nil {
		t.Fatal(err)
	}
	until(t, master, "\x1b]7501;state=working:app=pi:id=ax\x1b\\")
	_, _ = master.Write([]byte{0x1d})
	out := drainViewer(t, cmd, master, true)
	checkResume(t, out, cmd.Process.Pid, i, true)
	if !strings.Contains(out, "\x1b]7501;state=clear:id=ax\x1b\\") {
		t.Fatalf("detach did not clear AX status record: %q", out)
	}
}

func TestTTYCapsFocusHandoffAndPromotion(t *testing.T) {
	t.Run("disconnect promotion focus sync matrix", func(t *testing.T) {
		master, slave, err := pty.Open()
		if err != nil {
			t.Fatal(err)
		}
		defer master.Close()
		defer slave.Close()

		// 1. Primary blurred (appFocus=-1), secondary already focused -> leaveSync synthesizes \x1b[I once.
		d := newDisplay(80, 24)
		defer d.vt.Close()
		v1, _ := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, master)
		nextPaint(t, v1)
		v2, _ := d.join(nil, 2, request{Viewport: true, Cols: 80, Rows: 24}, master)
		nextPaint(t, v2)
		d.output([]byte("\x1b[?1004h"))
		nextPaint(t, v1)

		// v1 focused then blurred; v2 becomes focused while still secondary (say via focus state).
		_, _ = d.input(v1, master, request{Op: "write", Data: []byte("\x1b[I")}, false)
		outBlur, _ := d.input(v1, master, request{Op: "write", Data: []byte("\x1b[O")}, false)
		if string(outBlur) != "\x1b[O" || d.appFocus != -1 {
			t.Fatalf("v1 blur: out=%q appFocus=%d", outBlur, d.appFocus)
		}
		v2.focused = true
		v2.caps.focusKnown = true
		focusSeq, _ := d.leaveSync(v1, master)
		if string(focusSeq) != "\x1b[I" || d.appFocus != 1 || d.viewers[0] != v2 {
			t.Fatalf("blurred->focused promotion: seq=%q appFocus=%d owner=%v", focusSeq, d.appFocus, d.viewers[0] == v2)
		}

		// 2. Primary already focused (appFocus=1), secondary already focused -> no duplicate \x1b[I].
		v3, _ := d.join(nil, 3, request{Viewport: true, Cols: 80, Rows: 24}, master)
		nextPaint(t, v3)
		v3.focused = true
		v3.caps.focusKnown = true
		focusSeq, _ = d.leaveSync(v2, master)
		if len(focusSeq) != 0 || d.appFocus != 1 || d.viewers[0] != v3 {
			t.Fatalf("focused->focused promotion duplicated focus: seq=%q appFocus=%d", focusSeq, d.appFocus)
		}

		// 3. Primary focused, secondary explicitly blurred (focusKnown=true, focused=false) -> \x1b[O].
		v4, _ := d.join(nil, 4, request{Viewport: true, Cols: 80, Rows: 24}, master)
		nextPaint(t, v4)
		_, _ = d.input(v4, master, request{Op: "write", Data: []byte("\x1b[O")}, false)
		focusSeq, _ = d.leaveSync(v3, master)
		if string(focusSeq) != "\x1b[O" || d.appFocus != -1 || d.viewers[0] != v4 {
			t.Fatalf("focused->explicit-blur promotion: seq=%q appFocus=%d", focusSeq, d.appFocus)
		}

		// 4. Primary blurred, passive tmux-style viewer (!focusKnown) types -> synthesizes \x1b[I] before keystroke.
		v5, _ := d.join(nil, 5, request{Viewport: true, Cols: 80, Rows: 24}, master)
		nextPaint(t, v5)
		parts, err := d.inputParts(v5, master, request{Op: "write", Data: []byte("x")}, v5.intent.feed)
		if err != nil || len(parts) != 2 || string(parts[0].data) != "\x1b[I" || parts[0].user || string(parts[1].data) != "x" || !parts[1].user {
			t.Fatalf("tmux-style typing promotion: parts=%+v err=%v", parts, err)
		}
		if d.appFocus != 1 || d.viewers[0] != v5 {
			t.Fatalf("after typing promotion: appFocus=%d owner=%v", d.appFocus, d.viewers[0] == v5)
		}

		// 5. Last focused viewer leaves -> emits \x1b[O] to harness.
		d.leave(v4, master)
		focusSeq, _ = d.leaveSync(v5, master)
		if string(focusSeq) != "\x1b[O" || d.appFocus != -1 {
			t.Fatalf("last viewer leave: seq=%q appFocus=%d", focusSeq, d.appFocus)
		}
	})

	t.Run("real PTY promotion delivers focus-in without dirtying readiness", func(t *testing.T) {
		spec := isolate(t)
		spec.Argv = []string{os.Args[0], "ttycaps-harness", "focus"}
		info := start(t, spec)
		cmd1, tty1 := launchViewer(t, info, "TERM_PROGRAM=rex", "OSC7577_TOKEN=")
		until(t, tty1, "READY")
		cmd2, tty2 := launchViewer(t, info, "TERM_PROGRAM=tern", "OSC7577_TOKEN=")
		until(t, tty2, "READY")

		// Both viewers receive the harness output. Observe each tty1 event on
		// both before sending the next: until consumes the entire matching read.
		_, _ = tty1.WriteString("\x1b[I")
		until(t, tty1, "FOCUS_IN")
		until(t, tty2, "FOCUS_IN")
		_, _ = tty1.WriteString("\x1b[O")
		until(t, tty1, "FOCUS_OUT")
		until(t, tty2, "FOCUS_OUT")

		// Focusing passive tty2 delivers session FOCUS_IN without emitting a
		// promotion repaint on tty2; blurring tty2 delivers FOCUS_OUT.
		_, _ = tty2.WriteString("\x1b[I")
		if got := until(t, tty2, "FOCUS_IN"); strings.Contains(got, "\x1b[?6l\x1b[r\x1b[?7h") || strings.Contains(got, "\x1b[2J") {
			t.Fatalf("focus-in on passive viewer emitted unexpected repaint: %q", got)
		}
		_, _ = tty2.WriteString("\x1b[O")
		until(t, tty2, "FOCUS_OUT")

		// Focus tty2 while tty1 is still primary, then detach tty1 -> tty2 is
		// promoted cleanly without dirtying readiness.
		_, _ = tty2.WriteString("\x1b[I")
		until(t, tty2, "FOCUS_IN")
		_, _ = tty1.Write([]byte{0x1d})
		drainViewer(t, cmd1, tty1, true)

		st, err := Readiness(t.Context(), info.ID, info.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if st.UnsubmittedDraft || st.InputSeq != 0 {
			t.Fatalf("focus promotion dirtied readiness: %+v", st)
		}
		_, _ = tty2.Write([]byte{0x1d})
		drainViewer(t, cmd2, tty2, true)
	})
}

func TestTTYCapsGraphicsFidelityAndSafeNativeRedraw(t *testing.T) {
	t.Run("tracking bounds no retention and redraw trigger conditions", func(t *testing.T) {
		master, slave, err := pty.Open()
		if err != nil {
			t.Fatal(err)
		}
		defer master.Close()
		defer slave.Close()

		d := newDisplay(80, 24)
		defer d.vt.Close()
		v1, _ := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, master)
		nextPaint(t, v1)
		v2, _ := d.join(nil, 2, request{Viewport: true, Cols: 80, Rows: 24}, master)
		nextPaint(t, v2)

		// Text-only same-size promotion must NOT trigger graphics redraw.
		_, redraw := d.leaveSync(v1, master)
		if redraw {
			t.Fatal("text-only same-size promotion requested spurious graphics redraw")
		}
		nextPaint(t, v2)
		v1, _ = d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, master)
		nextPaint(t, v1)

		// Kitty display (a=T) passes raw to active primary, never to secondary, and sets graphics flag.
		kittyImg := "\x1b_Ga=T,f=100,i=7;QUFBQQ==\x1b\\"
		d.output([]byte(kittyImg))
		if raw := string(nextPaint(t, v2)); raw != kittyImg {
			t.Fatalf("active primary lost native Kitty graphics: %q", raw)
		}
		for v1.out.count > 0 {
			if f := string(nextPaint(t, v1)); strings.Contains(f, "QUFBQQ==") {
				t.Fatalf("secondary retained/replayed raw Kitty bitmap: %q", f)
			}
		}
		if !d.caps.hasActiveGraphics() {
			t.Fatal("Kitty a=T did not mark active graphics")
		}

		// Same-size disconnect promotion requests safe native redraw.
		_, redraw = d.leaveSync(v2, master)
		if !redraw {
			t.Fatal("same-size disconnect promotion with active Kitty graphics did not request redraw")
		}
		nextPaint(t, v1)

		// Secondary viewer never claims graphics redraw; primary redraw and return-from-history do.
		v3, _ := d.join(nil, 3, request{Viewport: true, Cols: 80, Rows: 24}, master)
		nextPaint(t, v3)
		d.markGraphicsRedrawLocked(v3)
		if d.takeGraphicsRedraw(v3) {
			t.Fatal("secondary viewer should never trigger native graphics redraw")
		}
		d.markGraphicsRedrawLocked(v1)
		if !d.takeGraphicsRedraw(v1) {
			t.Fatal("primary viewer redraw did not signal native graphics redraw")
		}
		if d.takeGraphicsRedraw(v1) {
			t.Fatal("graphics redraw flag did not clear after consumption")
		}
		d.leave(v3, master)

		// Kitty delete-all clears graphics flag; Sixel sets it; ED 2 clears it.
		d.output([]byte("\x1b_Ga=d,d=a\x1b\\"))
		nextPaint(t, v1)
		if d.caps.hasActiveGraphics() {
			t.Fatal("Kitty delete-all did not clear active graphics flag")
		}
		sixelImg := "\x1bPq#0;2;0;0;0#0!4~\x1b\\"
		d.output([]byte(sixelImg))
		if raw := string(nextPaint(t, v1)); raw != sixelImg {
			t.Fatalf("active primary lost native Sixel graphics: %q", raw)
		}
		if !d.caps.hasActiveGraphics() {
			t.Fatal("Sixel did not mark active graphics")
		}
		d.output([]byte("\x1b[2J"))
		nextPaint(t, v1)
		if d.caps.hasActiveGraphics() {
			t.Fatal("ED 2 did not clear active graphics flag")
		}
	})

	t.Run("real PTY same-size promotion triggers SIGWINCH native redraw without changing size", func(t *testing.T) {
		spec := isolate(t)
		spec.Cols, spec.Rows = 80, 24
		spec.Argv = []string{os.Args[0], "ttycaps-harness", "graphics"}
		info := start(t, spec)
		cmd1, tty1 := launchViewer(t, info, "OSC7577_TOKEN=")
		until(t, tty1, "READY")
		cmd2, tty2 := launchViewer(t, info, "OSC7577_TOKEN=")
		until(t, tty2, "READY")

		// Same-size (80x24 -> 80x24) focus-in on tty2 must NOT steal ownership or
		// trigger a spurious SIGWINCH redraw; detaching tty1 promotes tty2 cleanly
		// and triggers the native SIGWINCH graphics redraw without dirtying readiness.
		_, _ = tty2.WriteString("\x1b[I")
		time.Sleep(100 * time.Millisecond)
		_, _ = tty1.Write([]byte{0x1d})
		drainViewer(t, cmd1, tty1, true)
		out := until(t, tty2, "REDRAW:1")
		if !strings.Contains(out, "\x1b_Ga=T,f=100,i=1;QUFB\x1b\\") {
			t.Fatalf("native redraw did not repaint graphics on promoted primary: %q", out)
		}
		if strings.Contains(out, "REDRAW:2") {
			t.Fatalf("focus-in triggered a spurious extra SIGWINCH redraw before detach: %q", out)
		}

		// Readiness stays clean (no keystrokes injected for redraw).
		st, err := Readiness(t.Context(), info.ID, info.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if st.UnsubmittedDraft || st.InputSeq != 0 {
			t.Fatalf("native graphics redraw corrupted readiness: %+v", st)
		}

		_, _ = tty2.Write([]byte{0x1d})
		drainViewer(t, cmd2, tty2, true)
	})
}

func TestTTYCapsInBandResizeMode2048(t *testing.T) {
	t.Run("strict classifier and fragmented readiness protection", func(t *testing.T) {
		valid := [][]byte{
			[]byte("\x1b[48;24;80;0;0t"),
			[]byte("\x1b[48;63;225;1260;1800t"),
			[]byte("\x1b[48;78;132;1560;1056t"),
			[]byte("\x1b[48;0;0;0;0t"),
		}
		for _, seq := range valid {
			if !isTerminalProtocolReply(seq) {
				t.Fatalf("expected ?2048 report %q to be classified as protocol reply", seq)
			}
			for pIdx, parts := range deterministicPartitions(seq) {
				var s supervisor
				for i, ch := range parts {
					s.noteViewerWrite(ch)
					if i < len(parts)-1 && (!s.viewer.hasDraft() || s.inputSeq != 0) {
						t.Fatalf("mid-fragment %q partition %d step %d: draft=%v seq=%d", seq, pIdx, i, s.viewer.hasDraft(), s.inputSeq)
					}
				}
				if s.viewer.hasDraft() || s.inputSeq != 0 {
					t.Fatalf("completed %q partition %d dirtied draft=%v seq=%d", seq, pIdx, s.viewer.hasDraft(), s.inputSeq)
				}
			}
		}

		// Trailing backslash continuation must survive an interleaved ?2048 report.
		var s supervisor
		s.noteViewerWrite([]byte("line\\"))
		s.noteViewerWrite([]byte("\x1b[48;63;225;1260;1800t"))
		s.noteViewerWrite([]byte("\r"))
		if !s.viewer.hasDraft() {
			t.Fatal("?2048 report broke trailing backslash draft continuation")
		}

		// Malformed / spoofed variants must NOT be classified as ?2048 reports.
		invalid := [][]byte{
			[]byte("\x1b[48;24;80;0t"),
			[]byte("\x1b[48;24;80;0;0;1t"),
			[]byte("\x1b[48;;80;0;0t"),
			[]byte("\x1b[48;24;80;0;t"),
			[]byte("\x1b[48;999999;80;0;0t"),
			[]byte("\x1b[?48;24;80;0;0t"),
			[]byte("\x1b[>48;24;80;0;0t"),
			[]byte("\x1b[48;24;80;0;0x"),
			[]byte("\x1b[48;24;80;0;0t\r"),
		}
		for _, bad := range invalid {
			if isTerminalProtocolReply(bad) {
				t.Fatalf("malformed %q wrongly classified as protocol reply", bad)
			}
		}
	})

	t.Run("mode 2048 lifecycle primary-only dedup passive suppression and no input loss", func(t *testing.T) {
		master, slave, err := pty.Open()
		if err != nil {
			t.Fatal(err)
		}
		defer master.Close()
		defer slave.Close()

		d := newDisplay(225, 63)
		defer d.vt.Close()
		tern, err := d.join(nil, 1, request{Viewport: true, Cols: 225, Rows: 63}, master)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, tern)
		rex, err := d.join(nil, 2, request{Viewport: true, Cols: 132, Rows: 78}, master)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, rex)

		// Before ?2048h is enabled, reports from both primary and passive are dropped without stealing fit.
		if parts, err := d.inputParts(tern, master, request{Op: "write", Data: []byte("\x1b[48;63;225;1260;1800t")}, tern.intent.feed); err != nil || len(parts) != 0 {
			t.Fatalf("unenabled primary ?2048 leaked: %+v, %v", parts, err)
		}
		if parts, err := d.inputParts(rex, master, request{Op: "write", Data: []byte("\x1b[48;78;132;1560;1056t")}, rex.intent.feed); err != nil || len(parts) != 0 {
			t.Fatalf("unenabled passive ?2048 leaked: %+v, %v", parts, err)
		}
		if d.viewers[0] != tern || d.vt.Width() != 225 || d.vt.Height() != 63 {
			t.Fatalf("unenabled passive ?2048 stole fit: owner=%v grid=%dx%d", d.viewers[0] == tern, d.vt.Width(), d.vt.Height())
		}

		// Harness queries ?2048$p and enables ?2048h: primary receives it, passive does NOT.
		d.output([]byte("\x1b[?2048$p\x1b[?2048h"))
		nextPaint(t, tern)
		for rex.out.count > 0 {
			if f := string(nextPaint(t, rex)); strings.Contains(f, "\x1b[?2048h") {
				t.Fatalf("passive viewer enabled ?2048h: %q", f)
			}
		}

		// Active primary verified report passes through ONCE; duplicate is suppressed.
		repTern := []byte("\x1b[48;63;225;1260;1800t")
		parts, err := d.inputParts(tern, master, request{Op: "write", Data: repTern}, tern.intent.feed)
		if err != nil || len(parts) != 1 || parts[0].user || !bytes.Equal(parts[0].data, repTern) {
			t.Fatalf("active primary ?2048 dropped: parts=%+v err=%v", parts, err)
		}
		if parts, err := d.inputParts(tern, master, request{Op: "write", Data: repTern}, tern.intent.feed); err != nil || len(parts) != 0 {
			t.Fatalf("duplicate primary ?2048 not suppressed: parts=%+v err=%v", parts, err)
		}

		// Minimized 0x0 report dropped without dirtying or stealing.
		if parts, err := d.inputParts(tern, master, request{Op: "write", Data: []byte("\x1b[48;0;0;0;0t")}, tern.intent.feed); err != nil || len(parts) != 0 {
			t.Fatalf("zero-dimension ?2048 leaked: parts=%+v err=%v", parts, err)
		}

		// Passive Rex sending fragmented ?2048 reports (1-byte chunks end-to-end through terminalInput)
		// must be suppressed completely without stealing PTY sizing.
		repRex := []byte("\x1b[48;78;132;1560;1056t")
		for pIdx, chunks := range deterministicPartitions(repRex) {
			in := terminalInput{localScroll: true, mouseRouting: true, rows: 78}
			for _, ch := range chunks {
				if _, err := in.feed(ch, func(req request) error {
					out, err := d.inputParts(rex, master, req, rex.intent.feed)
					if err != nil || len(out) != 0 {
						t.Fatalf("passive fragmented ?2048 leaked (partition %d, ch=%q): out=%+v err=%v", pIdx, ch, out, err)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if d.viewers[0] != tern || d.vt.Width() != 225 || d.vt.Height() != 63 {
				t.Fatalf("passive fragmented ?2048 stole fit (partition %d): owner=%v grid=%dx%d", pIdx, d.viewers[0] == tern, d.vt.Width(), d.vt.Height())
			}
		}

		// Real user input mixed around ?2048 report and malformed prefix + CR suffer ZERO input loss.
		mixed := []byte("hi\x1b[48;63;225;1260;1800t!\x1b[48;63;225;\r")
		parts, err = d.inputParts(tern, master, request{Op: "write", Data: mixed}, tern.intent.feed)
		if err != nil {
			t.Fatal(err)
		}
		var gotMixed []byte
		for _, p := range parts {
			gotMixed = append(gotMixed, p.data...)
		}
		if string(gotMixed) != "hi!\x1b[48;63;225;\r" {
			t.Fatalf("mixed input around ?2048 lost bytes: got %q", gotMixed)
		}

		// Bracketed paste containing literal CSI 48;...t preserves pasted text verbatim.
		pasted := []byte("\x1b[200~\x1b[48;63;225;1260;1800t\x1b[201~")
		parts, err = d.inputParts(tern, master, request{Op: "write", Data: pasted}, tern.intent.feed)
		if err != nil || len(parts) != 1 || !bytes.Equal(parts[0].data, pasted) {
			t.Fatalf("bracketed paste with literal ?2048 altered: parts=%+v err=%v", parts, err)
		}

		// Async ?2048 report between Ctrl-s and 'a' must NOT cancel the AX picker chord.
		in := terminalInput{localScroll: true, mouseRouting: true, rows: 63}
		var chordWrites []string
		action, err := in.feed([]byte("\x13\x1b[48;63;225;1260;1800ta"), func(req request) error {
			chordWrites = append(chordWrites, string(req.Data))
			return nil
		})
		if err != nil || action != "pick" || len(chordWrites) != 1 || chordWrites[0] != string(repTern) {
			t.Fatalf("?2048 broke Ctrl-s a chord: action=%q writes=%q err=%v", action, chordWrites, err)
		}

		// Picker redraw restores ?2048h on primary; identical re-reply is deduplicated (no duplicate resize).
		tern.caps.resetTerminalState()
		d.refresh(tern)
		if f := string(nextPaint(t, tern)); !strings.Contains(f, "\x1b[?2048h") {
			t.Fatalf("primary redraw did not restore ?2048h: %q", f)
		}
		if parts, err := d.inputParts(tern, master, request{Op: "write", Data: repTern}, tern.intent.feed); err != nil || len(parts) != 0 {
			t.Fatalf("post-redraw identical ?2048 report duplicated resize: parts=%+v err=%v", parts, err)
		}

		// Focus-in alone on Rex must NOT toggle ?2048h/?2048l or promote Rex;
		// typing on Rex promotes Rex, enables ?2048h on Rex, disables ?2048l on
		// demoted Tern, and forwards Rex's new size ONCE.
		if _, err := d.inputParts(rex, master, request{Op: "write", Data: []byte("\x1b[I")}, rex.intent.feed); err != nil {
			t.Fatal(err)
		}
		if d.viewers[0] != tern || rex.out.count != 0 || tern.out.count != 0 {
			t.Fatalf("focus-in toggled ?2048 or repainted: ownerTern=%v rex=%d tern=%d", d.viewers[0] == tern, rex.out.count, tern.out.count)
		}
		if _, err := d.inputParts(rex, master, request{Op: "write", Data: []byte("a")}, rex.intent.feed); err != nil {
			t.Fatal(err)
		}
		if fRex := string(nextPaint(t, rex)); !strings.Contains(fRex, "\x1b[?2048h") {
			t.Fatalf("promoted Rex missing ?2048h: %q", fRex)
		}
		if fTern := string(nextPaint(t, tern)); !strings.Contains(fTern, "\x1b[?2048l") || strings.Contains(fTern, "\x1b[?2048h") {
			t.Fatalf("demoted Tern did not disable ?2048l: %q", fTern)
		}
		parts, err = d.inputParts(rex, master, request{Op: "write", Data: repRex}, rex.intent.feed)
		if err != nil || len(parts) != 1 || !bytes.Equal(parts[0].data, repRex) {
			t.Fatalf("promoted Rex ?2048 report not delivered: parts=%+v err=%v", parts, err)
		}

		// Switching through a non-?2048 viewer (size 90x30) and back to Rex (132x78) invalidates
		// cached dimensions so Rex's returning 132x78 report IS delivered once.
		tmuxViewer, err := d.join(nil, 3, request{Viewport: true, Cols: 90, Rows: 30}, master)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, tmuxViewer)
		if _, err := d.inputParts(tmuxViewer, master, request{Op: "write", Data: []byte("b")}, tmuxViewer.intent.feed); err != nil {
			t.Fatal(err)
		}
		nextPaint(t, tmuxViewer)
		nextPaint(t, rex)
		nextPaint(t, tern)
		if _, err := d.inputParts(rex, master, request{Op: "write", Data: []byte("c")}, rex.intent.feed); err != nil {
			t.Fatal(err)
		}
		nextPaint(t, rex)
		nextPaint(t, tmuxViewer)
		nextPaint(t, tern)
		parts, err = d.inputParts(rex, master, request{Op: "write", Data: repRex}, rex.intent.feed)
		if err != nil || len(parts) != 1 || !bytes.Equal(parts[0].data, repRex) {
			t.Fatalf("returning Rex ?2048 after non-?2048 viewer was wrongly suppressed: parts=%+v err=%v", parts, err)
		}

		// Returning from local scrollback on already-primary Rex must NOT redundantly re-emit ?2048h.
		var scrollLines bytes.Buffer
		for i := range 90 {
			fmt.Fprintf(&scrollLines, "row-%02d\r\n", i)
		}
		d.output(scrollLines.Bytes())
		nextPaint(t, rex)
		d.scroll(rex, 10)
		nextPaint(t, rex)
		d.scroll(rex, 0)
		if f := string(nextPaint(t, rex)); strings.Contains(f, "\x1b[?2048h") {
			t.Fatalf("returning live from scrollback redundantly re-emitted ?2048h: %q", f)
		}

		// Harness disables ?2048l -> subsequent report dropped; DECSTR/RIS also clear ?2048.
		d.output([]byte("\x1b[?2048l"))
		nextPaint(t, rex)
		if parts, err := d.inputParts(rex, master, request{Op: "write", Data: []byte("\x1b[48;40;100;800;800t")}, rex.intent.feed); err != nil || len(parts) != 0 {
			t.Fatalf("?2048 report leaked after ?2048l: parts=%+v err=%v", parts, err)
		}
		d.output([]byte("\x1b[?2048h\x1b[!p"))
		nextPaint(t, rex)
		if d.caps.inBandResize {
			t.Fatal("DECSTR did not clear ?2048 mode")
		}
	})

	t.Run("real PTY OMP Tern Rex reproduction and Web SendReady integrity", func(t *testing.T) {
		spec := isolate(t)
		spec.Cols, spec.Rows = 225, 63
		// Synthetic OMP-like pure-Go harness: enables bracketed paste + ?2048$p + ?2048h,
		// echoes received CSI 48 reports as INBAND:<body...> and submitted lines as MSG:<line>.
		spec.Argv = []string{os.Args[0], "__ax_test_inband2048_harness"}
		info := start(t, spec)
		eventually(t, func() bool {
			st, err := Readiness(t.Context(), info.ID, info.RunID)
			return err == nil && st.PTYReady()
		})
		startSized := func(cols, rows uint16, termProg string) (*exec.Cmd, *os.File) {
			t.Helper()
			cmd := exec.CommandContext(t.Context(), os.Args[0], "viewer", info.ID, info.RunID)
			cmd.Env = append(os.Environ(), "TERM=xterm-256color", "TERM_PROGRAM="+termProg, "OSC7577_TOKEN=")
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

		ternCmd, ternTTY := startSized(225, 63, "tern")
		deadline := time.AfterFunc(6*time.Second, func() {
			if ternCmd.Process != nil {
				_ = ternCmd.Process.Kill()
			}
		})
		defer deadline.Stop()
		until(t, ternTTY, "READY")
		// Active Tern replies to ?2048$p and sends its initial CSI 48 report.
		_, _ = ternTTY.WriteString("\x1b[?2048;2$y\x1b[48;63;225;1260;1800t")
		until(t, ternTTY, "INBAND:48;63;225;1260;1800t")

		// Passive Rex joins (132x78) and emits fragmented CSI 48 reports.
		rexCmd, rexTTY := startSized(132, 78, "rex")
		rexDeadline := time.AfterFunc(6*time.Second, func() {
			if rexCmd.Process != nil {
				_ = rexCmd.Process.Kill()
			}
		})
		defer rexDeadline.Stop()
		until(t, rexTTY, "READY")
		_, _ = rexTTY.WriteString("\x1b[48;78;")
		time.Sleep(15 * time.Millisecond)
		_, _ = rexTTY.WriteString("132;1560;1056t")
		// Deterministic FIFO barrier: toggle local wheel capture on passive Rex
		// so the supervisor is guaranteed to have processed the split ?2048
		// report before Readiness/SendReady run.
		_, _ = rexTTY.WriteString("\x13w")
		until(t, rexTTY, wheelMode)
		_, _ = rexTTY.WriteString("\x13w")
		until(t, rexTTY, "\x1b[?1000l")

		// Also attach a passive Web/Open viewer sending a stray CSI 48 report.
		web := open(t, info)
		until(t, web, "READY")
		if _, err := web.Write([]byte("\x1b[48;40;100;0;0t")); err != nil {
			t.Fatal(err)
		}

		// Readiness must stay completely clean (no draft, InputSeq==0) and Web SendReady must succeed!
		st, err := Readiness(t.Context(), info.ID, info.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if !st.PTYReady() || st.UnsubmittedDraft || st.InputSeq != 0 {
			t.Fatalf("?2048 reports corrupted readiness before Web SendReady: %+v", st)
		}
		seq, err := SendReady(t.Context(), info.ID, info.RunID, "hello-web", st.InputSeq)
		if err != nil || seq != 1 {
			t.Fatalf("Web SendReady blocked after ?2048 reports: seq=%d err=%v", seq, err)
		}
		out := until(t, ternTTY, "MSG:hello-web")
		if strings.Contains(out, "INBAND:48;78;132;") || strings.Contains(out, "INBAND:48;40;100;") {
			t.Fatalf("passive Rex or Web ?2048 report leaked to harness: %q", out)
		}

		// Detach Tern -> terminalReset clears ?2048l.
		_, _ = ternTTY.Write([]byte{0x1d})
		ternDrain := drainViewer(t, ternCmd, ternTTY, true)
		if !strings.Contains(ternDrain, "\x1b[?2048l") {
			t.Fatalf("detach did not clear ?2048l: %q", ternDrain)
		}
		_, _ = rexTTY.Write([]byte{0x1d})
		drainViewer(t, rexCmd, rexTTY, true)
	})
}

type kittyTermSim struct {
	p    *ansi.Parser
	caps terminalCaps
}

func newKittyTermSim() *kittyTermSim {
	s := &kittyTermSim{p: ansi.NewParser()}
	s.p.SetDataSize(64)
	s.p.SetHandler(ansi.Handler{
		HandleEsc: func(cmd ansi.Cmd) { s.caps.handleEsc(cmd) },
		HandleCsi: func(cmd ansi.Cmd, params ansi.Params) { s.caps.handleCsi(cmd, params, true) },
	})
	return s
}

func (s *kittyTermSim) write(b []byte) {
	s.p.Parse(b)
}

func TestTTYCapsMainKittyAcrossAltScreen(t *testing.T) {
	t.Run("attach during alt-screen restores main Kitty stack before ?1049h", func(t *testing.T) {
		d := newDisplay(80, 24)
		defer d.vt.Close()

		d.output([]byte("\x1b[>1u\x1b[>5u\x1b[?1049h\x1b[>3ualt-child"))
		v, err := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, nil)
		if err != nil {
			t.Fatal(err)
		}
		sim := newKittyTermSim()
		initFrame := nextPaint(t, v)
		sim.write(initFrame)
		if !sim.caps.altScreen || !sim.caps.altKitty.equal(kittyStack{pushed: []uint8{3}}) || !sim.caps.mainKitty.equal(kittyStack{pushed: []uint8{1, 5}}) {
			t.Fatalf("attach during alt-screen lost Kitty stack: alt=%v altKitty=%+v mainKitty=%+v frame=%q",
				sim.caps.altScreen, sim.caps.altKitty, sim.caps.mainKitty, initFrame)
		}

		// Raw alt-screen exit lands directly on the restored main Kitty stack with no extra bytes.
		d.output([]byte("\x1b[?1049lmain-again"))
		exitFrame := nextPaint(t, v)
		sim.write(exitFrame)
		if string(exitFrame) != "\x1b[?1049lmain-again" {
			t.Fatalf("unexpected raw alt-exit mutation: %q", exitFrame)
		}
		if sim.caps.altScreen || !sim.caps.mainKitty.equal(kittyStack{pushed: []uint8{1, 5}}) {
			t.Fatalf("main Kitty stack lost after raw ?1049l: alt=%v mainKitty=%+v", sim.caps.altScreen, sim.caps.mainKitty)
		}
	})

	t.Run("picker terminalReset and redraw during alt-screen preserves main Kitty stack", func(t *testing.T) {
		for _, altPush := range []string{"", "\x1b[>7u"} {
			d := newDisplay(80, 24)
			v, err := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, nil)
			if err != nil {
				t.Fatal(err)
			}
			sim := newKittyTermSim()
			sim.write(nextPaint(t, v))

			d.output([]byte("\x1b[>1u\x1b[?1049h" + altPush + "editor"))
			sim.write(nextPaint(t, v))

			// Picker open emits terminalReset (clearing both alt and main Kitty stacks).
			sim.write([]byte(terminalReset))
			if sim.caps.altScreen || !sim.caps.mainKitty.isZero() || !sim.caps.altKitty.isZero() {
				t.Fatalf("terminalReset did not clear both Kitty stacks: alt=%v main=%+v alt=%+v", sim.caps.altScreen, sim.caps.mainKitty, sim.caps.altKitty)
			}

			// Picker cancel runs Op:"redraw" (v.alt=false, v.caps.resetTerminalState(), d.refresh(v)).
			v.alt = false
			v.focusMode = false
			v.syncModes = true
			v.caps.resetTerminalState()
			d.refresh(v)
			redrawFrame := nextPaint(t, v)
			sim.write(redrawFrame)
			if !sim.caps.altScreen || !sim.caps.mainKitty.equal(kittyStack{pushed: []uint8{1}}) {
				t.Fatalf("redraw during alt-screen (altPush=%q) did not restore mainKitty: alt=%v main=%+v frame=%q",
					altPush, sim.caps.altScreen, sim.caps.mainKitty, redrawFrame)
			}
			wantAlt := kittyStack{}
			if altPush != "" {
				wantAlt = kittyStack{pushed: []uint8{7}}
			}
			if !sim.caps.altKitty.equal(wantAlt) {
				t.Fatalf("redraw during alt-screen (altPush=%q) wrong altKitty=%+v want %+v", altPush, sim.caps.altKitty, wantAlt)
			}

			// Harness exits alt-screen child via raw ?1049l: main Kitty [1] remains intact.
			d.output([]byte("\x1b[?1049lback-to-harness"))
			sim.write(nextPaint(t, v))
			if sim.caps.altScreen || !sim.caps.mainKitty.equal(kittyStack{pushed: []uint8{1}}) {
				t.Fatalf("post-picker raw ?1049l lost main Kitty stack (altPush=%q): alt=%v main=%+v",
					altPush, sim.caps.altScreen, sim.caps.mainKitty)
			}
			d.vt.Close()
		}
	})

	t.Run("main Kitty divergence during alt scrollback reconciles on split raw ?1049l exit", func(t *testing.T) {
		d := newDisplay(80, 10)
		defer d.vt.Close()
		v, err := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 10}, nil)
		if err != nil {
			t.Fatal(err)
		}
		sim := newKittyTermSim()
		sim.write(nextPaint(t, v))

		var altLines bytes.Buffer
		altLines.WriteString("\x1b[>1u\x1b[?1049h")
		for i := range 20 {
			fmt.Fprintf(&altLines, "alt-%02d\r\n", i)
		}
		d.output(altLines.Bytes())
		sim.write(nextPaint(t, v))

		// Enter local scrollback on alt screen; harness exits alt, changes mainKitty [1]->[2], re-enters alt.
		d.scroll(v, 5)
		nextPaint(t, v)
		d.output([]byte("\x1b[?1049l\x1b[<1u\x1b[>2u\x1b[?1049hre-alt"))
		if v.out.count != 0 {
			t.Fatal("scrolled viewer should not receive live alt frames")
		}

		// Return live on alt screen: prevAlt==true && v.alt==true, so mainKittyDesynced is recorded.
		d.scroll(v, 0)
		sim.write(nextPaint(t, v))
		if !v.caps.mainKittyDesynced {
			t.Fatal("expected mainKittyDesynced after alt->main->alt change during scrollback")
		}

		// Raw split ?1049l exit reconciles mainKitty once parser returns to ground.
		d.output([]byte("\x1b[?1049l\x1b[3"))
		sim.write(nextPaint(t, v))
		d.output([]byte("1mrestored"))
		sim.write(nextPaint(t, v))
		if sim.caps.altScreen || !sim.caps.mainKitty.equal(kittyStack{pushed: []uint8{2}}) || v.caps.mainKittyDesynced {
			t.Fatalf("split raw ?1049l did not reconcile desynced mainKitty: alt=%v main=%+v desynced=%v",
				sim.caps.altScreen, sim.caps.mainKitty, v.caps.mainKittyDesynced)
		}
	})

	t.Run("plain non-Kitty alt-screen session emits zero Kitty escapes", func(t *testing.T) {
		d := newDisplay(80, 24)
		defer d.vt.Close()
		d.output([]byte("\x1b[?1049hplain-alt"))
		v, err := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, nil)
		if err != nil {
			t.Fatal(err)
		}
		frame := nextPaint(t, v)
		for _, seq := range []string{"\x1b[<", "\x1b[>", "\x1b[="} {
			if bytes.Contains(frame, []byte(seq)) {
				t.Fatalf("non-Kitty alt-screen join emitted %q: %q", seq, frame)
			}
		}
	})
}

func TestTTYCapsTerminalResetClosesOSC8(t *testing.T) {
	altExitIdx := strings.Index(terminalReset, "\x1b[?1049l")
	osc8Idx := strings.Index(terminalReset, "\x1b]8;;\x1b\\")
	if altExitIdx < 0 || osc8Idx < 0 || osc8Idx < altExitIdx {
		t.Fatalf("terminalReset must emit OSC 8 reset after ?1049l: %q", terminalReset)
	}

	cases := []struct {
		name   string
		before string
	}{
		{"main-open-link", "\x1b]8;id=l1;https://example.com/main\x1b\\linked-text"},
		{"alt-open-link", "\x1b[?1049h\x1b]8;id=l2;https://example.com/alt\x1b\\alt-linked"},
		{"both-screens-open-links", "\x1b]8;id=m;https://example.com/m\x1b\\m\x1b[?1049h\x1b]8;id=a;https://example.com/a\x1b\\a"},
		{"interrupted-osc8-introducer", "\x1b]8;id=half;https://example.com"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			emu := cvt.NewEmulator(80, 24)
			defer emu.Close()
			_, _ = emu.WriteString(tc.before)
			_, _ = emu.WriteString(terminalReset)
			_, _ = emu.WriteString("\x1b[2J\x1b[Hafter-reset")
			if emu.IsAltScreen() {
				t.Fatal("terminalReset left emulator in alt screen")
			}
			for x := range len("after-reset") {
				c := emu.CellAt(x, 0)
				if c.Content != string("after-reset"[x]) {
					t.Fatalf("cell %d = %q, want %q", x, c.Content, string("after-reset"[x]))
				}
				if !c.Link.IsZero() {
					t.Fatalf("cell %d inherited leaked OSC 8 link %+v", x, c.Link)
				}
			}
		})
	}
}
