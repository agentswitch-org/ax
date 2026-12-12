package session

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
)

func TestDelegatedSessionDiscoveryAndCache(t *testing.T) {
	for _, format := range []string{"claude", "pi"} {
		t.Run(format, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			root := t.TempDir()
			var h config.Harness
			for _, candidate := range config.Default().Harnesses {
				if candidate.Format == format {
					h = candidate
				}
			}
			var records map[string]string
			if format == "claude" {
				t.Setenv("CLAUDE_CONFIG_DIR", root)
				h.Glob = config.StringList{filepath.Join(root, "projects", "*", "*.jsonl")}
				records = map[string]string{
					"projects/project/root.jsonl":                        `{"type":"user","sessionId":"root","parentUuid":"message","message":{"content":"Main conversation"}}`,
					"projects/project/root/subagents/agent-worker.jsonl": `{"type":"user","sessionId":"root","agentId":"worker","isSidechain":true,"message":{"content":"Delegated task"}}`,
				}
			} else {
				t.Setenv("PI_CODING_AGENT_DIR", root)
				h.Glob = config.StringList{filepath.Join(root, "sessions", "*", "*.jsonl")}
				records = map[string]string{
					"sessions/project/root.jsonl":                    `{"type":"session","id":"root","cwd":"/project"}`,
					"sessions/project/root/task/run-0/session.jsonl": `{"type":"session","id":"worker","cwd":"/project"}`,
					"sessions/project/fork.jsonl":                    `{"type":"session","id":"fork","parentSession":"/sessions/root.jsonl","cwd":"/project"}`,
				}
			}
			for path, record := range records {
				path = filepath.Join(root, filepath.FromSlash(path))
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(record+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			cfg := config.Config{Harnesses: []config.Harness{h}}
			config.ResolveStores(&cfg, nil)
			for pass := range 2 {
				got := Index(cfg)
				if len(got) != len(records) {
					t.Fatalf("pass %d: parent/child identity collision: %+v", pass, got)
				}
				for _, s := range got {
					if s.Subagent != (s.ID == "worker") || s.ID == "worker" && s.Parent != "root" {
						t.Fatalf("pass %d: wrong delegation: %+v", pass, s)
					}
				}
			}
		})
	}
}

func TestNestedPiAndArchivedCodexDiscovery(t *testing.T) {
	for _, format := range []string{"pi", "codex"} {
		t.Run(format, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			root := t.TempDir()
			var h config.Harness
			for _, candidate := range config.Default().Harnesses {
				if candidate.Format == format {
					h = candidate
				}
			}
			var paths, records []string
			if format == "pi" {
				t.Setenv("PI_CODING_AGENT_DIR", root)
				h.Glob = config.StringList{filepath.Join(root, "sessions", "*", "*.jsonl")}
				paths = []string{"sessions/project/parent/worker-a/run-0/session.jsonl", "sessions/project/parent/worker-b/run-0/session.jsonl", "sessions/project/parent/invalid/run-0/session.jsonl"}
				records = []string{`{"type":"session","id":"first-header-id","cwd":"/project"}`, `{"type":"session","id":"second-header-id","cwd":"/project"}`, `{"type":"message","message":{"role":"user","content":"no identity"}}`}
			} else {
				t.Setenv("CODEX_HOME", root)
				h.Glob = config.StringList{filepath.Join(root, "sessions", "*", "*", "*", "rollout-*.jsonl")}
				paths = []string{"sessions/2026/12/08/rollout-active.jsonl", "archived_sessions/rollout-old.jsonl", "archived_sessions/rollout-copy.jsonl"}
				records = []string{`{"type":"session_meta","payload":{"id":"active","cwd":"/active"}}`, `{"type":"session_meta","payload":{"id":"archived","cwd":"/old"}}`, `{"type":"session_meta","payload":{"id":"active","cwd":"/duplicate"}}`}
			}
			for i, path := range paths {
				path = filepath.Join(root, filepath.FromSlash(path))
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(records[i]+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			cfg := config.Config{Harnesses: []config.Harness{h}}
			config.ResolveStores(&cfg, nil)
			for pass := range 2 {
				got := Index(cfg)
				if len(got) != 2 {
					t.Fatalf("pass %d: got %d sessions: %+v", pass, len(got), got)
				}
				ids := map[string]bool{}
				for _, s := range got {
					if s.Harness != format {
						t.Fatalf("wrong harness: %+v", s)
					}
					ids[s.ID] = true
					if s.ID == "active" && s.Dir != "/active" {
						t.Fatalf("archive displaced active session: %+v", s)
					}
					name, value := cfg.Harnesses[0].TranscriptEnv(s.File)
					if name == "" || value != root {
						t.Fatalf("owning store lost for %s: %q %q", s.File, name, value)
					}
				}
				if format == "pi" && (!ids["first-header-id"] || !ids["second-header-id"]) {
					t.Fatal(fmt.Sprint(ids))
				}
				if format == "codex" && (!ids["active"] || !ids["archived"]) {
					t.Fatal(fmt.Sprint(ids))
				}
			}
		})
	}
}

func TestIndexChoosesLatestRolloutWithinEachStore(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	primary, secondary := filepath.Join(root, "primary"), filepath.Join(root, "secondary")
	for _, store := range []string{primary, secondary} {
		if err := os.MkdirAll(store, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, fixture := range []struct{ store, file, stamp, title string }{
		{primary, "rollout-a.jsonl", "2026-01-01T00:00:00Z", "old"},
		{primary, "rollout-b.jsonl", "2026-01-02T00:00:00Z", "new"},
		{secondary, "rollout-c.jsonl", "2026-01-03T00:00:00Z", "secondary"},
	} {
		data := fmt.Sprintf(`{"type":"session_meta","timestamp":%q,"payload":{"id":"same-session","cwd":"/project"}}
{"type":"response_item","payload":{"type":"message","role":"user","content":%q}}
`, fixture.stamp, fixture.title)
		if err := os.WriteFile(filepath.Join(fixture.store, fixture.file), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Config{Harnesses: []config.Harness{{Name: "codex", Format: "codex", Glob: config.StringList{filepath.Join(primary, "*.jsonl"), filepath.Join(secondary, "*.jsonl")}}}}
	check := func(title, file string) {
		t.Helper()
		got := Index(cfg)
		if len(got) != 1 || got[0].Title != title || got[0].File != filepath.Join(primary, file) {
			t.Fatalf("wrong transcript selected: %+v", got)
		}
	}
	check("new", "rollout-b.jsonl")
	check("new", "rollout-b.jsonl")
	if err := os.Remove(filepath.Join(primary, "rollout-b.jsonl")); err != nil {
		t.Fatal(err)
	}
	check("old", "rollout-a.jsonl")
}
