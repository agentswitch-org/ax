//go:build !darwin && !linux

package axdir

import (
	"os"
	"time"
)

const subsecStampSlack = 50 * time.Millisecond

func StatPath(path string) (FileStamp, error) {
	info, err := os.Stat(path)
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
