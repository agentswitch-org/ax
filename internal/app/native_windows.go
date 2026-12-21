//go:build windows

package app

import (
	"os"

	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/session"
)

func execWithOpened(id, path string, argv, env []string) error {
	recordOpened(session.Session{Details: session.Details{ID: id}})
	return execNativeProcess("", path, argv, env)
}

func execNativeProcess(id, path string, argv, env []string) error {
	terminalHandoffForExec()
	c := execCommand(path, argv[1:]...)
	c.Env = env
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := c.Start(); err != nil {
		return err
	}
	if id != "" {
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
