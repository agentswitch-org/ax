package config

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadCopiedDefaultStoreKeepsDiscovery(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CODEX_HOME", filepath.Join(root, "relocated"))
	path := filepath.Join(root, "config.toml")
	t.Setenv("AX_CONFIG", path)
	for _, tc := range []struct {
		name, glob string
		auto       bool
	}{
		{"copied default", "~/.codex/sessions/*/*/*/rollout-*.jsonl", true},
		{"expanded default", ExpandHome("~/.codex/sessions/*/*/*/rollout-*.jsonl"), true},
		{"custom location", filepath.Join(root, "custom", "*.jsonl"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := fmt.Sprintf("[[harness]]\nname = 'codex'\nglob = %q\n", tc.glob)
			if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			for _, h := range cfg.Harnesses {
				if h.Name != "codex" {
					continue
				}
				got := h.EffectiveStores()[0]
				if (got.Source == "env:CODEX_HOME") != tc.auto {
					t.Fatalf("primary store = %+v, want automatic discovery %v", got, tc.auto)
				}
				return
			}
			t.Fatal("codex harness missing")
		})
	}
}

func boolp(b bool) *bool { return &b }

func TestResolveStoresClaudeIncludesSidechains(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	cfg := Config{Harnesses: []Harness{{Name: "claude", Format: "claude", Glob: StringList{"~/.claude/projects/*/*.jsonl"}}}}
	ResolveStores(&cfg, nil)
	st := cfg.Harnesses[0].EffectiveStores()
	if len(st) != 2 {
		t.Fatalf("stores = %d, want main and subagent stores: %+v", len(st), st)
	}
	if !st[0].Primary || st[0].Label != "" {
		t.Fatalf("primary/label wrong: %+v", st[0])
	}
	if want := ExpandHome("~/.claude/projects/*/*.jsonl"); st[0].Glob != want {
		t.Fatalf("glob = %q, want %q", st[0].Glob, want)
	}
	if want := ExpandHome("~/.claude/projects/*/*/subagents/agent-*.jsonl"); st[1].Glob != want || st[1].Primary {
		t.Fatalf("subagent store = %+v, want %q", st[1], want)
	}
}

func TestResolveStoresEnvOverrideBecomesPrimary(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	cfg := Config{Harnesses: []Harness{{Name: "claude", Format: "claude", Glob: StringList{"~/.claude/projects/*/*.jsonl"}}}}
	ResolveStores(&cfg, nil)
	st := cfg.Harnesses[0].EffectiveStores()
	if len(st) < 2 {
		t.Fatalf("want env store + default, got %+v", st)
	}
	wantPrimary := filepath.Join(dir, "projects", "*", "*.jsonl")
	if st[0].Glob != wantPrimary || !st[0].Primary || st[0].Source != "env:CLAUDE_CONFIG_DIR" {
		t.Fatalf("env store is not primary: %+v", st[0])
	}
}

func TestResolveStoresUserGlobSkipsEnv(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	cfg := Config{Harnesses: []Harness{{Name: "claude", Format: "claude", Glob: StringList{"/explicit/*.jsonl"}}}}
	ResolveStores(&cfg, map[string]bool{"claude": true})
	st := cfg.Harnesses[0].EffectiveStores()
	if len(st) != 1 || st[0].Glob != "/explicit/*.jsonl" {
		t.Fatalf("explicit glob must win alone, got %+v", st)
	}
}

func TestResolveStoresAutoOff(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	cfg := Config{AutoStores: boolp(false), Harnesses: []Harness{{Name: "claude", Format: "claude", Glob: StringList{"~/.claude/projects/*/*.jsonl"}}}}
	ResolveStores(&cfg, nil)
	st := cfg.Harnesses[0].EffectiveStores()
	if len(st) != 1 || st[0].Source != "config" {
		t.Fatalf("auto off must leave only the config store, got %+v", st)
	}
}

func TestResolveStoresGlobList(t *testing.T) {
	cfg := Config{AutoStores: boolp(false), Harnesses: []Harness{{Name: "claude", Format: "claude", Glob: StringList{"/a/*.jsonl", "/b/*.jsonl"}}}}
	ResolveStores(&cfg, nil)
	st := cfg.Harnesses[0].EffectiveStores()
	if len(st) != 2 || !st[0].Primary || st[0].Glob != "/a/*.jsonl" || st[1].Glob != "/b/*.jsonl" {
		t.Fatalf("glob list not expanded in order: %+v", st)
	}
}

func TestWinToUnixWSL(t *testing.T) {
	cases := map[string]string{
		`C:\Users\example\src`: "/mnt/c/Users/example/src",
		`D:\work`:              "/mnt/d/work",
		`/home/agent/x`:        "/home/agent/x",
		`relative\path`:        `relative\path`,
	}
	for in, want := range cases {
		if got := winToUnixWSL(in, "/mnt/"); got != want {
			t.Errorf("winToUnixWSL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestWinToUnixWSLCustomRoot(t *testing.T) {
	if got := winToUnixWSL(`C:\a`, "/windows/"); got != "/windows/c/a" {
		t.Fatalf("custom root = %q", got)
	}
}

func TestParseWSLList(t *testing.T) {
	raw := []byte{}
	for _, r := range "Ubuntu\r\nDebian\r\n" {
		raw = append(raw, byte(r), 0)
	}
	got := parseWSLList(raw)
	if len(got) != 2 || got[0] != "Ubuntu" || got[1] != "Debian" {
		t.Fatalf("parseWSLList = %v", got)
	}
}

func TestWslMountRootDefault(t *testing.T) {
	if _, err := os.Stat("/etc/wsl.conf"); os.IsNotExist(err) {
		if got := wslMountRoot(); got != "/mnt/" {
			t.Fatalf("default mount root = %q, want /mnt/", got)
		}
	}
}

func TestWindowsHomesUnder(t *testing.T) {
	root := t.TempDir() + "/"
	for _, d := range []string{"c/Users/alice", "c/Users/Public", "c/Users/bob", "d/Users/carol"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	got := map[string]bool{}
	for _, h := range windowsHomesUnder(root) {
		got[filepath.Base(h)] = true
	}
	if !got["alice"] || !got["bob"] || !got["carol"] {
		t.Fatalf("missing a real home: %v", got)
	}
	if got["Public"] {
		t.Fatalf("service account Public must be skipped: %v", got)
	}
}

func TestWindowsHomesDiscoveryMemoized(t *testing.T) {
	saved := enumWindowsHomes
	t.Cleanup(func() { enumWindowsHomes = saved; resetStoreCaches() })
	resetStoreCaches()

	wantHome := wslMountRoot() + "c/Users/alice"
	calls := 0
	enumWindowsHomes = func(root string) []string {
		calls++
		return []string{root + "c/Users/alice"}
	}
	for i := 0; i < 5; i++ {
		got := windowsHomesFromWSL()
		if len(got) != 1 || got[0] != wantHome {
			t.Fatalf("call %d returned %v", i, got)
		}
	}
	if calls != 1 {
		t.Fatalf("enumerator ran %d times across 5 calls, want 1 (memoization broken)", calls)
	}

	for range 4 {
		windowsHomesFromWSL()
	}
	if calls != 1 {
		t.Fatalf("enumerator ran %d times after per-harness calls, want 1", calls)
	}

	resetStoreCaches()
	windowsHomesFromWSL()
	if calls != 2 {
		t.Fatalf("after reset enumerator ran %d total, want 2", calls)
	}
}

func TestWSLDistroListMemoized(t *testing.T) {
	saved := listWSLDistros
	t.Cleanup(func() { listWSLDistros = saved; resetStoreCaches() })
	resetStoreCaches()

	calls := 0
	listWSLDistros = func() ([]byte, error) { calls++; return []byte("Ubuntu\r\n"), nil }
	for range 4 {
		wslHomesFromWindows()
	}

	if calls > 1 {
		t.Fatalf("wsl.exe lister ran %d times across 4 calls, want at most 1", calls)
	}
}

func TestOpenCodeDatabaseEnvironment(t *testing.T) {
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	for _, value := range []string{"work.db", filepath.Join(data, "separate", "work.db")} {
		t.Setenv("OPENCODE_DB", value)
		cfg := Default()
		ResolveStores(&cfg, nil)
		for _, h := range cfg.Harnesses {
			if h.Format != "opencode" {
				continue
			}
			want := value
			if !filepath.IsAbs(want) {
				want = filepath.Join(data, "opencode", want)
			}
			if got := h.Stores[0]; got.DB != want || got.Source != "env:OPENCODE_DB" {
				t.Fatalf("store=%+v, want %s", got, want)
			}
		}
	}
}
