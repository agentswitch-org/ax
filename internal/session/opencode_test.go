package session

import (
	"database/sql"
	"github.com/agentswitch-org/ax/internal/config"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOpencodeSessionBeforeFirstModelResponse(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "opencode # data.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE session (id TEXT PRIMARY KEY, directory TEXT, title TEXT, model TEXT, cost REAL, tokens_input INTEGER, tokens_output INTEGER, tokens_cache_read INTEGER, tokens_cache_write INTEGER, time_updated INTEGER);
		INSERT INTO session (id, directory, title, time_updated) VALUES ('new-chat', '/project', 'new conversation', 1796644800000);`)
	if err != nil {
		t.Fatal(err)
	}
	got := indexOpencode(path)
	if len(got) != 1 || got[0].ID != "new-chat" || got[0].Model != "" || got[0].HasCost || !got[0].Last.Equal(time.UnixMilli(1796644800000)) {
		t.Fatalf("new session omitted or unknown fields invented: %+v", got)
	}
}

func TestOpencodeV2AndIndependentStores(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var paths []string
	for _, title := range []string{"first", "second"} {
		path := filepath.Join(t.TempDir(), "opencode.db")
		paths = append(paths, path)
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.Exec(`CREATE TABLE session_v2 (id TEXT PRIMARY KEY, directory TEXT, title TEXT, model TEXT, cost REAL, tokens_input INTEGER, tokens_output INTEGER, tokens_cache_read INTEGER, tokens_cache_write INTEGER, time_updated INTEGER);
		CREATE TABLE session_message (id TEXT, session_id TEXT, type TEXT, seq INTEGER, time_created INTEGER, data TEXT);
		CREATE TABLE session_part (message_id TEXT, session_id TEXT, ordinal INTEGER, type TEXT, data TEXT);
		INSERT INTO session_v2 VALUES ('same-id', '/project', ?, '{"id":"fixture-model"}', 0, 20, 5, 3, 1, 1796644800000);
		INSERT INTO session_message VALUES ('u', 'same-id', 'user', 1, 1, '{"text":"question with spaces"}');
		INSERT INTO session_message VALUES ('a', 'same-id', 'assistant', 2, 2, '{"tokens":{"input":20,"cache":{"read":3}}}');
		INSERT INTO session_part VALUES ('a', 'same-id', 0, 'text', ?2);`, title, `{"type": "text", "text": "`+title+` answer"}`)
		db.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	var files []string
	for i, path := range paths {
		cfg := config.Config{Harnesses: []config.Harness{{Name: "opencode", Format: "opencode", DB: config.StringList{path}}}}
		got := Index(cfg)
		if len(got) != 1 || got[0].CtxTok != 23 || got[0].Model != "fixture-model" {
			t.Fatalf("v2 session missing: %+v", got)
		}
		files = append(files, got[0].File)
		data, err := os.ReadFile(got[0].File)
		want := []string{"first", "second"}[i]
		if err != nil || !strings.Contains(string(data), "question with spaces") || !strings.Contains(string(data), want+" answer") {
			t.Fatalf("preview = %q: %v", data, err)
		}
	}
	if files[0] == files[1] {
		t.Fatal("independent database previews share a cache entry")
	}
}
