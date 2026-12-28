//go:build darwin || linux

package broker

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"charm.land/cvt"
	"github.com/creack/pty"
)

func TestTerminalInputFraming(t *testing.T) {
	const paste = "\x1b[200~abc\x13a\x1d\x1b[<64;1;2M\x1b[201~"
	for _, tc := range []struct{ keys, forwarded, actions string }{
		{"a\x13x\x13\x1b[A\x13a", "a\x13x\x13\x1b[A", "pick"},
		{"\x1b[115;5u\x1b[97u", "", "pick"},
		{"\x1b[27;5;115~z\x1b[115;5uA", "\x1b[27;5;115~z\x1b[115;5uA", ""},
		{paste + "\x1d", paste, "detach"},
		{"\x1b[\x1d", "\x1b[", "detach"},
		{"\x13\x1b[12;\x1d", "\x13\x1b[12;", "detach"},
		{"\x1b[\x13a", "\x1b[", "pick"},
		{"\x1b[12;\x1b[93;5u", "\x1b[12;", "detach"},
		{"\x1b[\x1b[115;5u\x1b[97u", "\x1b[", "pick"},
		{"\x1b[" + paste + "\x1d", "\x1b[" + paste, "detach"},
		{"\x1b[200~\x1b[\x1d\x13a\x1b[201~\x13a", "\x1b[200~\x1b[\x1d\x13a\x1b[201~", "pick"},
		{"\x13\x13a", "\x13a", ""},
		{"\x1b[115;5u\x1b[115;5ua", "\x1b[115;5ua", ""},
		{"\x1b[5~\x1b[<64;30;2M\x1b[<65;30;2M\x1b[5;2~\x1b[6;2~\x1b[1;2F", "\x1b[5~", "scroll3scroll-3scroll9scroll-9live"},
		{"\x13w", "\x13w", ""},
	} {
		for split := range len(tc.keys) + 1 {
			in := terminalInput{localScroll: true, rows: 10}
			var forwarded, actions strings.Builder
			for _, chunk := range []string{tc.keys[:split], tc.keys[split:]} {
				a, err := in.feed([]byte(chunk), func(req request) error {
					if req.Op == "write" {
						forwarded.Write(req.Data)
					} else {
						actions.WriteString(req.Op)
						if req.Lines != 0 {
							fmt.Fprint(&actions, req.Lines)
						}
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				actions.WriteString(a)
			}
			if forwarded.String() != tc.forwarded || actions.String() != tc.actions {
				t.Fatalf("%q split %d: forwarded %q actions %q", tc.keys, split, forwarded.String(), actions.String())
			}
		}
	}
	for _, tc := range []struct{ keys, forwarded, actions string }{
		{"\x13w\x1b[115;5u\x1b[119u\x1b[115;5u\x1b[119;1u", "", "wheelwheelwheel"},
		{"\x13\x13w", "\x13w", ""},
		{"\x13\x1b[Iw", "\x1b[I", "wheel"},
		{"\x1b[200~\x13w\x1b[<64;1;2M\x1b[32;10;5M\x1b[201~\x13w", "\x1b[200~\x13w\x1b[<64;1;2M\x1b[32;10;5M\x1b[201~", "wheel"},
		{"\x1b[5~\x1b[<64;30;2M\x1b[<68;30;2M\x1b[<80;30;2M\x1b[<65;30;2M\x1b[32;10;5M\x1b[5;2~\x1b[6;2~\x1b[1;2F", "\x1b[5~",
			"mouse(\x1b[<64;30;2M)mouse(\x1b[<68;30;2M)mouse(\x1b[<80;30;2M)mouse(\x1b[<65;30;2M)mouse(\x1b[32;10;5M)scroll9scroll-9live"},
	} {
		for split := range len(tc.keys) + 1 {
			in := terminalInput{localScroll: true, mouseRouting: true, rows: 10}
			var forwarded, actions strings.Builder
			for _, chunk := range []string{tc.keys[:split], tc.keys[split:]} {
				a, err := in.feed([]byte(chunk), func(req request) error {
					if req.Op == "write" {
						forwarded.Write(req.Data)
					} else {
						actions.WriteString(req.Op)
						if req.Op == "mouse" {
							fmt.Fprintf(&actions, "(%s)", req.Data)
						}
						if req.Lines != 0 {
							fmt.Fprint(&actions, req.Lines)
						}
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				actions.WriteString(a)
			}
			if forwarded.String() != tc.forwarded || actions.String() != tc.actions {
				t.Fatalf("mouseRouting %q split %d: forwarded %q actions %q (want %q / %q)", tc.keys, split, forwarded.String(), actions.String(), tc.forwarded, tc.actions)
			}
		}
	}
	// Same-read focus-in + click stays paired so server drops pre-promotion clicks.
	{
		in := terminalInput{localScroll: true, mouseRouting: true, rows: 10}
		var ops []string
		if _, err := in.feed([]byte("\x1b[I\x1b[<0;10;5M\x1b[<0;10;5m"), func(req request) error {
			ops = append(ops, fmt.Sprintf("%s:%s", req.Op, req.Data))
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if len(ops) != 2 || ops[0] != "write:\x1b[I\x1b[<0;10;5M" || ops[1] != "mouse:\x1b[<0;10;5m" {
			t.Fatalf("same-read focus+click framing: got %q", ops)
		}
	}
}

func TestTerminalFileDisplayRecords(t *testing.T) {
	const safe = "\x1b[6n\x1b]1337;CurrentDir=/work\a\x1b]52;c;aGk=\x1b\\界Ý"
	stream := "before\x1b]1337;File=inline=1;size=0:\a" + safe + "\x1b]1337;MultipartFile=inline=1\x1b\\\x1b]1337;FilePart=secret\a\x1b]1337;FileEnd\a\x9d1337;File=inline=1:secret\x9cafter"
	var abort fileFilter
	if got := string(abort.filter([]byte("prefix\x1b]1337;File=inline=1:secret\x1b"))) + string(abort.filter([]byte("[31mvisible"))); got != "prefix\x1b[31mvisible" {
		t.Fatalf("lost control after aborted OSC: %q", got)
	}
	for size := 1; size <= len(stream); size++ {
		var f fileFilter
		var got bytes.Buffer
		for rest := stream; len(rest) > 0; {
			n := min(len(rest), size)
			got.Write(f.filter([]byte(rest[:n])))
			rest = rest[n:]
		}
		if got.String() != "before"+safe+"after" {
			t.Fatalf("chunk %d: %q", size, got.String())
		}
	}
}

func TestTerminalHistoryBothScreens(t *testing.T) {
	d := newDisplay(18, 4)
	defer d.vt.Close()
	v, err := d.join(nil, 1, request{Viewport: true, Cols: 18, Rows: 4}, nil)
	if err != nil {
		t.Fatal(err)
	}
	peer := attachGrid(t, d, nil, 18, 4)
	term := cvt.NewEmulator(18, 4)
	defer term.Close()
	term.Write(nextPaint(t, v))
	nextPaint(t, peer)
	for _, alt := range []bool{false, true} {
		prefix := "main"
		if alt {
			prefix = "alt"
			for _, part := range []string{"\x1b[?10", "49h"} {
				d.output([]byte(part))
				term.Write(nextPaint(t, v))
			}
			nextPaint(t, peer)
		}
		for _, part := range []string{prefix + "1\r\n\x1b[3", "2m界2\x1b[m\r\n3\r\n4\r\n5\r\n6\r\n7"} {
			d.output([]byte(part))
			term.Write(nextPaint(t, v))
			nextPaint(t, peer)
		}
		for range 600 {
			d.output([]byte("\x1b[H\x1b[2J4\r\n5\r\n6\r\n7"))
			term.Write(nextPaint(t, v))
		}
		if peer.out.count != 0 {
			t.Fatal("identical repaint disturbed the projected terminal")
		}
		d.scroll(v, 3)
		term.Write(nextPaint(t, v))
		if !strings.HasPrefix(term.String(), prefix+"1\n界2") || term.CellAt(0, 1).Style.IsZero() || term.IsAltScreen() != alt {
			t.Fatalf("history (%t): %q", alt, term.String())
		}
		d.output([]byte("\r\nnew\x1b]1337;Fi"))
		if got := nextPaint(t, peer); !bytes.Contains(got, []byte("new")) || v.out.count != 0 {
			t.Fatalf("history froze peer or moved: %q", got)
		}
		d.scroll(v, -3)
		term.Write(nextPaint(t, v))
		d.output([]byte("le=inline=1:\a-after"))
		frame := nextPaint(t, v)
		term.Write(frame)
		nextPaint(t, peer)
		if strings.Contains(string(frame), "inline=") || term.String() != d.vt.String() || !strings.Contains(term.String(), "new-after") {
			t.Fatalf("resume: %q / %q", term.String(), d.vt.String())
		}
	}
	d.output([]byte("\x1b[?1049l"))
	term.Write(nextPaint(t, v))
	d.scroll(v, 100)
	term.Write(nextPaint(t, v))
	if term.IsAltScreen() || !strings.Contains(term.String(), "main1") || strings.Contains(term.String(), "alt1") {
		t.Fatalf("alternate polluted main: %q", term.String())
	}
}

func TestTerminalResizeToBottomReturnsLive(t *testing.T) {
	d := newDisplay(18, 4)
	defer d.vt.Close()
	attachGrid(t, d, nil, 18, 4)
	d.output([]byte("first row\r\nsecond\r\nthird\r\ndraft"))
	v, err := d.join(nil, 1, request{Viewport: true, Cols: 8, Rows: 3}, nil)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, v)
	d.scroll(v, 2)
	nextPaint(t, v)
	d.output([]byte("-live"))

	term := cvt.NewEmulator(8, 4)
	defer term.Close()
	if err := d.resize(v, nil, 8, 4); err != nil {
		t.Fatal(err)
	}
	term.Write(nextPaint(t, v))
	if got := term.String(); got != "first ro\nw\nsecond\nthird" {
		t.Fatalf("lost scroll position before the snapshot fit: %q", got)
	}

	// Widening eliminates the last wrap. Show current output, not the
	// snapshot's old draft, and continue following subsequent edits.
	term.Resize(18, 4)
	if err := d.resize(v, nil, 18, 4); err != nil {
		t.Fatal(err)
	}
	term.Write(nextPaint(t, v))
	if term.CursorHidden() || !strings.HasSuffix(term.String(), "draft-live") {
		t.Fatalf("did not return to the live prompt: %q", term.String())
	}
	d.output([]byte("!"))
	term.Write(nextPaint(t, v))
	if !strings.HasSuffix(term.String(), "draft-live!") {
		t.Fatalf("viewer stopped following edits: %q", term.String())
	}
}

func TestTerminalNativeWheelAndSizing(t *testing.T) {
	spec := isolate(t)
	spec.Argv[2] = `stty raw -echo; printf ready; while read -r line; do case "$line" in
 size) stty size;;
 lines) printf '\033[?1049h\033[?1000l\033]1337;File=inline=1;size=0:\007'; i=1; while [ "$i" -le 60 ]; do printf 'line%02d\r\n' "$i"; i=$((i+1)); done; printf end-live;;
 *) printf '<%s>' "$line";; esac; done`
	i := start(t, spec)
	first, a := launchViewer(t, i, "TERM_PROGRAM=rex", "OSC7577_TOKEN=")
	until(t, a, "ready")
	second, b := launchViewer(t, i, "TERM_PROGRAM=iTerm.app", "OSC7577_TOKEN=")
	deadline := time.AfterFunc(6*time.Second, func() { first.Process.Kill(); second.Process.Kill() })
	defer deadline.Stop()
	until(t, b, "ready")
	if err := pty.Setsize(b, &pty.Winsize{Cols: 127, Rows: 39}); err != nil {
		t.Fatal(err)
	}
	if got := until(t, b, "\x1b[?6l\x1b[r\x1b[?7h"); strings.Contains(got, "\x1b[2J") {
		t.Fatalf("passive resize emitted destructive ED2: %q", got)
	}
	b.WriteString("size\n")
	until(t, b, "39 127")
	until(t, a, "39 127")
	b.WriteString("lines\n")
	if got := until(t, b, "end-live"); strings.Contains(got, "1337;File") || strings.Contains(got, "\x1b[?1000h") || strings.Contains(got, "\x1b[?1006h") {
		t.Fatalf("unsafe probe or unexpected forced mouse tracking: %q", got)
	}
	if got := until(t, a, "end-live"); strings.Contains(got, "\x1b[?1000h") || strings.Contains(got, "\x1b[?1006h") {
		t.Fatalf("passive viewer received forced mouse tracking: %q", got)
	}
	// Opt in on passive viewer a only via Ctrl-s w; primary b keeps native selection/links.
	a.WriteString("\x13w")
	until(t, a, wheelMode)
	a.WriteString("\x1b[<6")
	a.WriteString("4;5;2M")
	// 60 numbered lines plus the live prompt: the 24-row viewport
	// starts at line 38; one wheel notch reveals lines 35–37.
	until(t, a, "line35")
	b.WriteString("still-live\n")
	if got := until(t, b, "<still-live>"); strings.Contains(got, "\x1b[?1000h") || strings.Contains(got, "\x1b[?1006h") {
		t.Fatalf("opt-in on passive viewer leaked mouse mode to primary: %q", got)
	}
	if info, ok := Lookup(i.ID); !ok || !slices.Equal(info.Clients, []int{first.Process.Pid, second.Process.Pid}) {
		t.Fatalf("resize, scroll or typing changed attachment order: %+v", info)
	}
	a.WriteString("\x1b[<65;5;2M")
	until(t, a, "<still-live>")
	a.WriteString("\x13w")
	until(t, a, "\x1b[?1000l")
	b.WriteString("\x1b[5;2~")
	if got := until(t, b, "line01"); strings.Contains(got, "\x1b[?1000h") || strings.Contains(got, "\x1b[?1006h") {
		t.Fatalf("scrollback forced mouse tracking without opt-in: %q", got)
	}
	a.WriteString("not-frozen\n")
	until(t, a, "<not-frozen>")
	b.WriteString("\x1b[1;2F")
	until(t, b, "<not-frozen>")
	b.WriteString("\x1d")
	drainViewer(t, second, b, true)
	a.WriteString("size\n")
	until(t, a, "24 80")
	a.WriteString("\x1d")
	drainViewer(t, first, a, true)
}

func TestTerminalThreeNativeSizes(t *testing.T) {
	spec := isolate(t)
	// A promotion includes the earlier size replies in its snapshot. Match
	// each reply to its command so a stale size cannot advance the next turn.
	spec.Argv[2] = `stty raw -echo; printf 'ready'; while read -r line; do printf '\r\n%s: ' "$line"; stty size; printf '\r\n'; done`
	i := start(t, spec)
	tern, a := launchViewer(t, i, "TERM_PROGRAM=tern", "OSC7577_TOKEN=")
	until(t, a, "ready")
	if err := pty.Setsize(a, &pty.Winsize{Cols: 210, Rows: 59}); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		if err := Send(t.Context(), i.ID, i.RunID, "init\n", false, false); err != nil {
			t.Fatal(err)
		}
		return strings.Contains(until(t, a, "\n\r\n"), "init: 59 210")
	})
	tmux, b := launchViewer(t, i, "TERM=tmux-256color", "OSC7577_TOKEN=")
	until(t, b, "ready")
	if err := pty.Setsize(b, &pty.Winsize{Cols: 239, Rows: 65}); err != nil {
		t.Fatal(err)
	}
	if got := until(t, b, "\x1b[?6l\x1b[r\x1b[?7h"); strings.Contains(got, "\x1b[2J") {
		t.Fatalf("passive resize emitted destructive ED2: %q", got)
	}
	rex, c := launchViewer(t, i, "TERM_PROGRAM=rex", "OSC7577_TOKEN=")
	deadline := time.AfterFunc(6*time.Second, func() { tern.Process.Kill(); tmux.Process.Kill(); rex.Process.Kill() })
	defer deadline.Stop()
	until(t, c, "ready")
	b.WriteString("tmux\n")
	until(t, b, "tmux: 65 239")
	a.WriteString("tern\n")
	until(t, a, "tern: 59 210")
	c.WriteString("rex\n")
	until(t, c, "rex: 24 80")
	// A focus notification, a delayed cursor reply and passive resize
	// must not undo the last intentional size transfer.
	b.WriteString("\x1b[O\x1b[12;")
	b.WriteString("42R")
	if err := pty.Setsize(b, &pty.Winsize{Cols: 240, Rows: 66}); err != nil {
		t.Fatal(err)
	}
	if got := until(t, b, "\x1b[?6l\x1b[r\x1b[?7h"); strings.Contains(got, "\x1b[2J") {
		t.Fatalf("passive resize emitted destructive ED2: %q", got)
	}
	if err := Send(t.Context(), i.ID, i.RunID, "probe\n", false, false); err != nil {
		t.Fatal(err)
	}
	until(t, c, "probe: 24 80")
	a.WriteString("tern-again\n")
	until(t, a, "tern-again: 59 210")
	if info, ok := Lookup(i.ID); !ok || info.PID != i.PID || len(info.Clients) != 3 {
		t.Fatalf("changed owner: %+v", info)
	}
	a.WriteString("\x1d")
	b.WriteString("\x1d")
	c.WriteString("\x1d")
	drainViewer(t, tern, a, true)
	drainViewer(t, tmux, b, true)
	drainViewer(t, rex, c, true)
}
