//go:build unix

package finder

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/creack/pty"
)

// Search can reach older history not present in the initial recent-turn preview.
func TestPreviewSearchHistoryPTY(t *testing.T) {
	if os.Getenv("AX_TEST_HISTORY_PICKER") == "1" {
		root := t.TempDir()
		t.Setenv("XDG_STATE_HOME", root)
		t.Setenv("HOME", root)
		cfg := config.Default()
		cfg.DefaultLocation = "all"
		row := session.Session{Details: session.Details{ID: "fixture", Name: "history fixture", Harness: "claude", Dir: root}, LastOpened: time.Now(), File: filepath.Join(root, "fixture.jsonl")}
		const first = `{"type":"user","message":{"role":"user","content":"needle history-witness"}}` + "\n"
		const recent = `{"type":"user","message":{"role":"user","content":"recent-witness"}}` + "\n"
		if err := os.WriteFile(row.File, []byte(first+strings.Repeat(recent, 15)), 0600); err != nil {
			t.Fatal(err)
		}
		if err := New(nil, false).Pick(View{Config: cfg, Sessions: []session.Session{row}}, func(Choice) error {
			t.Fatal("search unexpectedly activated a Session")
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPreviewSearchHistoryPTY$")
	cmd.Env = append(os.Environ(), "AX_TEST_HISTORY_PICKER=1", "TERM=xterm-256color")
	tty, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 32, Cols: 120})
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	var screen bytes.Buffer
	var buf [4096]byte
	searched, found := false, false
	for {
		n, err := tty.Read(buf[:])
		screen.Write(buf[:n])
		if !searched && bytes.Contains(screen.Bytes(), []byte("recent-witness")) {
			screen.Reset()
			_, _ = tty.WriteString("/needle")
			searched = true
		} else if searched && !found && bytes.Contains(screen.Bytes(), []byte("history-witness")) {
			_, _ = tty.WriteString("\x03")
			found = true
		}
		if err != nil {
			break
		}
	}
	if err := cmd.Wait(); err != nil || !found {
		t.Fatalf("picker history: searched=%v found=%v %v\n%s", searched, found, err, screen.String())
	}
}
