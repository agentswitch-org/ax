package session

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
)

func TestGrokFailedTurnInChatAndRead(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "example")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "updates.jsonl")
	const message = "API error (status 402 Payment Required): Grok Build usage balance exhausted"
	data := strings.Join([]string{
		`{"method":"session/update","params":{"sessionId":"example","update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"review"}}}}`,
		`{"method":"_x.ai/session/update","params":{"sessionId":"example","update":{"sessionUpdate":"retry_state","type":"failed","message":"` + message + `"}}}`,
		`{"method":"_x.ai/session/update","timestamp_us":1500000,"params":{"sessionId":"example","update":{"sessionUpdate":"turn_completed","stop_reason":"error","error":{"code":-32603,"message":"Internal error","data":{"message":"` + message + `","http_status":402,"body":"private"}},"agent_result":"private"}}}`,
		`{"method":"_x.ai/session/update","params":{"sessionId":"other","update":{"sessionUpdate":"turn_completed","stop_reason":"error","error":{"message":"private"}}}}`,
		`{"method":"_x.ai/session/update","params":{"sessionId":"example","update":{"sessionUpdate":"memory_dream_completed","result":"private"}}}`,
	}, "\n")
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	for _, turns := range [][]Turn{
		RecentTextForSession("grok", "example", path, 20, false),
		RecentTurnsWithTrace("grok", "example", path, "", false, 20),
	} {
		if len(turns) != 2 || turns[0].Role != "user" || turns[1].Role != "error" || turns[1].Text != message || turns[1].Time.UnixMicro() != 1500000 {
			t.Fatalf("want prompt and one visible failure: %+v", turns)
		}
	}
	turns, cursor := Turns("grok", path, 2)
	if cursor != 5 || len(turns) != 1 || turns[0].Seq != 3 || turns[0].Role != "error" || turns[0].Text != message || turns[0].Ts != "1970-01-01T00:00:01.5Z" {
		t.Fatal(turns, cursor)
	}
	if after, _ := Turns("grok", path, 3); len(after) != 0 {
		t.Fatal("replayed failure", after)
	}
}

func TestGrokCompletionOnlyReportsTerminalFailures(t *testing.T) {
	for _, tc := range []struct{ fields, want string }{
		{`"stop_reason":"end_turn","error":null,"agent_result":"private"`, ""},
		{`"stop_reason":"cancelled","error":{"message":"cancelled"}`, ""},
		{`"stop_reason":"error","error":{"message":"Timed out","data":{"body":"private"}}`, "Timed out"},
		{`"stop_reason":"error","error":"Sign in again"`, "Sign in again"},
		{`"stop_reason":"error","agent_result":"private"`, "Grok ended the turn with an unspecified error."},
	} {
		data := `{"method":"session/update","params":{"sessionId":"example","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"partial"}}}}` + "\n" +
			`{"method":"_x.ai/session/update","params":{"sessionId":"example","update":{"sessionUpdate":"turn_completed",` + tc.fields + `}}}`
		turns := readGrokTrace(strings.NewReader(data), "", "example")
		if len(turns) == 0 || turns[0].Text != "partial" || (tc.want == "" && len(turns) != 1) || (tc.want != "" && (len(turns) != 2 || turns[1].Text != tc.want)) {
			t.Errorf("%s: %+v", tc.fields, turns)
		}
	}
}

func TestGrokIndexTranscriptAndUsage(t *testing.T) {
	const id = "11111111-2222-4333-8444-555555555555"
	root := t.TempDir()
	t.Setenv("GROK_HOME", root)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := filepath.Join(root, "sessions", "group", id)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(file, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, file), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("summary.json", fmt.Sprintf(`{"info":{"id":%q,"cwd":"/project"},"generated_title":"Build a shelf","current_model_id":"grok-fixture","reasoning_effort":"high","context_window":500000,"created_at":"2026-12-01T00:00:00Z","last_active_at":"2026-12-01T00:05:00Z"}`, id))
	row := func(method, kind, text string) string {
		return fmt.Sprintf(`{"method":%q,"timestamp_us":1500000,"params":{"sessionId":%q,"update":{"sessionUpdate":%q,"content":{"type":"text","text":%q}}}}`, method, id, kind, text)
	}
	write("updates.jsonl", strings.Join([]string{row("session/update", "user_message_chunk", "hi"), row("session/update", "agent_thought_chunk", "not public"), row("session/update", "agent_message_chunk", "hello"), row("session/update", "agent_message_chunk", " there"), row("_x.ai/session/update", "turn_completed", "")}, "\n"))
	write("chat_history.jsonl", `{"type":"system","content":"not public"}`)
	cfg := config.Default()
	config.ResolveStores(&cfg, nil)
	var h config.Harness
	for _, c := range cfg.Harnesses {
		if c.Format == "grok" {
			h = c
		}
	}
	// Only the fixture store is in scope (do not consult a real user's home).
	if len(h.Stores) == 0 || h.Stores[0].Source != "env:GROK_HOME" {
		t.Fatal(h)
	}
	h.Stores = h.Stores[:1]
	cfg.Harnesses = []config.Harness{h}
	check := func() Session {
		t.Helper()
		ss := Index(cfg)
		if len(ss) != 1 || ss[0].ID != id {
			t.Fatal(ss)
		}
		return ss[0]
	}
	s := check()
	if s.TurnState != "stop" || s.TurnAt.UnixMicro() != 1500000 || s.Title != "Build a shelf" || s.Dir != "/project" || s.Model != "grok-fixture" || s.Effort != "high" || s.CtxWindow != 500000 || s.Last.Sub(s.Created) != 5*time.Minute || !s.UsageIncomplete {
		t.Fatal(s)
	}
	if k, v := h.TranscriptEnv(s.File); k != "GROK_HOME" || v != root {
		t.Fatal(k, v)
	}
	write("usage.json", fmt.Sprintf(`{"sessionId":%q,"session":{"inputTokens":50,"outputTokens":9,"cachedReadTokens":20,"cacheCreationTokens":2,"costUsdTicks":1250000000}}`, id))
	s = check()
	if s.InTok != 28 || s.OutTok != 9 || s.CacheReadT != 20 || s.CacheWriteT != 2 || s.UsageIncomplete || !s.HasCost || s.Cost != 0.125 {
		t.Fatal(s)
	}
	waitSessionSettle()
	_ = check()
	usagePath := filepath.Join(dir, "usage.json")
	usageInfo, err := os.Stat(usagePath)
	if err != nil {
		t.Fatal(err)
	}
	write("usage.json", fmt.Sprintf(`{"sessionId":%q,"session":{"inputTokens":50,"outputTokens":7,"cachedReadTokens":20,"cacheCreationTokens":2,"costUsdTicks":1250000000}}`, id))
	if err := os.Chtimes(usagePath, usageInfo.ModTime(), usageInfo.ModTime()); err != nil {
		t.Fatal(err)
	}
	waitSessionSettle()
	resetIndexCache()
	if fresh := check(); fresh.OutTok != 7 {
		t.Fatal("same-size same-mtime usage edit missed", fresh)
	}
	turns, cursor := Turns("grok", s.File, 0)
	if len(turns) != 2 || cursor != 5 || turns[0].Role != "user" || turns[1].Text != "hello there" || turns[1].Seq != 4 {
		t.Fatal(turns, cursor)
	}
	after, next := Turns("grok", s.File, 3)
	if len(after) != 1 || after[0].Text != " there" || next != 5 {
		t.Fatal(after, next)
	}
	if text := FullText("grok", s.File); !strings.Contains(text, "hello there") || strings.Contains(text, "not public") {
		t.Fatal(text)
	}
	write("updates.jsonl", row("session/update", "user_message_chunk", "next turn"))
	stamp := time.Now().Add(time.Minute)
	if err := os.Chtimes(s.File, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if fresh := check(); fresh.TurnState != "working" {
		t.Fatal("cached completed turn after user replied", fresh)
	}
	const child = "22222222-2222-4333-8444-555555555555"
	linkDir := filepath.Join(dir, "subagents", child)
	if err := os.MkdirAll(linkDir, 0700); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join("subagents", child, "meta.json"), fmt.Sprintf(`{"parent_session_id":%q,"child_session_id":%q}`, id, child))
	fork := s
	fork.ID = child
	fork.File = filepath.Join(root, "sessions", "elsewhere", child, "updates.jsonl")
	rows := []Session{s, fork}
	markGrokSubagents(rows)
	if rows[0].Subagent || !rows[1].Subagent || rows[1].Parent != id {
		t.Fatal(rows)
	}
	write("summary.json", `{"info":{"id":"some title","cwd":"/project"}}`)
	if got := Index(cfg); len(got) != 0 {
		t.Fatal("accepted a title as a resume ID", got)
	}
}
