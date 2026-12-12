package muxkeys

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func desktopPath() (string, error) {
	dir := os.Getenv("HERDR_APP_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".config", "herdr-app")
	}
	return filepath.Join(dir, "keys.json"), nil
}

func desktopChord(k string) string {
	s, _ := chord(k)
	i := strings.LastIndexByte(s, '+') + 1
	mods, key := strings.ReplaceAll(s[:i], "+", "-"), s[i:]
	switch key {
	case "minus":
		key = "-"
	case "plus":
		key = "+"
	case "comma":
		key = ","
	case "esc":
		key = "escape"
	}
	return mods + key
}

type desktopEntry struct {
	key      string
	value    any
	previous []any
}

func desktopOpen(exe string, args ...string) any {
	return map[string]any{"command": "terminal.open", "args": map[string]any{"argv": append([]string{exe}, args...), "place": "tab"}}
}

func desktopLauncher(key, exe, verb string) desktopEntry {
	args := []string{"bindings", "desktop", verb}
	e := desktopEntry{
		key:      key,
		value:    map[string]any{"command": "tab.new", "args": map[string]any{"argv": append([]string{exe}, args...), "focus": false}},
		previous: []any{desktopOpen(exe, args...)},
	}
	if key == "ctrl-s a" && verb == "pick" {
		e.previous = append(e.previous, desktopOpen(exe, "pick"))
	}
	return e
}

func desktopBinding(prefix string, g Gesture, exe string) (desktopEntry, bool) {
	b := g.Binding
	action, _ := mapping("herdr-app", prefix, b)
	if action == "" {
		return desktopEntry{}, false
	}
	e := desktopEntry{key: desktopChord(b.Key), value: action}
	if b.Table == "prefix" {
		e.key = desktopChord(prefix) + " " + e.key
	}
	switch {
	case b.Action == "which-key creation menu":
		switch g.Steps {
		case "s N":
			e.key += " s shift-n"
			e.value = "space.new"
		case "w c":
			e.key += " w c"
			e.value = "tab.new"
		default:
			return desktopEntry{}, false
		}
	case action == "ax pick" || action == "ax new":
		return desktopLauncher(e.key, exe, strings.TrimPrefix(action, "ax ")), true
	case action == "switch_tab":
		e.value = "tab.select:" + b.Key

	}
	return e, true
}

var retiredMenus = []string{"tree", "prompt", "which-key"}

var retiredDesktopNavigators = map[string]string{
	"ctrl-h": "mod.open:ax-navigator-f1509ce224b84f4f",
	"ctrl-j": "mod.open:ax-navigator-b7caa3e058ff1bd3",
	"ctrl-k": "mod.open:ax-navigator-f277d930c9a5dad0",
	"ctrl-l": "mod.open:ax-navigator-de5d2742b7c8952c",
}

func sameJSON(a, b []byte) bool {
	var v, w any
	return json.Unmarshal(a, &v) == nil && json.Unmarshal(b, &w) == nil && sameValue(v, w)
}

func conflictingChord[V any](keys map[string]V, key string) string {
	for _, other := range slices.Sorted(maps.Keys(keys)) {
		if strings.HasPrefix(other, key+" ") || strings.HasPrefix(key, other+" ") {
			return other
		}
	}
	return ""
}

func desktopKeymap(raw []byte, entries []desktopEntry, exe string, old ownership, launcher bool) ([]byte, ownership, error) {
	var sections map[string]json.RawMessage
	if err := json.Unmarshal(raw, &sections); err != nil {
		return nil, nil, err
	}
	if sections == nil {
		return nil, nil, errors.New("empty Desktop keymap")
	}
	current := keyValues{}
	if data := sections["terminal"]; data != nil {
		if err := json.Unmarshal(data, &current); err != nil {
			return nil, nil, err
		}
	}
	if current == nil {
		return nil, nil, errors.New("invalid Desktop terminal keymap")
	}
	next, owned, err := reconcile(current, old, launcher, func(values keyValues) error { return installDesktop(values, entries, exe) })
	if err != nil {
		return nil, nil, err
	}
	if len(changedKeys(current, next)) == 0 {
		return raw, owned, nil
	}
	sections["terminal"], err = json.Marshal(next)
	if err != nil {
		return nil, nil, err
	}
	out, err := json.MarshalIndent(sections, "", "  ")
	return append(out, '\n'), owned, err
}

func installDesktop(keys keyValues, entries []desktopEntry, exe string) error {
	for key, old := range keys {
		if action, ok := old.(string); ok && action != "" && action == retiredDesktopNavigators[key] {
			delete(keys, key)
			continue
		}
		for _, verb := range retiredMenus {
			if sameValue(old, desktopOpen(exe, "bindings", "desktop", verb)) {
				delete(keys, key)
				break
			}
		}
	}
	for _, e := range entries {
		if other := conflictingChord(keys, e.key); other != "" {
			return fmt.Errorf("Desktop chord %s conflicts with %s", e.key, other)
		}
		if old, ok := keys[e.key]; ok && !sameValue(old, e.value) && !slices.ContainsFunc(e.previous, func(v any) bool { return sameValue(old, v) }) {
			return fmt.Errorf("another Herdr Desktop command owns %s", e.key)
		}
		keys[e.key] = e.value
	}
	return nil
}

func applyDesktop(h History, launcher bool) error {
	path, err := desktopPath()
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	entries := []desktopEntry{desktopLauncher("ctrl-s a", exe, "pick")}
	for _, g := range h.installable("herdr-app") {
		if g.launcher {
			continue
		}
		e, ok := desktopBinding(h.Prefix, g, exe)
		if !ok {
			continue
		}
		entries = append(entries, e)
	}
	check := func() error { return checkApplied("herdr-app", h, exe) }
	return updateKeymap(path, false, func(raw []byte, old ownership) ([]byte, ownership, error) {
		return desktopKeymap(raw, entries, exe, old, launcher)
	}, nil, nil, check)
}
