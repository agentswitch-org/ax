//go:build unix

package app

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
)

// ExecManagedChild runs on the supervisor's PTY. Its PID survives exec, so
// extension birth records identify the actual harness, never a viewer. The
// supervisor already holds the claim; a second claim would reject this exec.
func ExecManagedChild(args []string) error {
	if len(args) < 4 || args[0] != os.Getenv("AX_SESSION_ID") || axdir.ValidateSessionID(args[0]) != nil || args[1] == "" || !filepath.IsAbs(args[3]) {
		return errors.New("invalid managed harness launch")
	}
	id := args[0]
	h := config.Harness{Name: args[1], Format: args[2]}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	plan := nativeCommand{Argv: args[3:], Dir: dir}
	if h.Format == "omp" {
		// OMP can negotiate a Tern surface over the PTY even without
		// TERM_PROGRAM. Only the shared text grid survives viewer changes.
		plan.Env = append(plan.Env, "PI_TUI_NATIVE=0")
	}
	if os.Getenv("AX_MANAGED_RUN_ID") != "" {
		plan.Env = append(plan.Env, fmt.Sprintf("AX_AGENT_FEED_PID=%d", os.Getpid()))
	}
	argv := plan.Argv
	if len(argv) >= 3 && (h.Format == "omp" || filepath.Base(argv[0]) == h.Format) {
		launch := argv[1] == "--session-id" && argv[2] == id
		switch h.Format {
		case "omp":
			if argv[1] == "--resume" {
				if current, _ := session.OMPHeader(argv[2]); current != id {
					return fmt.Errorf("omp transcript no longer identifies Session %q", id)
				}
			}
			if (launch || argv[1] == "--resume") && harness.OMPInteractive(argv[3:]) {
				if err := prepareOMPRoute(&plan); err != nil {
					return err
				}
				if err := live.StartOMP(id, os.Getpid()); err != nil {
					return err
				}
			}
		case "pi":
			if argv[1] == "--session" && filepath.IsAbs(argv[2]) {
				if current, omp := session.OMPHeader(argv[2]); omp || current != id {
					return fmt.Errorf("Pi transcript no longer identifies Session %q", id)
				}
			}
			if (launch || argv[1] == "--session") && harness.PiRouteAllowed(argv[3:]) {
				if err := installPiRoute(&plan); err != nil {
					return err
				}
				if err := live.StartPi(id, os.Getpid()); err != nil {
					return err
				}
			}
		}
	}
	prepareOpenCode(h, &plan)
	prepareManagedCodexIdentity(h, &plan)
	plan.Argv, err = configuredNativeArgv(plan.Argv, cfg.Shell)
	if err != nil {
		return err
	}
	if strings.TrimSpace(cfg.Shell) != "" {
		// Login shells can reset PATH before executing the command. Restore
		// the caller's path for scripts, shims and their interpreters too.
		last := len(plan.Argv) - 1
		plan.Argv[last] = shell.InheritEnv([]shell.Op{shell.SetLiteral("PATH", os.Getenv("PATH"))}, plan.Argv[last])
	}
	path, err := exec.LookPath(plan.Argv[0])
	if err != nil {
		return err
	}
	if os.Getenv("AX_PENDING_VISIT") != "" {
		// The picker acknowledges attention only after native focus.
		if err := os.Unsetenv("AX_PENDING_VISIT"); err != nil {
			return err
		}
		return execReplaceFn(path, plan.Argv, nativeEnvironment(id, plan))
	}
	return execWithOpened(id, path, plan.Argv, nativeEnvironment(id, plan))
}
