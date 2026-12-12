//go:build unix

package finder

import (
	"bufio"
	"errors"
	"os"
	"time"

	"golang.org/x/term"
)

type termState = term.State

func makeRawInput(tty *os.File) (*termState, error) { return changeInputMode(tty, nil) }

func reRawInput(tty *os.File) error {
	_, err := makeRawInput(tty)
	return err
}

func restoreInput(tty *os.File, st *termState) {
	if st != nil {
		changeInputMode(tty, st)
	}
}

func changeInputMode(tty *os.File, old *termState) (next *termState, err error) {
	raw, err := tty.SyscallConn()
	if err != nil {
		return nil, err
	}
	controlErr := raw.Control(func(fd uintptr) {
		if old == nil {
			next, err = term.MakeRaw(int(fd))
		} else {
			err = term.Restore(int(fd), old)
		}
	})
	return next, errors.Join(err, controlErr)
}

func startInputReader(tty *os.File, out chan ev, stop chan struct{}, done chan struct{}) (func(), error) {
	if err := tty.SetReadDeadline(time.Time{}); err != nil {
		return nil, err
	}
	go func() {
		defer close(done)
		reader := bufio.NewReaderSize(tty, 256)
		decodeInput(func(timeout time.Duration) (byte, error) {
			if reader.Buffered() == 0 {
				deadline := time.Time{}
				if timeout > 0 {
					deadline = time.Now().Add(timeout)
				}
				if err := tty.SetReadDeadline(deadline); err != nil {
					return 0, err
				}
			}
			return reader.ReadByte()
		}, out, stop)
		select {
		case <-stop:
		default:
			select {
			case out <- ev{t: evEOF}:
			default:
			}
		}
	}()
	return func() { tty.Close(); <-done }, nil
}
