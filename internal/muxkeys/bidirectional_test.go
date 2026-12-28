package muxkeys

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestChordCanonicalizationAndRoundTrip(t *testing.T) {
	// Double shift bug: S-A must never emit shift+shift+a.
	if got, ok := chord("S-A"); !ok || got != "shift+a" {
		t.Fatalf("chord(S-A) = %q, %v; want shift+a", got, ok)
	}
	if got, ok := chord("C-S-A"); !ok || got != "ctrl+shift+a" {
		t.Fatalf("chord(C-S-A) = %q, %v; want ctrl+shift+a", got, ok)
	}
	// Canonical modifier order: M-C-h == C-M-h.
	a, okA := chord("M-C-h")
	b, okB := chord("C-M-h")
	if !okA || !okB || a != "ctrl+alt+h" || a != b {
		t.Fatalf("modifier normalization failed: M-C-h=%q C-M-h=%q", a, b)
	}
	// Extended tmux key names.
	for in, want := range map[string]string{
		"PPage":   "pageup",
		"NPage":   "pagedown",
		"PgUp":    "pageup",
		"PgDn":    "pagedown",
		"DC":      "delete",
		"IC":      "insert",
		"BTab":    "shift+tab",
		"KP0":     "0",
		"KPEnter": "enter",
		"F12":     "f12",
		"BSpace":  "backspace",
	} {
		c, parsed := ParseTmuxChord(in)
		if got, ok := formatPlusChord(c); !parsed || !ok || got != want {
			t.Errorf("normalized chord %q = %q, %v; want %q", in, got, ok, want)
		}
	}
	// Cross-mux chord round-trip: tmux -> zellij -> desktop -> herdr -> tmux.
	for _, tk := range []string{"C-s", "M-h", "C-Left", "BTab", "F5", "-", "\\", "S-C-a"} {
		c1, ok := ParseTmuxChord(tk)
		if !ok {
			t.Fatalf("ParseTmuxChord(%q) failed", tk)
		}
		z, ok := FormatZellijChord(c1)
		if !ok {
			t.Fatalf("FormatZellijChord(%+v) failed", c1)
		}
		c2, ok := ParseZellijChord(z)
		if !ok || c2 != c1 {
			t.Fatalf("Zellij round-trip %q -> %q -> %+v (want %+v)", tk, z, c2, c1)
		}
		d, ok := FormatDesktopChord(c1)
		if !ok {
			t.Fatalf("FormatDesktopChord(%+v) failed", c1)
		}
		ds, ok := ParseDesktopChord(d)
		if !ok || len(ds) != 1 || ds[0] != c1 {
			t.Fatalf("Desktop round-trip %q -> %q -> %+v (want %+v)", tk, d, ds, c1)
		}
		h, ok := FormatHerdrChord(c1)
		if !ok {
			t.Fatalf("FormatHerdrChord(%+v) failed", c1)
		}
		_, c3, ok := ParseHerdrChord(h)
		if !ok || c3 != c1 {
			t.Fatalf("Herdr round-trip %q -> %q -> %+v (want %+v)", tk, h, c3, c1)
		}
	}
}

func TestClassifyExtendedTmuxCommands(t *testing.T) {
	cases := map[string]string{
		`split-window -v`: "split-window",
		`split-window -c '#{pane_current_path}' -h`:             `split-window -h -c "#{pane_current_path}"`,
		`split-window -c "#{pane_current_path}" -v`:             `split-window -v -c "#{pane_current_path}"`,
		`new-window -c "#{pane_current_path}"`:                  "new-window",
		`confirm-before -p "kill-pane #P? (y/n)" kill-pane`:     "kill-pane",
		`confirm-before -p "kill-window #W? (y/n)" kill-window`: "kill-window",
		`command-prompt -I "#W" "rename-window -- '%%'"`:        "rename-window",
		`command-prompt -I "#S" "rename-session -- '%%'"`:       "rename-session",
		`last-window`:         "last-window",
		`copy-mode`:           "copy-mode",
		`resize-pane -L 5`:    "resize-pane -L",
		`select-window -t :3`: "select-window -t :=3",
		`if-shell -F "#{@is_vim}" "send-keys C-h" "select-pane -L"`:  "navigator C-h L",
		`display-popup -E -w 80% -h 80% "/opt/homebrew/bin/ax pick"`: "ax pick",
	}
	for cmd, want := range cases {
		if got := classify(cmd); got != want {
			t.Errorf("classify(%q) = %q, want %q", cmd, got, want)
		}
	}
	// Repeatable prefix select-pane must now be supported across all 4 targets.
	rep := Binding{Table: "prefix", Key: "Left", Repeat: true, Action: "select-pane -L"}
	for _, target := range allSupportedMuxes {
		if act, ok := mapping(target, "C-s", rep); !ok || act == "" {
			t.Errorf("repeatable select-pane -L should map on %s, got %q, %v", target, act, ok)
		}
	}
}

func TestBidirectionalMultiMuxMatrix(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_CONF", filepath.Join(dir, "tmux.conf"))
	t.Setenv("HERDR_CONFIG_PATH", filepath.Join(dir, "herdr.toml"))
	t.Setenv("HERDR_APP_HOME", filepath.Join(dir, "desktop"))
	t.Setenv("ZELLIJ_CONFIG_FILE", filepath.Join(dir, "zellij.kdl"))

	// Seed a rich tmux.conf covering prefix, navigation, splits, tabs, resize, close, rename.
	tmuxSeed := `
set -g prefix C-a
bind -r h select-pane -L
bind -r j select-pane -D
bind -r k select-pane -U
bind -r l select-pane -R
bind c new-window -c "#{pane_current_path}"
bind p previous-window
bind n next-window
bind | split-window -h
bind - split-window -v
bind z resize-pane -Z
bind x confirm-before -p "kill?" kill-pane
bind & confirm-before -p "killw?" kill-window
bind 1 select-window -t :1
bind 2 select-window -t :2
`
	if err := os.WriteFile(filepath.Join(dir, "tmux.conf"), []byte(tmuxSeed), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. tmux -> herdr-app (missing keys.json created automatically)
	hTmux, err := LoadSource("tmux")
	if err != nil {
		t.Fatalf("LoadSource(tmux): %v", err)
	}
	if hTmux.Prefix != "C-a" || len(hTmux.bindings()) < 10 {
		t.Fatalf("unexpected tmux source: prefix=%q count=%d", hTmux.Prefix, len(hTmux.bindings()))
	}
	if err := Apply("herdr-app", hTmux); err != nil {
		t.Fatalf("tmux -> herdr-app: %v", err)
	}

	// 2. herdr-app -> zellij
	hDesktop, err := LoadSource("herdr-app")
	if err != nil {
		t.Fatalf("LoadSource(herdr-app): %v", err)
	}
	if hDesktop.Prefix != "C-a" || len(hDesktop.bindings()) < 10 {
		t.Fatalf("unexpected herdr-app source: prefix=%q count=%d", hDesktop.Prefix, len(hDesktop.bindings()))
	}
	if err := Apply("zellij", hDesktop); err != nil {
		t.Fatalf("herdr-app -> zellij: %v", err)
	}

	// 3. zellij -> herdr (using render + ReadHerdr without requiring live herdr server)
	hZellij, err := LoadSource("zellij")
	if err != nil {
		t.Fatalf("LoadSource(zellij): %v", err)
	}
	if hZellij.Prefix != "C-a" || len(hZellij.bindings()) < 10 {
		t.Fatalf("unexpected zellij source: prefix=%q count=%d", hZellij.Prefix, len(hZellij.bindings()))
	}
	herdrRaw, _, err := herdrKeymap(nil, hZellij, false, "/usr/local/bin/ax", nil)
	if err != nil {
		t.Fatalf("zellij -> herdr render: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "herdr.toml"), herdrRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	// 4. herdr -> tmux (round-tripped all the way back to tmux!)
	hHerdr, err := LoadSource("herdr")
	if err != nil {
		t.Fatalf("LoadSource(herdr): %v", err)
	}
	if hHerdr.Prefix != "C-a" || len(hHerdr.bindings()) < 10 {
		t.Fatalf("unexpected herdr source: prefix=%q count=%d", hHerdr.Prefix, len(hHerdr.bindings()))
	}
	t.Setenv("TMUX_CONF", filepath.Join(dir, "tmux-out.conf"))
	if err := Apply("tmux", hHerdr); err != nil {
		t.Fatalf("herdr -> tmux: %v", err)
	}
	outConf, err := os.ReadFile(filepath.Join(dir, "tmux-out.conf"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`set-option -g prefix "C-a"`, `select-pane -L`, `new-window`, `previous-window`, `next-window`, `resize-pane -Z`, `kill-pane`, `kill-window`} {
		if !strings.Contains(string(outConf), want) {
			t.Errorf("tmux output missing %q:\n%s", want, outConf)
		}
	}
}

func TestTmuxPopupRoundTripWithTildeAndBackslashExecutable(t *testing.T) {
	h := History{Prefix: "C-a"}
	for _, exe := range []string{
		`C:\Users\RUNNER~1\AppData\Local\Temp\ax.exe`,
		`/home/user~1/bin/ax`,
	} {
		block, err := renderTmuxBlock(h, true, exe)
		if err != nil {
			t.Fatalf("renderTmuxBlock(%q): %v", exe, err)
		}
		parsed := parseTmuxConf(block)
		found := false
		for _, b := range parsed.ConfiguredBindings {
			if b.Table == "prefix" && b.Key == "a" && b.Action == "ax pick" {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("exe=%q: parsed bindings missing ax pick: %+v\nblock:\n%s", exe, parsed.ConfiguredBindings, block)
		}
	}
	// Verify tmuxWord-escaped \~ and \\ survive splitTmuxWords verbatim (e.g.
	// Windows 8.3 paths like C:\Users\RUNNER~1\...\muxkeys.test.exe).
	const winTestExe = `C:\Users\RUNNER~1\AppData\Local\Temp\muxkeys.test.exe`
	block, err := renderTmuxBlock(h, true, winTestExe)
	if err != nil {
		t.Fatalf("renderTmuxBlock(%q): %v", winTestExe, err)
	}
	var bindLine string
	for _, line := range strings.Split(block, "\n") {
		if strings.HasPrefix(line, "bind-key ") {
			bindLine = line
			break
		}
	}
	k, ok := parseBindKeyLine(bindLine)
	if !ok {
		t.Fatalf("parseBindKeyLine failed on %q", bindLine)
	}
	words, err := splitTmuxWords(k.original, false)
	if err != nil || len(words) == 0 || !strings.Contains(words[len(words)-1], "'"+winTestExe+"'") {
		t.Fatalf("splitTmuxWords mangled Windows short path: err=%v words=%q", err, words)
	}
}

func TestBinaryUpgradePreservesAXOwnershipAndVerification(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("HERDR_CONFIG_PATH", filepath.Join(dir, "herdr.toml"))
	t.Setenv("HERDR_APP_HOME", dir)

	h := History{Prefix: "C-s", Observed: []Observation{{Binding: Binding{Table: "prefix", Key: "c", Action: "new-window"}, Count: 1}}}
	// Apply with old binary path, then re-apply with new binary path.
	rawHerdr, _, err := herdrKeymap(nil, h, false, "/old/version/ax", nil)
	if err != nil {
		t.Fatal(err)
	}
	upgradedHerdr, _, err := herdrKeymap(rawHerdr, h, false, "/new/version/ax", nil)
	if err != nil {
		t.Fatalf("Herdr upgrade failed: %v", err)
	}
	if !strings.Contains(string(upgradedHerdr), "/new/version/ax") {
		t.Fatalf("Herdr launcher not updated to new binary: %s", upgradedHerdr)
	}
	// Customized navigate_workspace_up/down must pass checkApplied.
	customNav := strings.Replace(string(upgradedHerdr), "[keys]\n", "[keys]\nnavigate_workspace_up = 'up'\nnavigate_workspace_down = 'down'\n", 1)
	if err := os.WriteFile(filepath.Join(dir, "herdr.toml"), []byte(customNav), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkApplied("herdr", h, "/different/path/ax"); err != nil {
		t.Fatalf("checkApplied failed after binary move or custom nav: %v", err)
	}

	// Desktop upgrade from old binary path must succeed cleanly.
	oldEntry := desktopLauncher("ctrl-s a", "/old/version/ax", "pick")
	rawDesk, _, err := desktopKeymap([]byte(`{}`), []desktopEntry{oldEntry}, "/old/version/ax", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	newEntry := desktopLauncher("ctrl-s a", "/new/version/ax", "pick")
	upgradedDesk, _, err := desktopKeymap(rawDesk, []desktopEntry{newEntry}, "/new/version/ax", nil, true)
	if err != nil {
		t.Fatalf("Desktop upgrade failed: %v", err)
	}
	if !strings.Contains(string(upgradedDesk), "/new/version/ax") {
		t.Fatalf("Desktop launcher not updated: %s", upgradedDesk)
	}
}

func TestUpdateKeymapPreservesDanglingSymlink(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	target := filepath.Join(dir, "dotfiles", "keys.json")
	link := filepath.Join(dir, "keys.json")
	if err := os.Symlink(target, link); err != nil {
		t.Skip(err)
	}
	err := updateKeymap(link, true, func(raw []byte, old ownership) ([]byte, ownership, error) {
		return []byte(`{"terminal":{}}` + "\n"), old, nil
	}, nil, nil, nil)
	if err != nil {
		t.Fatalf("updateKeymap through dangling symlink failed: %v", err)
	}
	info, err := os.Lstat(link)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink was overwritten with a regular file: %v, mode=%v", err, info.Mode())
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("target file was not created through symlink: %v", err)
	}
}
