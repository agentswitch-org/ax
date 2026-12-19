package app

import (
	"bytes"
	_ "embed"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
)

//go:embed pi/route.ts
var piRouteExtension []byte

func preparePiRoute(h config.Harness, id, transcript string, plan *nativeCommand) {
	args := plan.Argv
	if h.Format != "pi" || id == "" || len(args) < 3 || filepath.Base(args[0]) != "pi" ||
		mux.DetectedName() != "tmux" {
		return
	}
	launch := args[1] == "--session-id" && args[2] == id
	resume := transcript != "" && args[1] == "--session" && args[2] == transcript
	if !launch && !resume {
		return
	}
	for _, arg := range args[3:] {
		flag, _, _ := strings.Cut(arg, "=")
		switch flag {
		case "--no-extensions", "-ne", "--no-session", "--print", "-p", "--mode", "--session-id", "--session", "--continue", "-c", "--resume", "-r":
			return
		}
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
