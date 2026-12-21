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
	for i := range cfg.Harnesses {
		h := &cfg.Harnesses[i]
		if h.Format == "claude" {
			h.Glob = config.StringList{filepath.Join(home, ".claude", "projects", "*", "*.jsonl")}
		} else {
			h.Glob = nil
			h.DB = nil
		}
	}
	cfg.Backups = []config.BackupLocation{{Name: "lab", URI: backupDir}}
	config.ResolveStores(&cfg, map[string]bool{"claude": true})
	return cfg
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
	var claudeH config.Harness
	for _, h := range cfg.Harnesses {
		if h.Format == "claude" {
			claudeH = h
			break
		}
	}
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
}
