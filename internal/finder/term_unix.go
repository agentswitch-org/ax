//go:build unix

package finder

import (
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/term"
)

func openTTYOut() (*os.File, error) {
	return os.OpenFile("/dev/tty", os.O_WRONLY, 0)
}

func prepareTTYOut(*os.File) {}

func restoreTTYOut(*os.File) {}

func measureTTYSize(out *os.File) (int, int, error) {
	return term.GetSize(int(out.Fd()))
}

func (s *screen) watchResize() func() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGWINCH)
	return forwardResize(ch, s.events, func() { signal.Stop(ch) })
}
