package convert

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/google/uuid"
)

func conversionFixture(t *testing.T) Conversation {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "source.jsonl")
	data := `{"type":"session_meta","timestamp":"2026-01-02T03:04:05Z","payload":{"cwd":"/fictional/project"}}
{"type":"response_item","timestamp":"2026-01-02T03:04:05Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Inspect café and 日本語; keep the exact history."}]}}
{"type":"response_item","timestamp":"2026-01-02T03:04:06Z","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Reading the source."}]}}
{"type":"response_item","timestamp":"2026-01-02T03:04:07Z","payload":{"type":"function_call","name":"read_fixture","call_id":"call_123","arguments":"{\"path\":\"a'b; $(literal)\",\"exact\":9007199254740991}"}}
{"type":"response_item","timestamp":"2026-01-02T03:04:08Z","payload":{"type":"function_call_output","call_id":"call_123","output":"Line one\nLine two ✓"}}
`
	cwd, err := json.Marshal(filepath.Join(root, "project 界"))
	if err != nil {
		t.Fatal(err)
	}
	data = strings.Replace(data, `"/fictional/project"`, string(cwd), 1)
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := Load("codex", session.Session{Details: session.Details{ID: "source", Harness: "codex"}, File: path})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func targetHarness(format, root string) config.Harness {
	if format == "antigravity" {
		return config.Harness{Name: format, Format: format, DB: config.StringList{filepath.Join(root, "conversation_summaries.db")}}
	}
	suffix := map[string]string{"claude": "projects/*/*.jsonl", "pi": "sessions/*/*.jsonl", "omp": "sessions/*/*.jsonl", "codex": "sessions/*/*/*/rollout-*.jsonl"}[format]
	return config.Harness{Name: format, Format: format, Glob: config.StringList{filepath.Join(root, suffix)}}
}

func assertHistory(t *testing.T, got, want Conversation) {
	t.Helper()
	if got.Source.Dir != want.Source.Dir {
		t.Fatalf("working directory = %q, want %q", got.Source.Dir, want.Source.Dir)
	}
	if len(got.Messages) != len(want.Messages) {
		t.Fatalf("message count = %d, want %d", len(got.Messages), len(want.Messages))
	}
	for i := range got.Messages {
		a, b := got.Messages[i], want.Messages[i]
		a.Model, b.Model = "", ""
		if !reflect.DeepEqual(a, b) {
			t.Fatalf("message %d changed:\n got %+v\nwant %+v", i, a, b)
		}
	}
}

func TestNativeJSONRoundTrips(t *testing.T) {
	original := conversionFixture(t)
	before, err := os.ReadFile(original.Source.File)
	if err != nil {
		t.Fatal(err)
	}
	for _, from := range []string{"codex", "claude", "pi", "omp"} {
		t.Run(from, func(t *testing.T) {
			result, err := Write(original, targetHarness(from, t.TempDir()), false)
			if err != nil {
				t.Fatal(err)
			}
			c, err := Load(from, session.Session{File: result.Path})
			if err != nil {
				t.Fatal(err)
			}
			assertHistory(t, c, original)
			for _, to := range []string{"codex", "claude", "pi", "omp"} {
				t.Run(to, func(t *testing.T) {
					result, err := Write(c, targetHarness(to, t.TempDir()), false)
					if err != nil {
						t.Fatal(err)
					}
					converted, err := Load(to, session.Session{File: result.Path})
					if err != nil {
						t.Fatal(err)
					}
					assertHistory(t, converted, original)
					indexed := session.ParseByFormat(to, result.Path)
					if indexed == nil || !indexed.UsageIncomplete {
						t.Fatalf("%s did not mark incomplete imported accounting: %+v", to, indexed)
					}
					info, err := os.Stat(result.Path)
					if err != nil || !info.Mode().IsRegular() || runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
						t.Fatalf("conversion permissions: %v, %v", info, err)
					}
				})
			}
		})
	}
	after, err := os.ReadFile(original.Source.File)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("source changed: %v", err)
	}
}

func TestUnsupportedContentRequiresExplicitLossAcceptance(t *testing.T) {
	c := conversionFixture(t)
	c.Losses["encrypted reasoning"] = 1
	root := t.TempDir()
	result, err := Write(c, targetHarness("claude", root), false)
	if err == nil || result.Losses["encrypted reasoning"] != 1 {
		t.Fatalf("unreported loss: %+v, %v", result, err)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		t.Fatalf("rejected conversion published files: %v, %v", entries, err)
	}
	if _, err := Write(c, targetHarness("claude", root), true); err != nil {
		t.Fatal(err)
	}
}

func TestConversionRejectsDamagedOrIncompleteHistory(t *testing.T) {
	for _, suffix := range []string{
		`{"type":"response_item",`,
		`{"type":"response_item","payload":{"type":"function_call","call_id":"unfinished","name":"read","arguments":"{}"}}`,
		`{"type":"response_item","payload":{"type":"function_call_output","call_id":"orphan","output":"result"}}`,
		`{"type":"response_item","payload":{"type":"function_call","call_id":"bad","name":"read","arguments":"{broken}"}}`,
	} {
		c := conversionFixture(t)
		f, err := os.OpenFile(c.Source.File, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(suffix); err != nil {
			t.Fatal(err)
		}
		f.Close()
		if _, err := Load("codex", c.Source); err == nil {
			t.Fatalf("accepted invalid source: %s", suffix)
		}
	}
}

func TestActiveBranchSelection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "branch.jsonl")
	data := `{"type":"session","version":3,"id":"session","cwd":"/fictional/project"}
{"type":"message","id":"a","message":{"role":"user","content":"original"}}
{"type":"message","id":"b","parentId":"a","message":{"role":"assistant","content":"abandoned answer"}}
{"type":"message","id":"c","parentId":"a","message":{"role":"assistant","content":"current answer"}}
`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := Load("pi", session.Session{File: path})
	if err != nil || len(c.Messages) != 2 || c.Messages[1].Parts[0].Text != "current answer" {
		t.Fatalf("branch selection: %+v, %v", c, err)
	}
}

func TestEmbeddedImagesSurviveEveryJSONFormat(t *testing.T) {
	c := conversionFixture(t)
	c.Messages[0].Parts = append(c.Messages[0].Parts, Part{Kind: "image", MIME: "image/png", Data: "aW1hZ2U="})
	for _, format := range []string{"codex", "claude", "pi"} {
		data, _, err := c.encode(format, "image-session", time.Now())
		if err != nil || !json.Valid(bytes.Split(data, []byte("\n"))[0]) {
			t.Fatalf("encode %s: %v", format, err)
		}
		path := filepath.Join(t.TempDir(), "image.jsonl")
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		out, err := Load(format, session.Session{File: path})
		if err != nil {
			t.Fatal(err)
		}
		assertHistory(t, out, c)
	}
	c.Messages[0].Parts = []Part{{Kind: "image", URL: "https://example.invalid/image.png"}}
	if _, err := Write(c, targetHarness("pi", t.TempDir()), false); err == nil || !strings.Contains(err.Error(), "omit") {
		t.Fatalf("remote image was not rejected: %v", err)
	}
}

func TestAntigravityNativeRoundTripAndDiscovery(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	c := conversionFixture(t)
	h := targetHarness("antigravity", t.TempDir())
	result, err := Write(c, h, false)
	if err != nil {
		t.Fatal(err)
	}
	sessions := session.Index(config.Config{Harnesses: []config.Harness{h}})
	if len(sessions) != 1 || sessions[0].ID != result.ID || sessions[0].Dir != c.Source.Dir || sessions[0].File == "" || !sessions[0].UsageIncomplete {
		t.Fatalf("native discovery: %+v", sessions)
	}
	turns, _ := session.Turns("antigravity", sessions[0].File, 0)
	if len(turns) != 2 || turns[0].Text != c.Messages[0].Parts[0].Text || turns[1].Text != c.Messages[1].Parts[0].Text {
		t.Fatalf("converted preview history: %+v", turns)
	}
	loaded, err := Load("antigravity", sessions[0])
	if err != nil {
		t.Fatal(err)
	}
	assertHistory(t, loaded, c)
	for _, to := range []string{"codex", "claude", "pi"} {
		result, err := Write(loaded, targetHarness(to, t.TempDir()), false)
		if err != nil {
			t.Fatal(err)
		}
		again, err := Load(to, session.Session{File: result.Path})
		if err != nil {
			t.Fatal(err)
		}
		assertHistory(t, again, c)
	}
}

func TestWriteDoesNotAccumulateDestinationLosses(t *testing.T) {
	c := conversionFixture(t)
	c.Messages[0].Parts = []Part{{Kind: "image", URL: "https://example.invalid/image.png"}}
	if _, err := Write(c, targetHarness("pi", t.TempDir()), false); err == nil {
		t.Fatal("Pi cannot represent a remote image URL")
	}
	if len(c.Losses) != 0 || len(c.Notes) != 0 {
		t.Fatalf("destination changed source fidelity report: %+v, %+v", c.Losses, c.Notes)
	}
	if _, err := Write(c, targetHarness("claude", t.TempDir()), false); err != nil {
		t.Fatal(err)
	}
}

func TestNumericPrecisionRequiresExplicitAcceptance(t *testing.T) {
	for _, args := range []string{`{"n":9007199254740993}`, `{"nested":[1,0.1234567890123456789]}`, `{"overflow":1e400}`, `{"underflow":1e-100000000}`} {
		c := conversionFixture(t)
		c.Messages[2].Parts[0].Arguments = json.RawMessage(args)
		for _, target := range []string{"claude", "pi", "antigravity"} {
			root := t.TempDir()
			result, err := Write(c, targetHarness(target, root), false)
			if err == nil || result.Losses["destination harness rounds tool argument numbers"] != 1 {
				t.Fatalf("%s accepted rounded arguments %s: %+v %v", target, args, result, err)
			}
			files, err := os.ReadDir(root)
			if err != nil || len(files) != 0 {
				t.Fatalf("rejected conversion wrote files: %v %v", files, err)
			}
		}
		if _, err := Write(c, targetHarness("codex", t.TempDir()), false); err != nil {
			t.Fatal(err)
		}
	}
	for _, raw := range []string{`{"n":0.1}`, `{"n":1.25e-12}`, `{"n":9007199254740991}`, `{"n":1e20}`, `{"n":0e-100000000}`} {
		if n, err := roundedNumbers([]byte(raw)); err != nil || n != 0 {
			t.Fatalf("exact round trip %s: %d %v", raw, n, err)
		}
	}
}

func TestCustomToolCallsRoundTripWithoutProviderMetadata(t *testing.T) {
	c := conversionFixture(t)
	p := &c.Messages[2].Parts[0]
	p.Custom, p.Namespace = true, "functions"
	p.Arguments = json.RawMessage(`{"input":"*** Begin Patch\n日本語\n*** End Patch"}`)
	if err := c.validate(); err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"codex", "claude", "pi"} {
		result, err := Write(c, targetHarness(format, t.TempDir()), false)
		if err != nil {
			t.Fatal(err)
		}
		loaded, err := Load(format, session.Session{File: result.Path})
		if err != nil {
			t.Fatal(err)
		}
		assertHistory(t, loaded, c)
		data, err := os.ReadFile(result.Path)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
			var r map[string]json.RawMessage
			if err := json.Unmarshal(line, &r); err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(r["message"], []byte("axConversion")) || bytes.Contains(r["message"], []byte("axCustomTool")) {
				t.Fatal("AX metadata leaked into provider message")
			}
		}
	}
}

func TestEmptyAndFailedToolResults(t *testing.T) {
	c := conversionFixture(t)
	c.Messages[3].Parts = nil
	for _, format := range []string{"codex", "claude", "pi"} {
		result, err := Write(c, targetHarness(format, t.TempDir()), false)
		if err != nil {
			t.Fatal(err)
		}
		loaded, err := Load(format, session.Session{File: result.Path})
		if err != nil {
			t.Fatal(err)
		}
		assertHistory(t, loaded, c)
	}
	c.Messages[3].Parts = []Part{{Kind: "text", Text: "file does not exist"}}
	c.Messages[3].Error = true
	for _, format := range []string{"claude", "pi", "antigravity"} {
		h := targetHarness(format, t.TempDir())
		result, err := Write(c, h, false)
		if err != nil {
			t.Fatal(err)
		}
		loaded, err := Load(format, session.Session{Details: session.Details{ID: result.ID, Dir: c.Source.Dir}, File: result.Path, Database: filepath.Join(filepath.Dir(filepath.Dir(result.Path)), "conversation_summaries.db")})
		if err != nil {
			t.Fatal(err)
		}
		assertHistory(t, loaded, c)
	}
	if r, err := Write(c, targetHarness("codex", t.TempDir()), false); err == nil || r.Losses["tool error flag unavailable in Codex output records"] != 1 {
		t.Fatalf("error flag loss: %+v %v", r, err)
	}
}

func TestMissingWorkingDirectoryRejected(t *testing.T) {
	c := conversionFixture(t)
	c.Source.Dir = ""
	if _, err := Write(c, targetHarness("claude", t.TempDir()), false); err == nil || !strings.Contains(err.Error(), "--dir") {
		t.Fatalf("missing cwd: %v", err)
	}
}

func TestImportedPiUsageIsUnknown(t *testing.T) {
	c := conversionFixture(t)
	result, err := Write(c, targetHarness("pi", t.TempDir()), false)
	if err != nil {
		t.Fatal(err)
	}
	s := session.ParseByFormat("pi", result.Path)
	if s == nil || s.HasCost || !s.UsageIncomplete {
		t.Fatalf("placeholder usage reported as measured cost: %+v", s)
	}
	f, err := os.OpenFile(result.Path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString("{\"type\":\"message\",\"message\":{\"role\":\"assistant\",\"usage\":{\"cost\":{\"total\":1}}}}\n")
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	s = session.ParseByFormat("pi", result.Path)
	if s.HasCost || s.Cost != 1 || !s.UsageIncomplete {
		t.Fatalf("partial cost reported as complete: %+v", s)
	}
}

func TestAntigravityRejectsMalformedAndReportsUnknownContent(t *testing.T) {
	for _, data := range [][]byte{{0}, {10, 255}, {9, 1}, {8, 255}, {15, 0}} {
		c := Conversation{Losses: map[string]int{}, Notes: map[string]int{}}
		if err := c.readAntigravityStep(agyUser, data); err == nil {
			t.Fatalf("accepted malformed protobuf: %x", data)
		}
	}
	c := Conversation{Losses: map[string]int{}, Notes: map[string]int{}}
	data := protoBytes(19, protoJoin(protoText(2, "text"), protoBytes(3, protoText(42, "unsupported image"))))
	if err := c.readAntigravityStep(agyUser, data); err != nil {
		t.Fatal(err)
	}
	if c.Losses["Antigravity user content field 42"] != 1 {
		t.Fatalf("unreported unknown content: %+v", c.Losses)
	}
}

func TestAntigravityRollsBackFailedRegistration(t *testing.T) {
	c := conversionFixture(t)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "conversation_summaries.db"), []byte("not a database"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Write(c, targetHarness("antigravity", root), false); err == nil {
		t.Fatal("accepted invalid registry")
	}
	files, err := os.ReadDir(filepath.Join(root, "conversations"))
	if err != nil || len(files) != 0 {
		t.Fatalf("orphaned failed conversion: %v %v", files, err)
	}
}

func TestCodexRollbackExcludesDiscardedContent(t *testing.T) {
	c := conversionFixture(t)
	f, err := os.OpenFile(c.Source.File, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(`{"type":"response_item","payload":{"type":"message","role":"user","content":"discard this turn"}}
{"type":"response_item","payload":{"type":"reasoning","encrypted_content":"discarded"}}
{"type":"event_msg","payload":{"type":"thread_rolled_back","num_turns":1}}
`)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := Load("codex", c.Source)
	if err != nil {
		t.Fatal(err)
	}
	assertHistory(t, loaded, c)
	if len(loaded.Losses) != 0 {
		t.Fatalf("discarded branch affected fidelity: %+v", loaded.Losses)
	}
}

func TestRejectMalformedDestinationIDs(t *testing.T) {
	c := conversionFixture(t)
	for _, tc := range []struct{ format, id string }{
		{"pi", "11111111111141118111111111111111"},
		{"omp", "{11111111-1111-4111-8111-111111111111}"},
		{"opencode", "ses_"},
		{"opencode", "ses_bad.id"},
		{"opencode", "ses_" + strings.Repeat("a", 129)},
	} {
		root := t.TempDir()
		h := targetHarness(tc.format, root)
		if tc.format == "opencode" {
			h.DB = config.StringList{filepath.Join(root, "opencode.db")}
		}
		if _, err := WriteWithID(c, h, tc.id, true); err == nil || !strings.Contains(err.Error(), "Session ID") {
			t.Fatalf("%s accepted %q: %v", tc.format, tc.id, err)
		}
		if files, err := os.ReadDir(root); err != nil || len(files) != 0 {
			t.Fatalf("%s wrote before rejecting %q: %v %v", tc.format, tc.id, files, err)
		}
	}
}

func TestConversionCollisionPreservesExistingTranscript(t *testing.T) {
	c := Conversation{Source: session.Session{Details: session.Details{Dir: t.TempDir()}}, Messages: []Message{{Role: "user", Parts: []Part{{Kind: "text", Text: "original history"}}}}}
	target := targetHarness("claude", t.TempDir())
	defer uuid.SetRand(nil)
	uuid.SetRand(bytes.NewReader(make([]byte, 32)))
	first, err := Write(c, target, false)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(first.Path)
	if err != nil {
		t.Fatal(err)
	}
	c.Messages[0].Parts[0].Text = "replacement history"
	uuid.SetRand(bytes.NewReader(make([]byte, 32)))
	second, err := Write(c, target, false)
	if !errors.Is(err, os.ErrExist) || second.Path != first.Path {
		t.Fatalf("collision = %+v, %v", second, err)
	}
	after, err := os.ReadFile(first.Path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("collision changed existing history: %v", err)
	}
	files, err := os.ReadDir(filepath.Dir(first.Path))
	if err != nil || len(files) != 1 {
		t.Fatalf("collision left temporary output: %v, %v", files, err)
	}
}

func TestWriteFileExclusiveInRootBlocksTraversalAndSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := writeFileExclusiveInRoot(root, "../escape.jsonl", []byte("bad"), 0o600); err == nil {
		t.Fatal("expected traversal path to fail")
	}
	if runtime.GOOS == "windows" {
		return
	}
	linkDir := filepath.Join(root, "projects")
	if err := os.Symlink(outside, linkDir); err != nil {
		t.Fatal(err)
	}
	if err := writeFileExclusiveInRoot(root, filepath.Join("projects", "p", "escape.jsonl"), []byte("bad"), 0o600); err == nil {
		t.Fatal("expected symlink escape outside root to fail")
	}
	if _, err := os.Stat(filepath.Join(outside, "p", "escape.jsonl")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("symlink escape created outside file: %v", err)
	}
}

func TestEnsureOpenCodeV2SchemaIdempotent(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "opencode.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	for i := range 2 {
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := EnsureOpenCodeV2Schema(tx); err != nil {
			_ = tx.Rollback()
			t.Fatalf("pass %d: EnsureOpenCodeV2Schema: %v", i, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []string{"session_v2", "session_message", "session_part"} {
		var name string
		if err := db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, want).Scan(&name); err != nil || name != want {
			t.Fatalf("missing table %q: %v", want, err)
		}
	}
}
