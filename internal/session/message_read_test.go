package session

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
)

func TestReadCanonicalMessagesStrictAllJSONLFormats(t *testing.T) {
	ctx := t.Context()

	t.Run("claude", func(t *testing.T) {
		raw := strings.Join([]string{
			`{"type":"system","subtype":"api_error","timestamp":"2026-06-01T00:00:00Z","error":{"message":"secret-meta"}}`,
			`{"type":"user","timestamp":"2026-06-01T00:00:01Z","message":{"role":"user","content":"  first prompt\nline 2  "}}`,
			`{"type":"assistant","timestamp":"2026-06-01T00:00:02Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"secret-thought"},{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"secret-cmd"}},{"type":"text","text":"visible reply"}]}}`,
			`{"type":"user","timestamp":"2026-06-01T00:00:03Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"secret-tool-output"}]}}`,
			`{"type":"assistant","timestamp":"2026-06-01T00:00:04Z","isApiErrorMessage":true,"error":"rate_limit","message":{"role":"assistant","model":"<synthetic>","content":[{"type":"text","text":"Rate limit reached"}]}}`,
		}, "\n") + "\n"
		var got []CanonicalMessage
		res, err := ReadCanonicalMessagesStrict(ctx, "claude", "c1", strings.NewReader(raw), "", func(m CanonicalMessage) error {
			got = append(got, m)
			return nil
		})
		if err != nil || !res.Checkpoint.CanAppend || res.PartialTail {
			t.Fatalf("claude read: res=%+v err=%v", res, err)
		}
		if len(got) != 2 || got[0].Role != "user" || got[0].Text != "first prompt\nline 2" || got[1].Role != "assistant" || got[1].Text != "visible reply" {
			t.Fatalf("unexpected claude messages: %+v", got)
		}
	})

	t.Run("pi_and_omp_visible_system_and_tool_roles", func(t *testing.T) {
		raw := strings.Join([]string{
			`{"type":"title","v":1,"title":"Secret Title","pad":"   "}`,
			`{"type":"session","version":3,"id":"s1","cwd":"/work"}`,
			`{"type":"message","timestamp":"2026-06-01T00:00:01Z","message":{"role":"system","content":"visible system note"}}`,
			`{"type":"message","timestamp":"2026-06-01T00:00:02Z","message":{"role":"user","content":[{"type":"text","text":"hello"}]}}`,
			`{"type":"message","timestamp":"2026-06-01T00:00:03Z","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"thinking","thinking":"hidden-reasoning"},{"type":"toolCall","id":"c1","name":"bash","arguments":{"command":"secret-cmd"}},{"type":"text","text":"checking"}]}}`,
			`{"type":"message","timestamp":"2026-06-01T00:00:04Z","message":{"role":"toolResult","toolCallId":"c1","content":"raw-tool-result"}}`,
			`{"type":"message","timestamp":"2026-06-01T00:00:05Z","message":{"role":"tool","content":"visible tool turn"}}`,
			`{"type":"message","timestamp":"2026-06-01T00:00:06Z","message":{"role":"assistant","stopReason":"error","errorMessage":"secret-error","content":[]}}`,
			`{"type":"custom","customType":"session_exit","data":{"text":"secret-custom"}}`,
		}, "\n") + "\n"
		for _, format := range []string{"pi", "omp"} {
			var got []CanonicalMessage
			res, err := ReadCanonicalMessagesStrict(ctx, format, "s1", strings.NewReader(raw), "", func(m CanonicalMessage) error {
				got = append(got, m)
				return nil
			})
			if err != nil || !res.Checkpoint.CanAppend {
				t.Fatalf("%s read: res=%+v err=%v", format, res, err)
			}
			if len(got) != 4 {
				t.Fatalf("%s: want 4 messages, got %+v", format, got)
			}
			wantRoles := []string{"system", "user", "assistant", "tool"}
			wantTexts := []string{"visible system note", "hello", "checking", "visible tool turn"}
			for i := range wantRoles {
				if got[i].Role != wantRoles[i] || got[i].Text != wantTexts[i] {
					t.Fatalf("%s[%d]: got (%q, %q), want (%q, %q)", format, i, got[i].Role, got[i].Text, wantRoles[i], wantTexts[i])
				}
			}
		}
	})

	t.Run("codex", func(t *testing.T) {
		raw := strings.Join([]string{
			`{"timestamp":"2026-06-01T00:00:00Z","type":"session_meta","payload":{"id":"x1","cwd":"/work"}}`,
			`{"timestamp":"2026-06-01T00:00:01Z","type":"response_item","payload":{"type":"message","role":"developer","content":[{"type":"input_text","text":"hidden-dev-prompt"}]}}`,
			`{"timestamp":"2026-06-01T00:00:02Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"ask codex"}]}}`,
			`{"timestamp":"2026-06-01T00:00:03Z","type":"event_msg","payload":{"type":"agent_reasoning","text":"hidden-thought"}}`,
			`{"timestamp":"2026-06-01T00:00:04Z","type":"response_item","payload":{"type":"function_call","call_id":"k1","name":"exec_command","arguments":"{\"cmd\":\"secret\"}"}}`,
			`{"timestamp":"2026-06-01T00:00:05Z","type":"response_item","payload":{"type":"function_call_output","call_id":"k1","output":"secret-output"}}`,
			`{"timestamp":"2026-06-01T00:00:06Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"codex reply"}]}}`,
			`{"timestamp":"2026-06-01T00:00:07Z","type":"event_msg","payload":{"type":"error","message":"failed"}}`,
		}, "\n") + "\n"
		var got []CanonicalMessage
		res, err := ReadCanonicalMessagesStrict(ctx, "codex", "x1", strings.NewReader(raw), "", func(m CanonicalMessage) error {
			got = append(got, m)
			return nil
		})
		if err != nil || !res.Checkpoint.CanAppend {
			t.Fatalf("codex read: res=%+v err=%v", res, err)
		}
		if len(got) != 2 || got[0].Role != "user" || got[0].Text != "ask codex" || got[1].Role != "assistant" || got[1].Text != "codex reply" {
			t.Fatalf("unexpected codex messages: %+v", got)
		}
	})

	t.Run("antigravity", func(t *testing.T) {
		raw := strings.Join([]string{
			`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-06-01T00:00:01Z","content":"<USER_REQUEST>\nclean prompt\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nhidden-meta\n</ADDITIONAL_METADATA>"}`,
			`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-06-01T00:00:02Z","thinking":"hidden-thinking","tool_calls":[{"name":"run_command","args":{"CommandLine":"secret"}}],"content":"model reply"}`,
			`{"step_index":2,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-06-01T00:00:03Z","content":"raw-tool-output"}`,
			`{"step_index":3,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-06-01T00:00:04Z","content":"<SYSTEM_MESSAGE>task output</SYSTEM_MESSAGE>"}`,
			`{"step_index":4,"source":"MODEL","type":"PLANNER_RESPONSE","status":"ERROR","created_at":"2026-06-01T00:00:05Z","content":"error body"}`,
		}, "\n") + "\n"
		var got []CanonicalMessage
		res, err := ReadCanonicalMessagesStrict(ctx, "agy", "a1", strings.NewReader(raw), "", func(m CanonicalMessage) error {
			got = append(got, m)
			return nil
		})
		if err != nil || !res.Checkpoint.CanAppend || res.Checkpoint.Format != "antigravity" {
			t.Fatalf("agy read: res=%+v err=%v", res, err)
		}
		if len(got) != 2 || got[0].Role != "user" || got[0].Text != "clean prompt" || got[1].Role != "assistant" || got[1].Text != "model reply" {
			t.Fatalf("unexpected agy messages: %+v", got)
		}
	})

	t.Run("grok_and_delta_checkpoint", func(t *testing.T) {
		part1 := strings.Join([]string{
			`{"method":"session/update","timestamp_us":1000000,"params":{"sessionId":"g1","update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"hel"}}}}`,
			`{"method":"session/update","timestamp_us":1100000,"params":{"sessionId":"g1","update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"lo"}}}}`,
			`{"method":"session/update","timestamp_us":1200000,"params":{"sessionId":"other","update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"wrong-session"}}}}`,
			`{"method":"session/update","timestamp_us":1300000,"params":{"sessionId":"g1","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"hidden-thought"}}}}`,
			`{"method":"session/update","timestamp_us":1400000,"params":{"sessionId":"g1","update":{"sessionUpdate":"tool_call","toolCallId":"tc1","name":"shell","rawInput":{"command":"secret"}}}}`,
			`{"method":"session/update","timestamp_us":2000000,"params":{"sessionId":"g1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"world"}}}}`,
			`{"method":"_x.ai/session/update","timestamp_us":2100000,"params":{"sessionId":"g1","update":{"sessionUpdate":"turn_completed"}}}`,
		}, "\n") + "\n"
		var got []CanonicalMessage
		res1, err := ReadCanonicalMessagesStrict(ctx, "grok", "g1", strings.NewReader(part1), "", func(m CanonicalMessage) error {
			got = append(got, m)
			return nil
		})
		if err != nil || !res1.Checkpoint.CanAppend || len(got) != 2 {
			t.Fatalf("grok part1: res=%+v got=%+v err=%v", res1, got, err)
		}
		if got[0].Role != "user" || got[0].Text != "hello" || got[0].Timestamp.UnixMicro() != 1000000 || got[1].Role != "assistant" || got[1].Text != "world" {
			t.Fatalf("unexpected grok part1 messages: %+v", got)
		}

		// Delta append after turn_completed succeeds.
		part2 := `{"method":"session/update","timestamp_us":3000000,"params":{"sessionId":"g1","update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"next"}}}}` + "\n"
		ch := sha256.New()
		rh := sha256.New()
		_, _ = ch.Write([]byte(part1))
		_, _ = rh.Write([]byte(part1))
		var delta []CanonicalMessage
		res2, err := ReadCanonicalMessagesDeltaStrict(ctx, "grok", "g1", strings.NewReader(part2), "", ch, rh, res1.Checkpoint, func(m CanonicalMessage) error {
			delta = append(delta, m)
			return nil
		})
		if err != nil || len(delta) != 1 || delta[0].Text != "next" || res2.Checkpoint.CanAppend {
			// Ends without turn_completed so CanAppend must be false.
			t.Fatalf("grok delta: res=%+v delta=%+v err=%v", res2, delta, err)
		}
	})
}

func TestReadOpenCodeCanonicalMessagesStrict(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "opencode.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
		CREATE TABLE session_v2 (id TEXT PRIMARY KEY);
		CREATE TABLE session_message (id TEXT, session_id TEXT, type TEXT, seq INT, time_created INT, data TEXT);
		CREATE TABLE session_part (message_id TEXT, session_id TEXT, ordinal INT, type TEXT, data TEXT);
		INSERT INTO session_v2 VALUES ('oc1');
		INSERT INTO session_message VALUES
			('m1','oc1','user',1,1000,'{"text":"inline prompt"}'),
			('m2','oc1','assistant',2,2000,'{"model":{"id":"m"}}'),
			('m3','oc1','assistant',3,3000,'{"error":{"message":"quota","response":{"body":"secret"}}}'),
			('m4','oc1','idle',4,4000,'{"outcome":"failed","error":{"message":"idle-fail"}}');
		INSERT INTO session_part VALUES
			('m2','oc1',0,'reasoning','{"type":"reasoning","text":"hidden-reason"}'),
			('m2','oc1',1,'text','{"type":"text","text":"part one"}'),
			('m2','oc1',2,'tool','{"type":"tool","tool":"bash","state":{"output":"secret-out"}}'),
			('m2','oc1',3,'text','{"type":"text","text":"injected","synthetic":true}'),
			('m2','oc1',4,'text','{"type":"text","text":"part two"}');
	`); err != nil {
		t.Fatal(err)
	}

	var got []CanonicalMessage
	res, err := ReadOpenCodeCanonicalMessagesStrict(ctx, dbPath, "oc1", true, func(m CanonicalMessage) error {
		got = append(got, m)
		return nil
	})
	if err != nil {
		t.Fatalf("opencode strict read: %v", err)
	}
	if res.CommittedHash == ([32]byte{}) {
		t.Fatal("expected non-zero digest")
	}
	if len(got) != 2 || got[0].Role != "user" || got[0].Text != "inline prompt" || got[1].Role != "assistant" || got[1].Text != "part one\npart two" {
		t.Fatalf("unexpected opencode messages: %+v", got)
	}
	if got[0].Timestamp != time.UnixMilli(1000).UTC() || got[1].Timestamp != time.UnixMilli(2000).UTC() {
		t.Fatalf("unexpected timestamps: %+v", got)
	}

	// Corrupt part JSON must fail strictly.
	if _, err := db.Exec(`INSERT INTO session_part VALUES ('m2','oc1',5,'text','{broken')`); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadOpenCodeCanonicalMessagesStrict(ctx, dbPath, "oc1", true, func(CanonicalMessage) error { return nil }); !errors.Is(err, ErrMalformedRecord) {
		t.Fatalf("expected ErrMalformedRecord on corrupt part, got %v", err)
	}
}

func TestReadExternalCanonicalMessagesFiltersScreensAndKeepsVisibleRoles(t *testing.T) {
	extHooksMu.RLock()
	origIdx, origTurns := externalIndexer, externalTurnReader
	extHooksMu.RUnlock()
	t.Cleanup(func() { SetExternalHooks(origIdx, origTurns) })

	ts := time.Date(2026, 6, 1, 12, 0, 0, 0, time.FixedZone("UTC+2", 2*3600))
	var sawTools bool
	SetExternalHooks(nil, func(_ config.Config, adapterName, id, file string, limit int, includeTools bool) ([]Turn, bool) {
		sawTools = includeTools
		if adapterName != "mock" || id != "e1" {
			return nil, true
		}
		return []Turn{
			{Role: "system", Text: "system banner", Time: ts},
			{Role: "user", Text: "ask"},
			{Role: "screen", Text: "raw terminal screen"},
			{Role: "toolResult", Text: "raw tool output"},
			{Role: "tool", Text: "visible tool notice", Time: ts},
			{Role: "error", Text: "api error"},
			{Role: "assistant", Text: "   "},
			{Role: "assistant", Text: "answer", Time: ts},
		}, true
	})

	msgs, handled, err := ReadExternalCanonicalMessages(t.Context(), config.Config{}, "mock", "e1", "")
	if err != nil || !handled || sawTools {
		t.Fatalf("external read: handled=%v sawTools=%v err=%v", handled, sawTools, err)
	}
	if len(msgs) != 4 {
		t.Fatalf("want 4 canonical messages, got %+v", msgs)
	}
	if msgs[0].Role != "system" || msgs[1].Role != "user" || msgs[2].Role != "tool" || msgs[3].Role != "assistant" || msgs[3].Text != "answer" {
		t.Fatalf("unexpected external messages: %+v", msgs)
	}
	if msgs[0].Timestamp.Location() != time.UTC || !msgs[0].Timestamp.Equal(ts) {
		t.Fatalf("expected UTC timestamp, got %v", msgs[0].Timestamp)
	}
}

func TestReadCanonicalMessagesFiltersClaudeIsMetaAndCodexInternalPreservingMixed(t *testing.T) {
	ctx := t.Context()

	t.Run("claude_isMeta_filtered_and_mixed_blocks_preserved", func(t *testing.T) {
		raw := strings.Join([]string{
			`{"type":"user","isMeta":true,"timestamp":"2026-06-01T00:00:00Z","message":{"role":"user","content":"Caveat: injected meta string"}}`,
			`{"type":"user","isMeta":true,"timestamp":"2026-06-01T00:00:01Z","message":{"role":"user","content":[{"type":"text","text":"skill prompt expansion"}]}}`,
			`{"type":"assistant","isMeta":true,"timestamp":"2026-06-01T00:00:02Z","message":{"role":"assistant","content":"internal meta reply"}}`,
			`{"type":"user","isMeta":false,"timestamp":"2026-06-01T00:00:03Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"secret-tool"},{"type":"text","text":"visible follow-up"}]}}`,
			`{"type":"user","timestamp":"2026-06-01T00:00:04Z","message":{"role":"user","content":"normal prompt mentioning isMeta"}}`,
		}, "\n") + "\n"
		var got []CanonicalMessage
		res, err := ReadCanonicalMessagesStrict(ctx, "claude", "c-meta", strings.NewReader(raw), "", func(m CanonicalMessage) error {
			got = append(got, m)
			return nil
		})
		if err != nil || !res.Checkpoint.CanAppend {
			t.Fatalf("claude isMeta read: res=%+v err=%v", res, err)
		}
		if len(got) != 2 || got[0].Text != "visible follow-up" || got[1].Text != "normal prompt mentioning isMeta" {
			t.Fatalf("unexpected claude messages: %+v", got)
		}
	})

	t.Run("codex_internal_envelopes_filtered_and_mixed_visible_preserved", func(t *testing.T) {
		raw := strings.Join([]string{
			// Pure internal records -> excluded completely.
			`{"timestamp":"2026-06-01T00:00:00Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"# AGENTS.md instructions for /repo\n\n<INSTRUCTIONS>\nSecret repo rules\n</INSTRUCTIONS>"}]}}`,
			`{"timestamp":"2026-06-01T00:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>\n  <cwd>/repo</cwd>\n</environment_context>"}]}}`,
			`{"timestamp":"2026-06-01T00:00:02Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<permissions instructions>\nallow all\n</permissions instructions>"}]}}`,
			`{"timestamp":"2026-06-01T00:00:03Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<user_instructions>\nbe concise\n</user_instructions>"}]}}`,
			// Mixed multi-block array -> keep only visible block.
			`{"timestamp":"2026-06-01T00:00:04Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>\n<cwd>/repo</cwd>\n</environment_context>"},{"type":"input_text","text":"Fix the failing build"}]}}`,
			// Mixed single text block with stacked leading envelopes + visible text.
			`{"timestamp":"2026-06-01T00:00:05Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"# AGENTS.md instructions for /repo\n\n<INSTRUCTIONS>\nRule 1\n</INSTRUCTIONS>\n\n<environment_context>\n<cwd>/repo</cwd>\n</environment_context>\n\nRun unit tests"}]}}`,
			// Mixed single text block with visible text + trailing envelope on its own line.
			`{"timestamp":"2026-06-01T00:00:06Z","type":"response_item","payload":{"type":"message","role":"user","content":"Check diff\n\n<environment_context>\n<cwd>/repo</cwd>\n</environment_context>"}}`,
			// Genuine user prose mentioning AGENTS.md or inline tags -> preserved intact.
			`{"timestamp":"2026-06-01T00:00:07Z","type":"response_item","payload":{"type":"message","role":"user","content":"# AGENTS.md is being ignored"}}`,
			`{"timestamp":"2026-06-01T00:00:08Z","type":"response_item","payload":{"type":"message","role":"user","content":"Why does Codex emit <environment_context>foo</environment_context>?"}}`,
			// Assistant quoting an envelope -> preserved intact.
			`{"timestamp":"2026-06-01T00:00:09Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"<environment_context>\nexample\n</environment_context>"}]}}`,
		}, "\n") + "\n"
		var got []CanonicalMessage
		res, err := ReadCanonicalMessagesStrict(ctx, "codex", "x-internal", strings.NewReader(raw), "", func(m CanonicalMessage) error {
			got = append(got, m)
			return nil
		})
		if err != nil || !res.Checkpoint.CanAppend {
			t.Fatalf("codex internal read: res=%+v err=%v", res, err)
		}
		want := []struct {
			role string
			text string
		}{
			{"user", "Fix the failing build"},
			{"user", "Run unit tests"},
			{"user", "Check diff"},
			{"user", "# AGENTS.md is being ignored"},
			{"user", "Why does Codex emit <environment_context>foo</environment_context>?"},
			{"assistant", "<environment_context>\nexample\n</environment_context>"},
		}
		if len(got) != len(want) {
			t.Fatalf("codex got %d messages (%+v), want %d", len(got), got, len(want))
		}
		for i, w := range want {
			if got[i].Role != w.role || got[i].Text != w.text {
				t.Fatalf("codex[%d] = (%q, %q), want (%q, %q)", i, got[i].Role, got[i].Text, w.role, w.text)
			}
		}
	})
}
