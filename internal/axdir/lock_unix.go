//go:build unix

package axdir

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func Lock(file *os.File, wait bool) error {
	flags := unix.LOCK_EX
	if !wait {
		flags |= unix.LOCK_NB
	}
	for {
		err := unix.Flock(int(file.Fd()), flags)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return fmt.Errorf("%w: %w", ErrLocked, err)
		}
		return err
	}
}
