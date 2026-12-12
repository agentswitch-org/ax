package muxkeys

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
	c, ok := ParseTmuxChord(k)
	if !ok {
		return ""
	}
	s, _ := FormatDesktopChord(c)
	return s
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
	case strings.HasPrefix(action, "tab.select:"):
		e.value = action
	}
	return e, true
}

func desktopAXVerb(val any) string {
	m, ok := val.(map[string]any)
	if !ok {
		return ""
	}
	cmd, _ := m["command"].(string)
	if cmd != "tab.new" && cmd != "terminal.open" {
		return ""
	}
	args, _ := m["args"].(map[string]any)
	rawArgv, ok := args["argv"]
	if !ok {
		return ""
	}
	var argv []string
	switch list := rawArgv.(type) {
	case []string:
		argv = list
	case []any:
		for _, item := range list {
			s, ok := item.(string)
			if !ok {
				return ""
			}
			argv = append(argv, s)
		}
	default:
		return ""
	}
	if len(argv) < 2 || !isAXBinary(argv[0]) {
		return ""
	}
	if len(argv) == 2 && (argv[1] == "pick" || argv[1] == "new") {
		return "ax " + argv[1]
	}
	if len(argv) == 4 && argv[1] == "bindings" && argv[2] == "desktop" {
		switch argv[3] {
		case "pick", "new":
			return "ax " + argv[3]
		case "tree", "prompt", "which-key":
			return "retired " + argv[3]
		}
	}
	return ""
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
	if len(strings.TrimSpace(string(raw))) == 0 {
		sections = map[string]json.RawMessage{}
	} else if err := json.Unmarshal(raw, &sections); err != nil {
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
		if strings.HasPrefix(desktopAXVerb(old), "retired ") {
			delete(keys, key)
			continue
		}
	}
	for _, e := range entries {
		if other := conflictingChord(keys, e.key); other != "" {
			return fmt.Errorf("Desktop chord %s conflicts with %s", e.key, other)
		}
		if old, ok := keys[e.key]; ok && !sameValue(old, e.value) && !slices.ContainsFunc(e.previous, func(v any) bool { return sameValue(old, v) }) {
			// Allow upgrading an existing AX-owned launcher even if the ax binary moved.
			newVerb := desktopAXVerb(e.value)
			if newVerb == "" || desktopAXVerb(old) != newVerb {
				return fmt.Errorf("another Herdr Desktop command owns %s", e.key)
			}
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
	launcherPrefix := "ctrl-s"
	if !launcher && h.Prefix != "" {
		if p := desktopChord(h.Prefix); p != "" {
			launcherPrefix = p
		}
	}
	entries := []desktopEntry{desktopLauncher(launcherPrefix+" a", exe, "pick")}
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
	return updateKeymap(path, true, func(raw []byte, old ownership) ([]byte, ownership, error) {
		return desktopKeymap(raw, entries, exe, old, launcher)
	}, nil, nil, check)
}

// ReadDesktop parses Herdr Desktop's keys.json into a canonical History so its
// bindings can be translated to tmux, Herdr TUI, or Zellij.
func ReadDesktop() (History, error) {
	path, err := desktopPath()
	if err != nil {
		return History{}, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return History{}, err
	}
	return parseDesktopConfig(raw)
}

func parseDesktopConfig(raw []byte) (History, error) {
	var sections struct {
		Terminal map[string]any `json:"terminal"`
		Global   map[string]any `json:"global"`
	}
	if err := json.Unmarshal(raw, &sections); err != nil {
		return History{}, err
	}
	combined := map[string]any{}
	maps.Copy(combined, sections.Global)
	maps.Copy(combined, sections.Terminal)

	// Detect the most common 2-step sequence prefix (e.g. "ctrl-s").
	prefixCounts := map[string]int{}
	for rawKey := range combined {
		steps, ok := ParseDesktopChord(rawKey)
		if ok && len(steps) == 2 {
			if p, ok := FormatTmuxChord(steps[0]); ok {
				prefixCounts[p]++
			}
		}
	}
	prefix := "C-s"
	bestCount := 0
	for _, p := range slices.Sorted(maps.Keys(prefixCounts)) {
		if prefixCounts[p] > bestCount {
			prefix, bestCount = p, prefixCounts[p]
		}
	}

	var bindings []Binding
	seen := map[[2]string]bool{}
	add := func(table, key, action string) {
		k := [2]string{table, key}
		if seen[k] || action == "" {
			return
		}
		seen[k] = true
		bindings = append(bindings, Binding{
			Table:     table,
			Key:       key,
			Action:    action,
			Signature: digest("herdr-app:" + table + ":" + key + ":" + action),
		})
	}
	for _, rawKey := range slices.Sorted(maps.Keys(combined)) {
		val := combined[rawKey]
		steps, ok := ParseDesktopChord(rawKey)
		if !ok || len(steps) == 0 || len(steps) > 2 {
			continue
		}
		action := ""
		if s, isStr := val.(string); isStr {
			if c, ok := desktopToCanonical[s]; ok {
				action = c
			} else if d, ok := strings.CutPrefix(s, "tab.select:"); ok && len(d) == 1 && d[0] >= '1' && d[0] <= '9' {
				action = "select-window -t :=" + d
			}
		} else if verb := desktopAXVerb(val); verb == "ax pick" || verb == "ax new" {
			action = verb
		}
		if action == "" {
			continue
		}
		if len(steps) == 2 {
			p, okP := FormatTmuxChord(steps[0])
			k, okK := FormatTmuxChord(steps[1])
			if okP && okK && p == prefix {
				add("prefix", k, action)
			}
		} else {
			if k, okK := FormatTmuxChord(steps[0]); okK {
				add("root", k, action)
			}
		}
	}
	h := History{
		ID:                 digest("herdr-app:" + prefix + ":" + strconv.Itoa(len(bindings))),
		Source:             "herdr-app",
		Prefix:             prefix,
		Configured:         len(bindings),
		ConfiguredBindings: bindings,
	}
	return h, nil
}
