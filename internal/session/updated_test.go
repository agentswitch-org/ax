package session

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
)

func TestUpdatedFallsBackToTranscriptOnColdAndCachedIndex(t *testing.T) {
	const id = "aaaaaaaa-1111-4222-8333-bbbbbbbbbbbb"
	for _, format := range []string{"claude", "codex", "pi", "grok"} {
		t.Run(format, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			dir := filepath.Join(t.TempDir(), id)
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, id+".jsonl")
			stream := path
			if format == "grok" {
				path, stream = filepath.Join(dir, "summary.json"), filepath.Join(dir, "updates.jsonl")
				if err := os.WriteFile(path, []byte(`{"info":{"id":"`+id+`","cwd":"/project"}}`), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(stream, []byte(`{"type":"message"}`), 0600); err != nil {
				t.Fatal(err)
			}
			cfg := config.Config{Harnesses: []config.Harness{{Name: format, Format: format, Glob: config.StringList{path}, IDRe: `/(?P<id>[^/]+)\.jsonl$`}}}
			for _, stamp := range []time.Time{time.Unix(1700000000, 0), time.Unix(1700000300, 0)} {
				if err := os.Chtimes(stream, stamp, stamp); err != nil {
					t.Fatal(err)
				}
				for range 2 {
					if rows := Index(cfg); len(rows) != 1 || !rows[0].Last.Equal(stamp) || !rows[0].Created.IsZero() {
						t.Fatalf("want transcript time %v without inventing a creation time, got %+v", stamp, rows)
					}
				}
			}
		})
	}
}

func TestUpdatedEmptyAntigravityUsesOnlyItsOwnDirectory(t *testing.T) {
	cfg, _, _ := antigravityFixture(t)
	dir := filepath.Join(filepath.Dir(cfg.Harnesses[0].DB[0]), "brain", "empty")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	stamp := time.Unix(1700000000, 0)
	if err := os.Chtimes(dir, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if s := findByID(Index(cfg), "empty"); s == nil || !s.Last.Equal(stamp) || s.File != "" || !s.TurnAt.IsZero() {
		t.Fatalf("empty conversation: %+v", s)
	}
}

func TestUpdatedOpenCodeBeforeFirstMessage(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "opencode.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE session (id TEXT, directory TEXT, title TEXT, model TEXT, cost REAL, tokens_input INT, tokens_output INT, tokens_cache_read INT, tokens_cache_write INT, time_updated INT, time_created INT);
		INSERT INTO session (id, time_updated, time_created) VALUES ('new', 0, 1700000000000), ('empty', NULL, 1700000000000);`); err != nil {
		t.Fatal(err)
	}
	rows := indexOpencode(path)
	if len(rows) != 2 || !rows[0].Last.Equal(time.Unix(1700000000, 0)) || !rows[1].Last.Equal(rows[0].Last) {
		t.Fatalf("missing creation fallback: %+v", rows)
	}
}
