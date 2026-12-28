//go:build darwin

package axdir

import (
	"syscall"
	"time"
)

const subsecStampSlack = 5 * time.Millisecond

func stampFromStat(st *syscall.Stat_t) FileStamp {
	mode := st.Mode & syscall.S_IFMT
	return FileStamp{
		Dev:       uint64(st.Dev),
		Ino:       uint64(st.Ino),
		Size:      st.Size,
		MTimeSec:  int64(st.Mtimespec.Sec),
		MTimeNsec: int64(st.Mtimespec.Nsec),
		CTimeSec:  int64(st.Ctimespec.Sec),
		CTimeNsec: int64(st.Ctimespec.Nsec),
		IsDir:     mode == syscall.S_IFDIR,
		IsReg:     mode == syscall.S_IFREG,
		HasCTime:  true,
		Valid:     true,
	}
}
