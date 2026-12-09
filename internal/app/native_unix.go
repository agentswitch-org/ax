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
	var finish func(error) error
	if id != "" {
		if err := live.StartDirect(id, os.Getpid(), nativeShellCommand(argv)); err != nil {
			return err
		}
		defer live.Remove(id)
		var err error
		finish, err = meta.BeginOpened(id, time.Now())
		if err != nil {
			axlog.Printf("record opening %s: %v", id, err)
		}
	}
	err := execReplaceFn(path, argv, env)
	if finish != nil {
		err = finish(err)
	}
	return err
}
