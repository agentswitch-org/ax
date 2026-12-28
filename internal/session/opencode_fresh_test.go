package session

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/agentswitch-org/ax/internal/axlog"
)

func TestOpencodeSidecarFollowsMessageActivity(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dbPath := filepath.Join(t.TempDir(), "opencode.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	schema := `
CREATE TABLE session (id TEXT, directory TEXT, title TEXT, model TEXT, cost REAL, tokens_input INT, tokens_output INT, tokens_cache_read INT, tokens_cache_write INT, time_updated INT, parent_id TEXT);
CREATE TABLE message (session_id TEXT, data TEXT, time_created INT);
CREATE TABLE part (session_id TEXT, data TEXT, time_created INT);
`
	if _, err := db.Exec(schema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO session VALUES ('chat','/work','title','{"id":"m"}',0,1,1,0,0,1000,'')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO message VALUES ('chat','{"role":"assistant","time":{"completed":1000}}',1000)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO part VALUES ('chat','{"type":"text","text":"old words"}',1000)`); err != nil {
		t.Fatal(err)
	}
	first := indexOpencode(dbPath)
	if len(first) != 1 || first[0].File == "" || first[0].Last.UnixMilli() != 1000 {
		t.Fatalf("first index: %+v", first)
	}
	if _, err := db.Exec(`UPDATE part SET data='{"type":"text","text":"new words"}' WHERE session_id='chat'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE message SET data='{"role":"assistant","time":{"completed":5000}}', time_created=5000 WHERE session_id='chat'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO session(id,time_updated,tokens_input) VALUES ('bad',1000,'invalid')`); err != nil {
		t.Fatal(err)
	}
	second := indexOpencode(dbPath)
	if !bytes.Contains(axlog.Dump(), []byte("opencode session scan:")) {
		t.Fatal("invalid session scan was silent")
	}
	if len(second) != 1 || second[0].Last.UnixMilli() != 5000 {
		t.Fatalf("activity did not advance Last: %+v", second)
	}
	text, err := os.ReadFile(second[0].File)
	if err != nil {
		t.Fatal(err)
	}
	if string(text) != "new words\n\n" {
		t.Fatalf("sidecar stayed stale: %q", text)
	}

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	waitSessionSettle()
	rows, cached, _ := indexOpencodeCached(dbPath, dbCacheEntry{})
	if len(rows) != 1 || rows[0].File == "" {
		t.Fatalf("missing preview: %+v", rows)
	}
	preview := rows[0].File
	fi, err := os.Stat(preview)
	if err != nil {
		t.Fatal(err)
	}
	waitSessionSettle()
	if err := os.WriteFile(preview, []byte("bad words\n\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(preview, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	_, cached, _ = indexOpencodeCached(dbPath, cached)
	if data, err := os.ReadFile(preview); err != nil || string(data) != "new words\n\n" {
		t.Fatalf("modified preview reused: %q, %v", data, err)
	}

	// A same-length edit can also leave both native activity clocks untouched.
	fi, err = os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	db, err = sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE part SET data='{"type":"text","text":"fix words"}' WHERE session_id='chat'`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(dbPath, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	if after, err := os.Stat(dbPath); err != nil || after.Size() != fi.Size() || !after.ModTime().Equal(fi.ModTime()) {
		t.Fatalf("expected unchanged database size and mtime: %v %v", after, err)
	}
	waitSessionSettle()
	indexOpencodeCached(dbPath, cached)
	if data, err := os.ReadFile(preview); err != nil || string(data) != "fix words\n\n" {
		t.Fatalf("database rewrite missed: %q, %v", data, err)
	}
}
