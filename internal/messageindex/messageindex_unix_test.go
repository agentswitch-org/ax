//go:build unix

package messageindex

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestCachePermissionsAndSymlinkRejectionUnix(t *testing.T) {
	root := isolateEnv(t)
	ctx := t.Context()

	p := filepath.Join(root, "s1.jsonl")
	writeFixtureFile(t, p, `{"type":"user","timestamp":"2026-06-01T00:00:01Z","message":{"role":"user","content":"private text"}}`+"\n")
	sessions := []session.Session{{Details: session.Details{ID: "s1", Harness: "claude"}, Format: "claude", File: p}}
	cfg := config.Config{}

	got, _ := collectScan(t, ctx, cfg, sessions, Options{})
	if len(got) != 1 {
		t.Fatalf("got %+v", got)
	}

	_, axRoot, idxDir, err := cacheDirs()
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{axRoot, idxDir} {
		fi, err := os.Lstat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o700 {
			t.Fatalf("dir %s perm = %o, want 0700", dir, fi.Mode().Perm())
		}
	}
	dbPath, err := resolveCacheDBPath(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, fpath := range dbSidecarPaths(dbPath) {
		fi, err := os.Lstat(fpath)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("file %s perm = %o, want 0600", fpath, fi.Mode().Perm())
		}
	}

	// Symlink attacks must be rejected with an error and must not modify targets.
	t.Run("symlink_cache_base", func(t *testing.T) {
		sub := isolateEnv(t)
		victim := filepath.Join(sub, "victim_dir")
		if err := os.MkdirAll(victim, 0o700); err != nil {
			t.Fatal(err)
		}
		linkBase := filepath.Join(sub, "link_cache")
		if err := os.Symlink(victim, linkBase); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_CACHE_HOME", linkBase)
		if err := Scan(ctx, cfg, sessions, Options{}, func(Message) error { return nil }); err == nil {
			t.Fatal("expected symlink rejection at cache base")
		}
		if _, err := os.Stat(filepath.Join(victim, "ax")); !os.IsNotExist(err) {
			t.Fatalf("symlink target was modified: %v", err)
		}
	})

	t.Run("symlink_ax_dir", func(t *testing.T) {
		sub := isolateEnv(t)
		victim := filepath.Join(sub, "victim_ax")
		if err := os.MkdirAll(victim, 0o700); err != nil {
			t.Fatal(err)
		}
		base, axDir, _, err := cacheDirs()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(base, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(victim, axDir); err != nil {
			t.Fatal(err)
		}
		if err := Scan(ctx, cfg, sessions, Options{}, func(Message) error { return nil }); err == nil {
			t.Fatal("expected symlink rejection at ax cache dir")
		}
	})

	t.Run("symlink_db_file", func(t *testing.T) {
		sub := isolateEnv(t)
		victim := filepath.Join(sub, "victim_file")
		if err := os.WriteFile(victim, []byte("keep-untouched"), 0o600); err != nil {
			t.Fatal(err)
		}
		targetDB, err := resolveCacheDBPath(cfg, true)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(victim, targetDB); err != nil {
			t.Fatal(err)
		}
		if err := Scan(ctx, cfg, sessions, Options{}, func(Message) error { return nil }); err == nil {
			t.Fatal("expected symlink rejection at cache db file")
		}
		data, err := os.ReadFile(victim)
		if err != nil || string(data) != "keep-untouched" {
			t.Fatalf("symlink target altered: %q %v", data, err)
		}
	})

	t.Run("symlink_wal_sidecar", func(t *testing.T) {
		sub := isolateEnv(t)
		victim := filepath.Join(sub, "victim_wal")
		if err := os.WriteFile(victim, []byte("keep-wal"), 0o600); err != nil {
			t.Fatal(err)
		}
		targetDB, err := resolveCacheDBPath(cfg, true)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(victim, targetDB+"-wal"); err != nil {
			t.Fatal(err)
		}
		if err := Scan(ctx, cfg, sessions, Options{}, func(Message) error { return nil }); err == nil {
			t.Fatal("expected symlink rejection at cache wal sidecar")
		}
		data, err := os.ReadFile(victim)
		if err != nil || string(data) != "keep-wal" {
			t.Fatalf("wal symlink target altered: %q %v", data, err)
		}
	})
}

func TestUnreadableTranscriptDoesNotPoisonUnix(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses chmod 0000")
	}
	root := isolateEnv(t)
	ctx := t.Context()

	good := filepath.Join(root, "good.jsonl")
	locked := filepath.Join(root, "locked.jsonl")
	writeFixtureFile(t, good, `{"type":"user","timestamp":"2026-06-01T00:00:01Z","message":{"role":"user","content":"good"}}`+"\n")
	writeFixtureFile(t, locked, `{"type":"user","timestamp":"2026-06-01T00:00:01Z","message":{"role":"user","content":"STALE_LOCKED"}}`+"\n")

	sessions := []session.Session{
		{Details: session.Details{ID: "good", Harness: "claude"}, Format: "claude", File: good},
		{Details: session.Details{ID: "locked", Harness: "claude"}, Format: "claude", File: locked},
	}

	got1, _ := collectScan(t, ctx, config.Config{}, sessions, Options{})
	if len(got1) != 2 {
		t.Fatalf("pass 1: %+v", got1)
	}

	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o600) })

	// Unreadable file must not poison good session and must not serve stale cached rows.
	got2, _ := collectScan(t, ctx, config.Config{}, sessions, Options{})
	if len(got2) != 1 || got2[0].SessionID != "good" {
		t.Fatalf("pass 2: expected only good session, got %+v", got2)
	}
}
