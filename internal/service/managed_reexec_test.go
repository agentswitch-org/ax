//go:build darwin || linux

package service_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"

	"github.com/agentswitch-org/ax/internal/app"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/testcmd"
)

// The supervisor re-execs the current binary. Use the production entry
// points in the test executable, without relying on an installed ax.
func init() {
	if len(os.Args) < 2 {
		return
	}
	var err error
	switch os.Args[1] {
	case "__ax_supervise":
		err = testcmd.RunOwned(broker.Serve)
	case "__ax_child":
		err = app.ExecManagedChild(os.Args[2:])
	case "__ax_run":
		// Let the integration test hold the actual launcher before it joins
		// the owner, without delaying the supervisor or any other viewer.
		if socket := os.Getenv("AX_TEST_LAUNCH_GATE"); socket != "" {
			err = exec.Command("tmux", "-S", socket, "wait-for", "-S", "launcher", ";", "wait-for", "join").Run()
		}
		if err == nil {
			err = harness.RunManaged(context.Background(), os.Args[2:], app.ManagedViewer{})
		}
	case "__ax_view":
		err = broker.Attach(context.Background(), os.Args[2], os.Args[3], app.ManagedViewer{})
	default:
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}
