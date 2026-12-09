package session

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestParseClaudeDedupesUsage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	line := `{"type":"assistant","message":{"id":%q,"model":"claude-opus-4-8","usage":{"input_tokens":%d,"output_tokens":%d,"cache_read_input_tokens":%d,"cache_creation_input_tokens":%d}}}` + "\n"
	content := ""
	for i := 0; i < 3; i++ {
		content += fmt.Sprintf(line, "a", 100, 10, 2000, 50)
	}
	content += fmt.Sprintf(line, "b", 5, 3, 4000, 20)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	s := ParseByFormat("claude", path)
	if s == nil {
		t.Fatal("nil session")
	}

	if s.InTok != 105 || s.OutTok != 13 || s.CacheReadT != 6000 || s.CacheWriteT != 70 {
		t.Fatalf("deduped totals wrong: in=%d out=%d cr=%d cw=%d (want 105/13/6000/70)",
			s.InTok, s.OutTok, s.CacheReadT, s.CacheWriteT)
	}
	if s.CtxTok != 4025 {
		t.Fatalf("ctxTok=%d want 4025", s.CtxTok)
	}
}

func TestParseClaudeSkipsSyntheticModel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	content := `{"type":"assistant","message":{"id":"a","model":"claude-opus-4-8","usage":{}}}` + "\n" +
		`{"type":"assistant","message":{"id":"b","model":"<synthetic>","usage":{}}}` + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	s := ParseByFormat("claude", path)
	if s == nil {
		t.Fatal("nil session")
	}
	if s.Model != "claude-opus-4-8" {
		t.Fatalf("model=%q, want the last real model", s.Model)
	}

	only := filepath.Join(t.TempDir(), "o.jsonl")
	os.WriteFile(only, []byte(`{"type":"assistant","message":{"id":"a","model":"<synthetic>","usage":{}}}`+"\n"), 0o600)
	if s := ParseByFormat("claude", only); s == nil || s.Model != "" {
		t.Fatalf("synthetic-only model=%q, want empty", s.Model)
	}
}
