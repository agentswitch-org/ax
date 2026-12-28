package muxkeys

import (
	"strconv"
	"strings"
)

// Rex matches unshifted characters. These are the US-layout punctuation
// pairs used by tmux's default prefix bindings (notably % and double quote).
const rexShifted = "~!@#$%^&*()_+{}|:\"<>?"
const rexUnshifted = "`1234567890-=[]\\;',./"

func formatRexChord(c Chord) (string, bool) {
	if !c.Valid() {
		return "", false
	}
	switch c.Key {
	case "minus":
		c.Key = "-"
	case "comma":
		c.Key = ","
	case "plus":
		c.Key = "+"
	}
	if len(c.Key) == 1 {
		if i := strings.IndexByte(rexShifted, c.Key[0]); i >= 0 {
			c.Shift, c.Key = true, rexUnshifted[i:i+1]
		}
	}
	if c.Super {
		c.Super = false
		c.Key = "cmd+" + c.Key
	}
	return formatPlusChord(c)
}

func parseRexChord(raw string) (Chord, bool) {
	raw = strings.ToLower(raw)
	if strings.Contains(raw, ">") || strings.Contains(raw, "[") && strings.Contains(raw, "]") {
		return Chord{}, false
	}
	prefixed, c, ok := ParseHerdrChord(strings.ReplaceAll(raw, "meta+", "cmd+"))
	if !ok || prefixed {
		return Chord{}, false
	}
	if c.Shift {
		key := c.Key
		switch key {
		case "minus":
			key = "-"
		case "comma":
			key = ","
		}
		if len(key) == 1 {
			if i := strings.IndexByte(rexUnshifted, key[0]); i >= 0 {
				c.Key, _, _ = normalizeKeyToken(rexShifted[i : i+1])
				c.Shift = false
			}
		}
	}
	return c, true
}

// tmux's stock variants share a canonical action with simpler commands.
// Keep the shortcut, but don't claim Rex implements the extra behavior.
var rexTmuxLimits = map[string]string{
	digest("next-window -a"):                                        "next Rex tab, not just tabs with alerts",
	digest("previous-window -a"):                                    "previous Rex tab, not just tabs with alerts",
	digest("copy-mode -u"):                                          "enters Rex copy mode without paging up",
	digest(`confirm-before -p "kill-pane #P? (y/n)" kill-pane`):     "Rex closes the pane without tmux's confirmation prompt",
	digest(`confirm-before -p "kill-window #W? (y/n)" kill-window`): "Rex closes the tab without tmux's confirmation prompt",
}

var rexActions = map[string]string{
	"ax pick": "ax_pick", "ax new": "ax_new",
	"last-pane": "focus_history.reverse", "rename-pane": "pane.rename",
	"break-pane": "pane.move_to_new_tab", "new-pane": "pane.new_floating", "send-prefix": "pane.send_key",
	"new-window": "client.tab.new", "kill-window": "client.tab.close", "rename-window": "client.tab.rename",
	"next-window": "client.tab.next", "previous-window": "client.tab.previous",
	"new-session": "session.new", "rename-session": "session.rename",
	"switch-client -n": "session.next", "switch-client -p": "session.previous",
	"session tree": "session.switch", "window tree": "pane.go_to", "tmux command prompt": "client.palette.toggle",
	"select-pane -t :.+": "pane.focus_next", "resize-pane -Z": "pane.zoom", "kill-pane": "pane.close", "copy-mode": "pane.copy_mode.enter",
}

// Keep the canonical action and repeat flag alongside native arguments: Rex
// reports anonymous Lua callbacks as client.key.forward, not their behavior.
type rexShortcut struct {
	Action string         `json:"action"`
	Args   map[string]any `json:"args,omitempty"`
	IR     string         `json:"ir,omitempty"`
	Repeat bool           `json:"repeatable,omitempty"`
}

func rexAction(action string) rexShortcut {
	r := rexShortcut{Action: rexActions[action], IR: action}
	if validNavigator(action) {
		parts := strings.Fields(action)
		r.Action = "ax_navigate"
		r.Args = map[string]any{"direction": strings.TrimPrefix(canonicalActions["select-pane -"+parts[2]].tui, "focus_pane_")}
	} else if index, ok := selectWindowIndex(action); ok {
		r.Action, r.Args = "client.tab.goto", map[string]any{"index": index}
	} else if spec, ok := canonicalActions[action]; ok {
		if direction, ok := strings.CutPrefix(spec.tui, "focus_pane_"); ok {
			r.Action, r.Args = "pane.focus", map[string]any{"direction": direction}
		} else if direction, ok := strings.CutPrefix(spec.tui, "resize_pane_"); ok {
			r.Action, r.Args = "pane.resize", map[string]any{"direction": direction}
		} else if direction, ok := strings.CutPrefix(spec.desktop, "pane.split:"); ok {
			r.Action, r.Args = "pane.split", map[string]any{"direction": direction}
		}
	}
	return r
}

func rexCanonical(r rexShortcut) string {
	if r.IR != "" {
		return r.IR
	}
	if len(r.Args) == 0 {
		for action, native := range rexActions {
			if native == r.Action && !strings.HasPrefix(action, "ax ") {
				return action
			}
		}
		if dir, ok := strings.CutPrefix(r.Action, "pane.focus."); ok {
			return herdrToCanonical["focus_pane_"+dir]
		}
		if dir, ok := strings.CutPrefix(r.Action, "pane.split."); ok {
			return desktopToCanonical["pane.split:"+dir]
		}
	}
	dir, _ := r.Args["direction"].(string)
	switch r.Action {
	case "pane.focus":
		return herdrToCanonical["focus_pane_"+dir]
	case "pane.resize":
		return herdrToCanonical["resize_pane_"+dir]
	case "pane.split":
		return desktopToCanonical["pane.split:"+dir]
	case "client.tab.goto":
		if n, ok := r.Args["index"].(float64); ok && n >= 1 && n <= 9 && n == float64(int(n)) {
			return "select-window -t :=" + strconv.Itoa(int(n))
		}
	}
	return ""
}

func rexBinding(prefix string, g Gesture) (string, rexShortcut) {
	b := g.Binding
	c, ok := parseBindingChord(b.Key)
	if !ok || b.Table != "root" && b.Table != "prefix" {
		return "", rexShortcut{}
	}
	key, _ := formatRexChord(c)
	if b.Table == "prefix" {
		p, ok := ParseTmuxChord(prefix)
		if !ok || c == p || b.Key == "a" && b.Action != "ax pick" {
			return "", rexShortcut{}
		}
		first, _ := formatRexChord(p)
		key = first + ">" + key
	}
	if b.Action == "which-key creation menu" {
		switch g.Steps {
		case "s N":
			return key + ">s>shift+n", rexAction("new-session")
		case "w c":
			return key + ">w>c", rexAction("new-window")
		}
	}
	r := rexAction(b.Action)
	r.Repeat = b.Repeat
	if b.Action == "send-prefix" {
		p, ok := ParseTmuxChord(prefix)
		if !ok {
			return "", rexShortcut{}
		}
		first, _ := formatRexChord(p)
		r.Args = map[string]any{"key": first}
	}
	if r.Action == "pane.resize" && c.Ctrl && !c.Alt {
		r.Args["amount"] = 1
	}
	return key, r
}
