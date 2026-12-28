package session

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOpenCodeV2MessageCursorAndPreview(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "standalone #1.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(query string) {
		t.Helper()
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	exec(`PRAGMA journal_mode=WAL;
		CREATE TABLE session_v2 (id TEXT, directory TEXT, title TEXT, model TEXT, cost REAL, tokens_input INT, tokens_output INT, tokens_cache_read INT, tokens_cache_write INT, time_updated INT, time_busy INT, time_idle INT);
		CREATE TABLE session_message (id TEXT, session_id TEXT, type TEXT, seq INT, time_created INT, data TEXT);
		CREATE TABLE session_part (message_id TEXT, session_id TEXT, ordinal INT, type TEXT, data TEXT);
		INSERT INTO session_v2 (id, time_updated, time_busy) VALUES ('ses_test',100,1000);
		INSERT INTO session_message VALUES
		('u','ses_test','user',4,1001,'{"text":"question"}'),
		('a','ses_test','assistant',7,1002,'{"time":{"created":1002},"content":[{"type":"text","text":"partial"}]}'),
		('b','other','user',8,1003,'{"text":"unrelated"}');`)
	ss := indexOpencode(path)
	if len(ss) != 1 || ss[0].TurnState != "working" {
		t.Fatalf("missing busy transition: %+v", ss)
	}
	turns, cursor := OpenCodeTurns(path, "ses_test", true, 0)
	if len(turns) != 1 || turns[0].Text != "question" || turns[0].Role != "user" || cursor != 4 {
		t.Fatalf("consumed unfinished reply: %+v / %d", turns, cursor)
	}
	exec(`UPDATE session_message SET data='{"model":{"id":"local"},"time":{"created":1002,"completed":2000},"finish":"stop","tokens":{"input":22,"output":3,"cache":{"read":5,"write":1}},"content":[{"type":"text","text":"duplicate"}]}' WHERE id='a';
		INSERT INTO session_part VALUES ('a','ses_test',2,'text','{"text":"second"}'), ('a','ses_test',0,'text','{"text":"first"}'), ('a','ses_test',1,'reasoning','{"text":"hidden"}');
		INSERT INTO session_message VALUES ('old','ses_test','assistant',9,2001,'{"content":[{"type":"tool","text":"hidden"},{"type":"text","text":"inline"}]}'),
		('err','ses_test','assistant',10,2002,'{"error":{"message":"quota","response":{"body":"private"}}}'),
		('idle','ses_test','idle',11,3000,'{"outcome":"failed"}');
		UPDATE session_v2 SET time_idle=3000;`)
	turns, cursor = OpenCodeTurns(path, "ses_test", true, cursor)
	if len(turns) != 3 || cursor != 10 || turns[0].Seq != 7 || turns[0].Text != "first\nsecond" || turns[0].Model != "local" || turns[0].Ts != "1970-01-01T00:00:01.002Z" || turns[0].Tokens != (NormTokens{22, 3, 5, 1}) || turns[1].Text != "inline" || turns[2].Role != "error" || turns[2].Text != "quota" {
		t.Fatalf("unexpected normalized turns: %+v / %d", turns, cursor)
	}
	if more, next := OpenCodeTurns(path, "ses_test", true, cursor); len(more) != 0 || next != cursor {
		t.Fatal("cursor replayed a turn", more, next)
	}
	ss = indexOpencode(path)
	if len(ss) != 1 || ss[0].TurnState != "stop" || !ss[0].Last.Equal(time.UnixMilli(2002)) || !ss[0].TurnAt.Equal(time.UnixMilli(3000)) {
		t.Fatalf("idle must end work without reordering: %+v", ss)
	}
	data, err := os.ReadFile(ss[0].File)
	if err != nil || strings.TrimSpace(string(data)) != "question\n\nfirst\nsecond\n\ninline\n\nRequest failed: quota" {
		t.Fatalf("text cache: %q %v", data, err)
	}
	exec(`INSERT INTO session_message VALUES
		('u2','ses_test','user',12,4000,'{"text":"retry"}'),
		('pending','ses_test','assistant',13,4001,'{"time":{"created":4001}}'),
		('failed','ses_test','idle',14,4002,'{"outcome":"failed","error":{"message":"capacity"}}');`)
	turns, cursor = OpenCodeTurns(path, "ses_test", true, cursor)
	if len(turns) != 2 || cursor != 14 || turns[1].Role != "error" || turns[1].Text != "capacity" {
		t.Fatalf("idle-only failure or replay: %+v / %d", turns, cursor)
	}
	trace := RecentTurnsWithTrace("opencode", "ses_test", "", path, true, 3)
	if len(trace) != 3 || trace[0].Role != "error" || trace[0].Text != "quota" || trace[1].Text != "retry" || trace[2].Role != "error" || trace[2].Text != "capacity" {
		t.Fatalf("trace lost failure: %+v", trace)
	}
	if ls := ReadLiveStatus("opencode", "ses_test", "", path); !ls.Empty() {
		t.Fatalf("idle after failure: %+v", ls)
	}
	ss = indexOpencode(path)
	if len(ss) != 1 || ss[0].TurnState != "stop" || ss[0].TurnAt.UnixMilli() != 4002 {
		t.Fatalf("failure did not stop work: %+v", ss)
	}
}

func TestOpenCodeV1MessageParts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "opencode.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT, time_created INT, data TEXT);
		CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT, session_id TEXT, time_created INT, data TEXT);
		INSERT INTO message VALUES ('u','x',1,'{"role":"user"}'), ('a','x',2,'{"role":"assistant","modelID":"v1","tokens":{"output":5}}');
		INSERT INTO part VALUES ('p1','u','x',1,'{"type":"text","text":"one"}'), ('p2','u','x',2,'{"type":"text","text":"injected","synthetic":true}'),
		('p3','a','x',4,'{"type":"text","text":"three"}'), ('p4','a','x',3,'{"type":"text","text":"two"}');`); err != nil {
		t.Fatal(err)
	}
	turns, cursor := OpenCodeTurns(path, "x", false, 0)
	if len(turns) != 2 || turns[0].Text != "one" || turns[1].Text != "two\nthree" || turns[1].Model != "v1" || turns[1].Tokens.Out != 5 || cursor != 2 {
		t.Fatalf("legacy turns: %+v / %d", turns, cursor)
	}
	if _, err := db.Exec(`INSERT INTO message VALUES
		('abort','x',5,'{"role":"assistant","error":{"name":"MessageAbortedError","data":{"message":"cancelled"}}}'),
		('failed','x',6,'{"role":"assistant","modelID":"v1","error":{"name":"APIError","data":{"message":"quota","responseBody":"private"}}}');
		INSERT INTO part VALUES ('p5','failed','x',6,'{"type":"text","text":"partial"}');`); err != nil {
		t.Fatal(err)
	}
	turns, cursor = OpenCodeTurns(path, "x", false, cursor)
	if len(turns) != 1 || turns[0].Role != "error" || turns[0].Text != "quota" || turns[0].Model != "v1" || cursor != 4 {
		t.Fatalf("failed message with parts: %+v / %d", turns, cursor)
	}
	trace := RecentTurnsWithTrace("opencode", "x", "", path, false, 2)
	if len(trace) != 2 || trace[0].Text != "partial" || trace[1].Role != "error" || trace[1].Text != "quota" {
		t.Fatalf("trace lost partial reply or error: %+v", trace)
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	file := ensureOpencodeSidecar(db, Session{Details: Details{ID: "x"}, Database: path}, time.Time{}, nil)
	data, err := os.ReadFile(file)
	if err != nil || strings.Contains(string(data), "private") || strings.Contains(string(data), "cancelled") || !strings.Contains(string(data), "Request failed: quota") {
		t.Fatalf("legacy preview: %q, %v", data, err)
	}
}
