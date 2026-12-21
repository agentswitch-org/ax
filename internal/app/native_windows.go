//go:build windows

package app

import (
	"os"

	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/session"
)

func execOMPProcess(id, path string, argv, env []string, release func()) error {
	return runNativeProcess(id, path, argv, env, release)
}

func execNativeProcess(id, path string, argv, env []string) error {
	return runNativeProcess(id, path, argv, env, nil)
}

func runNativeProcess(id, path string, argv, env []string, releaseOMP func()) error {
	terminalHandoffForExec()
	c := execCommand(path, argv[1:]...)
	c.Env = env
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := c.Start(); err != nil {
		return err
	}
	if releaseOMP != nil {
		// Unlike Unix exec, waiting here would keep the launch UUID locked
		// for the lifetime of the child, including after /new.
		releaseOMP()
		recordOpened(session.Session{Details: session.Details{ID: id}})
		id = ""
	} else if id != "" {
		if err := live.StartDirect(id, c.Process.Pid, nativeShellCommand(argv)); err != nil {
			c.Process.Kill()
			c.Wait()
			return err
		}
		recordOpened(session.Session{Details: session.Details{ID: id}})
	}
	err := c.Wait()
	if id != "" {
		live.Remove(id)
	}
	exitProcess(exitStatus(err))
	return nil
}
