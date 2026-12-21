package muxkeys

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTernImportAndReapply(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TERN_CONFIG_DIR", dir)
	t.Setenv("XDG_STATE_HOME", dir)
	h := History{Prefix: "C-s", ConfiguredBindings: []Binding{
		{Table: "prefix", Key: "A", Action: "ax new"}, {Table: "prefix", Key: "-", Action: `split-window -v -c "#{pane_current_path}"`},
		{Table: "prefix", Key: "Space", Action: "which-key creation menu"}, {Table: "root", Key: "C-Left", Action: "navigator C-Left L"},
		{Table: "prefix", Key: "1", Action: "select-window -t :=1"}, {Table: "copy-mode-vi", Key: "x", Action: "kill-pane"},
	}}
	if err := Apply("tern", h); err != nil {
		t.Fatal(err)
	}
	if err := Launcher("tern"); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadTarget("tern")
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"ctrl+s>a": "plugin.agentswitch.pick", "ctrl+s>shift+a": "plugin.agentswitch.new", "ctrl+s>-": "split_down", "ctrl+s>space>s>shift+n": "new_session", "ctrl+s>space>w>c": "new_tab", "ctrl+left": "navigator C-Left L", "ctrl+s>1": "goto_tab:1"} {
		if got := cfg.tern.Keys[key]; got != want {
			t.Errorf("%s -> %q, want %q", key, got, want)
		}
	}
	trial, err := TrialFor("tern", h)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range trial.Gestures {
		if g.Binding.Table == "copy-mode-vi" {
			if trial.Result(g) != "unsupported" {
				t.Error("copy-mode key promoted")
			}
			continue
		}
		if g.Binding.Table == "prefix" && trial.Result(g) != "untested" {
			t.Errorf("%+v: %s", g, trial.Result(g))
		}
	}
	h.ConfiguredBindings = h.ConfiguredBindings[:1]
	if err = Apply("tern", h); err != nil {
		t.Fatal(err)
	}
	cfg, err = loadTarget("tern")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.tern.Keys["ctrl+s>-"] != "" {
		t.Error("removed shortcut retained")
	}
	if err = os.WriteFile(cfg.path, []byte("-- local changes"), 0600); err != nil {
		t.Fatal(err)
	}
	if Apply("tern", h) == nil {
		t.Fatal("overwrote edited window plugin")
	}
	if _, err := os.Stat(filepath.Join(dir, "settings.json")); !os.IsNotExist(err) {
		t.Fatal("AX modified Tern settings")
	}
}
func TestTernRejectsLauncherConflict(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TERN_CONFIG_DIR", dir)
	t.Setenv("XDG_STATE_HOME", dir)
	h := History{Prefix: "C-s", ConfiguredBindings: []Binding{{Table: "root", Key: "C-s", Action: "kill-pane"}}}
	if err := Apply("tern", h); err == nil {
		t.Fatal("installed destructive action over prefix")
	}
	if _, err := os.Stat(filepath.Join(dir, "plugins", "agentswitch", "plugin.toml")); !os.IsNotExist(err) {
		t.Fatal("activated a conflicted plugin")
	}
}
