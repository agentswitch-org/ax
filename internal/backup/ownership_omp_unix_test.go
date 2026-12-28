//go:build darwin || linux

package backup_test

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/backup"
	"github.com/agentswitch-org/ax/internal/live"
	"golang.org/x/sys/unix"
)

func TestRestoreOMPJournal(t *testing.T) {
	if path := os.Getenv("AX_TEST_OMP_WRITER"); path != "" {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		os.Stdout.WriteString("+")
		io.Copy(io.Discard, os.Stdin)
		return
	}
	home, cfg := fixtureHost(t, "omp")
	t.Setenv("PATH", t.TempDir())
	id := seedOMPFixture(t, home, home).sessionID
	store := t.TempDir()
	archive, err := backup.Create(t.Context(), cfg, backup.CreateOptions{Target: store, Sessions: []string{id}})
	if err != nil || archive.Partial || archive.SessionCount != 1 {
		t.Fatalf("archive: %+v %v", archive, err)
	}
	path := fixtureSession(t, cfg, id).File
	archived, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	current := append(archived, []byte(`{"type":"message","id":"late","message":{"role":"user","content":"after backup"}}`+"\n")...)
	putFixture(t, path, string(current))
	original, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	restore := func(t *testing.T, dry bool, refusal string) {
		t.Helper()
		r, err := backup.Restore(t.Context(), cfg, backup.RestoreOptions{From: store, ArchiveRef: archive.Filename, All: true, Conflict: backup.ConflictOverwrite, DryRun: dry})
		if err != nil || len(r.Items) != 1 {
			t.Fatalf("dry=%v: %+v %v", dry, r, err)
		}
		if refusal != "" {
			if r.Errors != 1 || r.Overwritten != 0 || !strings.Contains(r.Items[0].Error, refusal) {
				t.Fatalf("dry=%v want %q: %+v", dry, refusal, r)
			}
		} else if r.Overwritten != 1 || r.Errors != 0 {
			t.Fatalf("offline restore dry=%v: %+v", dry, r)
		}
		if runtime.GOOS == "darwin" && !dry && (refusal == "" || refusal == "meta") {
			saved := r.Items[0].RecoveryPath
			want := current
			if refusal != "" {
				want = archived
			}
			if got, err := os.ReadFile(saved); err != nil || !bytes.Equal(got, want) || !strings.HasPrefix(saved, path+".ax-old-") {
				t.Fatalf("lost displaced journal at %q: %v", saved, err)
			}
		} else if r.Items[0].RecoveryPath != "" {
			t.Fatalf("unexpected recovery path: %+v", r.Items[0])
		}
		got, err := os.ReadFile(path)
		if refusal != "" || dry {
			st, statErr := os.Stat(path)
			if err != nil || statErr != nil || !os.SameFile(original, st) || !bytes.Equal(got, current) {
				t.Fatalf("lost original journal: read=%v stat=%v", err, statErr)
			}
		} else if err != nil || !bytes.Equal(got, archived) {
			t.Fatalf("stopped journal not restored: %v", err)
		}
	}

	// Launch the private test image under a Tern-style versioned binary,
	// not through PATH, a managed Session or a mux route.
	image := filepath.Join(home, "Library", "Application Support", "Tern", "omp", "versions", "1.2.3")
	if err := os.MkdirAll(filepath.Dir(image), 0700); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Link(exe, image); err != nil {
		t.Fatal(err)
	}
	t.Run("bundled", func(t *testing.T) {
		cmd := exec.CommandContext(t.Context(), image, "-test.run=^TestRestoreOMPJournal$")
		cmd.Env = append(os.Environ(), "AX_TEST_OMP_WRITER="+path, "GORACE=atexit_sleep_ms=0")
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { stdin.Close(); cmd.Wait() }()
		var ready [1]byte
		if _, err := io.ReadFull(stdout, ready[:]); err != nil || ready[0] != '+' {
			t.Fatalf("writer handshake: %v", err)
		}
		pid := cmd.Process.Pid
		for _, state := range []string{"unregistered", "missing", "stale"} {
			t.Run(state, func(t *testing.T) {
				if state != "unregistered" {
					if err := live.StartOMP(childID, pid); err != nil {
						t.Fatal(err)
					}
				}
				if state == "stale" {
					report := axdir.StatePath("omp-tui", strconv.Itoa(pid))
					putFixture(t, report, childID+"\t"+id)
					past := time.Now().Add(-time.Hour)
					if err := os.Chtimes(report, past, past); err != nil {
						t.Fatal(err)
					}
				}
				if _, ok := live.OMPOwners()[id]; ok {
					t.Fatal("fixture unexpectedly has a current route")
				}
				for _, dry := range []bool{true, false} {
					restore(t, dry, "active Session "+id)
				}
			})
		}
	})

	alias := filepath.Join(home, "not a journal extension")
	if err := os.Link(path, alias); err != nil {
		t.Fatal(err)
	}
	t.Run("hardlink", func(t *testing.T) {
		writer, err := os.OpenFile(alias, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Close()
		for _, dry := range []bool{true, false} {
			restore(t, dry, "active Session "+id)
		}
	})
	t.Run("unresolved lease", func(t *testing.T) {
		leaseCommand(t, `echo '{"held":[],"unknown":["unresolved"]}'`)
		for _, dry := range []bool{true, false} {
			restore(t, dry, "cannot verify omp Session")
		}
	})
	t.Run("writer starts at publication", func(t *testing.T) {
		// The second lease query signals a writer and waits for its open
		// before reporting a clear lease. No sleeps or production hooks.
		request := journalPipe(t, filepath.Join(home, "request"))
		reply := journalPipe(t, filepath.Join(home, "reply"))
		leaseCommand(t, `if [ -e "$HOME/planned" ]; then
  echo start > "$HOME/request"
  read -r ready < "$HOME/reply" || exit 1
else
  : > "$HOME/planned"
fi
echo '{"held":[],"unknown":[]}'`)
		done := make(chan struct{})
		var writer *os.File
		go func() {
			defer close(done)
			var signal [1]byte
			if _, err := request.Read(signal[:]); err != nil || signal[0] != 's' {
				return
			}
			if release, err := live.Claim(id); err == nil {
				release()
				t.Error("launch acquired the Session during publication")
			} else if !errors.Is(err, axdir.ErrLocked) {
				t.Errorf("unexpected claim error: %v", err)
			}
			var err error
			writer, err = os.OpenFile(alias, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				t.Error(err)
			}
			if _, err := reply.WriteString("ready\n"); err != nil {
				t.Error(err)
			}
		}()
		defer func() {
			request.WriteString("!") // unblock a missed publication on failure
			<-done
			if writer != nil {
				writer.Close()
			} else {
				t.Error("late writer never opened")
			}
		}()
		restore(t, false, "active Session "+id)
	})
	if runtime.GOOS == "darwin" {
		t.Run("relocation needs fork", func(t *testing.T) {
			opts := backup.RestoreOptions{From: store, ArchiveRef: archive.Filename, All: true, Conflict: backup.ConflictOverwrite, DirOverride: t.TempDir()}
			for _, dry := range []bool{true, false} {
				opts.DryRun = dry
				r, err := backup.Restore(t.Context(), cfg, opts)
				if err != nil || r.Written || r.Errors != 1 || !strings.Contains(r.Items[0].Error, "--on-conflict fork") {
					t.Fatalf("unsafe move dry=%v: %+v %v", dry, r, err)
				}
			}
			opts.Conflict = backup.ConflictFork
			r, err := backup.Restore(t.Context(), cfg, opts)
			if err != nil || !r.Written || r.Forked != 1 || r.Items[0].RestoredID == id {
				t.Fatalf("fork: %+v %v", r, err)
			}
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, current) {
				t.Fatalf("lost original on relocation: %v", err)
			}
		})
	}
	t.Run("offline rollback and restore", func(t *testing.T) {
		reader, err := os.Open(alias)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		other, err := os.Create(filepath.Join(home, "unrelated.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		defer other.Close()
		restore(t, true, "")
		obstruction := axdir.StatePath("meta", id+".json")
		if err := os.MkdirAll(obstruction, 0700); err != nil {
			t.Fatal(err)
		}
		restore(t, false, "meta")
		if err := os.Remove(obstruction); err != nil {
			t.Fatal(err)
		}
		restore(t, false, "")
	})
}

func leaseCommand(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "omp"), []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
}

func journalPipe(t *testing.T, path string) *os.File {
	t.Helper()
	if err := unix.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}
