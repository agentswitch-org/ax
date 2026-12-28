package app

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/google/uuid"
)

//go:embed omp/route.ts
var ompRouteSource []byte

var ompRouteExtension = withRouteHelpers(ompRouteSource)

// ExecOMPLaunch also handles commands saved by older mux layouts. Apply
// the same terminal and supervision checks as a fresh `ax omp` launch.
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
	return execInteractive(h, id, plan)
}

func prepareOMPRoute(plan *nativeCommand) error {
	dir, err := filepath.Abs(axdir.State("omp-tui"))
	if err != nil {
		return err
	}
	path := filepath.Join(dir, "route.ts")
	if err := installOMPRoute(path, false); err != nil {
		return err
	}
	if !slices.Contains(plan.Argv[3:], path) {
		plan.Argv = slices.Insert(plan.Argv, 3, "--extension", path)
	}
	plan.Env = append(plan.Env, "AX_OMP_ROUTE_DIR="+dir)
	return nil
}

// RefreshOMPRoute updates existing installations before Tern next reopens
// them. Never provision a route just because someone ran an AX command.
func RefreshOMPRoute() error {
	if runtime.GOOS == "windows" {
		return nil
	}
	path, err := filepath.Abs(axdir.StatePath("omp-tui", "route.ts"))
	if err != nil {
		return err
	}
	return installOMPRoute(path, true)
}

// The CLI, connector and extension may enter through different symlinks.
func ompHelperPath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(exe)
}

// Don't bake a test binary, update staging file or unrelated checkout into a
// persistent extension. Never search the reopened project's PATH for AX.
func installedAX() string {
	exe, err := ompHelperPath()
	if err != nil || filepath.Base(exe) != "ax" {
		return ""
	}
	self, err := os.Stat(exe)
	if err != nil {
		return ""
	}
	path, _ := exec.LookPath("ax")
	dir := os.Getenv("AX_INSTALL_DIR")
	if dir == "" {
		if home, err := os.UserHomeDir(); err == nil {
			dir = filepath.Join(home, ".local", "bin")
		}
	}
	for _, candidate := range []string{path, filepath.Join(dir, "ax")} {
		if filepath.IsAbs(candidate) {
			if info, err := os.Stat(candidate); err == nil && os.SameFile(self, info) {
				return exe
			}
		}
	}
	return ""
}

func installOMPRoute(path string, refresh bool) error {
	info, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if info == nil && refresh {
		return nil
	}
	if info != nil && !info.Mode().IsRegular() {
		return fmt.Errorf("not a regular omp extension: %s", path)
	}
	dir, err := os.Lstat(filepath.Dir(path))
	if err != nil || !dir.IsDir() {
		return fmt.Errorf("not an omp extension directory: %s", filepath.Dir(path))
	}
	exe := installedAX()
	if exe == "" && refresh {
		return nil
	}
	if info != nil && runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		// Replace, don't chmod a potentially linked or writable copy.
		return replaceOMPRoute(path, ompInstallSuffix(path, exe))
	}
	return writeOMPRoute(path, exe)
}

const ompInstallPrefix = "\naxInstall = "

func ompInstallSuffix(path, exe string) []byte {
	if exe == "" {
		return nil
	}
	install, _ := json.Marshal([2]string{exe, path})
	return slices.Concat([]byte(ompInstallPrefix), install, []byte("\n"))
}

func writeOMPRoute(path, exe string) error {
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	rest, current := bytes.CutPrefix(data, ompRouteExtension)
	// Preserve an installed helper on a one-off development launch, but
	// never accept arbitrary code appended to the embedded extension.
	if exe == "" && current {
		var install [2]string
		if tail, ok := bytes.CutPrefix(rest, []byte(ompInstallPrefix)); ok && json.Unmarshal(tail, &install) == nil {
			exe = install[0]
		}
	}
	suffix := ompInstallSuffix(path, exe)
	if current && bytes.Equal(rest, suffix) {
		return nil
	}
	return replaceOMPRoute(path, suffix)
}

func replaceOMPRoute(path string, suffix []byte) error {
	return axdir.WriteFileAtomic(path, slices.Concat(ompRouteExtension, suffix), 0600)
}

// ReopenOMP is invoked directly by the UI extension. No PID or Session ID
// is accepted from the caller. The nonce pairs this birth record with the
// extension's heartbeats; it is never exposed as a conversation.
func ReopenOMP() (string, error) {
	pid := os.Getppid()
	path, err := filepath.Abs(axdir.StatePath("omp-tui", "route.ts"))
	argv := live.ProcessArgv(pid)
	if err != nil || pid <= 1 || !ompReopenArgs(argv, path) {
		return "", errors.New("not an AgentSwitch omp reopen")
	}
	// A process name (or argv[0]) alone is not executable identity. Tern's
	// bundled omp may be a symlink to a version-numbered native binary.
	bin, err := exec.LookPath(argv[0])
	if err != nil {
		return "", err
	}
	want, err := os.Stat(bin)
	if err != nil {
		return "", err
	}
	actual, err := os.Stat(live.ProcessExePath(pid))
	if err != nil || !os.SameFile(actual, want) {
		return "", errors.New("cannot verify parent omp executable")
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return "", errors.New("invalid omp extension file")
	}
	exe, err := ompHelperPath()
	if err != nil {
		return "", err
	}
	source, err := os.ReadFile(path)
	rest, current := bytes.CutPrefix(source, ompRouteExtension)
	if err != nil || !current || !bytes.Equal(rest, ompInstallSuffix(path, exe)) ||
		!mux.TernCallerForeground(pid) || os.Getppid() != pid {
		return "", errors.New("cannot verify reopened Tern omp")
	}
	nonce := uuid.NewString()
	if err := live.StartOMP(nonce, pid); err != nil {
		return "", err
	}
	return nonce, nil
}

func ompReopenArgs(argv []string, path string) bool {
	return len(argv) >= 5 && filepath.Base(argv[0]) == "omp" &&
		(argv[1] == "--restore" || argv[1] == "--resume") && filepath.IsAbs(argv[2]) &&
		argv[3] == "--extension" && argv[4] == path && harness.OMPInteractive(argv[5:]) &&
		!slices.Contains(argv[5:], path)
}
