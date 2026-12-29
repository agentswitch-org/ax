//go:build darwin || linux

package broker

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/parser"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

var errFellBehind = errors.New("AgentSwitch viewer fell behind; reconnect to refresh the screen")

// Client is a single viewer, not the owner. Closing it detaches only this
// stream. One reader and concurrent Write/Resize calls are supported.
type Client struct {
	conn         net.Conn
	viewport     bool
	mouseRouting bool
	tty          bool
	legacyMouse  *legacyMouseFilter
	altSince     atomic.Pointer[time.Time]
	q            *viewerQueue
	stop         context.CancelFunc
	write        sync.Mutex
	ack          chan struct{}
	data         chan []byte
	pending      []byte
	err          error // published by closing data
	ackErr       error // published by closing ack
}

func Open(ctx context.Context, id, runID string, cols, rows uint16) (*Client, error) {
	return openClient(ctx, request{Op: "open", ID: id, RunID: runID, Cols: cols, Rows: rows})
}

func openClient(ctx context.Context, req request) (*Client, error) {
	dir, err := runtimeDir(false)
	if err != nil {
		return nil, err
	}
	conn, rep, err := connectReply(ctx, dir, req)
	if err != nil {
		return nil, err
	}
	tty := req.Op == "tty"
	// Legacy viewport supervisors (pre-Mouse negotiation) reply Viewport:true
	// without Mouse:true and unconditionally emit wheelMode on full paints,
	// scrollback paints, and mouse-off/alt-screen/reset transitions.
	legacyAlwaysCapture := tty && req.Mouse && rep.Viewport && !rep.Mouse
	return newClientWithCaps(ctx, conn, tty, rep.Viewport, rep.Mouse, legacyAlwaysCapture), nil
}

func newViewerClient(ctx context.Context, conn net.Conn) *Client {
	return newClient(ctx, conn, false, false)
}

func newClient(ctx context.Context, conn net.Conn, tty, viewport bool) *Client {
	return newClientWithCaps(ctx, conn, tty, viewport, false, false)
}

func newClientWithCaps(ctx context.Context, conn net.Conn, tty, viewport, mouseRouting, legacyAlwaysCapture bool) *Client {
	ctx, stop := context.WithCancel(ctx)
	var q *viewerQueue
	if tty {
		q = newTerminalQueue()
	} else {
		q = newViewerQueue()
	}
	var legacy *legacyMouseFilter
	if legacyAlwaysCapture {
		legacy = newLegacyMouseFilter()
	}
	c := &Client{
		conn:         conn,
		tty:          tty,
		viewport:     viewport,
		mouseRouting: mouseRouting,
		legacyMouse:  legacy,
		q:            q,
		stop:         stop,
		data:         make(chan []byte),
		ack:          make(chan struct{}, 1),
	}
	context.AfterFunc(ctx, func() { conn.Close() })
	go c.receive(ctx)
	return c
}

// A slow terminal must not prevent the socket reader from reaching an ACK.
// Drain final output on EOF, but never leave a blocked delivery after Close.
func (c *Client) receive(ctx context.Context) {
	defer c.stop()
	defer close(c.data)
	go func() {
		c.ackErr = c.readFrames(ctx)
		close(c.ack)
		c.conn.Close()
		c.q.finish()
		// A caller that never reads or closes must not pin the final drain.
		timer := time.AfterFunc(viewerTimeout, c.stop)
		defer timer.Stop()
		<-ctx.Done()
	}()
	skipLegacyReset := false
	for {
		frame, recover, ok := c.q.next()
		if !ok {
			if c.legacyMouse != nil {
				if rem := c.legacyMouse.flush(); len(rem) > 0 {
					select {
					case c.data <- rem:
					case <-ctx.Done():
						c.err = ctx.Err()
						return
					}
				}
			}
			c.err = c.ackErr
			return
		}
		if recover {
			if c.legacyMouse != nil {
				c.legacyMouse.reset()
				skipLegacyReset = true
			}
			if err := c.request(request{Op: "redraw"}, true); err != nil {
				c.err = err
				return
			}
			continue
		}
		if skipLegacyReset {
			skipLegacyReset = false
			if !bytes.Equal(frame, []byte(terminalReset)) && c.legacyMouse != nil {
				frame = c.legacyMouse.filter(frame)
				if len(frame) == 0 {
					continue
				}
			}
		} else if c.legacyMouse != nil {
			frame = c.legacyMouse.filter(frame)
			if len(frame) == 0 {
				continue
			}
		}
		select {
		case c.data <- frame:
		case <-ctx.Done():
			c.err = ctx.Err()
			return
		}
	}
}

type legacyHeaderState uint8

const (
	legacyHeaderNone legacyHeaderState = iota
	legacyHeaderCAN
	legacyHeaderSync
	legacyHeaderOrigin
	legacyHeaderMargins
	legacyHeaderPost
)

// legacyMouseFilter neutralizes forced wheelMode ("\x1b[?1000h\x1b[?1006h")
// injected by legacy always-capture viewport supervisors while preserving
// genuine terminal data, UTF-8, OSC/DCS/APC strings, and mouse-aware harnesses.
type legacyMouseFilter struct {
	parser         *ansi.Parser
	altScreen      bool
	header         legacyHeaderState
	pendingRestore bool
	buf            [len(wheelMode)]byte
	bufLen         int
}

func newLegacyMouseFilter() *legacyMouseFilter {
	f := &legacyMouseFilter{
		parser: ansi.NewParser(),
	}
	f.parser.SetDataSize(1)
	f.parser.SetHandler(ansi.Handler{
		Print: func(rune) {
			f.header = legacyHeaderNone
		},
		Execute: func(b byte) {
			if b == 0x18 {
				f.header = legacyHeaderCAN
				return
			}
			f.header = legacyHeaderNone
		},
		HandleEsc: func(cmd ansi.Cmd) {
			f.header = legacyHeaderNone
			if cmd.Prefix() == 0 && cmd.Intermediate() == 0 && cmd.Final() == 'c' {
				f.altScreen = false
				f.pendingRestore = true
			}
		},
		HandleCsi: f.handleCsi,
		HandleOsc: func(int, []byte) { f.header = legacyHeaderNone },
		HandleDcs: func(ansi.Cmd, ansi.Params, []byte) { f.header = legacyHeaderNone },
		HandleApc: func([]byte) { f.header = legacyHeaderNone },
		HandlePm:  func([]byte) { f.header = legacyHeaderNone },
		HandleSos: func([]byte) { f.header = legacyHeaderNone },
	})
	return f
}

func (f *legacyMouseFilter) reset() {
	f.parser.Reset()
	f.altScreen = false
	f.header = legacyHeaderNone
	f.pendingRestore = false
	f.bufLen = 0
}

func (f *legacyMouseFilter) flush() []byte {
	if f.bufLen == 0 {
		return nil
	}
	out := make([]byte, f.bufLen)
	copy(out, f.buf[:f.bufLen])
	f.bufLen = 0
	for _, b := range out {
		f.advance(b)
	}
	return out
}

func (f *legacyMouseFilter) advance(b byte) {
	if f.parser.State() == parser.Utf8State && (b < 0x80 || b > 0xbf) {
		f.parser.Reset()
	}
	f.parser.Advance(b)
	if f.header != legacyHeaderNone {
		switch f.parser.State() {
		case parser.GroundState, parser.EscapeState, parser.CsiEntryState, parser.CsiParamState:
		default:
			f.header = legacyHeaderNone
		}
	}
}

func isSingleDECMode(cmd ansi.Cmd, params ansi.Params, mode int) bool {
	return cmd.Prefix() == '?' && cmd.Intermediate() == 0 && (cmd.Final() == 'h' || cmd.Final() == 'l') &&
		len(params) == 1 && !params[0].HasMore() && params[0].Param(-1) == mode
}

func isLegacyHeaderTailCSI(cmd ansi.Cmd, params ansi.Params) bool {
	if cmd.Intermediate() != 0 {
		return false
	}
	switch cmd.Prefix() {
	case '?':
		if len(params) != 1 || params[0].HasMore() {
			return false
		}
		p := params[0].Param(-1)
		switch cmd.Final() {
		case 'h':
			return p == int(ansi.ModeAutoWrap)
		case 'l':
			return p == int(ansi.ModeTextCursorEnable) ||
				p == int(ansi.ModeMouseButtonEvent) ||
				p == int(ansi.ModeMouseAnyEvent) ||
				p == int(ansi.ModeFocusEvent)
		}
	case 0:
		switch cmd.Final() {
		case 'm':
			return len(params) == 0 || (len(params) == 1 && !params[0].HasMore() && params[0].Param(-1) == 0)
		case 'J':
			return len(params) == 1 && !params[0].HasMore() && params[0].Param(-1) == 2
		case 'H':
			return len(params) == 0
		}
	}
	return false
}

func (f *legacyMouseFilter) handleCsi(cmd ansi.Cmd, params ansi.Params) {
	switch f.header {
	case legacyHeaderCAN:
		if isSingleDECMode(cmd, params, int(ansi.ModeSynchronizedOutput)) {
			f.header = legacyHeaderSync
			return
		}
		f.header = legacyHeaderNone
	case legacyHeaderSync:
		if isSingleDECMode(cmd, params, int(ansi.ModeOrigin)) && cmd.Final() == 'l' {
			f.header = legacyHeaderOrigin
			return
		}
		f.header = legacyHeaderNone
	case legacyHeaderOrigin:
		if cmd.Prefix() == 0 && cmd.Intermediate() == 0 && cmd.Final() == 'r' && len(params) == 0 {
			f.header = legacyHeaderMargins
			return
		}
		f.header = legacyHeaderNone
	case legacyHeaderMargins:
		if isLegacyHeaderTailCSI(cmd, params) {
			return
		}
		f.header = legacyHeaderNone
	case legacyHeaderPost:
		if isSingleDECMode(cmd, params, int(ansi.ModeFocusEvent)) && cmd.Final() == 'h' {
			return
		}
		if isSingleDECMode(cmd, params, int(ansi.ModeAltScreenSaveCursor)) {
			f.altScreen = cmd.Final() == 'h'
			f.header = legacyHeaderNone
			return
		}
		f.header = legacyHeaderNone
	}

	if cmd.Prefix() == 0 && cmd.Intermediate() == '!' && cmd.Final() == 'p' {
		f.pendingRestore = true
		return
	}
	if cmd.Prefix() != '?' || cmd.Intermediate() != 0 || (cmd.Final() != 'h' && cmd.Final() != 'l') {
		return
	}
	on := cmd.Final() == 'h'
	for _, raw := range params {
		if raw.HasMore() {
			continue
		}
		p := raw.Param(-1)
		if p < 0 {
			continue
		}
		switch ansi.DECMode(p) {
		case ansi.ModeAltScreen, ansi.ModeAltScreenSaveCursor:
			if f.altScreen != on {
				f.altScreen = on
				f.pendingRestore = true
			}
		case ansi.ModeMouseNormal, ansi.ModeMouseButtonEvent, ansi.ModeMouseAnyEvent, ansi.ModeMouseExtSgr:
			if !on {
				f.pendingRestore = true
			}
		}
	}
}

func (f *legacyMouseFilter) canMatchWheel() bool {
	return f.parser.State() == parser.GroundState && (f.header == legacyHeaderMargins || f.pendingRestore)
}

func (f *legacyMouseFilter) filter(data []byte) []byte {
	if len(data) == 0 {
		return nil
	}
	if f.bufLen == 0 && f.header == legacyHeaderNone && !f.pendingRestore && f.parser.State() == parser.GroundState {
		plain := true
		for _, b := range data {
			if (b < 0x20 && b != '\t' && b != '\n' && b != '\r') || b >= 0x7f {
				plain = false
				break
			}
		}
		if plain {
			return data
		}
	}

	var out []byte
	copied := false
	ensureOut := func(i int) {
		if !copied {
			out = make([]byte, i, len(data)+len(mouseReset))
			copy(out, data[:i])
			copied = true
		}
	}

	var feedByte func(b byte, idx int)
	feedByte = func(b byte, idx int) {
		for {
			if f.bufLen > 0 {
				if b == wheelMode[f.bufLen] {
					f.buf[f.bufLen] = b
					f.bufLen++
					if f.bufLen == len(wheelMode) {
						f.bufLen = 0
						if f.header == legacyHeaderMargins {
							out = append(out, mouseReset...)
							f.header = legacyHeaderPost
							f.pendingRestore = false
						} else {
							f.pendingRestore = false
						}
					}
					return
				}
				var held [len(wheelMode)]byte
				n := f.bufLen
				copy(held[:n], f.buf[:n])
				f.bufLen = 0
				out = append(out, held[0])
				f.advance(held[0])
				for j := 1; j < n; j++ {
					feedByte(held[j], -1)
				}
				continue
			}
			if b == wheelMode[0] && f.canMatchWheel() {
				if idx >= 0 {
					ensureOut(idx)
				}
				f.buf[0] = b
				f.bufLen = 1
				return
			}
			if copied {
				out = append(out, b)
			}
			f.advance(b)
			return
		}
	}

	for i, b := range data {
		if f.bufLen > 0 && !copied {
			ensureOut(i)
		}
		feedByte(b, i)
	}
	if !copied {
		return data
	}
	return out
}

func (c *Client) readFrames(ctx context.Context) error {
	for {
		frame, err := readFrame(c.conn)
		if err != nil {
			if ctx.Err() == nil && c.q.isExpired() {
				return errFellBehind
			}
			return err
		}
		if len(frame) == 0 {
			select {
			case c.ack <- struct{}{}:
			default:
				return errors.New("unexpected AgentSwitch viewer acknowledgement")
			}
			continue
		}
		var ok bool
		if c.tty && c.viewport {
			ok = c.q.pushOrCatchUp(frame, viewerTimeout, func() { c.conn.Close() })
		} else {
			ok = c.q.push(frame)
		}
		if !ok {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errFellBehind
		}
	}
}

func (c *Client) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(c.pending) == 0 {
		var ok bool
		if c.pending, ok = <-c.data; !ok {
			return 0, c.err
		}
	}
	n := copy(p, c.pending)
	c.pending = c.pending[n:]
	return n, nil
}

func (c *Client) mutate(req request) error {
	return c.request(req, false)
}

func (c *Client) request(req request, recover bool) error {
	c.write.Lock()
	defer c.write.Unlock()
	if recover {
		c.q.resume(terminalReset)
	}
	deadline := time.Now().Add(viewerTimeout)
	_ = c.conn.SetWriteDeadline(deadline)
	if err := writeMessage(c.conn, req); err != nil {
		// Prefer an error already reported by the reader, but don't let
		// our own Close turn a write timeout into a closed-pipe error.
		defer c.Close()
		select {
		case _, ok := <-c.ack:
			if !ok && c.ackErr != nil {
				return c.ackErr
			}
		default:
		}
		return err
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	var ok bool
	select {
	case _, ok = <-c.ack:
	case <-timer.C:
		// Both may be ready after a scheduling pause. A received ACK is
		// conclusive; never replay a request whose outcome is unknown.
		select {
		case _, ok = <-c.ack:
		default:
			c.Close()
			return os.ErrDeadlineExceeded
		}
	}
	if !ok {
		return c.ackErr
	}
	return nil
}

func (c *Client) Write(p []byte) (int, error) {
	if err := c.mutate(request{Op: "write", Data: p}); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *Client) Resize(cols, rows uint16) error {
	return c.mutate(request{Op: "resize", Cols: cols, Rows: rows})
}

func (c *Client) Close() error {
	c.stop()
	err := c.conn.Close()
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

// Attach uses the calling terminal. Poll input in this goroutine so a
// disconnected viewer cannot leave a reader stealing the next shell command.
func Attach(ctx context.Context, id, runID string, pick ViewerPicker) error {
	return attach(ctx, id, runID, "", pick)
}

// AttachPopup carries the same SSH connection identity across viewer switches.
func AttachPopup(ctx context.Context, id, runID, source string, pick ViewerPicker) error {
	if !ValidPopupSource(source) {
		return errStale
	}
	return attach(ctx, id, runID, source, pick)
}

func attach(ctx context.Context, id, runID, source string, pick ViewerPicker) error {
	var next Info
	if err := attachTerminal(ctx, id, runID, source, pick, &next); err != nil || next.RunID == "" {
		return err
	}
	// Replace rather than nest a viewer. This keeps the foreground PID,
	// restart argv and program registration pinned to the same generation.
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	env := shell.MergeEnv(os.Environ(), nil, "AX_SESSION_ID", "AX_OMP_RESUME_FILE", "AX_MANAGED_RUN_ID", "AX_PENDING_VISIT")
	argv := []string{exe, "__ax_view", next.ID, next.RunID}
	if source != "" {
		argv = append(argv, source)
	}
	return syscall.Exec(exe, argv, env)
}

const terminalReset = "\x18\x1b[?2026l\x1b[<16u\x1b[=0u\x1b[>4;0m\x1b>\x1b[?1l\x1b[?9l\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1004l\x1b[?1005l\x1b[?1006l\x1b[?1015l\x1b[?2004l\x1b[?2048l\x1b[?5522l\x1b[?1049l\x1b[<16u\x1b[=0u\x1b[0 q\x1b[0m\x1b]8;;\x1b\\\x1b[?25h"

// Continue draining while the chooser owns the terminal. A fresh snapshot
// on return replaces everything drawn in the meantime, even after /new.
type terminalOutput struct {
	sync.Mutex
	paused bool
}

func (w *terminalOutput) Write(p []byte) (int, error) {
	w.Lock()
	defer w.Unlock()
	if w.paused {
		return len(p), nil
	}
	return os.Stdout.Write(p)
}

const (
	resizeBurstWindow  = 75 * time.Millisecond
	resizeSettleDelay  = 40 * time.Millisecond
	resizeMaxHold      = 120 * time.Millisecond
	resizeScreenSettle = resizeMaxHold + resizeSettleDelay
)

// runResizeLoop forwards terminal geometry changes without waiting on keyboard
// input. Isolated resizes apply immediately so streaming output does not paint
// old-width lines into a resized tty; rapid bursts (such as repeated Cmd++/Cmd+-
// steps or window drags) coalesce so latest geometry wins without redraw storms.
func (c *Client) runResizeLoop(
	stop <-chan struct{},
	winch <-chan os.Signal,
	recheck <-chan struct{},
	syncReq <-chan chan error,
	width, height int,
	sample func() (int, int, error),
	apply func(w, h int) error,
) error {
	var (
		lastSent   time.Time
		burstStart time.Time
		timer      *time.Timer
		timerC     <-chan time.Time
	)
	stopTimer := func() {
		if timer != nil {
			timer.Stop()
			timer = nil
			timerC = nil
		}
		burstStart = time.Time{}
	}
	defer stopTimer()

	schedule := func(delay time.Duration) {
		if timer == nil {
			timer = time.NewTimer(delay)
			timerC = timer.C
		} else {
			timer.Reset(delay)
		}
	}

	flush := func() error {
		stopTimer()
		w, h, err := sample()
		if err != nil || w <= 0 || h <= 0 || w == width && h == height {
			return nil
		}
		if err := apply(w, h); err != nil {
			return err
		}
		width, height = w, h
		lastSent = time.Now()
		return nil
	}

	for {
		select {
		case <-stop:
			return nil
		case reply := <-syncReq:
			err := flush()
			reply <- err
			if err != nil {
				return err
			}
		case <-recheck:
			if err := flush(); err != nil {
				return err
			}
		case <-timerC:
			if err := flush(); err != nil {
				return err
			}
		case <-winch:
			w, h, err := sample()
			if err != nil || w <= 0 || h <= 0 {
				continue
			}
			if burstStart.IsZero() && w == width && h == height {
				stopTimer()
				continue
			}
			now := time.Now()
			if entered := c.altSince.Load(); entered != nil && h == height {
				if delay := resizeScreenSettle - now.Sub(*entered); delay > 0 {
					schedule(delay)
					continue
				}
			}
			if burstStart.IsZero() && (lastSent.IsZero() || now.Sub(lastSent) >= resizeBurstWindow) {
				stopTimer()
				if err := apply(w, h); err != nil {
					return err
				}
				width, height = w, h
				lastSent = time.Now()
				continue
			}
			if burstStart.IsZero() {
				burstStart = now
			}
			delay := resizeSettleDelay
			if rem := resizeMaxHold - now.Sub(burstStart); rem < delay {
				delay = max(0, rem)
			}
			schedule(delay)
		}
	}
}

func attachTerminal(ctx context.Context, id, runID, source string, pick ViewerPicker, next *Info) error {
	fd := int(os.Stdin.Fd())
	// Subscribe before sampling so a concurrent resize during attach
	// cannot leave this viewer at a stale size until the next SIGWINCH.
	winch := make(chan os.Signal, 1)
	signal.Notify(winch, syscall.SIGWINCH)
	defer signal.Stop(winch)
	sig := make(chan os.Signal, 4)
	signal.Notify(sig, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT, syscall.SIGCONT)
	defer signal.Stop(sig)
	cols, rows, err := term.GetSize(fd)
	if err != nil || !term.IsTerminal(int(os.Stdout.Fd())) {
		return errors.New("ax attach needs an interactive terminal")
	}
	old, err := term.MakeRaw(fd)
	if err != nil {
		return err
	}
	defer term.Restore(fd, old)
	// A popup launch is a real join, but the picker acknowledges attention
	// only after native focus. Other terminals acknowledge their own join.
	key := os.Getenv("AX_PENDING_VISIT")
	pendingVisit := key != "" && (len(os.Args) >= 7 && os.Args[1] == "__ax_run" && os.Args[2] == key ||
		len(os.Args) == 4 && os.Args[1] == "__ax_view" && key == runID)
	c, err := openClient(ctx, request{Op: "tty", ID: id, RunID: runID, PopupSource: source, Cols: uint16(cols), Rows: uint16(rows), Viewport: true, Mouse: true})
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
			return errors.New("this viewer's run is unavailable; check ax list --all --json and verify the Session before using ax attach ID")
		}
		return err
	}
	if pick != nil && !pendingVisit {
		pick.ViewerOpened(id)
	}
	program := terminalProgram(id, runID)
	clearResume := false
	out := make(chan error, 1)
	var screen terminalOutput
	go func() {
		out <- program.copy(ctx, &screen, c)
		close(out)
	}()
	// SIGWINCH needn't interrupt Poll on the input thread. Waiting for the
	// Escape timeout lets the harness paint old-width rows into a resized tty.
	// Coalesce notifications, always sampling the current dimensions.
	var pageRows atomic.Int32
	pageRows.Store(int32(rows))
	stopResize := make(chan struct{})
	recheckResize := make(chan struct{}, 1)
	syncResize := make(chan chan error)
	syncReply := make(chan error, 1)
	resized := make(chan error, 1)
	go func() {
		defer close(resized)
		if err := c.runResizeLoop(
			stopResize,
			winch,
			recheckResize,
			syncResize,
			cols,
			rows,
			func() (int, int, error) { return term.GetSize(fd) },
			func(w, h int) error {
				pageRows.Store(int32(h))
				return c.Resize(uint16(w), uint16(h))
			},
		); err != nil {
			resized <- err
		}
	}()
	// Explicit barrier on rare focus-in transitions (and picker return) so any
	// in-flight or coalesced unfocused SIGWINCH completes before focus-in reaches
	// the supervisor, without allocating or syncing on normal keystrokes.
	syncResizeNow := func() error {
		select {
		case syncResize <- syncReply:
			return <-syncReply
		case err := <-resized:
			return err
		}
	}
	defer func() {
		close(stopResize)
		c.Close()
		<-resized
		<-out
		// Leave application cursor, mouse, focus, paste and alternate-screen
		// modes even when the harness is still using them on another Target.
		_, _ = os.Stdout.WriteString(terminalReset)
		if program != nil {
			program.clear(os.Stdout, clearResume)
		}
	}()
	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	var buf [16384]byte
	input := terminalInput{localScroll: c.viewport, mouseRouting: c.mouseRouting, beforeFocus: syncResizeNow}
	for {
		select {
		case err := <-resized:
			return err
		case err := <-out:
			clearResume = err == nil
			return err
		case <-ctx.Done():
			clearResume = true
			return ctx.Err()
		case event := <-sig:
			if event == syscall.SIGCONT {
				select {
				case recheckResize <- struct{}{}:
				default:
				}
				if program != nil {
					program.refresh()
				}
				continue
			}
			// Keep the record across terminal/server shutdown.
			clearResume = event == syscall.SIGINT
			return nil
		default:
		}
		n, err := unix.Poll(poll, 75)
		if err == nil && n == 0 && input.hasTimeoutPending() {
			// A standalone Escape (or 2-byte Alt+]/P/_ after Ctrl-s) is also a key.
			// CSI and the AX prefix themselves have no inter-read deadline.
			if err := input.flushTimeout(c.mutate); err != nil {
				return err
			}
		}
		if err == unix.EINTR || err == nil && n == 0 {
			continue
		}
		if err != nil {
			return err
		}
		n, err = unix.Read(fd, buf[:])
		if err == unix.EINTR || err == unix.EAGAIN {
			continue
		}
		if err != nil || n == 0 {
			return err
		}
		input.rows = int(pageRows.Load())
		action, err := input.feed(buf[:n], c.mutate)
		if err != nil {
			return err
		}
		switch action {
		case "detach":
			clearResume = true
			return nil
		case "pick":
			if pick == nil {
				return errors.New("AgentSwitch viewer picker unavailable")
			}
			screen.Lock()
			screen.paused = true
			screen.Unlock()
			_, _ = os.Stdout.WriteString(terminalReset)
			selected, err := pick.PickViewer()
			if err != nil {
				return err
			}
			if selected.RunID != "" && (selected.RunID != runID || selected.ID != id) {
				clearResume, *next = true, selected
				return nil
			}
			if !c.viewport {
				// Older supervisors do not understand snapshot requests.
				// Rejoin only the original, pinned generation.
				*next = Info{ID: id, RunID: runID}
				return nil
			}
			screen.Lock()
			screen.paused = false
			screen.Unlock()
			if err := syncResizeNow(); err != nil {
				return err
			}
			if err := c.mutate(request{Op: "redraw"}); err != nil {
				return err
			}
			if program != nil {
				program.refresh()
			}
		}
	}
}
