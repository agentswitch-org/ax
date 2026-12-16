package config

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"unicode/utf16"
)

func TestWSLMountRootINI(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"", "/mnt/"},
		{"[automount]\nroot = /windows", "/windows/"},
		{"[automount] # drives\nroot = \"/windows/\" # comment", "/windows/"},
		{"[automount]\nroot = '/win drives/' ; comment", "/win drives/"},
		{"[automount]\nroot = /", "/"},
		{"[automount]\nrootfs = /wrong\n[network]\nroot=/wrong", "/mnt/"},
		{"[automount]\nroot = relative", "/mnt/"},
	} {
		if got := parseWSLMountRoot(strings.NewReader(tc.input)); got != tc.want {
			t.Errorf("parse %q = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestWSLWindowsEnvironmentHomes(t *testing.T) {
	resetStoreCaches()
	t.Cleanup(resetStoreCaches)
	inWSL = func() bool { return true }
	wslMountRoot = func() string { return "/windows/" }
	windowsHomesFromWSL = func() []string { return []string{"/windows/c/Users/example"} }
	for _, tc := range []struct{ name, env, value, want, label string }{
		{"codex", "CODEX_HOME", `C:\Users\example\.codex`, "/windows/c/Users/example/.codex/sessions/*/*/*/rollout-*.jsonl", "win"},
		{"claude", "CLAUDE_CONFIG_DIR", "/windows/c/Users/example/.claude", "/windows/c/Users/example/.claude/projects/*/*.jsonl", "win"},
		{"pi", "PI_CODING_AGENT_DIR", `C:\Users\example\.pi\agent`, "/windows/c/Users/example/.pi/agent/sessions/*/*.jsonl", "win"},
		{"codex", "CODEX_HOME", "/home/example/.codex", "/home/example/.codex/sessions/*/*/*/rollout-*.jsonl", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(tc.env, tc.value)
			cfg := Default()
			ResolveStores(&cfg, nil)
			for _, h := range cfg.Harnesses {
				if h.Name != tc.name {
					continue
				}
				st := h.EffectiveStores()[0]
				if st.Glob != filepath.FromSlash(tc.want) || st.Label != tc.label || TranslateCwd(st, `C:\work\project`) != "/windows/c/work/project" {
					t.Fatalf("Windows-backed primary store: %+v", st)
				}
				wantRoot, err := filepath.Abs(winToUnixWSL(tc.value, "/windows/"))
				if err != nil {
					t.Fatal(err)
				}
				if name, root := h.TranscriptEnv(strings.ReplaceAll(st.Glob, "*", "fixture")); name != tc.env || root != wantRoot {
					t.Fatalf("explicit owning environment changed: %q %q", name, root)
				}
				matches := 0
				for _, candidate := range h.Stores {
					if candidate.Glob == filepath.FromSlash(tc.want) {
						matches++
					}
				}
				if matches != 1 || !st.Primary || st.Source != "env:"+tc.env {
					t.Fatalf("primary store lost precedence or duplicated: %+v", h.Stores)
				}
			}
		})
	}
}

func TestAntigravityWSLStores(t *testing.T) {
	resetStoreCaches()
	t.Cleanup(resetStoreCaches)
	inWSL = func() bool { return true }
	wslMountRoot = func() string { return "/windows/" }
	windowsHomesFromWSL = func() []string { return []string{"/windows/c/Users/example"} }
	cfg := Default()
	ResolveStores(&cfg, nil)
	for _, h := range cfg.Harnesses {
		if h.Format != "antigravity" {
			continue
		}
		if len(h.Stores) != 2 || !h.Stores[0].Primary || h.Stores[1].Label != "win" || h.Stores[1].DB != filepath.FromSlash("/windows/c/Users/example/.gemini/antigravity-cli/conversation_summaries.db") {
			t.Fatalf("stores = %+v", h.Stores)
		}
		if got := TranslateCwd(h.Stores[1], "C:/work/project with spaces"); got != "/windows/c/work/project with spaces" {
			t.Fatalf("workspace = %q", got)
		}
		return
	}
	t.Fatal("Antigravity missing")
}

func TestWSLDistroNamesPreserveUnicode(t *testing.T) {
	want := []string{"Ubuntu-开发", "仕事-\U0001f680"}
	input := "Ubuntu-开发\r\n仕事-\U0001f680\r\n"
	for _, bom := range []bool{false, true} {
		var raw []byte
		if bom {
			raw = append(raw, 0xff, 0xfe)
		}
		for _, unit := range utf16.Encode([]rune(input)) {
			raw = binary.LittleEndian.AppendUint16(raw, unit)
		}
		if got := parseWSLList(raw); !reflect.DeepEqual(got, want) {
			t.Fatalf("BOM=%v: got %q, want %q", bom, got, want)
		}
	}
	if got := parseWSLList([]byte(input)); !reflect.DeepEqual(got, want) {
		t.Fatalf("UTF-8: %q", got)
	}
}

func TestWSLHomesIncludesRootWithoutHomeDirectory(t *testing.T) {
	root := t.TempDir()
	rootHome := filepath.Join(root, "root")
	if err := os.Mkdir(rootHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := wslHomesUnder(root); !reflect.DeepEqual(got, []string{rootHome}) {
		t.Fatalf("root-only distro: %v", got)
	}
	userHome := filepath.Join(root, "home", "alice")
	if err := os.MkdirAll(userHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := wslHomesUnder(root); !reflect.DeepEqual(got, []string{userHome, rootHome}) {
		t.Fatalf("multi-user distro: %v", got)
	}
}

func resetStoreCaches() {
	inWSL = sync.OnceValue(detectWSL)
	wslMountRoot = sync.OnceValue(readWSLMountRoot)
	windowsHomesFromWSL = sync.OnceValue(func() []string { return enumWindowsHomes(wslMountRoot()) })
	wslHomesFromWindows = sync.OnceValue(enumWSLHomes)
}
