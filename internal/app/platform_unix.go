//go:build unix

package app

import (
	"syscall"
)

func execReplace(path string, argv, env []string) error {
	return syscall.Exec(path, argv, env)
}
