package session

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
)

const antigravityTranscript = `{"step_index":0,"type":"USER_INPUT","created_at":"2026-01-02T03:04:05Z","content":"Find the Unicode λ marker"}
{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-01-02T03:04:06Z","model":"gemini-test","input_tokens":20,"cache_read_tokens":100,"output_tokens":10,"content":"Found the λ marker"}
{"step_index":2,"type":"GENERIC","created_at":"2026-01-02T03:04:07Z","content":"tool output"}
{"step_index":3,"type":"PLANNER_RESPONSE","status":"ERROR","created_at":"2026-01-02T03:04:08Z","model":"gemini-test","input_tokens":30,"cache_read_tokens":120,"output_tokens":5,"content":"Interrupted response"}
`

func antigravityFixture(t testing.TB) (config.Config, *sql.DB, string) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := filepath.Join(t.TempDir(), "store # with spaces")
	file := filepath.Join(root, "brain", "parent", ".system_generated", "logs", "transcript_full.jsonl")
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(antigravityTranscript), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "conversation_summaries.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE conversation_summaries (
		conversation_id TEXT PRIMARY KEY, title TEXT, preview TEXT, workspace_uris TEXT,
		last_modified_time DATETIME, parent_conversation_id TEXT);
		INSERT INTO conversation_summaries VALUES
		('parent', 'Saved title', 'preview', '["file:///work/project%20with%20spaces"]', '2026-01-02 03:04:09.123456+00:00', ''),
		('child', '', 'Child preview', '[]', '2026-01-02T03:04:10Z', 'parent'),
		('grandchild', '', '', '[]', '2026-01-02T03:04:11Z', 'child'),
		('empty', '', '', '[]', '0001-01-01 00:00:00+00:00', ''),
		('../escape', '', '', '[]', '2026-01-02T03:04:11Z', '');`); err != nil {
		t.Fatal(err)
	}
	return config.Config{Harnesses: []config.Harness{{Name: "antigravity", Format: "antigravity", DB: config.StringList{path}}}}, db, file
}

func TestAntigravityDelegationRequiresNesting(t *testing.T) {
	cfg, db, _ := antigravityFixture(t)
	if _, err := db.Exec(`ALTER TABLE conversation_summaries ADD COLUMN nesting_depth INTEGER DEFAULT 0;
		UPDATE conversation_summaries SET nesting_depth=1 WHERE conversation_id='child';
		UPDATE conversation_summaries SET nesting_depth=2 WHERE conversation_id='grandchild';
		UPDATE conversation_summaries SET parent_conversation_id='parent' WHERE conversation_id='empty';`); err != nil {
		t.Fatal(err)
	}
	got := Index(cfg)
	if len(got) != 4 {
		t.Fatalf("sessions lost: %+v", got)
	}
	for _, s := range got {
		if s.Subagent != (s.ID == "child" || s.ID == "grandchild") {
			t.Fatalf("parent alone was treated as delegation: %+v", s)
		}
	}
}

func TestAntigravityIndexAndCache(t *testing.T) {
	cfg, db, file := antigravityFixture(t)
	check := func(title string) {
		t.Helper()
		got := Index(cfg)
		if len(got) != 4 {
			t.Fatalf("sessions = %+v", got)
		}
		byID := map[string]Session{}
		for _, s := range got {
			byID[s.ID] = s
		}
		s := byID["parent"]
		if s.Harness != "antigravity" || s.Title != title || s.Dir != filepath.FromSlash("/work/project with spaces") || s.File != file || s.Model != "gemini-test" {
			t.Fatalf("metadata lost: %+v", s)
		}
		if s.InTok != 50 || s.OutTok != 15 || s.CacheReadT != 220 || s.CtxTok != 150 || s.HasCost {
			t.Fatalf("usage = %+v", s)
		}
		if s.Last.Format(time.RFC3339Nano) != "2026-01-02T03:04:08Z" || s.Created.Format(time.RFC3339) != "2026-01-02T03:04:05Z" {
			t.Fatalf("timestamps = %v, %v", s.Last, s.Created)
		}
		if byID["child"].Last.Format(time.RFC3339) != "2026-01-02T03:04:10Z" {
			t.Fatalf("summary fallback lost: %v", byID["child"].Last)
		}
		if byID["child"].Dir != s.Dir || byID["grandchild"].Dir != s.Dir || byID["child"].Title != "Child preview" {
			t.Fatalf("child metadata = %+v", got)
		}
		if e := byID["empty"]; e.File != "" || !e.Last.IsZero() || e.Model != "" || e.HasCost {
			t.Fatalf("unknown metadata invented: %+v", e)
		}
	}
	check("Saved title")
	check("Saved title")
	if _, err := db.Exec("UPDATE conversation_summaries SET title='Renamed' WHERE conversation_id='parent'"); err != nil {
		t.Fatal(err)
	}
	check("Renamed")
	cache := loadIndexCache()
	if len(cache) != 1 || cache[file].Sess.Title != "Find the Unicode λ marker" {
		t.Fatalf("summary polluted transcript cache: %+v", cache)
	}
	if err := os.WriteFile(file, []byte(antigravityTranscript+`{"type":"USER_INPUT","created_at":"2026-01-03T00:00:00Z","content":"new prompt"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, s := range Index(cfg) {
		if s.ID == "parent" && s.Last.Format(time.RFC3339) != "2026-01-03T00:00:00Z" {
			t.Fatalf("fresh transcript hidden by stale summary: %+v", s)
		}
	}
}

func TestAntigravityRelativeDatabase(t *testing.T) {
	cfg, _, _ := antigravityFixture(t)
	path := cfg.Harnesses[0].DB[0]
	t.Chdir(filepath.Dir(path))
	cfg.Harnesses[0].DB[0] = filepath.Base(path)
	if got := Index(cfg); len(got) != 4 {
		t.Fatalf("relative store indexed %d sessions", len(got))
	}
}

func TestIndexMetadataAnnotatesNativeSessionsOnly(t *testing.T) {
	cfg, _, _ := antigravityFixture(t)
	for _, id := range []string{"child", "retired-worker"} {
		if err := meta.Save(id, meta.Meta{Name: "Renamed", Group: "saved-group"}); err != nil {
			t.Fatal(err)
		}
	}
	got := Index(cfg)
	if len(got) != 4 {
		t.Fatalf("metadata created a session: %+v", got)
	}
	for _, s := range got {
		if s.ID == "child" && (s.Parent != "parent" || s.Name != "Renamed" || s.Group != "saved-group") {
			t.Fatalf("native parent or annotations lost: %+v", s)
		}
	}
}

func TestAntigravityTurnsAndFallback(t *testing.T) {
	cfg, _, file := antigravityFixture(t)
	turns, cursor := Turns("antigravity", file, 0)
	if cursor != 4 || len(turns) != 3 || turns[0].Role != "user" || turns[1].Role != "assistant" || turns[2].Seq != 4 || turns[2].Text != "Interrupted response" || turns[1].Tokens.CacheRead != 100 {
		t.Fatalf("turns = %+v, cursor = %d", turns, cursor)
	}
	if tail, end := Turns("antigravity", file, 2); len(tail) != 1 || end != cursor {
		t.Fatalf("incremental read = %+v, cursor = %d", tail, end)
	}
	if text := FullText("antigravity", file); !strings.Contains(text, "λ marker") || strings.Contains(text, "tool output") {
		t.Fatalf("search text = %q", text)
	}
	if recent := RecentText("antigravity", file, 1); len(recent) != 1 || recent[0].Text != "Interrupted response" || recent[0].Time.IsZero() {
		t.Fatalf("preview = %+v", recent)
	}
	fallback := filepath.Join(filepath.Dir(file), "transcript.jsonl")
	if err := os.Rename(file, fallback); err != nil {
		t.Fatal(err)
	}
	for _, s := range Index(cfg) {
		if s.ID == "parent" && s.File != fallback {
			t.Fatalf("fallback log missing: %+v", s)
		}
	}
}

func TestAntigravityNativeRequestAndStatus(t *testing.T) {
	cfg, db, file := antigravityFixture(t)
	const request = "one λ\ntwo\n</USER_REQUEST>\nthree"
	const wrapped = "<USER_REQUEST>\n" + request + "\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\neditor state\n</ADDITIONAL_METADATA>\n<USER_SETTINGS_CHANGE>internal</USER_SETTINGS_CHANGE>"
	record := antigravityRecord{Source: "USER_EXPLICIT", Type: "USER_INPUT", CreatedAt: "2026-01-02T03:04:05Z", Content: wrapped}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, append(data, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`ALTER TABLE conversation_summaries ADD COLUMN status TEXT;
		UPDATE conversation_summaries SET title='', status='CASCADE_RUN_STATUS_RUNNING' WHERE conversation_id='parent'`); err != nil {
		t.Fatal(err)
	}
	parent := func() Session {
		for _, s := range Index(cfg) {
			if s.ID == "parent" {
				return s
			}
		}
		t.Fatal("no parent")
		return Session{}
	}
	if s := parent(); s.Title != request || s.TurnState != "working" || !s.TurnAt.Equal(s.Last) {
		t.Fatalf("native user turn = %+v", s)
	}
	if got, cursor := Turns("antigravity", file, 0); cursor != 1 || len(got) != 1 || got[0].Text != request {
		t.Fatalf("turns = %+v, cursor = %d", got, cursor)
	}
	if text := FullText("antigravity", file); strings.Contains(text, "editor state") || !strings.Contains(text, "one λ") {
		t.Fatalf("search text = %q", text)
	}
	if _, err := db.Exec(`UPDATE conversation_summaries SET status='CASCADE_RUN_STATUS_IDLE' WHERE conversation_id='parent'`); err != nil {
		t.Fatal(err)
	}
	if s := parent(); s.TurnState != "stop" || !s.TurnAt.After(s.Last) {
		t.Fatalf("cached transcript masked turn completion: %+v", s)
	}
	if _, err := db.Exec(`UPDATE conversation_summaries SET last_modified_time='2026-01-01T00:00:00Z' WHERE conversation_id='parent'`); err != nil {
		t.Fatal(err)
	}
	if s := parent(); s.TurnState != "" {
		t.Fatalf("stale idle summary masked a newer prompt: %+v", s)
	}
	for _, r := range []antigravityRecord{
		{Type: "USER_INPUT", Content: wrapped},
		{Type: "PLANNER_RESPONSE", Source: "MODEL", Content: wrapped},
		{Type: "USER_INPUT", Source: "USER_EXPLICIT", Content: "<USER_REQUEST>\nliteral\n</USER_REQUEST>"},
	} {
		if got := r.turn().Text; got != r.Content {
			t.Fatalf("literal content changed to %q", got)
		}
	}
}

func TestAntigravityWorkspace(t *testing.T) {
	for raw, want := range map[string]string{
		`["file:///work/λ%20project"]`:        "/work/λ project",
		`["file:///C%3A/Users/example/repo"]`: "C:/Users/example/repo",
		`["file://localhost/work/repo"]`:      "/work/repo",
		`["https://example.invalid/repo"]`:    "",
		`["file://remote.invalid/work"]`:      "",
		`[]`:                                  "",
		`invalid`:                             "",
	} {
		if got := antigravityWorkspace(raw); got != filepath.FromSlash(want) {
			t.Errorf("workspace(%q) = %q, want %q", raw, got, want)
		}
	}
}

func BenchmarkAntigravityIndexWarm(b *testing.B) {
	b.Setenv("XDG_STATE_HOME", b.TempDir())
	root := b.TempDir()
	path := filepath.Join(root, "conversation_summaries.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE conversation_summaries (conversation_id TEXT, title TEXT, preview TEXT, workspace_uris TEXT, last_modified_time DATETIME, parent_conversation_id TEXT)`); err != nil {
		b.Fatal(err)
	}
	for i := range 100 {
		id := strings.Repeat("a", 8) + time.Unix(int64(i), 0).Format("150405")
		file := filepath.Join(root, "brain", id, ".system_generated", "logs", "transcript_full.jsonl")
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(antigravityTranscript), 0600); err != nil {
			b.Fatal(err)
		}
		workspace, _ := json.Marshal([]string{"file:///work/project"})
		if _, err := db.Exec("INSERT INTO conversation_summaries VALUES (?, '', '', ?, '2026-01-02T03:04:09Z', '')", id, string(workspace)); err != nil {
			b.Fatal(err)
		}
	}
	cfg := config.Config{Harnesses: []config.Harness{{Name: "antigravity", Format: "antigravity", DB: config.StringList{path}}}}
	Index(cfg)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if got := Index(cfg); len(got) != 100 {
			b.Fatalf("indexed %d sessions", len(got))
		}
	}
}

func TestAntigravityDirectoryInheritance(t *testing.T) {
	cfg, db, _ := antigravityFixture(t)
	if _, err := db.Exec(`INSERT INTO conversation_summaries VALUES
 ('override', '', '', '["file:///work/override"]', '2026-01-04T00:00:00Z', 'parent'),
 ('override-child', '', '', '[]', '2026-01-05T00:00:00Z', 'override'),
 ('orphan', '', '', '[]', '2026-01-05T00:00:00Z', 'missing'),
 ('self', '', '', '[]', '2026-01-05T00:00:00Z', 'self'),
 ('cycle-a', '', '', '[]', '2026-01-04T00:00:00Z', 'cycle-b'),
 ('cycle-b', '', '', '[]', '2026-01-05T00:00:00Z', 'cycle-a'),
 ('anchored-a', '', '', '["file:///work/anchor"]', '2026-01-04T00:00:00Z', 'anchored-b'),
 ('anchored-b', '', '', '[]', '2026-01-05T00:00:00Z', 'anchored-a');`); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"parent": "/work/project with spaces", "child": "/work/project with spaces", "grandchild": "/work/project with spaces",
		"override": "/work/override", "override-child": "/work/override", "orphan": "", "self": "",
		"cycle-a": "", "cycle-b": "", "anchored-a": "/work/anchor", "anchored-b": "/work/anchor", "empty": "",
	}
	for _, s := range indexAntigravity(cfg.Harnesses[0].DB[0], func(string) *Session { return nil }) {
		dir, ok := want[s.ID]
		if !ok || s.Dir != filepath.FromSlash(dir) {
			t.Errorf("session %q directory = %q, want %q (known=%v)", s.ID, s.Dir, dir, ok)
		}
		delete(want, s.ID)
	}
	if len(want) > 0 {
		t.Fatalf("sessions missing: %v", want)
	}
}

func TestAntigravityModelEffortExtraction(t *testing.T) {
	f := filepath.Join(t.TempDir(), "transcript_full.jsonl")
	raw := `{"step_index":0,"type":"USER_INPUT","created_at":"2026-12-15T01:00:00Z","content":"hi"}
{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-15T01:00:01Z","model":"gemini-4-neon-xhigh","input_tokens":10000,"cache_read_tokens":500000,"output_tokens":200,"content":"hello"}
`
	if err := os.WriteFile(f, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	s := parseAntigravity(f)
	if s == nil {
		t.Fatal("parseAntigravity returned nil")
	}
	if s.Model != "gemini-4-neon-xhigh" || s.Effort != "xhigh" || s.CtxTok != 510000 {
		t.Fatalf("parsed antigravity = (model=%q effort=%q ctx=%d), want (gemini-4-neon-xhigh, xhigh, 510000)", s.Model, s.Effort, s.CtxTok)
	}
}

func BenchmarkAntigravityIndexNested(b *testing.B) {
	for _, n := range []int{100, 1000, 5000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			cfg, db, _ := antigravityFixture(b)
			tx, err := db.Begin()
			if err != nil {
				b.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := tx.Exec("DELETE FROM conversation_summaries"); err != nil {
				b.Fatal(err)
			}
			insert, err := tx.Prepare("INSERT INTO conversation_summaries VALUES (?, '', '', ?, ?, ?)")
			if err != nil {
				b.Fatal(err)
			}
			defer insert.Close()
			for i := range n {
				workspace := "[]"
				if i == 0 {
					workspace = `["file:///work/project"]`
				}
				modified := time.Unix(int64(i), 0).UTC().Format(time.RFC3339)
				if _, err := insert.Exec(fmt.Sprint(i), workspace, modified, fmt.Sprint(i-1)); err != nil {
					b.Fatal(err)
				}
			}
			if err := tx.Commit(); err != nil {
				b.Fatal(err)
			}
			path := cfg.Harnesses[0].DB[0]
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				sessions := indexAntigravity(path, func(string) *Session { return nil })
				if len(sessions) != n || sessions[0].Dir != filepath.FromSlash("/work/project") {
					b.Fatal("nested session directory missing")
				}
			}
		})
	}
}
