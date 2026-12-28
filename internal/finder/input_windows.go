//go:build windows

package finder

import (
	"os"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

type termState struct {
	mode uint32
}

func rawInputMode(mode uint32) uint32 {
	mode &^= windows.ENABLE_ECHO_INPUT | windows.ENABLE_LINE_INPUT | windows.ENABLE_PROCESSED_INPUT
	mode &^= windows.ENABLE_QUICK_EDIT_MODE
	mode |= windows.ENABLE_WINDOW_INPUT | windows.ENABLE_MOUSE_INPUT | windows.ENABLE_EXTENDED_FLAGS
	return mode
}

func makeRawInput(tty *os.File) (*termState, error) {
	h := windows.Handle(tty.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(h, &mode); err != nil {
		return nil, err
	}
	if err := windows.SetConsoleMode(h, rawInputMode(mode)); err != nil {
		return nil, err
	}
	return &termState{mode: mode}, nil
}

func reRawInput(tty *os.File) error {
	h := windows.Handle(tty.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(h, &mode); err != nil {
		return err
	}
	return windows.SetConsoleMode(h, rawInputMode(mode))
}

func restoreInput(tty *os.File, st *termState) {
	if st != nil {
		_ = windows.SetConsoleMode(windows.Handle(tty.Fd()), st.mode)
	}
}

func startInputReader(tty *os.File, out chan ev, stop chan struct{}, done chan struct{}) (func(), error) {
	go readEvents(tty, out, stop, done)
	return func() { cancelTTYRead(tty); tty.Close(); waitReaderExit(done) }, nil
}

type inputRecord struct {
	eventType uint16
	_         uint16
	event     [4]uint32
}

type keyEventRecord struct {
	keyDown         int32
	repeatCount     uint16
	virtualKeyCode  uint16
	virtualScanCode uint16
	unicodeChar     uint16
	controlKeyState uint32
}

var (
	kernel32               = windows.NewLazySystemDLL("kernel32.dll")
	procReadConsoleInputW  = kernel32.NewProc("ReadConsoleInputW")
	procWriteConsoleInputW = kernel32.NewProc("WriteConsoleInputW")
)

func readConsoleInput(h windows.Handle, recs []inputRecord) (uint32, error) {
	var n uint32
	r, _, err := procReadConsoleInputW.Call(uintptr(h), uintptr(unsafe.Pointer(&recs[0])), uintptr(len(recs)), uintptr(unsafe.Pointer(&n)))
	if r == 0 {
		return 0, err
	}
	return n, nil
}

func writeConsoleInput(h windows.Handle, rec *inputRecord) error {
	var n uint32
	r, _, err := procWriteConsoleInputW.Call(uintptr(h), uintptr(unsafe.Pointer(rec)), 1, uintptr(unsafe.Pointer(&n)))
	if r == 0 {
		return err
	}
	return nil
}

const sentinelScan = 0xFFFF

func wakeConsoleInput(tty *os.File) error {
	rec := inputRecord{eventType: windows.KEY_EVENT}
	k := (*keyEventRecord)(unsafe.Pointer(&rec.event))
	k.keyDown = 1
	k.virtualScanCode = sentinelScan
	return writeConsoleInput(windows.Handle(tty.Fd()), &rec)
}

var winResize = make(chan struct{}, 1)

func notifyResize() {
	select {
	case winResize <- struct{}{}:
	default:
	}
}

func readEvents(tty *os.File, out chan<- ev, stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	h := windows.Handle(tty.Fd())
	var recs [16]inputRecord
	var pendingHigh uint16
	var mouseButtons uint32
	for {
		select {
		case <-stop:
			return
		default:
		}
		n, err := readConsoleInput(h, recs[:])
		if err != nil {
			emitEOF(out, stop)
			return
		}
		for i := uint32(0); i < n; i++ {
			select {
			case <-stop:
				return
			default:
			}
			switch recs[i].eventType {
			case windows.KEY_EVENT:
				k := (*keyEventRecord)(unsafe.Pointer(&recs[i].event))
				if k.virtualScanCode == sentinelScan {
					continue
				}
				if k.keyDown == 0 {
					continue
				}
				repeat := int(k.repeatCount)
				if repeat < 1 {
					repeat = 1
				}
				if bracketedPasteMode.Load() {
					ctrl := k.controlKeyState&(windows.LEFT_CTRL_PRESSED|windows.RIGHT_CTRL_PRESSED) != 0
					if (k.virtualKeyCode == windows.VK_RETURN && (ctrl || k.controlKeyState&windows.SHIFT_PRESSED != 0)) ||
						(ctrl && k.virtualKeyCode == 'X') {
						repeat = 1
					}
				}
				for ; repeat > 0; repeat-- {
					if !emitKeyRecord(out, stop, k, &pendingHigh) {
						return
					}
				}
			case windows.WINDOW_BUFFER_SIZE_EVENT:
				notifyResize()
			case windows.MOUSE_EVENT:
				r := recs[i].event
				if !emitConsoleMouse(out, stop, r, &mouseButtons) {
					return
				}
			}
		}
	}
}

func consoleViewportOffset() (int, int) {
	outputMu.Lock()
	out := sharedOut
	outputMu.Unlock()
	if out == nil {
		return 0, 0
	}
	var csbi windows.ConsoleScreenBufferInfo
	if err := windows.GetConsoleScreenBufferInfo(windows.Handle(out.Fd()), &csbi); err != nil {
		return 0, 0
	}
	return int(csbi.Window.Left), int(csbi.Window.Top)
}

func emitConsoleMouse(out chan<- ev, stop <-chan struct{}, r [4]uint32, buttons *uint32) bool {
	code := 0
	if r[2]&windows.SHIFT_PRESSED != 0 {
		code |= 4
	}
	if r[2]&(windows.LEFT_ALT_PRESSED|windows.RIGHT_ALT_PRESSED) != 0 {
		code |= 8
	}
	if r[2]&(windows.LEFT_CTRL_PRESSED|windows.RIGHT_CTRL_PRESSED) != 0 {
		code |= 16
	}
	offX, offY := consoleViewportOffset()
	x, y := int(int16(r[0]&0xffff))-offX, int(int16(r[0]>>16))-offY
	current := r[1] & 0xffff
	released := false
	switch r[3] {
	case 4, 8:
		code |= 64
		if r[3] == 8 {
			code |= 2
		}
		if (int16(r[1]>>16) < 0) != (r[3] == 8) {
			code |= 1
		}
	default:
		prev := *buttons
		*buttons = current
		diff := prev ^ current
		var mask uint32
		if r[3] == 1 {
			mask = current
		} else if diff != 0 {
			added := current &^ prev
			removed := prev &^ current
			if removed != 0 && added == 0 {
				released = true
				mask = removed
			} else {
				mask = added
			}
		} else {
			mask = current
		}
		if mask == 0 {
			return true
		}
		switch {
		case mask&1 != 0:
		case mask&4 != 0:
			code |= 1
		case mask&2 != 0:
			code |= 2
		default:
			return true
		}
		if r[3] == 1 && !released {
			code |= 32
		}
	}
	return emitMouse(out, stop, code, x, y, released)
}

func emitKeyRecord(out chan<- ev, stop <-chan struct{}, k *keyEventRecord, pendingHigh *uint16) bool {
	state := k.controlKeyState
	shift := state&windows.SHIFT_PRESSED != 0
	ctrl := state&(windows.LEFT_CTRL_PRESSED|windows.RIGHT_CTRL_PRESSED) != 0
	alt := state&(windows.LEFT_ALT_PRESSED|windows.RIGHT_ALT_PRESSED) != 0
	if bracketedPasteMode.Load() && k.virtualKeyCode == windows.VK_RETURN && !alt {
		if shift && !ctrl {
			*pendingHigh = 0
			return sendEv(out, stop, ev{t: evShiftEnter})
		}
		if ctrl && !shift {
			*pendingHigh = 0
			return sendEv(out, stop, ev{t: evCtrl, r: 'r'})
		}
	}
	c := k.unicodeChar
	if c == 0 {
		*pendingHigh = 0
		switch k.virtualKeyCode {
		case windows.VK_UP:
			return sendEv(out, stop, ev{t: evUp})
		case windows.VK_DOWN:
			return sendEv(out, stop, ev{t: evDown})
		case windows.VK_LEFT:
			return sendEv(out, stop, ev{t: evLeft})
		case windows.VK_RIGHT:
			return sendEv(out, stop, ev{t: evRight})
		case windows.VK_DELETE, windows.VK_HOME, windows.VK_END, windows.VK_PRIOR, windows.VK_NEXT:

			return true
		}
		if ctrl && k.virtualKeyCode == 'C' {
			return sendEv(out, stop, ev{t: evCtrlC})
		}
		if ctrl && k.virtualKeyCode >= 'A' && k.virtualKeyCode <= 'Z' {
			return sendEv(out, stop, ev{t: evCtrl, r: rune(k.virtualKeyCode - 'A' + 'a')})
		}
		return true
	}
	if !utf16.IsSurrogate(rune(c)) {
		*pendingHigh = 0
	}

	if alt && !ctrl {
		if !sendEv(out, stop, ev{t: evEsc}) {
			return false
		}
	}
	switch {
	case k.virtualKeyCode == windows.VK_BACK:

		return sendEv(out, stop, ev{t: evBack})
	case c == 0x1b:
		return sendEv(out, stop, ev{t: evEsc})
	case c < 0x80:
		return emitKey(out, stop, byte(c))
	case utf16.IsSurrogate(rune(c)):
		if c >= 0xD800 && c <= 0xDBFF {
			*pendingHigh = c
			return true
		}
		if c >= 0xDC00 && c <= 0xDFFF && *pendingHigh != 0 {
			r := utf16.DecodeRune(rune(*pendingHigh), rune(c))
			*pendingHigh = 0
			if r != 0xFFFD {
				return sendEv(out, stop, ev{t: evRune, r: r})
			}
		} else {
			*pendingHigh = 0
		}
		return true
	case c >= 0x20:
		return sendEv(out, stop, ev{t: evRune, r: rune(c)})
	}
	return true
}
