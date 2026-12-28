//go:build !darwin && !linux

package messageindex

import (
	"os"

	"github.com/agentswitch-org/ax/internal/axdir"
)

func statOpenFile(f *os.File) (axdir.FileStamp, error) {
	info, err := f.Stat()
	if err != nil {
		return axdir.FileStamp{}, err
	}
	mt := info.ModTime()
	return axdir.FileStamp{
		Size:      info.Size(),
		MTimeSec:  mt.Unix(),
		MTimeNsec: int64(mt.Nanosecond()),
		IsDir:     info.IsDir(),
		IsReg:     info.Mode().IsRegular(),
		Valid:     true,
	}, nil
}
