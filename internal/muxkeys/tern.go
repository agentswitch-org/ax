package muxkeys

import (
	"bytes"
	"cmp"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/shell"
)

//go:embed tern/plugin.toml
var ternManifest []byte

//go:embed tern/window.luau
var ternWindow []byte

type ternConfig struct {
	Command string            `json:"command"`
	Keys    map[string]string `json:"keys"`
}

func ternPath() (string, error) {
	dir := os.Getenv("TERN_CONFIG_DIR")
	if dir == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			return "", err
		}
		if runtime.GOOS == "darwin" {
			dir = filepath.Join(base, "Tern")
		} else {
			dir = filepath.Join(base, "tern")
		}
	}
	return filepath.Join(dir, "plugins", "agentswitch", "window.luau"), nil
}

func formatTernChord(c Chord) (string, bool) {
	switch c.Key {
	case "minus":
		c.Key = "-"
	case "comma":
		c.Key = ","
	case ">", "f21", "f22", "f23", "f24":
		return "", false
	}
	return formatPlusChord(c)
}

var ternActions = map[string]string{
	"ax pick": "plugin.agentswitch.pick", "ax new": "plugin.agentswitch.new",
	"previous-window": "previous_tab", "next-window": "next_tab", "last-window": "show_previous_tab",
	"new-window": "new_tab", "new-session": "new_session", "session tree": "switch_session", "window tree": "peek",
	"split-window -h": "split_right", "split-window": "split_down",
	`split-window -h -c "#{pane_current_path}"`: "split_right", `split-window -v -c "#{pane_current_path}"`: "split_down",
	"last-pane": "last-pane", "resize-pane -Z": "zoom", "select-pane -t :.+": "next_pane", "kill-pane": "close_pane", "kill-window": "close_tab",
	"rename-window": "rename_tab", "rename-session": "rename_session", "which-key creation menu": "new_session / new_tab",
	"switch-client -p": "switch-client -p", "switch-client -n": "switch-client -n",
}

func ternAction(source string) string {
	if validNavigator(source) {
		return source
	}
	if n, ok := selectWindowIndex(source); ok && n > 0 {
		return "goto_tab:" + strconv.Itoa(n)
	}
	if spec, ok := canonicalActions[source]; ok {
		if direction, ok := strings.CutPrefix(spec.tui, "focus_pane_"); ok {
			return "focus_pane:" + direction
		}
		if direction, ok := strings.CutPrefix(spec.tui, "resize_pane_"); ok {
			return "resize_split:" + direction
		}
	}
	return ternActions[source]
}
func ternChord(raw string) string {
	c, ok := ParseTmuxChord(raw)
	if !ok {
		return ""
	}
	key, _ := formatTernChord(c)
	return key
}
func ternBinding(prefix string, g Gesture) (string, string) {
	b := g.Binding
	action, _ := mapping("tern", prefix, b)
	if action == "" {
		return "", ""
	}
	key := ternChord(b.Key)
	if b.Table == "prefix" {
		key = ternChord(prefix) + ">" + key
	}
	if b.Action == "which-key creation menu" {
		switch g.Steps {
		case "s N":
			return key + ">s>shift+n", "new_session"
		case "w c":
			return key + ">w>c", "new_tab"
		}
		return "", ""
	}
	return key, action
}

// Keep the generated entry self-contained: Tern watches the package and can
// reload after any write. The config is data, never interpolated Luau source.
const ternHeader = "local config = tern.json.decode("

func (c ternConfig) render() ([]byte, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	return append([]byte(ternHeader+strconv.Quote(string(raw))+")\n"), ternWindow...), nil
}
func parseTern(raw []byte) (ternConfig, error) {
	var c ternConfig
	line, _, _ := bytes.Cut(raw, []byte("\n"))
	quoted := strings.TrimSuffix(strings.TrimPrefix(string(line), ternHeader), ")")
	data, err := strconv.Unquote(quoted)
	if err != nil || !bytes.HasPrefix(line, []byte(ternHeader)) || !bytes.HasSuffix(line, []byte(")")) || json.Unmarshal([]byte(data), &c) != nil || c.Keys == nil {
		return c, errors.New("unexpected AgentSwitch window plugin; move the existing package aside before applying")
	}
	return c, nil
}
func ternPackage(path string) (bool, error) {
	dir := filepath.Dir(path)
	for _, name := range []string{dir, path, filepath.Join(dir, "plugin.toml")} {
		fi, err := os.Lstat(name)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return false, fmt.Errorf("refusing linked Tern plugin path %s", name)
		}
	}
	manifest, err := os.ReadFile(filepath.Join(dir, "plugin.toml"))
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !bytes.Equal(manifest, ternManifest) {
		return false, fmt.Errorf("another plugin owns %s", dir)
	}
	return true, nil
}
func applyTern(h History, launcher bool) error {
	path, err := ternPath()
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	installed, err := ternPackage(path)
	if err != nil {
		return err
	}
	if !installed {
		if entries, e := os.ReadDir(filepath.Dir(path)); e != nil && !os.IsNotExist(e) {
			return e
		} else if len(entries) > 1 || len(entries) == 1 && entries[0].Name() != ".ax-bindings.lock" {
			return fmt.Errorf("existing Tern plugin directory %s is not managed by AgentSwitch", filepath.Dir(path))
		}
	}
	h.Prefix = cmp.Or(h.Prefix, "C-s")
	render := func(raw []byte, old ownership) ([]byte, ownership, error) {
		cfg := ternConfig{Keys: map[string]string{}}
		if len(raw) > 0 {
			if old["window"].After != digest(string(raw)) {
				return nil, nil, errors.New("Tern plugin was edited outside AgentSwitch; move it aside before applying")
			}
			// Only an exact receipt lets us replace a previous plugin revision.
			if launcher {
				previous, err := parseTern(raw)
				if err != nil {
					return nil, nil, err
				}
				cfg = previous
			}
		}
		cfg.Command = shell.QuotePosix(exe)
		addKey := func(key, action string) error {
			for other, prev := range cfg.Keys {
				if (other == key && prev != action) || strings.HasPrefix(key, other+">") || strings.HasPrefix(other, key+">") {
					return fmt.Errorf("conflicting Tern shortcuts %s and %s", key, other)
				}
			}
			cfg.Keys[key] = action
			return nil
		}
		for _, g := range h.installable("tern") {
			key, action := ternBinding(h.Prefix, g)
			if key == "" {
				return nil, nil, fmt.Errorf("invalid Tern binding %s", g.Label(h.Prefix))
			}
			if err := addKey(key, action); err != nil {
				return nil, nil, err
			}
			if g.Binding.Action == "which-key creation menu" && g.Steps == "s N" {
				base := strings.TrimSuffix(key, ">s>shift+n")
				for suffix, act := range map[string]string{
					">p>r>h": "resize_split:left", ">p>r>j": "resize_split:down",
					">p>r>k": "resize_split:up", ">p>r>l": "resize_split:right",
					">p>r>shift+h": "resize_split:left", ">p>r>shift+j": "resize_split:down",
					">p>r>shift+k": "resize_split:up", ">p>r>shift+l": "resize_split:right",
				} {
					if err := addKey(base+suffix, act); err != nil {
						return nil, nil, err
					}
				}
			}
		}
		// A transferred binding or a longer sequence owns the chord first.
		_ = addKey("ctrl+s>y", "plugin.agentswitch.yank")
		next, err := cfg.render()
		return next, ownership{"window": {After: digest(string(next))}}, err
	}
	manifest := filepath.Join(filepath.Dir(path), "plugin.toml")
	activate := func() error {
		if !installed {
			return axdir.WriteFileExclusive(manifest, ternManifest, 0600)
		}
		return nil
	}
	return updateKeymap(path, true, render, nil, activate, func() error { return checkApplied("tern", h, exe) })
}
