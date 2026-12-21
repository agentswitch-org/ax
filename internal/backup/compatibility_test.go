package backup_test

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/backup"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/convert"
	"github.com/agentswitch-org/ax/internal/session"
)

const (
	parentID = "11111111-1111-4111-8111-111111111111"
	childID  = "22222222-2222-4222-8222-222222222222"
)

func fixtureHost(t *testing.T, formats ...string) (string, config.Config) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	cfg := isolatedHarnessConfig(home)
	cfg.Harnesses = slices.DeleteFunc(cfg.Harnesses, func(h config.Harness) bool { return !slices.Contains(formats, h.Format) })
	for i := range cfg.Harnesses {
		h := &cfg.Harnesses[i]
		var glob string
		switch h.Format {
		case "omp":
			glob = ".omp/agent/sessions/*/*/*.jsonl"
		case "pi":
			glob = ".pi/agent/sessions/*/*/*/run-*/session.jsonl"
		}
		if glob != "" {
			h.Stores = append(h.Stores, config.Store{Glob: filepath.Join(home, glob)})
		}
	}
	return home, cfg
}

func putFixture(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}
func fixtureSession(t *testing.T, cfg config.Config, id string) session.Session {
	t.Helper()
	all := session.Index(cfg)
	s, ok := findByID(all, id)
	if !ok {
		t.Fatalf("missing Session %s in %v", id, all)
	}
	return s
}
func canonical(id, h, dir string) backup.SessionRecord {
	return backup.SessionRecord{SchemaVersion: backup.SchemaVersion, Origin: backup.SessionOrigin{SessionID: id, Harness: h, Format: h, Dir: dir}, Summary: session.Details{ID: id, Harness: h, Dir: dir}, Messages: []backup.Message{{Role: "user", Parts: []backup.Part{{Kind: "text", Text: "replacement"}}}}}
}
func TestOverwriteSafetyAndLossPreflight(t *testing.T) {
	home, cfg := fixtureHost(t, "claude", "opencode", "codex")
	path := filepath.Join(home, ".claude", "projects", "-work", parentID+".jsonl")
	original := fmt.Sprintf(`{"type":"user","uuid":"u1","cwd":%q,"sessionId":%q,"timestamp":"2025-05-01T00:01:00Z","message":{"role":"user","content":"irreplaceable"}}`+"\n", home, parentID)
	putFixture(t, path, original)
	owner := fixtureSession(t, cfg, parentID)
	rec := canonical(parentID, "claude", home)
	empty := rec
	empty.Messages = nil
	broken := rec
	broken.Native = &backup.NativePayload{Format: "claude", Files: []backup.NativeFile{{Path: parentID + ".jsonl", ContentBase64: base64.StdEncoding.EncodeToString([]byte("not JSON"))}}}
	active := owner
	active.LivePane = "%5"
	other := owner
	other.File = filepath.Join(home, ".other", "projects", "-work", parentID+".jsonl")
	for _, tc := range []struct {
		name   string
		rec    backup.SessionRecord
		owner  session.Session
		target string
	}{{"empty", empty, owner, ""}, {"invalid native", broken, owner, ""}, {"active", rec, active, ""}, {"other store", rec, other, ""}, {"typo", rec, owner, "codxe"}, {"different harness", rec, owner, "codex"}} {
		t.Run(tc.name, func(t *testing.T) {
			for _, dry := range []bool{true, false} {
				res := backup.ImportSession(cfg, tc.rec, []session.Session{tc.owner}, backup.ImportOptions{Conflict: backup.ConflictOverwrite, TargetHarness: tc.target, DryRun: dry})
				if res.Status != "error" {
					t.Fatalf("dry=%v: %+v", dry, res)
				}
				if got, err := os.ReadFile(path); err != nil || string(got) != original {
					t.Fatalf("lost original on dry=%v: %s %v", dry, got, err)
				}
			}
		})
	}
	// A late failure, after publication of the replacement, must undo it.
	if err := os.MkdirAll(axdir.StatePath("meta", parentID+".json"), 0700); err != nil {
		t.Fatal(err)
	}
	res := backup.ImportSession(cfg, rec, []session.Session{owner}, backup.ImportOptions{Conflict: backup.ConflictOverwrite})
	if res.Status != "error" || !strings.Contains(res.Error, "meta") {
		t.Fatalf("expected late metadata failure: %+v", res)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != original {
		t.Fatalf("failed file rollback: %s %v", got, err)
	}
	for _, h := range []string{"opencode", "claude"} {
		media := canonical(childID, h, home)
		media.Messages[0].Parts = append(media.Messages[0].Parts, backup.Part{Kind: "image", MIME: "image/png", Data: "QQ=="})
		for _, dry := range []bool{true, false} {
			res := backup.ImportSession(cfg, media, nil, backup.ImportOptions{TargetHarness: "opencode", DryRun: dry})
			if res.Status != "error" || len(res.Losses) == 0 {
				t.Fatalf("%s lost media silently: %+v", h, res)
			}
		}
		res := backup.ImportSession(cfg, media, nil, backup.ImportOptions{TargetHarness: "opencode", AllowLoss: true, DryRun: true})
		if res.Status != "would_restore" || len(res.Losses) == 0 {
			t.Fatalf("loss opt-in preflight: %+v", res)
		}
	}
	foreign := `C:\work\app`
	prefix := `C:\work`
	if runtime.GOOS == "windows" {
		foreign = "/work/app"
		prefix = "/work"
	}
	rec = canonical(childID, "claude", foreign)
	if res := backup.ImportSession(cfg, rec, nil, backup.ImportOptions{DryRun: true}); res.Status != "error" {
		t.Fatalf("foreign cwd accepted: %+v", res)
	}
	res = backup.ImportSession(cfg, rec, nil, backup.ImportOptions{RemapDirs: map[string]string{prefix: home}, DryRun: true})
	if res.Dir != filepath.Join(home, "app") || res.Status != "would_restore" {
		t.Fatalf("foreign cwd mapping: %+v", res)
	}
}

func TestSelectiveRestoreAndBatchOwnership(t *testing.T) {
	home, cfg := fixtureHost(t, "claude", "codex")
	run := func(records []backup.SessionRecord, opts backup.RestoreOptions) (backup.RestoreResult, error) {
		var buf bytes.Buffer
		if _, err := backup.WriteArchive(&buf, backup.Manifest{BackupID: "fixture"}, records); err != nil {
			t.Fatal(err)
		}
		opts.ArchiveRef = "-"
		opts.Stdin = &buf
		opts.DryRun = true
		return backup.Restore(t.Context(), cfg, opts)
	}
	rows := []backup.SessionRecord{canonical(parentID, "claude", home), canonical(parentID+"a", "claude", home)}
	for _, f := range []backup.FilterOptions{{}, {Query: " "}, {Sessions: []string{" "}}, {Sessions: []string{"1111"}}} {
		if _, err := run(rows, backup.RestoreOptions{Filter: f}); err == nil {
			t.Fatalf("unsafe selection: %+v", f)
		}
	}
	got, err := run(rows, backup.RestoreOptions{Filter: backup.FilterOptions{Sessions: []string{parentID}}})
	if err != nil || got.Total != 1 || got.Items[0].OriginID != parentID {
		t.Fatalf("exact ID: %+v %v", got, err)
	}
	rows[1] = canonical(parentID, "codex", home)
	got, err = run(rows, backup.RestoreOptions{All: true, TargetHarness: "claude", Conflict: backup.ConflictOverwrite})
	if err != nil || got.Restored != 1 || got.Errors != 1 {
		t.Fatalf("duplicate destination ID: %+v %v", got, err)
	}
}

// This is an independently constructed provider schema, not the AX writer's DDL.
const sparseOpenCode = `CREATE TABLE session_v2(id TEXT PRIMARY KEY,directory TEXT,title TEXT,model TEXT,cost REAL,tokens_input INTEGER,tokens_output INTEGER,tokens_cache_read INTEGER,tokens_cache_write INTEGER,time_updated INTEGER);
CREATE TABLE session_message(id TEXT,session_id TEXT,type TEXT,seq INTEGER,time_created INTEGER,data TEXT);
CREATE TABLE session_part(message_id TEXT,session_id TEXT,ordinal INTEGER,type TEXT,data TEXT);`

func TestOpenCodeProviderSchemaAndTransactionalOverwrite(t *testing.T) {
	home, cfg := fixtureHost(t, "opencode")
	h := cfg.Harnesses[0]
	path := h.Stores[0].DB
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	exec(sparseOpenCode)
	conv := convert.Conversation{Source: session.Session{Details: session.Details{ID: parentID, Dir: home, Title: "provider fixture"}}, Messages: []convert.Message{{Role: "user", Parts: []convert.Part{{Kind: "text", Text: "keep original"}}}}}
	if _, err := convert.WriteWithID(conv, h, parentID, false); err != nil {
		t.Fatal(err)
	}
	owner := fixtureSession(t, cfg, parentID)
	rec, err := backup.ExportSession(cfg, h, owner, backup.ExportOptions{IncludeNative: true})
	if err != nil || len(rec.Messages) != 1 || rec.Messages[0].Parts[0].Text != "keep original" {
		t.Fatalf("provider export: %+v %v", rec, err)
	}
	exec(`CREATE TRIGGER fail_insert BEFORE INSERT ON session_part BEGIN SELECT RAISE(ABORT,'fixture rejection'); END;`)
	for _, dry := range []bool{true, false} {
		for _, native := range []bool{true, false} {
			res := backup.ImportSession(cfg, rec, []session.Session{owner}, backup.ImportOptions{Conflict: backup.ConflictOverwrite, DryRun: dry, ForceCanon: !native})
			if res.Status != "error" || !strings.Contains(res.Error, "fixture rejection") {
				t.Fatalf("expected transaction failure: %+v", res)
			}
			var text string
			if err := db.QueryRow(`SELECT p.data FROM session_v2 s JOIN session_message m ON s.id=m.session_id JOIN session_part p ON p.message_id=m.id WHERE s.id=?`, parentID).Scan(&text); err != nil || !strings.Contains(text, "keep original") {
				t.Fatalf("lost rows: %q %v", text, err)
			}
		}
	}
	exec(`DROP TRIGGER fail_insert`)
	if got := backup.ImportSession(cfg, canonical(childID, "opencode", home), nil, backup.ImportOptions{}); got.Status != "restored" {
		t.Fatalf("canonical sparse restore: %+v", got)
	}
	owner.ID = "missing"
	if _, err := backup.ExportSession(cfg, h, owner, backup.ExportOptions{IncludeNative: true}); err == nil {
		t.Fatal("accepted missing Session")
	}
	owner.ID = parentID
	exec(`UPDATE session_part SET data='bad data'`)
	if _, err := backup.ExportSession(cfg, h, owner, backup.ExportOptions{}); err == nil {
		t.Fatal("ignored corrupt part JSON")
	}
	exec(`DROP TABLE session_part`)
	if _, err := backup.ExportSession(cfg, h, owner, backup.ExportOptions{}); err == nil {
		t.Fatal("ignored part query failure")
	}
}

func TestGrokChronologyAndPartialExport(t *testing.T) {
	home, cfg := fixtureHost(t, "grok")
	dir := filepath.Join(home, ".grok", "sessions", "work", parentID)
	putFixture(t, filepath.Join(dir, "summary.json"), fmt.Sprintf(`{"info":{"id":%q,"cwd":%q},"generated_title":"provider fixture","created_at":"2025-03-03T10:00:00Z"}`, parentID, home))
	path := filepath.Join(dir, "updates.jsonl")
	putFixture(t, path, `{"method":"session/update","params":{"update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"find"}}}}
{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call","toolCallId":"a","name":"read","rawInput":{}}}}
{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call_update","toolCallId":"a","status":"completed","rawOutput":"found"}}}
{"method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"after tool"}}}}
`)
	s := fixtureSession(t, cfg, parentID)
	conv, err := convert.LoadForBackup("grok", s)
	if err != nil || len(conv.Messages) != 4 || conv.Messages[2].Role != "tool" || conv.Messages[3].Parts[0].Text != "after tool" {
		t.Fatalf("chronology: %v %v", conv.Messages, err)
	}
	loc := t.TempDir()
	opts := backup.CreateOptions{Target: loc, ChangedOnly: true}
	for _, want := range []int{1, 0} {
		res, err := backup.Create(t.Context(), cfg, opts)
		if err != nil || res.Partial || res.SessionCount != want {
			t.Fatalf("incremental: %+v %v", res, err)
		}
		vr, _, err := backup.Verify(t.Context(), cfg, res.Filename, loc, nil)
		if err != nil || !vr.OK {
			t.Fatalf("verify clean incremental: %+v %v", vr, err)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	opts.Sessions = []string{parentID}
	res, err := backup.Create(t.Context(), cfg, opts)
	if err != nil || !res.Partial || len(res.Warnings) == 0 || res.SessionCount != 0 {
		t.Fatalf("missing export not reported: %+v %v", res, err)
	}
	vr, _, err := backup.Verify(t.Context(), cfg, res.Filename, loc, nil)
	if err != nil || vr.OK || len(vr.Errors) == 0 {
		t.Fatalf("verified incomplete archive: %+v %v", vr, err)
	}
}

func TestChildSessionProviderLayouts(t *testing.T) {
	for _, format := range []string{"pi", "omp", "grok"} {
		t.Run(format, func(t *testing.T) {
			home, cfg := fixtureHost(t, format)
			if format == "grok" {
				base := filepath.Join(home, ".grok", "sessions", "work")
				for _, id := range []string{parentID, childID} {
					putFixture(t, filepath.Join(base, id, "summary.json"), fmt.Sprintf(`{"info":{"id":%q,"cwd":%q},"generated_title":"grok fixture","created_at":"2025-05-01T12:00:00Z"}`, id, home))
					putFixture(t, filepath.Join(base, id, "updates.jsonl"), fmt.Sprintf(`{"method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"task"}}}}`+"\n", id))
				}
				putFixture(t, filepath.Join(base, parentID, "subagents", "task", "meta.json"), fmt.Sprintf(`{"parent_session_id":%q,"child_session_id":%q}`, parentID, childID))
			} else {
				stem := filepath.Join(home, "."+format, "agent", "sessions", "project", "2025-05-01T12-00-00.000Z_"+parentID)
				child := filepath.Join(stem, "child.jsonl")
				if format == "pi" {
					child = filepath.Join(stem, "research", "run-1", "session.jsonl")
				}
				title := ""
				if format == "omp" {
					title = `{"type":"title","v":1,"title":"Research","pad":"     "}` + "\n"
				}
				for id, path := range map[string]string{parentID: stem + ".jsonl", childID: child} {
					putFixture(t, path, title+fmt.Sprintf(`{"type":"session","version":3,"id":%q,"timestamp":"2025-05-01T12:00:00.000Z","cwd":%q}
{"type":"message","id":"a1","parentId":null,"timestamp":"2025-05-01T12:00:01.000Z","message":{"role":"user","content":[{"type":"text","text":"research task"}],"timestamp":1746100801000}}
`, id, home))
				}
			}
			child := fixtureSession(t, cfg, childID)
			if !child.Subagent || child.Parent != parentID {
				t.Fatalf("invalid input layout: %+v", child)
			}
			loc := t.TempDir()
			opts := backup.CreateOptions{Target: loc, ChangedOnly: true}
			created, err := backup.Create(t.Context(), cfg, opts)
			if err != nil || created.Partial || created.SessionCount != 2 {
				t.Fatalf("create: %+v %v", created, err)
			}
			if empty, err := backup.Create(t.Context(), cfg, opts); err != nil || empty.SessionCount != 0 || empty.Partial {
				t.Fatalf("unchanged family: %+v %v", empty, err)
			}
			f, err := os.OpenFile(child.File, os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteString("\n"); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			inc, err := backup.Create(t.Context(), cfg, opts)
			if err != nil || inc.SessionCount != 2 || inc.Partial {
				t.Fatalf("child-only change lost parent: %+v %v", inc, err)
			}
			dst, dstCfg := fixtureHost(t, format)
			restore := backup.RestoreOptions{From: loc, ArchiveRef: created.Filename, DirOverride: dst, Filter: backup.FilterOptions{Sessions: []string{childID}}}
			if _, err := backup.Restore(t.Context(), dstCfg, restore); err == nil || len(session.Index(dstCfg)) != 0 {
				t.Fatal("accepted orphan restore")
			}
			restore.Filter = backup.FilterOptions{}
			restore.All = true
			for _, fork := range []bool{false, true} {
				if fork {
					restore.Conflict = backup.ConflictFork
				}
				got, err := backup.Restore(t.Context(), dstCfg, restore)
				if err != nil || got.Errors != 0 || len(got.Items) != 2 {
					t.Fatalf("fork=%v: %+v %v", fork, got, err)
				}
				p, c := got.Items[0], got.Items[1]
				if p.OriginID != parentID || c.OriginID != childID || (fork && (p.RestoredID == parentID || c.RestoredID == childID)) {
					t.Fatalf("family order/remap: %+v", got)
				}
				restored := fixtureSession(t, dstCfg, c.RestoredID)
				if !restored.Subagent || restored.Parent != p.RestoredID {
					t.Fatalf("lost child classification: %+v", restored)
				}
			}
		})
	}
}

func TestAntigravityOverwriteKeepsBrain(t *testing.T) {
	home, cfg := fixtureHost(t, "antigravity")
	seed := seedAntigravityFixture(t, home, home)
	owner := fixtureSession(t, cfg, seed.sessionID)
	brain := filepath.Join(filepath.Dir(owner.Database), "brain", owner.ID)
	keep := filepath.Join(brain, "plan.md")
	putFixture(t, keep, "unrelated artifact")
	rec, err := backup.ExportSession(cfg, cfg.Harnesses[0], owner, backup.ExportOptions{IncludeNative: true})
	if err != nil {
		t.Fatal(err)
	}
	got := backup.ImportSession(cfg, rec, []session.Session{owner}, backup.ImportOptions{Conflict: backup.ConflictOverwrite})
	if got.Status != "overwritten" {
		t.Fatalf("overwrite: %+v", got)
	}
	if b, err := os.ReadFile(keep); err != nil || string(b) != "unrelated artifact" {
		t.Fatalf("lost brain artifact: %q %v", b, err)
	}
}

func TestCodexForkEventAttribution(t *testing.T) {
	home, cfg := fixtureHost(t, "codex")
	seed := seedCodexFixture(t, home, home)
	s := fixtureSession(t, cfg, seed.sessionID)
	f, err := os.OpenFile(s.File, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{s.ID, childID} {
		if err := json.NewEncoder(f).Encode(map[string]any{"type": "event_msg", "timestamp": time.Now().UTC(), "payload": map[string]string{"type": "agent_message", "thread_id": id, "message": "reply"}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	rec, err := backup.ExportSession(cfg, cfg.Harnesses[0], s, backup.ExportOptions{IncludeNative: true})
	if err != nil {
		t.Fatal(err)
	}
	got := backup.ImportSession(cfg, rec, []session.Session{s}, backup.ImportOptions{Conflict: backup.ConflictFork})
	if got.Status != "forked" {
		t.Fatalf("fork: %+v", got)
	}
	b, err := os.ReadFile(got.Path)
	if err != nil || bytes.Contains(b, []byte(`"thread_id":"`+s.ID+`"`)) || !bytes.Contains(b, []byte(`"thread_id":"`+got.RestoredID+`"`)) || !bytes.Contains(b, []byte(`"thread_id":"`+childID+`"`)) {
		t.Fatalf("wrong thread IDs: %s %v", b, err)
	}
}
