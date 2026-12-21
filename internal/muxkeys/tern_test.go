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
	for key, want := range map[string]string{
		"ctrl+s>a": "plugin.agentswitch.pick", "ctrl+s>shift+a": "plugin.agentswitch.new",
		"ctrl+s>y": "plugin.agentswitch.yank",
		"ctrl+s>-": "split_down", "ctrl+s>space>s>shift+n": "new_session", "ctrl+s>space>w>c": "new_tab",
		"ctrl+s>space>p>r>h": "resize_split:left", "ctrl+s>space>p>r>j": "resize_split:down",
		"ctrl+s>space>p>r>k": "resize_split:up", "ctrl+s>space>p>r>l": "resize_split:right",
		"ctrl+s>space>p>r>shift+h": "resize_split:left", "ctrl+s>space>p>r>shift+l": "resize_split:right",
		"ctrl+left": "navigator C-Left L", "ctrl+s>1": "goto_tab:1",
	} {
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

func TestTernYankDoesNotReplaceTransferredKey(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TERN_CONFIG_DIR", dir)
	t.Setenv("XDG_STATE_HOME", dir)
	h := History{Prefix: "C-s", ConfiguredBindings: []Binding{{Table: "prefix", Key: "y", Action: "new-window"}}}
	if err := Apply("tern", h); err != nil {
		t.Fatal(err)
	}
	if err := Launcher("tern"); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadTarget("tern")
	if err != nil || cfg.tern.Keys["ctrl+s>y"] != "new_tab" {
		t.Fatalf("overrode transferred binding: %v %v", cfg.tern.Keys, err)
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

func TestTmuxFloatingPaneResizeImportToTern(t *testing.T) {
	cases := []struct {
		cmd  string
		want string
	}{
		{`if-shell -F "#{?floating_pane_flag}" { resize-pane -D -5 } { resize-pane -U 5 }`, "resize-pane -U"},
		{`if-shell -F "#{?floating_pane_flag}" { resize-pane -R -5 } { resize-pane -L 5 }`, "resize-pane -L"},
		{`if-shell -F "#{?floating_pane_flag}" { resize-pane -D -1 } { resize-pane -U -- }`, "resize-pane -U"},
		{`if-shell -F "#{?floating_pane_flag}" { resize-pane -R -1 } { resize-pane -L -- }`, "resize-pane -L"},
		{`if-shell -F "#{?pane_in_mode}" { send-keys -X cancel } { resize-pane -U 5 }`, "unsupported if-shell"},
	}
	for _, tc := range cases {
		if got := classify(tc.cmd); got != tc.want {
			t.Errorf("classify(%q) = %q, want %q", tc.cmd, got, tc.want)
		}
	}

	dir := t.TempDir()
	t.Setenv("TERN_CONFIG_DIR", dir)
	t.Setenv("XDG_STATE_HOME", dir)
	h := History{Prefix: "C-s", ConfiguredBindings: []Binding{
		{Table: "prefix", Key: "M-Up", Repeat: true, Action: classify(`if-shell -F "#{?floating_pane_flag}" { resize-pane -D -5 } { resize-pane -U 5 }`)},
		{Table: "prefix", Key: "M-Down", Repeat: true, Action: classify(`resize-pane -D 5`)},
		{Table: "prefix", Key: "M-Left", Repeat: true, Action: classify(`if-shell -F "#{?floating_pane_flag}" { resize-pane -R -5 } { resize-pane -L 5 }`)},
		{Table: "prefix", Key: "M-Right", Repeat: true, Action: classify(`resize-pane -R 5`)},
		{Table: "prefix", Key: "C-Up", Repeat: true, Action: classify(`if-shell -F "#{?floating_pane_flag}" { resize-pane -D -1 } { resize-pane -U -- }`)},
		{Table: "prefix", Key: "C-Down", Repeat: true, Action: classify(`resize-pane -D --`)},
		{Table: "prefix", Key: "C-Left", Repeat: true, Action: classify(`if-shell -F "#{?floating_pane_flag}" { resize-pane -R -1 } { resize-pane -L -- }`)},
		{Table: "prefix", Key: "C-Right", Repeat: true, Action: classify(`resize-pane -R --`)},
	}}
	if err := Apply("tern", h); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadTarget("tern")
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"ctrl+s>alt+up":     "resize_split:up",
		"ctrl+s>alt+down":   "resize_split:down",
		"ctrl+s>alt+left":   "resize_split:left",
		"ctrl+s>alt+right":  "resize_split:right",
		"ctrl+s>ctrl+up":    "resize_split:up",
		"ctrl+s>ctrl+down":  "resize_split:down",
		"ctrl+s>ctrl+left":  "resize_split:left",
		"ctrl+s>ctrl+right": "resize_split:right",
	} {
		if got := cfg.tern.Keys[key]; got != want {
			t.Errorf("%s -> %q, want %q", key, got, want)
		}
	}
}
