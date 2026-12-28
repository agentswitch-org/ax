//go:build darwin || linux

package broker

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

func TestKeyNativeKittyShortcutsAndProtocolCollisions(t *testing.T) {
	// 1. Extended Kitty shortcut encodings: Flag 4 alternate keys, Flag 16 text,
	//    NumLock/CapsLock, Flag 8 Ctrl press between doubled Ctrl-s, lossless
	//    non-AX chord fallback, and swallowing Kitty w release after Ctrl-s w.
	cases := []struct {
		name      string
		keys      string
		forwarded string
		actions   string
	}{
		{"flag16-a-no-event", "\x1b[115;5u\x1b[97;1;97u", "", "pick"},
		{"flag16-w-no-event", "\x1b[115;5u\x1b[119;1;119u", "", "wheel"},
		{"flag16-ctrl-s-and-detach", "\x1b[115;5;19u\x1b[93;5;29u", "\x1b[115;5;19u", "detach"},
		{"flag4-alt-keys-pick", "\x1b[115::115;5:1u\x1b[97::97;1:1;97u", "", "pick"},
		{"numlock-ctrl-s-a", "\x1b[115;133:1u\x1b[97;129:1;97u", "", "pick"},
		{"numlock-ctrl-s-w", "\x1b[115;133u\x1b[119;129u", "", "wheel"},
		{"numlock-detach", "\x1b[93;133:1u", "", "detach"},
		{"capslock-ctrl-s-ctrl-s", "\x1b[115;69:1u\x1b[115;69:1u", "\x1b[115;69:1u", ""},
		{"capslock-a-not-pick", "\x1b[115;5u\x1b[97;65u", "\x1b[115;5u\x1b[97;65u", ""},
		{"ctrl-shift-s-not-prefix", "\x1b[115;6ua", "\x1b[115;6ua", ""},
		{"alt-ctrl-s-not-prefix", "\x1b[115;7ua", "\x1b[115;7ua", ""},
		{"flag8-doubled-ctrl-s-with-ctrl-repress",
			"\x1b[115;5:1u\x1b[115;5:3u\x1b[57442;1:3u\x1b[57442;5:1u\x1b[115;5:1u",
			"\x1b[115;5:1u", ""},
		{"flag8-non-ax-chord-preserves-releases",
			"\x1b[115;5:1u\x1b[115;5:3u\x1b[57442;1:3u\x1b[102;1:1u",
			"\x1b[115;5:1u\x1b[115;5:3u\x1b[57442;1:3u\x1b[102;1:1u", ""},
		{"flag2-ctrl-s-w-swallows-w-release",
			"\x1b[115;5:1u\x1b[115;5:3u\x1b[119;1:1u\x1b[119;1:3ux",
			"x", "wheel"},
		// Async CSI, OSC, DCS, APC replies and ?1003h hover motion during pending Ctrl-s.
		{"cpr-during-ctrl-s", "\x13\x1b[24;1Ra", "\x1b[24;1R", "pick"},
		{"da1-during-ctrl-s", "\x13\x1b[?62;1;2ca", "\x1b[?62;1;2c", "pick"},
		{"decrqm-during-ctrl-s", "\x13\x1b[?2004;1$yw", "\x1b[?2004;1$y", "wheel"},
		{"kitty-query-reply-during-ctrl-s", "\x13\x1b[?0ua", "\x1b[?0u", "pick"},
		{"color-scheme-notif-during-ctrl-s", "\x13\x1b[?997;1na", "\x1b[?997;1n", "pick"},
		{"mok-reply-during-ctrl-s", "\x13\x1b[>4;2ma", "\x1b[>4;2m", "pick"},
		{"osc11-st-during-ctrl-s", "\x13\x1b]11;rgb:1111/2222/3333\x1b\\a", "\x1b]11;rgb:1111/2222/3333\x1b\\", "pick"},
		{"osc10-bel-during-ctrl-s", "\x13\x1b]10;rgb:ffff/ffff/ffff\x07w", "\x1b]10;rgb:ffff/ffff/ffff\x07", "wheel"},
		{"osc5522-status-during-ctrl-s", "\x13\x1b]5522;type=alive:status=OK\x1b\\a", "\x1b]5522;type=alive:status=OK\x1b\\", "pick"},
		{"dcs-xtversion-during-ctrl-s", "\x13\x1bP>|ghostty 1.0\x1b\\a", "\x1bP>|ghostty 1.0\x1b\\", "pick"},
		{"apc-kitty-gfx-during-ctrl-s", "\x13\x1b_Gi=31;OK\x1b\\a", "\x1b_Gi=31;OK\x1b\\", "pick"},
		{"sgr-hover-during-ctrl-s", "\x13\x1b[<35;10;5Ma", "", "mouse(\x1b[<35;10;5M)pick"},
		{"urxvt-hover-during-ctrl-s", "\x13\x1b[67;10;5Mw", "", "mouse(\x1b[67;10;5M)wheel"},
		{"alt-close-bracket-no-prefix-no-stall", "\x1b]x", "\x1b]x", ""},
		{"ctrl-s-then-alt-close-bracket-text", "\x13\x1b]x", "\x13\x1b]x", ""},
		{"aborted-osc-during-ctrl-s-then-detach", "\x13\x1b]11;rgb:1\x1b\x1b[93;5u", "\x13\x1b]11;rgb:1\x1b", "detach"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for split := range len(tc.keys) + 1 {
				in := terminalInput{localScroll: true, mouseRouting: true, rows: 24}
				var fwd, act strings.Builder
				for _, chunk := range []string{tc.keys[:split], tc.keys[split:]} {
					a, err := in.feed([]byte(chunk), func(req request) error {
						switch req.Op {
						case "write":
							fwd.Write(req.Data)
						case "mouse":
							fmt.Fprintf(&act, "mouse(%s)", req.Data)
						default:
							act.WriteString(req.Op)
						}
						return nil
					})
					if err != nil {
						t.Fatalf("split %d: %v", split, err)
					}
					act.WriteString(a)
				}
				if fwd.String() != tc.forwarded || act.String() != tc.actions {
					t.Fatalf("split %d: fwd=%q act=%q, want %q / %q", split, fwd.String(), act.String(), tc.forwarded, tc.actions)
				}
			}
		})
	}

	// 2. Timeout flush for Ctrl-s + Alt+] / Alt+P / Alt+_ and Kitty prefix tail + ESC.
	for _, tc := range []struct{ seq, want string }{
		{"\x13\x1b]", "\x13\x1b]"},
		{"\x13\x1bP", "\x13\x1bP"},
		{"\x13\x1b_", "\x13\x1b_"},
		{"\x1b[115;5:1u\x1b[115;5:3u\x1b", "\x1b[115;5:1u\x1b[115;5:3u\x1b"},
	} {
		in := terminalInput{localScroll: true, mouseRouting: true, rows: 24}
		var out bytes.Buffer
		send := func(req request) error {
			if req.Op == "write" {
				out.Write(req.Data)
			}
			return nil
		}
		if _, err := in.feed([]byte(tc.seq), send); err != nil {
			t.Fatal(err)
		}
		if !in.hasTimeoutPending() {
			t.Fatalf("%q did not arm timeout flush", tc.seq)
		}
		if err := in.flushTimeout(send); err != nil {
			t.Fatal(err)
		}
		if out.String() != tc.want || in.hasTimeoutPending() {
			t.Fatalf("%q timeout flush = %q (pending=%v), want %q", tc.seq, out.String(), in.hasTimeoutPending(), tc.want)
		}
	}

	// 3. CSI = u with zero params resets Kitty flags to 0 per specification.
	d := newDisplay(80, 24)
	defer d.vt.Close()
	d.output([]byte("\x1b[=5u\x1b[=u"))
	if !d.caps.mainKitty.isZero() {
		t.Fatalf("CSI = u did not reset Kitty flags: %+v", d.caps.mainKitty)
	}
}

func TestKeyNativeScrollControlsAndKittyPassiveKeys(t *testing.T) {
	// 1. Kitty event-type (:1 press, :2 repeat, :3 release swallowed) and lock modifiers
	//    for Shift-PgUp, Shift-PgDn, and Shift-End across all split boundaries.
	scrollCases := []struct {
		keys, forwarded, actions string
	}{
		{"\x1b[5;2:1~\x1b[5;2:2~\x1b[5;2:3~", "", "scroll9scroll9"},
		{"\x1b[6;2:1~\x1b[6;2:2~\x1b[6;2:3~", "", "scroll-9scroll-9"},
		{"\x1b[1;2:1F\x1b[1;2:3F\x1b[4;2:1~\x1b[4;2:3~\x1b[8;2:1~\x1b[8;2:3~", "", "livelivelive"},
		{"\x1b[5;130:1~\x1b[6;66:1~\x1b[1;194:1F", "", "scroll9scroll-9live"},
		{"\x1b[5;5~\x1b[5;6:1~", "\x1b[5;5~\x1b[5;6:1~", ""}, // Ctrl-PgUp / Ctrl-Shift-PgUp untouched
	}
	for _, tc := range scrollCases {
		for split := range len(tc.keys) + 1 {
			in := terminalInput{localScroll: true, mouseRouting: true, rows: 10}
			var fwd, act strings.Builder
			for _, chunk := range []string{tc.keys[:split], tc.keys[split:]} {
				a, err := in.feed([]byte(chunk), func(req request) error {
					if req.Op == "write" {
						fwd.Write(req.Data)
					} else {
						act.WriteString(req.Op)
						if req.Lines != 0 {
							fmt.Fprint(&act, req.Lines)
						}
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				act.WriteString(a)
			}
			if fwd.String() != tc.forwarded || act.String() != tc.actions {
				t.Fatalf("%q split %d: fwd=%q act=%q, want %q / %q", tc.keys, split, fwd.String(), act.String(), tc.forwarded, tc.actions)
			}
		}
	}

	// 2. Kitty bare modifiers (Shift/Cmd/Ctrl) and key releases (:3) never promote
	//    passive panes, exit scrollback, or dirty primary readiness, while still
	//    forwarding cleanly on live primary and keeping isTerminalProtocolReply false.
	for _, passiveKey := range [][]byte{
		[]byte("\x1b[57441;2:1u"), // Left Shift press
		[]byte("\x1b[57441;1:3u"), // Left Shift release
		[]byte("\x1b[57444;9:1u"), // Left Super/Cmd press
		[]byte("\x1b[57442;5:1u"), // Left Ctrl press
		[]byte("\x1b[13;1:3u"),    // Enter release
		[]byte("\x1b[1;1:3A"),     // Up arrow release
	} {
		if isTerminalProtocolReply(passiveKey) {
			t.Fatalf("Kitty passive key %q must not be classified as protocol reply", passiveKey)
		}
	}

	pipeR, pipeW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pipeR.Close()
	defer pipeW.Close()
	readFD := int(pipeR.Fd())
	if err := unix.SetNonblock(readFD, true); err != nil {
		t.Fatal(err)
	}
	drainPipe := func() []byte {
		var out []byte
		var buf [1024]byte
		for {
			n, rErr := unix.Read(readFD, buf[:])
			if n > 0 {
				out = append(out, buf[:n]...)
			}
			if rErr == unix.EINTR {
				continue
			}
			break
		}
		return out
	}

	d := newDisplay(80, 10)
	defer d.vt.Close()
	sup := &supervisor{master: pipeW, display: d, exited: make(chan struct{})}
	v1, err := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 10}, nil)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, v1)
	v2, err := d.join(nil, 2, request{Viewport: true, Cols: 60, Rows: 10}, nil)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, v2)

	var lines bytes.Buffer
	for i := range 30 {
		fmt.Fprintf(&lines, "row-%02d\r\n", i)
	}
	d.output(lines.Bytes())
	nextPaint(t, v1)
	nextPaint(t, v2)

	// On passive v2: Shift + Cmd + Ctrl press/release and Enter release drop cleanly without stealing ownership
	// across arbitrary terminalInput partitions (including 1-byte chunks) and direct Op:"write" splits from CSI onward.
	for _, seq := range [][]byte{
		[]byte("\x1b[57444;9:1u"), // Cmd press for Cmd-click
		[]byte("\x1b[57441;2:1u"), // Shift press for Shift-PgUp
		[]byte("\x1b[57441;1:3u"), // Shift release
		[]byte("\x1b[13;1:3u"),    // key release
	} {
		for pIdx, chunks := range deterministicPartitions(seq) {
			in := terminalInput{localScroll: true, mouseRouting: true, rows: 10}
			for _, ch := range chunks {
				if _, err := in.feed(ch, func(req request) error {
					parts, err := d.inputParts(v2, nil, req, v2.intent.feedComplete)
					if err != nil || len(parts) != 0 {
						t.Fatalf("passive %q e2e partition %d leaked: parts=%+v err=%v", seq, pIdx, parts, err)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
		}
		for split := 2; split <= len(seq); split++ {
			for _, ch := range [][]byte{seq[:split], seq[split:]} {
				if len(ch) == 0 {
					continue
				}
				parts, err := d.inputParts(v2, nil, request{Op: "write", Data: ch}, v2.intent.feedComplete)
				if err != nil || len(parts) != 0 {
					t.Fatalf("passive %q direct split %d leaked: parts=%+v err=%v", seq, split, parts, err)
				}
			}
		}
	}
	if d.viewers[0] != v1 {
		t.Fatal("passive Kitty modifier/release stole primary ownership")
	}

	// On scrolled-back primary v1: Shift press + Shift-PgUp + releases stay in scrollback!
	d.scroll(v1, 8)
	nextPaint(t, v1)
	in := terminalInput{localScroll: true, mouseRouting: true, rows: 10}
	if _, err := in.feed([]byte("\x1b[57441;2:1u\x1b[5;2:1~\x1b[5;2:3~\x1b[57441;1:3u"), func(req request) error {
		if req.Op == "scroll" {
			d.scroll(v1, req.Lines)
			return nil
		}
		parts, err := d.inputParts(v1, nil, req, v1.intent.feedComplete)
		if err != nil {
			return err
		}
		return sup.writeViewerParts(v1, parts)
	}); err != nil {
		t.Fatal(err)
	}
	if v1.history == nil {
		t.Fatal("Shift-PgUp under Kitty Flag 8 exited scrollback")
	}
	if got := drainPipe(); len(got) != 0 {
		t.Fatalf("scrollback Kitty Shift-PgUp leaked bytes to PTY: %q", got)
	}

	// Return live on v1: submit draft, then Enter release and Cmd tap forward to PTY
	// without re-dirtying UnsubmittedDraft!
	d.scroll(v1, 0)
	nextPaint(t, v1)
	for _, write := range [][]byte{[]byte("hi\r"), []byte("\x1b[13;1:3u"), []byte("\x1b[57444;9:1u")} {
		parts, err := d.inputParts(v1, nil, request{Op: "write", Data: write}, v1.intent.feedComplete)
		if err != nil {
			t.Fatal(err)
		}
		if err := sup.writeViewerParts(v1, parts); err != nil {
			t.Fatal(err)
		}
	}
	if got := string(drainPipe()); got != "hi\r\x1b[13;1:3u\x1b[57444;9:1u" {
		t.Fatalf("live primary dropped Kitty modifier/release: %q", got)
	}
	if sup.viewer.hasDraft() || sup.inputSeq != 1 {
		t.Fatalf("live primary release/modifier dirtied readiness: draft=%v seq=%d", sup.viewer.hasDraft(), sup.inputSeq)
	}
}

func TestKeyNativeBracketedPasteSafetyAndRecovery(t *testing.T) {
	pipeR, pipeW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pipeR.Close()
	defer pipeW.Close()
	readFD := int(pipeR.Fd())
	if err := unix.SetNonblock(readFD, true); err != nil {
		t.Fatal(err)
	}
	drainPipe := func() []byte {
		var out []byte
		var buf [4096]byte
		for {
			n, rErr := unix.Read(readFD, buf[:])
			if n > 0 {
				out = append(out, buf[:n]...)
			}
			if rErr == unix.EINTR {
				continue
			}
			break
		}
		return out
	}

	d := newDisplay(80, 24)
	defer d.vt.Close()
	sup := &supervisor{master: pipeW, display: d, exited: make(chan struct{})}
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
	d.output([]byte("\x1b[?2004h\x1b[?1004h\x1b[?1002h\x1b[?1006h\x1b[?2048h"))
	nextPaint(t, v1)

	deliver := func(v *viewer, req request) {
		t.Helper()
		parts, err := d.inputParts(v, nil, req, v.intent.feedComplete)
		if err != nil {
			t.Fatal(err)
		}
		if err := sup.writeViewerParts(v, parts); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Multi-chunk bracketed paste on v1 must NOT have focus/reply/resize/mouse
	//    from another viewer (or promotion focus-in on chunk 2) spliced into pasted bytes,
	//    while literal escape text inside v1's own paste stays verbatim!
	deliver(v1, request{Op: "write", Data: []byte("\x1b[200~chunk-one-")})
	deliver(v2, request{Op: "write", Data: []byte("\x1b[I")})                 // focus-in on v2 during v1's open paste
	deliver(v2, request{Op: "write", Data: []byte("\x1b[24;1R")})             // CPR from promoted v2 during open paste
	deliver(v2, request{Op: "write", Data: []byte("\x1b[48;24;80;100;100t")}) // ?2048 from v2 during open paste
	deliver(v2, request{Op: "mouse", Data: []byte("\x1b[<0;10;5M")})          // mouse during open paste
	deliver(v1, request{Op: "write", Data: []byte("literal-\x1b[24;1R-end")}) // literal escape inside v1's paste
	deliver(v1, request{Op: "write", Data: []byte("-chunk-two\x1b[201~")})    // close paste
	if got := string(drainPipe()); got != "\x1b[200~chunk-one-literal-\x1b[24;1R-end-chunk-two\x1b[201~" {
		t.Fatalf("protocol/mouse bytes spliced into active bracketed paste: %q", got)
	}
	if sup.viewer.inPaste || !sup.viewer.hasDraft() {
		t.Fatalf("post-paste state wrong: inPaste=%v draft=%v", sup.viewer.inPaste, sup.viewer.hasDraft())
	}
	deliver(v1, request{Op: "write", Data: []byte("\r")})
	_ = drainPipe()
	if sup.viewer.hasDraft() {
		t.Fatal("plain CR did not clear completed paste draft")
	}

	// 2. Viewer disconnecting mid-bracketed-paste closes paste cleanly on PTY,
	//    unblocks surviving viewer mouse, and keeps UnsubmittedDraft fail-closed.
	deliver(v1, request{Op: "write", Data: []byte("\x1b[200~aborted-paste")})
	_ = drainPipe()
	if !sup.viewer.inPaste || !v1.inPaste {
		t.Fatal("expected open bracketed paste")
	}
	sup.closeViewerPendingSequences(v1)
	if got := string(drainPipe()); got != ansi.BracketedPasteEnd {
		t.Fatalf("disconnect mid-paste did not write BracketedPasteEnd: %q", got)
	}
	if sup.viewer.inPaste || sup.viewer.pendingSequence() || !sup.viewer.hasDraft() {
		t.Fatalf("disconnect mid-paste state wrong: inPaste=%v pending=%v draft=%v",
			sup.viewer.inPaste, sup.viewer.pendingSequence(), sup.viewer.hasDraft())
	}
	// Surviving viewer promoted and mouse immediately works.
	focusSeq, _ := d.leaveSync(v1, nil)
	if len(focusSeq) > 0 {
		_ = sup.writePTY(focusSeq)
	}
	_ = drainPipe()
	deliver(v2, request{Op: "mouse", Data: []byte("\x1b[<0;12;5M")})
	if got := string(drainPipe()); got != "\x1b[<0;12;5M" {
		t.Fatalf("mouse stayed blocked on surviving viewer after mid-paste disconnect: %q", got)
	}
	// Clear draft on v2.
	deliver(v2, request{Op: "write", Data: []byte("\r")})
	_ = drainPipe()

	// 3. Programmatic send() rejects embedded (and nested) \x1b[201~ explicitly
	//    with ErrInvalidInput BEFORE any draft mutation, inputSeq bump, Interrupt,
	//    opening marker, or Enter!
	seqBefore := sup.inputSeq
	lastAtBefore := sup.lastInputAt
	for _, bad := range []request{
		{Data: []byte("safe\x1b[201~evil"), Enter: true},
		{Data: []byte("\x1b[201~"), Enter: true},
		{Data: []byte("nested\x1b[20\x1b[201~1~evil"), Enter: true, Interrupt: true},
	} {
		err := sup.send(bad)
		if !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), "bracketed paste end") {
			t.Fatalf("send(%q) = %v, want ErrInvalidInput mentioning bracketed paste end", bad.Data, err)
		}
		if got := drainPipe(); len(got) != 0 {
			t.Fatalf("rejected send(%q) wrote bytes to PTY: %q", bad.Data, got)
		}
		if sup.viewer.hasDraft() || sup.inputSeq != seqBefore || !sup.lastInputAt.Equal(lastAtBefore) {
			t.Fatalf("rejected send(%q) mutated state: draft=%v seq=%d/%d", bad.Data, sup.viewer.hasDraft(), sup.inputSeq, seqBefore)
		}
	}
	// Verify readSendReply validates Invalid receipts cleanly and rejects contradictions.
	info := Info{ID: "sess-1", RunID: strings.Repeat("a", 32)}
	for _, tc := range []struct {
		name string
		ack  reply
		want error
	}{
		{"valid invalid", result(info, fmt.Errorf("%w: bad paste", ErrInvalidInput)), ErrInvalidInput},
		{"contradictory invalid+staged", reply{Info: info, Error: "bad", Invalid: true, Staged: true}, ErrDeliveryUnknown},
		{"contradictory invalid+notready", reply{Info: info, Error: "bad", Invalid: true, NotReady: true}, ErrDeliveryUnknown},
		{"empty error with invalid", reply{Info: info, Invalid: true}, ErrDeliveryUnknown},
	} {
		var buf bytes.Buffer
		if err := writeMessage(&buf, tc.ack); err != nil {
			t.Fatal(err)
		}
		var gotReply reply
		err := readSendReply(&buf, request{Op: "send_ready", ID: info.ID, RunID: info.RunID, Data: []byte("x"), ExpectInputSeq: 1}, &gotReply)
		if err == nil {
			err = gotReply.err()
		}
		if !errors.Is(err, tc.want) {
			t.Fatalf("readSendReply(%s) = %v, want %v", tc.name, err, tc.want)
		}
	}
	// Ordinary literal programmatic send (including multiline & ESC[200~ text) stays intact.
	if err := sup.send(request{Data: []byte("line1\nline2 \x1b[200~ok")}); err != nil {
		t.Fatalf("ordinary literal send failed: %v", err)
	}
	if got, want := string(drainPipe()), "\x1b[200~line1\nline2 \x1b[200~ok\x1b[201~"; got != want {
		t.Fatalf("ordinary literal send mutated: got %q want %q", got, want)
	}
	deliver(v2, request{Op: "write", Data: []byte("\r")})
	_ = drainPipe()

	// 4. DECSTR clears DECCKM (?1l), scroll margins, and wrap modes without moving cursor,
	//    while preserving ?2004 bracketed paste.
	d.output([]byte("\x1b[?1h\x1b[?2004h\x1b[2;10r\x1b[5;6H\x1b[!p"))
	for v2.out.count > 0 {
		nextPaint(t, v2)
	}
	if d.modes[ansi.ModeCursorKeys] {
		t.Fatal("DECSTR did not clear ModeCursorKeys")
	}
	if !d.modes[ansi.ModeBracketedPaste] {
		t.Fatal("DECSTR unexpectedly cleared ModeBracketedPaste")
	}
	if d.top != 0 || d.bottom != 24 || d.vt.CursorPosition() != uv.Pos(5, 4) {
		t.Fatalf("DECSTR margins/cursor wrong: top=%d bottom=%d pos=%v", d.top, d.bottom, d.vt.CursorPosition())
	}
}

func TestKeyNativeOSC8SafetyAndWrappedClickableLabels(t *testing.T) {
	// 1. Safe URI schemes allowed; executable / script / malformed schemes rejected.
	for _, okURL := range []string{
		"https://example.com/docs?q=1#top",
		"https://example.com/docs;v=2;lang=en?q=1#top",
		"HTTP://localhost:8080/api",
		"file:///Users/dev/src/main.go#L42",
		"file:///tmp/a;b.txt#L5",
		"file://devbox.local/Users/dev/proj%201/main.go:42:10",
		"mailto:dev@example.com",
	} {
		l := uv.Link{URL: okURL, Params: "id=ok1"}
		if got := sanitizeLink(l); got != l {
			t.Fatalf("sanitizeLink rejected safe URL %q", okURL)
		}
	}
	for _, badURL := range []string{
		"javascript:alert(1)",
		"javascript:alert(1);x=2",
		"JaVaScRiPt:alert(1)",
		" javascript:alert(1)",
		"data:text/html,<script>alert(1)</script>",
		"vbscript:msgbox(1)",
		"blob:https://example.com/uuid",
		"xyz://run-cmd;arg=1",
		"shortcuts://run-shortcut?name=pwn",
		"ssh://user@evil.example",
		"smb://evil.example/share",
		"file://user@host/etc/passwd",
		"file:/etc/passwd",
		"file://host:80/etc/passwd",
		"https://evil.example/a\x7fb",
		"https://",
		"https:not-a-host",
		"https://example.com/a b",
		"not-a-uri",
		"mailto:",
	} {
		if got := sanitizeLink(uv.Link{URL: badURL}); got != (uv.Link{}) {
			t.Fatalf("sanitizeLink accepted unsafe URL %q: %+v", badURL, got)
		}
	}

	// 1b. Valid OSC 8 URIs with literal semicolons survive passive projection,
	//     full replay, redraw, and scrollback reflow verbatim, while raw 0x7f
	//     spoofing and unsafe semicolon schemes are rejected and close prior links!
	{
		const semiURL = "https://example.com/docs;v=2;lang=en?q=1#top"
		const semiFile = "file:///tmp/a;b.txt#L5"
		ds := newDisplay(50, 6)
		defer ds.vt.Close()
		po, _ := ds.join(nil, 1, request{Viewport: true, Cols: 50, Rows: 6}, nil)
		ps, _ := ds.join(nil, 2, request{Viewport: true, Cols: 50, Rows: 6}, nil)
		nextPaint(t, po)
		nextPaint(t, ps)

		// Feed fragmented ST + BEL semicolon links, followed by unsafe semicolon
		// scheme, raw 0x7f spoof, and aborted semicolon link superseded by plain link.
		stream := "\x1b]8;id=m1;" + semiURL + "\x1b\\SEMI1\x1b]8;;\x1b\\ " +
			"\x1b]8;;" + semiFile + "\x07SEMI2\x1b]8;;xyz://cmd;arg=1\x1b\\BLOCKED\x1b]8;;\x1b\\\r\n" +
			"\x1b]8;;https://evil.example/a\x7fb\x1b\\SPOOF\x1b]8;;\x1b\\ " +
			"\x1b]8;;https://example.com/old;v=1\x1b]8;;https://example.com/new\x1b\\NEW\x1b]8;;\x1b\\"
		for i := range len(stream) {
			ds.output([]byte{stream[i]})
			for po.out.count > 0 {
				nextPaint(t, po)
			}
		}
		var passiveOut bytes.Buffer
		for ps.out.count > 0 {
			passiveOut.Write(nextPaint(t, ps))
		}
		checkSemi := func(label string, frame []byte) {
			t.Helper()
			if bytes.Contains(frame, []byte{0x7f}) {
				t.Fatalf("%s leaked internal 0x7f sentinel: %q", label, frame)
			}
			for _, want := range []string{
				"\x1b]8;id=m1;" + semiURL + "\x1b\\SEMI1\x1b]8;;\x1b\\",
				"\x1b]8;;" + semiFile + "\x1b\\SEMI2\x1b]8;;\x1b\\",
				"\x1b]8;;https://example.com/new\x1b\\NEW\x1b]8;;\x1b\\",
			} {
				if !bytes.Contains(frame, []byte(want)) {
					t.Fatalf("%s missing preserved OSC 8 %q in %q", label, want, frame)
				}
			}
			for _, bad := range []string{"xyz://", "evil.example", "old;v=1"} {
				if bytes.Contains(frame, []byte(bad)) {
					t.Fatalf("%s leaked forbidden link %q in %q", label, bad, frame)
				}
			}
		}
		checkSemi("passive-semicolon", passiveOut.Bytes())

		// Full replay on fresh joiner.
		fresh, _ := ds.join(nil, 3, request{Viewport: true, Cols: 50, Rows: 6}, nil)
		checkSemi("full-replay-semicolon", nextPaint(t, fresh))

		// Push into scrollback and verify reflowed paintHistory preserves literal semicolons!
		for i := range 8 {
			ds.output([]byte(fmt.Sprintf("\r\npad-%d", i)))
			nextPaint(t, po)
		}
		ds.scroll(po, 20)
		checkSemi("scrollback-semicolon", nextPaint(t, po))
		ds.scroll(po, 0)
		nextPaint(t, po)
	}

	// 2. Valid link followed by javascript: link closes prior link; aborted unsafe
	//    OSC 8 immediately followed by CSI 2 J does not wedge d.erasing (scrollback).
	d := newDisplay(30, 4)
	defer d.vt.Close()
	owner, _ := d.join(nil, 1, request{Viewport: true, Cols: 30, Rows: 4}, nil)
	peer, _ := d.join(nil, 2, request{Viewport: true, Cols: 30, Rows: 4}, nil)
	nextPaint(t, owner)
	nextPaint(t, peer)
	d.output([]byte("\x1b]8;;https://safe.example\x1b\\OK\x1b]8;;javascript:alert(1)\x1b\\NOPE\x1b]8;;\x1b\\"))
	nextPaint(t, owner)
	pFrame := nextPaint(t, peer)
	if bytes.Contains(pFrame, []byte("javascript:")) {
		t.Fatalf("unsafe javascript: OSC 8 leaked to passive viewer: %q", pFrame)
	}
	pEmu := assertNoOpenLink(t, 30, 4, pFrame)
	assertCellLink(t, pEmu, 0, 0, "O", "https://safe.example", "")
	assertCellLink(t, pEmu, 2, 0, "N", "", "")

	// Aborted invalid OSC 8 + CSI 2 J must still reset d.erasing so scrollback continues.
	d.output([]byte("\x1b]8;;javascript:x\x1b[2J\x1b[Hline0\r\nline1\r\nline2\r\nline3\r\nline4\r\nline5"))
	nextPaint(t, owner)
	if d.erasing {
		t.Fatal("aborted unsafe OSC 8 + ED 2 left d.erasing stuck true")
	}
	d.scroll(owner, 10)
	histFrame := nextPaint(t, owner)
	if !bytes.Contains(histFrame, []byte("line0")) {
		t.Fatalf("scrollback lost after aborted unsafe OSC 8 + ED 2: %q", histFrame)
	}
	d.scroll(owner, 0)
	nextPaint(t, owner)

	// 3. 3-row wrapped clickable OSC 8 label WITHOUT id= across wide-glyph early wraps
	//    on BOTH row 0 and row 1 stays ONE unbroken OSC 8 span even when repainting over
	//    stale text, in both live passive projection AND scrollback reflow!
	dw := newDisplay(10, 5)
	defer dw.vt.Close()
	pw, _ := dw.join(nil, 1, request{Viewport: true, Cols: 10, Rows: 5}, nil)
	sw, _ := dw.join(nil, 2, request{Viewport: true, Cols: 10, Rows: 5}, nil)
	nextPaint(t, pw)
	swInit := nextPaint(t, sw)

	// Populate stale text across rows 0..2 first.
	dw.output([]byte("ZZZZZZZZZZ\r\nYYYYYYYYYY\r\nXXXXXXXXXX"))
	nextPaint(t, pw)
	staleFrame := nextPaint(t, sw)

	const wrapURL = "https://example.com/wrapped-wide"
	// Row 0: "123456789" (9 cols, wraps before '界')
	// Row 1: "界1234567" (2+7 = 9 cols, wraps before '界')
	// Row 2: "界tail" (2+4 = 6 cols)
	dw.output([]byte("\x1b[H\x1b]8;;" + wrapURL + "\x1b\\123456789界1234567界tail\x1b]8;;\x1b\\\x1b[K"))
	nextPaint(t, pw)
	wideUpdate := nextPaint(t, sw)
	if got := bytes.Count(wideUpdate, []byte(wrapURL)); got != 1 {
		t.Fatalf("3-row wide-glyph wrapped OSC 8 split into %d spans on passive repaint: %q", got, wideUpdate)
	}
	wEmu, wWT := replayWithWraps(t, 10, 5, swInit, staleFrame, wideUpdate)
	if !wWT.rowAt(0).wrapped || wWT.rowAt(0).wrapCols != 9 || !wWT.rowAt(1).wrapped || wWT.rowAt(1).wrapCols != 9 || wWT.rowAt(2).wrapped {
		t.Fatalf("expected 3-row early wraps at col 9, got r0=%+v r1=%+v r2=%+v", wWT.rowAt(0), wWT.rowAt(1), wWT.rowAt(2))
	}
	if termLine(wEmu, 0) != "123456789" || termLine(wEmu, 1) != "界1234567" || termLine(wEmu, 2) != "界tail" {
		t.Fatalf("stale cells survived 3-row wide-glyph repaint: %q", wEmu.String())
	}
	assertCellLink(t, wEmu, 8, 0, "9", wrapURL, "")
	assertCellLink(t, wEmu, 9, 0, " ", "", "")
	assertCellLink(t, wEmu, 0, 1, "界", wrapURL, "")
	assertCellLink(t, wEmu, 8, 1, "7", wrapURL, "")
	assertCellLink(t, wEmu, 9, 1, " ", "", "")
	assertCellLink(t, wEmu, 0, 2, "界", wrapURL, "")
	assertCellLink(t, wEmu, 5, 2, "l", wrapURL, "")
	assertCellLink(t, wEmu, 6, 2, " ", "", "")

	// Scroll 3-row wide-glyph wrapped link into history and repaint over stale scrollback at width 10.
	for i := range 6 {
		dw.output([]byte(fmt.Sprintf("\r\nfiller-%d", i)))
		nextPaint(t, pw)
		if sw.out.count > 0 {
			nextPaint(t, sw)
		}
	}
	dw.scroll(sw, 50)
	h3Frame := nextPaint(t, sw)
	if got := bytes.Count(h3Frame, []byte(wrapURL)); got != 1 {
		t.Fatalf("3-row wide-glyph wrapped OSC 8 split into %d spans in paintHistory: %q", got, h3Frame)
	}
	h3Emu := assertNoOpenLink(t, 10, 5, h3Frame)
	assertCellLink(t, h3Emu, 8, 0, "9", wrapURL, "")
	assertCellLink(t, h3Emu, 9, 0, " ", "", "")
	assertCellLink(t, h3Emu, 0, 1, "界", wrapURL, "")
	assertCellLink(t, h3Emu, 8, 1, "7", wrapURL, "")
	assertCellLink(t, h3Emu, 9, 1, " ", "", "")
	assertCellLink(t, h3Emu, 0, 2, "界", wrapURL, "")
	assertCellLink(t, h3Emu, 5, 2, "l", wrapURL, "")

	// Reflow at narrower 7 cols ("hello 界 world" -> "hello " + "界 world").
	dh := newDisplay(20, 4)
	defer dh.vt.Close()
	ph, _ := dh.join(nil, 1, request{Viewport: true, Cols: 20, Rows: 4}, nil)
	nh, _ := dh.join(nil, 2, request{Viewport: true, Cols: 7, Rows: 4}, nil)
	nextPaint(t, ph)
	nextPaint(t, nh)
	dh.output([]byte("\x1b]8;;" + wrapURL + "\x1b\\hello 界 world\x1b]8;;\x1b\\\r\np1\r\np2\r\np3\r\np4\r\np5"))
	nextPaint(t, ph)
	nextPaint(t, nh)
	dh.scroll(nh, 50)
	hFrame := nextPaint(t, nh)
	if got := bytes.Count(hFrame, []byte(wrapURL)); got != 1 {
		t.Fatalf("wide-glyph wrapped OSC 8 split into %d spans in paintHistory: %q", got, hFrame)
	}
	hEmu := assertNoOpenLink(t, 7, 4, hFrame)
	assertCellLink(t, hEmu, 0, 0, "h", wrapURL, "")
	assertCellLink(t, hEmu, 5, 0, " ", wrapURL, "")
	assertCellLink(t, hEmu, 6, 0, " ", "", "")
	assertCellLink(t, hEmu, 0, 1, "界", wrapURL, "")
	assertCellLink(t, hEmu, 3, 1, "w", wrapURL, "")

	// 4. Unclosed raw OSC 8 on primary main screen before entering alt screen emits
	//    osc8Reset BEFORE ?1049h so main screen cannot retain a leaked open link.
	da := newDisplay(40, 6)
	defer da.vt.Close()
	va, _ := da.join(nil, 1, request{Viewport: true, Cols: 40, Rows: 6}, nil)
	nextPaint(t, va)
	da.output([]byte("\x1b]8;;https://open.example\x1b\\unclosed"))
	nextPaint(t, va)
	da.output([]byte("\x1b[?1049halt-view"))
	nextPaint(t, va)
	va.alt = false
	va.linkOpen = true
	va.syncModes = true
	da.refresh(va)
	altFrame := string(nextPaint(t, va))
	altIdx := strings.Index(altFrame, "\x1b[?1049h")
	firstClose := strings.Index(altFrame, osc8Reset)
	if altIdx < 0 || firstClose < 0 || firstClose > altIdx {
		t.Fatalf("did not close main-screen link before ?1049h: %q", altFrame)
	}
}

func TestKeyNativeOSC52PrivacyAndReadiness(t *testing.T) {
	smallST := []byte("\x1b]52;c;aGVsbG8=\x1b\\")
	smallBEL := []byte("\x1b]52;c;aGVsbG8=\x07")
	emptyST := []byte("\x1b]52;c;\x1b\\")
	largeST := append([]byte("\x1b]52;c;"), bytes.Repeat([]byte("QUFB"), 2000)...)
	largeST = append(largeST, "\x1b\\"...)

	// 1. OSC 52 replies are NOT no-op protocol replies; queries are rejected by classifyOSC52.
	for _, rep := range [][]byte{smallST, smallBEL, emptyST} {
		if isTerminalProtocolReply(rep) {
			t.Fatalf("OSC 52 reply %q wrongly treated as no-op protocol reply", rep)
		}
	}
	if cls := classifyOSC52([]byte("\x1b]52;c;?\x07")); cls != escReject {
		t.Fatalf("OSC 52 query accepted by classifyOSC52: %v", cls)
	}

	// 2. Primary draft guard: ST-terminated OSC 52 sets draft + bumps inputSeq,
	//    and subsequent plain CR clears draft (no backslash trap from ST '\\').
	for _, rep := range [][]byte{smallST, smallBEL, emptyST} {
		for pIdx, parts := range deterministicPartitions(rep) {
			var s supervisor
			for _, ch := range parts {
				s.noteViewerWrite(ch)
			}
			if !s.viewer.hasDraft() || s.inputSeq == 0 {
				t.Fatalf("OSC 52 %q partition %d failed draft guard: draft=%v seq=%d", rep, pIdx, s.viewer.hasDraft(), s.inputSeq)
			}
			s.noteViewerWrite([]byte("\r"))
			if s.viewer.hasDraft() {
				t.Fatalf("plain CR after OSC 52 %q partition %d left draft stuck", rep, pIdx)
			}
		}
	}

	// 3. Per-client privacy: live primary receives large chunked OSC 52 verbatim;
	//    passive, pending, and scrolled-back viewers drop 100% without stealing ownership.
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	d := newDisplay(80, 12)
	defer d.vt.Close()
	v1, err := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 12}, master)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, v1)
	v2, err := d.join(nil, 2, request{Viewport: true, Cols: 60, Rows: 12}, master)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, v2)

	var gotPrimary []byte
	for pos := 0; pos < len(largeST); pos += 137 {
		end := min(len(largeST), pos+137)
		parts, err := d.inputParts(v1, master, request{Op: "write", Data: largeST[pos:end]}, v1.intent.feedComplete)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range parts {
			gotPrimary = append(gotPrimary, p.data...)
		}
	}
	if !bytes.Equal(gotPrimary, largeST) {
		t.Fatalf("live primary OSC 52 corrupted: got len=%d want %d", len(gotPrimary), len(largeST))
	}

	// Passive viewer sending OSC 52 across arbitrary splits drops 100% and never steals fit.
	for _, rep := range [][]byte{smallST, smallBEL, emptyST} {
		for pIdx, parts := range deterministicPartitions(rep) {
			in := terminalInput{localScroll: true, mouseRouting: true, rows: 12}
			for _, ch := range parts {
				if _, err := in.feed(ch, func(req request) error {
					out, err := d.inputParts(v2, master, req, v2.intent.feedComplete)
					if err != nil || len(out) != 0 {
						t.Fatalf("passive OSC 52 %q partition %d leaked: out=%+v err=%v", rep, pIdx, out, err)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if d.viewers[0] != v1 {
				t.Fatalf("passive OSC 52 %q partition %d stole primary ownership", rep, pIdx)
			}
		}
	}

	// 3b. Repeated back-to-back fragmented valid OSC 52 replies across arbitrary splits
	//     arrive intact on live primary and drop 100% on passive!
	repeated := append(append(bytes.Clone(smallST), smallBEL...), emptyST...)
	for pIdx, chunks := range deterministicPartitions(repeated) {
		var got []byte
		in := terminalInput{localScroll: true, mouseRouting: true, rows: 12}
		for _, ch := range chunks {
			if _, err := in.feed(ch, func(req request) error {
				parts, err := d.inputParts(v1, master, req, v1.intent.feedComplete)
				if err != nil {
					return err
				}
				for _, p := range parts {
					got = append(got, p.data...)
				}
				return nil
			}); err != nil {
				t.Fatalf("repeated primary partition %d: %v", pIdx, err)
			}
		}
		if !bytes.Equal(got, repeated) {
			t.Fatalf("repeated primary OSC 52 partition %d: got %q want %q", pIdx, got, repeated)
		}
	}
	for pIdx, chunks := range deterministicPartitions(repeated) {
		in := terminalInput{localScroll: true, mouseRouting: true, rows: 12}
		for _, ch := range chunks {
			if _, err := in.feed(ch, func(req request) error {
				parts, err := d.inputParts(v2, master, req, v2.intent.feedComplete)
				if err != nil || len(parts) != 0 {
					t.Fatalf("repeated passive OSC 52 partition %d leaked: parts=%+v err=%v", pIdx, parts, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		if d.viewers[0] != v1 {
			t.Fatalf("repeated passive OSC 52 partition %d stole primary", pIdx)
		}
	}

	// 3c. Malformed and over-limit (>64 KiB) OSC 52 replies on BOTH passive and live primary
	//     MUST drop completely: zero bytes to PTY, zero draft, zero viewer promotion,
	//     and zero leak into the next client's input!
	overLimitST := append([]byte("\x1b]52;c;"), bytes.Repeat([]byte("QUFB"), (maxOSC5522DataBytes/4)+500)...)
	overLimitST = append(overLimitST, "\x1b\\"...)
	overLimitBEL := append([]byte("\x1b]52;c;"), bytes.Repeat([]byte("QUFB"), (maxOSC5522DataBytes/4)+500)...)
	overLimitBEL = append(overLimitBEL, 0x07)
	malformedReplies := [][]byte{
		[]byte("\x1b]52;xyz;aGVsbG8=\x1b\\"),
		[]byte("\x1b]52;c\x07"),
		[]byte("\x1b]52;c;?\x07"),
		[]byte("\x1b]52;c;aGVs!evil\r\x1b\\"),
		[]byte("\x1b]52;c;bad space\x07"),
		[]byte("\x1b]52;c;aGVs\x18"),
		overLimitST,
		overLimitBEL,
	}
	for _, bad := range malformedReplies {
		for _, target := range []*viewer{v2, v1} {
			for pos := 0; pos < len(bad); pos += 4096 {
				end := min(len(bad), pos+4096)
				parts, err := d.inputParts(target, master, request{Op: "write", Data: bad[pos:end]}, target.intent.feedComplete)
				if err != nil || len(parts) != 0 {
					t.Fatalf("malformed/over-limit OSC 52 (len=%d, primary=%v) leaked parts=%+v err=%v", len(bad), target == v1, parts, err)
				}
			}
			if d.viewers[0] != v1 {
				t.Fatalf("malformed/over-limit OSC 52 (len=%d) promoted passive viewer", len(bad))
			}
			if target.caps.inOSC52 || len(target.caps.osc52Buf) != 0 {
				t.Fatalf("malformed/over-limit OSC 52 left sticky state: inOSC52=%v buf=%d", target.caps.inOSC52, len(target.caps.osc52Buf))
			}
		}
	}
	// Verify recovery right after over-limit/malformed: ordinary input and valid OSC 52 work cleanly!
	partsAfterBad, err := d.inputParts(v1, master, request{Op: "write", Data: smallST}, v1.intent.feedComplete)
	if err != nil || len(partsAfterBad) != 1 || !bytes.Equal(partsAfterBad[0].data, smallST) {
		t.Fatalf("valid OSC 52 failed after over-limit discard: parts=%+v err=%v", partsAfterBad, err)
	}
	// Unterminated OSC 52 buffered on v1 must NOT leak into v2's next input!
	if parts, err := d.inputParts(v1, master, request{Op: "write", Data: []byte("\x1b]52;c;dW50ZXJtaW5hdGVk")}, v1.intent.feedComplete); err != nil || len(parts) != 0 {
		t.Fatalf("unterminated OSC 52 emitted partial bytes: parts=%+v err=%v", parts, err)
	}
	nextClientParts, err := d.inputParts(v2, master, request{Op: "write", Data: []byte("next-client\r")}, v2.intent.feedComplete)
	if err != nil {
		t.Fatal(err)
	}
	var nextClientBytes []byte
	for _, p := range nextClientParts {
		nextClientBytes = append(nextClientBytes, p.data...)
	}
	if string(nextClientBytes) != "next-client\r" {
		t.Fatalf("unterminated OSC 52 leaked into next client input: %q", nextClientBytes)
	}
	nextPaint(t, v2)
	nextPaint(t, v1)
	// Restore v1 as primary via typing and verify its unterminated OSC 52 was discarded.
	if _, err := d.inputParts(v1, master, request{Op: "write", Data: []byte("\x1b[I")}, v1.intent.feedComplete); err != nil {
		t.Fatal(err)
	}
	if d.viewers[0] != v2 {
		t.Fatal("focus-in stole primary from v2")
	}
	if _, err := d.inputParts(v1, master, request{Op: "write", Data: []byte("ok\r")}, v1.intent.feedComplete); err != nil {
		t.Fatal(err)
	}
	nextPaint(t, v1)
	nextPaint(t, v2)

	// Scrolled-back primary drops delayed OSC 52 without exiting scrollback.
	var hist bytes.Buffer
	for i := range 30 {
		fmt.Fprintf(&hist, "h-%02d\r\n", i)
	}
	d.output(hist.Bytes())
	nextPaint(t, v1)
	nextPaint(t, v2)
	d.scroll(v1, 10)
	nextPaint(t, v1)
	if out, err := d.inputParts(v1, master, request{Op: "write", Data: smallST}, v1.intent.feedComplete); err != nil || len(out) != 0 || v1.history == nil {
		t.Fatalf("scrolled-back OSC 52 leaked or exited history: out=%+v hist=%v err=%v", out, v1.history != nil, err)
	}
	d.scroll(v1, 0)
	nextPaint(t, v1)

	// Bracketed paste containing literal OSC 52 stays verbatim!
	pastedOSC52 := append(append([]byte(ansi.BracketedPasteStart), smallST...), ansi.BracketedPasteEnd...)
	parts, err := d.inputParts(v1, master, request{Op: "write", Data: pastedOSC52}, v1.intent.feedComplete)
	if err != nil || len(parts) != 1 || !bytes.Equal(parts[0].data, pastedOSC52) {
		t.Fatalf("bracketed paste with literal OSC 52 altered: parts=%+v err=%v", parts, err)
	}

	// Aborted OSC 52 followed by focus-in never swallows focus-in and never steals ownership.
	aborted := []byte("\x1b]52;c;aGVs\x1b[I")
	if _, err := d.inputParts(v2, master, request{Op: "write", Data: aborted}, v2.intent.feedComplete); err != nil {
		t.Fatal(err)
	}
	if !v2.focused || d.viewers[0] != v1 {
		t.Fatalf("aborted OSC 52 focus state wrong: focused=%v ownerV1=%v", v2.focused, d.viewers[0] == v1)
	}
	// Promote v2 via typing for the primary OSC 52 broadcast isolation check below.
	if _, err := d.inputParts(v2, master, request{Op: "write", Data: []byte("a")}, v2.intent.feedComplete); err != nil {
		t.Fatal(err)
	}
	nextPaint(t, v2)
	nextPaint(t, v1)

	// 4. Multi-chunk large harness -> viewer OSC 52 write passes verbatim to live primary
	//    and NEVER leaks to passive or late joiners.
	payload := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("secret-clipboard-line\n"), 1200))
	oscWrite := "\x1b]52;c;" + payload + "\x1b\\"
	var primaryGot bytes.Buffer
	for pos := 0; pos < len(oscWrite); pos += 4096 {
		end := min(len(oscWrite), pos+4096)
		d.output([]byte(oscWrite[pos:end]))
		for v2.out.count > 0 {
			primaryGot.Write(nextPaint(t, v2))
		}
		for v1.out.count > 0 {
			if f := nextPaint(t, v1); bytes.Contains(f, []byte("52;c;")) || bytes.Contains(f, []byte("c2VjcmV0")) {
				t.Fatalf("large OSC 52 write leaked to passive viewer: %q", f)
			}
		}
	}
	if primaryGot.String() != oscWrite {
		t.Fatalf("live primary large OSC 52 write corrupted: got len=%d want %d", primaryGot.Len(), len(oscWrite))
	}
}

func TestKeyNativeRealTmuxPrefixAndControls(t *testing.T) {
	tmuxPath, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}
	sockDir, err := os.MkdirTemp("/tmp", "ax-kn-tm-")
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
	logPath := filepath.Join(t.TempDir(), "keynative.hex")
	spec.Cols, spec.Rows = 80, 24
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
			if strings.Contains(string(out), "operation not permitted") || strings.Contains(err.Error(), "operation not permitted") {
				t.Skipf("tmux blocked by sandbox: %v (%s)", err, out)
			}
			t.Fatalf("tmux %v failed: %v (%s)", args, err, out)
		}
		return string(out)
	}

	tmuxOut("-f", "/dev/null", "new-session", "-d", "-x", "80", "-y", "24", "-s", "k", os.Args[0], "viewer", inst.ID, inst.RunID)
	tmuxOut("set-option", "-g", "prefix", "C-s")
	tmuxOut("unbind-key", "C-b")
	tmuxOut("bind-key", "C-s", "send-prefix")
	tmuxOut("set-option", "-g", "extended-keys", "on")
	tmuxOut("set-option", "-g", "extended-keys-format", "csi-u")
	tmuxOut("set-option", "-g", "focus-events", "on")

	attach := exec.CommandContext(t.Context(), tmuxPath, "-S", sock, "attach-session", "-t", "k")
	attach.Env = cleanEnv
	clientTTY, err := pty.StartWithSize(attach, &pty.Winsize{Cols: 80, Rows: 25})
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
		return strings.TrimSpace(tmuxOut("display-message", "-p", "-t", "k:0.0", "#{mouse_any_flag}:#{mouse_sgr_flag}"))
	}

	eventually(t, func() bool {
		return strings.TrimSpace(tmuxOut("list-clients")) != "" &&
			strings.Contains(tmuxOut("capture-pane", "-p", "-t", "k:0.0"), "READY")
	})

	// 1. Inside tmux with prefix=C-s and bind C-s send-prefix:
	//    C-s C-s w reaches AX viewer as C-s w and toggles wheel capture!
	_, _ = clientTTY.Write([]byte{0x13, 0x13, 'w'})
	eventually(t, func() bool { return flags() == "1:1" })
	_, _ = clientTTY.Write([]byte{0x13, 0x13, 'w'})
	eventually(t, func() bool { return flags() == "0:0" })

	// 2. Delivering one literal Ctrl-s to harness through tmux(prefix=C-s) + AX(prefix=C-s)
	//    via two send-prefix pairs (C-s C-s, then C-s C-s).
	_, _ = clientTTY.Write([]byte{0x13, 0x13, 0x13, 0x13})
	eventually(t, func() bool {
		raw := readCapturedHex(t, logPath)
		return bytes.Contains(raw, []byte{0x13}) || bytes.Contains(raw, []byte("\x1b[115;5u"))
	})

	// 3. Guarded SendReady and unguarded Send explicitly reject embedded \x1b[201~
	//    before draft mutation or writing even the opening paste marker or Enter!
	beforeEnter := len(readCapturedHex(t, logPath))
	_, _ = clientTTY.Write([]byte{'\r'}) // clear draft from literal Ctrl-s
	eventually(t, func() bool {
		st, err := Readiness(t.Context(), inst.ID, inst.RunID)
		raw := readCapturedHex(t, logPath)
		return err == nil && st.PTYReady() && !st.UnsubmittedDraft &&
			len(raw) > beforeEnter && bytes.IndexByte(raw[beforeEnter:], '\r') >= 0
	})
	st, err := Readiness(t.Context(), inst.ID, inst.RunID)
	if err != nil {
		t.Fatal(err)
	}
	logBefore := readCapturedHex(t, logPath)
	if seq, err := SendReady(t.Context(), inst.ID, inst.RunID, "bad\x1b[201~evil", st.InputSeq); err == nil || seq != 0 || !strings.Contains(err.Error(), "bracketed paste end") {
		t.Fatalf("SendReady with embedded ESC[201~ = (seq=%d, err=%v), want explicit rejection", seq, err)
	}
	if err := Send(t.Context(), inst.ID, inst.RunID, "bad\x1b[201~evil", true, false); err == nil || !strings.Contains(err.Error(), "bracketed paste end") {
		t.Fatalf("Send with embedded ESC[201~ = %v, want explicit rejection", err)
	}
	stAfter, err := Readiness(t.Context(), inst.ID, inst.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if stAfter.InputSeq != st.InputSeq || stAfter.UnsubmittedDraft {
		t.Fatalf("rejected Send/SendReady mutated readiness: before=%+v after=%+v", st, stAfter)
	}
	if got := readCapturedHex(t, logPath); !bytes.Equal(got, logBefore) {
		t.Fatalf("rejected Send/SendReady wrote bytes to PTY: delta=%q", got[len(logBefore):])
	}
	// Ordinary literal SendReady still succeeds cleanly right afterward!
	if seq, err := SendReady(t.Context(), inst.ID, inst.RunID, "ordinary-literal-ok", stAfter.InputSeq); err != nil || seq != stAfter.InputSeq+1 {
		t.Fatalf("ordinary SendReady after rejection failed: seq=%d err=%v", seq, err)
	}
	eventually(t, func() bool {
		raw := readCapturedHex(t, logPath)
		return bytes.Contains(raw, []byte("\x1b[200~ordinary-literal-ok\x1b[201~\r"))
	})

	// 4. Verify 3-row wide-glyph wrapped OSC 8 label with literal semicolon URI plays back cleanly in real tmux.
	dw := newDisplay(10, 5)
	defer dw.vt.Close()
	po, _ := dw.join(nil, 1, request{Viewport: true, Cols: 10, Rows: 5}, nil)
	nextPaint(t, po)
	dw.output([]byte("ZZZZZZZZZZ\r\nYYYYYYYYYY\r\nXXXXXXXXXX"))
	nextPaint(t, po)
	const tmURL = "https://example.com/tm;v=2"
	dw.output([]byte("\x1b[H\x1b[44m\x1b]8;;" + tmURL + "\x1b\\123456789界1234567界tail\x1b]8;;\x1b\\\x1b[0m"))
	nextPaint(t, po)
	pf, _ := dw.join(nil, 2, request{Viewport: true, Cols: 10, Rows: 5}, nil)
	tmFrame := nextPaint(t, pf)
	if got := bytes.Count(tmFrame, []byte(tmURL)); got != 1 {
		t.Fatalf("3-row semicolon OSC 8 split into %d spans for tmux: %q", got, tmFrame)
	}
	frameFile := filepath.Join(sockDir, "wide.bin")
	if err := os.WriteFile(frameFile, tmFrame, 0o600); err != nil {
		t.Fatal(err)
	}
	tmuxOut("new-session", "-d", "-x", "10", "-y", "5", "-s", "w", "/bin/sh", "-c", fmt.Sprintf("cat %q; sleep 30", frameFile))
	eventually(t, func() bool {
		got := tmuxOut("capture-pane", "-p", "-J", "-t", "w:0.0")
		return strings.Contains(got, "123456789界1234567界tail")
	})

	_ = Send(t.Context(), inst.ID, inst.RunID, "CMD:quit", true, false)
}

func TestKeyNativeRealPTYMidPasteDisconnectAndOSC52(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	spec := isolate(t)
	logPath := filepath.Join(t.TempDir(), "pty-keynative.hex")
	spec.Argv = []string{exe, "mouse-harness", logPath}
	inst := start(t, spec)
	t.Cleanup(func() { _ = Stop(context.Background(), inst.ID, inst.RunID) })

	cmd1, tty1 := launchViewer(t, inst, "TERM_PROGRAM=rex", "OSC7577_TOKEN=")
	until(t, tty1, "READY")
	cmd2, tty2 := launchViewer(t, inst, "TERM_PROGRAM=tern", "OSC7577_TOKEN=")
	until(t, tty2, "READY")
	defer func() {
		_, _ = tty2.Write([]byte{0x1d})
		drainViewer(t, cmd2, tty2, true)
	}()

	eventually(t, func() bool {
		st, err := Readiness(t.Context(), inst.ID, inst.RunID)
		return err == nil && st.PTYReady() && !st.UnsubmittedDraft
	})

	// Enable SGR mouse on harness so we can verify mouse recovers on tty2 after tty1 drops mid-paste.
	st, err := Readiness(t.Context(), inst.ID, inst.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SendReady(t.Context(), inst.ID, inst.RunID, "CMD:sgr-on", st.InputSeq); err != nil {
		t.Fatal(err)
	}
	until(t, tty1, "SGR-ON")
	until(t, tty2, "SGR-ON")

	// Passive tty2 sending malformed, over-limit, and valid OSC 52 replies must drop 100%
	// without stealing ownership, dirtying drafts, or leaking into tty1's input.
	_, _ = tty2.WriteString("\x1b]52;c;cGFzc2l2ZS1zZWNyZXQ=\x1b\\")
	_, _ = tty2.WriteString("\x1b]52;c;bad!payload\r\x1b\\")
	over := append([]byte("\x1b]52;c;"), bytes.Repeat([]byte("QUFB"), (maxOSC5522DataBytes/4)+256)...)
	over = append(over, "\x1b\\"...)
	_, _ = tty2.Write(over)
	// Live primary tty1 sends a malformed OSC 52 (must drop with zero draft/leak),
	// then sends an ST-terminated valid OSC 52 reply and submits with plain CR -> draft clears cleanly!
	_, _ = tty1.WriteString("\x1b]52;c;bad!primary\r\x1b\\")
	_, _ = tty1.WriteString("\x1b]52;c;cHJpbWFyeS1vay0x\x1b\\")
	eventually(t, func() bool {
		return bytes.Contains(readCapturedHex(t, logPath), []byte("\x1b]52;c;cHJpbWFyeS1vay0x\x1b\\"))
	})
	captured := readCapturedHex(t, logPath)
	for _, forbidden := range []string{"cGFzc2l2ZS1zZWNyZXQ=", "bad!payload", "bad!primary", "QUFBQUFB"} {
		if bytes.Contains(captured, []byte(forbidden)) {
			t.Fatalf("forbidden OSC 52 payload %q leaked to harness PTY", forbidden)
		}
	}
	_, _ = tty1.WriteString("\r")
	eventually(t, func() bool {
		st, err := Readiness(t.Context(), inst.ID, inst.RunID)
		return err == nil && !st.UnsubmittedDraft
	})
	// Programmatic Send and SendReady over real supervisor socket reject payloads
	// containing \x1b[201~ explicitly with ErrInvalidInput BEFORE any draft/seq
	// mutation or PTY write (zero bytes, no opening marker, no Enter, no Interrupt).
	stBefore, err := Readiness(t.Context(), inst.ID, inst.RunID)
	if err != nil {
		t.Fatal(err)
	}
	logBefore := readCapturedHex(t, logPath)
	if err := Send(t.Context(), inst.ID, inst.RunID, "safe\x1b[201~evil", true, true); !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), "bracketed paste end") {
		t.Fatalf("Send(malformed) = %v, want ErrInvalidInput mentioning bracketed paste end", err)
	}
	if _, err := SendReady(t.Context(), inst.ID, inst.RunID, "nested\x1b[20\x1b[201~1~evil", stBefore.InputSeq); !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), "bracketed paste end") {
		t.Fatalf("SendReady(malformed) = %v, want ErrInvalidInput mentioning bracketed paste end", err)
	}
	stAfter, err := Readiness(t.Context(), inst.ID, inst.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if stAfter.InputSeq != stBefore.InputSeq || stAfter.UnsubmittedDraft {
		t.Fatalf("malformed Send/SendReady mutated readiness: before=%+v after=%+v", stBefore, stAfter)
	}
	if gotLog := readCapturedHex(t, logPath); !bytes.Equal(gotLog, logBefore) {
		t.Fatalf("malformed Send/SendReady wrote partial bytes to PTY: %q", gotLog[len(logBefore):])
	}
	// Ordinary literal SendReady succeeds immediately afterward with verbatim bytes.
	if _, err := SendReady(t.Context(), inst.ID, inst.RunID, "literal-ok\nline2", stAfter.InputSeq); err != nil {
		t.Fatalf("ordinary literal SendReady failed: %v", err)
	}
	eventually(t, func() bool {
		st, err := Readiness(t.Context(), inst.ID, inst.RunID)
		return err == nil && !st.UnsubmittedDraft &&
			bytes.Contains(readCapturedHex(t, logPath), []byte("\x1b[200~literal-ok\nline2\x1b[201~\r"))
	})

	// Ordinary keyboard bracketed paste on live primary remains 100% unaffected.
	_, _ = tty1.WriteString("\x1b[200~normal-kbd-paste\nline2\x1b[201~\r")
	eventually(t, func() bool {
		st, err := Readiness(t.Context(), inst.ID, inst.RunID)
		return err == nil && !st.UnsubmittedDraft &&
			bytes.Contains(readCapturedHex(t, logPath), []byte("\x1b[200~normal-kbd-paste\nline2\x1b[201~\r"))
	})

	// Primary tty1 opens a bracketed paste and crashes (SIGKILL) mid-paste before \x1b[201~!
	// Also send an unterminated OSC 52 from passive tty2 beforehand so promotion never leaks it.
	_, _ = tty2.WriteString("\x1b]52;c;dW50ZXJtaW5hdGVk")
	_, _ = tty1.WriteString("\x1b[200~half-pasted-text")
	eventually(t, func() bool {
		return bytes.Contains(readCapturedHex(t, logPath), []byte("\x1b[200~half-pasted-text"))
	})
	_ = cmd1.Process.Kill()
	_ = cmd1.Wait()
	_ = tty1.Close()

	// Supervisor must close the open paste with \x1b[201~, keep UnsubmittedDraft true
	// (never auto-submit!), promote tty2, and immediately allow mouse clicks on tty2!
	eventually(t, func() bool {
		return bytes.Contains(readCapturedHex(t, logPath), []byte("\x1b[200~half-pasted-text\x1b[201~"))
	})
	st, err = Readiness(t.Context(), inst.ID, inst.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if !st.UnsubmittedDraft {
		t.Fatal("mid-paste disconnect cleared UnsubmittedDraft without Enter")
	}
	// Wait for tty2 promotion snapshot (which mirrors ?1002h + ?1006h), then verify mouse works immediately
	// and completing tty2's previously passive partial OSC 52 with BEL after promotion still discards it!
	until(t, tty2, "\x1b[?1002h\x1b[?1006h")
	_, _ = tty2.WriteString("\x1b[<0;12;6M\x1b[<0;12;6m")
	eventually(t, func() bool {
		return bytes.Contains(readCapturedHex(t, logPath), []byte("\x1b[<0;12;6M"))
	})
	_, _ = tty2.WriteString("\x07after-promote\r")
	eventually(t, func() bool {
		st, err := Readiness(t.Context(), inst.ID, inst.RunID)
		return err == nil && !st.UnsubmittedDraft &&
			bytes.Contains(readCapturedHex(t, logPath), []byte("after-promote\r"))
	})
	if bytes.Contains(readCapturedHex(t, logPath), []byte("dW50ZXJtaW5hdGVk")) {
		t.Fatal("unterminated OSC 52 from passive tty2 leaked into PTY after promotion")
	}
}
