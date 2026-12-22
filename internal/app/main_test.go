package app

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestMain(m *testing.M) {
	if os.Getenv("AX_TEST_TERN_SSH") == "1" && os.Args[0] == "ssh" {
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}
	if os.Getenv("AX_APP_TEST_ISOLATED") == "1" {
		os.Exit(m.Run())
	}
	root, err := os.MkdirTemp("", "ax-app-tests-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := func() int {
		defer os.RemoveAll(root)
		for name, value := range map[string]string{
			"AX_APP_TEST_ISOLATED": "1",
			"HOME":                 root,
			"USERPROFILE":          root,
			"XDG_CONFIG_HOME":      filepath.Join(root, "config"),
			"XDG_STATE_HOME":       filepath.Join(root, "state"),
			"XDG_DATA_HOME":        filepath.Join(root, "data"),
			"CLAUDE_CONFIG_DIR":    "",
			"CODEX_HOME":           "",
			"PI_CODING_AGENT_DIR":  "",
			"AX_CONFIG":            "",
		} {
			if err := os.Setenv(name, value); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
		}
		cfgDir := filepath.Join(root, "config", "ax")
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte("auto_stores = false\n"), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return m.Run()
	}()
	os.Exit(code)
}

func isolate(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "cfg"))

	t.Setenv("AX_CONFIG", "")
	configDir := filepath.Join(home, "cfg", "ax")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.toml"), []byte("auto_stores = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return home
}

func writeClaudeTranscript(t *testing.T, home, id, report string) {
	t.Helper()
	dir := filepath.Join(home, ".claude", "projects", "proj")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := `{"type":"user","message":{"content":"go"},"timestamp":"2026-07-02T00:00:00Z"}` + "\n" +
		`{"type":"assistant","message":{"id":"a","model":"claude-opus-4-8","content":` +
		mustJSON(report) + `,"usage":{"output_tokens":6}},"timestamp":"2026-07-02T00:00:01Z"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, id+".jsonl"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	fn()
	w.Close()
	os.Stderr = orig

	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func mustJSON(s string) string {
	return `"` + s + `"`
}
