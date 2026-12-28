//go:build darwin || linux

package broker

import (
	"context"
	"fmt"
	"time"

	"github.com/agentswitch-org/ax/internal/live"
	"golang.org/x/sys/unix"
)

// StopForUpgrade atomically verifies pinned identity, child PID, PTY
// readiness, absence of unsubmitted drafts, idle live feed, and exact input
// sequence under the supervisor control lock before sending SIGTERM.
// It never escalates to SIGKILL and uses a distinct request op so older
// supervisors refuse it instead of falling back to an unconditional stop.
func StopForUpgrade(ctx context.Context, info Info, expectInputSeq uint64) error {
	return guardedStop(ctx, "stop_upgrade", info, expectInputSeq)
}

// StopForPermissions requires a supervisor that can reject concurrent input.
// OMP has its own editor and lease preflight and stop operation.
func StopForPermissions(ctx context.Context, info Info, expectInputSeq uint64) error {
	if info.Format == "omp" {
		return errStale
	}
	return guardedStop(ctx, "stop_permissions", info, expectInputSeq)
}

func guardedStop(ctx context.Context, op string, info Info, expectInputSeq uint64) error {
	if info.ID == "" || !ValidRunID(info.RunID) || info.PID <= 1 {
		return errStale
	}
	return action(ctx, request{
		Op:             op,
		ID:             info.ID,
		RunID:          info.RunID,
		ExpectedPID:    info.PID,
		ExpectInputSeq: expectInputSeq,
	})
}

// StopLegacyOMPForUpgrade stops an older OMP supervisor exclusively via its
// fail-closed Op:"stop_omp_ready" handler (SIGTERM-only, never falling back to
// unguarded Op:"stop"). Replies are strictly verified; EOF/lost replies return
// ErrStopUnknown so callers never launch a replacement without confirmed exit.
func StopLegacyOMPForUpgrade(ctx context.Context, info Info, expectInputSeq uint64) error {
	if info.Format != "omp" || info.ID == "" || !ValidRunID(info.RunID) || info.PID <= 1 {
		return errStale
	}
	return action(ctx, request{
		Op:             "stop_omp_ready",
		ID:             info.ID,
		RunID:          info.RunID,
		ExpectedPID:    info.PID,
		ExpectInputSeq: expectInputSeq,
	})
}

// Called under control immediately after observing the pinned ID and run.
func (s *supervisor) stopGuarded(info Info, req request) (bool, error) {
	if info.PID <= 1 || info.PID != req.ExpectedPID {
		return false, errStale
	}
	if info.Switched {
		return false, fmt.Errorf("%w: Session switched conversations since launch; nothing stopped", ErrNotReady)
	}
	// A permission change may use the original saved launch ID before a
	// native report. Upgrade must independently prove the native identity.
	if req.Op == "stop_permissions" && (info.Format == "omp" || !info.NativeVerified && info.ID != info.LaunchID) {
		return false, errStale
	}
	if req.Op == "stop_upgrade" && s.spec.nativeIdentityFormat() != "" && !info.NativeVerified {
		return false, fmt.Errorf("%w: Session native identity is not verified; nothing stopped", ErrNotReady)
	}
	switch info.Format {
	case "omp":
		if info.LaunchID != info.ID || live.OMPOwners()[info.ID].PID != info.PID {
			return false, errStale
		}
	case "pi":
		launch, active := live.PiRoute(info.PID)
		if info.LaunchID != info.ID || active != info.ID || launch != info.LaunchID {
			return false, errStale
		}
	}
	st := s.readyStatus(info)
	if st.InputSeq != req.ExpectInputSeq || s.viewer.pendingSequence() {
		return false, fmt.Errorf("%w: concurrent input detected; nothing stopped", ErrNotReady)
	}
	if !st.PTYReady() {
		if !st.ForegroundOK {
			return false, fmt.Errorf("%w: another foreground process owns the Session PTY; nothing stopped", ErrNotReady)
		}
		return false, fmt.Errorf("%w: interactive harness PTY is not ready; nothing stopped", ErrNotReady)
	}
	if st.UnsubmittedDraft {
		return false, fmt.Errorf("%w: existing draft in PTY; nothing stopped", ErrNotReady)
	}
	if st.FeedPhase != "" && st.FeedPhase != "idle" {
		return false, fmt.Errorf("%w: harness reported %s; nothing stopped", ErrNotReady, st.FeedPhase)
	}
	err := s.stopGracefully()
	return err == nil, err
}

// The PTY child leads a private session and process group. Serialize the
// group signal with reaping: never signal a numeric PGID after PID reuse.
func (s *supervisor) stopGracefully() error {
	s.exitMu.Lock()
	if s.reaping {
		s.exitMu.Unlock()
		return errStale
	}
	err := unix.Kill(-s.info.PID, unix.SIGTERM)
	if err == nil {
		s.graceful = true
	}
	s.exitMu.Unlock()
	if err != nil {
		return fmt.Errorf("%w: signal harness group: %v", ErrStopNotExited, err)
	}
	select {
	case <-s.groupExited:
		s.release()
		return nil
	case <-time.After(3 * time.Second):
		return fmt.Errorf("%w: supervised harness group did not exit cleanly after SIGTERM; no replacement launched", ErrStopNotExited)
	}
}
