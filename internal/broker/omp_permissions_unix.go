//go:build darwin || linux

package broker

import (
	"context"
	"errors"

	"github.com/agentswitch-org/ax/internal/live"
)

// StopOMPReady is deliberately a distinct operation. Older supervisors must
// refuse it, not silently fall back to an unconditional stop.
func StopOMPReady(ctx context.Context, info Info, seq uint64) error {
	return action(ctx, request{Op: "stop_omp_ready", ID: info.ID, RunID: info.RunID, ExpectInputSeq: seq})
}

// Under control, immediately after observing the pinned ID and generation.
func (s *supervisor) stopOMPReady(info Info, seq uint64) error {
	if info.Format != "omp" || info.LaunchID != info.ID || live.OMPOwners()[info.ID].PID != info.PID {
		return errStale
	}
	st := s.readyStatus(info)
	if st.InputSeq != seq || !st.PTYReady() || st.UnsubmittedDraft || st.FeedPhase != "" && st.FeedPhase != "idle" {
		return errors.New("OMP is busy, has a draft or received input; nothing stopped")
	}
	return s.stopGracefully()
}
