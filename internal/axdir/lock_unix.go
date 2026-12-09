//go:build unix

package axdir

import (
	"os"

	"golang.org/x/sys/unix"
)

func Lock(file *os.File, wait bool) error {
	flags := unix.LOCK_EX
	if !wait {
		flags |= unix.LOCK_NB
	}
	return unix.Flock(int(file.Fd()), flags)
}
