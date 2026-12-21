package app

import (
	"bytes"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/google/uuid"
)

//go:embed pi/route.ts
var piRouteExtension []byte

// ExecPiLaunch runs inside the newly placed Target. The service has already
// allocated the Session ID and expanded the model and launch arguments. A
// second `ax pi` would allocate a different ID, and a direct `pi` would skip
// both the route extension and the launch PID/birth record it authenticates.
func ExecPiLaunch(args []string) error {
	id := os.Getenv("AX_SESSION_ID")
	if len(args) == 0 || args[0] != id || len(id) != 36 || uuid.Validate(id) != nil || !harness.PiRouteAllowed(args[1:]) {
		return fmt.Errorf("invalid Pi launch identity or arguments")
	}
	plan := nativeCommand{Argv: append([]string{"pi", "--session-id"}, args...)}
	preparePiRoute(config.Harness{Format: "pi"}, id, "", &plan)
	return execNativeFn(id, plan)
}

func preparePiRoute(h config.Harness, id, transcript string, plan *nativeCommand) {
	args := plan.Argv
	if h.Format != "pi" || id == "" || len(args) < 3 || filepath.Base(args[0]) != "pi" ||
		!slices.Contains([]string{"tmux", "tern"}, mux.DetectedName()) {
		return
	}
	launch := args[1] == "--session-id" && args[2] == id
	resume := transcript != "" && args[1] == "--session" && args[2] == transcript
	if (!launch && !resume) || !harness.PiRouteAllowed(args[3:]) {
		return
	}
	path := filepath.Join(axdir.State("pi-tui"), "route.ts")
	if data, _ := os.ReadFile(path); !bytes.Equal(data, piRouteExtension) {
		if err := axdir.WriteFileAtomic(path, piRouteExtension, 0600); err != nil {
			axlog.Printf("Pi TUI extension: %v", err)
			return
		}
	}
	plan.Argv = slices.Insert(args, 3, "--extension", path)
}
