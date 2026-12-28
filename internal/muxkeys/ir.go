package muxkeys

import (
	"os"
	"path/filepath"
	"regexp"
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

var canonicalNamedKeys = map[string]bool{
	"minus": true, "plus": true, "comma": true, "space": true, "backspace": true,
	"esc": true, "enter": true, "tab": true, "left": true, "right": true,
	"up": true, "down": true, "home": true, "end": true, "delete": true,
	"insert": true, "pageup": true, "pagedown": true,
}

var canonicalKeyAliases = map[string]string{
	"-": "minus", "+": "plus", ",": "comma", " ": "space",
	"backslash": "\\", "bspace": "backspace", "escape": "esc",
	"return": "enter", "ret": "enter", "dc": "delete", "del": "delete",
	"ic": "insert", "ins": "insert",
	"ppage": "pageup", "pgup": "pageup", "page_up": "pageup",
	"npage": "pagedown", "pgdn": "pagedown", "page_down": "pagedown",
	"kpenter": "enter", "kpplus": "plus", "kpminus": "minus",
	"kpslash": "/", "kpstar": "*", "kpperiod": ".",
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
	if canonicalNamedKeys[lower] {
		return lower, false, true
	}
	if mapped, found := canonicalKeyAliases[lower]; found {
		return mapped, false, true
	}
	if rest, ok := strings.CutPrefix(lower, "kp"); ok && len(rest) == 1 && rest[0] >= '0' && rest[0] <= '9' {
		return rest, false, true
	}
	if canonicalFKey.MatchString(lower) {
		return lower, false, true
	}
	return "", false, false
}

func finishChord(c Chord, rawKey string) (Chord, bool) {
	key, impliedShift, ok := normalizeKeyToken(rawKey)
	if !ok {
		return Chord{}, false
	}
	if impliedShift {
		c.Shift = true
	}
	c.Key = key
	return c, true
}

func splitDelimitedTokens(s string, sep byte) []string {
	sepStr := string(sep)
	if s == sepStr {
		return []string{sepStr}
	}
	if double := sepStr + sepStr; strings.HasSuffix(s, double) {
		return append(strings.Split(strings.TrimSuffix(s, double), sepStr), sepStr)
	}
	return strings.Split(s, sepStr)
}

func parseChordTokens(tokens []string, mods map[string]byte) (Chord, bool) {
	if len(tokens) == 0 {
		return Chord{}, false
	}
	var c Chord
	for _, mod := range tokens[:len(tokens)-1] {
		switch mods[strings.ToLower(mod)] {
		case 'C':
			c.Ctrl = true
		case 'A':
			c.Alt = true
		case 'S':
			c.Shift = true
		case 'M':
			c.Super = true
		default:
			return Chord{}, false
		}
	}
	return finishChord(c, tokens[len(tokens)-1])
}

var (
	herdrMods = map[string]byte{
		"ctrl": 'C', "control": 'C', "alt": 'A', "meta": 'A', "opt": 'A', "option": 'A',
		"shift": 'S', "super": 'M', "cmd": 'M', "command": 'M', "meta_super": 'M',
	}
	desktopMods = map[string]byte{
		"ctrl": 'C', "control": 'C', "alt": 'A', "opt": 'A', "option": 'A',
		"shift": 'S', "cmd": 'M', "command": 'M', "super": 'M', "meta": 'M',
	}
	zellijMods = map[string]byte{"ctrl": 'C', "alt": 'A', "shift": 'S', "super": 'M'}

	titleKeyNames = map[string]string{
		"minus": "-", "plus": "+", "comma": ",", "space": "Space",
		"enter": "Enter", "tab": "Tab", "left": "Left", "right": "Right",
		"up": "Up", "down": "Down", "home": "Home", "end": "End",
		"pageup": "PageUp", "pagedown": "PageDown",
	}
	tmuxKeyNames    = map[string]string{"backspace": "BSpace", "esc": "Escape", "delete": "DC", "insert": "IC"}
	zellijKeyNames  = map[string]string{"backspace": "Backspace", "esc": "Esc", "delete": "Delete", "insert": "Insert"}
	desktopKeyNames = map[string]string{"minus": "-", "plus": "+", "comma": ",", "esc": "escape"}
)

func formatTitleKey(key string, overrides map[string]string) string {
	if name, ok := overrides[key]; ok {
		return name
	}
	if name, ok := titleKeyNames[key]; ok {
		return name
	}
	if tmuxFKey.MatchString(key) {
		return strings.ToUpper(key)
	}
	return key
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
	return finishChord(c, s)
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
	if len(key) == 1 && key[0] >= 'a' && key[0] <= 'z' && c.Shift && !c.Ctrl && !c.Alt {
		key = strings.ToUpper(key)
	} else if c.Shift {
		b.WriteString("S-")
	}
	b.WriteString(formatTitleKey(key, tmuxKeyNames))
	return b.String(), true
}

// FormatHerdrChord formats a canonical Chord in Herdr TUI syntax (ctrl+alt+shift+key).
func FormatHerdrChord(c Chord) (string, bool) {
	// Stock Herdr rejects these named keys even with a modifier or prefix.
	// Filter the individual gesture before merging it with valid alternatives.
	switch c.Key {
	case "pageup", "pagedown", "home", "end", "insert", "delete":
		return "", false
	}
	return formatPlusChord(c)
}

func formatPlusChord(c Chord) (string, bool) {
	if !c.Valid() || c.Super {
		return "", false
	}
	return joinChordParts(c, false, "+", c.Key), true
}

func joinChordParts(c Chord, includeSuper bool, sep, key string) string {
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
	if includeSuper && c.Super {
		parts = append(parts, "cmd")
	}
	parts = append(parts, key)
	return strings.Join(parts, sep)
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
	c, ok = parseChordTokens(splitDelimitedTokens(s, '+'), herdrMods)
	if !ok {
		return false, Chord{}, false
	}
	return prefixed, c, true
}

// FormatDesktopChord formats a canonical Chord in Herdr Desktop syntax (ctrl-alt-shift-key).
func FormatDesktopChord(c Chord) (string, bool) {
	if !c.Valid() {
		return "", false
	}
	key := c.Key
	if mapped, ok := desktopKeyNames[key]; ok {
		key = mapped
	}
	return joinChordParts(c, true, "-", key), true
}

// ParseDesktopChord parses a Herdr Desktop key sequence (e.g. "ctrl-s c", "ctrl--", "alt-1").
func ParseDesktopChord(raw string) ([]Chord, bool) {
	steps := strings.Fields(raw)
	if len(steps) == 0 {
		return nil, false
	}
	out := make([]Chord, 0, len(steps))
	for _, step := range steps {
		c, ok := parseChordTokens(splitDelimitedTokens(step, '-'), desktopMods)
		if !ok {
			return nil, false
		}
		out = append(out, c)
	}
	return out, true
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
	if len(key) == 1 && key[0] >= 'a' && key[0] <= 'z' && c.Shift && !c.Ctrl && !c.Alt && !c.Super {
		key = strings.ToUpper(key)
	} else if c.Shift {
		parts = append(parts, "Shift")
	}
	parts = append(parts, formatTitleKey(key, zellijKeyNames))
	return strings.Join(parts, " "), true
}

// ParseZellijChord parses a Zellij KDL bind key string (e.g. "Ctrl s", "Alt Shift h", "PageUp", "x").
func ParseZellijChord(raw string) (Chord, bool) {
	if raw == " " {
		return Chord{Key: "space"}, true
	}
	return parseChordTokens(strings.Fields(raw), zellijMods)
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
	"tmux command prompt": {tmux: "command-prompt"},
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

// Reverse lookup maps for importing from Herdr TUI and Herdr Desktop, derived
// from canonicalActions with explicit tie-breakers for shared native names.
var (
	herdrToCanonical   = map[string]string{}
	desktopToCanonical = map[string]string{}
)

func init() {
	for canonical, spec := range canonicalActions {
		if spec.tui != "" {
			herdrToCanonical[spec.tui] = canonical
		}
		if spec.desktop != "" {
			desktopToCanonical[spec.desktop] = canonical
		}
	}
	herdrToCanonical["workspace_picker"] = "session tree"
	herdrToCanonical["split_vertical"] = `split-window -h -c "#{pane_current_path}"`
	herdrToCanonical["split_horizontal"] = `split-window -v -c "#{pane_current_path}"`
	desktopToCanonical["pane.split:right"] = "split-window -h"
	desktopToCanonical["pane.split:down"] = "split-window"
}

type bindingCollector struct {
	source   string
	seen     map[[2]string]bool
	bindings []Binding
}

func (c *bindingCollector) add(table, key, action string, repeat bool) {
	k := [2]string{table, key}
	if c.seen[k] || action == "" {
		return
	}
	if c.seen == nil {
		c.seen = map[[2]string]bool{}
	}
	c.seen[k] = true
	c.bindings = append(c.bindings, Binding{
		Table:     table,
		Key:       key,
		Action:    action,
		Repeat:    repeat,
		Signature: digest(c.source + ":" + table + ":" + key + ":" + action),
	})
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

// allSupportedMuxes is the default built-in list of multiplexers supported for
// bidirectional keybinding import/export.
var allSupportedMuxes = []string{"tmux", "herdr", "herdr-app", "zellij", "tern", "rex"}

func SourceSupported(source string) bool {
	b, ok := LookupBackend(source)
	return ok && b.Read != nil
}

func TargetSupported(target string) bool {
	b, ok := LookupBackend(target)
	return ok && b.Apply != nil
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
	if b, ok := LookupBackend(target); ok && b.FormatChord != nil {
		if s, ok := b.FormatChord(c); ok {
			return s
		}
	}
	return prefix
}
