package models

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadPrefersStateSnapshotAndLookup(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := os.MkdirAll(filepath.Dir(statePath()), 0o700); err != nil {
		t.Fatal(err)
	}
	want := DB{
		"local-model": {
			Context:    123,
			OutputLim:  45,
			Input:      1.5,
			Output:     2.5,
			CacheRead:  0.25,
			CacheWrite: 0.75,
		},
	}
	data, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath(), data, 0o600); err != nil {
		t.Fatal(err)
	}

	db := Load()
	got, ok := db["local-model"]
	if !ok {
		t.Fatalf("Lookup local-model failed in %#v", db)
	}
	if got != want["local-model"] {
		t.Fatalf("Lookup = %#v, want %#v", got, want["local-model"])
	}
	if _, ok := db["missing"]; ok {
		t.Fatal("Lookup missing model returned ok")
	}
}

func TestLoadFallsBackWhenStateSnapshotInvalid(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := os.MkdirAll(filepath.Dir(statePath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath(), []byte("{bad json"), 0o600); err != nil {
		t.Fatal(err)
	}

	db := Load()
	if len(db) == 0 {
		t.Fatal("Load returned empty DB after invalid state snapshot; want embedded fallback")
	}
	if _, ok := db["local-model"]; ok {
		t.Fatal("invalid state snapshot leaked into loaded DB")
	}
}

type modelTransport func(*http.Request) (*http.Response, error)

func (f modelTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestUpdatePreservesProviderPriority(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = modelTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://models.dev/api.json" {
			t.Fatalf("unexpected request %s", r.URL)
		}
		body := `{
   "openai":{"models":{"shared":{"limit":{"context":100}},"unique":{"limit":{"context":300}}}},
   "anthropic":{"models":{"shared":{}}},
   "beta":{"models":{"fallback":{"limit":{"context":250}}}},
   "alpha":{"models":{"fallback":{"limit":{"context":200}}}}
  }`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	count, err := Update()
	if err != nil || count != 3 {
		t.Fatalf("update = %d, %v", count, err)
	}
	got := Load()
	if len(got) != 3 || got["shared"] != (Info{}) || got["fallback"].Context != 200 || got["unique"].Context != 300 {
		t.Fatalf("provider priority changed: %+v", got)
	}
}
