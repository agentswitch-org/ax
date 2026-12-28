//go:build darwin || linux

package axdir

import (
	"os"
	"runtime"
	"syscall"
)

func StatPath(path string) (FileStamp, error) {
	var st syscall.Stat_t
	for {
		err := syscall.Stat(path, &st)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return FileStamp{}, err
		}
		return stampFromStat(&st), nil
	}
}

// StatOpenFile stamps the handle being read, even if its path was replaced.
func StatOpenFile(f *os.File) (FileStamp, error) {
	var st syscall.Stat_t
	for {
		err := syscall.Fstat(int(f.Fd()), &st)
		runtime.KeepAlive(f)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return FileStamp{}, err
		}
		return stampFromStat(&st), nil
	}
}
