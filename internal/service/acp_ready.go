package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/state"
)

// ErrNotReady means a guarded ACP send or interrupt was refused before any
// byte reached the PTY because the harness PTY is not ready, has an existing
// draft, is busy in its live feed, or saw concurrent input.
var ErrNotReady = fmt.Errorf("session not ready: %w", broker.ErrNotReady)

// ACPReadiness combines live runtime turn signals, canonical project directory,
// forward history availability, and supervisor PTY readiness for one local
// managed run. Idle runtime activity alone does not prove PTY readiness.
type ACPReadiness struct {
	RunID            string
	Dir              string
	Runtime          state.Runtime
	File             os.FileInfo
	PTYReady         bool
	RawMode          bool
	ForegroundOK     bool
	BracketedPaste   bool
	HasOutput        bool
	UnsubmittedDraft bool
	LastInputAt      time.Time
	InputSeq         uint64
	FeedPhase        string
	NativePrompt     bool
	HistoryReady     bool
}

// ACPReadiness inspects live turn signals and supervisor PTY readiness for one
// local managed Session. When run is non-empty it must match the live owner.
func (s *Service) ACPReadiness(ctx context.Context, id, run string) (ACPReadiness, error) {
	row, info, rt, file, nativePrompt, err := s.localManagedRunState(ctx, id, run, false, true)
	if err != nil {
		return ACPReadiness{}, err
	}
	_, histErr := historySource(row)
	pty, err := broker.Readiness(ctx, id, info.RunID)
	if err != nil {
		if ctx.Err() != nil {
			return ACPReadiness{}, ctx.Err()
		}
		return ACPReadiness{}, ErrManagedChanged
	}
	if pty.Info.ID != id || pty.Info.RunID != info.RunID || pty.Info.Dir != info.Dir {
		return ACPReadiness{}, ErrManagedChanged
	}
	return ACPReadiness{
		RunID:            info.RunID,
		Dir:              verifiedProjectDir(info.Dir, row.Dir),
		Runtime:          rt,
		File:             file,
		PTYReady:         pty.PTYReady(),
		RawMode:          pty.RawMode,
		ForegroundOK:     pty.ForegroundOK,
		BracketedPaste:   pty.BracketedPaste,
		HasOutput:        pty.HasOutput,
		UnsubmittedDraft: pty.UnsubmittedDraft,
		LastInputAt:      pty.LastInputAt,
		InputSeq:         pty.InputSeq,
		FeedPhase:        pty.FeedPhase,
		NativePrompt:     nativePrompt,
		HistoryReady:     histErr == nil,
	}, ctx.Err()
}

func (s *Service) runACPReady(ctx context.Context, id, run string, requireText bool, text string, fn func(broker.Info) (uint64, error)) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	host, cleanID, err := inspectKey(id)
	if err != nil {
		return 0, err
	}
	if host != "" || run == "" || (requireText && text == "") {
		if requireText {
			return 0, fmt.Errorf("%w: expected a local managed run and prompt text", ErrInvalidInput)
		}
		return 0, fmt.Errorf("%w: expected a local managed run", ErrInvalidInput)
	}
	info, unlock, err := s.lockPinnedInput(cleanID, run)
	if err != nil {
		return 0, err
	}
	defer unlock()
	seq, err := fn(info)
	if err != nil {
		return 0, mapACPBrokerErr(ctx, err)
	}
	return seq, nil
}

// SendACPReady atomically verifies ownership, PTY readiness, no existing draft,
// idle live feed, and exact input sequence before delivering text and Enter.
func (s *Service) SendACPReady(ctx context.Context, id, run, text string, expectInputSeq uint64) (uint64, error) {
	return s.runACPReady(ctx, id, run, true, text, func(info broker.Info) (uint64, error) {
		return broker.SendReady(ctx, info.ID, info.RunID, text, expectInputSeq)
	})
}

// SendInteractiveReady performs the same guarded delivery as SendACPReady for
// explicit human submits from an interactive native client, allowing recovery
// when the live feed remained in "error" after a failed provider turn.
func (s *Service) SendInteractiveReady(ctx context.Context, id, run, text string, expectInputSeq uint64) (uint64, error) {
	return s.runACPReady(ctx, id, run, true, text, func(info broker.Info) (uint64, error) {
		return broker.SendReadyAllowError(ctx, info.ID, info.RunID, text, expectInputSeq)
	})
}

// InterruptACPReady atomically verifies ownership, PTY readiness, and exact
// input sequence before delivering Ctrl-C to a pinned local managed run.
func (s *Service) InterruptACPReady(ctx context.Context, id, run string, expectInputSeq uint64) (uint64, error) {
	return s.runACPReady(ctx, id, run, false, "", func(info broker.Info) (uint64, error) {
		return broker.InterruptReady(ctx, info.ID, info.RunID, expectInputSeq)
	})
}

func mapACPBrokerErr(ctx context.Context, err error) error {
	if errors.Is(err, broker.ErrNotReady) {
		return fmt.Errorf("%w: %v", ErrNotReady, err)
	}
	if errors.Is(err, broker.ErrInvalidInput) {
		return fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	if errors.Is(err, broker.ErrStaged) {
		return fmt.Errorf("%w: %w", mux.ErrTextStaged, err)
	}
	if IsDeliveryUnknown(err) || ctx.Err() != nil {
		return err
	}
	return fmt.Errorf("%w: %v", ErrRunChanged, err)
}

// VerifiedProjectDir returns the canonical directory when infoDir and rowDir
// exist and agree, or an empty string if missing or mismatched.
func VerifiedProjectDir(infoDir, rowDir string) string {
	return verifiedProjectDir(infoDir, rowDir)
}

func verifiedProjectDir(infoDir, rowDir string) string {
	switch {
	case infoDir != "" && rowDir != "":
		iDir, iSt, iOK := canonicalExistingDir(infoDir)
		rDir, rSt, rOK := canonicalExistingDir(rowDir)
		if !iOK || !rOK || iDir != rDir || !os.SameFile(iSt, rSt) {
			return ""
		}
		return iDir
	case infoDir != "":
		iDir, _, iOK := canonicalExistingDir(infoDir)
		if !iOK {
			return ""
		}
		return iDir
	case rowDir != "":
		rDir, _, rOK := canonicalExistingDir(rowDir)
		if !rOK {
			return ""
		}
		return rDir
	default:
		return ""
	}
}

func canonicalExistingDir(raw string) (string, os.FileInfo, bool) {
	if raw == "" || !filepath.IsAbs(raw) {
		return "", nil, false
	}
	resolved, err := filepath.EvalSymlinks(raw)
	if err != nil {
		return "", nil, false
	}
	abs, err := filepath.Abs(resolved)
	if err != nil {
		return "", nil, false
	}
	st, err := os.Stat(abs)
	if err != nil || !st.IsDir() {
		return "", nil, false
	}
	return abs, st, true
}
