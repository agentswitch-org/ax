//go:build unix

package app

import (
	"os/exec"
	"syscall"
)

func execReplace(path string, argv, env []string) error {
	return syscall.Exec(path, argv, env)
}

func detachBackgroundCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
