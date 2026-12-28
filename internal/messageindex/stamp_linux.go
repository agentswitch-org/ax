//go:build linux

package messageindex

import (
	"os"
	"syscall"

	"github.com/agentswitch-org/ax/internal/axdir"
)

func statOpenFile(f *os.File) (axdir.FileStamp, error) {
	var st syscall.Stat_t
	for {
		err := syscall.Fstat(int(f.Fd()), &st)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return axdir.FileStamp{}, err
		}
		mode := st.Mode & syscall.S_IFMT
		return axdir.FileStamp{
			Dev:       uint64(st.Dev),
			Ino:       uint64(st.Ino),
			Size:      st.Size,
			MTimeSec:  int64(st.Mtim.Sec),
			MTimeNsec: int64(st.Mtim.Nsec),
			CTimeSec:  int64(st.Ctim.Sec),
			CTimeNsec: int64(st.Ctim.Nsec),
			IsDir:     mode == syscall.S_IFDIR,
			IsReg:     mode == syscall.S_IFREG,
			HasCTime:  true,
			Valid:     true,
		}, nil
	}
}
