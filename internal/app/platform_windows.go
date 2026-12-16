//go:build windows

package app

import (
	"os"
	"os/exec"

	"github.com/agentswitch-org/ax/internal/finder"
)

var (
	terminalHandoffForExec = finder.ShutdownInputForExec
	execCommand            = exec.Command
	exitProcess            = os.Exit
)

func execReplace(path string, argv, env []string) error {
	return execNativeProcess("", path, argv, env)
}

func detachBackgroundCmd(_ *exec.Cmd) {}

func exitStatus(err error) int {
	if err == nil {
		return 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode()
	}
	return 1
}
