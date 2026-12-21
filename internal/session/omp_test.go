package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
)

func ompTestConfig(t *testing.T, home, shared string) config.Config {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("OMP_PROFILE", "")
	t.Setenv("PI_PROFILE", "")
	t.Setenv("PI_CODING_AGENT_DIR", shared)
	cfg := config.Default()
	cfg.Harnesses = nil
	for _, h := range config.Default().Harnesses {
		if h.Format == "omp" || h.Format == "pi" {
			cfg.Harnesses = append(cfg.Harnesses, h)
		}
	}
	config.ResolveStores(&cfg, nil)
	return cfg
}

func TestOMPReclassifiesLegacyPiCache(t *testing.T) {
	for _, store := range []string{"custom", ".omp/agent"} {
		t.Run(store, func(t *testing.T) {
			home := t.TempDir()
			root := filepath.Join(home, store)
			cfg := ompTestConfig(t, home, root)
			path := filepath.Join(root, "sessions", "-example", "saved.jsonl")
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			const transcript = `{"type":"title","v":1,"title":"Original title","pad":"     "}
{"type":"session","version":3,"id":"saved","cwd":"/work"}
`
			if err := os.WriteFile(path, []byte(transcript), 0600); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			legacy := indexCache{Version: 23, Entries: map[string]cacheEntry{
				path: {Format: "pi", Size: info.Size(), MTime: info.ModTime().UnixNano(),
					Sess: Session{Details: Details{ID: "saved", Harness: "pi"}, File: path}},
			}}
			if err := axdir.WriteJSON(filepath.Join(axdir.State(), "index-v23.json"), legacy); err != nil {
				t.Fatal(err)
			}
			for pass := range 2 {
				rows := Index(cfg)
				if len(rows) != 1 || rows[0].ID != "saved" || rows[0].Harness != "omp" || rows[0].Title != "Original title" {
					t.Fatalf("pass %d: stale Pi classification: %+v", pass, rows)
				}
			}
		})
	}
}

func TestOMPSwitchToSharedRootAndOrphanedChild(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".pi", "agent")
	cfg := ompTestConfig(t, home, "")
	dir := filepath.Join(root, "sessions", "-repo")
	if err := os.MkdirAll(filepath.Join(dir, "deleted-parent"), 0700); err != nil {
		t.Fatal(err)
	}
	const padded = `{"type":"title","v":1,"pad":"  "}` + "\n"
	for file, data := range map[string]string{
		"main.jsonl":                padded + `{"type":"session","id":"main"}`,
		"plain.jsonl":               `{"type":"session","id":"plain"}`,
		"deleted-parent/task.jsonl": padded + `{"type":"session","id":"task"}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(data+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, shared := range []bool{false, true, false, true} {
		if shared {
			t.Setenv("PI_CODING_AGENT_DIR", root)
		} else {
			t.Setenv("PI_CODING_AGENT_DIR", "")
		}
		config.ResolveStores(&cfg, nil)
		rows := Index(cfg)
		seen := map[string]Session{}
		for _, row := range rows {
			seen[row.ID] = row
		}
		if len(seen) != len(rows) || seen["plain"].Harness != "pi" || seen["main"].Harness == "pi" || shared && (seen["main"].Harness != "omp" || !seen["task"].Subagent) {
			t.Fatalf("shared=%t: unexpected classification: %+v", shared, rows)
		}
	}
}

func TestOMPHistory(t *testing.T) {
	home := t.TempDir()
	shared := filepath.Join(home, "custom store")
	cfg := ompTestConfig(t, home, shared)
	write := func(root, file, body string) string {
		t.Helper()
		path := filepath.Join(root, "sessions", "-example", file)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	const title = `{"type":"title","v":1,"title":"Build notes","updatedAt":"2026-01-03T00:00:00Z","pad":"     "}` + "\n"
	const head = `{"type":"session","version":3,"id":"main","timestamp":"2026-01-01T00:00:00Z","cwd":"/work"}` + "\n"
	const body = `{"type":"model_change","model":"example/small"}
{"type":"thinking_level_change","thinkingLevel":"high"}
{"type":"message","timestamp":"2026-01-01T00:00:01Z","message":{"role":"user","content":[{"type":"text","text":"first prompt"}]}}
{"type":"message","timestamp":"2026-01-01T00:00:02Z","message":{"role":"assistant","provider":"example","model":"small","stopReason":"toolUse","content":[{"type":"toolCall","id":"call","name":"read","arguments":{"path":"sample"}}],"usage":{"input":11,"output":4,"cacheRead":3,"cacheWrite":2,"cost":{"total":0.25}}}}
{"type":"message","timestamp":"2026-01-01T00:00:03Z","message":{"role":"toolResult","toolCallId":"call","toolName":"read","content":[{"type":"text","text":"tool output"}]}}
{"type":"message","timestamp":"2026-01-01T00:00:04Z","message":{"role":"assistant","provider":"example","model":"small","stopReason":"stop","content":[{"type":"text","text":"final answer"}],"usage":{"input":5,"output":6,"cost":{"total":0.5}}}}
{"type":"custom","customType":"session_exit","timestamp":"2026-01-02T00:00:00Z","data":{"text":"metadata"}}
`
	path := write(shared, "renamed.jsonl", title+head+body)
	write(shared, "plain.jsonl", `{"type":"session","id":"plain","cwd":"/work"}`)
	root := filepath.Join(home, ".omp", "agent")
	write(root, "other.jsonl", title+`{"type":"session","id":"other","cwd":"/work"}`)
	write(root, "other/task.jsonl", title+`{"type":"session","id":"task","cwd":"/work"}`)
	write(root, "other/changes.jsonl", `{"type":"edit","id":"not-a-session"}`)
	for pass := range 2 {
		rows := Index(cfg)
		byID := map[string]Session{}
		for _, s := range rows {
			byID[s.ID] = s
		}
		s := byID["main"]
		if len(rows) != 4 || s.Harness != "omp" || s.File != path || byID["plain"].Harness != "pi" || byID["other"].Harness != "omp" || !byID["task"].Subagent || byID["task"].Parent != "other" {
			t.Fatalf("pass %d: mixed stores or child identities: %+v", pass, rows)
		}
		if s.Dir != "/work" || s.Title != "Build notes" || s.Effort != "high" || s.Model != "small" || s.ModelProvider != "example" || !s.HasCost || s.Cost != 0.75 || s.InTok != 16 || s.OutTok != 10 || s.CacheReadT != 3 || s.CacheWriteT != 2 || s.CtxTok != 11 || s.TurnState != "stop" || s.Last != parseTime("2026-01-01T00:00:04Z") {
			t.Fatalf("pass %d: wrong metadata: %+v", pass, s)
		}
	}
	if got := FullText("omp", path); got != "first prompt\nfinal answer\n" {
		t.Fatalf("search exposed non-conversation content: %q", got)
	}
	if got := RecentText("omp", path, 1); len(got) != 1 || got[0].Role != "assistant" || got[0].Text != "final answer" {
		t.Fatalf("preview: %+v", got)
	}
	trace := RecentTurnsWithTrace("omp", "main", path, "", false, 20)
	var output string
	for _, turn := range trace {
		for _, item := range turn.Trace {
			if item.ID == "call" && item.Name == "read" && item.Status == "done" {
				output = item.Output
			}
		}
	}
	if output != "tool output" {
		t.Fatalf("lost tool pairing: %+v", trace)
	}
	turns, cursor, off := TurnsFromOffset("omp", path, 5, 0)
	if cursor != 9 || len(turns) != 3 || turns[1].Role != "toolResult" || turns[2].Seq != 8 || turns[2].Tokens.Out != 6 {
		t.Fatalf("read: cursor %d, %+v", cursor, turns)
	}
	partial := `{"type":"message","message":{"role":"user","content":"next`
	changed := strings.Replace(title, "Build notes", "Daily notes", 1) + head + body + partial
	write(shared, "renamed.jsonl", changed)
	if got, n, pos := TurnsFromOffset("omp", path, cursor, off); len(got) != 0 || n != cursor || pos != off {
		t.Fatalf("advanced past partial record: %+v %d %d", got, n, pos)
	}
	write(shared, "renamed.jsonl", changed+`"}}`+"\n"+`{"type":"model_change","model":"second/large"}`+"\n")
	if got, n, _ := TurnsFromOffset("omp", path, cursor, off); n != 11 || len(got) != 1 || got[0].Text != "next" {
		t.Fatalf("follow: %+v %d", got, n)
	}
	for _, s := range Index(cfg) {
		if s.ID == "main" && (s.Title != "Daily notes" || s.ModelProvider != "second" || s.Model != "large" || s.CtxTok != 0 || s.InTok != 16) {
			t.Fatalf("stale metadata after in-place title update: %+v", s)
		}
	}
	write(shared, "renamed.jsonl", title+head+body+`{"type":"custom_message","customType":"session-transfer","details":{"kind":"departed","to":"other"}}`+"\n")
	if s := ParseByFormat("omp", path); s == nil || !s.OMPMoved {
		t.Fatal("moved copy was not identified")
	}
}
