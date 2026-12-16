package convert

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestLoadForForkSanitizesInFlightToolCallsAndRoundTripsIR(t *testing.T) {
	dir := t.TempDir()
	claudeFile := filepath.Join(dir, "live.jsonl")
	raw := `{"type":"user","uuid":"u1","timestamp":"2026-12-16T05:00:00Z","cwd":"` + filepath.ToSlash(dir) + `","message":{"role":"user","content":"run tests"}}
{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-12-16T05:00:01Z","message":{"role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"Running tests now."},{"type":"tool_use","id":"call_1","name":"Bash","input":{"command":"go test ./..."}}]}}
`
	if err := os.WriteFile(claudeFile, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	src := session.Session{
		Details: session.Details{ID: "live", Harness: "claude", Dir: dir},
		Format:  "claude",
		File:    claudeFile,
	}
	if _, err := Load("claude", src); err == nil {
		t.Fatalf("expected strict Load to reject unresolved tool call")
	}
	conv, err := LoadForFork("claude", src)
	if err != nil {
		t.Fatalf("LoadForFork failed: %v", err)
	}
	if len(conv.Messages) != 2 {
		t.Fatalf("expected 2 sanitized messages, got %d: %+v", len(conv.Messages), conv.Messages)
	}
	if conv.Notes["incomplete in-flight tool call omitted in fork"] != 1 {
		t.Fatalf("expected in-flight tool note, got %+v", conv.Notes)
	}

	irBytes, err := json.Marshal(conv)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Conversation
	if err := json.Unmarshal(irBytes, &decoded); err != nil {
		t.Fatal(err)
	}

	codexStore := filepath.Join(dir, "codex-store")
	dst := config.Harness{
		Name:   "codex",
		Format: "codex",
		Glob:   config.StringList{filepath.Join(codexStore, "sessions", "*", "*", "*", "rollout-*.jsonl")},
	}
	res, err := Write(decoded, dst, true)
	if err != nil {
		t.Fatalf("Write codex fork failed: %v", err)
	}
	if res.ID == "" || res.Messages != 2 {
		t.Fatalf("unexpected codex write result: %+v", res)
	}
	if _, err := os.Stat(res.Path); err != nil {
		t.Fatalf("expected written codex transcript at %s: %v", res.Path, err)
	}
}

func TestLoadForForkReadsGrokTurns(t *testing.T) {
	const id = "11111111-2222-4333-8444-555555555555"
	dir := t.TempDir()
	sessDir := filepath.Join(dir, id)
	if err := os.MkdirAll(sessDir, 0o700); err != nil {
		t.Fatal(err)
	}
	updates := filepath.Join(sessDir, "updates.jsonl")
	raw := `{"method":"session/update","timestamp_us":1765860000000000,"params":{"sessionId":"` + id + `","update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"hello grok"}}}}
{"method":"session/update","timestamp_us":1765860002000000,"params":{"sessionId":"` + id + `","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hello back"}}}}
`
	if err := os.WriteFile(updates, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	src := session.Session{
		Details: session.Details{ID: id, Harness: "grok", Dir: dir},
		Format:  "grok",
		File:    updates,
	}
	conv, err := LoadForFork("grok", src)
	if err != nil {
		t.Fatalf("LoadForFork grok failed: %v", err)
	}
	if len(conv.Messages) != 2 || conv.Messages[0].Role != "user" || conv.Messages[1].Role != "assistant" {
		t.Fatalf("unexpected grok messages: %+v", conv.Messages)
	}
}
