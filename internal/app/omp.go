package app

import (
	"bytes"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/google/uuid"
)

//go:embed omp/route.ts
var ompRouteExtension []byte

// ExecOMPLaunch runs in the placed Target so the registered PID survives exec.
func ExecOMPLaunch(cfg config.Config, args []string) error {
	id := os.Getenv("AX_SESSION_ID")
	h, ok := harness.LookupConfig(cfg.Harnesses, "omp")
	if !ok || !harness.StockOMPLaunch(h) || len(args) == 0 || args[0] != id || len(id) != 36 || uuid.Validate(id) != nil {
		return fmt.Errorf("invalid omp launch identity or configuration")
	}
	plan, err := harness.PlanLaunch(cfg, h, harness.LaunchPlanOptions{NewID: id, Args: args[1:]})
	if err != nil {
		return err
	}
	return execNativeFn(id, plan)
}

func prepareOMPRoute(plan *nativeCommand) error {
	dir, err := filepath.Abs(axdir.State("omp-tui"))
	if err != nil {
		return err
	}
	path := filepath.Join(dir, "route.ts")
	if data, _ := os.ReadFile(path); !bytes.Equal(data, ompRouteExtension) {
		if err := axdir.WriteFileAtomic(path, ompRouteExtension, 0600); err != nil {
			return err
		}
	}
	plan.Argv = slices.Insert(plan.Argv, 3, "--extension", path)
	plan.Env = append(plan.Env, "AX_OMP_ROUTE_DIR="+dir)
	return nil
}
