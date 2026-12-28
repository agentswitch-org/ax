//go:build unix

package queryfile

import (
	"errors"
	"os"
	"syscall"
)

const openNoFollowFlag = syscall.O_NOFOLLOW

func isNoFollowErr(err error) bool {
	return errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.EMLINK)
}

func syncDir(root *os.Root) {
	f, err := root.Open(".")
	if err != nil {
		return
	}
	_ = f.Sync()
	_ = f.Close()
}
