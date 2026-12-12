package session

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
)

func TestContextMeasurements(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "log")
	write := func(path, data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(f, `{"type":"event_msg","payload":{"type":"token_count","info":{"model_context_window":10000,"last_token_usage":{"input_tokens":123,"total_tokens":150},"total_token_usage":{"input_tokens":90000}}}}`)
	s := parseCodex(f)
	if s.CtxTok != 150 || s.CtxWindow != 10000 {
		t.Fatal(s.Details)
	}
	id := "chat"
	d := filepath.Join(dir, "sessions", "project", id)
	if err := os.MkdirAll(d, 0700); err != nil {
		t.Fatal(err)
	}
	s = &Session{Details: Details{ID: id, Model: "fixture"}, File: filepath.Join(d, "updates.jsonl")}
	write(s.File, `{"method":"session/update","params":{"sessionId":"chat","_meta":{"requestTrimmedTokens":0,"totalTokens":124},"update":{"sessionUpdate":"tool_call"}}}`+"\n"+`{"method":"session/update","params":{"sessionId":"other","update":{"sessionUpdate":"usage_update","used":2,"size":9}}}`)
	readGrokTurnState(s)
	if s.CtxTok != 124 || s.CtxWindow != 0 {
		t.Fatal(s.Details)
	}
	write(filepath.Join(dir, "models_cache.json"), `{"models":{"fixture":{"info":{"context_window":256000}},"fixture-pro":{"info":{"context_window":2}}}}`)
	rows := []Session{*s}
	grokContextWindows(rows)
	if rows[0].CtxWindow != 256000 {
		t.Fatal(rows)
	}
	s.Model = "missing"
	h := config.Harness{ContextWindows: map[string]int{"missing": 32768}}
	if got := inStore(*s, h, config.Store{}); got.CtxWindow != 32768 {
		t.Fatal(got)
	}
	s.CtxWindow = 16384
	if got := inStore(*s, h, config.Store{}); got.CtxWindow != 16384 {
		t.Fatal("overrode native limit")
	}
}
