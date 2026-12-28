package service

import (
	"cmp"
	"context"
	"os"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
)

func (s *Service) localManagedRunState(ctx context.Context, id, run string, requireRun, requireInputReady bool) (session.Session, broker.Info, state.Runtime, os.FileInfo, bool, error) {
	cfg, row, err := s.localEventSessionWithConfig(ctx, id)
	if err != nil {
		return session.Session{}, broker.Info{}, state.Runtime{}, nil, false, err
	}
	if !row.Managed || row.ObservedOnly || row.ManagedRun == nil || row.ManagedRun.RunID == "" ||
		(requireRun && run == "") || (run != "" && row.ManagedRun.RunID != run) {
		return session.Session{}, broker.Info{}, state.Runtime{}, nil, false, ErrManagedChanged
	}
	info, managed, err := managedOwner(id, row)
	if err != nil || !managed || info.RunID == "" || info.RunID != row.ManagedRun.RunID || (run != "" && info.RunID != run) {
		return session.Session{}, broker.Info{}, state.Runtime{}, nil, false, ErrManagedChanged
	}
	if requireInputReady {
		format := cmp.Or(info.Format, row.Format, info.Harness, row.Harness)
		if info.PID <= 1 || ((format == "pi" || format == "omp") && !managedRouteReady(info)) {
			return session.Session{}, broker.Info{}, state.Runtime{}, nil, false, ErrManagedChanged
		}
	}
	rt := state.ComputeWithConfig(cfg, []session.Session{row}, nil, nil)[id]
	if rt.State != state.Live || rt.ManagedRunID != info.RunID {
		return session.Session{}, broker.Info{}, state.Runtime{}, nil, false, ErrManagedChanged
	}
	nativePrompt := false
	if prompt, _ := openCodePrompt(ctx, info); prompt != nil {
		rt.Waiting = "input"
		nativePrompt = true
	}
	var file os.FileInfo
	if row.File != "" && row.Database == "" && row.Format != "grok" {
		file, err = os.Stat(row.File)
		if err != nil || !file.Mode().IsRegular() {
			return session.Session{}, broker.Info{}, state.Runtime{}, nil, false, ErrNotFound
		}
	}
	return row, info, rt, file, nativePrompt, nil
}

// ManagedRuntime reads current native turn signals for one pinned local run.
// The inventory cache used for display can span several prompt turns. Neither
// its activity nor the broker's process liveness establishes turn ownership.
// For file-backed journals it also returns an invalidation hint, not a cursor.
func (s *Service) ManagedRuntime(ctx context.Context, id, run string) (state.Runtime, os.FileInfo, error) {
	_, _, rt, file, _, err := s.localManagedRunState(ctx, id, run, true, false)
	if err != nil {
		return state.Runtime{}, nil, err
	}
	return rt, file, ctx.Err()
}
