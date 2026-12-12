package session

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCodexTokenCountClearsCachedInputAndKeepsMissingInfo(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	records := `{"type":"event_msg","timestamp":"2026-12-07T12:00:00Z","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":40,"output_tokens":5},"last_token_usage":{"input_tokens":12}}}}
{"type":"event_msg","timestamp":"2026-12-07T12:00:01Z","payload":{"type":"token_count"}}
`
	if err := os.WriteFile(path, []byte(records), 0o600); err != nil {
		t.Fatal(err)
	}
	s := ParseByFormat("codex", path)
	if s == nil || s.InTok != 60 || s.CacheReadT != 40 || s.OutTok != 5 || s.CtxTok != 12 {
		t.Fatalf("missing info cleared token totals: %+v", s)
	}
	cached := records + `{"type":"event_msg","timestamp":"2026-12-07T12:00:02Z","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":80,"cached_input_tokens":80,"output_tokens":9},"last_token_usage":{"input_tokens":80}}}}` + "\n"
	if err := os.WriteFile(path, []byte(cached), 0o600); err != nil {
		t.Fatal(err)
	}
	s = ParseByFormat("codex", path)
	if s == nil || s.InTok != 0 || s.CacheReadT != 80 || s.OutTok != 9 || s.CtxTok != 80 {
		t.Fatalf("all-cached total did not replace stale input: %+v", s)
	}
}
