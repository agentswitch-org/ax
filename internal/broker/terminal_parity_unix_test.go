//go:build darwin || linux

package broker

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/shell"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/creack/pty"
	"golang.org/x/term"
)

func init() {
	if len(os.Args) == 3 && os.Args[1] == "__ax_test_parity_harness" {
		os.Exit(runParityHarness(os.Args[2]))
	}
}

var staticParityReplies = map[string]string{
	"::mouse-sgr":       "\x1b[?1002h\x1b[?1006hMOUSE-SGR-ON\r\n",
	"::mouse-x10":       "\x1b[?1002l\x1b[?1006l\x1b[?1000hMOUSE-X10-ON\r\n",
	"::mouse-off":       "\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1006lMOUSE-OFF-OK\r\n",
	"::scroll-alt-exit": "\x1b[?1049lALT-EXITED\r\n",
	"::kbd-setup":       "\x1b[?1h\x1b=\x1b[>1u\x1b[>3u\x1b[>4;2m\x1b[6 qKBD-SETUP-DONE\r\n",
	"::kbd-alt-push":    "\x1b[?1049h\x1b[>5uKBD-ALT-ON\r\n",
	"::kbd-alt-pop":     "\x1b[?1049lKBD-ALT-OFF\r\n",
	"::kbd-reset":       "\x1b[<2u\x1b[>4;0m\x1b>\x1b[?1l\x1b[0 qKBD-RESET-DONE\r\n",
	"::clip-osc52":      "\x1b]52;c;cGFyaXR5LWNsaXA=\x1b\\\x1b]2;ParityChat\x1b\\\x1b]7;file://localhost/tmp/parity\x1b\\CLIP-52-DONE\r\n",
	"::clip-5522":       "\x1b[?5522h\x1b]5522;type=read:mime=dGV4dC9wbGFpbg==\x1b\\CLIP-5522-WAIT\r\n",
	"::clip-5522-off":   "\x1b[?5522lCLIP-5522-OFF\r\n",
	"::focus-on":        "\x1b[?1004hFOCUS-ON\r\n",
	"::focus-off":       "\x1b[?1004lFOCUS-OFF\r\n",
	"::inband-on":       "\x1b[?2048hINBAND-ON\r\n",
	"::inband-off":      "\x1b[?2048lINBAND-OFF\r\n",
	"::gfx-query":       "\x1b_Gi=31,s=1,v=1,a=q,t=d,f=24;AAAA\x1b\\GFX-QUERY-SENT\r\n",
	"::gfx-draw":        "\x1b_Ga=T,f=100,i=7;QUFBQQ==\x1b\\\x1bPq#0;2;0;0;0#0!4~\x1b\\GFX-DRAWN\r\n",
	"::gfx-clear":       "\x1b_Ga=d,d=a\x1b\\GFX-CLEARED\r\n",
}

func runParityHarness(stdinPath string) int {
	fd := int(os.Stdin.Fd())
	old, err := term.MakeRaw(fd)
	if err != nil {
		return 1
	}
	defer term.Restore(fd, old)

	sf, err := os.OpenFile(stdinPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 1
	}
	defer sf.Close()

	writeAll := func(b []byte) {
		for len(b) > 0 {
			n, err := os.Stdout.Write(b)
			if err != nil {
				return
			}
			b = b[n:]
		}
	}

	var (
		mu         sync.Mutex
		draft      string
		resizeMode bool
		gfxRedraw  int
	)
	const prose = "PROSE_START styled parity paragraph intended to reflow across narrow and wide chat terminals without losing colors or clipping text PROSE_END"
	drawResize := func() {
		c, r, err := term.GetSize(fd)
		if err != nil || c <= 0 || r <= 0 {
			return
		}
		mu.Lock()
		dStr := draft
		mu.Unlock()
		var buf bytes.Buffer
		hdr := fmt.Sprintf("PARITY-HDR %dx%d", c, r)
		fmt.Fprintf(&buf, "\x1b[?2026h\x1b[?25l\x1b[2J\x1b[H\x1b[1;1H\x1b[38;2;120;210;255m%s\x1b[0m", hdr[:min(len(hdr), c)])
		s, w := prose, max(c-2, 12)
		for row := 3; len(s) > 0 && row < r-2; row++ {
			line := s
			if len(s) > w {
				cut := strings.LastIndexByte(s[:w], ' ')
				if cut <= 0 {
					cut = w
				}
				line, s = s[:cut], strings.TrimLeft(s[cut:], " ")
			} else {
				s = ""
			}
			fmt.Fprintf(&buf, "\x1b[%d;1H\x1b[38;2;240;190;110m %s\x1b[0m", row, line)
		}
		left := fmt.Sprintf("STATUS %dx%d ", c, r)
		status := left + strings.Repeat("─", max(0, c-len(left)-4)) + " END"
		if runes := []rune(status); len(runes) > c {
			status = string(runes[:c])
		}
		prompt := "draft> " + dStr
		fmt.Fprintf(&buf, "\x1b[%d;1H\x1b[38;2;100;230;160m%s\x1b[0m\x1b[%d;1H\x1b[38;2;255;255;255m%s\x1b[0m\x1b[%d;%dH\x1b[?25h\x1b[?2026l",
			r-1, status, r, prompt[:min(len(prompt), c)], r, min(c, len(prompt)+1))
		writeAll(buf.Bytes())
	}

	winch := make(chan os.Signal, 8)
	signal.Notify(winch, syscall.SIGWINCH)
	defer signal.Stop(winch)

	writeAll([]byte("\x1b[?2004h\x1b[?u\x1b[?4m\x1b]11;?\x1b\\\x1b[c"))
	var startup []byte
	var rb [4096]byte
	for !bytes.Contains(startup, []byte("\x1b[?62;1c")) {
		n, err := os.Stdin.Read(rb[:])
		if n > 0 {
			startup = append(startup, rb[:n]...)
		}
		if err != nil {
			return 1
		}
	}
	_, _ = sf.Write(startup)
	_ = sf.Sync()
	rawPos := len(startup)
	c, r, _ := term.GetSize(fd)
	writeAll([]byte(fmt.Sprintf("READY %dx%d:%d\r\n", c, r, rawPos)))

	chunks := make(chan []byte, 32)
	go func() {
		defer close(chunks)
		var b [4096]byte
		for {
			n, err := os.Stdin.Read(b[:])
			if n > 0 {
				chunks <- bytes.Clone(b[:n])
			}
			if err != nil {
				return
			}
		}
	}()

	var (
		inPaste  bool
		pasteBuf []byte
		escHold  []byte
		cmdBuf   []byte
		cmdStart int
	)

	handleCmd := func(cmd string, before, after int) bool {
		if reply, ok := staticParityReplies[cmd]; ok {
			writeAll([]byte(reply))
			return false
		}
		cols, _, _ := term.GetSize(fd)
		switch {
		case cmd == "::select":
			url := "https://parity.example/wrapped/selection/alpha/beta/gamma/delta/epsilon/zeta/eta/theta/0123456789"
			if len(url) <= cols {
				url += "/" + strings.Repeat("u", cols)
			}
			writeAll([]byte("\x1b[2J\x1b[H" + url + "\r\nHARD1-" + strings.Repeat("H", max(0, cols-6)) +
				"\r\nHARD2-SEPARATE-LINE\r\n" + strings.Repeat("w", max(1, cols-1)) + "界WIDE_TAIL\r\n" +
				"\x1b[38;2;120;210;255m\x1b[1mSELECT_STYLED_REPLY\x1b[0m\r\nSELECT-DONE\r\n"))
		case cmd == "::links":
			wrapBody := "WRAP_LINK_" + strings.Repeat("x", max(10, cols-4)) + "_END"
			writeAll([]byte("\x1b[2J\x1b[H\x1b]8;id=doc1:src=chat;https://example.com/docs?a=1&b=2\x1b\\\x1b[32mopen \x1b[1m界\x1b[0m guide\x1b]8;;\x1b\\\r\n" +
				"\x1b]8;id=a;https://a.example/one\x1b\\AAA\x1b]8;;\x1b\\ \x1b]8;id=b;https://b.example/two\x1b\\BBB\x1b]8;;\x1b\\\r\n" +
				"\x1b]8;id=wrap;https://wrap.example/long\x1b\\" + wrapBody + "\x1b]8;;\x1b\\\r\nAFTER_LINKS_PLAIN\r\nLINKS-DONE\r\n"))
		case cmd == "::scroll-main":
			var buf bytes.Buffer
			buf.WriteString("\x1b[2J\x1b[H\x1b]8;id=s1;https://scroll.example/01\x1b\\\x1b[38;2;140;210;250mMAIN-SCROLL-01\x1b[0m body-01\x1b]8;;\x1b\\\r\n")
			for i := 2; i <= 50; i++ {
				fmt.Fprintf(&buf, "\x1b[38;2;140;210;250mMAIN-SCROLL-%02d\x1b[0m body-%02d\r\n", i, i)
			}
			buf.WriteString("SCROLL-MAIN-DONE\r\n")
			writeAll(buf.Bytes())
		case cmd == "::scroll-alt":
			var buf bytes.Buffer
			buf.WriteString("\x1b[?1049h\x1b[2J\x1b[H")
			for i := 1; i <= 35; i++ {
				fmt.Fprintf(&buf, "ALT-ROW-%02d\r\n", i)
			}
			buf.WriteString("ALT-DONE\r\n")
			writeAll(buf.Bytes())
		case cmd == "::paste-arm":
			pasteBuf = pasteBuf[:0]
			writeAll([]byte("PASTE-ARMED\r\n"))
		case cmd == "::resize-mode":
			mu.Lock()
			resizeMode, draft = true, ""
			mu.Unlock()
			drawResize()
		case cmd == "::resize-off":
			mu.Lock()
			resizeMode, draft = false, ""
			mu.Unlock()
			writeAll([]byte("\x1b[2J\x1b[HRESIZE-OFF-OK\r\n"))
		case cmd == "::gfx-redraw-arm":
			mu.Lock()
			gfxRedraw = 1
			mu.Unlock()
			writeAll([]byte("\x1b_Ga=T,f=100,i=9;QUFB\x1b\\GFX-ARMED\r\n"))
		case strings.HasPrefix(cmd, "::mark "):
			writeAll([]byte(fmt.Sprintf("MARK:%s:%d:%d\r\n", strings.TrimPrefix(cmd, "::mark "), before, after)))
		case cmd == "::quit":
			writeAll([]byte("BYE\r\n"))
			return true
		}
		return false
	}

	for {
		select {
		case <-winch:
			mu.Lock()
			rm, gr := resizeMode, gfxRedraw
			if gr > 0 {
				gfxRedraw++
			}
			mu.Unlock()
			if rm {
				drawResize()
			} else if gr > 0 {
				writeAll([]byte(fmt.Sprintf("GFX-REDRAW:%d\x1b_Ga=T,f=100,i=9;QUFB\x1b\\\r\n", gr)))
			}
		case chunk, ok := <-chunks:
			if !ok {
				return 0
			}
			_, _ = sf.Write(chunk)
			_ = sf.Sync()
			for _, b := range chunk {
				pos := rawPos
				rawPos++
				if inPaste {
					pasteBuf = append(pasteBuf, b)
					if bytes.HasSuffix(pasteBuf, pasteEndBytes) {
						n := len(pasteBuf) - len(pasteEndBytes)
						pasteBuf, inPaste = pasteBuf[:0], false
						writeAll([]byte(fmt.Sprintf("PASTE-GOT:%d\r\n", n)))
					}
					continue
				}
				if len(escHold) > 0 || b == 0x1b {
					escHold = append(escHold, b)
					if bytes.HasPrefix(pasteStartBytes, escHold) {
						if len(escHold) == len(pasteStartBytes) {
							inPaste, pasteBuf, escHold = true, pasteBuf[:0], escHold[:0]
						}
						continue
					}
					escHold = escHold[:0]
					continue
				}
				if b == 0x15 {
					cmdBuf, cmdStart = cmdBuf[:0], pos
					continue
				}
				if b == '\r' || b == '\n' {
					line := string(cmdBuf)
					cmdBuf = cmdBuf[:0]
					if strings.HasPrefix(line, "::") && handleCmd(line, cmdStart, rawPos) {
						return 0
					}
					continue
				}
				if b >= 0x20 && b <= 0x7e {
					cmdBuf = append(cmdBuf, b)
					if !bytes.HasPrefix(cmdBuf, []byte(":")) {
						mu.Lock()
						rm := resizeMode
						if rm {
							draft += string(b)
						}
						mu.Unlock()
						if rm {
							drawResize()
						}
					}
				}
			}
		}
	}
}

type emittedPayloads struct {
	queries, osc52, osc5522, kittyGfx, sixelGfx []string
}

// parityTerm reuses broker's real display (cvt.Emulator + wrapTracker + modes +
// terminalCaps + scrollback) and records emitted-only protocol payloads.
type parityTerm struct {
	mu      sync.Mutex
	d       *display
	obs     *ansi.Parser
	raw     bytes.Buffer
	emitted emittedPayloads
}

func newParityTerm(cols, rows uint16) *parityTerm {
	pt := &parityTerm{d: newDisplay(cols, rows), obs: ansi.NewParser()}
	pt.obs.SetDataSize(max(capsMaxDataSize, maxLinkURLLen+maxLinkParamsLen+16))
	pt.obs.SetHandler(ansi.Handler{
		HandleCsi: func(cmd ansi.Cmd, params ansi.Params) {
			switch {
			case cmd.Prefix() == '?' && cmd.Intermediate() == 0 && cmd.Final() == 'u' && len(params) == 0:
				pt.emitted.queries = append(pt.emitted.queries, "\x1b[?u")
			case cmd.Prefix() == '?' && cmd.Intermediate() == 0 && cmd.Final() == 'm' && len(params) == 1:
				if p, _, _ := params.Param(0, -1); p == 4 {
					pt.emitted.queries = append(pt.emitted.queries, "\x1b[?4m")
				}
			case cmd.Prefix() == 0 && cmd.Intermediate() == 0 && cmd.Final() == 'c':
				if p0, _, has0 := params.Param(0, 0); !has0 || p0 == 0 {
					pt.emitted.queries = append(pt.emitted.queries, "\x1b[c")
				}
			}
		},
		HandleOsc: func(cmd int, data []byte) {
			if _, payload, ok := bytes.Cut(data, []byte{';'}); ok {
				switch cmd {
				case 11:
					if string(payload) == "?" {
						pt.emitted.queries = append(pt.emitted.queries, "\x1b]11;?\x1b\\")
					}
				case 52:
					pt.emitted.osc52 = append(pt.emitted.osc52, string(payload))
				case 5522:
					pt.emitted.osc5522 = append(pt.emitted.osc5522, string(payload))
				}
			}
		},
		HandleDcs: func(cmd ansi.Cmd, _ ansi.Params, data []byte) {
			if cmd.Prefix() == 0 && cmd.Intermediate() == 0 && cmd.Final() == 'q' {
				pt.emitted.sixelGfx = append(pt.emitted.sixelGfx, string(data))
			}
		},
		HandleApc: func(data []byte) {
			if bytes.HasPrefix(data, []byte("G")) {
				pt.emitted.kittyGfx = append(pt.emitted.kittyGfx, string(data))
			}
		},
	})
	return pt
}

func (pt *parityTerm) feed(b []byte) {
	pt.mu.Lock()
	defer pt.mu.Unlock()
	pt.raw.Write(b)
	pt.obs.Parse(b)
	for len(b) > 0 {
		b = b[pt.d.writeGrid(b):]
	}
}

func (pt *parityTerm) payloads() emittedPayloads {
	pt.mu.Lock()
	defer pt.mu.Unlock()
	return emittedPayloads{
		queries:  slices.Clone(pt.emitted.queries),
		osc52:    slices.Clone(pt.emitted.osc52),
		osc5522:  slices.Clone(pt.emitted.osc5522),
		kittyGfx: slices.Clone(pt.emitted.kittyGfx),
		sixelGfx: slices.Clone(pt.emitted.sixelGfx),
	}
}

type termState struct {
	Grid            string
	Wrapped         []bool
	Links           [][2]string
	StyledCells     int
	Cursor          uv.Position
	CursorHidden    bool
	AltScreen       bool
	MouseTrack      ansi.DECMode
	MouseEncoding   ansi.DECMode
	BracketedPaste  bool
	CursorKeys      bool
	AppKeypad       bool
	InBandResize    bool
	OSC5522Paste    bool
	MainKitty       kittyStack
	AltKitty        kittyStack
	ModifyOtherKeys uint8
	CursorStyle     uint8
	Title, CWD      string
}

func (pt *parityTerm) state() termState {
	pt.mu.Lock()
	defer pt.mu.Unlock()
	d := pt.d
	w, h := d.vt.Width(), d.vt.Height()
	st := termState{
		Grid: d.vt.String(), Wrapped: make([]bool, h), Cursor: d.vt.CursorPosition(), CursorHidden: d.vt.CursorHidden(),
		AltScreen: d.vt.IsAltScreen(), MouseTrack: d.mouseTrack, MouseEncoding: d.mouseEncoding,
		BracketedPaste: d.modes[ansi.ModeBracketedPaste], CursorKeys: d.modes[ansi.ModeCursorKeys],
		AppKeypad: d.caps.appKeypad, InBandResize: d.caps.inBandResize, OSC5522Paste: d.caps.osc5522Paste,
		MainKitty: d.caps.mainKitty.clone(), AltKitty: d.caps.altKitty.clone(),
		ModifyOtherKeys: d.caps.modifyOtherKeys, CursorStyle: d.caps.cursorStyle, Title: d.caps.title, CWD: d.caps.cwd,
	}
	for y := range h {
		st.Wrapped[y] = d.wrap.rowAt(y).wrapped
		for x := range w {
			c := d.vt.CellAt(x, y)
			if c == nil || c.Width == 0 {
				continue
			}
			if !c.Style.IsZero() {
				st.StyledCells++
			}
			if c.Link.URL != "" || c.Link.Params != "" {
				st.Links = append(st.Links, [2]string{fmt.Sprintf("%d,%d:%s", x, y, c.Content), c.Link.URL + "|" + c.Link.Params})
			}
		}
	}
	return st
}

func (pt *parityTerm) logicalLines() []string {
	pt.mu.Lock()
	defer pt.mu.Unlock()
	sv := pt.d.snapshot()
	out := make([]string, len(sv.source))
	for i, ln := range sv.source {
		out[i] = strings.TrimRight(ln.String(), " ")
	}
	return out
}

type parityViewer struct {
	name, stdinPath string
	managed, closed bool
	tty             *os.File
	cmd             *exec.Cmd
	term            *parityTerm
	info            Info
	done            chan struct{}
}

func parityEnv(extra ...string) []string {
	return shell.MergeEnv(os.Environ(), append([]string{"TERM=xterm-256color", "LANG=en_US.UTF-8", "LC_ALL=en_US.UTF-8", "OSC7577_TOKEN="}, extra...),
		"TMUX", "TMUX_PANE", "STY", "ZELLIJ", "ZELLIJ_SESSION_NAME", "SSH_TTY", "REX_SERVER", "TERN_DAEMON_SOCKET", "TERN_PANE_SOCKET")
}

func spawnParityPTY(t *testing.T, name string, managed bool, info Info, stdinPath string, cols, rows uint16, argv, env []string) *parityViewer {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), argv[0], argv[1:]...)
	cmd.Env = env
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: cols, Rows: rows})
	if err != nil {
		t.Fatal(err)
	}
	v := &parityViewer{name: name, managed: managed, tty: f, cmd: cmd, term: newParityTerm(cols, rows), stdinPath: stdinPath, info: info, done: make(chan struct{})}
	go func() {
		defer close(v.done)
		var buf [16384]byte
		for {
			n, err := f.Read(buf[:])
			if n > 0 {
				v.term.feed(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() { v.close(t, false) })
	return v
}

func (v *parityViewer) close(t *testing.T, expectClean bool) {
	t.Helper()
	if v.closed {
		return
	}
	v.closed = true
	if v.managed {
		_, _ = v.tty.Write([]byte{0x1d})
	}
	if expectClean {
		if err := v.cmd.Wait(); err != nil {
			t.Fatalf("%s clean detach failed: %v", v.name, err)
		}
	} else {
		if v.managed && v.info.ID != "" {
			_ = Stop(context.Background(), v.info.ID, v.info.RunID)
		}
		if v.cmd.Process != nil && v.cmd.ProcessState == nil {
			_ = v.cmd.Process.Kill()
			_ = v.cmd.Wait()
		}
	}
	_ = v.tty.Close()
	select {
	case <-v.done:
	case <-time.After(2 * time.Second):
	}
	v.term.mu.Lock()
	_ = v.term.d.vt.Close()
	v.term.mu.Unlock()
}

func waitCond(t *testing.T, label string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(6 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", label)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (v *parityViewer) write(t *testing.T, s string) {
	t.Helper()
	if _, err := v.tty.WriteString(s); err != nil {
		t.Fatalf("%s write %q: %v", v.name, s, err)
	}
}

func (v *parityViewer) waitScreen(t *testing.T, sub string) {
	t.Helper()
	waitCond(t, v.name+" screen "+sub, func() bool {
		v.term.mu.Lock()
		defer v.term.mu.Unlock()
		return strings.Contains(v.term.d.vt.String(), sub)
	})
}

func (v *parityViewer) waitStdin(t *testing.T, want []byte) {
	t.Helper()
	waitCond(t, fmt.Sprintf("%s stdin %q", v.name, want), func() bool {
		b, err := os.ReadFile(v.stdinPath)
		return err == nil && bytes.Contains(b, want)
	})
}

type markSpan struct{ before, after int }

func (v *parityViewer) mark(t *testing.T, tag string) markSpan {
	t.Helper()
	prefix := "MARK:" + tag + ":"
	v.write(t, "\x15::mark "+tag+"\r")
	var span markSpan
	waitCond(t, v.name+" "+prefix, func() bool {
		v.term.mu.Lock()
		raw := v.term.raw.String()
		v.term.mu.Unlock()
		_, rest, ok := strings.Cut(raw, prefix)
		if !ok {
			return false
		}
		line, _, ok := strings.Cut(rest, "\r\n")
		a, b, ok2 := strings.Cut(line, ":")
		if !ok || !ok2 {
			return false
		}
		var e1, e2 error
		span.before, e1 = strconv.Atoi(a)
		span.after, e2 = strconv.Atoi(b)
		return e1 == nil && e2 == nil
	})
	return span
}

func (v *parityViewer) resize(t *testing.T, cols, rows uint16) {
	t.Helper()
	v.term.mu.Lock()
	v.term.d.vt.Resize(int(cols), int(rows))
	v.term.d.wrap.sync(int(cols), int(rows), v.term.d.vt.IsAltScreen())
	v.term.mu.Unlock()
	if err := pty.Setsize(v.tty, &pty.Winsize{Cols: cols, Rows: rows}); err != nil {
		t.Fatalf("%s resize %dx%d: %v", v.name, cols, rows, err)
	}
}

func runBoth(t *testing.T, both []*parityViewer, cmd, wait string) {
	t.Helper()
	for _, v := range both {
		v.write(t, "\x15"+cmd+"\r")
		if wait != "" {
			v.waitScreen(t, wait)
		}
	}
}

func assertTermParity(t *testing.T, phase string, direct, ax *parityViewer) {
	t.Helper()
	if d, a := direct.term.state(), ax.term.state(); !reflect.DeepEqual(d, a) {
		t.Fatalf("%s: terminal state mismatch\ndirect=%+v\nax    =%+v", phase, d, a)
	}
}

func checkInputParity(t *testing.T, direct, ax *parityViewer, tag string, drive func()) []byte {
	t.Helper()
	dS, aS := direct.mark(t, tag+"-start"), ax.mark(t, tag+"-start")
	drive()
	dE, aE := direct.mark(t, tag+"-end"), ax.mark(t, tag+"-end")
	slice := func(v *parityViewer, s, e markSpan) []byte {
		b, err := os.ReadFile(v.stdinPath)
		if err != nil {
			t.Fatal(err)
		}
		if s.after < 0 || e.before < s.after || e.before > len(b) {
			t.Fatalf("%s invalid stdin slice [%d:%d] (len=%d)", v.name, s.after, e.before, len(b))
		}
		return b[s.after:e.before]
	}
	dB, aB := slice(direct, dS, dE), slice(ax, aS, aE)
	if !bytes.Equal(dB, aB) {
		t.Fatalf("%s stdin mismatch:\ndirect=%q\nax    =%q", tag, dB, aB)
	}
	return aB
}

// TestTerminalParityDirectVsAXManaged is the mandatory deterministic release
// gate comparing direct native PTY execution against AX-managed chat execution
// (__ax_view / broker.Attach, inside chat, NOT picker) over real PTYs across
// startup queries, selection/wrapping/mouse modes, hyperlinks, scrolling,
// keyboard, paste, clipboard semantics, resize, and graphics.
func TestTerminalParityDirectVsAXManaged(t *testing.T) {
	const initCols, initRows uint16 = 80, 24
	dPath := filepath.Join(t.TempDir(), "direct.stdin")
	direct := spawnParityPTY(t, "direct", false, Info{}, dPath, initCols, initRows,
		[]string{os.Args[0], "__ax_test_parity_harness", dPath}, parityEnv())

	aPath := filepath.Join(t.TempDir(), "ax.stdin")
	spec := isolate(t)
	spec.Cols, spec.Rows = initCols, initRows
	spec.Argv = []string{os.Args[0], "__ax_test_parity_harness", aPath}
	inst := start(t, spec)
	waitCond(t, "ax PTYReady", func() bool {
		st, err := Readiness(t.Context(), inst.ID, inst.RunID)
		return err == nil && st.PTYReady()
	})
	ax := spawnParityPTY(t, "ax-managed", true, inst, aPath, initCols, initRows,
		[]string{os.Args[0], "__ax_view", inst.ID, inst.RunID}, parityEnv("TERM_PROGRAM=parity-term"))
	both := []*parityViewer{direct, ax}

	readReady := func() ReadyStatus {
		t.Helper()
		st, err := Readiness(t.Context(), inst.ID, inst.RunID)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	attachPeer := func(cols, rows uint16, name string) *parityViewer {
		return spawnParityPTY(t, name, true, Info{}, "", cols, rows,
			[]string{os.Args[0], "__ax_view", inst.ID, inst.RunID}, parityEnv("TERM_PROGRAM="+name))
	}

	// 1. Startup capability queries & authentic terminal replies.
	const startupReply = "\x1b[?1u\x1b[>4;2m\x1b]11;rgb:1111/2222/3333\x1b\\\x1b[?62;1c"
	for _, v := range both {
		waitCond(t, v.name+" startup DA1", func() bool {
			v.term.mu.Lock()
			defer v.term.mu.Unlock()
			return strings.Contains(v.term.raw.String(), "\x1b[c")
		})
		qs := v.term.payloads().queries
		for _, want := range []string{"\x1b[?u", "\x1b[?4m", "\x1b]11;?\x1b\\", "\x1b[c"} {
			if !slices.Contains(qs, want) {
				t.Fatalf("%s missing startup query %q: got %q", v.name, want, qs)
			}
		}
		v.write(t, startupReply)
		v.waitScreen(t, fmt.Sprintf("READY 80x24:%d", len(startupReply)))
	}
	dInit, _ := os.ReadFile(dPath)
	aInit, _ := os.ReadFile(aPath)
	if !bytes.Equal(dInit, aInit) || string(aInit) != startupReply {
		t.Fatalf("startup replies mismatch: direct=%q ax=%q", dInit, aInit)
	}
	if st := readReady(); !st.PTYReady() || st.UnsubmittedDraft || st.InputSeq != 0 {
		t.Fatalf("startup replies corrupted AX readiness: %+v", st)
	}

	// 2. Selection/wrapping, default mouse-off, explicit SGR/X10 tracking + post-ESC mouse.
	runBoth(t, both, "::select", "SELECT-DONE")
	assertTermParity(t, "selection-default-off", direct, ax)
	if st := ax.term.state(); st.MouseTrack != 0 || st.MouseEncoding != 0 {
		t.Fatalf("default chat forced mouse mode: %d/%d", st.MouseTrack, st.MouseEncoding)
	}
	if dLog, aLog := direct.term.logicalLines(), ax.term.logicalLines(); !slices.Equal(dLog, aLog) ||
		!strings.HasPrefix(aLog[0], "https://parity.example/wrapped/selection/") || !strings.HasSuffix(aLog[0], "/0123456789") ||
		!strings.HasPrefix(aLog[1], "HARD1-") || aLog[2] != "HARD2-SEPARATE-LINE" || !strings.Contains(aLog[3], "界WIDE_TAIL") {
		t.Fatalf("logical selection lines mismatch:\ndirect=%q\nax=%q", dLog, aLog)
	}

	runBoth(t, both, "::mouse-sgr", "MOUSE-SGR-ON")
	assertTermParity(t, "mouse-sgr-on", direct, ax)
	checkInputParity(t, direct, ax, "mouse-sgr", func() {
		before := readReady()
		batch := "\x1b[<0;12;5M\x1b[<32;18;5M\x1b[<0;18;5m\x1b[<64;10;5M\x1b[<65;10;5M\x1b[<68;10;5M\x1b[<80;10;5M"
		for _, v := range both {
			v.write(t, batch)
			v.waitStdin(t, []byte("\x1b[<80;10;5M"))
		}
		if after := readReady(); after.UnsubmittedDraft || after.InputSeq != before.InputSeq {
			t.Fatalf("SGR mouse corrupted AX readiness: before=%+v after=%+v", before, after)
		}
		for _, v := range both {
			v.write(t, "\x1b")
		}
		time.Sleep(130 * time.Millisecond)
		for _, v := range both {
			v.write(t, "\x1b[<0;20;6M\x1b[<32;22;6M\x1b[<0;22;6m")
		}
	})
	runBoth(t, both, "::mouse-x10", "MOUSE-X10-ON")
	assertTermParity(t, "mouse-x10-on", direct, ax)
	checkInputParity(t, direct, ax, "mouse-x10", func() {
		for _, v := range both {
			v.write(t, "\x1b[M !*\x1b[M#!*")
		}
	})
	runBoth(t, both, "::mouse-off", "MOUSE-OFF-OK")
	assertTermParity(t, "mouse-off", direct, ax)

	// 3. Hyperlinks (OSC 8 + linked spaces + wide chars + wrapped link + no bleed + AX passive snapshot).
	runBoth(t, both, "::links", "LINKS-DONE")
	assertTermParity(t, "hyperlinks", direct, ax)
	dLinks := direct.term.state().Links
	if len(dLinks) == 0 || slices.ContainsFunc(dLinks, func(e [2]string) bool { return strings.Contains(e[0], "AFTER_LINKS") }) {
		t.Fatalf("invalid OSC 8 links: %v", dLinks)
	}
	peer := attachPeer(initCols, initRows, "parity-peer")
	peer.waitScreen(t, "LINKS-DONE")
	if pSt := peer.term.state(); !reflect.DeepEqual(dLinks, pSt.Links) || pSt.MouseTrack != 0 || pSt.MouseEncoding != 0 {
		t.Fatalf("AX passive snapshot links/mouse mismatch: mouse=%d/%d links=%v", pSt.MouseTrack, pSt.MouseEncoding, pSt.Links)
	}

	// 4. Scrolling: main scrollback parity, AX Shift-PageUp OSC 8 + mouse-off, opt-in wheel, alt screen.
	runBoth(t, both, "::scroll-main", "SCROLL-MAIN-DONE")
	assertTermParity(t, "scroll-main", direct, ax)
	if !slices.Contains(direct.term.logicalLines(), "MAIN-SCROLL-01 body-01") || !slices.Contains(ax.term.logicalLines(), "MAIN-SCROLL-01 body-01") {
		t.Fatal("main scrollback missing line 01")
	}
	ax.write(t, "\x1b[5;2~\x1b[5;2~")
	ax.waitScreen(t, "MAIN-SCROLL-01")
	if st := ax.term.state(); st.MouseTrack != 0 || st.MouseEncoding != 0 ||
		!slices.ContainsFunc(st.Links, func(e [2]string) bool { return e[1] == "https://scroll.example/01|id=s1" }) ||
		slices.ContainsFunc(st.Links, func(e [2]string) bool { return strings.HasPrefix(e[0], "0,1:") }) {
		t.Fatalf("AX Shift+PageUp scrollback mouse/OSC 8 error: mouse=%d/%d links=%v", st.MouseTrack, st.MouseEncoding, st.Links)
	}
	ax.write(t, "\x1b[1;2F")
	ax.waitScreen(t, "SCROLL-MAIN-DONE")

	ax.write(t, "\x13w")
	waitCond(t, "ax opt-in wheel on", func() bool {
		st := ax.term.state()
		return st.MouseTrack == ansi.ModeMouseNormal && st.MouseEncoding == ansi.ModeMouseExtSgr
	})
	ax.write(t, "\x1b[<64;10;5M\x1b[<64;10;5M")
	waitCond(t, "ax wheel scrolled up", func() bool { return !strings.Contains(ax.term.state().Grid, "SCROLL-MAIN-DONE") })
	ax.write(t, "\x1b[<65;10;5M\x1b[<65;10;5M")
	ax.waitScreen(t, "SCROLL-MAIN-DONE")
	ax.write(t, "\x13w")
	waitCond(t, "ax opt-in wheel off", func() bool { st := ax.term.state(); return st.MouseTrack == 0 && st.MouseEncoding == 0 })

	for _, tc := range [][2]string{{"::scroll-alt", "ALT-DONE"}, {"::scroll-alt-exit", "ALT-EXITED"}} {
		runBoth(t, both, tc[0], tc[1])
		assertTermParity(t, tc[0], direct, ax)
	}

	// 5. Keyboard: DECCKM, DECKPAM, Kitty stack (main+alt), modifyOtherKeys, DECSCUSR,
	//    UTF-8, CSI-u, standalone ESC, literal Ctrl-s, and ?1004h focus transitions.
	runBoth(t, both, "::kbd-setup", "KBD-SETUP-DONE")
	assertTermParity(t, "kbd-setup", direct, ax)
	checkInputParity(t, direct, ax, "kbd", func() {
		for _, v := range both {
			v.write(t, "hello 界\x1bOA\x1bOB\x1b[13;2u\x1b[107;5u\x1b[27;2;13~\x1b")
		}
		time.Sleep(130 * time.Millisecond)
		direct.write(t, "z\x13")
		ax.write(t, "z\x13\x13")
	})
	for _, tc := range [][2]string{{"::kbd-alt-push", "KBD-ALT-ON"}, {"::kbd-alt-pop", "KBD-ALT-OFF"}, {"::kbd-reset", "KBD-RESET-DONE"}} {
		runBoth(t, both, tc[0], tc[1])
		assertTermParity(t, tc[0], direct, ax)
	}
	runBoth(t, both, "::focus-on", "FOCUS-ON")
	if got := checkInputParity(t, direct, ax, "focus", func() {
		for _, v := range both {
			v.write(t, "\x1b[O")
			v.waitStdin(t, []byte("\x1b[O"))
			v.write(t, "\x1b[I")
			v.waitStdin(t, []byte("\x1b[I"))
		}
	}); string(got) != "\x1b[O\x1b[I" {
		t.Fatalf("focus reporting (?1004h) = %q, want blur+focus", got)
	}
	runBoth(t, both, "::focus-off", "FOCUS-OFF")

	// 6. Paste: bracketed paste with multiline UTF-8 and embedded AX shortcuts/mouse/?2048/ESC.
	const pastePayload = "first line\nsecond 界 line\n\x13a\x13w\x1d\x1b[<64;1;2M\x1b[48;24;80;0;0t\x1b[31mraw"
	runBoth(t, both, "::paste-arm", "PASTE-ARMED")
	if got := checkInputParity(t, direct, ax, "paste", func() {
		wantMarker := fmt.Sprintf("PASTE-GOT:%d", len(pastePayload))
		for _, v := range both {
			v.write(t, "\x1b[200~"+pastePayload+"\x1b[201~")
			v.waitScreen(t, wantMarker)
		}
	}); string(got) != "\x1b[200~"+pastePayload+"\x1b[201~" {
		t.Fatalf("bracketed paste corrupted: %q", got)
	}

	// 7. Clipboard semantics: live primary OSC 52 + title/CWD parity (zero OSC 52/?5522 on passive peer),
	//    and OSC 5522 read protocol (status=OK leaves readiness clean; DATA guards draft).
	runBoth(t, both, "::clip-osc52", "CLIP-52-DONE")
	assertTermParity(t, "clip-osc52-meta", direct, ax)
	if d52, a52 := direct.term.payloads().osc52, ax.term.payloads().osc52; !slices.Equal(d52, []string{"c;cGFyaXR5LWNsaXA="}) || !slices.Equal(d52, a52) {
		t.Fatalf("OSC 52 passthrough mismatch: direct=%q ax=%q", d52, a52)
	}
	peer.waitScreen(t, "CLIP-52-DONE")
	if len(peer.term.payloads().osc52) != 0 {
		t.Fatalf("passive AX viewer received OSC 52 write")
	}

	runBoth(t, both, "::clip-5522", "CLIP-5522-WAIT")
	assertTermParity(t, "clip-5522-wait", direct, ax)
	if dR, aR := direct.term.payloads().osc5522, ax.term.payloads().osc5522; !slices.Equal(dR, []string{"type=read:mime=dGV4dC9wbGFpbg=="}) || !slices.Equal(dR, aR) || peer.term.state().OSC5522Paste {
		t.Fatalf("OSC 5522 request/isolation mismatch: direct=%q ax=%q passive=%v", dR, aR, peer.term.state().OSC5522Paste)
	}
	checkInputParity(t, direct, ax, "clip-5522", func() {
		before := readReady()
		const okSeq = "\x1b]5522;type=read:status=OK\x1b\\"
		const dataDone = "\x1b]5522;type=read:status=DATA:mime=dGV4dC9wbGFpbg==;cGFzdGVkLTU1MjI=\x1b\\\x1b]5522;type=read:status=DONE\x1b\\"
		for _, v := range both {
			v.write(t, okSeq)
			v.waitStdin(t, []byte(okSeq))
		}
		if after := readReady(); after.UnsubmittedDraft || after.InputSeq != before.InputSeq {
			t.Fatalf("OSC 5522 status=OK dirtied AX readiness: before=%+v after=%+v", before, after)
		}
		for _, v := range both {
			v.write(t, dataDone)
		}
		eventually(t, func() bool { st := readReady(); return st.UnsubmittedDraft && st.InputSeq > before.InputSeq })
	})
	runBoth(t, both, "::clip-5522-off", "CLIP-5522-OFF")
	assertTermParity(t, "clip-5522-off", direct, ax)
	peer.close(t, true)
	eventually(t, func() bool { info, ok := Lookup(inst.ID); return ok && len(info.Clients) == 1 })

	// 8. Resize: SIGWINCH shrink/grow/rapid-burst reflow with unchanged draft+SGR,
	//    plus in-band ?2048h forwarding, passive Web suppression, and SendReady integrity.
	runBoth(t, both, "::resize-mode", "PARITY-HDR 80x24")
	for _, v := range both {
		v.write(t, "RESIZE_DRAFT_42")
		v.waitScreen(t, "draft> RESIZE_DRAFT_42")
	}
	assertTermParity(t, "resize-init", direct, ax)
	beforeResize := readReady()
	for _, sz := range [][2]uint16{{112, 34}, {72, 22}, {56, 18}, {104, 30}} {
		for _, v := range both {
			v.resize(t, sz[0], sz[1])
			v.waitScreen(t, fmt.Sprintf("PARITY-HDR %dx%d", sz[0], sz[1]))
			v.waitScreen(t, fmt.Sprintf("STATUS %dx%d ", sz[0], sz[1]))
			v.waitScreen(t, "draft> RESIZE_DRAFT_42")
		}
		assertTermParity(t, fmt.Sprintf("resize-%dx%d", sz[0], sz[1]), direct, ax)
	}
	for _, sz := range [][2]uint16{{96, 28}, {84, 25}, {74, 22}, {68, 20}} {
		for _, v := range both {
			v.resize(t, sz[0], sz[1])
		}
		time.Sleep(15 * time.Millisecond)
	}
	for _, v := range both {
		v.waitScreen(t, "PARITY-HDR 68x20")
		v.waitScreen(t, "STATUS 68x20 ")
		v.waitScreen(t, "draft> RESIZE_DRAFT_42")
	}
	assertTermParity(t, "resize-burst-68x20", direct, ax)
	if after := readReady(); after.InputSeq != beforeResize.InputSeq || !after.UnsubmittedDraft {
		t.Fatalf("resizes mutated AX inputSeq/draft: before=%+v after=%+v", beforeResize, after)
	}

	runBoth(t, both, "::resize-off", "RESIZE-OFF-OK")
	runBoth(t, both, "::inband-on", "INBAND-ON")
	assertTermParity(t, "inband-on", direct, ax)
	if got := checkInputParity(t, direct, ax, "inband", func() {
		before := readReady()
		const seq2048 = "\x1b[48;20;68;400;680t"
		for _, v := range both {
			v.write(t, seq2048)
			v.waitStdin(t, []byte(seq2048))
		}
		webPassive := open(t, inst)
		defer webPassive.Close()
		if _, err := webPassive.Write([]byte("\x1b[48;40;100;0;0t")); err != nil {
			t.Fatal(err)
		}
		after := readReady()
		if after.UnsubmittedDraft || after.InputSeq != before.InputSeq {
			t.Fatalf("?2048 corrupted AX readiness: before=%+v after=%+v", before, after)
		}
		const guarded = "inband-guarded-paste"
		if seq, err := SendReady(t.Context(), inst.ID, inst.RunID, guarded, after.InputSeq); err != nil || seq != after.InputSeq+1 {
			t.Fatalf("SendReady blocked after ?2048: seq=%d err=%v", seq, err)
		}
		ax.waitScreen(t, fmt.Sprintf("PASTE-GOT:%d", len(guarded)))
		direct.write(t, "\x1b[200~"+guarded+"\x1b[201~\r")
		direct.waitScreen(t, fmt.Sprintf("PASTE-GOT:%d", len(guarded)))
	}); bytes.Contains(got, []byte("48;40;100;0;0t")) {
		t.Fatalf("passive Web ?2048 leaked to harness: %q", got)
	}
	runBoth(t, both, "::inband-off", "INBAND-OFF")
	assertTermParity(t, "inband-off", direct, ax)

	// 9. Graphics: Kitty a=q/reply, a=T, Sixel, a=d passthrough parity + passive non-retention + safe SIGWINCH redraw.
	runBoth(t, both, "::gfx-query", "GFX-QUERY-SENT")
	checkInputParity(t, direct, ax, "gfx-reply", func() {
		before := readReady()
		const reply = "\x1b_Gi=31;OK\x1b\\"
		for _, v := range both {
			v.write(t, reply)
			v.waitStdin(t, []byte(reply))
		}
		if after := readReady(); after.UnsubmittedDraft || after.InputSeq != before.InputSeq {
			t.Fatalf("Kitty graphics reply dirtied AX readiness: before=%+v after=%+v", before, after)
		}
	})
	runBoth(t, both, "::gfx-draw", "GFX-DRAWN")
	runBoth(t, both, "::gfx-clear", "GFX-CLEARED")
	if dP, aP := direct.term.payloads(), ax.term.payloads(); !slices.Equal(dP.kittyGfx, aP.kittyGfx) || len(aP.kittyGfx) != 3 || !slices.Equal(dP.sixelGfx, aP.sixelGfx) || len(aP.sixelGfx) != 1 {
		t.Fatalf("graphics passthrough mismatch: direct=%+v ax=%+v", dP, aP)
	}

	ax.write(t, "\x15::gfx-redraw-arm\r")
	ax.waitScreen(t, "GFX-ARMED")
	gfxPeer := attachPeer(68, 20, "parity-gfx")
	gfxPeer.waitScreen(t, "GFX-ARMED")
	if len(gfxPeer.term.payloads().kittyGfx) != 0 {
		t.Fatal("passive AX peer received retained Kitty bitmap")
	}
	gfxPeer.write(t, "\x1b[I")
	time.Sleep(100 * time.Millisecond)
	if strings.Contains(gfxPeer.term.state().Grid, "GFX-REDRAW:1") || len(gfxPeer.term.payloads().kittyGfx) != 0 {
		t.Fatal("focus-in on passive AX peer triggered spurious graphics SIGWINCH redraw")
	}
	gfxPeer.write(t, "\x15\r")
	waitCond(t, "gfx peer native redraw", func() bool {
		return strings.Contains(gfxPeer.term.state().Grid, "GFX-REDRAW:1") && len(gfxPeer.term.payloads().kittyGfx) == 1
	})
	gfxPeer.close(t, true)

	runBoth(t, both, "::quit", "BYE")
	eventually(t, func() bool { return len(List()) == 0 })
}
