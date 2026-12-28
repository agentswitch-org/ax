package service

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/backup"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

func backupFixture(t *testing.T) (config.Config, backup.SessionRecord) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	cfg := config.Default()
	cfg.Mux = "process"
	for _, h := range cfg.Harnesses {
		if h.Format == "claude" {
			h.Stores = []config.Store{{Glob: filepath.Join(home, ".claude", "projects", "*", "*.jsonl")}}
			cfg.Harnesses = []config.Harness{h}
			break
		}
	}
	rec := backup.SessionRecord{
		Origin:   backup.SessionOrigin{SessionID: "11111111-1111-4111-8111-111111111111", Harness: "claude", Format: "claude", Dir: home},
		Messages: []backup.Message{{Role: "user", Parts: []backup.Part{{Kind: "text", Text: "private restore fixture"}}}},
	}
	return cfg, rec
}

func restoreInput(t *testing.T, rows ...backup.SessionRecord) backup.RestoreOptions {
	t.Helper()
	var buf bytes.Buffer
	if _, err := backup.WriteArchive(&buf, backup.Manifest{}, rows); err != nil {
		t.Fatal(err)
	}
	return backup.RestoreOptions{ArchiveRef: "-", Stdin: &buf, All: true}
}

func TestBackupRestoreInvalidatesOnlyPublishedSessions(t *testing.T) {
	cfg, rec := backupFixture(t)
	bad := rec
	bad.Origin.SessionID = "22222222-2222-4222-8222-222222222222"
	bad.Origin.Harness = "unconfigured"
	scans := 0
	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		Mux:        mux.New("none"),
		IndexSessions: func(cfg config.Config) []session.Session {
			scans++
			return session.IndexSaved(cfg)
		},
	})
	check := func(wantScans, wantRows int) Snapshot {
		t.Helper()
		snap, err := svc.cachedSnapshot(t.Context())
		if err != nil || scans != wantScans || len(snap.Sessions) != wantRows || len(session.IndexSaved(cfg)) != wantRows {
			t.Fatalf("scans=%d rows=%+v err=%v; want %d scans and %d stored and visible Sessions", scans, snap.Sessions, err, wantScans, wantRows)
		}
		return snap
	}
	restore := func(opts backup.RestoreOptions) backup.RestoreResult {
		t.Helper()
		ops, err := svc.Backups()
		if err != nil {
			t.Fatal(err)
		}
		res, err := ops.Restore(t.Context(), opts)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	check(1, 0)
	opts := restoreInput(t, rec)
	opts.DryRun = true
	if res := restore(opts); res.Restored != 1 || !res.DryRun {
		t.Fatalf("dry run: %+v", res)
	}
	check(1, 0)
	if res := restore(restoreInput(t, bad)); res.Errors != 1 {
		t.Fatalf("failed import: %+v", res)
	}
	check(1, 0)
	if res := restore(restoreInput(t, rec)); res.Restored != 1 {
		t.Fatalf("restore: %+v", res)
	}
	check(2, 1)
	if res := restore(restoreInput(t, rec)); res.Skipped != 1 {
		t.Fatalf("skip: %+v", res)
	}
	check(2, 1)
	rec.Meta.Name = "replacement"
	opts = restoreInput(t, rec)
	opts.Conflict = backup.ConflictOverwrite
	if res := restore(opts); res.Overwritten != 1 {
		t.Fatalf("overwrite: %+v", res)
	}
	if got := check(3, 1).Sessions[0].Name; got != rec.Meta.Name {
		t.Fatalf("stale name %q after overwrite", got)
	}
	opts = restoreInput(t, rec, bad)
	opts.Conflict = backup.ConflictFork
	if res := restore(opts); res.Forked != 1 || res.Errors != 1 {
		t.Fatalf("partial fork: %+v", res)
	}
	check(4, 2)
}

// Cancel at the next context check after the first real publication, without
// relying on the relative timing of two file writes.
type cancelAfterPublication struct {
	context.Context
	cancel context.CancelFunc
	path   string
}

func (c cancelAfterPublication) Err() error {
	if _, err := os.Stat(c.path); err == nil {
		c.cancel()
	}
	return c.Context.Err()
}

func TestBackupCanceledAfterWriteRejectsStalePoll(t *testing.T) {
	cfg, rec := backupFixture(t)
	second := rec
	second.Origin.SessionID = "22222222-2222-4222-8222-222222222222"
	started, release := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		Mux:        mux.New("none"), PollInterval: time.Hour,
		IndexSessions: func(cfg config.Config) []session.Session {
			rows := session.IndexSaved(cfg)
			if !first.Swap(true) {
				close(started)
				<-release
			}
			return rows
		},
	})
	ops, err := svc.Backups()
	if err != nil {
		t.Fatal(err)
	}
	opts := restoreInput(t, rec, second)
	events, stop := svc.Subscribe(t.Context())
	defer stop()
	<-started
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	res, err := ops.Restore(cancelAfterPublication{ctx, cancel, axdir.StatePath("meta", rec.Origin.SessionID+".json")}, opts)
	close(release)
	if !errors.Is(err, context.Canceled) || res.Restored != 1 {
		t.Fatalf("partial publication: %+v, %v", res, err)
	}
	select {
	case ev := <-events:
		if ev.Snapshot == nil || len(ev.Snapshot.Sessions) != 1 || ev.Snapshot.Sessions[0].Key != rec.Origin.SessionID {
			t.Fatalf("pre-restore list reached subscriber: %+v", ev.Snapshot)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("restore did not wake the poller")
	}
}
