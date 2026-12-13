//go:build unix

package finder

import (
	"os"
	"os/signal"
	"syscall"
	"time"

	"golang.org/x/term"
)

const escSeqTimeout = 20 * time.Millisecond

func openTTYOut() (*os.File, error) {
	return os.OpenFile("/dev/tty", os.O_WRONLY, 0)
}

func prepareTTYOut(*os.File) {}

func restoreTTYOut(*os.File) {}

func setConsoleMouse(*os.File, bool) {}

func measureTTYSize(out *os.File) (int, int, error) {
	return term.GetSize(int(out.Fd()))
}

func (s *screen) watchResize() func() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGWINCH)
	return forwardResize(ch, s.events, func() { signal.Stop(ch) })
}

func (s *screen) watchTerm() func() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGTERM, syscall.SIGHUP)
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
