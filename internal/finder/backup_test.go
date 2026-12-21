package finder

import (
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/backup"
)

func TestBackupExplorerMatchersAndHelpers(t *testing.T) {
	now := time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC)
	entries := []backup.BackupEntry{
		{
			Object: backup.ObjectInfo{Name: "20261221T140000Z-cx001-aaa111.axbak", Size: 2048},
			Manifest: &backup.Manifest{
				BackupID:     "aaa111",
				Kind:         backup.KindFull,
				Hostname:     "cx-001",
				NodeID:       "node-cx001",
				CreatedAt:    now,
				SessionCount: 2,
			},
		},
		{
			Object: backup.ObjectInfo{Name: "20261220T090000Z-macbook-bbb222.axbak", Size: 1024},
			Manifest: &backup.Manifest{
				BackupID:     "bbb222",
				Kind:         backup.KindIncremental,
				Hostname:     "macbook",
				NodeID:       "node-mac",
				CreatedAt:    now.Add(-24 * time.Hour),
				SessionCount: 1,
			},
		},
	}

	got := matchBackupEntries(entries, "cx-001")
	if len(got) != 1 || got[0] != 0 {
		t.Fatalf("expected cx-001 match [0], got %v", got)
	}

	summaries := []backup.SessionSummary{
		{SessionID: "s1", Harness: "claude", Title: "Fix auth", Dir: "/src/auth", Labels: []string{"team=sec"}},
		{SessionID: "s2", Harness: "opencode", Title: "Migrate SQLite", Dir: "/src/db"},
	}
	sMatches := matchSessionSummaries(summaries, "opencode")
	if len(sMatches) != 1 || sMatches[0] != 1 {
		t.Fatalf("expected opencode summary match [1], got %v", sMatches)
	}

	merged := []backup.MergedSession{
		{BackupName: "a.axbak", Hostname: "cx-001", Summary: summaries[0]},
		{BackupName: "b.axbak", Hostname: "macbook", Summary: summaries[1]},
	}
	mMatches := matchMergedSessions(merged, "macbook")
	if len(mMatches) != 1 || mMatches[0] != 1 {
		t.Fatalf("expected macbook merged match [1], got %v", mMatches)
	}

	if nextConflictPolicy(backup.ConflictSkip) != backup.ConflictFork ||
		nextConflictPolicy(backup.ConflictFork) != backup.ConflictOverwrite ||
		nextConflictPolicy(backup.ConflictOverwrite) != backup.ConflictSkip {
		t.Fatal("unexpected conflict policy cycle")
	}
}
