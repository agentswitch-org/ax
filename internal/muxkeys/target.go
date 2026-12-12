package muxkeys

import (
	"cmp"
	"errors"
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
	if target == "herdr-app" && sourceAction == "which-key creation menu" {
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
	if !TargetSupported(target) {
		return errors.New("open AX inside a supported destination multiplexer (tmux, herdr, herdr-app, zellij) to apply bindings")
	}
	if len(h.bindings()) == 0 {
		src := cmp.Or(h.Source, "tmux")
		return fmt.Errorf("no configured or observed %s bindings found", src)
	}
	switch target {
	case "tmux":
		return ApplyTmux(h, false)
	case "herdr":
		return ApplyHerdr(h, false)
	case "herdr-app":
		return applyDesktop(h, false)
	case "zellij":
		return ApplyZellij(h, false)
	default:
		return fmt.Errorf("unsupported target %q", target)
	}
}

func Launcher(target string) error {
	switch target {
	case "tmux":
		return TmuxLauncher()
	case "herdr":
		return ApplyHerdr(History{}, true)
	case "herdr-app":
		return applyDesktop(History{}, true)
	case "zellij":
		return ApplyZellij(History{}, true)
	default:
		return fmt.Errorf("unsupported launcher %q", target)
	}
}

// LoadSource loads translatable keybindings from any supported source mux
// ("tmux", "herdr", "herdr-app", "zellij"), reading static configuration and
// merging observed usage history when available.
func LoadSource(source string) (History, error) {
	switch source {
	case "tmux":
		return ReadTmux()
	case "herdr":
		return ReadHerdr()
	case "herdr-app":
		return ReadDesktop()
	case "zellij":
		return ReadZellij()
	default:
		return History{}, fmt.Errorf("unsupported binding source %q (use tmux, herdr, herdr-app, or zellij)", source)
	}
}

// AvailableSources returns all source muxes that have a detectable config file,
// active server, or recorded binding history, excluding excludeTarget.
func AvailableSources(excludeTarget string) []string {
	var out []string
	for _, src := range allSupportedMuxes {
		if src == excludeTarget {
			continue
		}
		if sourceAvailable(src) {
			out = append(out, src)
		}
	}
	if len(out) == 0 {
		for _, src := range allSupportedMuxes {
			if src != excludeTarget {
				out = append(out, src)
			}
		}
	}
	return out
}

func sourceAvailable(source string) bool {
	switch source {
	case "tmux":
		if os.Getenv("TMUX") != "" {
			return true
		}
		if _, err := os.Stat(filepathJoinSafe(historyDir(), "tmux-current")); err == nil {
			return true
		}
		if p, err := tmuxConfPath(); err == nil {
			if _, err := os.Stat(p); err == nil {
				return true
			}
		}
		return false
	case "herdr":
		if p, err := herdrPathErr(); err == nil {
			if _, err := os.Stat(p); err == nil {
				return true
			}
		}
		return false
	case "herdr-app":
		if p, err := desktopPath(); err == nil {
			if _, err := os.Stat(p); err == nil {
				return true
			}
		}
		return false
	case "zellij":
		if p, err := zellijPath(); err == nil {
			if _, err := os.Stat(p); err == nil {
				return true
			}
		}
		return false
	}
	return false
}

func filepathJoinSafe(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + string(os.PathSeparator) + name
}
