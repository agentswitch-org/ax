package session

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRecentTurnsWithTraceAllHarnesses(t *testing.T) {
	dir := t.TempDir()

	t.Run("antigravity", func(t *testing.T) {
		p := filepath.Join(dir, "agy.jsonl")
		data := strings.Join([]string{
			`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-16T05:00:00Z","content":"<USER_REQUEST>\nfix the race\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nmeta\n</ADDITIONAL_METADATA>"}`,
			`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-16T05:00:01Z","model":"gemini-4-neon-xhigh","input_tokens":1200,"output_tokens":340,"cache_read_tokens":400,"thinking":"First paragraph of deep reasoning.\n\nSecond paragraph checking mutex ownership.","tool_calls":[{"name":"update_steps","args":{"steps":"[{\"title\":\"Inspect lock\",\"status\":\"done\"},{\"title\":\"Run tests\",\"status\":\"in_progress\"}]"}},{"name":"run_command","args":{"CommandLine":"\"go test -race ./...\"","toolSummary":"\"Run race tests\""}},{"name":"edit_file","args":{"Path":"\"/work/a.go\"","Target":"\"oldVal\"","Replacement":"\"newVal\""}}]}`,
			`{"step_index":2,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-16T05:00:02Z","content":"Created At: 2026-12-16T05:00:02Z\nCompleted At: 2026-12-16T05:00:02Z\nOK"}`,
			`{"step_index":3,"source":"MODEL","type":"GENERIC","status":"DONE","exit_code":1,"created_at":"2026-12-16T05:00:02Z","content":"Created At: 2026-12-16T05:00:02Z\nCompleted At: 2026-12-16T05:00:05Z\nFAIL: race detected"}`,
			`{"step_index":4,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-16T05:00:06Z","content":"Created At: 2026-12-16T05:00:06Z\nCompleted At: 2026-12-16T05:00:07Z\nMade 1 replacement"}`,
			`{"step_index":5,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-16T05:00:08Z","model":"gemini-4-neon-xhigh","input_tokens":1500,"output_tokens":90,"content":"Fixed the mutex lock."} `,
		}, "\n")
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		turns := RecentTurnsWithTrace("antigravity", "a1", p, "", false, 20)
		if len(turns) != 3 {
			t.Fatalf("want 3 turns (user, trace, assistant), got %d: %+v", len(turns), turns)
		}
		if turns[0].Role != "user" || turns[0].Text != "fix the race" {
			t.Fatalf("unexpected user turn: %+v", turns[0])
		}
		if turns[1].Role != "trace" || len(turns[1].Trace) != 4 {
			t.Fatalf("unexpected trace turn: %+v", turns[1])
		}
		tr := turns[1].Trace
		if tr[0].Kind != "thought" || !strings.Contains(tr[0].Text, "Second paragraph checking mutex ownership.") {
			t.Fatalf("unexpected thought: %+v", tr[0])
		}
		if tr[1].Kind != "plan" || len(tr[1].Steps) != 2 || tr[1].Steps[0].Status != "done" {
			t.Fatalf("unexpected plan: %+v", tr[1])
		}
		if tr[2].Kind != "tool" || tr[2].Category != "cmd" || tr[2].Status != "error" || tr[2].Duration != 3000 || !strings.Contains(tr[2].Input, "$ go test -race ./...") || tr[2].Output != "FAIL: race detected" {
			t.Fatalf("unexpected cmd tool: %+v", tr[2])
		}
		if tr[3].Category != "edit" || tr[3].Status != "done" || !strings.Contains(tr[3].Input, "- oldVal") || !strings.Contains(tr[3].Input, "+ newVal") {
			t.Fatalf("unexpected edit tool: %+v", tr[3])
		}
		if turns[2].Role != "assistant" || turns[2].Text != "Fixed the mutex lock." || turns[2].Model != "gemini-4-neon-xhigh" || turns[2].Tokens == nil || turns[2].Tokens.Out != 90 {
			t.Fatalf("unexpected assistant turn: %+v", turns[2])
		}
	})

	t.Run("claude", func(t *testing.T) {
		p := filepath.Join(dir, "claude.jsonl")
		data := strings.Join([]string{
			`{"type":"user","timestamp":"2026-12-16T05:01:00Z","message":{"role":"user","content":"audit auth"}}`,
			`{"type":"assistant","timestamp":"2026-12-16T05:01:01Z","message":{"role":"assistant","model":"claude-sonnet-4","usage":{"input_tokens":500,"output_tokens":120},"content":[{"type":"thinking","thinking":"Inspecting JWT verification path.\nChecking expiry checks."},{"type":"tool_use","id":"tu1","name":"TodoWrite","input":{"todos":[{"content":"Check auth","status":"in_progress"}]}},{"type":"tool_use","id":"tu2","name":"Bash","input":{"command":"rg verifyToken","description":"Search token checks"}}]}}`,
			`{"type":"user","timestamp":"2026-12-16T05:01:03Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu2","content":"auth.go:42: func verifyToken","is_error":false}]}}`,
			`{"type":"assistant","timestamp":"2026-12-16T05:01:05Z","message":{"role":"assistant","model":"claude-sonnet-4","content":[{"type":"text","text":"All token checks pass."}]}}`,
		}, "\n")
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		turns := RecentTurnsWithTrace("claude", "c1", p, "", false, 20)
		if len(turns) != 3 || turns[1].Role != "trace" || len(turns[1].Trace) != 3 {
			t.Fatalf("unexpected claude trace turns: %+v", turns)
		}
		if turns[1].Trace[0].Kind != "thought" || !strings.Contains(turns[1].Trace[0].Text, "Checking expiry checks.") {
			t.Fatalf("unexpected claude thought: %+v", turns[1].Trace[0])
		}
		if turns[1].Trace[1].Kind != "plan" || len(turns[1].Trace[1].Steps) != 1 {
			t.Fatalf("unexpected claude plan: %+v", turns[1].Trace[1])
		}
		cmd := turns[1].Trace[2]
		if cmd.Output != "auth.go:42: func verifyToken" || cmd.Status != "done" || cmd.Duration != 2000 {
			t.Fatalf("unexpected claude cmd pairing: %+v", cmd)
		}
	})

	t.Run("codex", func(t *testing.T) {
		p := filepath.Join(dir, "codex.jsonl")
		data := strings.Join([]string{
			`{"timestamp":"2026-12-16T05:02:00Z","type":"turn_context","payload":{"model":"gpt-5.3-codex"}}`,
			`{"timestamp":"2026-12-16T05:02:00Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"check diff"}]}}`,
			`{"timestamp":"2026-12-16T05:02:01Z","type":"event_msg","payload":{"type":"agent_reasoning","text":"**Inspecting git status**\nLooking for untracked files."}}`,
			`{"timestamp":"2026-12-16T05:02:02Z","type":"response_item","payload":{"type":"function_call","call_id":"call_9","name":"exec_command","arguments":"{\"cmd\":\"git status --short\"}"}}`,
			`{"timestamp":"2026-12-16T05:02:03Z","type":"response_item","payload":{"type":"function_call_output","call_id":"call_9","output":"Exit code: 1\nfatal: error"}}`,
			`{"timestamp":"2026-12-16T05:02:04Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Repo check failed."}]}}`,
		}, "\n")
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		turns := RecentTurnsWithTrace("codex", "x1", p, "", false, 20)
		if len(turns) != 3 || len(turns[1].Trace) != 2 {
			t.Fatalf("unexpected codex turns: %+v", turns)
		}
		if turns[1].Trace[0].Kind != "thought" || !strings.Contains(turns[1].Trace[0].Text, "Looking for untracked files.") {
			t.Fatalf("unexpected codex thought: %+v", turns[1].Trace[0])
		}
		if turns[1].Trace[1].Status != "error" || turns[1].Trace[1].Duration != 1000 || !strings.Contains(turns[1].Trace[1].Input, "$ git status --short") {
			t.Fatalf("unexpected codex tool: %+v", turns[1].Trace[1])
		}
		if turns[2].Model != "gpt-5.3-codex" {
			t.Fatalf("expected codex model on assistant turn: %+v", turns[2])
		}
	})

	t.Run("pi", func(t *testing.T) {
		p := filepath.Join(dir, "pi.jsonl")
		data := strings.Join([]string{
			`{"type":"message","timestamp":"2026-12-16T05:03:00Z","message":{"role":"user","content":"read config"}}`,
			`{"type":"message","timestamp":"2026-12-16T05:03:01Z","message":{"role":"assistant","model":"qwen-4","content":[{"type":"thinking","thinking":"Reading config file."},{"type":"toolCall","id":"pi1","name":"read","arguments":{"path":"/work/cfg.toml","offset":10,"limit":40}}]}}`,
			`{"type":"message","timestamp":"2026-12-16T05:03:02Z","message":{"role":"toolResult","toolCallId":"pi1","toolName":"read","isError":true,"content":"file not found"}}`,
			`{"type":"message","timestamp":"2026-12-16T05:03:03Z","message":{"role":"assistant","model":"qwen-4","content":[{"type":"text","text":"Config missing."}]}}`,
		}, "\n")
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		turns := RecentTurnsWithTrace("pi", "p1", p, "", false, 20)
		if len(turns) != 3 || len(turns[1].Trace) != 2 {
			t.Fatalf("unexpected pi turns: %+v", turns)
		}
		if turns[1].Trace[1].Status != "error" || turns[1].Trace[1].Output != "file not found" || !strings.Contains(turns[1].Trace[1].Input, "lines 10-40") {
			t.Fatalf("unexpected pi tool: %+v", turns[1].Trace[1])
		}
	})

	t.Run("grok", func(t *testing.T) {
		gdir := filepath.Join(dir, "grok-sess")
		if err := os.MkdirAll(gdir, 0o700); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(gdir, "updates.jsonl")
		data := strings.Join([]string{
			`{"method":"session/update","timestamp_us":1000000,"params":{"sessionId":"grok-sess","update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"ping"}}}}`,
			`{"method":"session/update","timestamp_us":2000000,"params":{"sessionId":"grok-sess","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"Step 1: "}}}}`,
			`{"method":"session/update","timestamp_us":2100000,"params":{"sessionId":"grok-sess","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"check tool"}}}}`,
			`{"method":"session/update","timestamp_us":3000000,"params":{"sessionId":"grok-sess","update":{"sessionUpdate":"tool_call","toolCallId":"gt1","name":"shell","title":"Run uname","status":"in_progress","rawInput":{"command":"uname -a"}}}}`,
			`{"method":"session/update","timestamp_us":4500000,"params":{"sessionId":"grok-sess","update":{"sessionUpdate":"tool_call_update","toolCallId":"gt1","status":"completed","rawOutput":{"type":"text","text":"Linux x86_64"}}}}`,
			`{"method":"session/update","timestamp_us":5000000,"params":{"sessionId":"grok-sess","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"pong"}}}}`,
			`{"method":"_x.ai/session/update","timestamp_us":5100000,"params":{"sessionId":"grok-sess","update":{"sessionUpdate":"turn_completed"}}}`,
		}, "\n")
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		turns := RecentTurnsWithTrace("grok", "grok-sess", p, "", false, 20)
		if len(turns) != 3 || len(turns[1].Trace) != 2 {
			t.Fatalf("unexpected grok turns: %+v", turns)
		}
		if turns[1].Trace[0].Text != "Step 1: check tool" {
			t.Fatalf("unexpected grok thought: %+v", turns[1].Trace[0])
		}
		if turns[1].Trace[1].Output != "Linux x86_64" || turns[1].Trace[1].Duration != 1500 || turns[1].Trace[1].Status != "done" {
			t.Fatalf("unexpected grok tool: %+v", turns[1].Trace[1])
		}
	})

	t.Run("opencode_v2_and_live", func(t *testing.T) {
		dbPath := filepath.Join(dir, "opencode.db")
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		_, err = db.Exec(`CREATE TABLE session_message (id TEXT, session_id TEXT, type TEXT, seq INT, time_created INT, data TEXT);
			CREATE TABLE session_part (message_id TEXT, session_id TEXT, ordinal INT, type TEXT, data TEXT);
			INSERT INTO session_message VALUES
				('m1','oc1','user',1,1000,'{"text":"check db"}'),
				('m2','oc1','assistant',2,2000,'{"model":{"id":"o4"},"time":{"created":2000},"tokens":{"input":10,"output":5}}');
			INSERT INTO session_part VALUES
				('m2','oc1',0,'reasoning','{"type":"reasoning","text":"Checking active schema"}'),
				('m2','oc1',1,'tool','{"type":"tool","tool":"bash","callID":"oc_t1","state":{"status":"running","input":{"command":"ls -la"},"time":{"start":2100}}}');`)
		if err != nil {
			t.Fatal(err)
		}
		turns := RecentTurnsWithTrace("opencode", "oc1", "", dbPath, true, 20)
		if len(turns) != 2 || turns[1].Role != "trace" || len(turns[1].Trace) != 2 {
			t.Fatalf("unexpected opencode trace turns: %+v", turns)
		}
		if turns[1].Trace[1].Status != "running" || !strings.Contains(turns[1].Trace[1].Input, "$ ls -la") {
			t.Fatalf("unexpected opencode tool: %+v", turns[1].Trace[1])
		}
		ls := ReadLiveStatus("opencode", "oc1", "", dbPath)
		if ls.Phase != "working" || ls.Tool != "bash" || !strings.Contains(ls.Thinking, "Checking active schema") || len(ls.Active) != 2 {
			t.Fatalf("unexpected opencode live status: %+v", ls)
		}
	})
}

func TestLiveStatusIncludesFullThinkingAndActiveTrace(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "live_claude.jsonl")
	data := strings.Join([]string{
		`{"type":"user","timestamp":"2026-12-16T05:10:00Z","message":{"role":"user","content":"investigate"}}`,
		`{"type":"assistant","timestamp":"2026-12-16T05:10:01Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"Line one heading\nDetailed reasoning on line two."},{"type":"tool_use","id":"c1","name":"Read","input":{"file_path":"/work/a.go"}}]}}`,
		`{"type":"user","timestamp":"2026-12-16T05:10:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":"package main"}]}}`,
		`{"type":"assistant","timestamp":"2026-12-16T05:10:03Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"c2","name":"Bash","input":{"command":"go test ./..."}}]}}`,
	}, "\n")
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	ls := ReadLiveStatus("claude", "s1", p, "")
	if !strings.Contains(ls.Thinking, "Detailed reasoning on line two.") {
		t.Fatalf("expected full thinking in live status, got %q", ls.Thinking)
	}
	if len(ls.Active) != 3 {
		t.Fatalf("expected 3 active trace items (thought + 2 tools), got %+v", ls.Active)
	}
	if ls.Active[1].Status != "done" || ls.Active[1].Output != "package main" || ls.Active[2].Status != "running" || !strings.Contains(ls.Active[2].Input, "$ go test ./...") {
		t.Fatalf("unexpected active trace items: %+v", ls.Active)
	}
}

func TestClipTraceBodyRespectsUTF8(t *testing.T) {
	s := strings.Repeat("α", 100)
	clipped := clipTraceBody(s, 11)
	if !strings.HasSuffix(clipped, "… (truncated)") {
		t.Fatalf("expected truncation suffix, got %q", clipped)
	}
}

func TestAntigravityBackgroundTaskCompletionResolvesRunningSpinner(t *testing.T) {
	p := filepath.Join(t.TempDir(), "agy_bg.jsonl")
	data := strings.Join([]string{
		`{"step_index":1,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-16T06:00:00Z","content":"verify vet"}`,
		`{"step_index":2,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-16T06:00:01Z","tool_calls":[{"name":"run_command","args":{"CommandLine":"\"go vet ./...\"","toolSummary":"\"Verify Go vet\""}}]}`,
		`{"step_index":3,"source":"MODEL","type":"GENERIC","status":"RUNNING","created_at":"2026-12-16T06:00:02Z","content":"Created At: 2026-12-16T06:00:02Z\nTool is running as a background task with task id: conv-1/task-42\n"}`,
		`{"step_index":4,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-12-16T06:00:14Z","content":"<SYSTEM_MESSAGE>\nTask id \"conv-1/task-42\" finished with result:\nDuration: 12s\nCommand exited with code 0.\n\nCommand output:\nok github.com/agentswitch-org/ax/internal/serve 9.1s\n</SYSTEM_MESSAGE>"}`,
		`{"step_index":5,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-16T06:00:15Z","content":"All verified."}`,
	}, "\n")
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	turns := RecentTurnsWithTrace("antigravity", "bg1", p, "", false, 20)
	if len(turns) != 3 || turns[1].Role != "trace" || len(turns[1].Trace) != 1 {
		t.Fatalf("unexpected turns: %+v", turns)
	}
	it := turns[1].Trace[0]
	if it.Status != "done" || it.Duration != 12000 || !strings.Contains(it.Output, "internal/serve") {
		t.Fatalf("expected resolved background task, got %+v", it)
	}
}

func TestAntigravityBackgroundTaskSurvivesFlushedAssistantTurn(t *testing.T) {
	p := filepath.Join(t.TempDir(), "agy_bg_flush.jsonl")
	data := strings.Join([]string{
		`{"step_index":1,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-16T06:00:00Z","content":"run build"}`,
		`{"step_index":2,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-16T06:00:01Z","tool_calls":[{"name":"run_command","args":{"CommandLine":"\"go test ./...\"","toolSummary":"\"Run tests\""}}]}`,
		`{"step_index":3,"source":"MODEL","type":"GENERIC","status":"RUNNING","created_at":"2026-12-16T06:00:02Z","content":"Created At: 2026-12-16T06:00:02Z\nTool is running as a background task with task id: conv-1/task-99\n"}`,
		`{"step_index":4,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-16T06:00:03Z","content":"Started background tests, checking another file meanwhile."}`,
		`{"step_index":5,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-16T06:00:04Z","tool_calls":[{"name":"read_file","args":{"Path":"\"README.md\""}}]}`,
		`{"step_index":6,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-16T06:00:05Z","content":"readme content"}`,
		`{"step_index":7,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-12-16T06:00:15Z","content":"<SYSTEM_MESSAGE>\nTask id \"conv-1/task-99\" finished with result:\nDuration: 13s\nCommand exited with code 0.\n\nCommand output:\nPASS all tests\n</SYSTEM_MESSAGE>"}`,
		`{"step_index":8,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-16T06:00:16Z","content":"Done."}`,
	}, "\n")
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	turns := RecentTurnsWithTrace("antigravity", "bg2", p, "", false, 20)
	if len(turns) != 5 {
		t.Fatalf("expected 5 turns (user, trace1, assistant1, trace2, assistant2), got %d: %+v", len(turns), turns)
	}
	bg := turns[1].Trace[0]
	if bg.Name != "run_command" || bg.Status != "done" || bg.Duration != 13000 || !strings.Contains(bg.Output, "PASS all tests") {
		t.Fatalf("expected background completion attached to turn 1 tool, got %+v", bg)
	}
	later := turns[3].Trace[0]
	if later.Name != "read_file" || !strings.Contains(later.Output, "readme content") || strings.Contains(later.Output, "PASS all tests") {
		t.Fatalf("expected later tool unaffected by earlier background completion, got %+v", later)
	}
}
