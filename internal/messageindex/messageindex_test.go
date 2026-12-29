package messageindex

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/messageorigin"
	"github.com/agentswitch-org/ax/internal/session"
	_ "modernc.org/sqlite"
)

func isolateEnv(t testing.TB) string {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	cacheDir := filepath.Join(root, "cache")
	stateDir := filepath.Join(root, "state")
	cfgDir := filepath.Join(root, "config")
	for _, d := range []string{home, cacheDir, stateDir, cfgDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CACHE_HOME", cacheDir)
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("AX_CONFIG", filepath.Join(cfgDir, "ax", "config.toml"))
	return root
}

func waitSettle() {
	time.Sleep(axdir.StampSubsecSlack() + 15*time.Millisecond)
}

func writeFixtureFile(t testing.TB, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func collectScan(t testing.TB, ctx context.Context, cfg config.Config, sessions []session.Session, opts Options) ([]Message, scanMetrics) {
	t.Helper()
	var gotMetrics scanMetrics
	metricsHookMu.Lock()
	prev := metricsHook
	metricsHook = func(m scanMetrics) { gotMetrics = m }
	metricsHookMu.Unlock()
	defer func() {
		metricsHookMu.Lock()
		metricsHook = prev
		metricsHookMu.Unlock()
	}()

	var msgs []Message
	if err := Scan(ctx, cfg, sessions, opts, func(m Message) error {
		msgs = append(msgs, m)
		return nil
	}); err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	return msgs, gotMetrics
}

func TestScanAllHarnessesCanonicalSemanticsAndExclusions(t *testing.T) {
	root := isolateEnv(t)
	ctx := t.Context()

	// 1. Claude fixture.
	claudePath := filepath.Join(root, "claude", "c1.jsonl")
	writeFixtureFile(t, claudePath, strings.Join([]string{
		`{"type":"system","subtype":"api_error","timestamp":"2026-06-01T01:00:00Z","error":{"message":"SECRET_CLAUDE_SYS"}}`,
		`{"type":"user","timestamp":"2026-06-01T01:00:01Z","message":{"role":"user","content":"claude prompt"}}`,
		`{"type":"assistant","timestamp":"2026-06-01T01:00:02Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"SECRET_CLAUDE_THINK"},{"type":"tool_use","id":"tu1","name":"Bash","input":{"command":"SECRET_CLAUDE_CMD"}},{"type":"text","text":"claude reply"}]}}`,
		`{"type":"user","timestamp":"2026-06-01T01:00:03Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":"SECRET_CLAUDE_TOOL_OUT"}]}}`,
		`{"type":"assistant","timestamp":"2026-06-01T01:00:04Z","isApiErrorMessage":true,"error":"rate_limit","message":{"role":"assistant","model":"<synthetic>","content":[{"type":"text","text":"SECRET_CLAUDE_ERR"}]}}`,
	}, "\n")+"\n")

	// Unauthorized sibling transcript in the same directory must never be scanned.
	writeFixtureFile(t, filepath.Join(root, "claude", "unauthorized.jsonl"),
		`{"type":"user","timestamp":"2026-06-01T01:00:01Z","message":{"role":"user","content":"SECRET_UNAUTH_SESSION"}}`+"\n")

	// 2. Pi fixture with visible system and tool role turns.
	piPath := filepath.Join(root, "pi", "p1.jsonl")
	writeFixtureFile(t, piPath, strings.Join([]string{
		`{"type":"session","id":"p1","cwd":"/work"}`,
		`{"type":"message","timestamp":"2026-06-01T02:00:00Z","message":{"role":"system","content":"pi system note"}}`,
		`{"type":"message","timestamp":"2026-06-01T02:00:01Z","message":{"role":"user","content":"pi prompt"}}`,
		`{"type":"message","timestamp":"2026-06-01T02:00:02Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"SECRET_PI_THINK"},{"type":"toolCall","id":"pc1","name":"read","arguments":{"path":"SECRET_PI_ARG"}},{"type":"text","text":"pi reply"}]}}`,
		`{"type":"message","timestamp":"2026-06-01T02:00:03Z","message":{"role":"toolResult","toolCallId":"pc1","content":"SECRET_PI_TOOLRES"}}`,
		`{"type":"message","timestamp":"2026-06-01T02:00:04Z","message":{"role":"tool","content":"pi visible tool"}}`,
	}, "\n")+"\n")

	// 3. Real OMP fixture with mutable title header.
	ompPath := filepath.Join(root, "omp", "o1.jsonl")
	writeFixtureFile(t, ompPath, strings.Join([]string{
		`{"type":"title","v":1,"title":"OMP Work","pad":"     "}`,
		`{"type":"session","version":3,"id":"o1","cwd":"/work"}`,
		`{"type":"model_change","model":"example/small"}`,
		`{"type":"message","timestamp":"2026-06-01T03:00:01Z","message":{"role":"user","content":[{"type":"text","text":"omp prompt"}]}}`,
		`{"type":"message","timestamp":"2026-06-01T03:00:02Z","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"thinking","thinking":"SECRET_OMP_THINK"},{"type":"toolCall","id":"oc1","name":"bash","arguments":{"command":"SECRET_OMP_CMD"}},{"type":"text","text":"omp working"}]}}`,
		`{"type":"message","timestamp":"2026-06-01T03:00:03Z","message":{"role":"toolResult","toolCallId":"oc1","content":"SECRET_OMP_TOOLRES"}}`,
		`{"type":"message","timestamp":"2026-06-01T03:00:04Z","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"omp final"}]}}`,
		`{"type":"custom","customType":"session_exit","data":{"text":"SECRET_OMP_CUSTOM"}}`,
	}, "\n")+"\n")

	// 4. Codex fixture.
	codexPath := filepath.Join(root, "codex", "x1.jsonl")
	writeFixtureFile(t, codexPath, strings.Join([]string{
		`{"timestamp":"2026-06-01T04:00:00Z","type":"session_meta","payload":{"id":"x1","cwd":"/work"}}`,
		`{"timestamp":"2026-06-01T04:00:01Z","type":"response_item","payload":{"type":"message","role":"developer","content":[{"type":"input_text","text":"SECRET_CODEX_DEV"}]}}`,
		`{"timestamp":"2026-06-01T04:00:02Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"codex prompt"}]}}`,
		`{"timestamp":"2026-06-01T04:00:03Z","type":"event_msg","payload":{"type":"agent_reasoning","text":"SECRET_CODEX_REASON"}}`,
		`{"timestamp":"2026-06-01T04:00:04Z","type":"response_item","payload":{"type":"function_call","call_id":"k1","name":"exec_command","arguments":"{\"cmd\":\"SECRET_CODEX_CMD\"}"}}`,
		`{"timestamp":"2026-06-01T04:00:05Z","type":"response_item","payload":{"type":"function_call_output","call_id":"k1","output":"SECRET_CODEX_OUT"}}`,
		`{"timestamp":"2026-06-01T04:00:06Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"codex reply"}]}}`,
	}, "\n")+"\n")

	// 5. Antigravity fixture.
	agyPath := filepath.Join(root, "agy", "transcript_full.jsonl")
	writeFixtureFile(t, agyPath, strings.Join([]string{
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-06-01T05:00:01Z","content":"<USER_REQUEST>\nagy clean prompt\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nSECRET_AGY_META\n</ADDITIONAL_METADATA>"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-06-01T05:00:02Z","thinking":"SECRET_AGY_THINK","tool_calls":[{"name":"run_command","args":{"CommandLine":"SECRET_AGY_CMD"}}],"content":"agy reply"}`,
		`{"step_index":2,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-06-01T05:00:03Z","content":"SECRET_AGY_TOOL_OUT"}`,
		`{"step_index":3,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-06-01T05:00:04Z","content":"SECRET_AGY_SYS"}`,
	}, "\n")+"\n")

	// 6. Grok fixture (updates.jsonl + forbidden chat_history.jsonl sibling).
	grokDir := filepath.Join(root, "grok", "g1")
	grokPath := filepath.Join(grokDir, "updates.jsonl")
	writeFixtureFile(t, filepath.Join(grokDir, "chat_history.jsonl"), `{"type":"system","content":"SECRET_GROK_HISTORY"}`+"\n")
	writeFixtureFile(t, grokPath, strings.Join([]string{
		`{"method":"session/update","timestamp_us":1780293601000000,"params":{"sessionId":"g1","update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"grok "}}}}`,
		`{"method":"session/update","timestamp_us":1780293601500000,"params":{"sessionId":"g1","update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"prompt"}}}}`,
		`{"method":"session/update","timestamp_us":1780293602000000,"params":{"sessionId":"other","update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"SECRET_GROK_OTHER"}}}}`,
		`{"method":"session/update","timestamp_us":1780293602500000,"params":{"sessionId":"g1","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"SECRET_GROK_THOUGHT"}}}}`,
		`{"method":"session/update","timestamp_us":1780293603000000,"params":{"sessionId":"g1","update":{"sessionUpdate":"tool_call","toolCallId":"gt1","name":"shell","rawInput":{"command":"SECRET_GROK_CMD"}}}}`,
		`{"method":"session/update","timestamp_us":1780293604000000,"params":{"sessionId":"g1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"grok reply"}}}}`,
		`{"method":"_x.ai/session/update","timestamp_us":1780293605000000,"params":{"sessionId":"g1","update":{"sessionUpdate":"turn_completed"}}}`,
	}, "\n")+"\n")

	// 7. OpenCode v2 and v1 fixtures.
	ocV2Path := filepath.Join(root, "opencode", "v2.db")
	if err := os.MkdirAll(filepath.Dir(ocV2Path), 0o700); err != nil {
		t.Fatal(err)
	}
	ocV2DB, err := sql.Open("sqlite", ocV2Path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ocV2DB.Exec(`
		CREATE TABLE session_v2 (id TEXT PRIMARY KEY);
		CREATE TABLE session_message (id TEXT, session_id TEXT, type TEXT, seq INT, time_created INT, data TEXT);
		CREATE TABLE session_part (message_id TEXT, session_id TEXT, ordinal INT, type TEXT, data TEXT);
		INSERT INTO session_v2 VALUES ('oc2');
		INSERT INTO session_message VALUES
			('m1','oc2','user',1,1780297201000,'{"text":"oc2 prompt"}'),
			('m2','oc2','assistant',2,1780297202000,'{}');
		INSERT INTO session_part VALUES
			('m2','oc2',0,'reasoning','{"type":"reasoning","text":"SECRET_OC2_REASON"}'),
			('m2','oc2',1,'text','{"type":"text","text":"oc2 reply"}'),
			('m2','oc2',2,'tool','{"type":"tool","tool":"bash","state":{"output":"SECRET_OC2_TOOL"}}'),
			('m2','oc2',3,'text','{"type":"text","text":"SECRET_OC2_SYNTH","synthetic":true}');
	`); err != nil {
		t.Fatal(err)
	}
	_ = ocV2DB.Close()
	// Plain-text sidecar must never be read for OpenCode.
	ocSidecar := filepath.Join(root, "opencode", "sidecar.txt")
	writeFixtureFile(t, ocSidecar, "SECRET_OC_SIDECAR\n")

	ocV1Path := filepath.Join(root, "opencode", "v1.db")
	ocV1DB, err := sql.Open("sqlite", ocV1Path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ocV1DB.Exec(`
		CREATE TABLE session (id TEXT PRIMARY KEY);
		CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT, time_created INT, data TEXT);
		CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT, session_id TEXT, time_created INT, data TEXT);
		INSERT INTO session VALUES ('oc1');
		INSERT INTO message VALUES
			('u1','oc1',1780297301000,'{"role":"user"}'),
			('a1','oc1',1780297302000,'{"role":"assistant"}'),
			('s1','oc1',1780297303000,'{"role":"system"}');
		INSERT INTO part VALUES
			('p1','u1','oc1',1,'{"type":"text","text":"oc1 prompt"}'),
			('p2','a1','oc1',2,'{"type":"text","text":"oc1 reply"}'),
			('p3','a1','oc1',3,'{"type":"text","text":"SECRET_OC1_SYNTH","synthetic":true}');
	`); err != nil {
		t.Fatal(err)
	}
	_ = ocV1DB.Close()

	// 8. External adapter fixture (with visible tool/system + excluded screen).
	t.Cleanup(func() { session.SetExternalHooks(nil, nil) })
	adapterTS := time.Date(2026, 6, 1, 8, 0, 0, 0, time.UTC)
	session.SetExternalHooks(nil, func(_ config.Config, adapterName, id, file string, limit int, includeTools bool) ([]session.Turn, bool) {
		if adapterName != "mockext" || id != "ext1" {
			return nil, true
		}
		if includeTools {
			t.Errorf("external adapter called with includeTools=true")
		}
		return []session.Turn{
			{Role: "system", Text: "ext system", Time: adapterTS},
			{Role: "user", Text: "ext prompt", Time: adapterTS.Add(time.Second)},
			{Role: "screen", Text: "SECRET_EXT_SCREEN", Time: adapterTS.Add(2 * time.Second)},
			{Role: "tool", Text: "ext visible tool", Time: adapterTS.Add(3 * time.Second)},
			{Role: "assistant", Text: "ext reply", Time: adapterTS.Add(4 * time.Second)},
		}, true
	})

	sessions := []session.Session{
		{Details: session.Details{ID: "c1", Harness: "claude"}, Format: "claude", File: claudePath},
		{Details: session.Details{ID: "p1", Harness: "pi"}, Format: "pi", File: piPath},
		{Details: session.Details{ID: "o1", Harness: "omp"}, Format: "omp", File: ompPath},
		{Details: session.Details{ID: "x1", Harness: "codex"}, Format: "codex", File: codexPath},
		{Details: session.Details{ID: "a1", Harness: "agy"}, Format: "agy", File: agyPath},
		{Details: session.Details{ID: "g1", Harness: "grok"}, Format: "grok", File: grokPath},
		{Details: session.Details{ID: "oc2", Harness: "opencode"}, Format: "opencode", Database: ocV2Path, File: ocSidecar, Isolated: true},
		{Details: session.Details{ID: "oc1", Harness: "opencode"}, Format: "opencode", Database: ocV1Path, Isolated: false},
		{Details: session.Details{ID: "ext1", Harness: "mockext"}, Format: "adapter:mockext"},
		// Excluded rows: remote, non-agent, live pane, ambiguous, invalid ID.
		{Details: session.Details{ID: "rem1", Harness: "claude"}, Host: "peer-a", Format: "claude", File: claudePath},
		{Details: session.Details{ID: "na1", Harness: "claude"}, NonAgent: true, Format: "claude", File: claudePath},
		{Details: session.Details{ID: "lp1", Harness: "claude"}, LivePane: "%1", Format: "claude", File: claudePath},
		{Details: session.Details{ID: "amb1", Harness: "claude"}, AmbiguousHistory: true, Format: "claude", File: claudePath},
		{Details: session.Details{ID: "../bad", Harness: "claude"}, Format: "claude", File: claudePath},
	}

	msgs, _ := collectScan(t, ctx, config.Config{}, sessions, Options{})

	bySession := map[string][]Message{}
	for _, m := range msgs {
		if strings.Contains(m.Content, "SECRET_") {
			t.Fatalf("leaked private/excluded content in %+v", m)
		}
		if m.SenderSessionID != "" {
			t.Fatalf("expected empty SenderSessionID, got %+v", m)
		}
		if m.Seq < 1 {
			t.Fatalf("expected 1-based Seq, got %+v", m)
		}
		switch m.Role {
		case "assistant":
			if m.Origin != "agent" {
				t.Fatalf("assistant origin = %q, want agent", m.Origin)
			}
		case "tool", "system":
			if m.Origin != "automation" {
				t.Fatalf("%s origin = %q, want automation", m.Role, m.Origin)
			}
		case "user":
			if m.Origin != "unknown" {
				t.Fatalf("user origin = %q, want unknown (never infer human)", m.Origin)
			}
		default:
			t.Fatalf("unexpected canonical role %q in %+v", m.Role, m)
		}
		bySession[m.SessionID] = append(bySession[m.SessionID], m)
	}

	wantCounts := map[string]int{
		"a1": 2, "c1": 2, "ext1": 4, "g1": 2, "o1": 3, "oc1": 2, "oc2": 2, "p1": 4, "x1": 2,
	}
	if len(bySession) != len(wantCounts) {
		t.Fatalf("emitted sessions = %d, want %d: keys=%v", len(bySession), len(wantCounts), bySession)
	}
	for sid, wantN := range wantCounts {
		got := bySession[sid]
		if len(got) != wantN {
			t.Fatalf("session %s: got %d messages, want %d: %+v", sid, len(got), wantN, got)
		}
		for i, m := range got {
			if m.Seq != i+1 {
				t.Fatalf("session %s[%d]: seq=%d, want %d", sid, i, m.Seq, i+1)
			}
		}
	}
	if bySession["a1"][0].Content != "agy clean prompt" {
		t.Fatalf("agy envelope not stripped: %+v", bySession["a1"][0])
	}
	if bySession["g1"][0].Content != "grok prompt" {
		t.Fatalf("grok chunks not coalesced: %+v", bySession["g1"][0])
	}
	if bySession["p1"][0].Role != "system" || bySession["p1"][0].Origin != "automation" || bySession["p1"][3].Role != "tool" || bySession["p1"][3].Origin != "automation" {
		t.Fatalf("pi visible system/tool roles wrong: %+v", bySession["p1"])
	}
	if bySession["ext1"][0].Role != "system" || bySession["ext1"][2].Role != "tool" {
		t.Fatalf("adapter visible system/tool roles wrong: %+v", bySession["ext1"])
	}
}

func TestScanLateSendReceiptIsVisibleInCachedSearchAndLatest(t *testing.T) {
	path := filepath.Join(isolateEnv(t), "receipt.jsonl")
	when := time.Now().UTC()
	writeFixtureFile(t, path, fmt.Sprintf(`{"type":"message","timestamp":%q,"message":{"role":"user","content":"review plan"}}`+"\n", when.Format(time.RFC3339Nano)))
	sessions := []session.Session{{Details: session.Details{ID: "worker", Harness: "pi"}, Format: "pi", File: path}}
	before, _ := collectScan(t, t.Context(), config.Config{}, sessions, Options{})
	if len(before) != 1 || before[0].Origin != "unknown" {
		t.Fatalf("unverified turn: %+v", before)
	}
	if err := messageorigin.RecordSend(messageorigin.SendEvent{
		SessionID: "worker", Text: "review plan", SentAt: when, DeliveredAt: when,
		Origin: messageorigin.OriginAgent, SenderSessionID: "coordinator",
	}); err != nil {
		t.Fatal(err)
	}
	for _, opts := range []Options{{Contains: "review"}, {LatestOnly: true}} {
		rows, _ := collectScan(t, t.Context(), config.Config{}, sessions, opts)
		if len(rows) != 1 || rows[0].Origin != "agent" || rows[0].SenderSessionID != "coordinator" {
			t.Fatalf("missing attribution with %+v: %+v", opts, rows)
		}
	}
}

func TestScanLatestOnlyDeterminismAndTiebreaks(t *testing.T) {
	root := isolateEnv(t)
	ctx := t.Context()

	// Session 1: equal timestamps (seq tiebreak), out-of-order clock, timezone offset,
	// missing timestamp (NULLS LAST), whitespace-only turns, and system/tool roles.
	p1 := filepath.Join(root, "s1.jsonl")
	writeFixtureFile(t, p1, strings.Join([]string{
		`{"type":"message","timestamp":"2026-06-01T10:00:00Z","message":{"role":"system","content":"sys"}}`,
		`{"type":"message","timestamp":"2026-06-01T10:00:05Z","message":{"role":"user","content":"user-t5-seq2"}}`,
		`{"type":"message","timestamp":"2026-06-01T12:00:05+02:00","message":{"role":"user","content":"user-t5-seq3-winner"}}`,
		`{"type":"message","timestamp":"2026-06-01T10:00:01Z","message":{"role":"user","content":"user-older-seq4"}}`,
		`{"type":"message","message":{"role":"user","content":"user-missing-ts-seq5"}}`,
		`{"type":"message","timestamp":"2026-06-01T10:00:09Z","message":{"role":"user","content":"   \n\t  "}}`,
		`{"type":"message","timestamp":"2026-06-01T10:00:10Z","message":{"role":"assistant","content":"asst-t10-winner"}}`,
		`{"type":"message","timestamp":"2026-06-01T10:00:08Z","message":{"role":"assistant","content":"asst-t8-older"}}`,
		`{"type":"message","message":{"role":"assistant","content":"asst-missing-ts"}}`,
		`{"type":"message","timestamp":"2026-06-01T10:00:20Z","message":{"role":"tool","content":"tool-ignored-by-latest"}}`,
	}, "\n")+"\n")

	// Session 2: all missing timestamps -> deterministic highest seq wins.
	p2 := filepath.Join(root, "s2.jsonl")
	writeFixtureFile(t, p2, strings.Join([]string{
		`{"type":"message","message":{"role":"user","content":"null-u1"}}`,
		`{"type":"message","message":{"role":"user","content":"null-u2-winner"}}`,
		`{"type":"message","message":{"role":"assistant","content":"null-a1"}}`,
		`{"type":"message","message":{"role":"assistant","content":"null-a2-winner"}}`,
	}, "\n")+"\n")

	// Session 3: only user message (no assistant).
	p3 := filepath.Join(root, "s3.jsonl")
	writeFixtureFile(t, p3, `{"type":"message","timestamp":"2026-06-01T11:00:00Z","message":{"role":"user","content":"only-user"}}`+"\n")

	// Session 4: only system message -> 0 rows for LatestOnly.
	p4 := filepath.Join(root, "s4.jsonl")
	writeFixtureFile(t, p4, `{"type":"message","timestamp":"2026-06-01T11:00:00Z","message":{"role":"system","content":"only-system"}}`+"\n")

	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Harness: "pi"}, Format: "pi", File: p1},
		{Details: session.Details{ID: "s2", Harness: "pi"}, Format: "pi", File: p2},
		{Details: session.Details{ID: "s3", Harness: "pi"}, Format: "pi", File: p3},
		{Details: session.Details{ID: "s4", Harness: "pi"}, Format: "pi", File: p4},
	}

	// Contains MUST be ignored when LatestOnly is true.
	got, metrics := collectScan(t, ctx, config.Config{}, sessions, Options{LatestOnly: true, Contains: "does-not-exist-anywhere"})
	if metrics.QueryPath != "latest_only" {
		t.Fatalf("QueryPath = %q, want latest_only", metrics.QueryPath)
	}
	if len(got) != 5 {
		t.Fatalf("LatestOnly got %d rows, want 5: %+v", len(got), got)
	}

	// s1: user seq 3 (10:00:05Z), assistant seq 6 (10:00:10Z)
	if got[0].SessionID != "s1" || got[0].Role != "user" || got[0].Content != "user-t5-seq3-winner" || got[0].Seq != 3 || !got[0].Timestamp.Equal(time.Date(2026, 6, 1, 10, 0, 5, 0, time.UTC)) {
		t.Fatalf("s1 latest user = %+v", got[0])
	}
	if got[1].SessionID != "s1" || got[1].Role != "assistant" || got[1].Content != "asst-t10-winner" || got[1].Seq != 6 {
		t.Fatalf("s1 latest assistant = %+v", got[1])
	}
	// s2: both timestamps zero, highest seq wins.
	if got[2].SessionID != "s2" || got[2].Role != "user" || got[2].Content != "null-u2-winner" || got[2].Seq != 2 || !got[2].Timestamp.IsZero() {
		t.Fatalf("s2 latest user = %+v", got[2])
	}
	if got[3].SessionID != "s2" || got[3].Role != "assistant" || got[3].Content != "null-a2-winner" || got[3].Seq != 4 || !got[3].Timestamp.IsZero() {
		t.Fatalf("s2 latest assistant = %+v", got[3])
	}
	// s3: only user.
	if got[4].SessionID != "s3" || got[4].Role != "user" || got[4].Content != "only-user" || got[4].Seq != 1 {
		t.Fatalf("s3 latest user = %+v", got[4])
	}
}

func TestScanSnapshotPinnedAcrossCursors(t *testing.T) {
	root := isolateEnv(t)
	path := filepath.Join(root, "history.jsonl")
	const original = `{"type":"user","message":{"role":"user","content":"original"}}` + "\n"
	writeFixtureFile(t, path, original)
	sessions := []session.Session{{Details: session.Details{ID: "saved", Harness: "claude"}, Format: "claude", File: path}}
	snap, err := OpenSnapshot(t.Context(), config.Config{}, sessions)
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()

	// A writer commits before the first cursor even opens. Both the latest
	// view and repeated independent probes must see the original turn.
	writeFixtureFile(t, path, original+`{"type":"user","message":{"role":"user","content":"new"}}`+"\n")
	fresh, _ := collectScan(t, t.Context(), config.Config{}, sessions, Options{})
	if len(fresh) != 2 || fresh[1].Content != "new" {
		t.Fatalf("fresh scan = %+v", fresh)
	}
	for _, opts := range []Options{{LatestOnly: true}, {SessionID: "saved", Contains: "original"}, {}} {
		var got []Message
		err := snap.Scan(t.Context(), opts, func(m Message) error {
			got = append(got, m)
			return nil
		})
		if err != nil || len(got) != 1 || got[0] != fresh[0] {
			t.Fatalf("pinned scan %+v: rows=%+v err=%v", opts, got, err)
		}
	}
	if err := snap.Scan(t.Context(), Options{SessionID: "other"}, func(Message) error {
		return errors.New("unauthorized session")
	}); err != nil {
		t.Fatal(err)
	}
}

func TestScanMessageBounds(t *testing.T) {
	root := isolateEnv(t)
	ctx := t.Context()
	path := filepath.Join(root, "turns.jsonl")
	writeFixtureFile(t, path, `{"type":"user","timestamp":"1969-12-31T23:59:59.999999999Z","message":{"role":"user","content":"build before"}}
{"type":"assistant","timestamp":"1970-01-01T00:00:00Z","message":{"role":"assistant","content":"build assistant"}}
{"type":"user","timestamp":"1970-01-01T01:00:00.000000001+01:00","message":{"role":"user","content":"build later"}}
{"type":"user","timestamp":"1970-01-01T00:00:00Z","message":{"role":"user","content":"build epoch"}}
{"type":"user","message":{"role":"user","content":"build missing"}}
`)
	cfg := config.Config{}
	sessions := []session.Session{{Details: session.Details{ID: "turns", Harness: "claude"}, Format: "claude", File: path}}
	full, _ := collectScan(t, ctx, cfg, sessions, Options{})
	if len(full) != 5 || full[4].Timestamp != (time.Time{}) {
		t.Fatalf("fixture: %+v", full)
	}
	epoch := time.Unix(0, 0).UTC()
	opts := Options{Role: "user", MinTime: &epoch, MaxTime: new(epoch.Add(time.Nanosecond))}
	for _, needle := range []string{"", "BUILD", "bu"} {
		opts.Contains = needle
		got, m := collectScan(t, ctx, cfg, sessions, opts)
		if len(got) != 2 || got[0] != full[2] || got[1] != full[3] {
			t.Fatalf("needle=%q path=%s: want seq 3,4 in source order, got %+v", needle, m.QueryPath, got)
		}
	}
	for _, tc := range []struct {
		opts Options
		seq  int
	}{
		{Options{Role: "assistant", Contains: "build", OmitAttribution: true}, 2},
		{Options{MinSeq: new(int64(4)), MaxSeq: new(int64(4))}, 4},
		{Options{MaxTime: new(epoch.Add(-time.Nanosecond))}, 1},
		{Options{MinSeq: new(int64(5)), Role: "user", OmitAttribution: true}, 5},
	} {
		got, _ := collectScan(t, ctx, cfg, sessions, tc.opts)
		want := full[tc.seq-1]
		if tc.opts.OmitAttribution {
			want.Origin, want.SenderSessionID = "", ""
		}
		if len(got) != 1 || got[0] != want {
			t.Fatalf("%+v: got %+v want %+v", tc.opts, got, want)
		}
	}
	if got, _ := collectScan(t, ctx, cfg, sessions, Options{Role: "user' OR 1=1 --"}); len(got) != 0 {
		t.Fatalf("role was not treated as literal: %+v", got)
	}

	dbPath, err := resolveCacheDBPath(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	st, err := openStore(ctx, dbPath, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	targets, _ := buildScanTargets(sessions)
	for _, phrase := range []string{"", `"build"`} {
		query, args := messageQuery(targets, opts, phrase, false, false)
		rows, err := st.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		t.Logf("phrase=%q: %v", phrase, plan)
		if phrase == "" && !strings.Contains(strings.Join(plan, " "), "idx_messages_source_role_ts") {
			t.Fatalf("not using source/role/time index: %v", plan)
		}
		if phrase != "" && (len(plan) == 0 || !strings.Contains(plan[0], "VIRTUAL TABLE")) {
			t.Fatalf("repeated MATCH probes instead of driving with FTS: %v", plan)
		}
	}
}

func TestScanContainsFTS5SpecialCharsMultilineAndFallback(t *testing.T) {
	root := isolateEnv(t)
	ctx := t.Context()

	p := filepath.Join(root, "special.jsonl")
	lines := []string{
		`{"type":"user","timestamp":"2026-06-01T00:00:01Z","message":{"role":"user","content":"plain AlphaBeta message"}}`,
		`{"type":"assistant","timestamp":"2026-06-01T00:00:02Z","message":{"role":"assistant","content":"100% literal_underscore and \\backslash and 'single' quote"}}`,
		`{"type":"user","timestamp":"2026-06-01T00:00:03Z","message":{"role":"user","content":"say \"quoted\" and \"\"double\"\" and a\"b"}}`,
		`{"type":"assistant","timestamp":"2026-06-01T00:00:04Z","message":{"role":"assistant","content":"multi-line\nsecond line\twith tab"}}`,
		`{"type":"user","timestamp":"2026-06-01T00:00:05Z","message":{"role":"user","content":"ops (a*b) + c - d : e ^ f {g} [h] AND OR NOT NEAR"}}`,
		`{"type":"assistant","timestamp":"2026-06-01T00:00:06Z","message":{"role":"assistant","content":"Unicode Λambda ÜBER 日本語テスト"}}`,
		`{"type":"user","timestamp":"2026-06-01T00:00:07Z","message":{"role":"user","content":"with\u0000nul_marker_here"}}`,
	}
	writeFixtureFile(t, p, strings.Join(lines, "\n")+"\n")
	sessions := []session.Session{{Details: session.Details{ID: "sp1", Harness: "claude"}, Format: "claude", File: p}}

	cases := []struct {
		needle   string
		wantSeqs []int
		wantPath string
	}{
		{"alphabeta", []int{1}, "fts5_trigram"},
		{"ALPHABETA", []int{1}, "fts5_trigram"},
		{"100%", []int{2}, "fts5_trigram"},
		{"literal_underscore", []int{2}, "fts5_trigram"},
		{`\backslash`, []int{2}, "fts5_trigram"},
		{"'single'", []int{2}, "fts5_trigram"},
		{`"quoted"`, []int{3}, "fts5_trigram"},
		{`""double""`, []int{3}, "fts5_trigram"},
		{`a"b`, []int{3}, "fts5_trigram"},
		{"line\nsecond", []int{4}, "fts5_trigram"},
		{"line\twith", []int{4}, "fts5_trigram"},
		{"(a*b) + c - d : e ^ f", []int{5}, "fts5_trigram"},
		{"AND OR NOT NEAR", []int{5}, "fts5_trigram"},
		{"λambda", []int{6}, "fts5_trigram"},
		{"über", []int{6}, "fts5_trigram"},
		{"日本語", []int{6}, "fts5_trigram"},
		{"nul_marker", []int{7}, "fts5_trigram"},
		{"with\x00nul_marker", []int{7}, "fts5_trigram"},
		// Wildcard characters must be treated strictly as literals (no match for % as wildcard).
		{"plain%message", nil, "fts5_trigram"},
		{"plain_Alpha", nil, "fts5_trigram"},
		// Short literals (< 3 runes) must fall back cleanly with zero false negatives.
		{"%", []int{2}, "scan_fallback"},
		{"λa", []int{6}, "scan_fallback"},
		{"日本", []int{6}, "scan_fallback"},
		{"\x00n", []int{7}, "scan_fallback"},
	}

	for _, tc := range cases {
		got, metrics := collectScan(t, ctx, config.Config{}, sessions, Options{Contains: tc.needle})
		if metrics.QueryPath != tc.wantPath {
			t.Errorf("needle=%q: QueryPath=%q, want %q", tc.needle, metrics.QueryPath, tc.wantPath)
		}
		var gotSeqs []int
		for _, m := range got {
			gotSeqs = append(gotSeqs, m.Seq)
		}
		if fmt.Sprint(gotSeqs) != fmt.Sprint(tc.wantSeqs) {
			t.Errorf("needle=%q: seqs=%v, want %v", tc.needle, gotSeqs, tc.wantSeqs)
		}
	}

	// Verify SQLite EXPLAIN QUERY PLAN actually uses FTS5 virtual table index.
	dbPath, err := resolveCacheDBPath(config.Config{}, false)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", sqliteCacheURI(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	phrase, ok := buildFTSTrigramQuery("alphabeta")
	if !ok {
		t.Fatal("expected FTS5 trigram query")
	}
	rows, err := db.Query(`EXPLAIN QUERY PLAN SELECT m.id FROM messages_fts f JOIN messages m ON m.id = f.rowid WHERE messages_fts MATCH ?`, phrase)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	usedFTS := false
	for rows.Next() {
		var a, b, c int
		var detail string
		if err := rows.Scan(&a, &b, &c, &detail); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(strings.ToUpper(detail), "VIRTUAL TABLE INDEX") {
			usedFTS = true
		}
	}
	if !usedFTS {
		t.Fatal("expected FTS5 VIRTUAL TABLE INDEX in EXPLAIN QUERY PLAN")
	}
}

func TestScanIncrementalDeltaPartialEditsRotationDeletesAndWAL(t *testing.T) {
	root := isolateEnv(t)
	ctx := t.Context()

	claudePath := filepath.Join(root, "c1.jsonl")
	ompPath := filepath.Join(root, "o1.jsonl")
	grokPath := filepath.Join(root, "g1", "updates.jsonl")
	deletePath := filepath.Join(root, "del.jsonl")

	cRec1 := `{"type":"user","timestamp":"2026-06-01T00:00:01Z","message":{"role":"user","content":"first message"}}` + "\n"
	cRec2 := `{"type":"assistant","timestamp":"2026-06-01T00:00:02Z","message":{"role":"assistant","content":"second message"}}` + "\n"
	cPartial := `{"type":"user","timestamp":"2026-06-01T00:00:03Z","message":{"role":"user","content":"part`
	cPartialRest := `ial completed"}}` + "\n"

	ompTitle1 := `{"type":"title","v":1,"title":"Alpha Title","pad":"     "}` + "\n"
	ompTitle2 := `{"type":"title","v":1,"title":"Omega Title","pad":"     "}` + "\n"
	ompBody := `{"type":"session","version":3,"id":"o1","cwd":"/work"}` + "\n" +
		`{"type":"message","timestamp":"2026-06-01T00:00:01Z","message":{"role":"user","content":"omp one"}}` + "\n"

	grok1 := `{"method":"session/update","timestamp_us":1000000,"params":{"sessionId":"g1","update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"g-one"}}}}` + "\n" +
		`{"method":"_x.ai/session/update","timestamp_us":1100000,"params":{"sessionId":"g1","update":{"sessionUpdate":"turn_completed"}}}` + "\n"

	const deletedSentinel = "DELETED_SENTINEL_MUST_NOT_REMAIN_98765"
	writeFixtureFile(t, claudePath, cRec1+cPartial)
	writeFixtureFile(t, ompPath, ompTitle1+ompBody)
	writeFixtureFile(t, grokPath, grok1)
	writeFixtureFile(t, deletePath, `{"type":"user","timestamp":"2026-06-01T00:00:01Z","message":{"role":"user","content":"`+deletedSentinel+`"}}`+"\n")

	// OpenCode DB in WAL mode.
	ocPath := filepath.Join(root, "opencode.db")
	ocDB, err := sql.Open("sqlite", ocPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ocDB.Close()
	if _, err := ocDB.Exec(`
		PRAGMA journal_mode=WAL;
		CREATE TABLE session_v2 (id TEXT PRIMARY KEY);
		CREATE TABLE session_message (id TEXT, session_id TEXT, type TEXT, seq INT, time_created INT, data TEXT);
		CREATE TABLE session_part (message_id TEXT, session_id TEXT, ordinal INT, type TEXT, data TEXT);
		INSERT INTO session_v2 VALUES ('oc1'), ('oc_del');
		INSERT INTO session_message VALUES
			('m1','oc1','user',1,1000,'{"text":"wal-aaaa"}'),
			('m2','oc_del','user',1,1000,'{"text":"OC_DELETED_SENTINEL_12345"}');
	`); err != nil {
		t.Fatal(err)
	}

	// Settle files so warm cache path is exercised deterministically.
	waitSettle()

	sessions := []session.Session{
		{Details: session.Details{ID: "c1", Harness: "claude"}, Format: "claude", File: claudePath},
		{Details: session.Details{ID: "o1", Harness: "omp"}, Format: "omp", File: ompPath},
		{Details: session.Details{ID: "g1", Harness: "grok"}, Format: "grok", File: grokPath},
		{Details: session.Details{ID: "del1", Harness: "claude"}, Format: "claude", File: deletePath},
		{Details: session.Details{ID: "oc1", Harness: "opencode"}, Format: "opencode", Database: ocPath, Isolated: true},
		{Details: session.Details{ID: "oc_del", Harness: "opencode"}, Format: "opencode", Database: ocPath, Isolated: true},
	}

	// 1. Cold scan: all 6 read fully; c1 commits rec1 while leaving partial tail uncommitted.
	msgs, m := collectScan(t, ctx, config.Config{}, sessions, Options{})
	if m.FullReads != 6 || m.CacheHits != 0 || m.DeltaReads != 0 {
		t.Fatalf("cold metrics = %+v, want FullReads=6", m)
	}
	if len(msgs) != 6 {
		t.Fatalf("cold count = %d, want 6: %+v", len(msgs), msgs)
	}

	// 2. Warm scan: ZERO re-reads of unchanged transcripts!
	msgs2, m2 := collectScan(t, ctx, config.Config{}, sessions, Options{})
	if m2.FullReads != 0 || m2.DeltaReads != 0 || m2.CacheHits != 6 {
		t.Fatalf("warm metrics = %+v, want CacheHits=6", m2)
	}
	if len(msgs2) != len(msgs) {
		t.Fatalf("warm diverged from cold: %d vs %d", len(msgs2), len(msgs))
	}

	// 3. Complete partial record + append cRec2 on c1 -> must use append-only delta!
	f, err := os.OpenFile(claudePath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(cPartialRest + cRec2); err != nil {
		f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	// Append Grok turn after turn_completed -> must also use delta!
	gf, err := os.OpenFile(grokPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gf.WriteString(`{"method":"session/update","timestamp_us":2000000,"params":{"sessionId":"g1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"g-two"}}}}` + "\n" +
		`{"method":"_x.ai/session/update","timestamp_us":2100000,"params":{"sessionId":"g1","update":{"sessionUpdate":"turn_completed"}}}` + "\n"); err != nil {
		gf.Close()
		t.Fatal(err)
	}
	_ = gf.Close()

	waitSettle()
	msgs3, m3 := collectScan(t, ctx, config.Config{}, sessions, Options{})
	if m3.DeltaReads != 2 || m3.FullReads != 0 || m3.CacheHits != 4 {
		t.Fatalf("delta metrics = %+v, want DeltaReads=2 FullReads=0 CacheHits=4", m3)
	}
	var c1Msgs []Message
	for _, msg := range msgs3 {
		if msg.SessionID == "c1" {
			c1Msgs = append(c1Msgs, msg)
		}
	}
	if len(c1Msgs) != 3 || c1Msgs[0].Content != "first message" || c1Msgs[1].Content != "partial completed" || c1Msgs[2].Content != "second message" || c1Msgs[2].Seq != 3 {
		t.Fatalf("unexpected c1 after partial+append delta: %+v", c1Msgs)
	}

	// 4. OMP in-place same-size title rewrite + append -> prefix hash mismatch triggers safe full re-read!
	ompAdded := `{"type":"message","timestamp":"2026-06-01T00:00:05Z","message":{"role":"assistant","stopReason":"stop","content":"omp two"}}` + "\n"
	writeFixtureFile(t, ompPath, ompTitle2+ompBody+ompAdded)
	msgs4, m4 := collectScan(t, ctx, config.Config{}, sessions, Options{})
	if m4.FullReads != 1 {
		t.Fatalf("expected full reread on OMP in-place prefix edit, got %+v", m4)
	}
	var o1Count int
	for _, msg := range msgs4 {
		if msg.SessionID == "o1" {
			o1Count++
		}
	}
	if o1Count != 2 {
		t.Fatalf("omp count = %d, want 2", o1Count)
	}

	// 5. Same-size rewrite with identical mtime restored (os.Chtimes) on c1.
	origInfo, err := os.Stat(claudePath)
	if err != nil {
		t.Fatal(err)
	}
	rewritten := strings.Replace(cRec1+cPartial+cPartialRest+cRec2, "first message", "FIRST_EDITED!", 1)
	if len(rewritten) != int(origInfo.Size()) {
		t.Fatalf("fixture size mismatch: %d vs %d", len(rewritten), origInfo.Size())
	}
	writeFixtureFile(t, claudePath, rewritten)
	if err := os.Chtimes(claudePath, origInfo.ModTime(), origInfo.ModTime()); err != nil {
		t.Fatal(err)
	}
	gotC1, _ := collectScan(t, ctx, config.Config{}, sessions[:1], Options{})
	if len(gotC1) != 3 || gotC1[0].Content != "FIRST_EDITED!" {
		t.Fatalf("same-size same-mtime rewrite missed: %+v", gotC1)
	}

	// 6. Rotation (atomic rename replacing file with new inode and fewer turns).
	rotTmp := filepath.Join(root, "c1.rot")
	writeFixtureFile(t, rotTmp, `{"type":"user","timestamp":"2026-06-02T00:00:01Z","message":{"role":"user","content":"rotated fresh"}}`+"\n")
	if err := os.Rename(rotTmp, claudePath); err != nil {
		t.Fatal(err)
	}
	gotRot, _ := collectScan(t, ctx, config.Config{}, sessions[:1], Options{})
	if len(gotRot) != 1 || gotRot[0].Content != "rotated fresh" || gotRot[0].Seq != 1 {
		t.Fatalf("rotation not reflected cleanly: %+v", gotRot)
	}

	// 7. OpenCode live WAL same-size UPDATE + INSERT without checkpoint!
	if _, err := ocDB.Exec(`
		UPDATE session_message SET data='{"text":"wal-zzzz"}' WHERE id='m1';
		INSERT INTO session_message VALUES ('m3','oc1','assistant',2,2000,'{"content":[{"type":"text","text":"wal-reply"}]}');
		DELETE FROM session_v2 WHERE id='oc_del';
		DELETE FROM session_message WHERE session_id='oc_del';
	`); err != nil {
		t.Fatal(err)
	}
	gotOC, _ := collectScan(t, ctx, config.Config{}, []session.Session{sessions[4]}, Options{})
	if len(gotOC) != 2 || gotOC[0].Content != "wal-zzzz" || gotOC[1].Content != "wal-reply" {
		t.Fatalf("opencode WAL update missed: %+v", gotOC)
	}

	// 8. Filtered call must NEVER emit outside scope and MUST preserve still-existing sessions in cache.
	waitSettle()
	// Warm all remaining existing sessions.
	remaining := []session.Session{sessions[0], sessions[1], sessions[2], sessions[3], sessions[4]}
	_, _ = collectScan(t, ctx, config.Config{}, remaining, Options{})
	// Filtered call for only c1.
	filt, fm := collectScan(t, ctx, config.Config{}, []session.Session{sessions[0]}, Options{})
	if len(filt) != 1 || filt[0].SessionID != "c1" || fm.CacheHits != 1 {
		t.Fatalf("filtered call: rows=%+v metrics=%+v", filt, fm)
	}
	// Follow-up full call must still get cache hits for untouched sessions!
	_, fullAfterFilt := collectScan(t, ctx, config.Config{}, remaining, Options{})
	if fullAfterFilt.CacheHits != len(remaining) || fullAfterFilt.FullReads != 0 {
		t.Fatalf("filtered call evicted live cache entries: %+v", fullAfterFilt)
	}

	// 9. Delete del1 transcript file and refresh catalog without del1 -> deleted content must be scrubbed!
	if err := os.Remove(deletePath); err != nil {
		t.Fatal(err)
	}
	liveAfterDel := []session.Session{sessions[0], sessions[1], sessions[2], sessions[4]}
	_, _ = collectScan(t, ctx, config.Config{}, liveAfterDel, Options{})

	dbPath, err := resolveCacheDBPath(config.Config{}, false)
	if err != nil {
		t.Fatal(err)
	}
	rawDB, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	rawWAL, _ := os.ReadFile(dbPath + "-wal")
	for _, needle := range []string{deletedSentinel, strings.ToLower(deletedSentinel), "OC_DELETED_SENTINEL_12345", "oc_deleted_sentinel_12345"} {
		if bytes.Contains(rawDB, []byte(needle)) || bytes.Contains(rawWAL, []byte(needle)) {
			t.Fatalf("deleted content %q still retained in cache db/wal on disk", needle)
		}
	}
}

func TestScanUnavailableHistoriesDoNotPoisonInventoryAndPurgeStale(t *testing.T) {
	root := isolateEnv(t)
	ctx := t.Context()

	goodPath := filepath.Join(root, "good.jsonl")
	corruptLater := filepath.Join(root, "corrupt_later.jsonl")
	missingPath := filepath.Join(root, "missing.jsonl")
	dirAsFile := filepath.Join(root, "adir")
	if err := os.MkdirAll(dirAsFile, 0o700); err != nil {
		t.Fatal(err)
	}

	writeFixtureFile(t, goodPath, `{"type":"user","timestamp":"2026-06-01T00:00:01Z","message":{"role":"user","content":"good turn"}}`+"\n")
	writeFixtureFile(t, corruptLater, `{"type":"user","timestamp":"2026-06-01T00:00:01Z","message":{"role":"user","content":"STALE_BEFORE_CORRUPT"}}`+"\n")

	sessions := []session.Session{
		{Details: session.Details{ID: "good", Harness: "claude"}, Format: "claude", File: goodPath},
		{Details: session.Details{ID: "corrupt", Harness: "claude"}, Format: "claude", File: corruptLater},
		{Details: session.Details{ID: "missing", Harness: "claude"}, Format: "claude", File: missingPath},
		{Details: session.Details{ID: "dirfile", Harness: "claude"}, Format: "claude", File: dirAsFile},
		{Details: session.Details{ID: "unsup", Harness: "other"}, Format: "unknown-format", File: goodPath},
		// Colliding duplicate ID with two different files -> ambiguous, must not poison.
		{Details: session.Details{ID: "dup", Harness: "claude"}, Format: "claude", File: goodPath},
		{Details: session.Details{ID: "dup", Harness: "claude"}, Format: "claude", File: corruptLater},
	}

	got1, _ := collectScan(t, ctx, config.Config{}, sessions, Options{})
	if len(got1) != 2 {
		t.Fatalf("pass 1: got %d rows, want 2: %+v", len(got1), got1)
	}

	// Corrupt interior line of corruptLater; must not poison "good" AND must not serve stale "STALE_BEFORE_CORRUPT".
	writeFixtureFile(t, corruptLater,
		`{"type":"user","timestamp":"2026-06-01T00:00:01Z","message":{"role":"user","content":"ok"}}`+"\n"+
			"{broken interior json\n"+
			`{"type":"assistant","timestamp":"2026-06-01T00:00:02Z","message":{"role":"assistant","content":"after"}}`+"\n")

	got2, _ := collectScan(t, ctx, config.Config{}, sessions, Options{})
	if len(got2) != 1 || got2[0].SessionID != "good" || got2[0].Content != "good turn" {
		t.Fatalf("pass 2: expected only good session without stale corrupt rows, got %+v", got2)
	}
}

func TestScanPerConfigScopeIsolationAndCorruptCacheRebuild(t *testing.T) {
	root := isolateEnv(t)
	ctx := t.Context()

	p1 := filepath.Join(root, "s1.jsonl")
	p2 := filepath.Join(root, "s2.jsonl")
	writeFixtureFile(t, p1, `{"type":"user","timestamp":"2026-06-01T00:00:01Z","message":{"role":"user","content":"scope one"}}`+"\n")
	writeFixtureFile(t, p2, `{"type":"user","timestamp":"2026-06-01T00:00:01Z","message":{"role":"user","content":"scope two"}}`+"\n")

	cfg1 := config.Config{Harnesses: []config.Harness{{Name: "claude", Format: "claude", Glob: config.StringList{filepath.Join(root, "a", "*.jsonl")}}}}
	cfg2 := config.Config{Harnesses: []config.Harness{{Name: "claude", Format: "claude", Glob: config.StringList{filepath.Join(root, "b", "*.jsonl")}}}}

	db1, err := resolveCacheDBPath(cfg1, true)
	if err != nil {
		t.Fatal(err)
	}
	db2, err := resolveCacheDBPath(cfg2, true)
	if err != nil {
		t.Fatal(err)
	}
	if db1 == db2 {
		t.Fatalf("distinct configs resolved to identical cache db path %q", db1)
	}

	s1 := []session.Session{{Details: session.Details{ID: "s1", Harness: "claude"}, Format: "claude", File: p1}}
	got, _ := collectScan(t, ctx, cfg1, s1, Options{})
	if len(got) != 1 || got[0].Content != "scope one" {
		t.Fatalf("initial scan = %+v", got)
	}

	// Corrupt the local cache DB file on disk; Scan must rebuild automatically.
	if err := os.WriteFile(db1, []byte("not a valid sqlite database file at all"), 0o600); err != nil {
		t.Fatal(err)
	}
	gotRebuilt, m := collectScan(t, ctx, cfg1, s1, Options{})
	if len(gotRebuilt) != 1 || gotRebuilt[0].Content != "scope one" || m.FullReads != 1 {
		t.Fatalf("corrupt cache rebuild failed: rows=%+v metrics=%+v", gotRebuilt, m)
	}

	// Changing AX_CONFIG with identical Config struct also isolates the cache DB.
	t.Setenv("AX_CONFIG", filepath.Join(root, "alt-config.toml"))
	dbAlt, err := resolveCacheDBPath(cfg1, false)
	if err != nil {
		t.Fatal(err)
	}
	if dbAlt == db1 {
		t.Fatalf("AX_CONFIG change reused cache db path %q", db1)
	}
}

func TestScanSourceMoveAndEmptyCatalogDeleteScrub(t *testing.T) {
	root := isolateEnv(t)
	ctx := t.Context()

	oldPath := filepath.Join(root, "transcript_full.jsonl")
	newPath := filepath.Join(root, "transcript.jsonl")
	const oldSentinel = "OLD_SOURCE_SENTINEL_776655"
	const newSentinel = "NEW_SOURCE_SENTINEL_443322"
	writeFixtureFile(t, oldPath, `{"type":"USER_INPUT","created_at":"2026-06-01T00:00:01Z","content":"`+oldSentinel+`"}`+"\n")
	writeFixtureFile(t, newPath, `{"type":"USER_INPUT","created_at":"2026-06-01T00:00:02Z","content":"`+newSentinel+`"}`+"\n")

	// Index under oldPath first.
	got1, _ := collectScan(t, ctx, config.Config{}, []session.Session{
		{Details: session.Details{ID: "a1", Harness: "agy"}, Format: "antigravity", File: oldPath},
	}, Options{})
	if len(got1) != 1 || got1[0].Content != oldSentinel {
		t.Fatalf("pass 1: %+v", got1)
	}

	// Switch same Session ID to newPath while oldPath still exists on disk.
	got2, _ := collectScan(t, ctx, config.Config{}, []session.Session{
		{Details: session.Details{ID: "a1", Harness: "agy"}, Format: "antigravity", File: newPath},
	}, Options{})
	if len(got2) != 1 || got2[0].Content != newSentinel {
		t.Fatalf("source move kept stale rows: %+v", got2)
	}

	// Remove newPath and refresh with empty session slice -> deleted content must be scrubbed.
	if err := os.Remove(newPath); err != nil {
		t.Fatal(err)
	}
	got3, _ := collectScan(t, ctx, config.Config{}, nil, Options{})
	if len(got3) != 0 {
		t.Fatalf("expected 0 rows after empty catalog refresh, got %+v", got3)
	}
	dbPath, err := resolveCacheDBPath(config.Config{}, false)
	if err != nil {
		t.Fatal(err)
	}
	rawDB, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	rawWAL, _ := os.ReadFile(dbPath + "-wal")
	for _, s := range []string{oldSentinel, strings.ToLower(oldSentinel), newSentinel, strings.ToLower(newSentinel)} {
		if bytes.Contains(rawDB, []byte(s)) || bytes.Contains(rawWAL, []byte(s)) {
			t.Fatalf("scrubbed sentinel %q still present in db/wal", s)
		}
	}
}

func TestScanMultiBatchStreamingAndLargeScopeChunking(t *testing.T) {
	root := isolateEnv(t)
	ctx := t.Context()

	// 1. Single session with 600 messages (> writeBatchMaxRows=256) to exercise multi-batch streaming.
	bigPath := filepath.Join(root, "big.jsonl")
	var sb strings.Builder
	base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	for i := range 600 {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		fmt.Fprintf(&sb, `{"type":%q,"timestamp":%q,"message":{"role":%q,"content":"batch turn %04d"}}`+"\n",
			role, base.Add(time.Duration(i)*time.Second).Format(time.RFC3339), role, i+1)
	}
	writeFixtureFile(t, bigPath, sb.String())
	_ = os.Chtimes(bigPath, base, base)

	bigSess := []session.Session{{Details: session.Details{ID: "big", Harness: "claude"}, Format: "claude", File: bigPath}}
	gotAll, mAll := collectScan(t, ctx, config.Config{}, bigSess, Options{})
	if len(gotAll) != 600 || mAll.FullReads != 1 || gotAll[0].Seq != 1 || gotAll[599].Seq != 600 {
		t.Fatalf("big cold scan: len=%d metrics=%+v", len(gotAll), mAll)
	}
	gotLatest, mLatest := collectScan(t, ctx, config.Config{}, bigSess, Options{LatestOnly: true})
	if len(gotLatest) != 2 || mLatest.CacheHits != 1 || mLatest.QueryPath != "latest_only" || gotLatest[0].Seq != 599 || gotLatest[1].Seq != 600 {
		t.Fatalf("big latest: rows=%+v metrics=%+v", gotLatest, mLatest)
	}
	for _, opts := range []Options{{Contains: "batch turn"}, {Role: "user", MinTime: &base}} {
		got, _ := collectScan(t, ctx, config.Config{}, bigSess, opts)
		step := 1
		if opts.Role != "" {
			step = 2
		}
		if len(got) != len(gotAll)/step {
			t.Fatalf("broad scan %+v returned %d turns", opts, len(got))
		}
		for i, m := range got {
			if m != gotAll[i*step] {
				t.Fatalf("broad scan %+v at %d: got %+v, want %+v", opts, i, m, gotAll[i*step])
			}
		}
	}
	// Delta append 2 turns to the 600-turn session.
	f, err := os.OpenFile(bigPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(
		`{"type":"user","timestamp":"2026-06-01T00:20:01Z","message":{"role":"user","content":"delta turn 0601"}}` + "\n" +
			`{"type":"assistant","timestamp":"2026-06-01T00:20:02Z","message":{"role":"assistant","content":"delta turn 0602"}}` + "\n",
	)
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	gotLatest2, mDelta := collectScan(t, ctx, config.Config{}, bigSess, Options{LatestOnly: true})
	if mDelta.DeltaReads != 1 || len(gotLatest2) != 2 || gotLatest2[0].Seq != 601 || gotLatest2[1].Seq != 602 {
		t.Fatalf("big delta latest: rows=%+v metrics=%+v", gotLatest2, mDelta)
	}

	// 2. Large scope (> sqlChunkSize=256 sessions) to verify chunked IN and FTS5 scope filtering.
	const totalSessions = 270
	many := make([]session.Session, totalSessions)
	for i := range totalSessions {
		id := fmt.Sprintf("m-%04d", i)
		p := filepath.Join(root, "many", id+".jsonl")
		marker := "shared_token"
		if i == 265 {
			marker = "shared_token_outside_first_260"
		}
		writeFixtureFile(t, p, fmt.Sprintf(`{"type":"user","timestamp":"2026-06-01T00:00:01Z","message":{"role":"user","content":"msg %d %s"}}`+"\n", i, marker))
		_ = os.Chtimes(p, base, base)
		many[i] = session.Session{Details: session.Details{ID: id, Harness: "claude"}, Format: "claude", File: p}
	}
	// Index all 270 sessions.
	gotManyLatest, _ := collectScan(t, ctx, config.Config{}, many, Options{LatestOnly: true})
	if len(gotManyLatest) != totalSessions {
		t.Fatalf("large scope LatestOnly = %d, want %d", len(gotManyLatest), totalSessions)
	}
	// Query FTS5 Contains across 260 sessions (> 256) and ensure session 265 is NOT leaked!
	for _, opts := range []Options{{Contains: "shared_token"}, {Contains: "shared_token", Role: "user", OmitAttribution: true}} {
		gotScoped, mScoped := collectScan(t, ctx, config.Config{}, many[:260], opts)
		if mScoped.QueryPath != "fts5_trigram" || len(gotScoped) != 260 {
			t.Fatalf("large scope FTS5: len=%d metrics=%+v", len(gotScoped), mScoped)
		}
		for _, msg := range gotScoped {
			if msg.SessionID == "m-0265" {
				t.Fatalf("out-of-scope session leaked in >256 FTS5 scan: %+v", msg)
			}
		}
	}
}

func TestScanCancellationEarlyStopAndConcurrencyRace(t *testing.T) {
	root := isolateEnv(t)

	// Validation: nil emit returns error.
	if err := Scan(t.Context(), config.Config{}, nil, Options{}, nil); err == nil {
		t.Fatal("expected error for nil emit")
	}

	// Pre-canceled context.
	cctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Scan(cctx, config.Config{}, nil, Options{}, func(Message) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// Build 12 fixtures with multiple turns each.
	sessions := make([]session.Session, 12)
	for i := range sessions {
		id := fmt.Sprintf("sess-%02d", i)
		p := filepath.Join(root, id+".jsonl")
		var b strings.Builder
		for j := range 10 {
			role := "user"
			if j%2 == 1 {
				role = "assistant"
			}
			fmt.Fprintf(&b, `{"type":%q,"timestamp":"2026-06-01T00:%02d:%02dZ","message":{"role":%q,"content":"session %s turn %d needle_common"}}`+"\n", role, i, j, role, id, j)
		}
		writeFixtureFile(t, p, b.String())
		sessions[i] = session.Session{Details: session.Details{ID: id, Harness: "claude"}, Format: "claude", File: p}
	}

	// Early stop sentinel error from emit.
	errStop := errors.New("stop early")
	count := 0
	if err := Scan(t.Context(), config.Config{}, sessions, Options{}, func(Message) error {
		count++
		if count == 3 {
			return errStop
		}
		return nil
	}); !errors.Is(err, errStop) || count != 3 {
		t.Fatalf("early stop: err=%v count=%d", err, count)
	}

	// Mid-emit cancellation.
	mctx, mcancel := context.WithCancel(t.Context())
	seen := 0
	err := Scan(mctx, config.Config{}, sessions, Options{}, func(Message) error {
		seen++
		if seen == 5 {
			mcancel()
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("mid-emit cancel: err=%v", err)
	}

	// Concurrent readers and writers under -race.
	var wg sync.WaitGroup
	var errCount atomic.Int64
	errCh := make(chan error, 32)
	recordErr := func(e error) {
		if e != nil && !errors.Is(e, context.Canceled) {
			errCount.Add(1)
			select {
			case errCh <- e:
			default:
			}
		}
	}

	// 4 concurrent readers (full, LatestOnly, Contains FTS5, Contains fallback).
	for r := range 4 {
		wg.Go(func() {
			for iter := range 10 {
				var opts Options
				switch (r + iter) % 4 {
				case 0:
					opts = Options{}
				case 1:
					opts = Options{LatestOnly: true}
				case 2:
					opts = Options{Contains: "needle_common"}
				case 3:
					opts = Options{Contains: "rn"}
				}
				sub := sessions
				if iter%2 == 1 {
					sub = sessions[:6]
				}
				e := Scan(t.Context(), config.Config{}, sub, opts, func(m Message) error {
					if m.Seq < 1 || m.Content == "" {
						return fmt.Errorf("invalid emitted message: %+v", m)
					}
					return nil
				})
				recordErr(e)
			}
		})
	}

	// 2 concurrent writers appending to distinct transcript files and scanning.
	for w := range 2 {
		wg.Go(func() {
			idx := w
			p := sessions[idx].File
			for step := range 8 {
				f, oErr := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
				if oErr != nil {
					recordErr(oErr)
					return
				}
				line := fmt.Sprintf(`{"type":"assistant","timestamp":"2026-06-01T01:%02d:%02dZ","message":{"role":"assistant","content":"appended %d-%d needle_common"}}`+"\n", w, step, w, step)
				_, wErr := f.WriteString(line)
				_ = f.Close()
				if wErr != nil {
					recordErr(wErr)
					return
				}
				e := Scan(t.Context(), config.Config{}, sessions[idx:idx+1], Options{LatestOnly: true}, func(Message) error { return nil })
				recordErr(e)
			}
		})
	}

	wg.Wait()
	close(errCh)
	if errCount.Load() > 0 {
		t.Fatalf("concurrent race test saw %d errors, first: %v", errCount.Load(), <-errCh)
	}
}

func BenchmarkScanColdVsWarm(b *testing.B) {
	root := isolateEnv(b)
	ctx := b.Context()

	const numSessions = 24
	const turnsPerSession = 40
	sessions := make([]session.Session, numSessions)
	base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	for i := range numSessions {
		id := fmt.Sprintf("bench-%03d", i)
		p := filepath.Join(root, id+".jsonl")
		var sb strings.Builder
		for j := range turnsPerSession {
			role := "user"
			if j%2 == 1 {
				role = "assistant"
			}
			extra := ""
			if i == 7 && j == 25 {
				extra = " RARE_BENCH_MARKER_725"
			}
			fmt.Fprintf(&sb, `{"type":%q,"timestamp":%q,"message":{"role":%q,"content":"benchmark fixture session %d turn %d with representative conversational text%s"}}`+"\n",
				role, base.Add(time.Duration(i*100+j)*time.Second).Format(time.RFC3339), role, i, j, extra)
		}
		writeFixtureFile(b, p, sb.String())
		_ = os.Chtimes(p, base, base)
		sessions[i] = session.Session{Details: session.Details{ID: id, Harness: "claude"}, Format: "claude", File: p}
	}

	cfg := config.Config{}
	dbPath, err := resolveCacheDBPath(cfg, true)
	if err != nil {
		b.Fatal(err)
	}

	b.Run("cold_full", func(b *testing.B) {
		for b.Loop() {
			b.StopTimer()
			for _, p := range dbSidecarPaths(dbPath) {
				_ = os.Remove(p)
			}
			b.StartTimer()
			count := 0
			if err := Scan(ctx, cfg, sessions, Options{}, func(Message) error { count++; return nil }); err != nil {
				b.Fatal(err)
			}
			if count != numSessions*turnsPerSession {
				b.Fatalf("got %d rows", count)
			}
		}
	})

	// Prime cache once for warm benchmarks.
	if err := Scan(ctx, cfg, sessions, Options{}, func(Message) error { return nil }); err != nil {
		b.Fatal(err)
	}

	b.Run("warm_full", func(b *testing.B) {
		for b.Loop() {
			count := 0
			if err := Scan(ctx, cfg, sessions, Options{}, func(Message) error { count++; return nil }); err != nil {
				b.Fatal(err)
			}
			if count != numSessions*turnsPerSession {
				b.Fatalf("got %d rows", count)
			}
		}
	})

	b.Run("warm_latest_only", func(b *testing.B) {
		for b.Loop() {
			count := 0
			if err := Scan(ctx, cfg, sessions, Options{LatestOnly: true}, func(Message) error { count++; return nil }); err != nil {
				b.Fatal(err)
			}
			if count != numSessions*2 {
				b.Fatalf("got %d rows", count)
			}
		}
	})

	b.Run("warm_contains_fts5", func(b *testing.B) {
		for b.Loop() {
			count := 0
			if err := Scan(ctx, cfg, sessions, Options{Contains: "rare_bench_marker_725"}, func(Message) error { count++; return nil }); err != nil {
				b.Fatal(err)
			}
			if count != 1 {
				b.Fatalf("got %d rows", count)
			}
		}
	})
}

func TestScanOriginFilterIndependenceWarmAndLateEvidence(t *testing.T) {
	ctx := t.Context()

	runScenario := func(t *testing.T, lateEvidence bool) {
		t.Helper()
		root := isolateEnv(t)
		t0 := time.Date(2026, 12, 28, 12, 0, 10, 0, time.UTC)
		tAgent := t0.Add(2 * time.Minute)
		tHistoric := time.Date(2025, 1, 1, 8, 0, 0, 0, time.UTC)

		pHuman := filepath.Join(root, "s-human.jsonl")
		writeFixtureFile(t, pHuman, strings.Join([]string{
			fmt.Sprintf(`{"type":"message","timestamp":%q,"message":{"role":"user","content":"ancient historic alpha"}}`, tHistoric.Format(time.RFC3339Nano)),
			fmt.Sprintf(`{"type":"message","timestamp":%q,"message":{"role":"user","content":"first real human prompt"}}`, t0.Add(150*time.Millisecond).Format(time.RFC3339Nano)),
			fmt.Sprintf(`{"type":"message","timestamp":%q,"message":{"role":"assistant","content":"ack first"}}`, t0.Add(300*time.Millisecond).Format(time.RFC3339Nano)),
			fmt.Sprintf(`{"type":"message","timestamp":%q,"message":{"role":"user","content":"second unattributed followup zz"}}`, t0.Add(1200*time.Millisecond).Format(time.RFC3339Nano)),
		}, "\n")+"\n")

		pDupSend := filepath.Join(root, "s-dupsend.jsonl")
		writeFixtureFile(t, pDupSend, strings.Join([]string{
			fmt.Sprintf(`{"type":"message","timestamp":%q,"message":{"role":"user","content":"continue deployment"}}`, tAgent.Add(100*time.Millisecond).Format(time.RFC3339Nano)),
			fmt.Sprintf(`{"type":"message","timestamp":%q,"message":{"role":"user","content":"continue deployment"}}`, tAgent.Add(2500*time.Millisecond).Format(time.RFC3339Nano)),
		}, "\n")+"\n")

		sessions := []session.Session{
			{Details: session.Details{ID: "s-human", Harness: "pi"}, Format: "pi", File: pHuman},
			{Details: session.Details{ID: "s-dupsend", Harness: "pi"}, Format: "pi", File: pDupSend},
		}

		recordEvidence := func() {
			t.Helper()
			if err := messageorigin.RecordNativeSubmit("s-human", "0123456789abcdef0123456789abcdef", t0); err != nil {
				t.Fatalf("RecordNativeSubmit: %v", err)
			}
			if err := messageorigin.RecordSend(messageorigin.SendEvent{
				SessionID:       "s-dupsend",
				Origin:          messageorigin.OriginAgent,
				SenderSessionID: "coord-1",
				Text:            "continue deployment",
				SentAt:          tAgent,
				DeliveredAt:     tAgent.Add(20 * time.Millisecond),
			}); err != nil {
				t.Fatalf("RecordSend: %v", err)
			}
		}

		if !lateEvidence {
			// Warm evidence: persisted BEFORE initial index build.
			recordEvidence()
		}

		// Prime cache (for lateEvidence, cache is warmed BEFORE evidence exists).
		initial, _ := collectScan(t, ctx, config.Config{}, sessions, Options{})
		if lateEvidence {
			for _, m := range initial {
				if m.Role == "user" && m.Origin != "unknown" {
					t.Fatalf("expected unknown before late evidence: %+v", m)
				}
			}
			// Wait past settle window (or verify warm cache path) then write late evidence.
			recordEvidence()
		}

		// Full scan establishes ground truth per (SessionID, Seq).
		fullRows, fullMetrics := collectScan(t, ctx, config.Config{}, sessions, Options{})
		if lateEvidence && (fullMetrics.FullReads != 0 || fullMetrics.DeltaReads != 0) {
			t.Fatalf("late evidence triggered unnecessary transcript rebuild: %+v", fullMetrics)
		}
		type key struct {
			sid string
			seq int
		}
		truth := map[key]Message{}
		for _, m := range fullRows {
			truth[key{m.SessionID, m.Seq}] = m
		}

		// Check ground truth expectations explicitly:
		// s-human: seq=1 historic -> unknown, seq=2 real human -> human, seq=4 unattributed followup -> unknown.
		if got := truth[key{"s-human", 1}]; got.Origin != "unknown" {
			t.Fatalf("s-human seq=1 = %+v, want unknown", got)
		}
		if got := truth[key{"s-human", 2}]; got.Origin != "human" || got.SenderSessionID != "" {
			t.Fatalf("s-human seq=2 = %+v, want human", got)
		}
		if got := truth[key{"s-human", 4}]; got.Origin != "unknown" || got.SenderSessionID != "" {
			t.Fatalf("s-human seq=4 = %+v, want unknown", got)
		}
		// s-dupsend: seq=1 -> agent/coord-1, seq=2 duplicate -> unknown.
		if got := truth[key{"s-dupsend", 1}]; got.Origin != "agent" || got.SenderSessionID != "coord-1" {
			t.Fatalf("s-dupsend seq=1 = %+v, want agent/coord-1", got)
		}
		if got := truth[key{"s-dupsend", 2}]; got.Origin != "unknown" || got.SenderSessionID != "" {
			t.Fatalf("s-dupsend seq=2 = %+v, want unknown", got)
		}

		// Every filtered or latest-only query MUST agree 100% with Full scan on every emitted row!
		queries := []struct {
			name          string
			opts          Options
			wantRows      int
			wantMaxWinQry int
		}{
			// FTS5 trigram filter skipping the real human consumer (seq=2), emitting ONLY seq=4.
			{name: "contains_fts5_second_followup", opts: Options{Contains: "followup"}, wantRows: 1, wantMaxWinQry: 1},
			// Short-needle scan_fallback filter emitting ONLY seq=4.
			{name: "contains_short_fallback_zz", opts: Options{Contains: "zz"}, wantRows: 1, wantMaxWinQry: 1},
			// FTS5 trigram filter emitting ONLY the real human turn (seq=2).
			{name: "contains_fts5_first_human", opts: Options{Contains: "real human"}, wantRows: 1, wantMaxWinQry: 1},
			// FTS5 trigram filter matching ONLY the ancient historic turn (seq=1): ZERO origin window queries!
			{name: "contains_historic_zero_window_queries", opts: Options{Contains: "ancient historic"}, wantRows: 1, wantMaxWinQry: 0},
			// FTS5 trigram filter matching duplicate sends in s-dupsend.
			{name: "contains_fts5_dup_send", opts: Options{Contains: "deployment"}, wantRows: 2, wantMaxWinQry: 1},
			// The first turn consumes the receipt even when a bound hides it.
			{name: "bounded_dup_send", opts: Options{Role: "user", MinSeq: new(int64(2)), Contains: "deployment"}, wantRows: 1, wantMaxWinQry: 1},
			// LatestOnly emits s-human seq=4 (and seq=3 assistant) + s-dupsend seq=2 — MUST NOT mislabel either!
			{name: "latest_only", opts: Options{LatestOnly: true}, wantRows: 3, wantMaxWinQry: 2},
		}

		for _, q := range queries {
			rows, m := collectScan(t, ctx, config.Config{}, sessions, q.opts)
			if len(rows) != q.wantRows {
				t.Fatalf("%s: got %d rows (%+v), want %d", q.name, len(rows), rows, q.wantRows)
			}
			if m.OriginWindowQueries > q.wantMaxWinQry {
				t.Fatalf("%s: OriginWindowQueries = %d, want <= %d", q.name, m.OriginWindowQueries, q.wantMaxWinQry)
			}
			for _, r := range rows {
				want, ok := truth[key{r.SessionID, r.Seq}]
				if !ok {
					t.Fatalf("%s: emitted unexpected row %+v", q.name, r)
				}
				if r.Origin != want.Origin || r.SenderSessionID != want.SenderSessionID {
					t.Fatalf("%s: row (%s, seq=%d) got (%q, %q), want full-scan (%q, %q)",
						q.name, r.SessionID, r.Seq, r.Origin, r.SenderSessionID, want.Origin, want.SenderSessionID)
				}
			}
		}
	}

	t.Run("warm_evidence", func(t *testing.T) { runScenario(t, false) })
	t.Run("late_evidence", func(t *testing.T) { runScenario(t, true) })
}

func TestScanOriginDisjointWindowsAndIndexPlan(t *testing.T) {
	root := isolateEnv(t)
	ctx := t.Context()

	day1 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	day100 := time.Date(2026, 4, 11, 10, 0, 0, 0, time.UTC)
	day200 := time.Date(2026, 7, 20, 10, 0, 0, 0, time.UTC)

	var lines []string
	// 50 historic filler turns in between disjoint windows.
	for i := range 50 {
		ts := day1.Add(time.Duration(i+1) * 24 * time.Hour)
		lines = append(lines, fmt.Sprintf(`{"type":"message","timestamp":%q,"message":{"role":"user","content":"filler turn %d"}}`, ts.Format(time.RFC3339Nano), i))
	}
	// Window 1 at day100: real human turn + immediate unattributed followup.
	lines = append(lines,
		fmt.Sprintf(`{"type":"message","timestamp":%q,"message":{"role":"user","content":"day100 human turn"}}`, day100.Add(100*time.Millisecond).Format(time.RFC3339Nano)),
		fmt.Sprintf(`{"type":"message","timestamp":%q,"message":{"role":"user","content":"day100 unattributed"}}`, day100.Add(1500*time.Millisecond).Format(time.RFC3339Nano)),
	)
	// Window 2 at day200: real human turn + immediate unattributed latest turn.
	lines = append(lines,
		fmt.Sprintf(`{"type":"message","timestamp":%q,"message":{"role":"user","content":"day200 human turn"}}`, day200.Add(100*time.Millisecond).Format(time.RFC3339Nano)),
		fmt.Sprintf(`{"type":"message","timestamp":%q,"message":{"role":"user","content":"day200 unattributed latest"}}`, day200.Add(1500*time.Millisecond).Format(time.RFC3339Nano)),
	)

	p := filepath.Join(root, "multiwin.jsonl")
	writeFixtureFile(t, p, strings.Join(lines, "\n")+"\n")
	sessions := []session.Session{{Details: session.Details{ID: "multiwin", Harness: "pi"}, Format: "pi", File: p}}

	if err := messageorigin.RecordNativeSubmit("multiwin", "run1", day100); err != nil {
		t.Fatal(err)
	}
	if err := messageorigin.RecordNativeSubmit("multiwin", "run2", day200); err != nil {
		t.Fatal(err)
	}

	// LatestOnly hits ONLY the day200 window (1 window query, NOT 2) and must return unknown.
	latestRows, latestMetrics := collectScan(t, ctx, config.Config{}, sessions, Options{LatestOnly: true})
	if len(latestRows) != 1 || latestRows[0].Content != "day200 unattributed latest" || latestRows[0].Origin != "unknown" {
		t.Fatalf("LatestOnly = %+v, want unknown on day200 unattributed latest", latestRows)
	}
	if latestMetrics.OriginWindowQueries != 1 {
		t.Fatalf("LatestOnly OriginWindowQueries = %d, want 1 (single disjoint window)", latestMetrics.OriginWindowQueries)
	}

	// Contains on filler turn between windows runs 0 window queries.
	fillerRows, fillerMetrics := collectScan(t, ctx, config.Config{}, sessions, Options{Contains: "filler turn 25"})
	if len(fillerRows) != 1 || fillerRows[0].Origin != "unknown" || fillerMetrics.OriginWindowQueries != 0 {
		t.Fatalf("filler query = rows:%+v metrics:%+v, want unknown with 0 window queries", fillerRows, fillerMetrics)
	}

	// Verify SQLite uses idx_messages_source_role_ts for bounded window queries.
	dbPath, err := resolveCacheDBPath(config.Config{}, false)
	if err != nil {
		t.Fatalf("resolveCacheDBPath: %v", err)
	}
	st, err := openStore(ctx, dbPath, false)
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	defer st.Close()
	rows, err := st.db.QueryContext(ctx, `
		EXPLAIN QUERY PLAN
		SELECT seq, ts_sec, ts_nsec, content
		FROM messages
		WHERE source_key = ?
		  AND role = 'user'
		  AND ts_valid = 1
		  AND ts_sec >= ?
		  AND ts_sec <= ?
		  AND (ts_sec > ? OR ts_nsec >= ?)
		  AND (ts_sec < ? OR ts_nsec <= ?)
		ORDER BY ts_sec, ts_nsec, seq
		LIMIT 1025`,
		"k", int64(100), int64(200), int64(100), int64(0), int64(200), int64(0),
	)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	defer rows.Close()
	usedIdx := false
	var planLines []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		planLines = append(planLines, detail)
		if strings.Contains(detail, "idx_messages_source_role_ts") {
			usedIdx = true
		}
	}
	if !usedIdx {
		t.Fatalf("window query did not use idx_messages_source_role_ts; plan=%v", planLines)
	}
}

func TestScanFiltersClaudeIsMetaAndCodexInternalAndInvalidatesAffectedCaches(t *testing.T) {
	root := isolateEnv(t)
	ctx := t.Context()

	claudePath := filepath.Join(root, "c1.jsonl")
	writeFixtureFile(t, claudePath, strings.Join([]string{
		`{"type":"user","isMeta":true,"timestamp":"2026-06-01T00:00:00Z","message":{"role":"user","content":"hidden-claude-meta-secret"}}`,
		`{"type":"user","timestamp":"2026-06-01T00:00:01Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"secret-tool"},{"type":"text","text":"claude visible prompt"}]}}`,
	}, "\n")+"\n")

	codexPath := filepath.Join(root, "x1.jsonl")
	writeFixtureFile(t, codexPath, strings.Join([]string{
		`{"timestamp":"2026-06-01T00:00:00Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"# AGENTS.md instructions for /repo\n\n<INSTRUCTIONS>\nhidden-codex-agents-secret\n</INSTRUCTIONS>"}]}}`,
		`{"timestamp":"2026-06-01T00:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>\n<cwd>/hidden/codex/cwd</cwd>\n</environment_context>"},{"type":"input_text","text":"codex mixed visible prompt"}]}}`,
	}, "\n")+"\n")

	piPath := filepath.Join(root, "p1.jsonl")
	writeFixtureFile(t, piPath, `{"type":"message","timestamp":"2026-06-01T00:00:02Z","message":{"role":"user","content":"unaffected pi prompt"}}`+"\n")

	// Settle file mtimes so Pi can hit the warm settled fast path after upgrade.
	oldTime := time.Now().Add(-10 * time.Second)
	for _, p := range []string{claudePath, codexPath, piPath} {
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}

	sessions := []session.Session{
		{Details: session.Details{ID: "c1", Harness: "claude"}, Format: "claude", File: claudePath},
		{Details: session.Details{ID: "x1", Harness: "codex"}, Format: "codex", File: codexPath},
		{Details: session.Details{ID: "p1", Harness: "pi"}, Format: "pi", File: piPath},
	}

	// Prime cache first.
	if _, _ = collectScan(t, ctx, config.Config{}, sessions, Options{}); false {
	}

	// Simulate a pre-fix warm DB: remove canonical_version and inject stale
	// polluted Claude/Codex rows (including FTS5 tokens) while leaving Pi intact.
	dbPath, err := resolveCacheDBPath(config.Config{}, false)
	if err != nil {
		t.Fatal(err)
	}
	st, err := openStore(ctx, dbPath, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.withWriteTx(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `DELETE FROM meta WHERE key = 'canonical_version'`); err != nil {
			return err
		}
		claudeKey := makeSourceKey("claude", cleanAbsPath(claudePath), false, "c1")
		codexKey := makeSourceKey("codex", cleanAbsPath(codexPath), false, "x1")
		for _, item := range []struct{ sk, sid, txt string }{
			{claudeKey, "c1", "polluted-old-meta-token"},
			{codexKey, "x1", "polluted-old-env-token"},
		} {
			res, err := conn.ExecContext(ctx, `INSERT INTO messages(source_key, session_id, seq, ts_valid, ts_sec, ts_nsec, role, content, origin, sender_id) VALUES (?, ?, 99, 1, 1780272000, 0, 'user', ?, 'unknown', '')`, item.sk, item.sid, item.txt)
			if err != nil {
				return err
			}
			if st.hasFTS5 {
				id, _ := res.LastInsertId()
				if _, err := conn.ExecContext(ctx, `INSERT INTO messages_fts(rowid, content_lower) VALUES (?, ?)`, id, item.txt); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		st.Close()
		t.Fatal(err)
	}
	_ = st.Close()

	// Next Scan must invalidate ONLY Claude and Codex, keep Pi warm, and scrub old polluted rows.
	rows, metrics := collectScan(t, ctx, config.Config{}, sessions, Options{})
	if metrics.FullReads != 2 || metrics.CacheHits != 1 {
		t.Fatalf("expected 2 full reads (claude+codex invalidated) and 1 warm cache hit (pi), got %+v", metrics)
	}
	if len(rows) != 3 {
		t.Fatalf("expected 3 clean visible messages, got %+v", rows)
	}
	byID := map[string]Message{}
	for _, r := range rows {
		byID[r.SessionID] = r
	}
	if byID["c1"].Content != "claude visible prompt" {
		t.Fatalf("c1 = %+v, want 'claude visible prompt'", byID["c1"])
	}
	if byID["x1"].Content != "codex mixed visible prompt" {
		t.Fatalf("x1 = %+v, want 'codex mixed visible prompt'", byID["x1"])
	}
	if byID["p1"].Content != "unaffected pi prompt" {
		t.Fatalf("p1 = %+v, want 'unaffected pi prompt'", byID["p1"])
	}

	// Verify old polluted tokens and filtered secrets cannot be found via FTS5.
	for _, forbidden := range []string{"polluted-old-meta-token", "polluted-old-env-token", "hidden-claude-meta-secret", "hidden-codex-agents-secret", "/hidden/codex/cwd"} {
		found, _ := collectScan(t, ctx, config.Config{}, sessions, Options{Contains: forbidden})
		if len(found) != 0 {
			t.Fatalf("forbidden internal token %q still searchable: %+v", forbidden, found)
		}
	}
}

func TestScanConcurrentAdvanceConflictNeverPrunesSource(t *testing.T) {
	ctx := t.Context()

	appendText := func(t *testing.T, path, data string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, wErr := f.WriteString(data)
		cErr := f.Close()
		if wErr != nil {
			t.Fatal(wErr)
		}
		if cErr != nil {
			t.Fatal(cErr)
		}
	}

	setHook := func(t *testing.T, attempts int, fn func()) {
		t.Helper()
		origAttempts := maxJSONLSyncAttempts
		maxJSONLSyncAttempts = attempts
		deltaFlushHookMu.Lock()
		origHook := beforeDeltaFlushHook
		beforeDeltaFlushHook = fn
		deltaFlushHookMu.Unlock()
		t.Cleanup(func() {
			maxJSONLSyncAttempts = origAttempts
			deltaFlushHookMu.Lock()
			beforeDeltaFlushHook = origHook
			deltaFlushHookMu.Unlock()
		})
	}

	t.Run("revalidates_winning_checkpoint_when_winner_caught_up", func(t *testing.T) {
		root := isolateEnv(t)
		p := filepath.Join(root, "race-win.jsonl")
		line1 := `{"type":"message","timestamp":"2026-06-01T10:00:00Z","message":{"role":"user","content":"turn one"}}` + "\n"
		line2 := `{"type":"message","timestamp":"2026-06-01T10:00:05Z","message":{"role":"user","content":"turn two"}}` + "\n"
		writeFixtureFile(t, p, line1)
		sessions := []session.Session{{Details: session.Details{ID: "race-win", Harness: "pi"}, Format: "pi", File: p}}

		// Prime cache with line1.
		if rows, _ := collectScan(t, ctx, config.Config{}, sessions, Options{}); len(rows) != 1 {
			t.Fatalf("initial rows = %+v", rows)
		}

		// Append line2; force 1 attempt and have a competing Scan win right before Finish.
		appendText(t, p, line2)
		var fired atomic.Bool
		setHook(t, 1, func() {
			if !fired.CompareAndSwap(false, true) {
				return
			}
			// Competing scan commits line2 cleanly before outer scan's Finish runs.
			if err := Scan(ctx, config.Config{}, sessions, Options{}, func(Message) error { return nil }); err != nil {
				t.Errorf("competing scan failed: %v", err)
			}
		})

		rows, m := collectScan(t, ctx, config.Config{}, sessions, Options{})
		if !fired.Load() {
			t.Fatal("expected delta conflict hook to fire")
		}
		if len(rows) != 2 || rows[0].Content != "turn one" || rows[1].Content != "turn two" {
			t.Fatalf("expected revalidated winning checkpoint rows, got %+v (metrics=%+v)", rows, m)
		}
		if m.CacheHits < 1 {
			t.Fatalf("expected cache hit from winning-checkpoint revalidation, got %+v", m)
		}
	})

	t.Run("returns_retryable_conflict_and_preserves_cached_source_when_still_advancing", func(t *testing.T) {
		root := isolateEnv(t)
		p := filepath.Join(root, "race-retry.jsonl")
		line1 := `{"type":"message","timestamp":"2026-06-01T10:00:00Z","message":{"role":"user","content":"turn one"}}` + "\n"
		line2 := `{"type":"message","timestamp":"2026-06-01T10:00:05Z","message":{"role":"user","content":"turn two"}}` + "\n"
		line3 := `{"type":"message","timestamp":"2026-06-01T10:00:10Z","message":{"role":"user","content":"turn three"}}` + "\n"
		writeFixtureFile(t, p, line1)
		sessions := []session.Session{{Details: session.Details{ID: "race-retry", Harness: "pi"}, Format: "pi", File: p}}

		if rows, _ := collectScan(t, ctx, config.Config{}, sessions, Options{}); len(rows) != 1 {
			t.Fatalf("initial rows = %+v", rows)
		}

		appendText(t, p, line2)
		var fired atomic.Bool
		setHook(t, 1, func() {
			if !fired.CompareAndSwap(false, true) {
				return
			}
			// Competing scan commits line2, then file advances again with line3
			// so winning checkpoint no longer equals current file bytes.
			if err := Scan(ctx, config.Config{}, sessions, Options{}, func(Message) error { return nil }); err != nil {
				t.Errorf("competing scan failed: %v", err)
			}
			appendText(t, p, line3)
		})

		err := Scan(ctx, config.Config{}, sessions, Options{}, func(Message) error { return nil })
		if !errors.Is(err, ErrConcurrentUpdate) {
			t.Fatalf("expected ErrConcurrentUpdate when retries exhausted on advancing file, got %v", err)
		}

		// Verify live source was NOT classified dead or pruned from cache DB!
		dbPath, err := resolveCacheDBPath(config.Config{}, false)
		if err != nil {
			t.Fatal(err)
		}
		st, err := openStore(ctx, dbPath, false)
		if err != nil {
			t.Fatal(err)
		}
		sources, err := st.loadSources(ctx)
		_ = st.Close()
		if err != nil {
			t.Fatal(err)
		}
		sk := makeSourceKey("pi", cleanAbsPath(p), false, "race-retry")
		if _, exists := sources[sk]; !exists {
			t.Fatalf("concurrent-advance conflict pruned live cached source %q!", sk)
		}

		// Clean retry succeeds and emits all 3 turns.
		setHook(t, 4, nil)
		rows, _ := collectScan(t, ctx, config.Config{}, sessions, Options{})
		if len(rows) != 3 || rows[2].Content != "turn three" {
			t.Fatalf("retry scan got %+v, want 3 turns", rows)
		}
	})
}

func TestScanRejectsNonRegularSHMSidecar(t *testing.T) {
	isolateEnv(t)
	cfg := config.Config{}
	dbPath, err := resolveCacheDBPath(cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	shm := dbPath + "-shm"
	if err := os.Mkdir(shm, 0o700); err != nil {
		t.Fatal(err)
	}

	// Even an empty inventory must reject an unsafe sidecar before treating
	// an absent database as an empty cache.
	err = Scan(t.Context(), cfg, nil, Options{}, func(Message) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "-shm") || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("expected unsafe SHM sidecar error, got %v", err)
	}
}

func TestScanConcurrentAttributionResolutionFullFilteredLatestWarm(t *testing.T) {
	root := isolateEnv(t)
	ctx := t.Context()

	t0 := time.Date(2026, 12, 28, 12, 0, 10, 0, time.UTC)
	tAgent := t0.Add(2 * time.Minute)
	p := filepath.Join(root, "conc-attr.jsonl")
	baseLines := strings.Join([]string{
		fmt.Sprintf(`{"type":"message","timestamp":%q,"message":{"role":"user","content":"first real human prompt"}}`, t0.Add(150*time.Millisecond).Format(time.RFC3339Nano)),
		fmt.Sprintf(`{"type":"message","timestamp":%q,"message":{"role":"user","content":"second unattributed followup zz"}}`, t0.Add(1200*time.Millisecond).Format(time.RFC3339Nano)),
		fmt.Sprintf(`{"type":"message","timestamp":%q,"message":{"role":"user","content":"continue deployment"}}`, tAgent.Add(100*time.Millisecond).Format(time.RFC3339Nano)),
		fmt.Sprintf(`{"type":"message","timestamp":%q,"message":{"role":"user","content":"continue deployment"}}`, tAgent.Add(2500*time.Millisecond).Format(time.RFC3339Nano)),
	}, "\n") + "\n"
	writeFixtureFile(t, p, baseLines)

	sessions := []session.Session{{Details: session.Details{ID: "conc-attr", Harness: "pi"}, Format: "pi", File: p}}
	if err := messageorigin.RecordNativeSubmit("conc-attr", "run1", t0); err != nil {
		t.Fatal(err)
	}
	if err := messageorigin.RecordSend(messageorigin.SendEvent{
		SessionID: "conc-attr", Origin: messageorigin.OriginAgent, SenderSessionID: "coord-1",
		Text: "continue deployment", SentAt: tAgent, DeliveredAt: tAgent.Add(10 * time.Millisecond),
	}); err != nil {
		t.Fatal(err)
	}

	// Prime warm cache first.
	if rows, _ := collectScan(t, ctx, config.Config{}, sessions, Options{}); len(rows) != 4 {
		t.Fatalf("warm prime got %d rows", len(rows))
	}

	queryModes := []Options{
		{},
		{Contains: "followup"},
		{Contains: "zz"},
		{Contains: "real human"},
		{Contains: "deployment"},
		{LatestOnly: true},
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 64)

	// Concurrent writer appending late turns + late native submit evidence while
	// full/filtered/latest warm scans run concurrently.
	lateTS := tAgent.Add(2 * time.Minute)
	wg.Go(func() {
		for i := range 4 {
			ts := lateTS.Add(time.Duration(i*15) * time.Second)
			line := fmt.Sprintf(`{"type":"message","timestamp":%q,"message":{"role":"user","content":"late appended turn %d"}}`+"\n", ts.Add(100*time.Millisecond).Format(time.RFC3339Nano), i)
			f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				errCh <- err
				return
			}
			_, wErr := f.WriteString(line)
			_ = f.Close()
			if wErr != nil {
				errCh <- wErr
				return
			}
			if i%2 == 0 {
				_ = messageorigin.RecordNativeSubmit("conc-attr", "run1", ts)
			}
			time.Sleep(10 * time.Millisecond)
		}
	})

	for g := range 6 {
		worker := g
		wg.Go(func() {
			for iter := range 12 {
				opts := queryModes[(worker+iter)%len(queryModes)]
				var rows []Message
				err := Scan(ctx, config.Config{}, sessions, opts, func(m Message) error {
					rows = append(rows, m)
					return nil
				})
				if err != nil {
					if errors.Is(err, ErrConcurrentUpdate) {
						continue
					}
					errCh <- fmt.Errorf("worker %d opts=%+v: %w", worker, opts, err)
					return
				}
				for _, r := range rows {
					switch r.Seq {
					case 1:
						if r.Origin != "human" {
							errCh <- fmt.Errorf("seq=1 opts=%+v got %q, want human", opts, r.Origin)
							return
						}
					case 2:
						if r.Origin != "unknown" {
							errCh <- fmt.Errorf("seq=2 opts=%+v mislabeled %q, want unknown", opts, r.Origin)
							return
						}
					case 3:
						if r.Origin != "agent" || r.SenderSessionID != "coord-1" {
							errCh <- fmt.Errorf("seq=3 opts=%+v got (%q,%q), want (agent,coord-1)", opts, r.Origin, r.SenderSessionID)
							return
						}
					case 4:
						if r.Origin != "unknown" {
							errCh <- fmt.Errorf("seq=4 opts=%+v mislabeled (%q,%q), want unknown", opts, r.Origin, r.SenderSessionID)
							return
						}
					}
				}
			}
		})
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// Final full vs filtered vs latest consistency check across all 8 turns.
	fullRows, _ := collectScan(t, ctx, config.Config{}, sessions, Options{})
	if len(fullRows) != 8 {
		t.Fatalf("final full scan got %d rows, want 8", len(fullRows))
	}
	bySeq := map[int]Message{}
	for _, r := range fullRows {
		bySeq[r.Seq] = r
	}
	if bySeq[5].Origin != "human" || bySeq[6].Origin != "unknown" || bySeq[7].Origin != "human" || bySeq[8].Origin != "unknown" {
		t.Fatalf("unexpected late turn origins: seq5=%q seq6=%q seq7=%q seq8=%q", bySeq[5].Origin, bySeq[6].Origin, bySeq[7].Origin, bySeq[8].Origin)
	}
	for _, opts := range queryModes[1:] {
		rows, _ := collectScan(t, ctx, config.Config{}, sessions, opts)
		for _, r := range rows {
			want := bySeq[r.Seq]
			if r.Origin != want.Origin || r.SenderSessionID != want.SenderSessionID {
				t.Fatalf("final consistency opts=%+v seq=%d got (%q,%q), want (%q,%q)", opts, r.Seq, r.Origin, r.SenderSessionID, want.Origin, want.SenderSessionID)
			}
		}
	}
}

func TestScanOpenCodeSharedDBUnchangedSessionAvoidsRewrite(t *testing.T) {
	root := isolateEnv(t)
	ctx := t.Context()

	dbPath := filepath.Join(root, "opencode.db")
	ocDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ocDB.Close()

	if _, err := ocDB.Exec(`
		PRAGMA journal_mode = WAL;
		CREATE TABLE session_v2 (id TEXT PRIMARY KEY);
		CREATE TABLE session_message (id TEXT, session_id TEXT, type TEXT, seq INT, time_created INT, data TEXT);
		CREATE TABLE session_part (message_id TEXT, session_id TEXT, ordinal INT, type TEXT, data TEXT);
		INSERT INTO session_v2 VALUES ('oc-a'), ('oc-b'), ('oc-c');
		INSERT INTO session_message VALUES
			('ma1','oc-a','user',1,1700000001000,'{"text":"alpha stable prompt"}'),
			('mb1','oc-b','user',1,1700000002000,'{"text":"beta initial prompt"}');
	`); err != nil {
		t.Fatal(err)
	}

	sessions := []session.Session{
		{Details: session.Details{ID: "oc-a", Harness: "opencode"}, Format: "opencode", Database: dbPath, Isolated: true},
		{Details: session.Details{ID: "oc-b", Harness: "opencode"}, Format: "opencode", Database: dbPath, Isolated: true},
	}

	// 1. Initial scan indexes both sessions.
	rows1, m1 := collectScan(t, ctx, config.Config{}, sessions, Options{})
	if len(rows1) != 2 || m1.FullReads != 2 || m1.CacheHits != 0 {
		t.Fatalf("initial scan: rows=%d metrics=%+v", len(rows1), m1)
	}

	// Capture oc-a's SQLite message rowid and committed_hash in the cache DB.
	cacheDBPath, err := resolveCacheDBPath(config.Config{}, false)
	if err != nil {
		t.Fatal(err)
	}
	readRowID := func(sid string) int64 {
		t.Helper()
		st, err := openStore(ctx, cacheDBPath, false)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		var id int64
		if err := st.db.QueryRowContext(ctx, `SELECT id FROM messages WHERE session_id = ? AND seq = 1`, sid).Scan(&id); err != nil {
			t.Fatalf("read rowid for %s: %v", sid, err)
		}
		return id
	}
	rowIDAInitial := readRowID("oc-a")
	rowIDBInitial := readRowID("oc-b")

	// 2. Write ONLY to oc-b in the shared OpenCode DB (mutating the shared DB/WAL stamp).
	if _, err := ocDB.Exec(`
		INSERT INTO session_message VALUES ('mb2','oc-b','assistant',2,1700000003000,'{"model":{"id":"m"}}');
		INSERT INTO session_part VALUES ('mb2','oc-b',0,'text','{"type":"text","text":"beta updated reply"}');
	`); err != nil {
		t.Fatal(err)
	}

	rows2, m2 := collectScan(t, ctx, config.Config{}, sessions, Options{})
	if len(rows2) != 3 {
		t.Fatalf("second scan rows = %+v, want 3", rows2)
	}
	if m2.CacheHits != 1 || m2.FullReads != 1 {
		t.Fatalf("shared DB write to oc-b must skip oc-a rewrite: got metrics=%+v, want CacheHits=1 FullReads=1", m2)
	}
	// oc-a's rowid MUST NOT change (no DELETE/re-insert/FTS5 rewrite), while oc-b was rewritten.
	if gotA := readRowID("oc-a"); gotA != rowIDAInitial {
		t.Fatalf("unchanged session oc-a was rewritten: rowid %d -> %d", rowIDAInitial, gotA)
	}
	if gotB := readRowID("oc-b"); gotB == rowIDBInitial {
		t.Fatalf("changed session oc-b rowid unexpectedly unchanged: %d", gotB)
	}

	// 3. Subsequent scan with no further DB change hits the updated stamp fast path for BOTH sessions.
	rows3, m3 := collectScan(t, ctx, config.Config{}, sessions, Options{})
	if len(rows3) != 3 || m3.CacheHits != 2 || m3.FullReads != 0 {
		t.Fatalf("third scan after stamp update: rows=%d metrics=%+v, want CacheHits=2 FullReads=0", len(rows3), m3)
	}

	// 4. Write to an unrelated 3rd session (oc-c) in the same DB -> scanning [oc-a, oc-b]
	//    triggers ZERO rewrites and preserves both rowids.
	rowIDBAfterUpdate := readRowID("oc-b")
	if _, err := ocDB.Exec(`INSERT INTO session_message VALUES ('mc1','oc-c','user',1,1700000004000,'{"text":"unrelated session write"}')`); err != nil {
		t.Fatal(err)
	}
	rows4, m4 := collectScan(t, ctx, config.Config{}, sessions, Options{})
	if len(rows4) != 3 || m4.CacheHits != 2 || m4.FullReads != 0 {
		t.Fatalf("unrelated DB write triggered rewrite: rows=%d metrics=%+v, want CacheHits=2 FullReads=0", len(rows4), m4)
	}
	if readRowID("oc-a") != rowIDAInitial || readRowID("oc-b") != rowIDBAfterUpdate {
		t.Fatalf("unrelated DB write mutated cached message rowids")
	}

	// 5. Verify updateOpenCodeDBStamp is guarded against a concurrent committed_hash change.
	st, err := openStore(ctx, cacheDBPath, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	skA := makeSourceKey("opencode", cleanAbsPath(dbPath), true, "oc-a")
	beforeSrc, ok, err := st.loadSource(ctx, skA)
	if err != nil || !ok {
		t.Fatalf("loadSource(oc-a): ok=%v err=%v", ok, err)
	}
	staleHash := make([]byte, len(beforeSrc.CommittedHash))
	staleHash[0] = ^beforeSrc.CommittedHash[0]
	if err := st.updateOpenCodeDBStamp(ctx, skA, staleHash, []byte("wrong-stamp")); err != nil {
		t.Fatalf("updateOpenCodeDBStamp(stale): %v", err)
	}
	afterSrc, ok, err := st.loadSource(ctx, skA)
	if err != nil || !ok || !bytes.Equal(afterSrc.DBStampBlob, beforeSrc.DBStampBlob) {
		t.Fatalf("guarded stamp update overwrote newer committed_hash: before=%x after=%x", beforeSrc.DBStampBlob, afterSrc.DBStampBlob)
	}
}
