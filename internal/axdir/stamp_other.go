//go:build !darwin && !linux && !windows

package axdir

import (
	"os"
	"time"
)

const subsecStampSlack = 50 * time.Millisecond

func StatPath(path string) (FileStamp, error) {
	return fallbackStamp(os.Stat(path))
}

func StatOpenFile(f *os.File) (FileStamp, error) {
	return fallbackStamp(f.Stat())
}

func fallbackStamp(info os.FileInfo, err error) (FileStamp, error) {
	if err != nil {
		return FileStamp{}, err
	}
	mt := info.ModTime()
	return FileStamp{
		Size:      info.Size(),
		MTimeSec:  mt.Unix(),
		MTimeNsec: int64(mt.Nanosecond()),
		IsDir:     info.IsDir(),
		IsReg:     info.Mode().IsRegular(),
		Valid:     true,
	}, nil
}
