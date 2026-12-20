package remap

import (
	"bytes"
	"fmt"
	"os"
	"sync"
	"testing"
)

func TestAddPersistsAndRepointsChains(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	for _, pair := range [][2]string{{"/old", "/mid"}, {"/mid", "/new"}, {"", "/ignored"}, {"/same", "/same"}} {
		if err := Add(pair[0], pair[1]); err != nil {
			t.Fatal(err)
		}
	}

	if err := Add("/new", ""); err == nil {
		t.Fatal("accepted an empty destination")
	}
	got, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"/old": "/new", "/mid": "/new"}
	if len(got) != len(want) {
		t.Fatalf("Load = %#v, want %#v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("mapping %q = %q, want %q (all %#v)", k, got[k], v, got)
		}
	}
}

func TestConcurrentAddsPreserveEveryMapping(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const count = 24
	start := make(chan struct{})
	var workers sync.WaitGroup
	for i := range count {
		workers.Go(func() {
			<-start
			if err := Add(fmt.Sprintf("/old/%d", i), fmt.Sprintf("/new/%d", i)); err != nil {
				t.Error(err)
			}
		})
	}
	close(start)
	workers.Wait()
	got, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	for i := range count {
		old, want := fmt.Sprintf("/old/%d", i), fmt.Sprintf("/new/%d", i)
		if got[old] != want {
			t.Errorf("mapping %q = %q, want %q", old, got[old], want)
		}
	}
}

func TestAddRejectsInvalidMapAndReleasesLock(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := Add("/old", "/initial"); err != nil {
		t.Fatal(err)
	}
	for _, data := range []string{`null`, `{"old":`, `[]`, `{"old":7}`, `{"old":null}`, `{"old":""}`} {
		if err := os.WriteFile(path(), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := Add("/old", "/new"); err == nil {
			t.Fatalf("accepted invalid map %q", data)
		}
		if got, err := os.ReadFile(path()); err != nil || !bytes.Equal(got, []byte(data)) {
			t.Fatalf("invalid map was changed: %q, %v", got, err)
		}
	}
	if err := os.Remove(path()); err != nil {
		t.Fatal(err)
	}
	if err := Add("/old", "/recovered"); err != nil {
		t.Fatal(err)
	}
	got, err := Load()
	if err != nil || got["/old"] != "/recovered" {
		t.Fatalf("recovered map = %v, %v", got, err)
	}
}
