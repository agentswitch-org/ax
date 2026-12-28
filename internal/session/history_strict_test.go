package session

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func strictFixtureRecords(format string) (rec1, rec2, partialTail string) {
	switch format {
	case "claude":
		return `{"type":"user","timestamp":"2026-12-16T05:00:00Z","message":{"role":"user","content":"first"}}`,
			`{"type":"assistant","timestamp":"2026-12-16T05:00:01Z","message":{"role":"assistant","content":[{"type":"text","text":"second"}]}}`,
			`{"type":"user","timestamp":"2026-12-16T05:00:02Z","message":{"role":"user","content":"pend`
	case "pi":
		return `{"type":"message","timestamp":"2026-12-16T05:00:00Z","message":{"role":"user","content":"first"}}`,
			`{"type":"message","timestamp":"2026-12-16T05:00:01Z","message":{"role":"assistant","content":[{"type":"text","text":"second"}]}}`,
			`{"type":"message","timestamp":"2026-12-16T05:00:02Z","message":{"role":"user","content":"pend`
	case "omp":
		return `{"type":"message","timestamp":"2026-12-16T05:00:00Z","message":{"role":"user","content":"first"}}`,
			`{"type":"message","timestamp":"2026-12-16T05:00:01Z","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"second"}]}}`,
			`{"type":"message","timestamp":"2026-12-16T05:00:02Z","message":{"role":"user","content":"pend`
	case "codex":
		return `{"timestamp":"2026-12-16T05:00:00Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"first"}]}}`,
			`{"timestamp":"2026-12-16T05:00:01Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"second"}]}}`,
			`{"timestamp":"2026-12-16T05:00:02Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"pend`
	case "grok":
		return `{"method":"session/update","timestamp_us":1000000,"params":{"sessionId":"g1","update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"first"}}}}` + "\n" +
				`{"method":"_x.ai/session/update","timestamp_us":1500000,"params":{"sessionId":"g1","update":{"sessionUpdate":"turn_completed"}}}`,
			`{"method":"session/update","timestamp_us":2000000,"params":{"sessionId":"g1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"second"}}}}` + "\n" +
				`{"method":"_x.ai/session/update","timestamp_us":2500000,"params":{"sessionId":"g1","update":{"sessionUpdate":"turn_completed"}}}`,
			`{"method":"session/update","timestamp_us":3000000,"params":{"sessionId":"g1","update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"pend`
	case "antigravity":
		return `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-16T05:00:00Z","content":"first"}`,
			`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-16T05:00:01Z","content":"second"}`,
			`{"step_index":2,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-16T05:00:02Z","content":"pend`
	default:
		panic("unknown format " + format)
	}
}

func TestStrictHistoryRejectsInteriorMalformedAndIOErrorsAcrossFormats(t *testing.T) {
	ctx := t.Context()
	for _, format := range []string{"claude", "pi", "omp", "codex", "grok", "antigravity"} {
		t.Run(format, func(t *testing.T) {
			rec1, rec2, partial := strictFixtureRecords(format)
			id := "s1"
			if format == "grok" {
				id = "g1"
			}

			// Interior malformed record amid valid rows fails strict recovery
			// while tolerant preview still returns the valid rows.
			interior := rec1 + "\n{broken json\n" + rec2 + "\n"
			if res, err := ReadHistoryStrict(ctx, format, id, strings.NewReader(interior), ""); !errors.Is(err, ErrMalformedRecord) || len(res.Turns) != 0 {
				t.Fatalf("interior malformed: res=%+v err=%v, want ErrMalformedRecord", res, err)
			}
			p := filepath.Join(t.TempDir(), "transcript.jsonl")
			if err := os.WriteFile(p, []byte(interior), 0o600); err != nil {
				t.Fatal(err)
			}
			preview := RecentTurnsWithTrace(format, id, p, "", false, 10)
			if len(preview) != 2 || preview[0].Text != "first" || preview[1].Text != "second" {
				t.Fatalf("tolerant preview regressed on interior malformed line: %+v", preview)
			}

			for name, bad := range map[string]string{
				"leading_malformed":      "{broken\n" + rec1 + "\n",
				"terminated_partial":     rec1 + "\n" + partial + "\n",
				"terminated_malformed":   rec1 + "\n{broken}\n",
				"unterminated_garbage":   rec1 + "\nnot a journal",
				"unterminated_syntax":    rec1 + "\n{\"broken\": ]}",
				"trailing_after_object":  rec1 + "\n" + rec2 + " trailing",
				"non_object_number":      rec1 + "\n123\n" + rec2 + "\n",
				"non_object_null":        rec1 + "\nnull\n" + rec2 + "\n",
				"concatenated_on_1_line": rec1 + rec2 + "\n",
			} {
				if res, err := ReadHistoryStrict(ctx, format, id, strings.NewReader(bad), ""); !errors.Is(err, ErrMalformedRecord) || len(res.Turns) != 0 {
					t.Errorf("%s: res=%+v err=%v, want ErrMalformedRecord", name, res, err)
				}
			}

			// I/O errors amid valid rows must always fail recovery.
			for name, r := range map[string]io.Reader{
				"io_err_after_newline": io.MultiReader(strings.NewReader(rec1+"\n"), failedRecordReader{io.ErrUnexpectedEOF}),
				"io_err_no_newline":    io.MultiReader(strings.NewReader(rec1), failedRecordReader{io.ErrUnexpectedEOF}),
				"io_err_on_partial":    io.MultiReader(strings.NewReader(rec1+"\n"+partial), failedRecordReader{io.ErrUnexpectedEOF}),
			} {
				if res, err := ReadHistoryStrict(ctx, format, id, r, ""); !errors.Is(err, io.ErrUnexpectedEOF) || len(res.Turns) != 0 {
					t.Errorf("%s: res=%+v err=%v, want io.ErrUnexpectedEOF", name, res, err)
				}
			}
		})
	}
}

func TestStrictHistoryDistinguishesAppendPendingPartialTail(t *testing.T) {
	ctx := t.Context()
	for _, format := range []string{"claude", "pi", "omp", "codex", "grok", "antigravity"} {
		t.Run(format, func(t *testing.T) {
			rec1, rec2, partial := strictFixtureRecords(format)
			id := "s1"
			if format == "grok" {
				id = "g1"
			}
			committed := rec1 + "\n"
			res, err := ReadHistoryStrict(ctx, format, id, strings.NewReader(committed+partial), "")
			if err != nil {
				t.Fatalf("partial tail rejected: %v", err)
			}
			if !res.PartialTail || res.CommittedBytes != int64(len(committed)) || res.RawBytes != int64(len(committed+partial)) {
				t.Fatalf("unexpected partial tail metadata: %+v", res)
			}
			if len(res.Turns) != 1 || res.Turns[0].Text != "first" {
				t.Fatalf("unexpected committed turns: %+v", res.Turns)
			}
			if !res.Checkpoint.CanAppend {
				t.Fatalf("expected append-safe checkpoint after complete message, got %+v", res.Checkpoint)
			}

			// Pure partial tail at byte 0 yields 0 committed bytes without error.
			emptyPartial, err := ReadHistoryStrict(ctx, format, id, strings.NewReader(partial), "")
			if err != nil || !emptyPartial.PartialTail || emptyPartial.CommittedBytes != 0 || len(emptyPartial.Turns) != 0 {
				t.Fatalf("initial partial tail: %+v %v", emptyPartial, err)
			}

			// Complete record without trailing newline succeeds, but disables delta append
			// until a newline-terminated boundary is observed.
			noNL, err := ReadHistoryStrict(ctx, format, id, strings.NewReader(rec1), "")
			if err != nil || noNL.PartialTail || noNL.CommittedBytes != int64(len(rec1)) || len(noNL.Turns) != 1 || noNL.Checkpoint.CanAppend {
				t.Fatalf("complete record without newline: %+v %v", noNL, err)
			}

			// Completing the transcript yields both turns cleanly.
			full, err := ReadHistoryStrict(ctx, format, id, strings.NewReader(committed+rec2+"\n"), "")
			if err != nil || full.PartialTail || len(full.Turns) != 2 || full.Turns[1].Text != "second" {
				t.Fatalf("completed transcript: %+v %v", full, err)
			}
		})
	}
}

func TestStrictHistoryDeltaDetectsLateToolResultUpdate(t *testing.T) {
	ctx := t.Context()
	prefix := strings.Join([]string{
		`{"type":"user","timestamp":"2026-12-16T05:00:00Z","message":{"role":"user","content":"start"}}`,
		`{"type":"assistant","timestamp":"2026-12-16T05:00:01Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"call-1","name":"Bash","input":{"command":"echo hi"}}]}}`,
		`{"type":"assistant","timestamp":"2026-12-16T05:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"waiting"}]}}`,
	}, "\n") + "\n"
	base, err := ReadHistoryStrict(ctx, "claude", "c1", strings.NewReader(prefix), "")
	if err != nil || !base.Checkpoint.CanAppend {
		t.Fatalf("base read: %+v %v", base, err)
	}
	lateResult := `{"type":"user","timestamp":"2026-12-16T05:00:03Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call-1","content":"hi"}]}}` + "\n"
	delta, err := ReadHistoryDeltaStrict(ctx, "claude", "c1", strings.NewReader(lateResult), "", nil, nil, base.Checkpoint)
	if err != nil || !delta.TouchedPrior {
		t.Fatalf("expected TouchedPrior on late tool_result, got %+v %v", delta, err)
	}
}

func TestStrictOpenCodeHistoryRejectsCorruptRowsAndDetectsSameSizeUpdates(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "opencode.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
		CREATE TABLE session_message (id TEXT, session_id TEXT, type TEXT, seq INT, time_created INT, data TEXT);
		CREATE TABLE session_part (message_id TEXT, session_id TEXT, ordinal INT, type TEXT, data TEXT);
		INSERT INTO session_message VALUES
			('m1','oc1','user',1,1000,'{"text":"aaaa"}'),
			('m2','oc1','assistant',2,2000,'{"model":{"id":"m"},"time":{"created":2000,"completed":2100}}');
		INSERT INTO session_part VALUES
			('m2','oc1',0,'text','{"type":"text","text":"bbbb"}');
	`); err != nil {
		t.Fatal(err)
	}

	res, err := ReadOpenCodeHistoryStrict(ctx, dbPath, "oc1", true)
	if err != nil || len(res.Turns) != 2 || res.Turns[0].Text != "aaaa" || res.Turns[1].Text != "bbbb" {
		t.Fatalf("strict opencode read: %+v %v", res, err)
	}

	// Same-size in-place UPDATE must change the strict content digest.
	if _, err := db.Exec(`UPDATE session_message SET data='{"text":"xxxx"}' WHERE id='m1'`); err != nil {
		t.Fatal(err)
	}
	res2, err := ReadOpenCodeHistoryStrict(ctx, dbPath, "oc1", true)
	if err != nil || res2.RawHash == res.RawHash || res2.Turns[0].Text != "xxxx" {
		t.Fatalf("same-size sqlite update went undetected: h1=%x h2=%x err=%v", res.RawHash, res2.RawHash, err)
	}

	// Corrupt part JSON amid valid rows must fail strict recovery while preview stays tolerant.
	if _, err := db.Exec(`INSERT INTO session_part VALUES ('m2','oc1',1,'text','{corrupt')`); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadOpenCodeHistoryStrict(ctx, dbPath, "oc1", true); !errors.Is(err, ErrMalformedRecord) {
		t.Fatalf("corrupt part accepted: %v", err)
	}
	if preview := RecentTurnsWithTrace("opencode", "oc1", "", dbPath, true, 10); len(preview) != 2 {
		t.Fatalf("tolerant opencode preview regressed: %+v", preview)
	}

	// Corrupt message JSON amid valid rows must fail strict recovery.
	if _, err := db.Exec(`DELETE FROM session_part WHERE ordinal=1; INSERT INTO session_message VALUES ('m3','oc1','user',3,3000,'{corrupt')`); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadOpenCodeHistoryStrict(ctx, dbPath, "oc1", true); !errors.Is(err, ErrMalformedRecord) {
		t.Fatalf("corrupt message accepted: %v", err)
	}

	// Missing parts table must fail strict recovery.
	if _, err := db.Exec(`DELETE FROM session_message WHERE id='m3'; DROP TABLE session_part`); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadOpenCodeHistoryStrict(ctx, dbPath, "oc1", true); err == nil {
		t.Fatal("missing session_part table accepted by strict recovery")
	}
}

func TestStrictHistoryOMPRejectsMalformedContent(t *testing.T) {
	ctx := t.Context()
	for name, raw := range map[string]string{
		"bad_user_content":      `{"type":"message","timestamp":"2026-12-16T05:00:00Z","message":{"role":"user","content":123}}` + "\n",
		"bad_assistant_content": `{"type":"message","timestamp":"2026-12-16T05:00:01Z","message":{"role":"assistant","stopReason":"stop","content":123}}` + "\n",
	} {
		if res, err := ReadHistoryStrict(ctx, "omp", "o1", strings.NewReader(raw), ""); !errors.Is(err, ErrMalformedRecord) || len(res.Turns) != 0 {
			t.Errorf("%s: res=%+v err=%v, want ErrMalformedRecord", name, res, err)
		}
	}
}

func TestStrictHistoryCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	rec1, _, _ := strictFixtureRecords("claude")
	if _, err := ReadHistoryStrict(ctx, "claude", "c1", strings.NewReader(rec1+"\n"), ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestSharedDecodeBlocksConsistency(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "claude.jsonl")
	raw := strings.Join([]string{
		`{"type":"user","timestamp":"2026-12-16T05:00:00Z","message":{"role":"user","content":"  hello  "}}`,
		`{"type":"assistant","timestamp":"2026-12-16T05:00:01Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"Plan step"},{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"\"go test\""}}]}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	turns := RecentTurnsWithTrace("claude", "c1", path, "", false, 10)
	ls := ReadLiveStatus("claude", "c1", path, "")
	if len(turns) != 2 || turns[0].Text != "hello" || len(turns[1].Trace) != 2 {
		t.Fatalf("trace decode: %+v", turns)
	}
	if ls.Phase != "working" || ls.Tool != "Bash" || ls.Summary != "Running: go test" || len(ls.Active) != 2 {
		t.Fatalf("live status decode: %+v", ls)
	}
	if turns[1].Trace[1].Summary != ls.Summary || turns[1].Trace[1].Input != ls.Active[1].Input {
		t.Fatalf("diverged shared block decoding: trace=%+v live=%+v", turns[1].Trace[1], ls.Active[1])
	}
}
