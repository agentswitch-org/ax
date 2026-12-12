package app

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestGrokNativePlansAndDuplicateGuard(t *testing.T) {
	isolate(t)
	root := t.TempDir()
	t.Setenv("GROK_HOME", root)
	cfg := config.Default()
	config.ResolveStores(&cfg, nil)
	h := harnessByName(cfg.Harnesses)["grok"]
	const id = "11111111-2222-4333-8444-555555555555"
	s := session.Session{Details: session.Details{ID: id, Harness: "grok", Dir: t.TempDir()}, File: filepath.Join(root, "sessions", "group", id, "updates.jsonl")}
	p, err := launchPlan(h, s.Dir, id, "")
	if err != nil || !slices.Equal(p.Argv, []string{"grok", "--session-id", id}) {
		t.Fatal(p, err)
	}
	p, err = resumePlan(h, s, nil)
	if err != nil || p.Dir != s.Dir || !slices.Equal(p.Argv, []string{"grok", "--resume", id}) || !slices.Contains(p.Env, "GROK_HOME="+root) {
		t.Fatal(p, err)
	}
	pid := os.Getpid()
	start := live.ProcessStartedAt(pid).UnixMicro()
	if start <= 0 {
		t.Skip("no process birth token")
	}
	for _, stamp := range []int64{start, start - 1} {
		data := fmt.Sprintf(`[{"session_id":%q,"pid":%d,"pid_start":%d}]`, id, pid, stamp)
		if err := os.WriteFile(filepath.Join(root, "active_sessions.json"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		err := localAttachPreflight(h, s, "grok --resume "+id)
		if stamp == start && (err == nil || !strings.Contains(err.Error(), "duplicate")) || stamp != start && err != nil {
			t.Fatal(stamp, err)
		}
	}
}
