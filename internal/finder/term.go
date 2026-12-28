package finder

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/view"
)

type evType int

const (
	evRune evType = iota
	evEnter
	evShiftEnter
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
	evHold
	evDelete
	evHome
	evEnd
	evPgUp
	evPgDn
	evPasteStart
	evPasteEnd
	evEOF
)

type ev struct {
	t      evType
	r      rune
	m      mouseEvent
	holdOn bool
}

var (
	inputMu      sync.Mutex
	sharedTTY    *os.File
	sharedEvents chan ev
	sharedOld    *termState
	sharedStop   chan struct{}
	sharedCancel func()
	sharedDone   <-chan struct{}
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
	if !inputReaderExited() {
		return nil, nil, nil, errInputReaderBusy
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
	sharedDone = done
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

var errInputReaderBusy = errors.New("terminal input reader has not stopped")

// Called with inputMu held. A Windows console read can outlive cancellation
// and its closed handle. Only the reader's exit releases the input stream.
func inputReaderExited() bool {
	if sharedDone == nil {
		return true
	}
	select {
	case <-sharedDone:
		sharedDone = nil
		return true
	default:
		return false
	}
}

func shutdownInput() bool {
	inputMu.Lock()
	defer inputMu.Unlock()
	if sharedTTY != nil {
		restoreInput(sharedTTY, sharedOld)
		close(sharedStop)
		sharedCancel()
		sharedTTY, sharedOld, sharedEvents, sharedStop, sharedCancel = nil, nil, nil, nil, nil
	}
	return inputReaderExited()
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
	paste      bool
	editorKeys bool
	tsp        bool
}

var bracketedPasteMode atomic.Bool

const (
	bracketedPasteOn   = "\x1b[?2004h"
	bracketedPasteOff  = "\x1b[?2004l"
	modifyOtherKeysOn  = "\x1b[>4;2m"
	modifyOtherKeysOff = "\x1b[>4;0m"
	kittyKeyboardPush  = "\x1b[>1u"
	kittyKeyboardPop   = "\x1b[<u"
)

func (s *screen) setBracketedPaste(enabled bool) {
	if s == nil {
		return
	}
	s.paste = enabled
	bracketedPasteMode.Store(enabled)
	if s.out == nil {
		return
	}
	if enabled {
		s.out.WriteString(bracketedPasteOn)
	} else {
		s.out.WriteString(bracketedPasteOff)
	}
}

// setAXQLEditorModes negotiates bracketed paste plus modified-Enter reporting
// (xterm modifyOtherKeys level 2 and Kitty keyboard protocol flag 1 push/pop)
// strictly for the lifetime of the AXQL query form, restoring terminal state
// in balanced reverse order on close or teardown.
func (s *screen) setAXQLEditorModes(enabled bool) {
	if s == nil {
		return
	}
	if enabled {
		already := s.editorKeys
		s.paste = true
		s.editorKeys = true
		bracketedPasteMode.Store(true)
		if s.out != nil {
			if !already {
				s.out.WriteString(bracketedPasteOn + modifyOtherKeysOn + kittyKeyboardPush)
			} else {
				s.out.WriteString(bracketedPasteOn)
			}
		}
		return
	}
	wasEditor := s.editorKeys
	s.editorKeys = false
	s.paste = false
	bracketedPasteMode.Store(false)
	if s.out != nil {
		if wasEditor {
			s.out.WriteString(kittyKeyboardPop + modifyOtherKeysOff + bracketedPasteOff)
		} else {
			s.out.WriteString(bracketedPasteOff)
		}
	}
}

const reportingModeResets = "\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1006l\x1b[?1004l\x1b[?2004l\x1b[?9001l"

const screenTeardown = "\x1b[?7h\x1b[?25h\x1b[?1049l" + reportingModeResets

const screenEnter = "\x1b[0m\x1b[?1049h\x1b[?25l\x1b[?7l\x1b[H\x1b[2J"

// Tern Surface Protocol (TSP) messages for the plugin-launched Tern picker tab.
// Framed as APC without spaces before tsp; flow mode runs on the main screen
// and scrolls its anchored first row off-screen before the ANSI grid renders.
const (
	tspHello = "\x1b_tsp;q;{\"q\":\"hello\",\"v\":[1],\"app\":\"ax\"}\x1b\\"
	tspOpen  = "\x1b_tsp;o;{\"id\":\"ax\",\"mode\":\"flow\"}\x1b\\"
	tspFrame = "\x1b_tsp;f;{\"sf\":\"ax\",\"s\":1,\"ops\":[[\"add\",\"in\",\"ax\",null,{\"id\":\"in\",\"k\":\"input\",\"p\":{\"hidden\":true,\"text\":\"\",\"hold\":[\"j\",\"k\",\"shift+j\",\"shift+k\"]}}],[\"focus\",\"in\"],[\"suspend\"]]}\x1b\\"
	tspClose = "\x1b_tsp;x;{\"id\":\"ax\",\"keep\":false}\x1b\\"
)

const screenEnterTSP = "\x1b[H" + tspHello + tspOpen + tspFrame + "\x1b[999;1H"

const screenTeardownTSP = tspClose + "\x1b[?7h\x1b[?25h" + reportingModeResets

const maxTSPAPC = 512

func ternPluginPickerEnv() bool {
	if os.Getenv("TERM_PROGRAM") != "tern" {
		return false
	}
	if os.Getenv("TMUX") != "" || os.Getenv("SSH_TTY") != "" || os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_CLIENT") != "" || os.Getenv("ZELLIJ") != "" || os.Getenv("HERDR_SOCKET") != "" || os.Getenv("HC_TERMINAL_ID") != "" {
		return false
	}
	pane, err1 := strconv.ParseUint(os.Getenv("TERN_PANE"), 10, 64)
	origin, err2 := strconv.ParseUint(os.Getenv("AX_ORIGIN_TERN_PANE"), 10, 64)
	return err1 == nil && pane != 0 && err2 == nil && origin != 0 && pane != origin
}

func (s *screen) enterSequence() string {
	if s.tsp {
		// A flow anchor inside the visible grid is discarded by ED 2. Scroll
		// a full screen first, including when Tern starts us below row one.
		return screenEnterTSP + strings.Repeat("\r\n", s.rows+1) + "\x1b[0m\x1b[?25l\x1b[?7l\x1b[H\x1b[2J"
	}
	return screenEnter
}

func (s *screen) teardownSequence() string {
	if s.tsp {
		return screenTeardownTSP
	}
	return screenTeardown
}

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
	return openScreenWithTSP(false)
}

func openPickerScreen() (*screen, error) {
	return openScreenWithTSP(ternPluginPickerEnv())
}

func openScreenWithTSP(tsp bool) (*screen, error) {
	s := &screen{tsp: tsp}
	if err := s.resume(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *screen) teardownDisplay() {
	wasEditor := s.editorKeys
	s.editorKeys = false
	s.paste = false
	bracketedPasteMode.Store(false)
	if s.stopTerm != nil {
		s.stopTerm()
		s.stopTerm = nil
	}
	if s.stopResize != nil {
		s.stopResize()
		s.stopResize = nil
	}
	if s.out != nil {
		if wasEditor {
			s.out.WriteString(kittyKeyboardPop + modifyOtherKeysOff)
		}
		s.out.WriteString(s.teardownSequence())
	}
}

func (s *screen) close() {
	if s.stopResize == nil && s.stopTerm == nil {
		return
	}
	s.teardownDisplay()
	if s.tty != nil {
		restoreInput(s.tty, s.old)
	}
	restoreSharedOutputMode()
}

func (s *screen) suspend() bool {
	s.teardownDisplay()
	restoreSharedOutputMode()
	stopped := shutdownInput()
	s.tty, s.old = nil, nil
	return stopped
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
	s.stopTerm = s.watchTermSignals(terminalExitSignals...)
	s.measure()
	s.out.WriteString(s.enterSequence())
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
	decodeInputWithPaste(read, out, stop, nil)
}

func decodeInputWithPaste(read func(time.Duration) (byte, error), out chan<- ev, stop <-chan struct{}, pasteOn *atomic.Bool) {
	mode := ""
	pasting := false
	pending := make([]byte, 0, 65)
	stringEscape := false
	isAPC := false
	apcOverflow := false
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
			mode, stringEscape, isAPC, apcOverflow = "", false, false, false
			pending = pending[:0]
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
				mode, stringEscape, isAPC, apcOverflow = "string", false, b == '_', false
			default:
				if !sendEv(out, stop, ev{t: evEsc}) {
					return
				}
				if b >= 0x80 {
					pending = append(pending[:0], b)
					if !utf8.FullRune(pending) {
						mode = "utf8"
					}
				} else if !emitKeyWithMode(out, stop, b, pasteOn) {
					return
				}
			}
		case "ss3":
			mode = ""
			if !emitArrow(out, stop, b) {
				return
			}
		case "string":
			if b == 0x07 {
				mode, stringEscape, isAPC, apcOverflow = "", false, false, false
				pending = pending[:0]
				continue
			}
			if stringEscape && b == '\\' {
				mode, stringEscape = "", false
				if isAPC && !apcOverflow && !emitAPC(out, stop, pending) {
					return
				}
				isAPC, apcOverflow = false, false
				pending = pending[:0]
				continue
			}
			if isAPC && !apcOverflow {
				if stringEscape {
					apcOverflow = true
				} else if b != 0x1b {
					if len(pending) < maxTSPAPC {
						pending = append(pending, b)
					} else {
						apcOverflow = true
					}
				}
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
			} else if b == '~' && string(pending) == "200" && pasteOn != nil {
				// Reporting can turn off while the terminal's opener is still
				// in transit. The bracket itself identifies pasted input.
				pasting = true
				if !sendEv(out, stop, ev{t: evPasteStart}) {
					return
				}
			} else if b == '~' && string(pending) == "201" && pasting {
				pasting = false
				if !sendEv(out, stop, ev{t: evPasteEnd}) {
					return
				}
			} else if b >= 0x40 && b <= 0x7e && !emitCSI(out, stop, b, pending, pasteOn) {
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
			if b >= 0x80 && b < 0xc0 {
				pending = append(pending, b)
				if utf8.FullRune(pending) {
					mode = ""
					if r, _ := utf8.DecodeRune(pending); r != utf8.RuneError && !sendEv(out, stop, ev{t: evRune, r: r}) {
						return
					}
					pending = pending[:0]
				}
				continue
			}
			// Truncated/invalid UTF-8 sequence interrupted by ASCII, ESC, or a
			// new lead byte: drop the incomplete prefix and re-process b so
			// escape sequences such as bracketed paste end (\x1b[201~) are never
			// swallowed.
			mode = ""
			pending = pending[:0]
			switch {
			case b == 0x1b:
				mode = "escape"
			case b >= 0x80:
				pending = append(pending[:0], b)
				if !utf8.FullRune(pending) {
					mode = "utf8"
				}
			default:
				if !emitKeyWithMode(out, stop, b, pasteOn) {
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
				if !emitKeyWithMode(out, stop, b, pasteOn) {
					return
				}
			}
		}
	}
}

func parseTSPHold(raw []byte) (key rune, on bool, ok bool) {
	payload, found := bytes.CutPrefix(raw, []byte("tsp;e;"))
	if !found {
		return 0, false, false
	}
	var msg struct {
		Ev  string `json:"ev"`
		SF  string `json:"sf"`
		ID  string `json:"id"`
		Key string `json:"key"`
		On  *bool  `json:"on"`
	}
	if err := json.Unmarshal(payload, &msg); err != nil {
		return 0, false, false
	}
	if msg.Ev != "hold" || msg.SF != "ax" || msg.ID != "in" || msg.On == nil {
		return 0, false, false
	}
	// Tern reports the registered chord name on both hold and release,
	// unlike a tap, which arrives as the corresponding terminal rune.
	switch msg.Key {
	case "j", "k":
		return rune(msg.Key[0]), *msg.On, true
	case "shift+j":
		return 'J', *msg.On, true
	case "shift+k":
		return 'K', *msg.On, true
	}
	return 0, false, false
}

func emitAPC(out chan<- ev, stop <-chan struct{}, raw []byte) bool {
	key, on, ok := parseTSPHold(raw)
	if !ok {
		return true
	}
	return sendEv(out, stop, ev{t: evHold, r: key, holdOn: on})
}

func isPrintableKittyCodepoint(r int) bool {
	return r >= 0x20 && r != 0x7f &&
		!(r >= 0x80 && r <= 0x9f) &&
		!(r >= 0xE000 && r <= 0xF8FF) &&
		r <= utf8.MaxRune && utf8.ValidRune(rune(r))
}

// parseCSIMods decodes xterm/Kitty CSI modifier parameters of the form
// "<mod>[:<event_type>]" where mod = 1 + bitmask (Shift=1, Alt=2, Ctrl=4,
// CapsLock=64, NumLock=128) and event_type is 1=press, 2=repeat, 3=release.
func parseCSIMods(mods string) (activeMods, eventType int, ok bool) {
	if mods == "" {
		return 0, 1, true
	}
	modStr, evStr, hasEv := strings.Cut(mods, ":")
	eventType = 1
	if hasEv {
		switch evStr {
		case "", "1":
			eventType = 1
		case "2":
			eventType = 2
		case "3":
			eventType = 3
		default:
			return 0, 0, false
		}
	}
	modNum := 1
	if modStr != "" {
		n, err := strconv.Atoi(modStr)
		if err != nil || n < 1 {
			return 0, 0, false
		}
		modNum = n
	}
	// Mask out CapsLock (64) and NumLock (128) lock bits.
	activeMods = (modNum - 1) &^ (64 | 128)
	return activeMods, eventType, true
}

func emitEditorModifiedKey(out chan<- ev, stop <-chan struct{}, code, shiftedCode, activeMods, eventType int) bool {
	// Never act on key release (:3).
	if eventType == 3 {
		return true
	}
	switch code {
	case 13, 57414: // Enter / Kitty KP_ENTER
		switch activeMods {
		case 0:
			return sendEv(out, stop, ev{t: evEnter})
		case 1: // Shift+Enter: press only, never repeat (:2) or release (:3)
			if eventType == 1 {
				return sendEv(out, stop, ev{t: evShiftEnter})
			}
		case 4: // Ctrl+Enter fallback: press only, never repeat (:2) or release (:3)
			if eventType == 1 {
				return sendEv(out, stop, ev{t: evCtrl, r: 'r'})
			}
		}
		return true
	case 27: // Esc (Kitty flag 1)
		if activeMods == 0 && eventType == 1 {
			return sendEv(out, stop, ev{t: evEsc})
		}
		return true
	case 9: // Tab
		if activeMods == 0 {
			return sendEv(out, stop, ev{t: evTab})
		}
		return true
	case 127, 8: // Backspace
		if activeMods == 0 {
			return sendEv(out, stop, ev{t: evBack})
		}
		return true
	}
	// Kitty may report Ctrl-^ as Ctrl+Shift+6, with or without
	// the shifted codepoint. Prefer the terminal's keyboard layout.
	if activeMods == 4 || activeMods == 5 {
		key := code
		if activeMods == 5 {
			switch {
			case shiftedCode != 0:
				key = shiftedCode
			case code == '2':
				key = '@'
			case code == '6':
				key = '^'
			case code == '-':
				key = '_'
			}
		}
		switch key {
		case ' ': // Ctrl-Space and Ctrl-@ both encode NUL.
			return sendEv(out, stop, ev{t: evCtrl, r: '@'})
		case '@', '[', '\\', ']', '^', '_':
			return sendEv(out, stop, ev{t: evCtrl, r: rune(key)})
		}
	}
	// Ctrl+<letter> in Kitty flag 1 / modifyOtherKeys.
	if activeMods == 4 && ((code >= 'a' && code <= 'z') || (code >= 'A' && code <= 'Z')) {
		r := rune(code | 0x20)
		switch r {
		case 'c':
			if eventType == 1 {
				return sendEv(out, stop, ev{t: evCtrlC})
			}
			return true
		case 'r', 'x':
			// Never repeat execution or an external editor launch.
			if eventType == 1 {
				return sendEv(out, stop, ev{t: evCtrl, r: r})
			}
			return true
		default:
			return sendEv(out, stop, ev{t: evCtrl, r: r})
		}
	}
	// Plain or shifted printable Unicode codepoint (including 4-byte runes above
	// U+FFFF, while excluding Kitty BMP PUA functional keys 0xE000..0xF8FF).
	if activeMods == 0 && isPrintableKittyCodepoint(code) {
		return sendEv(out, stop, ev{t: evRune, r: rune(code)})
	}
	if activeMods == 1 {
		r := shiftedCode
		if r <= 0 {
			if code >= 'a' && code <= 'z' {
				r = code - 'a' + 'A'
			} else {
				r = code
			}
		}
		if isPrintableKittyCodepoint(r) {
			return sendEv(out, stop, ev{t: evRune, r: rune(r)})
		}
	}
	return true
}

func emitCSI(out chan<- ev, stop <-chan struct{}, final byte, params []byte, pasteOn *atomic.Bool) bool {
	if final == 'O' && len(params) == 0 {
		return sendEv(out, stop, ev{t: evHold, holdOn: false})
	}
	editorKeys := pasteOn != nil && pasteOn.Load()
	if editorKeys {
		switch final {
		case '~':
			pstr := string(params)
			switch pstr {
			case "3":
				return sendEv(out, stop, ev{t: evDelete})
			case "1", "7":
				return sendEv(out, stop, ev{t: evHome})
			case "4", "8":
				return sendEv(out, stop, ev{t: evEnd})
			case "5":
				return sendEv(out, stop, ev{t: evPgUp})
			case "6":
				return sendEv(out, stop, ev{t: evPgDn})
			default:
				// xterm modifyOtherKeys format: CSI 27 ; <mods> ; <keycode> ~
				if rest, ok := strings.CutPrefix(pstr, "27;"); ok {
					modPart, keyPart, hasKey := strings.Cut(rest, ";")
					if hasKey && !strings.ContainsRune(keyPart, ';') {
						if activeMods, eventType, ok := parseCSIMods(modPart); ok {
							if code, err := strconv.Atoi(keyPart); err == nil && code >= 0 && code <= utf8.MaxRune {
								return emitEditorModifiedKey(out, stop, code, 0, activeMods, eventType)
							}
						}
					}
				}
			}
		case 'H':
			if len(params) == 0 {
				return sendEv(out, stop, ev{t: evHome})
			}
		case 'F':
			if len(params) == 0 {
				return sendEv(out, stop, ev{t: evEnd})
			}
		}
	}
	// Kitty reports a held key as CSI code;modifiers:2u. A release
	// (:3) is not another movement. Legacy PTYs simply repeat the rune.
	if final == 'u' {
		keyPart, mods, _ := strings.Cut(string(params), ";")
		baseKey, extraKey, _ := strings.Cut(keyPart, ":") // optional shifted and base key codes
		shiftedKey, _, _ := strings.Cut(extraKey, ":")
		if len(baseKey) == 0 || len(baseKey) > 7 {
			return true
		}
		code, err := strconv.Atoi(baseKey)
		if err != nil || code < 0 || code > utf8.MaxRune {
			return true
		}
		if editorKeys {
			activeMods, eventType, ok := parseCSIMods(mods)
			if !ok {
				return true
			}
			shifted := 0
			if shiftedKey != "" && len(shiftedKey) <= 7 {
				if sc, err := strconv.Atoi(shiftedKey); err == nil && sc >= 0 && sc <= utf8.MaxRune {
					shifted = sc
				}
			}
			return emitEditorModifiedKey(out, stop, code, shifted, activeMods, eventType)
		}
		if len(baseKey) > 3 {
			return true
		}
		switch mods {
		case "", "1", "1:1", "1:2":
			if strings.ContainsRune("hjklJK", rune(code)) {
				return emitKey(out, stop, byte(code))
			}
		case "2", "2:1", "2:2":
			if code == 'j' || code == 'k' {
				return emitKey(out, stop, byte(code-'a'+'A'))
			}
		}
		return true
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
	evTab: "tab", evEnter: "enter", evShiftEnter: "shift-enter", evEsc: "esc", evBack: "backspace",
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

func emitEOF(out chan<- ev, stop <-chan struct{}) {
	select {
	case <-stop:
	default:
		select {
		case out <- ev{t: evEOF}:
		default:
		}
	}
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
	return emitKeyWithMode(out, stop, b, &bracketedPasteMode)
}

func emitKeyWithMode(out chan<- ev, stop <-chan struct{}, b byte, editorOn *atomic.Bool) bool {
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
	case b == 0 || b >= 0x1c && b <= 0x1f:
		// Leave 0x1b (Ctrl-[) to the escape sequence decoder.
		if editorOn != nil && editorOn.Load() {
			return sendEv(out, stop, ev{t: evCtrl, r: rune(b | 0x40)})
		}
	case b >= 0x20 && b < 0x7f:
		return sendEv(out, stop, ev{t: evRune, r: rune(b)})
	}
	return true
}

func (s *screen) watchTermSignals(sigs ...os.Signal) func() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, sigs...)
	events := s.events
	done := make(chan struct{})
	go func() {
		select {
		case <-ch:
			select {
			case events <- ev{t: evEOF}:
			default:
			}
		case <-done:
		}
	}()
	return func() {
		signal.Stop(ch)
		close(done)
	}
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
