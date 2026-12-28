package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
)

// Re-index on both sides of the stop. A selected row can still have the
// same path when another store has since acquired a copy of the same ID.
func permissionRestartRow(cfg config.Config, h config.Harness, selected session.Session, runID string) (session.Session, error) {
	var current session.Session
	// A live owner hides other harnesses with the same ID until it exits.
	for _, row := range session.IndexSaved(cfg) {
		if row.Host != "" || row.ID != selected.ID {
			continue
		}
		if current.ID != "" {
			return session.Session{}, service.ErrAmbiguousID
		}
		current = row
	}
	if current.ID == "" || current.Harness != selected.Harness || current.File != selected.File ||
		current.Database != selected.Database || current.Dir != selected.Dir || current.Isolated != selected.Isolated {
		return session.Session{}, errManagedChanged
	}
	info, managed, err := service.LocalManaged(current)
	if err != nil || managed != (runID != "") || info.RunID != runID {
		return session.Session{}, errManagedChanged
	}
	if managed {
		if selected.ManagedRun == nil || selected.ManagedRun.PID != info.PID || info.Format != h.Format {
			return session.Session{}, errManagedChanged
		}
		current.Managed, current.ManagedRunID, current.ManagedRun = true, runID, &info
	}
	return current, service.CheckPermissionResume(h, current)
}

// Replace only the saved, idle owner. Clients are pinned to the old run;
// each chooses independently whether to attach to the new one.
func restartManagedPermissions(ctx context.Context, cfg config.Config, h config.Harness, s session.Session, info broker.Info, mode string) error {
	if cfg.Shell != "" {
		return errors.New("permission relaunch with a custom shell is unsupported")
	}
	release, err := live.ClaimPermissionRestartMode(s.ID, mode)
	if err != nil {
		return err
	}
	defer release()
	// The service lock does not cover attached terminals. Pin their input
	// before any launch or history checks, not after observing an idle row.
	var inputSeq uint64
	if h.Format != "omp" {
		st, err := broker.Readiness(ctx, s.ID, info.RunID)
		if err != nil {
			return fmt.Errorf("cannot verify permission restart readiness; nothing stopped: %w", err)
		}
		if st.Info.PID != info.PID || st.Info.Format != h.Format || st.Info.Switched {
			return errManagedChanged
		}
		if !st.PTYReady() || st.UnsubmittedDraft || st.FeedPhase != "" && st.FeedPhase != "idle" {
			return errors.New("Session is not ready, is busy or has an unsent draft; nothing stopped")
		}
		inputSeq = st.InputSeq
	}
	raw := live.ProcessArgv(info.PID)
	argv := live.ManagedPermissionArgv(h, raw)
	if len(argv) == 0 || !matchesExpectedHarnessArgv0(argv[0], h) {
		return errors.New("cannot verify the supervised harness launch options; nothing stopped")
	}
	var extra []string
	var ok bool
	if h.Format == "omp" {
		extra, ok = ompRestartArgs(h, s, argv)
	} else {
		extra, ok = preservedPermissionArgs(h, s, live.Entry{Cmd: nativeShellCommand(argv)})
	}
	if !ok {
		return errors.New("cannot preserve this process's launch options; use the harness's native permissions control")
	}
	plan, _, err := permissionPlanWithExtra(h, s, mode, extra)
	if err != nil {
		return err
	}
	if len(live.ManagedPermissionArgv(h, plan.Argv)) == 0 {
		return errors.New("missing or unverifiable permission resume command")
	}
	if h.Format == "omp" {
		inputSeq, err = prepareOMPRestart(ctx, s, info, plan)
		if err != nil {
			return err
		}
	}
	plan, err = harness.ManagedPlan(h, s.ID, plan)
	if err != nil {
		return err
	}
	s, err = permissionRestartRow(cfg, h, s, info.RunID)
	if err != nil {
		return err
	}
	rt := state.ComputeWithConfig(cfg, []session.Session{s}, nil, nil)[s.ID]
	if rt.State != state.Live || rt.Activity != state.Idle || rt.Waiting != "" || rt.PendingPermission || permissionTurnBusy(s, info.Started) {
		return errors.New("Session is working or waiting for input; nothing stopped")
	}
	if err := plan.CheckManagedExecutable(); err != nil {
		return err
	}
	if !slices.Equal(raw, live.ProcessArgv(info.PID)) || !slices.Equal(argv, live.ManagedPermissionArgv(h, raw)) {
		return errManagedChanged
	}
	live.ClearPermissionError(s.ID)
	if h.Format == "omp" {
		err = broker.StopOMPReady(ctx, info, inputSeq)
	} else {
		err = broker.StopForPermissions(ctx, info, inputSeq)
	}
	if err != nil {
		return err
	}
	killCleanup(info.ID)
	s, err = permissionRestartRow(cfg, h, s, "")
	if err == nil {
		err = localAttachPreflight(h, s, strings.Join(plan.Argv, " "))
	}
	if err != nil {
		return fmt.Errorf("Session stopped but not relaunched: %w", err)
	}
	// Once stopped, finish the replacement even if the caller disconnects.
	next, err := harness.StartDetached(context.WithoutCancel(ctx), h, s.ID, s.Dir, plan)
	if err != nil {
		return fmt.Errorf("Session stopped but permission relaunch failed: %w", err)
	}
	if next.ID != s.ID || next.RunID == "" || next.RunID == info.RunID {
		return errManagedChanged
	}
	if h.Format == "omp" {
		if err := service.WaitForDetachedRoute(context.WithoutCancel(ctx), next); err != nil {
			return err
		}
		argv := live.ProcessArgv(next.PID)
		if len(argv) < 3 || argv[1] != "--resume" || argv[2] != s.File {
			return errManagedChanged
		}
		policy, count := live.OMPApproval(argv[3:])
		if count != 1 || (policy == "yolo") != (mode == "on") {
			return errors.New("OMP did not confirm the requested approval mode; inspect the Session before retrying")
		}
	}
	return nil
}
