package meta

import (
	"bytes"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"
)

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
