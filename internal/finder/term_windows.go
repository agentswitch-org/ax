//go:build windows

package finder

import (
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/term"
)

// Windows' default timer tick is ~15.6ms; keep the escape-sequence timeout well
// above two ticks so multi-byte CSI sequences do not split under scheduler jitter.
const escSeqTimeout = 40 * time.Millisecond

var (
	ttyOutMode   uint32
	ttyOutModeOK bool
)

func openTTY() (*os.File, error) {
	return os.OpenFile("CONIN$", os.O_RDWR, 0)
}

func openTTYOut() (*os.File, error) {
	f, err := os.OpenFile("CONOUT$", os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	h := windows.Handle(f.Fd())
	var mode uint32
	if windows.GetConsoleMode(h, &mode) == nil {
		ttyOutMode = mode
		ttyOutModeOK = true
		prepareTTYOut(f)
	}
	return f, nil
}

func prepareTTYOut(f *os.File) {
	if f == nil || !ttyOutModeOK {
		return
	}
	h := windows.Handle(f.Fd())
	_ = windows.SetConsoleMode(h, ttyOutMode|windows.ENABLE_PROCESSED_OUTPUT|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING)
}

func restoreTTYOut(f *os.File) {
	if f == nil || !ttyOutModeOK {
		return
	}
	_ = windows.SetConsoleMode(windows.Handle(f.Fd()), ttyOutMode)
}

func setConsoleMouse(tty *os.File, enabled bool) {
	if tty == nil {
		return
	}
	h := windows.Handle(tty.Fd())
	var mode uint32
	if windows.GetConsoleMode(h, &mode) != nil {
		return
	}
	if enabled {
		mode |= windows.ENABLE_MOUSE_INPUT | windows.ENABLE_EXTENDED_FLAGS
	} else {
		mode &^= windows.ENABLE_MOUSE_INPUT
	}
	_ = windows.SetConsoleMode(h, mode)
}

func measureTTYSize(out *os.File) (int, int, error) {
	var live []terminalSize
	c, r, err := term.GetSize(int(out.Fd()))
	if err == nil {
		live = append(live, terminalSize{cols: c, rows: r})
	}
	if c2, r2, e := term.GetSize(int(os.Stdout.Fd())); e == nil {
		live = append(live, terminalSize{cols: c2, rows: r2})
	}
	if c, r, ok := chooseTerminalSize(live...); ok {
		return c, r, nil
	}
	var fallback []terminalSize
	if c, r, ok := envTTYSize("AX_COLUMNS", "AX_LINES"); ok {
		fallback = append(fallback, terminalSize{cols: c, rows: r})
	}
	if c, r, ok := envTTYSize("COLUMNS", "LINES"); ok {
		fallback = append(fallback, terminalSize{cols: c, rows: r})
	}
	if c, r, ok := chooseTerminalSize(fallback...); ok {
		return c, r, nil
	}
	return c, r, err
}

func envTTYSize(colsName, rowsName string) (int, int, bool) {
	cols, err := strconv.Atoi(os.Getenv(colsName))
	if err != nil || cols <= 0 {
		return 0, 0, false
	}
	rows, err := strconv.Atoi(os.Getenv(rowsName))
	if err != nil || rows <= 0 {
		rows = 24
	}
	return cols, rows, true
}

func cancelTTYRead(f *os.File) {
	if f == nil {
		return
	}

	_ = wakeConsoleInput(f)
	_ = windows.CancelIoEx(windows.Handle(f.Fd()), nil)
}

func (s *screen) watchResize() func() {
	return forwardResize(winResize, s.events, func() {})
}

func (s *screen) watchTerm() func() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		select {
		case <-ch:
			select {
			case s.events <- ev{t: evEOF}:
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
