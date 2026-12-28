package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/backup"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/convert"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/google/uuid"
)

func isolatedCLIConfig(home, backupDir string) config.Config {
	cfg := config.Default()
	cfg.Mux = "process"
	for _, h := range cfg.Harnesses {
		if h.Format == "claude" {
			h.Glob = config.StringList{filepath.Join(home, ".claude", "projects", "*", "*.jsonl")}
			cfg.Harnesses = []config.Harness{h}
			break
		}
	}
	cfg.Backups = []config.BackupLocation{{Name: "lab", URI: backupDir}}
	config.ResolveStores(&cfg, map[string]bool{"claude": true})
	return cfg
}

func TestBackupCLIRejectsConflictingRecord(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	cfg := isolatedCLIConfig(home, t.TempDir())
	id := uuid.NewString()
	rec := backup.SessionRecord{
		Origin:   backup.SessionOrigin{SessionID: id, Harness: "claude", Format: "claude", Dir: home},
		Summary:  session.Details{Harness: "codex"},
		Messages: []backup.Message{{Role: "user", Parts: []backup.Part{{Kind: "text", Text: "private message"}}}},
	}
	var data bytes.Buffer
	if _, err := backup.WriteArchive(&data, backup.Manifest{}, []backup.SessionRecord{rec}); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"verify", "-"}, {"inspect", "-", "--session", id}, {"restore", "-", "--all", "--dry-run"}, {"restore", "-", "--all"}} {
		var out bytes.Buffer
		code := runBackupCommand(cfg, args, bytes.NewReader(data.Bytes()), &out, &out)
		if code != 1 || !strings.Contains(out.String(), "identity mismatch") || strings.Contains(out.String(), "private message") {
			t.Fatalf("%v: exit=%d %s", args, code, out.String())
		}
	}
	if rows := session.IndexSaved(cfg); len(rows) != 0 {
		t.Fatalf("published inconsistent record: %+v", rows)
	}
}

func TestBackupCLICreateListInspectVerifyRestoreAndStdio(t *testing.T) {
	srcHome := t.TempDir()
	srcProj := filepath.Join(srcHome, "repo")
	backupDir := t.TempDir()
	if err := os.MkdirAll(srcProj, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", srcHome)
	t.Setenv("USERPROFILE", srcHome)
	t.Setenv("XDG_STATE_HOME", filepath.Join(srcHome, "state"))

	cfg := isolatedCLIConfig(srcHome, backupDir)
	claudeH := cfg.Harnesses[0]
	sid := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Second)
	_, err := convert.WriteWithID(convert.Conversation{
		Source: session.Session{
			Details: session.Details{ID: sid, Harness: "claude", Dir: srcProj, Title: "CLI backup test", Last: now},
			Format:  "claude",
			Created: now,
		},
		Messages: []convert.Message{
			{Role: "user", Time: now, Parts: []convert.Part{{Kind: "text", Text: "verify cli backup flow"}}},
			{Role: "assistant", Model: "claude-sonnet", Time: now.Add(time.Second), Parts: []convert.Part{{Kind: "text", Text: "cli backup works"}}},
		},
	}, claudeH, sid, true)
	if err != nil {
		t.Fatalf("seed claude session: %v", err)
	}

	// 1. ax backup create --to lab --changed --json
	var out, errBuf bytes.Buffer
	code := runBackupCommand(cfg, []string{"create", "--to", "lab", "--changed", "--json"}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("create failed (%d): stderr=%s stdout=%s", code, errBuf.String(), out.String())
	}
	var created backup.CreateResult
	if err := json.Unmarshal(out.Bytes(), &created); err != nil {
		t.Fatalf("decode create json: %v (%s)", err, out.String())
	}
	if created.SessionCount != 1 || !strings.HasSuffix(created.Filename, ".axbak") {
		t.Fatalf("unexpected create result: %+v", created)
	}

	// 2. Second --changed run skips the unchanged session.
	out.Reset()
	errBuf.Reset()
	code = runBackupCommand(cfg, []string{"create", "--to", "lab", "--changed", "--json"}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("second create --changed failed (%d): %s", code, errBuf.String())
	}
	var second backup.CreateResult
	if err := json.Unmarshal(out.Bytes(), &second); err != nil {
		t.Fatal(err)
	}
	if second.SessionCount != 0 || second.Skipped != 1 {
		t.Fatalf("expected second --changed to skip 1 unchanged session, got %+v", second)
	}

	// 3. ax backup list --from lab --merged --json
	out.Reset()
	errBuf.Reset()
	code = runBackupCommand(cfg, []string{"list", "--from", "lab", "--merged", "--json"}, nil, &out, &errBuf)
	if code != 0 || !strings.Contains(out.String(), sid) {
		t.Fatalf("list --merged failed (%d): out=%s err=%s", code, out.String(), errBuf.String())
	}

	// 4. ax backup inspect & verify
	out.Reset()
	errBuf.Reset()
	code = runBackupCommand(cfg, []string{"inspect", created.Filename, "--from", "lab", "--json"}, nil, &out, &errBuf)
	if code != 0 || !strings.Contains(out.String(), "verify cli backup flow") {
		t.Fatalf("inspect failed (%d): out=%s err=%s", code, out.String(), errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	code = runBackupCommand(cfg, []string{"verify", created.Filename, "--from", "lab", "--json"}, nil, &out, &errBuf)
	if code != 0 || !strings.Contains(out.String(), `"ok": true`) {
		t.Fatalf("verify failed (%d): out=%s err=%s", code, out.String(), errBuf.String())
	}

	// 5. Stdio pipe: create --to - -> inspect - & restore - --dry-run
	var pipeZip bytes.Buffer
	errBuf.Reset()
	code = runBackupCommand(cfg, []string{"create", "--to", "-"}, nil, &pipeZip, &errBuf)
	if code != 0 || pipeZip.Len() == 0 {
		t.Fatalf("create --to - failed (%d): err=%s", code, errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	code = runBackupCommand(cfg, []string{"restore", "-", "--all", "--dry-run", "--json"}, bytes.NewReader(pipeZip.Bytes()), &out, &errBuf)
	if code != 0 || !strings.Contains(out.String(), `"skipped": 1`) {
		t.Fatalf("restore - --dry-run failed (%d): out=%s err=%s", code, out.String(), errBuf.String())
	}

	out.Reset()
	code = runBackupCommand(cfg, []string{"verify", "-", "--json"}, bytes.NewReader(pipeZip.Bytes()), &out, &errBuf)
	if code != 0 || !strings.Contains(out.String(), `"ok": true`) {
		t.Fatalf("verify stdin: %d %s %s", code, out.String(), errBuf.String())
	}
	dst := filepath.Join(srcHome, "remapped")
	out.Reset()
	code = runBackupCommand(cfg, []string{"restore", "-", "--all", "--on-conflict", "fork", "--remap-dir", srcProj + "=" + dst, "--json"}, bytes.NewReader(pipeZip.Bytes()), &out, &errBuf)
	var result backup.RestoreResult
	if code != 0 || json.Unmarshal(out.Bytes(), &result) != nil || result.Forked != 1 || len(result.Items) != 1 || result.Items[0].Dir != dst {
		t.Fatalf("local remap: %d %s %s", code, out.String(), errBuf.String())
	}
	for _, row := range session.IndexSaved(cfg) {
		if row.ID == result.Items[0].RestoredID && row.Dir == dst {
			return
		}
	}
	t.Fatal("remapped fork missing from saved Sessions")
}
