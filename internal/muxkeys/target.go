package muxkeys

import (
	"cmp"
	"fmt"
	"os"
	"strings"
)

func chord(key string) (string, bool) {
	c, ok := ParseTmuxChord(key)
	if !ok {
		return "", false
	}
	return FormatHerdrChord(c)
}

func mappingLimit(target, sourceAction string) string {
	if target == "tern" {
		switch sourceAction {
		case "session tree":
			return "Tern session switcher, not tmux tree commands"
		case "window tree":
			return "Tern tab peek, not tmux tree commands"
		}
		if validNavigator(sourceAction) {
			return "editor pass-through requires a reported Vim, Neovim or fzf command"
		}
	}
	if (target == "herdr-app" || target == "tern") && sourceAction == "which-key creation menu" {
		return "session and window creation chords only"
	}
	if target == "herdr" && (sourceAction == "session tree" || sourceAction == "window tree") {
		return "workspace selection only"
	}
	if (target == "herdr-app" || target == "zellij") && strings.HasPrefix(sourceAction, "split-window ") && strings.HasSuffix(sourceAction, ` -c "#{pane_current_path}"`) {
		if target == "herdr-app" {
			return "splits in the last directory reported by Herdr"
		}
		return "splits in the focused pane directory"
	}
	return ""
}

func mapping(target, prefix string, b Binding) (string, bool) {
	if !TargetSupported(target) {
		return "", false
	}
	if b.Table != "root" && b.Table != "prefix" {
		return "", false
	}
	if b.Table == "prefix" {
		if _, ok := ParseTmuxChord(prefix); !ok {
			return "", false
		}
	}
	c, ok := ParseTmuxChord(b.Key)
	if !ok {
		return "", false
	}
	if target == "herdr" {
		if _, ok := FormatHerdrChord(c); !ok {
			return "", false
		}
	}
	if b.Repeat && b.Table == "prefix" && !canonicalActions[b.Action].repeat {
		return "", false
	}
	if b.Table == "prefix" {
		if pc, ok := ParseTmuxChord(prefix); ok && pc == c {
			return "", false
		}
	}
	if b.Table == "prefix" && b.Key == "a" && b.Action != "ax pick" && (target == "herdr" || target == "herdr-app" && prefix == "C-s") {
		return "", false
	}
	if target == "tern" {
		if ternChord(b.Key) == "" || b.Table == "prefix" && (ternChord(prefix) == "" || b.Key == "a" && b.Action != "ax pick") {
			return "", false
		}
		action := ternAction(b.Action)
		return action, action != "" && mappingLimit(target, b.Action) == ""
	}
	if spec, ok := canonicalActions[b.Action]; ok {
		action := targetActionFor(target, spec)
		return action, action != "" && mappingLimit(target, b.Action) == ""
	}
	if target == "herdr-app" && b.Action == "which-key creation menu" {
		return "space.new / tab.new", false
	}
	if b.Action == "ax pick" || b.Action == "ax new" {
		return b.Action, true
	}
	if (target == "herdr" || target == "tmux") && validNavigator(b.Action) {
		return b.Action, true
	}
	if n, ok := selectWindowIndex(b.Action); ok {
		digit := string(rune('0' + n))
		switch target {
		case "herdr":
			if b.Table == "prefix" && c.Key == digit && !c.Ctrl && !c.Alt && !c.Shift {
				return "switch_tab", true
			}
		case "herdr-app":
			return "tab.select:" + digit, true
		case "zellij":
			return fmt.Sprintf("GoToTab %d", n), true
		case "tmux":
			return "select-window -t :=" + digit, true
		}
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
	b, ok := LookupBackend(target)
	if !ok || b.Apply == nil {
		return fmt.Errorf("open ax inside a supported destination multiplexer (%s) to apply bindings", strings.Join(SupportedBackends(), ", "))
	}
	if len(h.bindings()) == 0 {
		src := cmp.Or(h.Source, "tmux")
		return fmt.Errorf("no configured or observed %s bindings found", src)
	}
	return b.Apply(h)
}

func Launcher(target string) error {
	b, ok := LookupBackend(target)
	if !ok || b.Launcher == nil {
		return fmt.Errorf("unsupported launcher %q", target)
	}
	return b.Launcher()
}

// LoadSource loads translatable keybindings from any registered source mux,
// reading static configuration and merging observed usage history when available.
func LoadSource(source string) (History, error) {
	b, ok := LookupBackend(source)
	if !ok || b.Read == nil {
		return History{}, fmt.Errorf("unsupported binding source %q (supported: %s)", source, strings.Join(allSupportedMuxes, ", "))
	}
	return b.Read()
}

// AvailableSources returns all registered source muxes that have a detectable
// config file, active server, or recorded binding history, excluding excludeTarget.
func AvailableSources(excludeTarget string) []string {
	supported := SupportedBackends()
	var out []string
	for _, src := range supported {
		if src == excludeTarget {
			continue
		}
		if sourceAvailable(src) {
			out = append(out, src)
		}
	}
	if len(out) == 0 {
		for _, src := range supported {
			if src != excludeTarget && SourceSupported(src) {
				out = append(out, src)
			}
		}
	}
	return out
}

func sourceAvailable(source string) bool {
	b, ok := LookupBackend(source)
	if !ok || b.Available == nil {
		return false
	}
	return b.Available()
}

func filepathJoinSafe(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + string(os.PathSeparator) + name
}
