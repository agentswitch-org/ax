//go:build darwin || freebsd || openbsd || netbsd

package mux

import (
	"strings"

	"golang.org/x/sys/unix"
)

func ttyAtShellLineEditor(ttyPath, shellCmd string) bool {
	fd, err := unix.Open(ttyPath, unix.O_RDONLY|unix.O_NOCTTY|unix.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer unix.Close(fd)
	tios, err := unix.IoctlGetTermios(fd, unix.TIOCGETA)
	if err != nil {
		return false
	}
	if tios.Lflag&(unix.ICANON|unix.ECHO) != 0 {
		return false
	}
	base := strings.ToLower(strings.TrimPrefix(shellCmd, "-"))
	if (base == "bash" || base == "sh") && tios.Iflag&unix.ICRNL != 0 {
		return false
	}
	return true
}
