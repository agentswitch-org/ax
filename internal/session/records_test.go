package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
)

func TestSubagentMetadataKeepsManualForksVisible(t *testing.T) {
	for _, tc := range []struct {
		name, format, record, id, parent string
		child                            bool
	}{
		{"codex parent", "codex", `{"type":"session_meta","payload":{"id":"child","parent_thread_id":"root","thread_source":"subagent","source":{"subagent":{"other":"worker"}}}}`, "child", "root", true},
		{"codex legacy spawn", "codex", `{"type":"session_meta","payload":{"id":"child","source":{"subagent":{"thread_spawn":{"parent_thread_id":"root","depth":1}}}}}`, "child", "root", true},
		{"codex unknown parent", "codex", `{"type":"session_meta","payload":{"id":"child","source":{"subagent":"review"}}}`, "child", "", true},
		{"codex manual fork", "codex", `{"type":"session_meta","payload":{"id":"fork","forked_from_id":"root","thread_source":"user","source":"cli"}}`, "fork", "", false},
		{"claude sidechain", "claude", `{"type":"user","sessionId":"root","agentId":"worker","isSidechain":true,"message":{"content":"task"}}`, "worker", "root", true},
		{"claude message parent", "claude", `{"type":"user","sessionId":"root","parentUuid":"earlier-message","isSidechain":false,"message":{"content":"task"}}`, "root", "", false},
		{"pi manual fork", "pi", `{"type":"session","id":"fork","parentSession":"/sessions/root.jsonl"}`, "fork", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "session.jsonl")
			if err := os.WriteFile(path, []byte(tc.record+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			s := ParseByFormat(tc.format, path)
			if s == nil || s.ID != tc.id || s.Parent != tc.parent || s.Subagent != tc.child {
				t.Fatalf("wrong delegation metadata: %+v", s)
			}
		})
	}
}

func TestNativeFeedbackSignals(t *testing.T) {
	for _, format := range []string{"claude", "pi"} {
		t.Run(format, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "events.jsonl")
			var data strings.Builder
			step := func(role, fields, want string) {
				t.Helper()
				typ := "message"
				if format == "claude" {
					typ = role
				}
				fmt.Fprintf(&data, `{"timestamp":"2026-12-09T12:00:00Z","type":%q,"message":{"role":%q,%s}}`+"\n", typ, role, fields)
				if err := os.WriteFile(path, []byte(data.String()), 0600); err != nil {
					t.Fatal(err)
				}
				if s := ParseByFormat(format, path); s.TurnState != want || s.TurnAt.IsZero() {
					t.Fatalf("after %s: %+v", fields, s)
				}
			}
			step("user", `"content":"hello"`, "working")
			if format == "claude" {
				step("assistant", `"stop_reason":"tool_use","content":[{"type":"tool_use","name":"AskUserQuestion","id":"q"}]`, "blocked")
				step("user", `"content":[{"type":"tool_result","tool_use_id":"other"}]`, "blocked")
				step("assistant", `"stop_reason":"tool_use","content":[{"type":"tool_use","name":"AskUserQuestion","id":"second"}]`, "blocked")
				step("user", `"content":[{"type":"tool_result","tool_use_id":"second"}]`, "blocked")
				step("user", `"content":[{"type":"tool_result","tool_use_id":"q"}]`, "working")
				step("assistant", `"stop_reason":"end_turn"`, "stop")
			} else {
				step("assistant", `"stopReason":"toolUse"`, "working")
				step("assistant", `"stopReason":"stop"`, "stop")
			}
			step("user", `"content":"next turn"`, "working")
		})
	}
}

func TestCodexWaitEndsOnlyAfterLastAnswer(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "thread")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	step := func(kind, id, want string) {
		t.Helper()
		if _, err := fmt.Fprintf(f, `{"type":"response_item","timestamp":"2026-12-09T12:00:00Z","payload":{"type":%q,"name":"request_user_input","call_id":%q}}`+"\n", kind, id); err != nil {
			t.Fatal(err)
		}
		if s := parseCodex(f.Name()); s == nil || s.TurnState != want {
			t.Fatalf("%s %s: %+v", kind, id, s)
		}
	}
	step("function_call", "one", "blocked")
	step("function_call", "two", "blocked")
	step("function_call_output", "two", "blocked")
	step("function_call_output", "one", "working")
}

func TestModelChangeDropsPreviousContext(t *testing.T) {
	for format, records := range map[string]string{
		"claude": `{"type":"assistant","message":{"model":"first","usage":{"input_tokens":23}}}
{"type":"assistant","message":{"model":"second"}}`,
		"pi": `{"type":"message","message":{"role":"assistant","model":"first","usage":{"input":23}}}
{"type":"message","message":{"role":"assistant","model":"second"}}`,
		"antigravity": `{"type":"PLANNER_RESPONSE","model":"first","input_tokens":23}
{"type":"PLANNER_RESPONSE","model":"second"}`,
	} {
		p := filepath.Join(t.TempDir(), "session.jsonl")
		if err := os.WriteFile(p, []byte(records), 0600); err != nil {
			t.Fatal(err)
		}
		if s := ParseByFormat(format, p); s == nil || s.Model != "second" || s.CtxTok != 0 {
			t.Errorf("%s: old model usage survived: %+v", format, s)
		}
	}
}

func TestSessionTitleAndRecencyIgnoreMetadata(t *testing.T) {
	for _, format := range []string{"codex", "pi", "claude"} {
		t.Run(format, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "session.jsonl")
			var data strings.Builder
			for _, text := range []string{"# AGENTS.md instructions\n\n<INSTRUCTIONS>\nProject rules\n</INSTRUCTIONS>", "<environment_context>\nWorking directory\n</environment_context>", "/clear", "Fix the failing build"} {
				message := map[string]any{"role": "user", "content": text}
				record := map[string]any{"type": "message", "message": message}
				if format == "codex" {
					message["type"] = "message"
					record = map[string]any{"type": "response_item", "payload": message}
				} else if format == "claude" {
					record["type"] = "user"
				}
				record["timestamp"] = "2026-12-07T12:00:00Z"
				encoded, err := json.Marshal(record)
				if err != nil {
					t.Fatal(err)
				}
				data.Write(encoded)
				data.WriteByte('\n')
			}
			metadata := map[string]string{"codex": "turn_context", "pi": "model_change", "claude": "summary"}[format]
			fmt.Fprintf(&data, "{\"type\":%q,\"timestamp\":\"2026-12-10T12:00:00Z\"}\n", metadata)
			if err := os.WriteFile(path, []byte(data.String()), 0600); err != nil {
				t.Fatal(err)
			}
			if got := ParseByFormat(format, path); got == nil || got.Title != "Fix the failing build" || !got.Last.Equal(time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)) {
				t.Fatalf("session title = %+v", got)
			}
		})
	}
	for _, prompt := range []string{"/work/project/main.go needs a fix", "Explain AGENTS.md", "# AGENTS.md is being ignored"} {
		if got := titleText(prompt); got != prompt {
			t.Fatalf("user prompt discarded: %q", prompt)
		}
	}
}

func TestParseIgnoresImportedPlaceholderModels(t *testing.T) {
	path := filepath.Join(t.TempDir(), "2026-12-16T00-00-00.000Z_11111111-1111-4111-8111-111111111111.jsonl")
	raw := `{"type":"session","version":3,"id":"11111111-1111-4111-8111-111111111111","timestamp":"2026-12-16T00:00:00Z","cwd":"/tmp"}
{"type":"message","id":"m1","timestamp":"2026-12-16T00:00:01Z","message":{"role":"user","content":[{"type":"text","text":"hello"}]}}
{"type":"message","id":"m2","parentId":"m1","timestamp":"2026-12-16T00:00:02Z","message":{"role":"assistant","api":"ax-import","provider":"ax-import","model":"unknown","content":[{"type":"text","text":"world"}]}}
`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	got := ParseByFormat("pi", path)
	if got == nil || got.Model != "" {
		t.Fatalf("expected empty model for imported placeholder, got %+v", got)
	}
}

func TestRecordDecoderPreservesCursorAndClearsMalformedValues(t *testing.T) {
	type record struct {
		Name  string `json:"name"`
		Count int    `json:"count"`
	}
	d := newRecordDecoder[record](strings.NewReader("{\"name\":\"stale\",\"count\":\"invalid\"}\n{\"count\":2}\n{\"partial\":"))
	if !d.Next() || d.Cursor != 2 || d.Record != (record{Count: 2}) {
		t.Fatalf("record=%+v cursor=%d error=%v", d.Record, d.Cursor, d.Err)
	}
	if d.Next() || d.Cursor != 3 || !errors.Is(d.Err, io.EOF) {
		t.Fatalf("partial record: cursor=%d error=%v", d.Cursor, d.Err)
	}
}

func TestTurnsRetryUnterminatedRecord(t *testing.T) {
	for _, format := range []string{"codex", "grok"} {
		t.Run(format, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "chat", "updates.jsonl")
			if err := os.Mkdir(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			record := `{"type":"response_item","payload":{"type":"message","role":"user","content":"hello"}}`
			if format == "grok" {
				record = `{"method":"session/update","params":{"sessionId":"chat","update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"hello"}}}}`
			}
			write := func(data string) {
				if err := os.WriteFile(path, []byte("invalid\n"+data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			write(record[:len(record)-1])
			turns, cursor := Turns(format, path, 0)
			if cursor != 1 || len(turns) != 0 {
				t.Fatal(cursor, turns)
			}
			write(record)
			turns, cursor = Turns(format, path, cursor)
			if cursor != 2 || len(turns) != 1 || turns[0].Text != "hello" || turns[0].Seq != 2 {
				t.Fatal(cursor, turns)
			}
			write(record + "\n")
			if extra, end := Turns(format, path, cursor); end != 2 || len(extra) != 0 {
				t.Fatal(end, extra)
			}
		})
	}
}

type failedRecordReader struct{ err error }

func (r failedRecordReader) Read([]byte) (int, error) { return 0, r.err }

func TestRecordDecoderRetainsReadFailureAfterFinalRecord(t *testing.T) {
	d := newRecordDecoder[map[string]int](io.MultiReader(strings.NewReader(`{"value":1}`), failedRecordReader{io.ErrUnexpectedEOF}))
	if !d.Next() || d.Record["value"] != 1 || d.Cursor != 1 {
		t.Fatalf("final record lost: %+v", d)
	}
	for range 2 {
		if d.Next() || d.Cursor != 1 || !errors.Is(d.Err, io.ErrUnexpectedEOF) {
			t.Fatalf("read failure lost: %+v", d)
		}
	}
}

func TestRecentRecordsSurviveCorruptLine(t *testing.T) {
	for _, format := range []string{"claude", "codex", "pi"} {
		t.Run(format, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			var record string
			switch format {
			case "claude":
				record = `{"type":"user","timestamp":"2026-12-07T12:00:00Z","message":{"content":"recent prompt"}}`
			case "codex":
				record = `{"type":"response_item","timestamp":"2026-12-07T12:00:00Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"recent prompt"}]}}`
			case "pi":
				record = `{"type":"message","timestamp":"2026-12-07T12:00:00Z","message":{"role":"user","content":"recent prompt"}}`
			}
			path := filepath.Join(t.TempDir(), "chat.jsonl")
			data := "{\"type\":\"broken\"\n" + record + "\n{\"partial\":"
			if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := config.Config{Harnesses: []config.Harness{{Name: format, Format: format, Glob: config.StringList{path}, IDRe: `/(?P<id>chat)\.jsonl$`}}}
			for range 2 {
				got := Index(cfg)
				if len(got) != 1 || got[0].Title != "recent prompt" || !got[0].Last.Equal(time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)) {
					t.Fatalf("recent session missing: %+v", got)
				}
			}
			if got := RecentText(format, path, 1); len(got) != 1 || got[0].Text != "recent prompt" {
				t.Fatalf("recent preview missing: %+v", got)
			}
			turns, cursor := Turns(format, path, 0)
			if len(turns) != 1 || turns[0].Text != "recent prompt" {
				t.Fatalf("recent turns missing: %+v", turns)
			}
			if next, _ := Turns(format, path, cursor); len(next) != 0 {
				t.Fatalf("cursor replayed old turns: %+v", next)
			}
		})
	}
}

func TestRecordLargerThanBufferAndNoFinalNewline(t *testing.T) {
	text := strings.Repeat("x", 2*1024*1024)
	path := filepath.Join(t.TempDir(), "large.jsonl")
	data := fmt.Sprintf(`{"type":"user","message":{"content":%q}}`, text)
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ParseByFormat("claude", path); got == nil || got.Title != text {
		t.Fatal("large final record was truncated")
	}
}

func TestRecordDecoderBufferBoundaries(t *testing.T) {
	for _, size := range []int{65523, 65524, 65525, 131059, 131060, 131061} {
		for _, ending := range []string{"\n", "\r\n"} {
			t.Run(fmt.Sprintf("%d/%q", size, ending), func(t *testing.T) {
				value := strings.Repeat("x", size)
				data := `{"value":"` + value + `"}` + ending + ending + "{broken}" + ending + `{"value":"last"}`
				d := newRecordDecoder[map[string]string](io.MultiReader(strings.NewReader(data), failedRecordReader{io.ErrUnexpectedEOF}))
				if !d.Next() || d.Cursor != 1 || d.Record["value"] != value {
					t.Fatalf("large record: cursor=%d error=%v", d.Cursor, d.Err)
				}
				first := d.Record
				if !d.Next() || d.Cursor != 4 || d.Record["value"] != "last" || first["value"] != value {
					t.Fatalf("final record: cursor=%d error=%v", d.Cursor, d.Err)
				}
				if d.Next() || d.Cursor != 4 || !errors.Is(d.Err, io.ErrUnexpectedEOF) {
					t.Fatalf("read failure: cursor=%d error=%v", d.Cursor, d.Err)
				}
			})
		}
	}
}

func TestPiSessionInfoNameAndAXMetadata(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, []byte(`{"type":"session","id":"fixture"}
{"type":"session_info","name":"Seed"}
{"type":"session_info","name":"Orchard"}
`), 0600); err != nil {
		t.Fatal(err)
	}
	s := ParseByFormat("pi", path)
	s.ApplyMeta(meta.Meta{Group: "Garden"})
	if s.Name != "Orchard" || s.Group != "Garden" {
		t.Fatal("group metadata displaced the latest Pi name")
	}
	s.ApplyMeta(meta.Meta{Name: "AX name"})
	if s.Name != "AX name" {
		t.Fatal("AX rename did not override Pi name")
	}
}
