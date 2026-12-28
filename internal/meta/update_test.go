package meta

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"
)

func TestArchiveBatchRechecksEditsBeforeCommit(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ids := []string{"a", "b"}
	if err := Save("b", Meta{Labels: []string{"selected"}}); err != nil {
		t.Fatal(err)
	}
	expected := map[string]Meta{"a": {}, "b": Load("b")}
	if err := Update("b", func(m *Meta) { m.Labels = []string{"edited"} }); err != nil {
		t.Fatal(err)
	}
	_, err := ArchiveBatch(t.Context(), ids, expected, func() error {
		t.Fatal("consumed confirmation after an intervening edit")
		return nil
	})
	if !errors.Is(err, ErrChanged) || Load("a").Archived || Load("b").Archived || Load("b").Labels[0] != "edited" {
		t.Fatalf("stale batch: %v, a=%+v b=%+v", err, Load("a"), Load("b"))
	}

	expected["b"] = Load("b")
	refused := errors.New("consumption failed")
	_, err = ArchiveBatch(t.Context(), ids, expected, func() error { return refused })
	if !errors.Is(err, refused) || Load("a").Archived || Load("b").Archived {
		t.Fatalf("failed consumption: %v, a=%+v b=%+v", err, Load("a"), Load("b"))
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	failed, err := ArchiveBatch(ctx, ids, expected, func() error {
		cancel() // A disconnect after consumption must not truncate the batch.
		return nil
	})
	if err != nil || len(failed) != 0 || !Load("a").Archived || !Load("b").Archived || Load("b").Labels[0] != "edited" {
		t.Fatalf("committed batch: %v %v, a=%+v b=%+v", err, failed, Load("a"), Load("b"))
	}
}

func TestUpdateRejectsUnreadableMetadata(t *testing.T) {
	for _, data := range []string{`{"name":`, `null`, `[]`, `{"labels":7}`} {
		t.Run(data, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			file := path("session")
			if err := os.WriteFile(file, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			called := false
			if err := Update("session", func(m *Meta) { called = true; m.Name = "changed" }); err == nil || called {
				t.Fatalf("invalid metadata was edited: callback=%v, error=%v", called, err)
			}
			if got, err := os.ReadFile(file); err != nil || !bytes.Equal(got, []byte(data)) {
				t.Fatalf("failed update changed source: %q, %v", got, err)
			}
		})
	}
}

func TestConcurrentMetadataUpdatesPreserveEveryEdit(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const count = 12
	start := make(chan struct{})
	var workers sync.WaitGroup
	for i := range count {
		workers.Go(func() {
			<-start
			if err := Update("session", func(m *Meta) {
				time.Sleep(5 * time.Millisecond)
				m.Labels = append(m.Labels, fmt.Sprintf("label-%d", i))
			}); err != nil {
				t.Error(err)
			}
		})
	}
	close(start)
	workers.Wait()
	if got := Load("session"); len(got.Labels) != count {
		t.Fatalf("concurrent edits were lost: %v", got.Labels)
	}
}

func TestUpdateBatchCrossProcessCASAndCorruptProtection(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := Save("b", Meta{Name: "orig-b", Mode: "plan"}); err != nil {
		t.Fatal(err)
	}
	if err := Save("a", Meta{Name: "orig-a"}); err != nil {
		t.Fatal(err)
	}
	expected := map[string]Meta{"a": Load("a"), "b": Load("b")}

	// 1. Unsorted IDs are sorted cleanly before locking; duplicate IDs return ErrChanged.
	if _, err := UpdateBatch(t.Context(), []string{"a", "a"}, expected, nil, nil); !errors.Is(err, ErrChanged) {
		t.Fatalf("duplicate IDs err = %v, want ErrChanged", err)
	}

	// 2. Active concurrent writer holding a.json.lock vetoes UpdateBatch before beforeWrite.
	writerLocked := make(chan struct{})
	releaseWriter := make(chan struct{})
	writerDone := make(chan error, 1)
	go func() {
		writerDone <- Update("a", func(m *Meta) {
			close(writerLocked)
			<-releaseWriter
			m.Mode = "winner"
		})
	}()
	<-writerLocked

	beforeCalled := false
	_, err := UpdateBatch(t.Context(), []string{"b", "a"}, expected, func() error {
		beforeCalled = true
		return nil
	}, func(_ string, m *Meta) {
		m.Group = "clobber"
	})
	close(releaseWriter)
	if wErr := <-writerDone; wErr != nil {
		t.Fatalf("competing Update: %v", wErr)
	}
	if !errors.Is(err, ErrChanged) || beforeCalled {
		t.Fatalf("contended UpdateBatch err=%v beforeCalled=%v, want ErrChanged/false", err, beforeCalled)
	}
	if got := Load("a"); got.Mode != "winner" || got.Group != "" {
		t.Fatalf("competing edit clobbered: %+v", got)
	}

	// 3. Previously readable record corrupted to invalid JSON returns ErrChanged (never silently treated as empty Meta{}).
	expected["a"] = Load("a")
	if err := os.WriteFile(path("b"), []byte(`{"name":`), 0o600); err != nil {
		t.Fatal(err)
	}
	beforeCalled = false
	_, err = UpdateBatch(t.Context(), []string{"b", "a"}, expected, func() error {
		beforeCalled = true
		return nil
	}, func(_ string, m *Meta) {
		m.Group = "bad"
	})
	if !errors.Is(err, ErrChanged) || beforeCalled {
		t.Fatalf("corrupted record UpdateBatch err=%v beforeCalled=%v, want ErrChanged/false", err, beforeCalled)
	}
	if raw, rErr := os.ReadFile(path("b")); rErr != nil || string(raw) != `{"name":` {
		t.Fatalf("corrupted file was modified: %q %v", raw, rErr)
	}

	// 4. Clean unsorted batch applies mutate to all IDs while preserving unrelated fields.
	if err := Save("b", Meta{Name: "orig-b", Mode: "plan"}); err != nil {
		t.Fatal(err)
	}
	expected["b"] = Load("b")
	failed, err := UpdateBatch(t.Context(), []string{"b", "a"}, expected, func() error { return nil }, func(id string, m *Meta) {
		m.Group = "team-" + id
	})
	if err != nil || len(failed) != 0 {
		t.Fatalf("clean UpdateBatch: err=%v failed=%v", err, failed)
	}
	if gotA, gotB := Load("a"), Load("b"); gotA.Group != "team-a" || gotA.Mode != "winner" || gotB.Group != "team-b" || gotB.Mode != "plan" {
		t.Fatalf("UpdateBatch results mismatch: a=%+v b=%+v", gotA, gotB)
	}
}
