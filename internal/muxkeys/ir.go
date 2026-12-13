package muxkeys

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

func isAXBinary(raw string) bool {
	if raw == "" {
		return false
	}
	base := filepath.Base(strings.ReplaceAll(raw, `\`, "/"))
	if strings.EqualFold(base, "ax") || strings.EqualFold(base, "ax.exe") {
		return true
	}
	if cur, err := os.Executable(); err == nil && cur != "" && filepath.Clean(raw) == filepath.Clean(cur) {
		return true
	}
	return false
}

// Chord is a mux-neutral canonical key chord with normalized modifier order
// and lowercase canonical key names.
type Chord struct {
	Ctrl  bool
	Alt   bool
	Shift bool
	Super bool
	Key   string
}

func (c Chord) Valid() bool { return c.Key != "" }

var canonicalFKey = regexp.MustCompile(`^f([1-9]|1[0-9]|2[0-4])$`)
var tmuxFKey = regexp.MustCompile(`^[Ff]([1-9]|1[0-9]|2[0-4])$`)

var canonicalKeyAliases = map[string]string{
	"-":         "minus",
	"minus":     "minus",
	"+":         "plus",
	"plus":      "plus",
	",":         "comma",
	"comma":     "comma",
	" ":         "space",
	"space":     "space",
	"\\":        "\\",
	"backslash": "\\",
	"bspace":    "backspace",
	"backspace": "backspace",
	"escape":    "esc",
	"esc":       "esc",
	"enter":     "enter",
	"return":    "enter",
	"ret":       "enter",
	"tab":       "tab",
	"left":      "left",
	"right":     "right",
	"up":        "up",
	"down":      "down",
	"home":      "home",
	"end":       "end",
	"dc":        "delete",
	"delete":    "delete",
	"del":       "delete",
	"ic":        "insert",
	"insert":    "insert",
	"ins":       "insert",
	"ppage":     "pageup",
	"pgup":      "pageup",
	"pageup":    "pageup",
	"page_up":   "pageup",
	"npage":     "pagedown",
	"pgdn":      "pagedown",
	"pagedown":  "pagedown",
	"page_down": "pagedown",
	"kp0":       "0",
	"kp1":       "1",
	"kp2":       "2",
	"kp3":       "3",
	"kp4":       "4",
	"kp5":       "5",
	"kp6":       "6",
	"kp7":       "7",
	"kp8":       "8",
	"kp9":       "9",
	"kpenter":   "enter",
	"kpplus":    "plus",
	"kpminus":   "minus",
	"kpslash":   "/",
	"kpstar":    "*",
	"kpperiod":  ".",
}

func normalizeKeyToken(raw string) (key string, impliedShift bool, ok bool) {
	if raw == "" {
		return "", false, false
	}
	if strings.EqualFold(raw, "BTab") {
		return "tab", true, true
	}
	if len(raw) == 1 {
		b := raw[0]
		if b >= 'A' && b <= 'Z' {
			return strings.ToLower(raw), true, true
		}
		if mapped, found := canonicalKeyAliases[raw]; found {
			return mapped, false, true
		}
		if b > 0x20 && b < 0x7f {
			return raw, false, true
		}
		return "", false, false
	}
	lower := strings.ToLower(raw)
	if mapped, found := canonicalKeyAliases[lower]; found {
		return mapped, false, true
	}
	if canonicalFKey.MatchString(lower) {
		return lower, false, true
	}
	return "", false, false
}

// ParseTmuxChord parses a tmux key name (e.g. "C-s", "M-C-h", "S-A", "BTab",
// "PPage", "BSpace", "\\", "F12") into a canonical Chord.
func ParseTmuxChord(raw string) (Chord, bool) {
	if raw == "" {
		return Chord{}, false
	}
	var c Chord
	s := raw
	for len(s) > 2 && s[1] == '-' {
		switch s[0] {
		case 'C':
			c.Ctrl = true
		case 'M':
			c.Alt = true
		case 'S':
			c.Shift = true
		default:
			return Chord{}, false
		}
		s = s[2:]
	}
	key, impliedShift, ok := normalizeKeyToken(s)
	if !ok {
		return Chord{}, false
	}
	if impliedShift {
		c.Shift = true
	}
	c.Key = key
	return c, true
}

// FormatTmuxChord formats a canonical Chord in tmux key syntax.
func FormatTmuxChord(c Chord) (string, bool) {
	if !c.Valid() || c.Super {
		return "", false
	}
	if c.Key == "tab" && c.Shift && !c.Ctrl && !c.Alt {
		return "BTab", true
	}
	var b strings.Builder
	if c.Ctrl {
		b.WriteString("C-")
	}
	if c.Alt {
		b.WriteString("M-")
	}
	key := c.Key
	shiftHandled := false
	if len(key) == 1 && key[0] >= 'a' && key[0] <= 'z' && c.Shift && !c.Ctrl && !c.Alt {
		key = strings.ToUpper(key)
		shiftHandled = true
	}
	if c.Shift && !shiftHandled {
		b.WriteString("S-")
	}
	switch key {
	case "minus":
		key = "-"
	case "plus":
		key = "+"
	case "comma":
		key = ","
	case "space":
		key = "Space"
	case "backspace":
		key = "BSpace"
	case "esc":
		key = "Escape"
	case "enter":
		key = "Enter"
	case "tab":
		key = "Tab"
	case "left":
		key = "Left"
	case "right":
		key = "Right"
	case "up":
		key = "Up"
	case "down":
		key = "Down"
	case "home":
		key = "Home"
	case "end":
		key = "End"
	case "delete":
		key = "DC"
	case "insert":
		key = "IC"
	case "pageup":
		key = "PageUp"
	case "pagedown":
		key = "PageDown"
	default:
		if tmuxFKey.MatchString(key) {
			key = strings.ToUpper(key)
		}
	}
	b.WriteString(key)
	return b.String(), true
}

// FormatHerdrChord formats a canonical Chord in Herdr TUI syntax (ctrl+alt+shift+key).
func FormatHerdrChord(c Chord) (string, bool) {
	if !c.Valid() || c.Super {
		return "", false
	}
	var parts []string
	if c.Ctrl {
		parts = append(parts, "ctrl")
	}
	if c.Alt {
		parts = append(parts, "alt")
	}
	if c.Shift {
		parts = append(parts, "shift")
	}
	parts = append(parts, c.Key)
	return strings.Join(parts, "+"), true
}

// ParseHerdrChord parses a Herdr TUI shortcut (e.g. "prefix+ctrl+shift+a",
// "ctrl+s", "alt+1", "prefix+-").
func ParseHerdrChord(raw string) (prefixed bool, c Chord, ok bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false, Chord{}, false
	}
	if rest, found := strings.CutPrefix(strings.ToLower(s), "prefix+"); found {
		prefixed = true
		s = s[len(s)-len(rest):]
	}
	// Handle literal trailing "+" (e.g. "ctrl++" or "+").
	if s == "+" {
		return prefixed, Chord{Key: "plus"}, true
	}
	var tokens []string
	if strings.HasSuffix(s, "++") {
		tokens = append(strings.Split(strings.TrimSuffix(s, "++"), "+"), "+")
	} else {
		tokens = strings.Split(s, "+")
	}
	if len(tokens) == 0 {
		return false, Chord{}, false
	}
	for _, mod := range tokens[:len(tokens)-1] {
		switch strings.ToLower(mod) {
		case "ctrl", "control":
			c.Ctrl = true
		case "alt", "meta", "opt", "option":
			c.Alt = true
		case "shift":
			c.Shift = true
		case "super", "cmd", "command", "meta_super":
			c.Super = true
		default:
			return false, Chord{}, false
		}
	}
	key, impliedShift, valid := normalizeKeyToken(tokens[len(tokens)-1])
	if !valid {
		return false, Chord{}, false
	}
	if impliedShift {
		c.Shift = true
	}
	c.Key = key
	return prefixed, c, true
}

// FormatDesktopChord formats a canonical Chord in Herdr Desktop syntax (ctrl-alt-shift-key).
func FormatDesktopChord(c Chord) (string, bool) {
	if !c.Valid() {
		return "", false
	}
	var parts []string
	if c.Ctrl {
		parts = append(parts, "ctrl")
	}
	if c.Alt {
		parts = append(parts, "alt")
	}
	if c.Shift {
		parts = append(parts, "shift")
	}
	if c.Super {
		parts = append(parts, "cmd")
	}
	key := c.Key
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
	parts = append(parts, key)
	return strings.Join(parts, "-"), true
}

// ParseDesktopChord parses a Herdr Desktop key sequence (e.g. "ctrl-s c", "ctrl--", "alt-1").
func ParseDesktopChord(raw string) ([]Chord, bool) {
	steps := strings.Fields(raw)
	if len(steps) == 0 {
		return nil, false
	}
	out := make([]Chord, 0, len(steps))
	for _, step := range steps {
		c, ok := parseDesktopSingle(step)
		if !ok {
			return nil, false
		}
		out = append(out, c)
	}
	return out, true
}

func parseDesktopSingle(step string) (Chord, bool) {
	if step == "-" {
		return Chord{Key: "minus"}, true
	}
	var tokens []string
	if strings.HasSuffix(step, "--") {
		tokens = append(strings.Split(strings.TrimSuffix(step, "--"), "-"), "-")
	} else {
		tokens = strings.Split(step, "-")
	}
	if len(tokens) == 0 {
		return Chord{}, false
	}
	var c Chord
	for _, mod := range tokens[:len(tokens)-1] {
		switch strings.ToLower(mod) {
		case "ctrl", "control":
			c.Ctrl = true
		case "alt", "opt", "option":
			c.Alt = true
		case "shift":
			c.Shift = true
		case "cmd", "command", "super", "meta":
			c.Super = true
		default:
			return Chord{}, false
		}
	}
	key, impliedShift, valid := normalizeKeyToken(tokens[len(tokens)-1])
	if !valid {
		return Chord{}, false
	}
	if impliedShift {
		c.Shift = true
	}
	c.Key = key
	return c, true
}

// FormatZellijChord formats a canonical Chord in Zellij KDL key syntax
// (e.g. "Ctrl s", "Alt h", "Shift Tab", "PageUp", "-").
func FormatZellijChord(c Chord) (string, bool) {
	if !c.Valid() {
		return "", false
	}
	var parts []string
	if c.Ctrl {
		parts = append(parts, "Ctrl")
	}
	if c.Alt {
		parts = append(parts, "Alt")
	}
	if c.Super {
		parts = append(parts, "Super")
	}
	key := c.Key
	shiftHandled := false
	if len(key) == 1 && key[0] >= 'a' && key[0] <= 'z' && c.Shift && !c.Ctrl && !c.Alt && !c.Super {
		key = strings.ToUpper(key)
		shiftHandled = true
	}
	if c.Shift && !shiftHandled {
		parts = append(parts, "Shift")
	}
	switch key {
	case "minus":
		key = "-"
	case "plus":
		key = "+"
	case "comma":
		key = ","
	case "space":
		key = "Space"
	case "backspace":
		key = "Backspace"
	case "esc":
		key = "Esc"
	case "enter":
		key = "Enter"
	case "tab":
		key = "Tab"
	case "left":
		key = "Left"
	case "right":
		key = "Right"
	case "up":
		key = "Up"
	case "down":
		key = "Down"
	case "home":
		key = "Home"
	case "end":
		key = "End"
	case "delete":
		key = "Delete"
	case "insert":
		key = "Insert"
	case "pageup":
		key = "PageUp"
	case "pagedown":
		key = "PageDown"
	default:
		if tmuxFKey.MatchString(key) {
			key = strings.ToUpper(key)
		}
	}
	parts = append(parts, key)
	return strings.Join(parts, " "), true
}

// ParseZellijChord parses a Zellij KDL bind key string (e.g. "Ctrl s", "Alt Shift h", "PageUp", "x").
func ParseZellijChord(raw string) (Chord, bool) {
	if raw == " " {
		return Chord{Key: "space"}, true
	}
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return Chord{}, false
	}
	var c Chord
	for _, mod := range fields[:len(fields)-1] {
		switch strings.ToLower(mod) {
		case "ctrl":
			c.Ctrl = true
		case "alt":
			c.Alt = true
		case "shift":
			c.Shift = true
		case "super":
			c.Super = true
		default:
			return Chord{}, false
		}
	}
	key, impliedShift, ok := normalizeKeyToken(fields[len(fields)-1])
	if !ok {
		return Chord{}, false
	}
	if impliedShift {
		c.Shift = true
	}
	c.Key = key
	return c, true
}

// actionTarget maps a canonical action string (History's Action field) to each
// destination multiplexer's native action identifier.
type actionTarget struct {
	tmux    string // tmux bind-key command body
	tui     string // Herdr TUI [keys] field name
	desktop string // Herdr Desktop keys.json action string
	zellij  string // Zellij KDL action body (without SwitchToMode "Normal")
	repeat  bool   // repeatable navigation/resize action allowed with tmux -r
}

var canonicalActions = map[string]actionTarget{
	"select-pane -L": {
		tmux: "select-pane -L", tui: "focus_pane_left", desktop: "pane.go:left", zellij: `MoveFocus "Left"`, repeat: true,
	},
	"select-pane -D": {
		tmux: "select-pane -D", tui: "focus_pane_down", desktop: "pane.go:down", zellij: `MoveFocus "Down"`, repeat: true,
	},
	"select-pane -U": {
		tmux: "select-pane -U", tui: "focus_pane_up", desktop: "pane.go:up", zellij: `MoveFocus "Up"`, repeat: true,
	},
	"select-pane -R": {
		tmux: "select-pane -R", tui: "focus_pane_right", desktop: "pane.go:right", zellij: `MoveFocus "Right"`, repeat: true,
	},
	"resize-pane -L": {
		tmux: "resize-pane -L 5", tui: "resize_pane_left", desktop: "pane.resize:left", zellij: `Resize "Increase Left"`, repeat: true,
	},
	"resize-pane -D": {
		tmux: "resize-pane -D 5", tui: "resize_pane_down", desktop: "pane.resize:down", zellij: `Resize "Increase Down"`, repeat: true,
	},
	"resize-pane -U": {
		tmux: "resize-pane -U 5", tui: "resize_pane_up", desktop: "pane.resize:up", zellij: `Resize "Increase Up"`, repeat: true,
	},
	"resize-pane -R": {
		tmux: "resize-pane -R 5", tui: "resize_pane_right", desktop: "pane.resize:right", zellij: `Resize "Increase Right"`, repeat: true,
	},
	"session tree": {
		tmux: "choose-tree -Zs", tui: "workspace_picker", desktop: "", zellij: `LaunchOrFocusPlugin "session-manager" { floating true; move_to_focused_tab true; }`,
	},
	"window tree": {
		tmux: "choose-tree -Zw", tui: "workspace_picker", desktop: "", zellij: `LaunchOrFocusPlugin "session-manager" { floating true; move_to_focused_tab true; }`,
	},
	"previous-window": {
		tmux: "previous-window", tui: "previous_tab", desktop: "tab.prev", zellij: "GoToPreviousTab", repeat: true,
	},
	"next-window": {
		tmux: "next-window", tui: "next_tab", desktop: "tab.next", zellij: "GoToNextTab", repeat: true,
	},
	"last-window": {
		tmux: "last-window", tui: "", desktop: "", zellij: "ToggleTab",
	},
	"new-window": {
		tmux: `new-window -c "#{pane_current_path}"`, tui: "new_tab", desktop: "tab.new", zellij: "NewTab",
	},
	"new-session": {
		tmux: "new-session", tui: "new_workspace", desktop: "space.new", zellij: "",
	},
	"switch-client -n": {
		tmux: "switch-client -n", tui: "next_workspace", desktop: "space.next", zellij: "", repeat: true,
	},
	"switch-client -p": {
		tmux: "switch-client -p", tui: "previous_workspace", desktop: "space.prev", zellij: "", repeat: true,
	},
	`split-window -h -c "#{pane_current_path}"`: {
		tmux: `split-window -h -c "#{pane_current_path}"`, tui: "split_vertical", desktop: "pane.split:right", zellij: `NewPane "Right"`,
	},
	`split-window -v -c "#{pane_current_path}"`: {
		tmux: `split-window -v -c "#{pane_current_path}"`, tui: "split_horizontal", desktop: "pane.split:down", zellij: `NewPane "Down"`,
	},
	"split-window -h": {
		tmux: "split-window -h", tui: "split_vertical", desktop: "pane.split:right", zellij: `NewPane "Right"`,
	},
	"split-window": {
		tmux: "split-window -v", tui: "split_horizontal", desktop: "pane.split:down", zellij: `NewPane "Down"`,
	},
	"resize-pane -Z": {
		tmux: "resize-pane -Z", tui: "zoom", desktop: "pane.zoom", zellij: "ToggleFocusFullscreen",
	},
	"last-pane": {
		tmux: "last-pane", tui: "last_pane", desktop: "", zellij: "",
	},
	"select-pane -t :.+": {
		tmux: "select-pane -t :.+", tui: "cycle_pane_next", desktop: "", zellij: "FocusNextPane", repeat: true,
	},
	"detach-client": {
		tmux: "detach-client", tui: "detach", desktop: "", zellij: "Detach",
	},
	"kill-pane": {
		tmux: "kill-pane", tui: "close_pane", desktop: "pane.close", zellij: "CloseFocus",
	},
	"kill-window": {
		tmux: "kill-window", tui: "close_tab", desktop: "tab.close", zellij: "CloseTab",
	},
	"rename-window": {
		tmux: `command-prompt -I "#W" "rename-window -- '%%'"`, tui: "rename_tab", desktop: "tab.rename", zellij: `SwitchToMode "RenameTab"; TabNameInput 0`,
	},
	"rename-session": {
		tmux: `command-prompt -I "#S" "rename-session -- '%%'"`, tui: "rename_workspace", desktop: "space.rename", zellij: "",
	},
	"copy-mode": {
		tmux: "copy-mode", tui: "copy_mode", desktop: "", zellij: `SwitchToMode "Scroll"`,
	},
}

// Reverse lookup maps for importing from Herdr TUI, Herdr Desktop, and Zellij.
var herdrToCanonical = map[string]string{
	"focus_pane_left":    "select-pane -L",
	"focus_pane_down":    "select-pane -D",
	"focus_pane_up":      "select-pane -U",
	"focus_pane_right":   "select-pane -R",
	"resize_pane_left":   "resize-pane -L",
	"resize_pane_down":   "resize-pane -D",
	"resize_pane_up":     "resize-pane -U",
	"resize_pane_right":  "resize-pane -R",
	"workspace_picker":   "session tree",
	"previous_tab":       "previous-window",
	"next_tab":           "next-window",
	"new_tab":            "new-window",
	"new_workspace":      "new-session",
	"next_workspace":     "switch-client -n",
	"previous_workspace": "switch-client -p",
	"split_vertical":     `split-window -h -c "#{pane_current_path}"`,
	"split_horizontal":   `split-window -v -c "#{pane_current_path}"`,
	"zoom":               "resize-pane -Z",
	"last_pane":          "last-pane",
	"cycle_pane_next":    "select-pane -t :.+",
	"detach":             "detach-client",
	"close_pane":         "kill-pane",
	"close_tab":          "kill-window",
	"rename_tab":         "rename-window",
	"rename_workspace":   "rename-session",
	"copy_mode":          "copy-mode",
}

var desktopToCanonical = map[string]string{
	"pane.go:left":      "select-pane -L",
	"pane.go:down":      "select-pane -D",
	"pane.go:up":        "select-pane -U",
	"pane.go:right":     "select-pane -R",
	"pane.resize:left":  "resize-pane -L",
	"pane.resize:down":  "resize-pane -D",
	"pane.resize:up":    "resize-pane -U",
	"pane.resize:right": "resize-pane -R",
	"tab.prev":          "previous-window",
	"tab.next":          "next-window",
	"tab.new":           "new-window",
	"tab.close":         "kill-window",
	"tab.rename":        "rename-window",
	"space.new":         "new-session",
	"space.next":        "switch-client -n",
	"space.prev":        "switch-client -p",
	"space.rename":      "rename-session",
	"pane.split:right":  "split-window -h",
	"pane.split:down":   "split-window",
	"pane.zoom":         "resize-pane -Z",
	"pane.close":        "kill-pane",
}

func selectWindowIndex(action string) (int, bool) {
	var tail string
	var ok bool
	if tail, ok = strings.CutPrefix(action, "select-window -t :="); !ok {
		tail, ok = strings.CutPrefix(action, "select-window -t :")
	}
	if !ok || len(tail) != 1 || tail[0] < '1' || tail[0] > '9' {
		return 0, false
	}
	n, err := strconv.Atoi(tail)
	return n, err == nil
}

// allSupportedMuxes is the canonical list of multiplexers supported for
// bidirectional keybinding import/export.
var allSupportedMuxes = []string{"tmux", "herdr", "herdr-app", "zellij"}

func SourceSupported(source string) bool {
	return slices.Contains(allSupportedMuxes, source)
}

func TargetSupported(target string) bool {
	return slices.Contains(allSupportedMuxes, target)
}

func targetActionFor(target string, spec actionTarget) string {
	switch target {
	case "tmux":
		return spec.tmux
	case "herdr":
		return spec.tui
	case "herdr-app":
		return spec.desktop
	case "zellij":
		return spec.zellij
	default:
		return ""
	}
}

// formatPrefixForTarget converts a canonical tmux-format prefix string (e.g.
// "C-s") into the destination mux's display form.
func formatPrefixForTarget(target, prefix string) string {
	c, ok := ParseTmuxChord(prefix)
	if !ok {
		return prefix
	}
	switch target {
	case "herdr":
		if s, ok := FormatHerdrChord(c); ok {
			return s
		}
	case "herdr-app":
		if s, ok := FormatDesktopChord(c); ok {
			return s
		}
	case "zellij":
		if s, ok := FormatZellijChord(c); ok {
			return s
		}
	case "tmux":
		if s, ok := FormatTmuxChord(c); ok {
			return s
		}
	}
	return prefix
}

func formatBindingError(source, target string, err error) error {
	return fmt.Errorf("%s -> %s: %w", source, target, err)
}
