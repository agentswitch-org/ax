package live

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
)

// OMPHasSelector reports whether the command starts with a conversation
// selector. This changes how OMP interprets the next positional word.
func OMPHasSelector(args []string) bool {
	return len(args) >= 2 && (args[0] == "--session-id" || args[0] == "--resume" || args[0] == "--restore")
}

// OMPUtility identifies subcommands OMP still dispatches after a selector.
func OMPUtility(word string) bool {
	switch word {
	case "session", "install", "update", "config", "stats", "models", "plugin", "auth", "login", "setup", "acp":
		return true
	}
	return false
}

// CheckOMPLease runs the read-only lease query in the selected store.
// Neither a held lease nor the query process identifies an input owner.
func CheckOMPLease(id, bin, dir string, env []string) error {
	return checkOMPLease(id, bin, dir, env, false)
}

// CheckHeldOMPLease checks the selected store before releasing an independently
// verified owner. A held lease alone is never sufficient to authorize a stop.
func CheckHeldOMPLease(id, bin, dir string, env []string) error {
	return checkOMPLease(id, bin, dir, env, true)
}

func checkOMPLease(id, bin, dir string, env []string, requireHeld bool) error {
	failure := func(reason string) error {
		return fmt.Errorf("cannot verify omp Session %s ownership with `omp session lease` (%q): %s", id, bin, reason)
	}
	if !filepath.IsAbs(bin) {
		return failure("missing absolute executable path")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "session", "lease", "--json", "--", id)
	cmd.Dir, cmd.Env = dir, env
	cmd.WaitDelay = 250 * time.Millisecond
	data, err := cmd.Output()
	if ctx.Err() != nil {
		return failure("timed out after 3s")
	}
	if err != nil {
		if os.IsNotExist(err) {
			return failure(fmt.Sprintf("missing executable, interpreter or working directory %q", dir))
		}
		return failure(err.Error())
	}
	var leases struct{ Held, Unknown []string }
	if json.Unmarshal(data, &leases) != nil || leases.Held == nil || leases.Unknown == nil {
		return failure("malformed lease response")
	}
	if requireHeld {
		if len(leases.Held) != 1 || leases.Held[0] != id || len(leases.Unknown) != 0 {
			return failure("expected the running Session's lease in the saved store; nothing stopped")
		}
		return nil
	}
	if len(leases.Held) != 0 {
		return fmt.Errorf("omp already holds Session %s; refusing to open a duplicate; save and quit OMP in the original terminal before retrying", id)
	}
	if len(leases.Unknown) != 0 {
		return failure("unknown lease status")
	}
	return nil
}

// Keep the birth record under the PID, not the launch UUID: after /new,
// resuming the original Session in another Target must not evict this owner.
func StartOMP(id string, pid int) error {
	return startRoute("omp", id, pid)
}

// OMPRouteRegistered is a veto, never a Session ID. During /new the
// extension clears its report before closing the previous journal. A
// missing or expired heartbeat must not resurrect that conversation.
func OMPRouteRegistered(pid int) bool {
	data, err := os.ReadFile(axdir.StatePath("omp-tui", strconv.Itoa(pid)+".owner"))
	if err != nil {
		return !os.IsNotExist(err)
	}
	_, token, ok := strings.Cut(string(data), "\t")
	return !ok || Running(Entry{PID: pid, StartToken: token})
}

// OMPOwners excludes ambiguous reports, including clients on other sockets.
func OMPOwners() map[string]Entry {
	files, _ := os.ReadDir(axdir.StatePath("omp-tui"))
	var owners map[string]Entry
	for _, file := range files {
		pid, err := strconv.Atoi(file.Name())
		if err != nil {
			continue
		}
		r, _ := readRoute("omp", pid)
		id, owner := r.active, r.owner
		if !r.fresh || id == "" {
			continue
		}
		if owners == nil {
			owners = make(map[string]Entry)
		}
		if _, duplicate := owners[id]; duplicate {
			owner = Entry{}
		}
		owners[id] = owner
	}
	return owners
}
