//go:build darwin

package service

import (
	"os"
	"syscall"
)

func fileChangeStamp(info os.FileInfo) (fileStamp, bool) {
	if info == nil || !info.Mode().IsRegular() {
		return fileStamp{}, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileStamp{}, false
	}
	return fileStamp{
		dev:       uint64(st.Dev),
		ino:       uint64(st.Ino),
		size:      st.Size,
		mtimeSec:  int64(st.Mtimespec.Sec),
		mtimeNsec: int64(st.Mtimespec.Nsec),
		ctimeSec:  int64(st.Ctimespec.Sec),
		ctimeNsec: int64(st.Ctimespec.Nsec),
	}, true
}
