//go:build darwin || linux

package broker

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/google/uuid"
)

// A pre-registration info endpoint. Count actual connections, including any
// rejected by the client before a request, not calls to discovery helpers.
func legacySocket(t testing.TB, run string, info Info) *atomic.Int64 {
	t.Helper()
	dir, err := runtimeDir(false)
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Net: "unix", Name: filepath.Join(dir, run+".sock")})
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int64
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := l.AcceptUnix()
			if err != nil {
				return
			}
			calls.Add(1)
			var req request
			if readMessage(c, &req) == nil && req.Op == "info" {
				_ = writeMessage(c, result(info, nil))
			}
			c.Close()
		}
	}()
	t.Cleanup(func() {
		l.Close()
		<-done
		_ = os.Remove(hintPath(dir, info.ID))
	})
	return &calls
}

func TestLookupRoutesOnlyToVerifiedOwner(t *testing.T) {
	spec := isolate(t)
	i := start(t, spec)
	dir, _ := runtimeDir(false)
	path := hintPath(dir, i.ID)
	legacy := Info{ID: uuid.NewString(), RunID: strings.Repeat("c", 32), Harness: "legacy", PID: os.Getpid()}
	calls := legacySocket(t, legacy.RunID, legacy)
	check := func() {
		t.Helper()
		if got, ok := Lookup(i.ID); !ok || got.RunID != i.RunID || got.PID != i.PID {
			t.Fatalf("incorrect owner: %+v", got)
		}
	}
	check()
	if calls.Load() != 0 {
		t.Fatal("launch did not publish a direct route")
	}
	if got, ok := Lookup(legacy.ID); !ok || got.RunID != legacy.RunID || calls.Load() != 1 {
		t.Fatalf("legacy discovery: %+v, calls=%d", got, calls.Load())
	}
	if got, ok := LookupRouted(legacy.ID); !ok || got.ID != legacy.ID || calls.Load() != 2 {
		t.Fatalf("legacy route not verified: %+v, calls=%d", got, calls.Load())
	}
	// A socket at the hinted address can return the right ID but the wrong
	// generation. Neither this nor another real ID authorizes delivery.
	wrong := strings.Repeat("d", 32)
	legacySocket(t, wrong, i)
	for _, broken := range []string{"", "../../outside", strings.Repeat("z", 32), i.RunID + "x", strings.Repeat("e", 32), legacy.RunID, wrong} {
		if broken == "" {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		} else if err := axdir.WriteFileAtomic(path, []byte(broken), 0600); err != nil {
			t.Fatal(err)
		}
		before := calls.Load()
		check()
		if calls.Load() == before {
			t.Fatalf("bad hint %q accepted without discovery", broken)
		}
		before = calls.Load()
		check()
		if calls.Load() != before {
			t.Fatalf("bad hint %q not repaired", broken)
		}
	}
	if err := Stop(t.Context(), i.ID, i.RunID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stop retained route: %v", err)
	}
}

func TestConcurrentHintRepairAndRetirement(t *testing.T) {
	spec := isolate(t)
	i := start(t, spec)
	dir, _ := runtimeDir(false)
	path := hintPath(dir, i.ID)
	if err := axdir.WriteFileAtomic(path, []byte("bad"), 0600); err != nil {
		t.Fatal(err)
	}
	_, stale := readHint(path)
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			if got, ok := Lookup(i.ID); !ok || got.RunID != i.RunID {
				t.Errorf("concurrent lookup: %+v", got)
			}
		})
	}
	wg.Wait()
	discardHint(dir, path, "", stale)
	if got, ok := LookupRouted(i.ID); !ok || got.RunID != i.RunID {
		t.Fatal("late stale cleanup deleted the repaired hint")
	}
	// Model a replacement publishing before the previous owner's cleanup.
	next := strings.Repeat("a", 32)
	if err := axdir.WriteFileAtomic(path, []byte(next), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Stop(t.Context(), i.ID, i.RunID); err != nil {
		t.Fatal(err)
	}
	if got, _ := readHint(path); got != next {
		t.Fatal("old owner retired another generation")
	}
	if _, ok := Lookup(i.ID); ok {
		t.Fatal("stale hint returned a stopped owner")
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dead generation not collected: %v", err)
	}
}

func TestRouteDoesNotFollowLinksOrRemoveRegularSocketNames(t *testing.T) {
	i := start(t, isolate(t))
	dir, _ := runtimeDir(false)
	path := hintPath(dir, i.ID)
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte(i.RunID), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, path); err != nil {
		t.Fatal(err)
	}
	if _, ok := LookupRouted(i.ID); ok {
		t.Fatal("followed route symlink")
	}
	if got, ok := Lookup(i.ID); !ok || got.RunID != i.RunID {
		t.Fatal("symlink blocked discovery")
	}
	run := strings.Repeat("f", 32)
	file := filepath.Join(dir, run+".sock")
	if err := os.WriteFile(file, []byte("not a socket"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(file) })
	if err := axdir.WriteFileAtomic(path, []byte(run), 0600); err != nil {
		t.Fatal(err)
	}
	if got, ok := Lookup(i.ID); !ok || got.RunID != i.RunID {
		t.Fatal("corrupt socket address blocked discovery")
	}
	for file, want := range map[string]string{file: "not a socket", outside: i.RunID} {
		if got, err := os.ReadFile(file); err != nil || string(got) != want {
			t.Fatalf("damaged unrelated file: %q, %v", got, err)
		}
	}
}

func BenchmarkManagedLookup(b *testing.B) {
	spec := isolate(b)
	wanted := start(b, spec)
	for range 7 {
		spec.ID = uuid.NewString()
		start(b, spec)
	}
	other := Info{ID: uuid.NewString(), RunID: strings.Repeat("c", 32), Harness: "legacy", PID: os.Getpid()}
	calls := legacySocket(b, other.RunID, other)
	b.Run("Direct", func(b *testing.B) {
		before := calls.Load()
		for b.Loop() {
			if got, ok := Lookup(wanted.ID); !ok || got.RunID != wanted.RunID {
				b.Fatal("wrong owner")
			}
		}
		if calls.Load() != before {
			b.Fatal("direct lookup touched unrelated socket")
		}
		b.ReportMetric(float64(calls.Load()-before)/float64(b.N), "sentinel-dials/op")
	})
	b.Run("ListAndSearch", func(b *testing.B) {
		before := calls.Load()
		for b.Loop() {
			rows := List()
			idx := slices.IndexFunc(rows, func(i Info) bool { return i.ID == wanted.ID })
			if idx < 0 || rows[idx].RunID != wanted.RunID {
				b.Fatal("wrong owner")
			}
		}
		if calls.Load()-before != int64(b.N) {
			b.Fatal("inventory missed the unrelated socket")
		}
		b.ReportMetric(float64(calls.Load()-before)/float64(b.N), "sentinel-dials/op")
	})
}
