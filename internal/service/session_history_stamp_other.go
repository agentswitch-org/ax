//go:build !darwin && !linux

package service

import "os"

func fileChangeStamp(os.FileInfo) (fileStamp, bool) {
	return fileStamp{}, false
}
