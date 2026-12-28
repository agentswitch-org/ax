package queryfile

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
)

func useTempConfigDir(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	t.Setenv("AX_CONFIG", filepath.Join(base, "config.toml"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "unused-xdg"))
	return filepath.Join(base, "queries")
}

func TestDirFollowsAXConfigAndXDGConfigHome(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("AX_CONFIG", "")
	t.Setenv("XDG_CONFIG_HOME", xdg)
	want := filepath.Join(xdg, "ax", "queries")
	if got := Dir(); got != want {
		t.Fatalf("Dir() with XDG_CONFIG_HOME = %q, want %q", got, want)
	}

	custom := filepath.Join(t.TempDir(), "custom", "myconfig.toml")
	t.Setenv("AX_CONFIG", custom)
	want = filepath.Join(filepath.Dir(custom), "queries")
	if got := Dir(); got != want {
		t.Fatalf("Dir() with AX_CONFIG = %q, want %q", got, want)
	}
}

func TestValidateNameRejectsUnsafeAndExtensions(t *testing.T) {
	for _, ok := range []string{"stale", "active_24h", "Team-Review-1", "a", strings.Repeat("a", MaxNameLen)} {
		if err := ValidateName(ok); err != nil {
			t.Errorf("ValidateName(%q) unexpected error: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"",
		" ",
		" stale",
		"stale ",
		".",
		"..",
		".hidden",
		"-leading-dash",
		"_leading-underscore",
		"foo.axql",
		"foo.AXQL",
		"foo.xql",
		"foo.txt",
		"a/b",
		`a\b`,
		"../escape",
		"foo bar",
		"foo\x00bar",
		"foo\nbar",
		"CON",
		"nul",
		"com1",
		"LPT9",
		strings.Repeat("a", MaxNameLen+1),
	} {
		if err := ValidateName(bad); !errors.Is(err, ErrInvalidName) {
			t.Errorf("ValidateName(%q) = %v, want ErrInvalidName", bad, err)
		}
	}
}

func TestListSaveLoadAtomicAndPermissions(t *testing.T) {
	qdir := useTempConfigDir(t)

	// Missing directory: List returns empty and does not create queries dir.
	names, err := List()
	if err != nil || len(names) != 0 {
		t.Fatalf("List() on missing dir = (%v, %v), want ([], nil)", names, err)
	}
	if _, err := os.Stat(qdir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("List() unexpectedly created queries dir: %v", err)
	}
	if _, err := Load("stale"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Load() on missing dir = %v, want os.ErrNotExist", err)
	}

	const q1 = "SELECT id, status FROM sessions WHERE live = true\n"
	const q2 = "SELECT id, name FROM locations\n"
	if err := Save("zeta", q1, false); err != nil {
		t.Fatalf("Save(zeta): %v", err)
	}
	if err := Save("alpha", q2, false); err != nil {
		t.Fatalf("Save(alpha): %v", err)
	}

	// Verify private permissions on directory and files.
	if runtime.GOOS != "windows" {
		dinfo, err := os.Stat(qdir)
		if err != nil || dinfo.Mode().Perm() != 0o700 {
			t.Fatalf("queries dir mode = %v, err=%v, want 0700", dinfo, err)
		}
		finfo, err := os.Stat(filepath.Join(qdir, "zeta.axql"))
		if err != nil || finfo.Mode().Perm() != 0o600 {
			t.Fatalf("query file mode = %v, err=%v, want 0600", finfo, err)
		}
	}

	// Verify exact round-trip and sorted List without extensions.
	got, err := Load("zeta")
	if err != nil || got != q1 {
		t.Fatalf("Load(zeta) = (%q, %v), want (%q, nil)", got, err, q1)
	}
	names, err = List()
	if err != nil || !slices.Equal(names, []string{"alpha", "zeta"}) {
		t.Fatalf("List() = (%v, %v), want ([alpha zeta], nil)", names, err)
	}

	// Overwrite=false must fail with os.ErrExist and preserve existing content.
	if err := Save("zeta", "SELECT id FROM sessions", false); !errors.Is(err, os.ErrExist) {
		t.Fatalf("Save(overwrite=false) = %v, want os.ErrExist", err)
	}
	if got, err := Load("zeta"); err != nil || got != q1 {
		t.Fatalf("existing query changed after refused overwrite: (%q, %v)", got, err)
	}

	// Overwrite=true replaces atomically and preserves 0600 mode.
	const q1Updated = "SELECT id FROM sessions WHERE archived = false\n"
	if err := Save("zeta", q1Updated, true); err != nil {
		t.Fatalf("Save(overwrite=true): %v", err)
	}
	if got, err := Load("zeta"); err != nil || got != q1Updated {
		t.Fatalf("Load(zeta) after overwrite = (%q, %v), want (%q, nil)", got, err, q1Updated)
	}

	// Verify no temp files remain.
	entries, err := os.ReadDir(qdir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".ax-query-") {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}
}

func TestListIgnoresNonAXQLDotfilesAndDirs(t *testing.T) {
	qdir := useTempConfigDir(t)
	if err := Save("good", "SELECT id FROM sessions", false); err != nil {
		t.Fatal(err)
	}
	// Non-.axql files, invalid names, dotfiles, and directories must be ignored.
	for name, body := range map[string]string{
		"other.sql":      "SELECT id FROM sessions",
		"notes.txt":      "hello",
		".hidden.axql":   "SELECT id FROM sessions",
		"-badflag.axql":  "SELECT id FROM sessions",
		"has space.axql": "SELECT id FROM sessions",
		"extra.dot.axql": "SELECT id FROM sessions",
		"UPPER_EXT.AXQL": "SELECT id FROM sessions",
	} {
		if err := os.WriteFile(filepath.Join(qdir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(qdir, "subdir.axql"), 0o700); err != nil {
		t.Fatal(err)
	}

	names, err := List()
	if err != nil || !slices.Equal(names, []string{"good"}) {
		t.Fatalf("List() = (%v, %v), want ([good], nil)", names, err)
	}
	if _, err := Load("subdir"); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("Load(subdir.axql dir) = %v, want ErrUnsafePath", err)
	}
	if err := Save("subdir", "SELECT id FROM sessions", true); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("Save(subdir.axql dir, overwrite=true) = %v, want ErrUnsafePath", err)
	}
}

func TestSymlinkDefenses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privilege on Windows")
	}

	t.Run("symlinked query file is ignored by List and refused by Load and Save", func(t *testing.T) {
		qdir := useTempConfigDir(t)
		if err := Save("real", "SELECT id FROM sessions", false); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "secret.txt")
		if err := os.WriteFile(outside, []byte("DO NOT OVERWRITE"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(qdir, "escape.axql")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("real.axql", filepath.Join(qdir, "alias.axql")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(t.TempDir(), "nonexistent.axql"), filepath.Join(qdir, "dangling.axql")); err != nil {
			t.Fatal(err)
		}

		names, err := List()
		if err != nil || !slices.Equal(names, []string{"real"}) {
			t.Fatalf("List() = (%v, %v), want ([real], nil)", names, err)
		}
		for _, bad := range []string{"escape", "alias", "dangling"} {
			if _, err := Load(bad); !errors.Is(err, ErrUnsafePath) {
				t.Fatalf("Load(%q) = %v, want ErrUnsafePath", bad, err)
			}
			for _, overwrite := range []bool{false, true} {
				if err := Save(bad, "SELECT id FROM sessions", overwrite); !errors.Is(err, ErrUnsafePath) {
					t.Fatalf("Save(%q, overwrite=%v) = %v, want ErrUnsafePath", bad, overwrite, err)
				}
			}
		}
		got, err := os.ReadFile(outside)
		if err != nil || string(got) != "DO NOT OVERWRITE" {
			t.Fatalf("symlink target was modified: %q, %v", got, err)
		}
	})

	t.Run("symlinked queries directory is refused", func(t *testing.T) {
		qdir := useTempConfigDir(t)
		realTarget := t.TempDir()
		if err := os.MkdirAll(filepath.Dir(qdir), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realTarget, qdir); err != nil {
			t.Fatal(err)
		}
		if _, err := List(); !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("List() on symlinked queries dir = %v, want ErrUnsafePath", err)
		}
		if _, err := Load("foo"); !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("Load() on symlinked queries dir = %v, want ErrUnsafePath", err)
		}
		if err := Save("foo", "SELECT id FROM sessions", false); !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("Save() on symlinked queries dir = %v, want ErrUnsafePath", err)
		}
	})
}

func TestContentValidationAndSizeBounds(t *testing.T) {
	qdir := useTempConfigDir(t)

	if MaxBytes != 8<<10 {
		t.Fatalf("MaxBytes = %d, want 8 KiB (%d)", MaxBytes, 8<<10)
	}

	for _, bad := range []string{"", "   \n\t ", "SELECT \x00 FROM sessions", string([]byte{0xff, 0xfe})} {
		if err := Save("bad", bad, false); !errors.Is(err, ErrInvalidQuery) {
			t.Fatalf("Save(%q) = %v, want ErrInvalidQuery", bad, err)
		}
	}

	// Exact 8 KiB limit succeeds for Save and Load.
	prefix := "SELECT id FROM sessions -- "
	exact := prefix + strings.Repeat("a", MaxBytes-len(prefix))
	if err := Save("exact-limit", exact, false); err != nil {
		t.Fatalf("Save(exact %d bytes): %v", MaxBytes, err)
	}
	if got, err := Load("exact-limit"); err != nil || got != exact {
		t.Fatalf("Load(exact %d bytes) len=%d err=%v", MaxBytes, len(got), err)
	}

	huge := strings.Repeat("a", MaxBytes+1)
	if err := Save("huge", huge, false); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("Save(oversized) = %v, want ErrTooLarge", err)
	}

	if err := os.MkdirAll(qdir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(qdir, "toobig.axql"), []byte(huge), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load("toobig"); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("Load(oversized) = %v, want ErrTooLarge", err)
	}
}

func TestConcurrentExclusiveSaveHasSingleWinner(t *testing.T) {
	_ = useTempConfigDir(t)

	const workers = 8
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		winners []string
	)
	start := make(chan struct{})
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			body := "SELECT id FROM sessions -- worker " + string(rune('A'+idx)) + "\n"
			<-start
			err := Save("race", body, false)
			if err == nil {
				mu.Lock()
				winners = append(winners, body)
				mu.Unlock()
			} else if !errors.Is(err, os.ErrExist) {
				t.Errorf("worker %d unexpected err: %v", idx, err)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if len(winners) != 1 {
		t.Fatalf("expected 1 exclusive Save winner, got %d", len(winners))
	}
	got, err := Load("race")
	if err != nil || got != winners[0] {
		t.Fatalf("Load(race) = (%q, %v), want winner %q", got, err, winners[0])
	}
}
