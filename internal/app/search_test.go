package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
)

func writeText(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func searchHarness() config.Config {
	return config.Config{Harnesses: []config.Harness{{Name: "test", Format: "opencode"}}}
}

func TestSearchResultsRankedByHits(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	cfg := searchHarness()

	fewer := writeText(t, dir, "fewer.txt", "the cache subsystem\nunrelated line\nmentions cache once more\n")
	most := writeText(t, dir, "most.txt", "cache\ncache warmth\nreread the cache\nprompt cache ttl\n")
	none := writeText(t, dir, "none.txt", "nothing relevant here\njust prose\n")

	sessions := []session.Session{
		{Details: session.Details{ID: "s-fewer", Harness: "test", Name: "study caching", Labels: []string{"project=blog"}, CtxTok: 100, CtxWindow: 200000, Last: time.Unix(1000, 0)}, File: fewer},
		{Details: session.Details{ID: "s-most", Harness: "test", Name: "warm the cache", Labels: []string{"project=blog"}, CtxTok: 50, CtxWindow: 200000, Last: time.Unix(2000, 0)}, File: most},
		{Details: session.Details{ID: "s-none", Harness: "test", Name: "something else", Last: time.Unix(3000, 0)}, File: none},
	}

	var a App
	got := a.searchResults(cfg, sessions, "cache")

	if len(got) != 2 {
		t.Fatalf("want 2 matches (the non-matching session excluded), got %d: %+v", len(got), got)
	}
	if got[0].ID != "s-most" || got[1].ID != "s-fewer" {
		t.Fatalf("want most-hits-first ordering [s-most, s-fewer], got [%s, %s]", got[0].ID, got[1].ID)
	}
	if got[0].Hits <= got[1].Hits {
		t.Fatalf("top result must have the most hits: %d vs %d", got[0].Hits, got[1].Hits)
	}

	if got[0].Name != "warm the cache" || got[0].Project != "blog" || got[0].CtxWindow != 200000 {
		t.Fatalf("result missing session metadata: %+v", got[0])
	}
	if len(got[0].Snippets) == 0 {
		t.Fatalf("a match must carry snippet lines, got none")
	}
}

func TestSearchResultsRecencyTiebreak(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	cfg := searchHarness()

	older := writeText(t, dir, "older.txt", "token budget\n")
	newer := writeText(t, dir, "newer.txt", "token budget\n")

	sessions := []session.Session{
		{Details: session.Details{ID: "older", Harness: "test", Last: time.Unix(1000, 0)}, File: older},
		{Details: session.Details{ID: "newer", Harness: "test", Last: time.Unix(9000, 0)}, File: newer},
	}
	var a App
	got := a.searchResults(cfg, sessions, "token budget")
	if len(got) != 2 || got[0].Hits != got[1].Hits {
		t.Fatalf("setup expects two equal-hit matches, got %+v", got)
	}
	if got[0].ID != "newer" {
		t.Fatalf("recency must break the tie freshest-first, got %s first", got[0].ID)
	}
}

func TestSearchResultsSkipsRemoteAndEmpty(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	cfg := searchHarness()
	f := writeText(t, dir, "r.txt", "cache cache\n")
	sessions := []session.Session{{Details: session.Details{ID: "r", Harness: "test"}, Host: "box", File: f}}

	var a App
	if got := a.searchResults(cfg, sessions, "cache"); len(got) != 0 {
		t.Fatalf("remote rows must not be searched locally, got %+v", got)
	}
	if got := a.searchResults(cfg, sessions, "   "); len(got) != 0 {
		t.Fatalf("empty query must match nothing, got %+v", got)
	}
}

func TestSearchJSONShape(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	cfg := searchHarness()
	f := writeText(t, dir, "a.txt", "cache cache cache\n")
	sessions := []session.Session{
		{Details: session.Details{ID: "a", Harness: "test", Name: "t", Last: time.Unix(1, 0), CtxTok: 1, CtxWindow: 2}, File: f},
	}

	var a App
	results := a.searchResults(cfg, sessions, "cache")
	ids := make([]string, len(results))
	for i, r := range results {
		ids[i] = r.ID
	}
	blob, err := json.Marshal(struct {
		Results []SearchResult `json:"results"`
		IDs     []string       `json:"ids"`
	}{results, ids})
	if err != nil {
		t.Fatal(err)
	}
	var back map[string]json.RawMessage
	if err := json.Unmarshal(blob, &back); err != nil {
		t.Fatal(err)
	}
	if _, ok := back["results"]; !ok {
		t.Fatal("json envelope missing top-level results array")
	}
	if _, ok := back["ids"]; !ok {
		t.Fatal("json envelope missing backward-compatible ids list")
	}

	var one []map[string]json.RawMessage
	json.Unmarshal(back["results"], &one)
	for _, field := range []string{"id", "name", "state", "ctx_tok", "ctx_window", "last", "hits", "snippets"} {
		if _, ok := one[0][field]; !ok {
			t.Fatalf("result object missing documented field %q", field)
		}
	}
}

func TestSearchSnippetPreservesUTF8AtLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.txt")
	prefix := strings.Repeat("a", 199)
	if err := os.WriteFile(path, []byte(prefix+"界 tail"), 0600); err != nil {
		t.Fatal(err)
	}
	got := snippetLines(path, []int{1}, 1)
	if len(got) != 1 || !utf8.ValidString(got[0]) || got[0] != prefix {
		t.Fatalf("search snippet = %q, want %q", got, prefix)
	}
}
