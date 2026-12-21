package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestNativeRequestFailures(t *testing.T) {
	for _, tc := range []struct {
		format, start, ignored, failure, want string
	}{
		{"pi", `{"type":"message","message":{"role":"user","content":"test"}}`,
			`{"type":"message","message":{"role":"assistant","stopReason":"aborted","errorMessage":"not a failure","content":[]}}
{"type":"message","message":{"role":"toolResult","isError":true,"stopReason":"error","content":"tool failure"}}`,
			`{"type":"message","timestamp":"2026-01-01T00:01:01Z","message":{"role":"assistant","stopReason":"error","errorMessage":"limit exceeded\nAuthorization: Bearer private","content":[]}}`, "limit exceeded [redacted]"},
		{"omp", `{"type":"message","message":{"role":"user","content":"test"}}`,
			`{"type":"message","message":{"role":"assistant","stopReason":"aborted","errorMessage":"not a failure"}}`,
			`{"type":"message","timestamp":"2026-01-01T00:01:01Z","message":{"role":"assistant","model":"first","stopReason":"error","errorId":"private","credentialId":"private","content":[]}}`, "The harness reported an unspecified error."},
		{"claude", `{"type":"user","message":{"role":"user","content":"test"}}`,
			`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","is_error":true,"content":"tool failure"}]}}
{"type":"system","subtype":"api_error","retryAttempt":1,"maxRetries":3,"error":{"message":"retrying"}}`,
			`{"type":"assistant","timestamp":"2026-01-01T00:01:01Z","isApiErrorMessage":true,"error":"rate_limit","message":{"role":"assistant","model":"<synthetic>","content":[{"type":"text","text":"Rate limit reached"}]}}`, "Rate limit reached"},
		{"codex", `{"type":"event_msg","payload":{"type":"task_started"}}`,
			`{"type":"event_msg","payload":{"type":"turn_aborted"}}
{"type":"response_item","payload":{"type":"function_call_output","output":"error: tool exit code: 1"}}
{"type":"event_msg","payload":{"type":"stream_error","message":"retrying"}}`,
			`{"type":"event_msg","timestamp":"2026-01-01T00:01:01Z","payload":{"type":"error","message":"Quota exhausted","additional_details":"private"}}`, "Quota exhausted"},
		{"antigravity", `{"type":"USER_INPUT","content":"test"}`,
			`{"type":"GENERIC","status":"ERROR","content":"tool failure"}
{"type":"PLANNER_RESPONSE","status":"CANCELLED"}`,
			`{"type":"PLANNER_RESPONSE","status":"ERROR","created_at":"2026-01-01T00:01:01Z","error":{"message":"Server unavailable","body":"private"}}`, "Server unavailable"},
	} {
		t.Run(tc.format, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "session.jsonl")
			data := strings.Join([]string{tc.start, tc.ignored, tc.failure, ""}, "\n")
			if err := os.WriteFile(path, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			rows, cursor, offset := TurnsFromOffset(tc.format, path, 0, 0)
			if cursor != strings.Count(data, "\n") || offset != int64(len(data)) || len(rows) == 0 || rows[len(rows)-1].Seq != cursor {
				t.Fatal(rows, cursor, offset)
			}
			for i, row := range rows {
				if (row.Role == "error") != (i == len(rows)-1) || row.Role == "error" && row.Text != tc.want {
					t.Fatalf("misclassified record: %+v", row)
				}
			}
			for _, turns := range [][]Turn{RecentText(tc.format, path, 20), RecentText(tc.format, path, 20, true), RecentTurnsWithTrace(tc.format, "session", path, "", false, 20)} {
				if len(turns) == 0 || turns[len(turns)-1].Role != "error" || turns[len(turns)-1].Text != tc.want || turns[len(turns)-1].Time.IsZero() {
					t.Fatalf("failure missing: %+v", turns)
				}
				for _, turn := range turns[:len(turns)-1] {
					if turn.Role == "error" {
						t.Fatalf("nonterminal or tool error: %+v", turn)
					}
				}
			}
			if text := FullText(tc.format, path); !strings.Contains(text, tc.want) || strings.Contains(text, "private") {
				t.Fatalf("search text: %q", text)
			}
			if s := ParseByFormat(tc.format, path); s == nil || s.TurnState != "stop" || s.TurnAt != s.Last {
				t.Fatalf("failed request still active: %+v", s)
			}
			if ls := ReadLiveStatus(tc.format, "session", path, ""); !ls.Empty() {
				t.Fatalf("stale work after failure: %+v", ls)
			}
		})
	}
}

func TestFailureText(t *testing.T) {
	for _, raw := range []string{
		"\x1b[31mdenied\x1b[0m\nAPI_KEY=private", "denied\rBearer private", "denied https://host/path?key=private",
		`denied {"error":{"message":"quota","body":"private"},"headers":"private"}`, "denied\u202e sk-private", "denied credentialId: private",
		"denied " + strings.Repeat("界", 3000),
	} {
		got := failureText(raw)
		if !strings.HasPrefix(got, "denied") || strings.Contains(got, "private") || strings.ContainsAny(got, "\x1b\r\n\u202e") || !utf8.ValidString(got) || len(got) > maxFailureBytes {
			t.Fatalf("unsafe failure %q", got)
		}
	}
}
