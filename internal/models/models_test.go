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
	var saved DB
	data, err := os.ReadFile(statePath())
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	if len(saved) != 3 || saved["shared"] != (Info{}) || saved["fallback"].Context != 200 || saved["unique"].Context != 300 {
		t.Fatalf("provider priority changed in saved snapshot: %+v", saved)
	}
	if got["shared"] != (Info{}) || got["fallback"].Context != 200 || got["unique"].Context != 300 {
		t.Fatalf("Load did not preserve updated snapshot entries: %+v", got)
	}
}

func TestLoadOverlaysStateSnapshotOverEmbedded(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := os.MkdirAll(filepath.Dir(statePath()), 0o700); err != nil {
		t.Fatal(err)
	}
	override := DB{
		"gemini-4-neon": {Context: 999999},
		"custom-model":  {Context: 64000},
	}
	data, err := json.Marshal(override)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath(), data, 0o600); err != nil {
		t.Fatal(err)
	}
	db := Load()
	if got, ok := db.Lookup("gemini-4-neon"); !ok || got.Context != 999999 {
		t.Fatalf("state snapshot override lost: got=%+v ok=%v", got, ok)
	}
	if got, ok := db.Lookup("custom-model"); !ok || got.Context != 64000 {
		t.Fatalf("state-only model lost: got=%+v ok=%v", got, ok)
	}
	// Newly embedded models absent from an older state snapshot remain available.
	if got, ok := db.Lookup("gemini-4-hydrogen"); !ok || got.Context <= 0 {
		t.Fatalf("embedded fallback model missing behind partial state snapshot: got=%+v ok=%v", got, ok)
	}
}

func TestLookupResolvesEffortSuffixAndProviderPrefix(t *testing.T) {
	db := DB{
		"gemini-4-neon":     {Context: 1048576, Input: 3, Output: 15, CacheRead: 0.15},
		"gemini-4-hydrogen": {Context: 1048576, Input: 1.5, Output: 7.5},
		"exact-model-high":  {Context: 32768},
		"exact-model":       {Context: 128000},
	}
	if got, ok := db.Lookup("gemini-4-neon-xhigh"); !ok || got.Context != 1048576 {
		t.Fatalf("Lookup effort-suffixed model = (%+v, %v), want 1048576", got, ok)
	}
	if got, ok := db.Lookup("google/gemini-4-hydrogen-high"); !ok || got.Context != 1048576 {
		t.Fatalf("Lookup provider+effort model = (%+v, %v), want 1048576", got, ok)
	}
	if got, ok := db.Lookup("exact-model-high"); !ok || got.Context != 32768 {
		t.Fatalf("Lookup exact match overridden = (%+v, %v), want 32768", got, ok)
	}
	if _, ok := db.Lookup("unknown-model-xhigh"); ok {
		t.Fatal("Lookup unexpectedly matched unknown model")
	}
}
