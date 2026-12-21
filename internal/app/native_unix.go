//go:build unix

package app

import (
	"os"
	"time"

	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/meta"
)

func execNativeProcess(id, path string, argv, env []string) error {
	if id == "" {
		return execReplaceFn(path, argv, env)
	}
	if err := live.StartDirect(id, os.Getpid(), nativeShellCommand(argv)); err != nil {
		return err
	}
	defer live.Remove(id)
	return execWithOpened(id, path, argv, env)
}

// The claim descriptor closes automatically on successful exec.
func execOMPProcess(id, path string, argv, env []string, _ func()) error {
	return execWithOpened(id, path, argv, env)
}

func execWithOpened(id, path string, argv, env []string) error {
	finish, err := meta.BeginOpened(id, time.Now())
	if err != nil {
		axlog.Printf("record opening %s: %v", id, err)
	}
	err = execReplaceFn(path, argv, env)
	if finish != nil {
		err = finish(err)
	}
	return err
}
