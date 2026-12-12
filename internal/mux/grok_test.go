package mux

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
)

func TestGrokForegroundAndActiveSession(t *testing.T) {
	names := map[string]bool{"grok": true}
	for _, exe := range []string{"grok", "/cache/grok-1.0.106-macos-aarch64"} {
		pid, name := foregroundClient("11 11 11 "+exe, "grok-1.0.106-ma", names, "")
		if pid != 11 || name != "grok" {
			t.Fatal(pid, name)
		}
	}
	if _, name := foregroundClient("11 11 11 grok-helper", "grok-1.0.106-ma", names, ""); name != "" {
		t.Fatal(name)
	}
	root := t.TempDir()
	cfg := config.Config{Harnesses: []config.Harness{{Format: "grok", Glob: config.StringList{filepath.Join(root, "sessions", "*", "*", "summary.json")}}}}
	pid := os.Getpid()
	start := live.ProcessStartedAt(pid).UnixMicro()
	if start <= 0 {
		t.Skip("no process birth token")
	}
	const a = "11111111-2222-4333-8444-555555555555"
	const b = "21111111-2222-4333-8444-555555555555"
	entry := func(id string, stamp int64) string {
		return fmt.Sprintf(`{"session_id":%q,"pid":%d,"pid_start":%d}`, id, pid, stamp)
	}
	for _, tc := range []struct {
		rows, id string
		running  bool
	}{{entry(a, start), a, true}, {entry(b, start), b, false}, {entry(a, start-1), "", false}, {entry(a, start) + "," + entry(b, start), "", true}, {"", "", false}} {
		if err := os.WriteFile(filepath.Join(root, "active_sessions.json"), []byte("["+tc.rows+"]"), 0600); err != nil {
			t.Fatal(err)
		}
		ps := []Pane{{Agent: "grok", PID: pid, ID: "%3", Locator: "owner:1.0", SessionID: a, Tag: a}}
		identifyGrokPanes(ps, cfg)
		if ps[0].SessionID != tc.id || live.ReadGrokOwners(cfg.Harnesses).Running(a) != tc.running {
			t.Fatal(tc, ps)
		}
		if tc.id != "" {
			p, ok := SessionPane(ps, tc.id)
			if !ok || p.ID != "%3" {
				t.Fatal(p, ok)
			}
		}
	}
}
