//go:build unix

package service

import (
	"os"
	"syscall"
)

func openConfinedFile(root *os.Root, rel string) (*os.File, error) {
	return root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
