package finder

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/backup"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestBackupExplorerRestoresAndReindexesOnReturn(t *testing.T) {
	for _, tc := range []struct {
		name string
		keys []ev
	}{
		{"full", []ev{{t: evRune, r: 'R'}, {t: evEsc}}},
		{"selected", []ev{{t: evEnter}, {t: evEnter}, {t: evEsc}, {t: evEsc}}},
		{"merged", []ev{{t: evRune, r: 'm'}, {t: evEnter}, {t: evEsc}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, store := t.TempDir(), t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("AX_CONFIG", filepath.Join(home, "config.toml"))
			p := multiHostMultiMuxPicker(t)
			p.mx = mux.New("none")
			setStore := func(path string) {
				t.Helper()
				data := fmt.Sprintf("mux = 'process'\nauto_stores = false\n[[backup]]\nname = 'bak'\nuri = %q\n", path)
				if err := os.WriteFile(config.Path(), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			setStore(store)
			cfg, err := config.Load()
			if err != nil {
				t.Fatal(err)
			}
			const id = "11111111-1111-4111-8111-111111111111"
			var buf bytes.Buffer
			_, err = backup.WriteArchive(&buf, backup.Manifest{}, []backup.SessionRecord{{
				Origin:   backup.SessionOrigin{SessionID: id, Harness: "claude", Format: "claude", Dir: home},
				Messages: []backup.Message{{Role: "user", Parts: []backup.Part{{Kind: "text", Text: "picker restore fixture"}}}},
			}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(store, "one.axbak"), buf.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
			p.reindexReady = make(chan HostUpdate, 1)
			p.reindexReady <- HostUpdate{Config: cfg, Sessions: p.Sessions}
			p.reindexInFlight = true
			p.lastReindex = time.Now()
			scans := 0
			p.Reindex = func() HostUpdate {
				scans++
				return HostUpdate{Config: cfg, Sessions: session.IndexSaved(cfg)}
			}
			open := ev{t: evRune, r: 'W'}
			frame := runPopupEvs(t, p, open, ev{t: evRune, r: 'v'}, ev{t: evEsc})
			if !strings.Contains(frame, "verify ok: 1/1") || scans != 0 {
				t.Fatalf("verify: scans=%d frame=%s", scans, frame)
			}
			runPopupEvs(t, p, open, tc.keys...)
			if scans != 1 || len(p.Sessions) != 1 || p.Sessions[0].ID != id || len(p.reindexReady) != 0 || p.reindexInFlight {
				t.Fatalf("stale picker after restore: scans=%d rows=%+v", scans, p.Sessions)
			}
			runPopupEvs(t, p, open, tc.keys...)
			if scans != 1 {
				t.Fatal("skipped conflict triggered another scan")
			}

			// A name remapped while the list is open is no longer the selected archive.
			setStore(t.TempDir())
			explorer := backupExplorer{picker: p}
			if got := explorer.restoreFullArchive(t.Context(), "bak", "one.axbak"); !strings.Contains(got, "location changed") {
				t.Fatalf("stale selection: %q", got)
			}
		})
	}
}

func TestBackupExplorerMatchersAndHelpers(t *testing.T) {
	now := time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC)
	entries := []backup.BackupEntry{
		{
			Object: backup.ObjectInfo{Name: "20261221T140000Z-srv01-aaa111.axbak", Size: 2048},
			Manifest: &backup.Manifest{
				BackupID:     "aaa111",
				Kind:         backup.KindFull,
				Hostname:     "srv-01",
				NodeID:       "node-srv01",
				CreatedAt:    now,
				SessionCount: 2,
			},
		},
		{
			Object: backup.ObjectInfo{Name: "20261220T090000Z-laptop1-bbb222.axbak", Size: 1024},
			Manifest: &backup.Manifest{
				BackupID:     "bbb222",
				Kind:         backup.KindIncremental,
				Hostname:     "laptop1",
				NodeID:       "node-lap",
				CreatedAt:    now.Add(-24 * time.Hour),
				SessionCount: 1,
			},
		},
	}

	got := matchBackupEntries(entries, "srv-01")
	if len(got) != 1 || got[0] != 0 {
		t.Fatalf("expected srv-01 match [0], got %v", got)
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
		{BackupName: "a.axbak", Hostname: "srv-01", Summary: summaries[0]},
		{BackupName: "b.axbak", Hostname: "laptop1", Summary: summaries[1]},
	}
	mMatches := matchMergedSessions(merged, "laptop1")
	if len(mMatches) != 1 || mMatches[0] != 1 {
		t.Fatalf("expected laptop1 merged match [1], got %v", mMatches)
	}

	if nextConflictPolicy(backup.ConflictSkip) != backup.ConflictFork ||
		nextConflictPolicy(backup.ConflictFork) != backup.ConflictOverwrite ||
		nextConflictPolicy(backup.ConflictOverwrite) != backup.ConflictSkip {
		t.Fatal("unexpected conflict policy cycle")
	}
}
