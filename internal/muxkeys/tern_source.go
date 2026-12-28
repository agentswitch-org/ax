package muxkeys

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

func ternSettings(plugin string) string {
	return filepath.Join(filepath.Dir(plugin), "..", "..", "settings.json")
}

func ternAvailable() bool {
	path, err := ternPath()
	if err != nil {
		return false
	}
	if _, err := os.Stat(path); err == nil {
		return true
	}
	_, err = os.Stat(ternSettings(path))
	return err == nil
}

func ternCanonical(action string) string {
	if validNavigator(action) {
		return action
	}
	if index, ok := strings.CutPrefix(action, "goto_tab:"); ok {
		if _, valid := selectWindowIndex("select-window -t :=" + index); valid {
			return "select-window -t :=" + index
		}
	}
	for _, prefix := range []string{"focus_pane:", "resize_split:"} {
		if dir, ok := strings.CutPrefix(action, prefix); ok {
			field := "focus_pane_"
			if prefix == "resize_split:" {
				field = "resize_pane_"
			}
			return herdrToCanonical[field+dir]
		}
	}
	for canonical, native := range ternActions {
		if action == native && !strings.Contains(canonical, " -c ") && canonical != "which-key creation menu" {
			return canonical
		}
	}
	return ""
}

func readTern() (History, error) {
	path, err := ternPath()
	if err != nil {
		return History{}, err
	}
	// Import older AX plugin revisions too: the header is data. Only target
	// verification requires the exact current window implementation.
	var cfg ternConfig
	if installed, err := ternPackage(path); err != nil {
		return History{}, err
	} else if installed {
		raw, err := os.ReadFile(path)
		if err != nil {
			return History{}, err
		}
		cfg, err = parseTern(raw)
		if err != nil {
			return History{}, err
		}
	}
	keys := make(map[string]sequenceBinding)
	for key, action := range cfg.Keys {
		keys[key] = sequenceBinding{action: ternCanonical(action)}
	}
	data, err := os.ReadFile(ternSettings(path))
	if err != nil && !os.IsNotExist(err) {
		return History{}, err
	}
	if err == nil {
		var settings struct{ Keybinds map[string]any }
		if err := json.Unmarshal(data, &settings); err != nil {
			return History{}, err
		}
		// Explicit settings override plugin defaults. Respect editor fallback
		// chains; a chain of arbitrary commands is not a portable action.
		for key, value := range settings.Keybinds {
			key = strings.ToLower(key)
			action, _ := value.(string)
			if chain, ok := value.([]any); ok {
				if len(chain) == 1 {
					action, _ = chain[0].(string)
				} else if len(chain) == 2 {
					first, _ := chain[0].(string)
					if strings.HasPrefix(first, "editor.") {
						action, _ = chain[1].(string)
					}
				}
			}
			if (key == "ctrl+j" || key == "ctrl+k") && action == "plugin.agentswitch.nav_"+key[5:] && (validNavigator(cfg.Keys[key]) || strings.HasPrefix(cfg.Keys[key], "focus_pane:")) {
				continue
			}
			keys[key] = sequenceBinding{action: ternCanonical(action)}
		}
	}
	if len(keys) == 0 {
		return History{}, errors.New("no Tern settings keybinds or AgentSwitch plugin bindings found")
	}
	return sequenceHistory("tern", keys, func(s string) (Chord, bool) {
		prefixed, c, ok := ParseHerdrChord(strings.ToLower(s))
		return c, ok && !prefixed
	}), nil
}
