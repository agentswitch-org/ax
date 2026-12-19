package app

import (
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCodexIdentityKeepsConfiguredItems(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".codex")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMUX", "fixture")
	t.Setenv("CODEX_HOME", root)
	for _, tc := range []struct {
		conf string
		argv []string
		want bool
	}{{"[tui]\nstatus_line=['model','context-used']", []string{"codex"}, true}, {"[tui]\nstatus_line=['model','context-used']", []string{"codex", "-c", "check_for_update_on_startup=false"}, true}, {"[tui]\nstatus_line=[]", []string{"codex"}, false}, {"", []string{"codex", "exec", "hello"}, false}, {"", []string{"codex", "-c", "tui.status_line=[]"}, false}} {
		if err := os.WriteFile(filepath.Join(root, "config.toml"), []byte(tc.conf), 0600); err != nil {
			t.Fatal(err)
		}
		p := nativeCommand{Argv: tc.argv, Dir: filepath.Join(home, "project")}
		prepareCodexIdentity(config.Harness{Format: "codex"}, &p)
		if got := strings.Contains(strings.Join(p.Argv, " "), `["thread-id","model","context-used","provider"]`); got != tc.want {
			t.Fatal(p.Argv)
		}
	}
}
func TestPermissionRestartWaitsForCurrentTurnOnly(t *testing.T) {
	birth := time.Now()
	s := session.Session{TurnState: "working", TurnAt: birth}
	if !permissionTurnBusy(s, birth) {
		t.Fatal("interrupted turn")
	}
	s.TurnState = "blocked"
	if !permissionTurnBusy(s, birth) {
		t.Fatal("interrupted approval")
	}
	s.TurnAt = birth.Add(-time.Second)
	if permissionTurnBusy(s, birth) {
		t.Fatal("wait from different process")
	}
	s.TurnState, s.TurnAt = "stop", birth
	if permissionTurnBusy(s, birth) {
		t.Fatal("wait after stop")
	}
}
