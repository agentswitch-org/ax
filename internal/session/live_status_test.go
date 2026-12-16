package session

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadLiveStatusAcrossHarnesses(t *testing.T) {
	dir := t.TempDir()

	claudePath := filepath.Join(dir, "claude.jsonl")
	claudeData := `{"type":"user","timestamp":"2026-12-16T04:00:00Z","message":{"role":"user","content":"fix tests"}}
{"type":"assistant","timestamp":"2026-12-16T04:00:02Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"/work/media.go"}}]}}
{"type":"user","timestamp":"2026-12-16T04:00:03Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}}
{"type":"assistant","timestamp":"2026-12-16T04:00:04Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"t2","name":"Bash","input":{"command":"go test ./...","description":"Run Go tests"}}]}}
`
	if err := os.WriteFile(claudePath, []byte(claudeData), 0o600); err != nil {
		t.Fatal(err)
	}
	cs := ReadLiveStatus("claude", "c1", claudePath, "")
	if cs.Phase != "working" || cs.Tool != "Bash" || cs.Summary != "Run Go tests" || len(cs.Steps) != 2 {
		t.Fatalf("unexpected claude live status: %+v", cs)
	}
	if cs.Steps[0].Status != "done" || cs.Steps[1].Status != "in_progress" {
		t.Fatalf("unexpected claude steps: %+v", cs.Steps)
	}

	codexPath := filepath.Join(dir, "codex.jsonl")
	codexData := `{"timestamp":"2026-12-16T04:01:00Z","type":"event_msg","payload":{"type":"task_started"}}
{"timestamp":"2026-12-16T04:01:01Z","type":"event_msg","payload":{"type":"agent_reasoning","text":"**Checking pane focus logic**"}}
{"timestamp":"2026-12-16T04:01:02Z","type":"response_item","payload":{"type":"custom_tool_call","call_id":"call_1","name":"exec","input":"text((await tools.exec_command({cmd:\"git diff --stat\"})).output)"}}
`
	if err := os.WriteFile(codexPath, []byte(codexData), 0o600); err != nil {
		t.Fatal(err)
	}
	xs := ReadLiveStatus("codex", "x1", codexPath, "")
	if xs.Phase != "working" || xs.Tool != "exec" || xs.Summary != "Running: git diff --stat" {
		t.Fatalf("unexpected codex live status: %+v", xs)
	}

	if err := os.WriteFile(codexPath, []byte(codexData+`{"timestamp":"2026-12-16T04:01:10Z","type":"event_msg","payload":{"type":"task_complete"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if done := ReadLiveStatus("codex", "x1", codexPath, ""); !done.Empty() {
		t.Fatalf("expected empty codex live status after task_complete, got %+v", done)
	}

	piPath := filepath.Join(dir, "pi.jsonl")
	piData := `{"type":"message","timestamp":"2026-12-16T04:02:00Z","message":{"role":"user","content":"inspect auth"}}
{"type":"message","timestamp":"2026-12-16T04:02:02Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"**Reviewing auth routes**"},{"type":"toolCall","id":"p1","name":"read","arguments":{"path":"internal/serve/auth.go"}}]}}
`
	if err := os.WriteFile(piPath, []byte(piData), 0o600); err != nil {
		t.Fatal(err)
	}
	ps := ReadLiveStatus("pi", "p1", piPath, "")
	if ps.Phase != "working" || ps.Tool != "read" || ps.Summary != "Reading auth.go" {
		t.Fatalf("unexpected pi live status: %+v", ps)
	}

	agyPath := filepath.Join(dir, "agy.jsonl")
	agyData := `{"step_index":1,"type":"USER_INPUT","created_at":"2026-12-16T04:03:00Z","content":"check build"}
{"step_index":2,"type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-16T04:03:01Z","thinking":"Inspecting build","tool_calls":[{"name":"update_steps","args":{"steps":"[{\"title\":\"Inspect build\",\"status\":\"done\"},{\"title\":\"Run tests\",\"status\":\"in_progress\"}]"}},{"name":"run_command","args":{"CommandLine":"\"go test ./...\"","toolSummary":"\"Run unit tests\""}}]}
{"step_index":3,"type":"GENERIC","status":"DONE","created_at":"2026-12-16T04:03:02Z","content":"OK"}
`
	if err := os.WriteFile(agyPath, []byte(agyData), 0o600); err != nil {
		t.Fatal(err)
	}
	as := ReadLiveStatus("antigravity", "a1", agyPath, "")
	if as.Phase != "working" || as.Tool != "run_command" || as.Summary != "Run unit tests" || len(as.Steps) != 2 || as.Steps[1].Title != "Run tests" {
		t.Fatalf("unexpected agy live status: %+v", as)
	}
}
