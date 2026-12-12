package muxkeys

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

var nativeActions = map[string]struct{ tui, desktop string }{
	"select-pane -L":  {"focus_pane_left", "pane.go:left"},
	"select-pane -D":  {"focus_pane_down", "pane.go:down"},
	"select-pane -U":  {"focus_pane_up", "pane.go:up"},
	"select-pane -R":  {"focus_pane_right", "pane.go:right"},
	"session tree":    {"workspace_picker", ""},
	"window tree":     {"workspace_picker", ""},
	"previous-window": {"previous_tab", "tab.prev"},
	"next-window":     {"next_tab", "tab.next"},
	"new-window":      {"new_tab", "tab.new"},
	`split-window -h -c "#{pane_current_path}"`: {"split_vertical", "pane.split:right"},
	`split-window -v -c "#{pane_current_path}"`: {"split_horizontal", "pane.split:down"},
	"split-window -h":    {"split_vertical", "pane.split:right"},
	"split-window":       {"split_horizontal", "pane.split:down"},
	"resize-pane -Z":     {"zoom", "pane.zoom"},
	"last-pane":          {"last_pane", ""},
	"select-pane -t :.+": {"cycle_pane_next", ""},
	"detach-client":      {"detach", ""},
	"kill-pane":          {"close_pane", "pane.close"},
	"kill-window":        {"close_tab", ""},
}
var functionKey = regexp.MustCompile(`^F[1-9][0-9]?$`)

func chord(key string) (string, bool) {
	mod := ""
	for len(key) > 2 && key[1] == '-' {
		switch key[0] {
		case 'C':
			mod += "ctrl+"
		case 'M':
			mod += "alt+"
		case 'S':
			mod += "shift+"
		default:
			return "", false
		}
		key = key[2:]
	}
	if len(key) == 1 && key[0] >= 'A' && key[0] <= 'Z' {
		mod += "shift+"
	}
	if name, ok := map[string]string{"-": "minus", "+": "plus", "\\": "\\", ",": "comma", " ": "space", "BSpace": "backspace", "Escape": "esc", "Enter": "enter"}[key]; ok {
		return mod + name, true
	}
	if len(key) == 1 || slices.Contains([]string{"Space", "Tab", "Left", "Right", "Up", "Down", "Home", "End", "Delete", "Insert", "PageUp", "PageDown"}, key) || functionKey.MatchString(key) {
		return mod + strings.ToLower(key), true
	}
	return "", false
}

func TargetSupported(target string) bool { return target == "herdr" || target == "herdr-app" }

func mappingLimit(target, sourceAction string) string {
	if target == "herdr-app" && sourceAction == "which-key creation menu" {
		return "session and window creation chords only"
	}
	if target == "herdr" && (sourceAction == "session tree" || sourceAction == "window tree") {
		return "workspace selection only"
	}
	if target == "herdr-app" && strings.HasPrefix(sourceAction, "split-window ") && strings.HasSuffix(sourceAction, ` -c "#{pane_current_path}"`) {
		return "splits in the last directory reported by Herdr"
	}
	return ""
}

func mapping(target, prefix string, b Binding) (string, bool) {
	if !TargetSupported(target) || b.Repeat && b.Table == "prefix" {
		return "", false
	}
	if b.Table == "prefix" {
		if _, ok := chord(prefix); !ok {
			return "", false
		}
	}
	if b.Table != "root" && b.Table != "prefix" {
		return "", false
	}
	if _, ok := chord(b.Key); !ok {
		return "", false
	}
	if b.Table == "prefix" && (b.Key == prefix || strings.EqualFold(b.Key, "C-s")) {
		return "", false
	}
	if b.Table == "prefix" && b.Key == "a" && b.Action != "ax pick" && (target == "herdr" || prefix == "C-s") {
		return "", false
	}
	if a, ok := nativeActions[b.Action]; ok {
		action := a.tui
		if target == "herdr-app" {
			action = a.desktop
		}
		return action, action != "" && mappingLimit(target, b.Action) == ""
	}
	if target == "herdr-app" && b.Action == "which-key creation menu" {
		return "space.new / tab.new", false
	}
	if b.Action == "ax pick" || b.Action == "ax new" || target == "herdr" && validNavigator(b.Action) {
		return b.Action, true
	}
	if strings.HasPrefix(b.Action, "select-window -t :=") && len(b.Key) == 1 && b.Key >= "1" && b.Key <= "9" && strings.HasSuffix(b.Action, ":="+b.Key) && b.Table == "prefix" {
		return "switch_tab", true
	}
	return "", false
}

func validNavigator(action string) bool {
	parts := strings.Fields(action)
	if len(parts) != 3 || parts[0] != "navigator" || strings.Join(parts, " ") != action {
		return false
	}
	switch parts[1] {
	case "C-h", "C-j", "C-k", "C-l", "C-Left", "C-Right":
		return len(parts[2]) == 1 && strings.Contains("LDUR", parts[2])
	}
	return false
}

func Apply(target string, h History) error {
	if !TargetSupported(target) {
		return errors.New("open AX inside the destination multiplexer to apply bindings")
	}
	if len(h.bindings()) == 0 {
		return errors.New("no observed tmux bindings yet")
	}
	if target == "herdr-app" {
		return applyDesktop(h, false)
	}
	return ApplyHerdr(h, false)
}

func Launcher(target string) error {
	switch target {
	case "tmux":
		return TmuxLauncher()
	case "herdr":
		return ApplyHerdr(History{}, true)
	case "herdr-app":
		return applyDesktop(History{}, true)
	default:
		return fmt.Errorf("unsupported launcher %q", target)
	}
}
