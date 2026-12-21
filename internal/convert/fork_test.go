package convert

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

func TestPiForkToOMP(t *testing.T) {
	if !SupportsWrite("omp") {
		t.Fatal("OMP is missing from fork destinations")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	src := session.Session{Details: session.Details{ID: "original", Dir: filepath.Join(home, "one", "two"), Title: `a "quoted" title 日本語`}, File: filepath.Join(home, "source.jsonl")}
	const data = `{"type":"session","version":3,"id":"original"}
{"type":"message","id":"a","parentId":null,"message":{"role":"user","content":"old history"}}
{"type":"compaction","id":"b","parentId":"a","firstKeptEntryId":"a","summary":"superseded"}
{"type":"message","id":"c","parentId":"b","message":{"role":"assistant","content":[{"type":"toolCall","id":"inflight","name":"read","arguments":{}}]}}
{"type":"message","id":"d","parentId":"c","message":{"role":"user","content":"retained"}}
{"type":"compaction","id":"e","parentId":"d","firstKeptEntryId":"d","summary":"latest summary","tokensBefore":40000}
{"type":"message","id":"f","parentId":"e","message":{"role":"user","content":"other branch"}}
{"type":"message","id":"g","parentId":"e","message":{"role":"assistant","content":"recent reply"}}
`
	if err := os.WriteFile(src.File, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadForFork("pi", src)
	if err != nil {
		t.Fatal(err)
	}
	want := Compaction{FirstKept: 1, End: 2, Summary: "latest summary", TokensBefore: 40000}
	if c.Compaction == nil || *c.Compaction != want {
		t.Fatalf("wrong compaction after removing pending call: %+v", c.Compaction)
	}
	result, err := Write(c, targetHarness("omp", home), true)
	if err != nil {
		t.Fatal(err)
	}
	if result.Messages != 3 || result.ID == src.ID || filepath.Base(filepath.Dir(result.Path)) != "-one-two" {
		t.Fatalf("bad destination: %+v", result)
	}
	if id, ok := session.OMPHeader(result.Path); !ok || id != result.ID {
		t.Fatalf("not recognized as OMP: %q %t", id, ok)
	}
	raw, err := os.ReadFile(result.Path)
	if err != nil || bytes.IndexByte(raw, '\n') != 255 || bytes.Contains(raw, []byte("other branch")) || bytes.Contains(raw, []byte("superseded")) {
		t.Fatalf("invalid mutable title or branch: %v", err)
	}
	if got := session.ParseByFormat("omp", result.Path); got == nil || got.Title != src.Title || got.Dir != src.Dir {
		t.Fatalf("wrong OMP metadata: %+v", got)
	}
	// A native rename overwrites exactly the first line without moving the header.
	copy(raw, ompTitle(strings.Repeat("界", 100), time.Now().UTC()))
	if err := os.WriteFile(result.Path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	back, err := LoadForFork("omp", session.Session{File: result.Path})
	if err != nil || back.Compaction == nil || *back.Compaction != want || len(back.Messages) != 3 || back.Messages[0].Parts[0].Text != "old history" || back.Messages[2].Parts[0].Text != "recent reply" {
		t.Fatalf("reopening OMP: %+v, %v", back, err)
	}
	if got, err := os.ReadFile(src.File); err != nil || string(got) != data {
		t.Fatal("fork changed the source")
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
