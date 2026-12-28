package muxkeys

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRexAuthoredKeymap(t *testing.T) {
	var m rexResponse
	err := json.Unmarshal([]byte(`{"bindings":[
		{"keys":["ctrl+s","shift+5"],"action":"pane.split","args":{"direction":"right"}},
		{"keys":["ctrl+s","shift+5"],"action":"pane.close"},
		{"keys":["ctrl+s","n"],"action":"client.tab.next"},
		{"keys":["ctrl+s","2"],"action":"client.tab.goto","args":{"index":2}},
		{"keys":["ctrl+h"],"action":"pane.focus.left"},
		{"keys":["ctrl+j"],"action":"pane.focus","args":{"direction":"down"}},
		{"keys":["alt+up"],"action":"pane.resize","args":{"direction":"up"}},
		{"keys":["cmd+d"],"action":"pane.split.right"},
		{"keys":["ctrl+b","x"],"action":"pane.close"},
		{"keys":["ctrl+s","x","z"],"action":"pane.close"},
		{"keys":["left"],"mode":"resize","action":"pane.resize","args":{"direction":"left"}},
		{"keys":["ctrl+l"],"action":"client.key.forward"}
	]}`), &m)
	if err != nil {
		t.Fatal(err)
	}
	h := rexHistory(m.active(nil))
	want := map[string]string{"C-s %": "split-window -h", "C-s n": "next-window", "C-s 2": "select-window -t :=2", "C-h": "select-pane -L", "C-j": "select-pane -D", "M-Up": "resize-pane -U", "Super-d": "split-window -h"}
	for _, b := range h.bindings() {
		if b.Table == "rex" {
			continue
		}
		label := b.Label(h.Prefix)
		if want[label] != b.Action {
			t.Errorf("unexpected %s: %s", label, b.Action)
		}
		delete(want, label)
	}
	if len(want) > 0 || len(h.Limits("tmux")) != 5 || len(h.Limits("herdr-app")) != 4 {
		t.Fatalf("missing %v, limits %v / %v", want, h.Limits("tmux"), h.Limits("herdr-app"))
	}
}

func TestRexStockTmuxActions(t *testing.T) {
	h := parseTmuxConf(`set -g prefix C-s
set -g prefix2 C-a
bind \; last-pane
bind ! break-pane
bind * new-pane
bind C-b send-prefix
bind , command-prompt -I "#W" { rename-window "%%" }
bind $ command-prompt -I "#S" { rename-session "%%" }
bind T command-prompt -I "#T" { select-pane -T "%%" }
bind t new-pane top
bind b break-pane -d
bind L last-pane -t :1
bind R command-prompt -I "#W" { rename-window "fixed" }
bind F send-prefix -2`)
	raw, _, err := rexEdit(h, false, "/opt/ax")(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := parseRexBlock(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{"ctrl+s>", "ctrl+a>"} {
		for key, action := range map[string]string{
			";": "focus_history.reverse", "shift+1": "pane.move_to_new_tab", "shift+8": "pane.new_floating",
			",": "client.tab.rename", "shift+4": "session.rename", "shift+t": "pane.rename",
			"ctrl+b": "pane.send_key", "t": "", "b": "", "shift+l": "", "shift+r": "", "shift+f": "",
		} {
			if got := cfg.Keys[prefix+key].Action; got != action {
				t.Errorf("%s%s: got %q, want %q", prefix, key, got, action)
			}
		}
		if got := cfg.Keys[prefix+"ctrl+b"].Args["key"]; got != "ctrl+s" {
			t.Errorf("%sctrl+b sent %v instead of the primary prefix", prefix, got)
		}
	}
}

func TestRexStockTmuxLimits(t *testing.T) {
	h := parseTmuxConf(`set -g prefix C-s
bind n next-window
bind M-n next-window -a
bind M-p previous-window -a
bind [ copy-mode
bind PPage copy-mode -u
bind x confirm-before -p "kill-pane #P? (y/n)" kill-pane
bind & confirm-before -p "kill-window #W? (y/n)" kill-window`)
	if got := h.ApplySummary("rex"); got != "2 of 7 bindings supported · 5 partial · 0 unmapped" {
		t.Fatal(got, h.Limits("rex"))
	}
	lines := strings.Join(h.Lines("rex"), "\n")
	for _, want := range []string{"M-n  configured  partial (next Rex tab", "M-p  configured  partial (previous Rex tab", "without paging up", "closes the pane without", "closes the tab without"} {
		if !strings.Contains(lines, want) {
			t.Errorf("missing %q in %s", want, lines)
		}
	}
	if len(h.installable("rex")) != 8 || len(h.Limits("tmux")) != 0 {
		t.Fatal("lost a native shortcut or changed another destination")
	}
}

func TestRexToHerdrSkipsUnsupportedKeysWithoutDroppingCopyMode(t *testing.T) {
	source := parseTmuxConf("set -g prefix C-s\nbind [ copy-mode\nbind PPage copy-mode\nbind c new-window\n")
	raw, _, err := rexEdit(source, false, "/opt/ax")(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := parseRexBlock(string(raw))
	if err != nil || cfg.Keys["ctrl+s>pageup"].Action != "pane.copy_mode.enter" {
		t.Fatalf("Rex lost PageUp: %v, %v", cfg.Keys, err)
	}
	h := rexHistory(cfg)
	if limits := h.Limits("herdr"); len(limits) != 1 || !strings.Contains(limits[0], "C-s PageUp  unmapped (copy-mode)") {
		t.Fatalf("incorrect transfer report: %v", limits)
	}
	rendered, err := renderHerdr(nil, h, false, "/opt/ax")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(rendered, []byte("pageup")) || !bytes.Contains(rendered, []byte("prefix+[")) || !bytes.Contains(rendered, []byte("prefix+c")) {
		t.Fatalf("invalid or missing Herdr shortcuts: %s", rendered)
	}
	for _, key := range []string{"PPage", "NPage", "C-Home", "End", "IC", "DC"} {
		g := Gesture{Binding: Binding{Table: "prefix", Key: key, Action: "new-window"}}
		if got := (Trial{target: "herdr", prefix: "C-s"}).Result(g); got != "unsupported" {
			t.Errorf("Herdr %s: %s", key, got)
		}
		for _, target := range []string{"rex", "tern", "herdr-app", "zellij", "tmux"} {
			if _, ok := mapping(target, "C-s", g.Binding); !ok {
				t.Errorf("Herdr restriction leaked into %s for %s", target, key)
			}
		}
	}
}

func TestRexToDesktopPreservesNativeCreationPair(t *testing.T) {
	cfg := rexConfig{Keys: map[string]rexShortcut{
		"ctrl+s>space>s>shift+n": {Action: "session.new"},
		"ctrl+s>space>w>c":       {Action: "client.tab.new"},
	}}
	h := rexHistory(cfg)
	want := map[string]string{"ctrl-s space s shift-n": "space.new", "ctrl-s space w c": "tab.new"}
	for _, g := range h.installable("herdr-app") {
		if g.launcher {
			continue
		}
		entry, ok := desktopBinding(h.Prefix, g, "/opt/ax")
		if !ok || want[entry.key] != entry.value {
			t.Fatalf("unexpected Desktop shortcut: %+v", entry)
		}
		delete(want, entry.key)
	}
	if len(want) != 0 {
		t.Fatalf("lost creation shortcuts: %v", want)
	}
	delete(cfg.Keys, "ctrl+s>space>w>c")
	if got := rexHistory(cfg).installable("herdr-app"); len(got) != 1 || !got[0].launcher {
		t.Fatalf("inferred a missing command: %v", got)
	}
}

func TestRexSequencePrecedence(t *testing.T) {
	var m rexResponse
	if err := json.Unmarshal([]byte(`{"bindings":[
		{"keys":["ctrl+s"],"action":"pane.zoom"},
		{"keys":["ctrl+s","a"],"action":"pane.close"},
		{"keys":["ctrl+b","x"],"action":"client.tab.new"},
		{"keys":["ctrl+b"],"action":"pane.close"}
	]}`), &m); err != nil {
		t.Fatal(err)
	}
	keys := m.active(nil).Keys
	if len(keys) != 2 || keys["ctrl+s"].Action != "pane.zoom" || keys["ctrl+b>x"].Action != "client.tab.new" {
		t.Fatalf("imported a shadowed shortcut: %+v", keys)
	}
}

func TestRexShiftedKeysAndCommand(t *testing.T) {
	for _, key := range []string{"C-s", "M-Left", "C-Right", "Space", "BSpace", "Escape", "F12", "Super-C", "Super-d", "A", "\\", ",", "-", "+", "%", "\"", ">", "|", ":", "[", "?"} {
		c, ok := parseBindingChord(key)
		native, valid := formatRexChord(c)
		got, parsed := parseRexChord(native)
		if !ok || !valid || !parsed || got != c {
			t.Errorf("%s: %+v -> %q -> %+v", key, c, native, got)
		}
	}
}

func TestRexManagedRoundTripAndOwnership(t *testing.T) {
	const exe = `/opt/ax's "test"/ax`
	raw := []byte("-- user config\nrex.bind('alt+x','pane.zoom')\n")
	h := parseTmuxConf(`set -g prefix C-s
bind -r M-Left resize-pane -L 5
bind -r C-Right resize-pane -R 1
bind -n C-j select-pane -D
bind '"' split-window -v
bind % split-window -h
bind z resize-pane -Z
bind x kill-pane
bind A display-popup -E "exec ax new"
bind 3 select-window -t :3
bind d detach-client`)
	next, owned, err := rexEdit(h, false, exe)(raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(next, raw) {
		t.Fatal("overwrote user config")
	}
	block, _, err := rexBlock(next)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := parseRexBlock(block)
	if err != nil || cfg.Command != exe {
		t.Fatalf("command: %q, %v", cfg.Command, err)
	}
	for key, action := range map[string]string{"ctrl+s>a": "ax_pick", "ctrl+s>shift+a": "ax_new", "ctrl+s>shift+5": "pane.split", "ctrl+s>shift+'": "pane.split", "ctrl+s>alt+left": "pane.resize", "ctrl+s>ctrl+right": "pane.resize", "ctrl+j": "pane.focus"} {
		if cfg.Keys[key].Action != action {
			t.Errorf("%s: got %+v, want %s", key, cfg.Keys[key], action)
		}
	}
	got := rexHistory(cfg)
	for _, b := range h.bindings() {
		if b.Action == "detach-client" {
			continue
		}
		found := false
		for _, other := range got.bindings() {
			if other.Table == b.Table && other.Key == b.Key && other.Action == b.Action && other.Repeat == b.Repeat {
				found = true
			}
		}
		if !found {
			t.Errorf("roundtrip lost %+v", b)
		}
	}
	refreshed, _, err := rexEdit(History{Prefix: "C-s"}, true, exe)(next, owned)
	if err != nil || !bytes.Equal(refreshed, next) {
		t.Fatalf("launcher changed transferred bindings: %v", err)
	}
	edited := bytes.Replace(next, []byte("local config"), []byte("local changed"), 1)
	if _, _, err := rexEdit(h, false, exe)(edited, owned); err == nil {
		t.Fatal("overwrote unmanaged edit")
	}
	if _, _, err := rexEdit(h, false, exe)(append(next, next...), owned); err == nil {
		t.Fatal("accepted duplicate blocks")
	}
	h.ConfiguredBindings = append(h.ConfiguredBindings, Binding{Table: "root", Key: "C-s", Action: "kill-pane"})
	if _, _, err := rexEdit(h, false, exe)(raw, nil); err == nil {
		t.Fatal("shadowed picker with kill-pane")
	}
}

func TestRexTrialCommandAliases(t *testing.T) {
	dir := t.TempDir()
	exe, alias, other := filepath.Join(dir, "ax"), filepath.Join(dir, "link"), filepath.Join(dir, "copy")
	for _, path := range []string{exe, other} {
		if err := os.WriteFile(path, []byte("same contents"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(exe, alias); err != nil {
		t.Fatal(err)
	}
	g := Gesture{Binding: Binding{Table: "prefix", Key: "a", Action: "ax pick"}}
	fingerprint := func(stored, invoked string) string {
		c := targetConfig{rex: rexConfig{Command: stored, Keys: map[string]rexShortcut{"ctrl+s>a": rexAction("ax pick")}}}
		id, err := c.fingerprint("rex", "C-s", g, c.rex.trialCommand(invoked))
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	direct := fingerprint(exe, exe)
	if direct == "" || fingerprint(exe, alias) != direct {
		t.Fatal("invoking via a symlink invalidated the installed trial")
	}
	if installed := fingerprint(alias, exe); installed == "" || installed == direct || installed != fingerprint(alias, alias) {
		t.Fatal("trial did not retain the exact stored launcher command")
	}
	if fingerprint(exe, other) != "" || fingerprint(dir, dir) != "" {
		t.Fatal("accepted a different executable or directory")
	}
	if err := os.Remove(exe); err != nil {
		t.Fatal(err)
	}
	if fingerprint(alias, alias) != "" || fingerprint(exe, exe) != "" || fingerprint(alias, other) != "" || fingerprint(other, exe) != "" {
		t.Fatal("accepted a missing executable or dangling alias")
	}
}

func TestRexRollbackRestoresOriginal(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	path := filepath.Join(dir, "init.lua")
	raw := []byte(`rex.bind("cmd+z", "pane.zoom")`)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	refused := errors.New("not active")
	var reloaded []byte
	err := updateKeymap(path, true, rexEdit(History{Prefix: "C-s"}, true, "/opt/ax"), nil, func() error {
		var err error
		reloaded, err = os.ReadFile(path)
		return err
	}, func() error { return refused })
	if !errors.Is(err, refused) || !bytes.Equal(reloaded, raw) {
		t.Fatalf("failed rollback: %q, %v", reloaded, err)
	}
}

func TestTernSourceSettingsAndPlugin(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TERN_CONFIG_DIR", dir)
	t.Setenv("XDG_STATE_HOME", dir)
	h := History{Prefix: "C-s", ConfiguredBindings: []Binding{
		{Table: "root", Key: "C-j", Action: "navigator C-j D"},
		{Table: "prefix", Key: "c", Action: "new-window"},
		{Table: "prefix", Key: "M-Left", Action: "resize-pane -L"},
	}}
	if err := Apply("tern", h); err != nil {
		t.Fatal(err)
	}
	settings := `{"keybinds":{"ctrl+s>c":"next_tab","ctrl+j":["editor.join_lines","plugin.agentswitch.nav_j"],"ctrl+h":"focus_pane:left","ctrl+s>3":"goto_tab:3","ctrl+s>k":"custom.action"}}`
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadSource("tern")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Join(got.Lines(""), "\n")
	for _, s := range []string{"C-s c  configured  next-window", "C-j  configured  navigator C-j D", "C-h  configured  select-pane -L", "C-s M-Left  configured  resize-pane -L", "C-s 3  configured  select-window -t :=3", "C-s a  configured  ax pick", "unsupported tern shortcut"} {
		if !strings.Contains(lines, s) {
			t.Errorf("missing %q in %s", s, lines)
		}
	}
}
