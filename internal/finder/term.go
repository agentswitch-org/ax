package finder

import (
	"context"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/view"
)

type evType int

const (
	evRune evType = iota
	evEnter
	evEsc
	evTab
	evBack
	evUp
	evDown
	evLeft
	evRight
	evCtrl
	evCtrlC
	evMouse
	evResize
	evCycle // popup binding, not a terminal escape sequence
	evAction
	evEOF
)

type ev struct {
	t evType
	r rune
	m mouseEvent
}

var (
	inputMu      sync.Mutex
	sharedTTY    *os.File
	sharedEvents chan ev
	sharedOld    *termState
	sharedStop   chan struct{}
	sharedCancel func()
)

var (
	outputMu  sync.Mutex
	sharedOut *os.File
)

func sharedOutput() (*os.File, error) {
	outputMu.Lock()
	defer outputMu.Unlock()
	var err error
	if sharedOut == nil {
		sharedOut, err = openTTYOut()
	}
	if sharedOut != nil {
		prepareTTYOut(sharedOut)
	}
	return sharedOut, err
}

func sharedInput() (*os.File, *termState, chan ev, error) {
	inputMu.Lock()
	defer inputMu.Unlock()
	if sharedTTY != nil {
		return sharedTTY, sharedOld, sharedEvents, nil
	}
	tty, err := openTTY()
	if err != nil {
		return nil, nil, nil, err
	}
	old, err := makeRawInput(tty)
	events, stop, done := make(chan ev, 32), make(chan struct{}), make(chan struct{})
	var cancel func()
	if err == nil {
		cancel, err = startInputReader(tty, events, stop, done)
	}
	if err != nil {
		restoreInput(tty, old)
		tty.Close()
		return nil, nil, nil, err
	}
	sharedTTY, sharedOld, sharedEvents, sharedStop, sharedCancel = tty, old, events, stop, cancel
	return tty, old, events, nil
}

func ShutdownInputForExec() {
	shutdownInput()
	closeOutputForExec()
}

const inputShutdownTimeout = 250 * time.Millisecond

func waitReaderExit(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	case <-time.After(inputShutdownTimeout):
		return false
	}
}

func shutdownInput() {
	inputMu.Lock()
	defer inputMu.Unlock()
	if sharedTTY == nil {
		return
	}
	restoreInput(sharedTTY, sharedOld)
	close(sharedStop)
	sharedCancel()
	sharedTTY, sharedOld, sharedEvents, sharedStop, sharedCancel = nil, nil, nil, nil, nil
}

type screen struct {
	tty        *os.File
	out        *os.File
	old        *termState
	rows       int
	cols       int
	events     chan ev
	stopResize func()
	stopTerm   func()
	lastFrame  []string
	mouse      bool
}

const reportingModeResets = "\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1006l\x1b[?1004l\x1b[?2004l\x1b[?9001l"

const screenTeardown = "\x1b[?7h\x1b[?25h\x1b[?1049l" + reportingModeResets

const screenEnter = "\x1b[0m\x1b[?1049h\x1b[?25l\x1b[?7l\x1b[H\x1b[2J"

const mouseReporting = "\x1b[?1000l\x1b[?1003l\x1b[?1002h\x1b[?1006h"
const mouseReportingOff = "\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1006l"

func (s *screen) setMouse(enabled bool) {
	if s.mouse == enabled {
		return
	}
	s.mouse = enabled
	setConsoleMouse(s.tty, enabled)
	if s.out == nil {
		return
	}
	if enabled {
		s.out.WriteString(mouseReporting)
	} else {
		s.out.WriteString(mouseReportingOff)
	}
}

type terminalSize struct {
	cols int
	rows int
}

func chooseTerminalSize(candidates ...terminalSize) (int, int, bool) {
	best := terminalSize{}
	for _, c := range candidates {
		if c.cols <= 0 || c.rows <= 0 {
			continue
		}
		if best.cols == 0 || c.cols > best.cols || (c.cols == best.cols && c.rows > best.rows) {
			best = c
		}
	}
	if best.cols == 0 {
		return 0, 0, false
	}
	return best.cols, best.rows, true
}

func openScreen() (*screen, error) {
	s := &screen{}
	if err := s.resume(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *screen) close() {
	if s.stopResize == nil && s.stopTerm == nil {
		return
	}
	if s.stopTerm != nil {
		s.stopTerm()
		s.stopTerm = nil
	}
	if s.stopResize != nil {
		s.stopResize()
		s.stopResize = nil
	}
	if s.out != nil {
		s.out.WriteString(screenTeardown)
	}
	if s.tty != nil {
		restoreInput(s.tty, s.old)
	}
	restoreSharedOutputMode()
}

func (s *screen) suspend() {
	if s.stopTerm != nil {
		s.stopTerm()
		s.stopTerm = nil
	}
	if s.stopResize != nil {
		s.stopResize()
		s.stopResize = nil
	}
	if s.out != nil {
		s.out.WriteString(screenTeardown)
	}
	restoreSharedOutputMode()
	shutdownInput()
	s.tty, s.old = nil, nil
}

func (s *screen) resume() error {
	tty, old, events, err := sharedInput()
	if err != nil {
		return err
	}
	if err := reRawInput(tty); err != nil {
		shutdownInput()
		return err
	}
	out, err := sharedOutput()
	if err != nil {
		shutdownInput()
		return err
	}
	s.tty, s.old, s.events, s.out = tty, old, events, out
	s.stopResize = s.watchResize()
	s.stopTerm = s.watchTerm()
	s.measure()
	s.out.WriteString(screenEnter)
	s.lastFrame = nil
	setConsoleMouse(s.tty, s.mouse)
	if s.mouse {
		s.out.WriteString(mouseReporting)
	}
	return nil
}

func (s *screen) measure() {
	c, r, err := measureTTYSize(s.out)
	if err != nil || c == 0 || r == 0 {
		s.cols, s.rows = 80, 24
		return
	}
	s.cols, s.rows = c, r
}

func (s *screen) acceptResize(e ev) bool {
	if e.t != evResize {
		return false
	}
	s.measure()
	s.lastFrame = nil
	return true
}

func (s *screen) render(lines []string) {
	if s.rows > 0 && len(lines) > s.rows {
		lines = lines[:s.rows]
	}
	if s.lastFrame == nil || !slices.Equal(s.lastFrame, lines) {
		s.draw(lines)
	}
}

const (
	syncUpdateBegin = "\x1b[?2026h"
	syncUpdateEnd   = "\x1b[?2026l"
)

func (s *screen) draw(lines []string) {
	var b strings.Builder
	var numBuf [20]byte
	if s.lastFrame == nil {
		b.Grow(len(lines)*64 + 64)
	}
	b.WriteString(syncUpdateBegin)
	if s.lastFrame == nil {
		b.WriteString("\x1b[0m\x1b[H\x1b[2J")
	}
	for i, ln := range lines {
		if i < len(s.lastFrame) && s.lastFrame[i] == ln {
			continue
		}
		w := view.Width(ln)
		if s.cols > 0 && w > s.cols {
			ln = view.Fit(ln, s.cols)
			w = view.Width(ln)
		}
		b.WriteString("\x1b[")
		b.Write(strconv.AppendInt(numBuf[:0], int64(i+1), 10))
		b.WriteString(";1H\x1b[0m")
		b.WriteString(ln)
		b.WriteString("\x1b[0m")
		if s.cols <= 0 || w < s.cols {
			b.WriteString("\x1b[K")
		}
	}
	if len(lines) < len(s.lastFrame) && (s.rows <= 0 || len(lines) < s.rows) {
		b.WriteString("\x1b[")
		b.Write(strconv.AppendInt(numBuf[:0], int64(len(lines)+1), 10))
		b.WriteString(";1H\x1b[0J")
	}
	b.WriteString(syncUpdateEnd)
	if n, err := s.out.WriteString(b.String()); err == nil && n == b.Len() {
		s.lastFrame = append(s.lastFrame[:0], lines...)
	} else {
		s.lastFrame = nil
	}
}

func restoreSharedOutputMode() {
	outputMu.Lock()
	defer outputMu.Unlock()
	if sharedOut != nil {
		restoreTTYOut(sharedOut)
	}
}

func closeOutputForExec() {
	outputMu.Lock()
	defer outputMu.Unlock()
	if sharedOut == nil {
		return
	}
	restoreTTYOut(sharedOut)
	sharedOut.Close()
	sharedOut = nil
}

func decodeInput(read func(time.Duration) (byte, error), out chan<- ev, stop <-chan struct{}) {
	mode := ""
	pending := make([]byte, 0, 65)
	stringEscape := false
	for {
		var timeout time.Duration
		if mode != "" && mode != "utf8" {
			timeout = escSeqTimeout
		}
		b, err := read(timeout)
		if err != nil {
			if !os.IsTimeout(err) {
				return
			}
			if mode == "escape" && !sendEv(out, stop, ev{t: evEsc}) {
				return
			}
			mode = ""
			continue
		}
		switch mode {
		case "escape":
			mode, pending = "", pending[:0]
			switch b {
			case 0x1b:
				if !sendEv(out, stop, ev{t: evEsc}) {
					return
				}
				mode = "escape"
			case '[':
				mode = "csi"
			case 'O':
				mode = "ss3"
			case ']', 'P', 'X', '^', '_':
				mode, stringEscape = "string", false
			default:
				if !sendEv(out, stop, ev{t: evEsc}) || !emitKey(out, stop, b) {
					return
				}
			}
		case "ss3":
			mode = ""
			if !emitArrow(out, stop, b) {
				return
			}
		case "string":
			if b == 0x07 || stringEscape && b == '\\' {
				mode = ""
			}
			stringEscape = b == 0x1b
		case "csi":
			if b >= 0x20 && b <= 0x3f {
				if len(pending) < 65 {
					pending = append(pending, b)
				}
				continue
			}
			mode = ""
			if b == 'M' && len(pending) == 0 {
				mode = "x10"
			} else if b >= 0x40 && b <= 0x7e && !emitCSI(out, stop, b, pending) {
				return
			}
		case "x10":
			pending = append(pending, b)
			if len(pending) == 3 {
				mode = ""
				if !emitMouse(out, stop, int(pending[0])-32, int(pending[1])-33, int(pending[2])-33, false) {
					return
				}
			}
		case "utf8":
			pending = append(pending, b)
			if utf8.FullRune(pending) {
				mode = ""
				if r, _ := utf8.DecodeRune(pending); r != utf8.RuneError && !sendEv(out, stop, ev{t: evRune, r: r}) {
					return
				}
			}
		default:
			switch {
			case b == 0x1b:
				mode = "escape"
			case b >= 0x80:
				pending = append(pending[:0], b)
				if !utf8.FullRune(pending) {
					mode = "utf8"
				}
			default:
				if !emitKey(out, stop, b) {
					return
				}
			}
		}
	}
}

func emitCSI(out chan<- ev, stop <-chan struct{}, final byte, params []byte) bool {
	// Kitty reports a held key as CSI code;modifiers:2u. A release
	// (:3) is not another movement. Legacy PTYs simply repeat the rune.
	if final == 'u' && len(params) >= 3 && len(params) <= 7 {
		key, mods, _ := strings.Cut(string(params), ";")
		if (mods == "" || mods == "1" || mods == "1:1" || mods == "1:2") && len(key) == 3 {
			code, err := strconv.Atoi(key)
			if err == nil && strings.ContainsRune("hjkl", rune(code)) {
				return emitKey(out, stop, byte(code))
			}
		}
	}
	if final >= 'A' && final <= 'D' {
		return emitArrow(out, stop, final)
	}
	if final != 'M' && final != 'm' || len(params) == 0 || len(params) > 64 || params[0] != '<' {
		return true
	}
	for _, b := range params {
		if b < 0x30 || b > 0x3f {
			return true
		}
	}
	parts := strings.Split(string(params[1:]), ";")
	if len(parts) != 3 {
		return true
	}
	var values [3]int
	for i, part := range parts {
		value, err := strconv.Atoi(part)
		if err != nil {
			return true
		}
		values[i] = value
	}
	return emitMouse(out, stop, values[0], values[1]-1, values[2]-1, final == 'm')
}

var eventKeys = map[evType]string{
	evTab: "tab", evEnter: "enter", evEsc: "esc", evBack: "backspace",
	evUp: "up", evDown: "down", evLeft: "left", evRight: "right", evCtrlC: "ctrl-c",
}

func evToKey(e ev) string {
	switch e.t {
	case evRune:
		return string(e.r)
	case evCtrl:
		return "ctrl-" + string(e.r)
	}
	return eventKeys[e.t]
}

func sendEv(out chan<- ev, stop <-chan struct{}, e ev) bool {
	select {
	case out <- e:
		return true
	case <-stop:
		return false
	}
}

func emitArrow(out chan<- ev, stop <-chan struct{}, b byte) bool {
	if b < 'A' || b > 'D' {
		return true
	}
	return sendEv(out, stop, ev{t: [...]evType{evUp, evDown, evRight, evLeft}[b-'A']})
}

func emitKey(out chan<- ev, stop <-chan struct{}, b byte) bool {
	switch {
	case b == '\r':
		return sendEv(out, stop, ev{t: evEnter})
	case b == '\t':
		return sendEv(out, stop, ev{t: evTab})
	case b == 0x7f:
		return sendEv(out, stop, ev{t: evBack})
	case b == 3:
		return sendEv(out, stop, ev{t: evCtrlC})
	case b >= 1 && b <= 26:

		return sendEv(out, stop, ev{t: evCtrl, r: rune('a' + b - 1)})
	case b >= 0x20 && b < 0x7f:
		return sendEv(out, stop, ev{t: evRune, r: rune(b)})
	}
	return true
}

func forwardResize[T any](input <-chan T, events chan ev, unregister func()) func() {
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		defer unregister()
		for {
			select {
			case <-ctx.Done():
				return
			case _, ok := <-input:
				if !ok || !sendEv(events, ctx.Done(), ev{t: evResize}) {
					return
				}
			}
		}
	}()
	return func() { cancel(); <-stopped }
}
