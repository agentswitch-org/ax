package session

import (
	"database/sql"
	"fmt"
	"github.com/agentswitch-org/ax/internal/config"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOpencodeDelegatedSessions(t *testing.T) {
	for _, table := range []string{"session", "session_v2"} {
		t.Run(table, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			path := filepath.Join(t.TempDir(), "opencode.db")
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec(`CREATE TABLE ` + table + ` (id TEXT, directory TEXT, title TEXT, model TEXT, cost REAL, tokens_input INTEGER, tokens_output INTEGER, tokens_cache_read INTEGER, tokens_cache_write INTEGER, time_updated INTEGER, parent_id TEXT);
				INSERT INTO ` + table + ` (id, parent_id) VALUES ('root',NULL), ('fork',NULL), ('child','root');`); err != nil {
				t.Fatal(err)
			}
			got := indexOpencode(path)
			if len(got) != 3 {
				t.Fatalf("sessions lost: %+v", got)
			}
			for _, s := range got {
				if s.Subagent != (s.ID == "child") || s.ID == "child" && s.Parent != "root" {
					t.Fatalf("wrong delegation: %+v", s)
				}
			}
		})
	}
}

func TestOpencodeActivityIgnoresSessionMetadata(t *testing.T) {
	for _, table := range []struct{ session, message string }{{"session", "message"}, {"session_v2", "session_message"}} {
		t.Run(table.session, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			path := filepath.Join(t.TempDir(), "opencode.db")
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			_, err = db.Exec(fmt.Sprintf(`CREATE TABLE %s (id TEXT, directory TEXT, title TEXT, model TEXT, cost REAL, tokens_input INTEGER, tokens_output INTEGER, tokens_cache_read INTEGER, tokens_cache_write INTEGER, time_updated INTEGER);
				CREATE TABLE %s (session_id TEXT, type TEXT, time_created INTEGER, data TEXT);
				INSERT INTO %s (id, time_updated) VALUES ('chat', 1796644800000);
				INSERT INTO %s VALUES
				('chat', 'user', 1000, '{"role":"user"}'),
				('chat', 'assistant', 2000, '{"role":"assistant","time":{"completed":3000}}'),
				('chat', 'system', 5000, '{"role":"system"}');`, table.session, table.message, table.session, table.message))
			if err != nil {
				t.Fatal(err)
			}
			got := indexOpencode(path)
			if len(got) != 1 || !got[0].Last.Equal(time.UnixMilli(3000)) {
				t.Fatalf("metadata displaced conversation activity: %+v", got)
			}
			if _, err := db.Exec("INSERT INTO " + table.message + " VALUES ('chat', 'user', 4000, '{\"role\":\"user\"}')"); err != nil {
				t.Fatal(err)
			}
			if got = indexOpencode(path); len(got) != 1 || !got[0].Last.Equal(time.UnixMilli(4000)) {
				t.Fatalf("new prompt missing from activity: %+v", got)
			}
			if got[0].TurnState != "working" || !got[0].TurnAt.Equal(got[0].Last) {
				t.Fatalf("new prompt didn't start a turn: %+v", got)
			}
			for i, finish := range []string{"tool-calls", "stop"} {
				instant := 5000 + i
				data := fmt.Sprintf(`{"role":"assistant","finish":%q,"model":{"id":"test-model"},"tokens":{"input":7,"output":3},"time":{"completed":%d}}`, finish, instant)
				if _, err := db.Exec("INSERT INTO "+table.message+" VALUES ('chat','assistant',?,?)", instant, data); err != nil {
					t.Fatal(err)
				}
				got = indexOpencode(path)
				if len(got) != 1 || got[0].Model != "test-model" || got[0].CtxTok != 10 || got[0].TurnState != []string{"working", "stop"}[i] || got[0].TurnAt.UnixMilli() != int64(instant) {
					t.Fatalf("after %s: %+v", finish, got)
				}
			}
		})
	}
}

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
		generation, err := DeletionGeneration(got[0])
		if err != nil {
			t.Fatal(err)
		}
		if err := (Deletions{got[0].ID: generation}).Save(); err != nil {
			t.Fatal(err)
		}
		resetIndexCache()
		if rows := IndexSaved(cfg); len(rows) != 0 {
			t.Fatalf("disk cache lost native revision: %+v", rows)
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
