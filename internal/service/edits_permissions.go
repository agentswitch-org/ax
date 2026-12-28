package service

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/agentswitch-org/ax/internal/view"
)

// PermissionTarget pins a supervisor generation or an ordinary process and
// Target across the handoff from the picker to the terminal runtime.
type PermissionTarget struct {
	PID      int
	Start    string
	Location mux.Location
}

type CodexPermissionControl func(config.Harness, session.Session, string) (bool, error)

func permissionHarness(cfg config.Config, row session.Session, mode string) (config.Harness, error) {
	if row.ObservedOnly {
		return config.Harness{}, ErrObservedOnly
	}
	if err := agentRow(row); err != nil {
		return config.Harness{}, err
	}
	if row.Host != "" || row.Subagent {
		return config.Harness{}, errors.New("Change permissions on the host running the top-level Session")
	}
	if mode != "on" && mode != "off" {
		return config.Harness{}, fmt.Errorf("%w: expected YOLO on or off", ErrInvalidInput)
	}
	h, ok := lookupHarness(cfg.Harnesses, row.Harness)
	if !ok {
		return h, errors.New("Unknown harness")
	}
	if h.AlwaysYOLO && h.GuardedPermissions == "" {
		return h, fmt.Errorf("%s: ☠︎ no built-in approval gate; there is nothing to toggle", h.Name)
	}
	if (h.SkipPermissions == "" || len(h.ResumeArgv) == 0) && !(strings.HasPrefix(h.Format, "adapter:") && harness.ExternalHasCapability(cfg, h, adapter.CapPermissionMode)) {
		return h, fmt.Errorf("%s has no configured YOLO on/off modes", h.Name)
	}
	if row.LivePane != "" {
		if h.Format == "opencode" {
			return h, fmt.Errorf("%s: this client hasn’t reported its conversation ID (run `ax hook install opencode` or launch via `ax opencode`)", h.Name)
		}
		return h, fmt.Errorf("%s: this client hasn’t reported its conversation ID; no permissions changed", h.Name)
	}
	if row.AmbiguousHistory {
		return h, ErrAmbiguousID
	}
	if h.Format == "omp" {
		if row.OMPMoved || row.File == "" {
			return h, errors.New("OMP needs one saved, unmoved Session; save it before changing permissions")
		}
		if h.GuardedPermissions == "" {
			return h, errors.New("OMP requires an explicit guarded_permissions mode")
		}
	}
	if live.PermissionRestartPending(row.ID) {
		return h, errors.New("Permission restart already in progress")
	}
	if live.SupervisorUpgradePending(row.ID) {
		return h, errors.New("Supervisor upgrade already in progress")
	}
	return h, nil
}

// CheckPermissionResume checks the prerequisites independent of the live
// owner. Native in-place controls do not need a resumable launch.
func CheckPermissionResume(h config.Harness, row session.Session) error {
	if err := checkResumeSource(h, row); err != nil {
		return err
	}
	if row.Subagent || row.Format != h.Format || !config.DirExists(row.Dir) {
		return errors.New("permission changes require a supported saved Session and an available directory")
	}
	var path string
	switch h.Format {
	case "claude", "codex", "grok", "omp":
		path = row.File
	case "opencode", "antigravity":
		path = row.Database
	}
	if _, ok := h.TranscriptStore(path); !ok {
		return errors.New("permission changes require a saved Session in a supported store")
	}
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return errors.New("saved Session source unavailable")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return f.Close()
}

func permissionPane(h config.Harness, row session.Session, pane mux.Pane) (PermissionTarget, live.Entry, error) {
	if h.Format == "omp" {
		return PermissionTarget{}, live.Entry{}, errors.New("cannot check unsaved input in unmanaged OMP; save and quit it before changing permissions")
	}
	owner := live.PermissionOwner(h, row.ID, pane.PID)
	if !live.Running(owner) || owner.PID != pane.PID || !pane.Location.IsTarget() || pane.Managed {
		return PermissionTarget{}, live.Entry{}, errors.New("Cannot verify this Session’s running process and Location; nothing restarted")
	}
	return PermissionTarget{PID: owner.PID, Start: owner.StartToken, Location: pane.Location}, owner, nil
}

// SelectPermissions tries a native in-place update before asking the local
// terminal runtime to stage a restart. A staged restart is not an acknowledgement.
func SelectPermissions(cfg config.Config, row session.Session, mode string, running bool, pane mux.Pane, codex CodexPermissionControl) (PermissionTarget, bool, error) {
	h, err := permissionHarness(cfg, row, mode)
	if err != nil {
		return PermissionTarget{}, false, err
	}
	if row.Managed || row.ManagedRun != nil || row.ManagedRunID != "" {
		run := row.ManagedRun
		if !row.Managed || run == nil || run.ID != row.ID || run.PID <= 0 || run.RunID == "" || row.ManagedRunID != "" && row.ManagedRunID != run.RunID {
			return PermissionTarget{}, false, errors.New("Cannot verify this Session’s supervisor; nothing changed")
		}
		return PermissionTarget{PID: run.PID, Start: run.RunID}, false, nil
	}
	if h.Format == "codex" && codex != nil {
		if _, managed, err := managedOwner(row.ID, row); err != nil || managed {
			return PermissionTarget{}, false, ErrManagedChanged
		}
		applied, err := codex(h, row, mode)
		if err != nil {
			return PermissionTarget{}, false, fmt.Errorf("Codex control: %w", err)
		}
		if applied {
			live.ClearPermissionError(row.ID)
			return PermissionTarget{}, true, nil
		}
	}
	if !running {
		return PermissionTarget{}, false, nil
	}
	target, _, err := permissionPane(h, row, pane)
	return target, false, err
}

// PermissionChange is either a native acknowledgement or the exact owner
// revalidated for a relaunch. The terminal runtime supplies the native argv.
type PermissionChange struct {
	PermissionTarget
	Harness config.Harness
	Applied bool
	Managed *broker.Info
	Owner   live.Entry
	Pane    mux.Pane
	InPlace bool
}

// ChangePermissions shares native controls and restart authority between
// server and picker. Only the server may discover the initial target here;
// a picker selection must still match, including a selection made while idle.
func ChangePermissions(cfg config.Config, m mux.Multiplexer, rows []session.Session, row session.Session, mode string, expected *PermissionTarget, codex CodexPermissionControl) (PermissionChange, error) {
	h, err := permissionHarness(cfg, row, mode)
	if err != nil {
		return PermissionChange{}, err
	}
	change := PermissionChange{Harness: h}
	info, managed, err := selectedOwner(row)
	if err != nil {
		return change, err
	}
	if managed {
		if row.ManagedRun == nil || row.ManagedRun.PID != info.PID || info.Harness != h.Name || info.Format != h.Format ||
			expected != nil && (expected.PID != info.PID || expected.Start != info.RunID) {
			return change, ErrManagedChanged
		}
		change.Managed = &info
	}
	if h.Format == "codex" && (managed || expected == nil) && codex != nil {
		change.Applied, err = codex(h, row, mode)
	} else if strings.HasPrefix(h.Format, "adapter:") {
		change.Applied, err = harness.SetExternalPermissionMode(cfg, h, row, mode)
	}
	if err != nil {
		return change, err
	}
	if change.Applied {
		live.ClearPermissionError(row.ID)
		return change, nil
	}
	if cfg.Shell != "" {
		return change, errors.New("permission relaunch with a custom shell is unsupported")
	}
	if managed {
		return change, CheckPermissionResume(h, row)
	}
	if expected == nil {
		rows = session.Index(cfg)
	} else {
		change.PermissionTarget = *expected
	}
	_, loc, inv, err := adopt.Discover(m, rows, cfg.HarnessNames())
	if err != nil {
		return change, err
	}
	if inv != nil {
		change.Pane = inv.LiveSessions[row.ID]
	}
	if expected != nil && expected.PID != 0 || expected == nil && change.Pane.ID != "" {
		target, owner, err := permissionPane(h, row, change.Pane)
		if err != nil {
			return change, err
		}
		if expected != nil {
			if target.PID != expected.PID || target.Start != expected.Start {
				return change, errors.New("Session owner changed; nothing stopped")
			}
			if !expected.Location.IsTarget() || target.Location.Key() != expected.Location.Key() || target.Location.Instance != expected.Location.Instance {
				return change, errors.New("Session Location changed; nothing stopped")
			}
		}
		change.PermissionTarget, change.Owner = target, owner
		_, tmux := inv.TmuxSocket(target.Location)
		change.InPlace = tmux && mux.IsTmuxPaneID(change.Pane.ID)
	} else if loc[row.ID] != "" || change.Pane.ID != "" || live.LaunchPendingOrRunning(row.ID) {
		return change, errors.New("Session is already live; reopen the permissions menu")
	}
	return change, nil
}

// Stage places the permission helper without moving an existing owner or
// silently substituting a different Target for a remembered one.
func (change PermissionChange) Stage(cfg config.Config, m mux.Multiplexer, row session.Session, cmd string) error {
	if row.ObservedOnly {
		return ErrObservedOnly
	}
	dst := change.Location
	if change.PID != 0 {
		detached := shell.InheritEnv([]shell.Op{shell.SetLiteral("AX_PERMISSIONS_DETACHED", "1")}, cmd)
		if w, ok := m.(interface {
			StagePane(mux.Location, string) error
		}); ok {
			return w.StagePane(dst, detached)
		}
		if w, ok := m.(mux.WindowActions); ok {
			return w.NewPane(dst, detached)
		}
		return errors.New("this Client cannot stage a relaunch at the existing Location")
	}
	if dst.IsTarget() {
		r, ok := m.(mux.WindowRestorer)
		if !ok {
			return errors.New("cannot restore the selected Location")
		}
		return r.RestoreWindow(dst, mux.AgentPlacement{Dir: row.Dir, Title: dst.Window, Agent: row.ID, Command: cmd, Harness: row.Harness}, true)
	}
	group := MuxGroup(cfg.MuxGroup, row.Labels, "")
	return m.Open(row.Dir, view.WindowTitle(row, mux.EffectiveMuxName(cfg)), cmd, row.ID, group, true)
}
