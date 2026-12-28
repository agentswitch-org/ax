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
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"charm.land/cvt"
	"github.com/creack/pty"
	"golang.org/x/term"
)

func TestZoomResizeLoopCoalescingAndSignals(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			mu       sync.Mutex
			curW     = 160
			curH     = 48
			applied  [][2]int
			stop     = make(chan struct{})
			winch    = make(chan os.Signal, 1)
			recheck  = make(chan struct{}, 1)
			syncReq  = make(chan chan error)
			loopDone = make(chan error, 1)
		)
		setSize := func(w, h int) {
			mu.Lock()
			curW, curH = w, h
			mu.Unlock()
		}
		getApplied := func() [][2]int {
			mu.Lock()
			defer mu.Unlock()
			out := make([][2]int, len(applied))
			copy(out, applied)
			return out
		}
		go func() {
			loopDone <- new(Client).runResizeLoop(
				stop, winch, recheck, syncReq, curW, curH,
				func() (int, int, error) {
					mu.Lock()
					defer mu.Unlock()
					return curW, curH, nil
				},
				func(w, h int) error {
					mu.Lock()
					applied = append(applied, [2]int{w, h})
					mu.Unlock()
					return nil
				},
			)
		}()
		synctest.Wait()

		// 1. Same-size / pixel-only SIGWINCH is a no-op and must not arm burst window.
		winch <- syscall.SIGWINCH
		synctest.Wait()
		if got := getApplied(); len(got) != 0 {
			t.Fatalf("same-size SIGWINCH emitted resize: %v", got)
		}

		// 2. Single isolated resize (Cmd++) applies immediately (0ms delay).
		setSize(130, 40)
		winch <- syscall.SIGWINCH
		synctest.Wait()
		if got := getApplied(); len(got) != 1 || got[0] != [2]int{130, 40} {
			t.Fatalf("single resize did not apply immediately: %v", got)
		}

		// 3. Rapid burst (5 steps in 80ms) coalesces intermediate steps; latest wins.
		burst := [][2]int{{118, 36}, {104, 32}, {90, 28}, {76, 24}, {64, 20}}
		for _, sz := range burst {
			time.Sleep(16 * time.Millisecond)
			setSize(sz[0], sz[1])
			select {
			case winch <- syscall.SIGWINCH:
			default:
			}
			synctest.Wait()
		}
		// Before settle elapses, none of the intermediate burst steps fired yet.
		if got := getApplied(); len(got) != 1 {
			t.Fatalf("rapid burst fired intermediate resizes before settle: %v", got)
		}
		time.Sleep(resizeSettleDelay + 5*time.Millisecond)
		synctest.Wait()
		if got := getApplied(); len(got) != 2 || got[1] != [2]int{64, 20} {
			t.Fatalf("rapid burst did not settle on latest 64x20: %v", got)
		}

		// 4. Rapid bounce (64x20 -> 120x36 -> 64x20 within settle window) produces no storm.
		time.Sleep(resizeBurstWindow + 5*time.Millisecond)
		setSize(120, 36)
		winch <- syscall.SIGWINCH
		synctest.Wait()
		time.Sleep(15 * time.Millisecond)
		setSize(150, 45)
		winch <- syscall.SIGWINCH
		synctest.Wait()
		time.Sleep(15 * time.Millisecond)
		setSize(120, 36)
		winch <- syscall.SIGWINCH
		synctest.Wait()
		time.Sleep(resizeSettleDelay + 5*time.Millisecond)
		synctest.Wait()
		if got := getApplied(); len(got) != 3 || got[2] != [2]int{120, 36} {
			t.Fatalf("rapid bounce did not settle cleanly on 120x36: %v", got)
		}

		// 5. SIGCONT recheck applies geometry changes immediately.
		setSize(145, 44)
		recheck <- struct{}{}
		synctest.Wait()
		if got := getApplied(); len(got) != 4 || got[3] != [2]int{145, 44} {
			t.Fatalf("SIGCONT recheck missed geometry update: %v", got)
		}

		// 6. Picker-return synchronous flush delivers pending burst geometry immediately.
		time.Sleep(10 * time.Millisecond)
		setSize(96, 30)
		winch <- syscall.SIGWINCH
		synctest.Wait()
		reply := make(chan error, 1)
		syncReq <- reply
		if err := <-reply; err != nil {
			t.Fatalf("syncReq error: %v", err)
		}
		if got := getApplied(); len(got) != 5 || got[4] != [2]int{96, 30} {
			t.Fatalf("picker sync flush did not deliver latest 96x30: %v", got)
		}

		close(stop)
		if err := <-loopDone; err != nil {
			t.Fatalf("loop shutdown error: %v", err)
		}
	})
}

func TestZoomResizeLoopTransientAlternateWidth(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &Client{viewport: true, data: make(chan []byte), err: io.EOF}
		stop := make(chan struct{})
		winch := make(chan os.Signal)
		done := make(chan error, 2)
		var mu sync.Mutex
		width, height := 117, 66
		setSize := func(w, h int) {
			mu.Lock()
			width, height = w, h
			mu.Unlock()
		}
		var applied [][2]int
		go func() { done <- (*viewerProgram)(nil).copy(t.Context(), io.Discard, c) }()
		go func() {
			done <- c.runResizeLoop(stop, winch, nil, nil, width, height,
				func() (int, int, error) {
					mu.Lock()
					defer mu.Unlock()
					return width, height, nil
				},
				func(w, h int) error {
					applied = append(applied, [2]int{w, h})
					return nil
				})
		}()
		defer func() {
			close(c.data)
			close(stop)
			for range 2 {
				if err := <-done; err != nil {
					t.Error(err)
				}
			}
		}()
		synctest.Wait()
		output := func(data string) {
			c.data <- []byte(data)
			synctest.Wait()
		}
		resize := func(w, h int) {
			setSize(w, h)
			winch <- syscall.SIGWINCH
			synctest.Wait()
		}
		for i, duration := range []time.Duration{100, 115, 130} {
			output("\x1b[?2026h\x1b[?10")
			output("49hpreview\x1b[?2026l")
			resize(118, 66)
			time.Sleep(duration * time.Millisecond)
			output("\x1b[?1049l")
			if i == 0 {
				setSize(117, 66)
			} else {
				resize(117, 66)
			}
			time.Sleep(resizeScreenSettle)
			synctest.Wait()
			if len(applied) != 0 {
				t.Fatalf("screen switch propagated transient width: %v", applied)
			}
		}
		resize(118, 66)
		if len(applied) != 1 || applied[0] != [2]int{118, 66} {
			t.Fatalf("stable one-column change on main delayed: %v", applied)
		}
		time.Sleep(resizeBurstWindow)
		output("\x1b[?25;1047h")
		resize(119, 66)
		time.Sleep(90 * time.Millisecond)
		output("\x1b[?1047h")
		time.Sleep(resizeScreenSettle - 90*time.Millisecond + time.Millisecond)
		synctest.Wait()
		if len(applied) != 2 || applied[1] != [2]int{119, 66} {
			t.Fatalf("persistent alternate width missed or duplicated: %v", applied)
		}
		output("\x1b[?1047l")
		time.Sleep(resizeBurstWindow)
		output("\x1b[?1049h")
		resize(120, 66)
		resize(76, 42)
		if len(applied) != 3 || applied[2] != [2]int{76, 42} {
			t.Fatalf("real zoom delayed behind screen switch: %v", applied)
		}
		time.Sleep(resizeScreenSettle)
		synctest.Wait()
		if len(applied) != 3 {
			t.Fatalf("preview timer duplicated zoom: %v", applied)
		}
	})
}

func TestZoomShrinkPreservesPromptStatusAndHiddenCursor(t *testing.T) {
	t.Run("hidden-cursor-right-edge-and-top-left", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			parkSeq string
		}{
			{name: "parked-right-bottom", parkSeq: "\x1b[?25l\x1b[63;225H"},
			{name: "parked-top-left", parkSeq: "\x1b[?25l\x1b[1;1H"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				master, slave, err := pty.Open()
				if err != nil {
					t.Fatal(err)
				}
				defer master.Close()
				defer slave.Close()

				d := newDisplay(225, 63)
				defer d.vt.Close()
				owner, err := d.join(nil, 1, request{Viewport: true, Cols: 225, Rows: 63}, master)
				if err != nil {
					t.Fatal(err)
				}
				nextPaint(t, owner)

				var init bytes.Buffer
				for y := range 60 {
					fmt.Fprintf(&init, "\x1b[%d;1HLEFT-%02d %s", y+1, y, strings.Repeat("x", 180))
				}
				init.WriteString("\x1b[61;1H\x1b[38;2;120;220;180mprompt> KEEP_DRAFT\x1b[0m")
				init.WriteString("\x1b[62;1H" + strings.Repeat("─", 225))
				init.WriteString("\x1b[63;1HSTATUS-LEFT-ANCHOR")
				init.WriteString(tc.parkSeq)
				d.output(init.Bytes())
				nextPaint(t, owner)

				if err := d.resize(owner, master, 100, 32); err != nil {
					t.Fatal(err)
				}
				if d.vt.Width() != 100 || d.vt.Height() != 32 {
					t.Fatalf("unexpected resized vt: %dx%d", d.vt.Width(), d.vt.Height())
				}
				if got := d.vt.String(); !strings.Contains(got, "prompt> KEEP_DRAFT") || !strings.Contains(got, "STATUS-LEFT-ANCHOR") {
					t.Fatalf("%s: shrink lost left margin, draft, or status bar:\n%s", tc.name, got)
				}
				if got := termLine(d.vt, 29); !strings.HasPrefix(got, "prompt> KEEP_DRAFT") {
					t.Fatalf("%s: row 29 shifted horizontally: %q", tc.name, got)
				}
				if got := termLine(d.vt, 31); !strings.HasPrefix(got, "STATUS-LEFT-ANCHOR") {
					t.Fatalf("%s: row 31 missing status bar: %q", tc.name, got)
				}
			})
		}
	})

	t.Run("visible-prompt-keeps-status-bar-and-cursor-row", func(t *testing.T) {
		master, slave, err := pty.Open()
		if err != nil {
			t.Fatal(err)
		}
		defer master.Close()
		defer slave.Close()

		d := newDisplay(160, 50)
		defer d.vt.Close()
		owner, err := d.join(nil, 1, request{Viewport: true, Cols: 160, Rows: 50}, master)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, owner)

		var init bytes.Buffer
		for y := range 46 {
			fmt.Fprintf(&init, "\x1b[%d;1Hline-%02d", y+1, y)
		}
		init.WriteString("\x1b[47;1Hprompt> my-draft")
		init.WriteString("\x1b[48;1H" + strings.Repeat("─", 160))
		init.WriteString("\x1b[49;1HSTATUS-FOOTER")
		// Park visible cursor at the end of prompt> my-draft (row 47 -> 0-based 46, col 17 -> 0-based 16).
		init.WriteString("\x1b[47;17H\x1b[?25h")
		d.output(init.Bytes())
		nextPaint(t, owner)

		if err := d.resize(owner, master, 90, 24); err != nil {
			t.Fatal(err)
		}
		if got := termLine(d.vt, 21); !strings.HasPrefix(got, "prompt> my-draft") {
			t.Fatalf("prompt row missing at y=21: %q", got)
		}
		if got := termLine(d.vt, 23); !strings.HasPrefix(got, "STATUS-FOOTER") {
			t.Fatalf("status footer truncated on shrink: %q", got)
		}
		if pos := d.vt.CursorPosition(); pos.Y != 21 || pos.X != 16 {
			t.Fatalf("visible cursor drifted to %v, want (16,21)", pos)
		}
	})
}

func TestZoomPassiveViewportOriginShrinkAndBlankPrompt(t *testing.T) {
	d := newDisplay(160, 50)
	defer d.vt.Close()
	owner, err := d.join(nil, 1, request{Viewport: true, Cols: 160, Rows: 50}, nil)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, owner)

	// Fill all 50 rows so passive 120x30 starts at origin.Y = 20.
	var fill bytes.Buffer
	for y := range 50 {
		fmt.Fprintf(&fill, "\x1b[%d;1Hfull-row-%02d", y+1, y)
	}
	d.output(fill.Bytes())
	nextPaint(t, owner)

	passive, err := d.join(nil, 2, request{Viewport: true, Cols: 120, Rows: 30}, nil)
	if err != nil {
		t.Fatal(err)
	}
	term := cvt.NewEmulator(120, 30)
	defer term.Close()
	term.Write(nextPaint(t, passive))
	if passive.origin.Y != 20 {
		t.Fatalf("initial passive origin=%v, want (0,20)", passive.origin)
	}

	// 1-row status flicker on a full 50-row screen must NOT jitter origin.Y.
	d.output([]byte("\x1b[50;1H\x1b[K"))
	nextPaint(t, owner)
	if passive.out.count > 0 {
		term.Write(nextPaint(t, passive))
	}
	if passive.origin.Y != 20 {
		t.Fatalf("1-row flicker shifted passive origin to %v", passive.origin)
	}

	// Clear main screen and draw shorter 18-row content (fits completely in 30 rows).
	// Passive origin must snap back to 0 instead of clipping rows 0..17.
	var short bytes.Buffer
	short.WriteString("\x1b[2J\x1b[H")
	for y := range 18 {
		fmt.Fprintf(&short, "\x1b[%d;1Hshort-row-%02d", y+1, y)
	}
	d.output(short.Bytes())
	nextPaint(t, owner)
	term.Write(nextPaint(t, passive))
	if passive.origin.Y != 0 {
		t.Fatalf("passive viewport stayed clipped after content shrank: origin=%v", passive.origin)
	}
	if !strings.HasPrefix(termLine(term, 0), "short-row-00") || !strings.HasPrefix(termLine(term, 17), "short-row-17") {
		t.Fatalf("short content clipped:\n%s", term.String())
	}

	// Empty prompt row 2 lines below last non-empty row must stay visible.
	var tall bytes.Buffer
	for y := range 30 {
		fmt.Fprintf(&tall, "\x1b[%d;1Hbody-%02d", y+1, y)
	}
	tall.WriteString("\x1b[32;5H\x1b[?25h") // blank separator at row 31, cursor on blank row 32 (0-based 31)
	d.output(tall.Bytes())
	nextPaint(t, owner)
	term.Write(nextPaint(t, passive))
	if passive.origin.Y != 2 || term.CursorPosition().Y != 29 {
		t.Fatalf("blank prompt below content clipped: origin=%v cursor=%v", passive.origin, term.CursorPosition())
	}
}

func TestZoomPassiveBusyDeferralAvoidsResizeStorm(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		master, slave, err := pty.Open()
		if err != nil {
			t.Fatal(err)
		}
		defer master.Close()
		defer slave.Close()

		d := newDisplay(160, 48)
		defer d.vt.Close()
		primary, err := d.join(nil, 1, request{Viewport: true, Cols: 160, Rows: 48}, master)
		if err != nil {
			t.Fatal(err)
		}
		nextPaint(t, primary)
		d.output([]byte("\x1b[1;1HTOP-LINE\x1b[48;1Hprompt> keep-me"))
		nextPaint(t, primary)

		server, peer := net.Pipe()
		defer peer.Close()
		passive, err := d.join(nil, 2, request{Viewport: true, Cols: 120, Rows: 36}, master)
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

		// Drain initial join frame, then hold peer unread so passive becomes busy.
		if _, err := readFrame(peer); err != nil {
			t.Fatal(err)
		}
		for i := range 6 {
			d.output([]byte(fmt.Sprintf("\x1b[1;1Hburst-%d", i)))
			nextPaint(t, primary)
		}
		synctest.Wait()

		// Rapid 16-step primary shrink/grow burst while passive socket is backpressured.
		for i := range 16 {
			cols := uint16(150 - i*4)
			rows := uint16(46 - i)
			if err := d.resize(primary, master, cols, rows); err != nil {
				t.Fatal(err)
			}
		}
		d.output([]byte("\x1b[2J\x1b[H\x1b[1;1HFINAL-90x31\x1b[31;1Hprompt> final-draft"))
		nextPaint(t, primary)

		// Drain passive and confirm frames stayed bounded (no 16-frame ED2 storm) and converged.
		emu := cvt.NewEmulator(120, 36)
		defer emu.Close()
		frames := 0
		for !strings.Contains(emu.String(), "prompt> final-draft") {
			f, err := readFrame(peer)
			if err != nil {
				t.Fatalf("readFrame after %d frames: %v", frames, err)
			}
			frames++
			_, _ = emu.Write(f)
			if frames > 12 {
				t.Fatalf("resize burst caused redraw storm on busy passive viewer (%d frames)", frames)
			}
		}
		if !strings.Contains(emu.String(), "FINAL-90x31") {
			t.Fatalf("passive viewer did not converge to final geometry: %q", emu.String())
		}
	})
}

func runZoomHarness() int {
	fd := int(os.Stdin.Fd())
	old, err := term.MakeRaw(fd)
	if err != nil {
		return 1
	}
	defer term.Restore(fd, old)

	var (
		mu       sync.Mutex
		draft    string
		streamID int
		winches  int
	)
	const prose = "PROSE_START styled markdown paragraph intended to reflow across narrow and wide terminals without losing colors or clipping text PROSE_END"

	wrapLine := func(s string, width int) []string {
		if width < 10 {
			width = 10
		}
		var out []string
		for len(s) > width {
			cut := strings.LastIndexByte(s[:width], ' ')
			if cut <= 0 {
				cut = width
			}
			out = append(out, s[:cut])
			s = strings.TrimLeft(s[cut:], " ")
		}
		return append(out, s)
	}

	draw := func() {
		c, r, err := term.GetSize(fd)
		if err != nil || c <= 0 || r <= 0 {
			return
		}
		mu.Lock()
		dStr, sID, wCnt := draft, streamID, winches
		mu.Unlock()

		var buf bytes.Buffer
		buf.WriteString("\x1b[?2026h\x1b[?25l\x1b[2J\x1b[H")
		header := fmt.Sprintf("ZOOM-HDR %dx%d stream=%d winches=%d", c, r, sID, wCnt)
		if len(header) > c {
			header = header[:c]
		}
		fmt.Fprintf(&buf, "\x1b[1;1H\x1b[38;2;120;210;255m%s\x1b[0m", header)
		wrapped := wrapLine(prose, c-2)
		for i, line := range wrapped {
			row := 3 + i
			if row >= r-2 {
				break
			}
			fmt.Fprintf(&buf, "\x1b[%d;1H\x1b[38;2;240;190;110m %s\x1b[0m", row, line)
		}
		// Exact-width status bar at row r-1
		statusLeft := fmt.Sprintf("STATUS %dx%d ", c, r)
		statusRight := " END"
		fill := max(0, c-len(statusLeft)-len(statusRight))
		status := statusLeft + strings.Repeat("─", fill) + statusRight
		if runes := []rune(status); len(runes) > c {
			status = string(runes[:c])
		}
		fmt.Fprintf(&buf, "\x1b[%d;1H\x1b[38;2;100;230;160m%s\x1b[0m", r-1, status)
		prompt := "draft> " + dStr
		if len(prompt) > c {
			prompt = prompt[:c]
		}
		fmt.Fprintf(&buf, "\x1b[%d;1H\x1b[38;2;255;255;255m%s\x1b[0m\x1b[%d;%dH\x1b[?25h\x1b[?2026l", r, prompt, r, min(c, len(prompt)+1))
		_, _ = os.Stdout.Write(buf.Bytes())
	}

	winch := make(chan os.Signal, 4)
	signal.Notify(winch, syscall.SIGWINCH)
	defer signal.Stop(winch)
	_, _ = os.Stdout.WriteString("\x1b[?2004h")
	draw()

	cmds := make(chan []byte, 16)
	go func() {
		defer close(cmds)
		var b [4096]byte
		for {
			n, err := os.Stdin.Read(b[:])
			if n > 0 {
				cmds <- bytes.Clone(b[:n])
			}
			if err != nil {
				return
			}
		}
	}()

	streaming := make(chan struct{}, 1)
	for {
		select {
		case <-winch:
			mu.Lock()
			winches++
			mu.Unlock()
			draw()
		case <-streaming:
			draw()
		case chunk, ok := <-cmds:
			if !ok {
				return 0
			}
			for _, ch := range chunk {
				switch ch {
				case 0x03: // Ctrl-C exits cleanly
					return 0
				case 0x12: // Ctrl-R starts a short 10-tick stream
					go func() {
						for range 10 {
							mu.Lock()
							streamID++
							mu.Unlock()
							select {
							case streaming <- struct{}{}:
							default:
							}
							time.Sleep(15 * time.Millisecond)
						}
					}()
				default:
					if ch >= 0x20 && ch <= 0x7e {
						mu.Lock()
						draft += string(ch)
						mu.Unlock()
						draw()
					}
				}
			}
		}
	}
}

func TestZoomRealPTYAcrossWidthsQuietStreamingFocusAndDraft(t *testing.T) {
	spec := isolate(t)
	spec.Cols, spec.Rows = 180, 50
	spec.Argv = []string{os.Args[0], "zoom-harness"}
	inst := start(t, spec)
	t.Cleanup(func() { _ = Stop(context.Background(), inst.ID, inst.RunID) })

	startViewer := func(cols, rows uint16, env ...string) (*exec.Cmd, *os.File, *cvt.Emulator, *sync.Mutex) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), os.Args[0], "viewer", inst.ID, inst.RunID)
		cmd.Env = append(os.Environ(), append([]string{"TERM=xterm-256color", "OSC7577_TOKEN="}, env...)...)
		f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: cols, Rows: rows})
		if err != nil {
			t.Fatal(err)
		}
		emu := cvt.NewEmulator(int(cols), int(rows))
		var mu sync.Mutex
		go func() {
			var b [16384]byte
			for {
				n, err := f.Read(b[:])
				if n > 0 {
					mu.Lock()
					_, _ = emu.Write(b[:n])
					mu.Unlock()
				}
				if err != nil {
					return
				}
			}
		}()
		t.Cleanup(func() {
			_ = f.Close()
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
			mu.Lock()
			_ = emu.Close()
			mu.Unlock()
		})
		return cmd, f, emu, &mu
	}

	resizeViewer := func(f *os.File, emu *cvt.Emulator, mu *sync.Mutex, cols, rows uint16) {
		t.Helper()
		mu.Lock()
		emu.Resize(int(cols), int(rows))
		mu.Unlock()
		if err := pty.Setsize(f, &pty.Winsize{Cols: cols, Rows: rows}); err != nil {
			t.Fatal(err)
		}
	}

	screenOf := func(emu *cvt.Emulator, mu *sync.Mutex) string {
		mu.Lock()
		defer mu.Unlock()
		return emu.String()
	}

	checkStyledAndReflowed := func(label string, emu *cvt.Emulator, mu *sync.Mutex, cols, rows int, wantDraft string) {
		t.Helper()
		wantHdr := fmt.Sprintf("ZOOM-HDR %dx%d", cols, rows)
		wantStatus := fmt.Sprintf("STATUS %dx%d", cols, rows)
		eventually(t, func() bool {
			s := screenOf(emu, mu)
			return strings.Contains(s, wantHdr) && strings.Contains(s, wantStatus) &&
				strings.Contains(s, "draft> "+wantDraft) && strings.Contains(s, "PROSE_END")
		})
		mu.Lock()
		defer mu.Unlock()
		if emu.CellAt(0, 0).Style.IsZero() {
			t.Fatalf("%s: lost native header SGR styling", label)
		}
		if emu.CellAt(0, rows-2).Style.IsZero() {
			t.Fatalf("%s: lost native status bar SGR styling", label)
		}
		if got := strings.TrimSpace(termLine(emu, rows-1)); got != "draft> "+wantDraft {
			t.Fatalf("%s: draft row=%q, want %q", label, got, "draft> "+wantDraft)
		}
		if got := termLine(emu, rows-2); !strings.HasPrefix(got, wantStatus) || !strings.HasSuffix(got, " END") {
			t.Fatalf("%s: status bar clipped or mis-sized: %q", label, got)
		}
	}

	// 1. Primary viewer (180x50) + non-TUI client (Open) + type draft.
	_, primaryTTY, primaryEmu, primaryMu := startViewer(180, 50, "TERM_PROGRAM=tern")
	eventually(t, func() bool { return strings.Contains(screenOf(primaryEmu, primaryMu), "ZOOM-HDR 180x50") })

	webClient, err := Open(t.Context(), inst.ID, inst.RunID, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	defer webClient.Close()
	go io.Copy(io.Discard, webClient)

	const draft = "KEEP_ME_INTACT_99"
	if _, err := primaryTTY.WriteString(draft); err != nil {
		t.Fatal(err)
	}
	checkStyledAndReflowed("initial-180x50", primaryEmu, primaryMu, 180, 50, draft)

	beforeReady, err := Readiness(t.Context(), inst.ID, inst.RunID)
	if err != nil {
		t.Fatal(err)
	}

	// 2. Shrink across widths (simulating macOS Cmd++ steps) and grow back (Cmd+-).
	for _, sz := range [][2]uint16{{120, 36}, {84, 24}, {58, 18}, {110, 32}, {180, 50}} {
		resizeViewer(primaryTTY, primaryEmu, primaryMu, sz[0], sz[1])
		checkStyledAndReflowed(fmt.Sprintf("step-%dx%d", sz[0], sz[1]), primaryEmu, primaryMu, int(sz[0]), int(sz[1]), draft)
	}

	// 3. Rapid burst shrink: latest geometry (72x22) must win cleanly without auto-typing.
	for _, sz := range [][2]uint16{{150, 44}, {122, 36}, {96, 28}, {72, 22}} {
		resizeViewer(primaryTTY, primaryEmu, primaryMu, sz[0], sz[1])
		time.Sleep(15 * time.Millisecond)
	}
	checkStyledAndReflowed("rapid-burst-72x22", primaryEmu, primaryMu, 72, 22, draft)

	// Verify resizes NEVER auto-typed or changed inputSeq / single AX PTY owner.
	afterReady, err := Readiness(t.Context(), inst.ID, inst.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if afterReady.InputSeq != beforeReady.InputSeq {
		t.Fatalf("resizes mutated inputSeq: before=%d after=%d", beforeReady.InputSeq, afterReady.InputSeq)
	}
	if info, ok := Lookup(inst.ID); !ok || info.PID != inst.PID || len(List()) != 1 {
		t.Fatalf("single AX PTY invariant broken: ok=%v info=%+v runs=%d", ok, info, len(List()))
	}

	// 4. Streaming + concurrent resize: trigger stream (Ctrl-R) and resize mid-stream.
	if _, err := primaryTTY.Write([]byte{0x12}); err != nil {
		t.Fatal(err)
	}
	for _, sz := range [][2]uint16{{100, 30}, {140, 40}} {
		time.Sleep(25 * time.Millisecond)
		resizeViewer(primaryTTY, primaryEmu, primaryMu, sz[0], sz[1])
	}
	checkStyledAndReflowed("post-stream-140x40", primaryEmu, primaryMu, 140, 40, draft)
	eventually(t, func() bool { return strings.Contains(screenOf(primaryEmu, primaryMu), "stream=10") })

	// 5. Passive second viewer joins at 110x34 (shorter than 40-row primary,
	// so viewport anchors to the bottom status+draft rows), resizes in background
	// to 92x26 -> MUST NOT drive physical PTY (primary stays 140x40!).
	_, passiveTTY, passiveEmu, passiveMu := startViewer(110, 34, "TERM_PROGRAM=rex")
	eventually(t, func() bool {
		s := screenOf(passiveEmu, passiveMu)
		return strings.Contains(s, "STATUS 140x40") && strings.Contains(s, "draft> "+draft)
	})
	resizeViewer(passiveTTY, passiveEmu, passiveMu, 92, 26)
	eventually(t, func() bool {
		s := screenOf(passiveEmu, passiveMu)
		return strings.Contains(s, "STATUS 140x40") && strings.Contains(s, "draft> "+draft)
	})
	time.Sleep(120 * time.Millisecond)
	if !strings.Contains(screenOf(primaryEmu, primaryMu), "ZOOM-HDR 140x40") {
		t.Fatalf("background passive resize drove physical PTY:\n%s", screenOf(primaryEmu, primaryMu))
	}

	// 6. Focus-in alone on passive (92x26) must NOT resize PTY (stays 140x40);
	// once focused, native zoom/resize on passive (92x26 -> 88x24) transfers PTY
	// cleanly with draft intact, and focusing + resizing primary returns cleanly.
	if _, err := primaryTTY.WriteString("\x1b[O"); err != nil {
		t.Fatal(err)
	}
	if _, err := passiveTTY.WriteString("\x1b[I"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(120 * time.Millisecond)
	if !strings.Contains(screenOf(primaryEmu, primaryMu), "ZOOM-HDR 140x40") {
		t.Fatalf("focus-in on passive resized physical PTY:\n%s", screenOf(primaryEmu, primaryMu))
	}
	resizeViewer(passiveTTY, passiveEmu, passiveMu, 88, 24)
	checkStyledAndReflowed("focused-zoom-handoff-88x24", passiveEmu, passiveMu, 88, 24, draft)

	if _, err := passiveTTY.WriteString("\x1b[O"); err != nil {
		t.Fatal(err)
	}
	if _, err := primaryTTY.WriteString("\x1b[I"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(120 * time.Millisecond)
	if !strings.Contains(screenOf(passiveEmu, passiveMu), "ZOOM-HDR 88x24") {
		t.Fatalf("focus-in back to primary resized physical PTY:\n%s", screenOf(passiveEmu, passiveMu))
	}
	resizeViewer(primaryTTY, primaryEmu, primaryMu, 136, 38)
	checkStyledAndReflowed("focused-zoom-return-136x38", primaryEmu, primaryMu, 136, 38, draft)

	if info, ok := Lookup(inst.ID); !ok || info.PID != inst.PID || len(info.Clients) != 2 {
		t.Fatalf("unexpected final owner/clients: ok=%v info=%+v", ok, info)
	}
}
