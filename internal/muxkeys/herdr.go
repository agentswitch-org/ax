package muxkeys

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/pelletier/go-toml/v2/unstable/edit"
)

func herdrPath() string {
	if path := os.Getenv("HERDR_CONFIG_PATH"); path != "" {
		return path
	}
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "herdr", "config.toml")
}

type commandBinding = map[string]any

func appendUnique(list []string, value string) []string {
	if slices.Contains(list, value) {
		return list
	}
	return append(list, value)
}

func shortcuts(value any) ([]string, error) {
	switch v := value.(type) {
	case nil:
		return nil, nil
	case string:
		if v == "" {
			return nil, nil
		}
		return []string{v}, nil
	case []string:
		return slices.Clone(v), nil
	case []any:
		var result []string
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, errors.New("invalid Herdr shortcut")
			}
			result = append(result, s)
		}
		return result, nil
	default:
		return nil, fmt.Errorf("unsupported Herdr shortcut %T", value)
	}
}

func setShortcuts(keys map[string]any, field string, values []string) {
	switch len(values) {
	case 0:
		keys[field] = ""
	case 1:
		keys[field] = values[0]
	default:
		keys[field] = values
	}
}

func herdrPopup(key, verb, exe string) commandBinding {
	return commandBinding{"key": key, "type": "popup", "command": "exec " + shell.QuotePosix(exe) + " " + verb, "width": "90%", "height": "85%"}
}

func herdrBinding(prefix string, b Binding, exe string) (key, field string, command commandBinding, ok bool) {
	action, _ := mapping("herdr", prefix, b)
	if action == "" {
		return "", "", nil, false
	}
	key, _ = chord(b.Key)
	if b.Table == "prefix" {
		key = "prefix+" + key
	}
	switch {
	case action == "ax pick" || action == "ax new":
		command = herdrPopup(key, strings.TrimPrefix(action, "ax "), exe)
	case validNavigator(action):
		parts := strings.Fields(action)
		command = commandBinding{"key": key, "type": "shell", "command": "exec " + shell.QuotePosix(exe) + " bindings navigate " + parts[1] + " " + parts[2]}
	case action == "switch_tab":
		key = "prefix+1..9"
	}
	return key, action, command, true
}

const promptTabName = "ui/prompt_new_tab_name"

func installHerdr(keys keyValues, h History, launcherOnly bool, exe string) error {
	prefixes, err := shortcuts(keys["prefix"])
	if err != nil {
		return err
	}
	if launcherOnly && len(prefixes) == 0 {
		prefixes = []string{"ctrl+b"}
	}
	if !launcherOnly {
		source, ok := chord(h.Prefix)
		if !ok {
			return fmt.Errorf("unsupported source prefix %q", h.Prefix)
		}
		prefixes = appendUnique(prefixes, source)
	}
	setShortcuts(keys, "prefix", appendUnique(prefixes, "ctrl+s"))
	actions := map[string][]string{}
	commands := map[string]commandBinding{}
	commands["prefix+a"] = herdrPopup("prefix+a", "pick", exe)
	for _, g := range h.installable("herdr") {
		if g.launcher {
			continue
		}
		b := g.Binding
		key, field, command, ok := herdrBinding(h.Prefix, b, exe)
		if !ok {
			continue
		}
		if command != nil {
			commands[key] = command
		} else {
			actions[field] = appendUnique(actions[field], key)
		}
	}
	if len(actions["workspace_picker"]) != 0 {
		for field, value := range map[string]string{"navigate_workspace_up": "k", "navigate_workspace_down": "j", "navigate_pane_up": "up", "navigate_pane_down": "down"} {
			if _, exists := keys[field]; !exists {
				keys[field] = value
			}
		}
	}
	for field, key := range map[string]string{"toggle_sidebar": "prefix+b", "settings": "prefix+s"} {
		if _, explicit := keys[field]; explicit {
			continue
		}
		for action, triggers := range actions {
			if action != field && slices.Contains(triggers, key) {
				keys[field] = ""
			}
		}
	}
	for act, triggers := range actions {
		existing, err := shortcuts(keys[act])
		if err != nil {
			return err
		}
		for _, s := range triggers {
			existing = appendUnique(existing, s)
		}
		setShortcuts(keys, act, existing)
	}
	for k, old := range keys {
		if !strings.HasPrefix(k, "command/") {
			continue
		}
		item, ok := old.(map[string]any)
		if !ok {
			continue
		}
		for _, verb := range retiredMenus {
			if item["type"] == "popup" && item["command"] == herdrPopup("", "bindings "+verb, exe)["command"] {
				delete(keys, k)
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(commands)) {
		slot := "command/" + key
		if old, ok := keys[slot]; ok && !sameValue(old, commands[key]) {
			return fmt.Errorf("custom Herdr command already owns %s", key)
		}
		keys[slot] = commands[key]
	}
	if len(actions["new_tab"]) > 0 {
		keys[promptTabName] = false
	}
	return nil
}

func herdrCommands(v any) ([]map[string]any, error) {
	switch list := v.(type) {
	case nil:
		return nil, nil
	case []map[string]any:
		return list, nil
	case []any:
		out := make([]map[string]any, 0, len(list))
		for _, item := range list {
			c, ok := item.(map[string]any)
			if !ok {
				return nil, errors.New("invalid Herdr command")
			}
			out = append(out, c)
		}
		return out, nil
	default:
		return nil, errors.New("invalid Herdr commands")
	}
}

func shortcutOwnership(current keyValues, old ownership) ownership {
	result := maps.Clone(old)
	for k, v := range old {
		if strings.HasPrefix(k, "command/") || k == promptTabName || sameValue(current[k], v.After) {
			continue
		}
		before, e1 := shortcuts(v.Before)
		after, e2 := shortcuts(v.After)
		now, e3 := shortcuts(current[k])
		if e1 != nil || e2 != nil || e3 != nil {
			continue
		}
		added := slices.DeleteFunc(after, func(s string) bool { return slices.Contains(before, s) })
		if len(added) == 0 || slices.ContainsFunc(added, func(s string) bool { return !slices.Contains(now, s) }) {
			continue
		}
		remaining := slices.DeleteFunc(now, func(s string) bool { return slices.Contains(added, s) })
		base := keyValues{}
		if len(remaining) != 0 || v.Before != nil {
			setShortcuts(base, k, remaining)
		}
		result[k] = ownedValue{base[k], current[k]}
	}
	return result
}

func herdrKeymap(raw []byte, h History, launcher bool, exe string, old ownership) ([]byte, ownership, error) {
	doc, err := edit.Parse(raw)
	if err != nil {
		return nil, nil, err
	}
	var cfg struct {
		Keys map[string]any
		UI   struct {
			Prompt *bool `toml:"prompt_new_tab_name"`
		}
	}
	if _, err := toml.Decode(string(raw), &cfg); err != nil {
		return nil, nil, err
	}
	current := keyValues(cfg.Keys)
	if current == nil {
		current = keyValues{}
	}
	_, aot := current["command"].([]map[string]any)
	list, err := herdrCommands(current["command"])
	if err != nil {
		return nil, nil, err
	}
	delete(current, "command")
	for _, c := range list {
		key, ok := c["key"].(string)
		if !ok {
			return nil, nil, errors.New("Herdr command has no key")
		}
		slot := "command/" + key
		if _, ok := current[slot]; ok {
			return nil, nil, fmt.Errorf("duplicate Herdr command %s", key)
		}
		current[slot] = c
	}
	if cfg.UI.Prompt != nil {
		current[promptTabName] = *cfg.UI.Prompt
	}
	next, owned, err := reconcile(current, shortcutOwnership(current, old), launcher, func(keys keyValues) error { return installHerdr(keys, h, launcher, exe) })
	if err != nil {
		return nil, nil, err
	}
	for _, k := range changedKeys(current, next) {
		if strings.HasPrefix(k, "command/") {
			continue
		}
		path := []string{"keys", k}
		if k == promptTabName {
			path = []string{"ui", "prompt_new_tab_name"}
		}
		if v, ok := next[k]; ok {
			if err := doc.Set(path, v); err != nil {
				return nil, nil, err
			}
		} else if !doc.Delete(path) {
			return nil, nil, fmt.Errorf("could not remove %s", k)
		}
	}
	for i := len(list) - 1; i >= 0; i-- {
		k := "command/" + list[i]["key"].(string)
		if _, keep := next[k]; keep {
			continue
		}
		if !doc.Delete([]string{"keys", "command", strconv.Itoa(i)}) {
			return nil, nil, fmt.Errorf("could not remove %s", k)
		}
		list = slices.Delete(list, i, i+1)
	}
	for _, k := range changedKeys(current, next) {
		if !strings.HasPrefix(k, "command/") || next[k] == nil {
			continue
		}
		key := strings.TrimPrefix(k, "command/")
		index := slices.IndexFunc(list, func(c map[string]any) bool { return c["key"] == key })
		cmd := next[k].(map[string]any)
		if index >= 0 {
			for _, field := range changedKeys(list[index], cmd) {
				path := []string{"keys", "command", strconv.Itoa(index), field}
				if v, ok := cmd[field]; ok {
					if err := doc.Set(path, v); err != nil {
						return nil, nil, err
					}
				} else if !doc.Delete(path) {
					return nil, nil, fmt.Errorf("could not remove %s", field)
				}
			}
			continue
		}
		if len(list) == 0 && !doc.Has([]string{"keys", "command"}) {
			if err := doc.Set([]string{"keys", "command"}, []commandBinding{cmd}); err != nil {
				return nil, nil, err
			}
			aot = false
		} else if aot {
			for _, field := range slices.Sorted(maps.Keys(cmd)) {
				if err := doc.Set([]string{"keys", "command", strconv.Itoa(len(list)), field}, cmd[field]); err != nil {
					return nil, nil, err
				}
			}
		} else if err := doc.Set([]string{"keys", "command", strconv.Itoa(len(list))}, cmd); err != nil {
			return nil, nil, err
		}
		list = append(list, map[string]any(cmd))
	}
	return doc.Bytes(), owned, nil
}

func ApplyHerdr(h History, launcherOnly bool) error {
	path := herdrPath()
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	validate := func(next []byte) error {
		f, err := os.CreateTemp(filepath.Dir(path), ".ax-check-*.toml")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		_, writeErr := f.Write(next)
		if err := errors.Join(writeErr, f.Close()); err != nil {
			return err
		}
		check := exec.Command("herdr", "config", "check")
		check.Env = shell.MergeEnv(os.Environ(), []string{"HERDR_CONFIG_PATH=" + f.Name()})
		if out, err := check.CombinedOutput(); err != nil {
			return fmt.Errorf("Herdr config check: %w: %s", err, out)
		}
		return nil
	}
	var activate func() error
	if mux.DetectedName() == "herdr" {
		activate = func() error {
			if out, err := exec.Command("herdr", "server", "reload-config").CombinedOutput(); err != nil {
				return fmt.Errorf("reload Herdr: %w: %s", err, out)
			}
			return nil
		}
	}
	check := func() error { return checkApplied("herdr", h, exe) }
	return updateKeymap(path, true, func(raw []byte, old ownership) ([]byte, ownership, error) {
		return herdrKeymap(raw, h, launcherOnly, exe, old)
	}, validate, activate, check)
}
