package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/notify"
)

func TestLoadRejectsInvalidStringLists(t *testing.T) {
	for _, field := range []string{"glob", "db", "quit"} {
		for _, value := range []string{"false", "42", `['valid', 42]`, `['valid', ['nested']]`} {
			t.Run(field+"/"+value, func(t *testing.T) {
				section := "[[harness]]\nname = 'fixture'"
				if field == "quit" {
					section = "[keys]"
				}
				path := filepath.Join(t.TempDir(), "config.toml")
				data := fmt.Sprintf("auto_stores=false\n%s\n%s = %s\n", section, field, value)
				if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("AX_CONFIG", path)
				if _, err := Load(); err == nil || !strings.Contains(err.Error(), "string") {
					t.Fatalf("invalid %s=%s: want string-type error, got %v", field, value, err)
				}
			})
		}
	}
}

func TestLoadArgsOnlyOverrideKeepsBuiltin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(`
[[harness]]
name = "claude"
args = "--dangerously-skip-permissions"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", path)

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	var claude *Harness
	for i := range cfg.Harnesses {
		if cfg.Harnesses[i].Name == "claude" {
			claude = &cfg.Harnesses[i]
		}
	}
	if claude == nil {
		t.Fatal("claude harness missing")
	}
	if claude.Args != "--dangerously-skip-permissions" {
		t.Fatalf("args = %q", claude.Args)
	}
	if len(claude.Glob) == 0 || claude.Resume == "" || !strings.Contains(claude.Launch, "{newid}") {
		t.Fatalf("built-in fields lost: glob=%q resume=%q launch=%q", strings.Join(claude.Glob, ","), claude.Resume, claude.Launch)
	}
}

func TestHarnessNamesResolveConfiguredExecutables(t *testing.T) {
	cfg := Config{Harnesses: []Harness{
		{Name: "custom", Resume: `cd {dir} && '/tools/custom harness' --session {id}`},
		{Name: "wrapped", LaunchArgv: []string{"sh", "-c", `exec /tools/native-cli "$@"`}},
	}}
	names := cfg.HarnessNames()
	for _, name := range []string{"custom", "wrapped", "custom harness", "native-cli"} {
		if !names[name] {
			t.Errorf("configured executable %q missing: %v", name, names)
		}
	}
	for _, name := range []string{"cd", "sh", "exec"} {
		if names[name] {
			t.Errorf("shell command %q identified as a harness", name)
		}
	}
}

func TestCodexAndPiBuiltinTemplates(t *testing.T) {
	byName := map[string]Harness{}
	for _, h := range Default().Harnesses {
		byName[h.Name] = h
	}

	codex := byName["codex"]
	for _, h := range Default().Harnesses {
		for _, cmd := range []string{h.Resume, h.Launch, strings.Join(h.ResumeArgv, " "), strings.Join(h.LaunchArgv, " ")} {
			for _, flag := range []string{"--approve", "approval_policy", "danger-full-access", "--dangerously"} {
				if strings.Contains(cmd, flag) {
					t.Fatalf("interactive default changes native policy: %s", cmd)
				}
			}
		}
		if len(h.ResumeArgv) == 0 || len(h.LaunchArgv) == 0 {
			t.Fatalf("missing native argv for %s", h.Name)
		}
	}
	if !strings.Contains(codex.Resume, "codex resume {id}") {
		t.Fatalf("codex resume must address the session by id: %q", codex.Resume)
	}

	pi := byName["pi"]
	if !strings.Contains(pi.Launch, "--session-id {newid}") || !strings.Contains(pi.Resume, "--session {transcript}") {
		t.Fatalf("pi native session addressing drifted: %+v", pi)
	}
	if len(pi.Glob) != 1 || pi.Glob[0] != "~/.pi/agent/sessions/*/*.jsonl" {
		t.Fatalf("pi glob drifted from the on-disk flat layout: %q", pi.Glob)
	}

	if !strings.Contains(pi.IDRe, "?P<id>") {
		t.Fatalf("pi IDRe lost its id capture group: %q", pi.IDRe)
	}
	if len(codex.Glob) != 1 || codex.Glob[0] != "~/.codex/sessions/*/*/*/rollout-*.jsonl" || !strings.Contains(codex.IDRe, "?P<id>") {
		t.Fatalf("codex glob/IDRe drifted: glob=%q idre=%q", codex.Glob, codex.IDRe)
	}

	claude := byName["claude"]
	if strings.Contains(claude.Launch, "danger-full-access") || strings.Contains(claude.Launch, "--approve") {
		t.Fatalf("claude launch must stay unchanged: %q", claude.Launch)
	}
	agy := byName["agy"]
	if agy.Format != "antigravity" || strings.Join(agy.ResumeArgv, " ") != "agy --conversation {id}" || strings.Join(agy.LaunchArgv, " ") != "agy" || len(agy.DB) != 1 || agy.DB[0] != "~/.gemini/antigravity-cli/conversation_summaries.db" {
		t.Fatalf("Antigravity native defaults = %+v", agy)
	}
}

func TestNotifyStringFormParse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(`notify = "bell"`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", path)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Notify.Attention != "bell" {
		t.Fatalf("Attention = %q, want bell", cfg.Notify.Attention)
	}
	if cfg.Notify.Events != nil {
		t.Fatalf("Events should be nil in string form: %v", cfg.Notify.Events)
	}
}

func TestNotifyTableFormParse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(`
[notify]
run-success = "ax send {group} done"
needs-you   = "bell"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", path)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Notify.Attention != "" {
		t.Fatalf("Attention should be empty in table form: %q", cfg.Notify.Attention)
	}
	want := map[string]string{
		notify.RunSuccess: "ax send {group} done",
		notify.NeedsYou:   "bell",
	}
	for k, v := range want {
		if cfg.Notify.Events[k] != v {
			t.Fatalf("Events[%q] = %q, want %q", k, cfg.Notify.Events[k], v)
		}
	}
}

func TestBindTableParse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(`
[[bind]]
key = "e"
run = "${EDITOR:-vi} {transcript}"

[[bind]]
key  = "b"
run  = "${EDITOR:-vi} {file}"
file = "~/notes/backlog.md"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", path)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Binds) != 2 {
		t.Fatalf("Binds = %v, want 2 entries", cfg.Binds)
	}
	if cfg.Binds[0].Key != "e" || cfg.Binds[0].Run != "${EDITOR:-vi} {transcript}" {
		t.Fatalf("Binds[0] = %+v", cfg.Binds[0])
	}
	if cfg.Binds[1].File != "~/notes/backlog.md" {
		t.Fatalf("Binds[1].File = %q", cfg.Binds[1].File)
	}
}

func TestMuxPrefixLoad(t *testing.T) {
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MuxPrefix != "" {
		t.Fatalf("default MuxPrefix should be empty, got %q", cfg.MuxPrefix)
	}

	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(`mux_prefix = "off"`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", path)
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MuxPrefix != "off" {
		t.Fatalf("MuxPrefix = %q, want off", cfg.MuxPrefix)
	}
}

func TestMuxGroupLoad(t *testing.T) {
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MuxGroup != "" {
		t.Fatalf("default MuxGroup should be empty, got %q", cfg.MuxGroup)
	}

	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(`mux_group = "project"`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", path)
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MuxGroup != "project" {
		t.Fatalf("MuxGroup = %q, want project", cfg.MuxGroup)
	}
}

func TestLoadExplicitBlankHarnessOverrideClearsBuiltin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(`
[[harness]]
name = "claude"
waiting_re = ""
skip_permissions = ""
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", path)

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	var claude *Harness
	for i := range cfg.Harnesses {
		if cfg.Harnesses[i].Name == "claude" {
			claude = &cfg.Harnesses[i]
		}
	}
	if claude == nil {
		t.Fatal("claude harness missing")
	}
	if claude.WaitingRe != "" || claude.SkipPermissions != "" {
		t.Fatalf("explicit blank harness fields must clear built-ins, got waiting=%q skip=%q", claude.WaitingRe, claude.SkipPermissions)
	}
}

func TestLoadColumnDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(`
[[column]]
key = "title"
width = 60

[[column]]
key = "tokens"
visible = false
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", path)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.ColumnDefaults) != 2 {
		t.Fatalf("ColumnDefaults = %+v, want 2 entries", cfg.ColumnDefaults)
	}
	if cfg.ColumnDefaults[0].Key != "title" || cfg.ColumnDefaults[0].Width != 60 {
		t.Fatalf("first column default = %+v, want title/60", cfg.ColumnDefaults[0])
	}
	if cfg.ColumnDefaults[0].Visible != nil {
		t.Fatalf("title visible should be unset, got %v", *cfg.ColumnDefaults[0].Visible)
	}
	if cfg.ColumnDefaults[1].Key != "tokens" || cfg.ColumnDefaults[1].Visible == nil || *cfg.ColumnDefaults[1].Visible {
		t.Fatalf("second column default = %+v, want tokens/visible=false", cfg.ColumnDefaults[1])
	}
}

func TestLoadGlobListAndAutoStores(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(`
auto_stores = false
[[harness]]
name = "claude"
glob = ["/one/*.jsonl", "/two/*.jsonl"]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", path)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AutoStoresOn() {
		t.Fatal("auto_stores=false did not take")
	}
	var claude *Harness
	for i := range cfg.Harnesses {
		if cfg.Harnesses[i].Name == "claude" {
			claude = &cfg.Harnesses[i]
		}
	}
	if claude == nil {
		t.Fatal("claude harness missing")
	}
	if len(claude.Glob) != 2 || claude.Glob[0] != "/one/*.jsonl" || claude.Glob[1] != "/two/*.jsonl" {
		t.Fatalf("glob list not decoded: %#v", claude.Glob)
	}
	st := claude.EffectiveStores()
	if len(st) != 2 || st[0].Glob != "/one/*.jsonl" || !st[0].Primary {
		t.Fatalf("stores wrong (env leaked or list dropped): %+v", st)
	}
}

func TestHarnessCommandOverrides(t *testing.T) {
	for _, tc := range []struct {
		body     string
		wantArgv bool
	}{
		{"resume='custom --resume {id}'", false},
		{"resume_argv=['custom','--resume','{id}']", true},
		{"args='--custom'", true},
	} {
		path := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(path, []byte("auto_stores=false\n[[harness]]\nname='codex'\n"+tc.body+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AX_CONFIG", path)
		cfg, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		var h Harness
		for _, candidate := range cfg.Harnesses {
			if candidate.Name == "codex" {
				h = candidate
			}
		}
		if (len(h.ResumeArgv) > 0) != tc.wantArgv {
			t.Fatalf("%s: %+v", tc.body, h)
		}

	}
}

func TestHarnessNamesIncludeNativeExecutables(t *testing.T) {
	names := Default().HarnessNames()
	if !names["antigravity"] || !names["agy"] || !names["codex"] {
		t.Fatalf("native harness names = %v", names)
	}
}
