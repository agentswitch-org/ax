package finder

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func openTTY() (*os.File, error) {
	process, err := unix.SysctlKinfoProc("kern.proc.pid", os.Getpid())
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir("/dev")
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if entry.Type()&os.ModeCharDevice == 0 {
			continue
		}
		path := filepath.Join("/dev", entry.Name())
		var stat unix.Stat_t
		if unix.Stat(path, &stat) == nil && stat.Rdev == process.Eproc.Tdev {
			return os.OpenFile(path, os.O_RDWR, 0)
		}
	}
	return nil, &os.PathError{Op: "open", Path: "/dev/tty", Err: unix.ENXIO}
}
