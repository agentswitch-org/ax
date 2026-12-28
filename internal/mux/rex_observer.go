package mux

import (
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/google/uuid"
)

// VisitRexObserver opens only this binary's read endpoint, never a harness
// command. The source proof is opaque to Rex and grants no input route.
func VisitRexObserver(m Multiplexer, selected *Inventory, id, native, source string, verify func() error) error {
	if DetectedName() != "rex" || uuid.Validate(id) != nil || native == "" || source == "" {
		return errRexDestination
	}
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	argv := []string{bin, "read", "--observe-tern", id, native, source}
	return rexPlaceLock(func() error {
		r, inv, err := rexViewerSource(m)
		if err != nil {
			return err
		}
		if !inv.Complete || selected.memberScopes["rex"] != inv.Scope || !sameRexViewerOrigin(selected, inv) {
			return errRexDestination
		}
		// A window name is not evidence. Only the foreground AX binary
		// running the exact observer in this Rex session can be reused.
		var viewer Pane
		for _, p := range inv.Panes {
			if p.Dead || p.Location.ParentKey() != inv.Origin.ParentKey() || p.Cmd != filepath.Base(bin) {
				continue
			}
			args := processArgvFn(p.PID)
			if len(args) == 0 {
				return errors.New("cannot verify the Rex foreground; refresh Sessions")
			}
			if !slices.Equal(args, argv) {
				continue
			}
			if viewer.ID != "" || p.Managed || p.Agent != "" || p.SessionID != "" || p.PID != p.rootPID {
				return errors.New("cannot identify a unique Rex observer; inspect the window before retrying")
			}
			viewer = p
		}
		if err := verify(); err != nil {
			return err
		}
		if viewer.ID == "" {
			// A long-lived server can have a different config and state root.
			env := make(map[string]any)
			for _, key := range []string{"HOME", "AX_CONFIG", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "TERN_EXE", "TERN_CONFIG_DIR", "TERN_PANE_SOCKET", "TERN_DAEMON_SOCKET"} {
				env[key] = os.Getenv(key)
			}
			viewer, err = r.launchViewer(inv, "Read-only OMP · "+id[:8], "", argv, env)
			if err != nil {
				return err
			}
			if err := verify(); err != nil {
				return err
			}
		}
		if processExePathFn(viewer.PID) != bin || !slices.Equal(processArgvFn(viewer.PID), argv) {
			return errors.New("Rex observer changed; refresh Sessions")
		}
		return r.focusViewer(viewer)
	})
}
