package service

import (
	"context"
	"io"

	"github.com/agentswitch-org/ax/internal/backup"
	"github.com/agentswitch-org/ax/internal/config"
)

// Backups binds one operation to the host configuration used to authorize it.
// Archive browsing uses the same Config directly. A standalone CLI has no
// Session view to invalidate.
type Backups struct {
	Config    config.Config
	OnRestore func()
}

func (s *Service) Backups() (Backups, error) {
	cfg, err := s.LocalConfig()
	if err != nil {
		return Backups{}, err
	}
	return Backups{Config: cfg, OnRestore: s.invalidateRestoredSessions}, nil
}

func (b *Backups) Create(ctx context.Context, opts backup.CreateOptions) (backup.CreateResult, error) {
	if err := ctx.Err(); err != nil {
		return backup.CreateResult{}, err
	}
	return backup.Create(ctx, b.Config, opts)
}

func (b *Backups) Verify(ctx context.Context, archive, from string, stdin io.Reader) (backup.VerifyResult, backup.ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return backup.VerifyResult{}, backup.ObjectInfo{}, err
	}
	return backup.Verify(ctx, b.Config, archive, from, stdin)
}

func (b *Backups) Restore(ctx context.Context, opts backup.RestoreOptions) (backup.RestoreResult, error) {
	if err := ctx.Err(); err != nil {
		return backup.RestoreResult{}, err
	}
	res, err := backup.Restore(ctx, b.Config, opts)
	// A later record can fail or the request can be canceled after a write.
	if res.Written && b.OnRestore != nil {
		b.OnRestore()
	}
	return res, err
}

func (s *Service) invalidateSnapshots(clearTurnIndex bool) {
	// Don't let a scan begun before publication refill either snapshot cache.
	s.snapshotRevision.Add(1)
	s.targetCacheMu.Lock()
	s.snapCache = nil
	s.targetCacheMu.Unlock()
	if clearTurnIndex {
		s.turnIndexMu.Lock()
		s.turnIndex = nil
		s.turnIndexMu.Unlock()
	}
	s.hubMu.Lock()
	s.last = nil
	s.hubMu.Unlock()
	s.NotifyRefresh()
}

func (s *Service) invalidateRestoredSessions() {
	s.invalidateSnapshots(true)
}
