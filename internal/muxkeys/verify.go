package muxkeys

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/shell"
)

type Gesture struct {
	Binding         Binding
	Steps, Behavior string
	launcher        bool
}

func (g Gesture) Label(prefix string) string {
	if g.launcher {
		if prefix == "" {
			return "C-s a"
		}
		return prefix + " a"
	}
	return strings.TrimSpace(g.Binding.Label(prefix) + " " + g.Steps)
}

func (h History) gestures() []Gesture {
	var cases []Gesture
	launcher := false
	for _, b := range h.bindings() {
		add := func(steps, behavior string) {
			cases = append(cases, Gesture{Binding: b, Steps: steps, Behavior: behavior})
		}
		switch b.Action {
		case "which-key creation menu":
			add("s N", "Create and focus a new session")
			add("w c", "Create and focus a new window")
		case "session tree", "window tree":
			add("h/j/k/l Enter", "Navigate the sidebar and focus the selected window")
		case "tmux command prompt":
			add("new -s NAME Enter", "Create a named session")
			add("neww -n NAME Enter", "Create a named window")
			add("choose-tree Enter", "Open the session tree and select a window")
		default:
			add("", b.Action)
		}
		launcher = launcher || b.Table == "prefix" && b.Key == "a" && b.Action == "ax pick"
	}
	if !launcher {
		cases = append(cases, Gesture{Binding: Binding{Table: "prefix", Key: "a", Action: "ax pick"}, Behavior: "Open AgentSwitch", launcher: true})
	}
	return cases
}

func (h History) installable(target string) []Gesture {
	return slices.DeleteFunc(h.gestures(), func(g Gesture) bool {
		action, _ := mapping(target, h.Prefix, g.Binding)
		return !g.launcher && action == ""
	})
}

func (b Binding) opensMenu() bool {
	switch b.Action {
	case "which-key creation menu", "session tree", "window tree", "tmux command prompt":
		return true
	}
	return false
}

func resultKey(b Binding) string {
	return strings.Join([]string{b.Table, b.Key, b.Signature, b.Context}, "\x00")
}

type verification struct {
	Fingerprint string
	Passed      bool
}

type Trial struct {
	target, prefix string
	Gestures       []Gesture
	results        map[string]verification
	current        map[string]string
}

func gestureKey(g Gesture) string { return resultKey(g.Binding) + "\x00" + g.Steps }

func (t Trial) Result(g Gesture) string {
	creation := (t.target == "herdr-app" || t.target == "tern") && g.Binding.Action == "which-key creation menu" && (g.Steps == "s N" || g.Steps == "w c")
	if !g.launcher && !creation {
		if action, ok := mapping(t.target, t.prefix, g.Binding); !ok && !((t.target == "tern" || t.target == "rex") && action != "") {
			return "unsupported"
		}
	}
	key := gestureKey(g)
	v, confirmed := t.results[key]
	if t.current[key] == "" {
		return "not applied"
	}
	if !confirmed || v.Fingerprint != t.current[key] {
		return "untested"
	}
	if v.Passed {
		return "passed"
	}
	return "failed"
}

func (t Trial) Score(h History) string {
	complete := map[string]bool{}
	passed := 0
	for _, g := range t.Gestures {
		ok := t.Result(g) == "passed"
		if ok {
			passed++
		}
		if g.launcher {
			continue
		}
		key := resultKey(g.Binding)
		prev, seen := complete[key]
		complete[key] = ok && (!seen || prev)
	}
	bindings, uses, total, unknown := 0, 0, 0, 0
	for _, o := range h.Observed {
		total += o.Count
		if o.opensMenu() {
			unknown += o.Count
			continue
		}
		if complete[resultKey(o.Binding)] {
			bindings++
			uses += o.Count
		}
	}
	pct := func(a, b int) float64 {
		if b == 0 {
			return 0
		}
		return 100 * float64(a) / float64(b)
	}
	s := fmt.Sprintf("%d/%d gestures verified (%.1f%%), %d/%d observed bindings, %d/%d uses (%.1f%%)", passed, len(t.Gestures), pct(passed, len(t.Gestures)), bindings, len(h.Observed), uses, total, pct(uses, total))
	return menuUsage(s, unknown)
}

type targetConfig struct {
	path    string
	desktop struct{ Terminal map[string]json.RawMessage }
	tui     struct {
		Keys map[string]any
		UI   struct {
			Prompt bool `toml:"prompt_new_tab_name"`
		}
	}
	tern   ternConfig
	rex    rexConfig
	parsed History
}

func loadTarget(target string) (targetConfig, error) {
	var c targetConfig
	var err error
	switch target {
	case "rex":
		c.path, c.rex, err = loadRex()
		return c, err
	case "tern":
		c.path, err = ternPath()
	case "herdr":
		c.path, err = herdrPathErr()
	case "herdr-app":
		c.path, err = desktopPath()
	case "tmux":
		c.path, err = tmuxConfPath()
	case "zellij":
		c.path, err = zellijPath()
	default:
		return c, fmt.Errorf("unknown binding target %q", target)
	}
	if err != nil {
		return c, err
	}
	resolved, err := resolveSymlinkTarget(c.path)
	if err != nil {
		return c, err
	}
	c.path = resolved
	raw, err := os.ReadFile(c.path)
	if os.IsNotExist(err) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	switch target {
	case "tern":
		installed, e := ternPackage(c.path)
		if e != nil || !installed {
			return c, e
		}
		if _, body, ok := bytes.Cut(raw, []byte("\n")); ok && bytes.Equal(body, ternWindow) {
			c.tern, err = parseTern(raw)
		}
	case "herdr-app":
		err = json.Unmarshal(raw, &c.desktop)
		if err == nil && bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			err = errors.New("empty Desktop keymap")
		}
	case "herdr":
		c.tui.UI.Prompt = true
		_, err = toml.Decode(string(raw), &c.tui)
	case "tmux":
		c.parsed = parseTmuxConf(string(raw))
	case "zellij":
		c.parsed = parseZellijConfig(string(raw))
	}
	return c, err
}

// Resolve aliases once per keymap. Trials belong to the exact command Rex
// launches, not the spelling of the path used to run `ax bindings status`.
func (cfg rexConfig) trialCommand(exe string) string {
	stored, err := os.Stat(cfg.Command)
	if err != nil || !stored.Mode().IsRegular() {
		return ""
	}
	if cfg.Command != exe {
		current, err := os.Stat(exe)
		if err != nil || !os.SameFile(stored, current) {
			return ""
		}
	}
	return cfg.Command
}

func (c targetConfig) fingerprint(target, prefix string, g Gesture, exe string) (string, error) {
	if g.launcher && prefix == "" {
		prefix = "C-s"
	}
	b := g.Binding
	var identity any
	switch target {
	case "rex":
		key, action := rexBinding(prefix, g)
		if key == "" || exe == "" || c.rex.Command != exe || !sameValue(c.rex.Keys[key], action) {
			return "", nil
		}
		identity = []any{key, action, c.rex.Command, digest(rexLua)}
	case "tern":
		key, action := ternBinding(prefix, g)
		if key == "" || c.tern.Keys[key] != action || c.tern.Command != shell.QuotePosix(exe) {
			return "", nil
		}
		identity = []any{key, action, c.tern.Command, digest(string(ternWindow))}
	case "herdr-app":
		e, ok := desktopBinding(prefix, g, exe)
		if !ok {
			return "", nil
		}
		want, err := json.Marshal(e.value)
		if err != nil {
			return "", err
		}
		keys := c.desktop.Terminal
		if conflictingChord(keys, e.key) != "" {
			return "", nil
		}
		matched := sameJSON(keys[e.key], want)
		wantVerb := desktopAXVerb(e.value)
		if !matched && wantVerb != "" && len(keys[e.key]) > 0 {
			var gotVal any
			if json.Unmarshal(keys[e.key], &gotVal) == nil && desktopAXVerb(gotVal) == wantVerb {
				matched = true
			}
		}
		if !matched {
			return "", nil
		}
		normVal := e.value
		if wantVerb != "" {
			normVal = wantVerb
		}
		identity = []any{e.key, normVal}
	case "herdr":
		key, action, cmd, ok := herdrBinding(prefix, b, exe)
		if !ok {
			return "", nil
		}
		keys := c.tui.Keys
		if b.Table == "prefix" {
			p, _ := chord(prefix)
			prefixes, err := shortcuts(keys["prefix"])
			if err != nil {
				return "", err
			}
			if !slices.Contains(prefixes, p) {
				return "", nil
			}
		}
		found := false
		wantCmdVerb := ""
		if cmd != nil {
			wantCmdVerb = herdrCommandVerb(cmd)
		}
		for field, value := range keys {
			if field == "prefix" {
				continue
			}
			if field == "command" {
				commands, err := herdrCommands(value)
				if err != nil {
					return "", err
				}
				for _, v := range commands {
					if v["key"] != key {
						continue
					}
					sameCmd := cmd != nil && cmd["type"] == v["type"] && (cmd["command"] == v["command"] || (wantCmdVerb != "" && herdrCommandVerb(v) == wantCmdVerb))
					if !sameCmd || found {
						return "", nil
					}
					found = true
				}
			} else {
				ss, err := shortcuts(value)
				if err != nil {
					continue
				}
				if !slices.Contains(ss, key) {
					continue
				}
				if found || cmd != nil || field != action {
					return "", nil
				}
				found = true
			}
		}
		if !found || action == "new_tab" && c.tui.UI.Prompt {
			return "", nil
		}
		var normCmd any = cmd
		if wantCmdVerb != "" {
			normCmd = map[string]any{"key": key, "type": cmd["type"], "verb": wantCmdVerb}
		}
		identity = []any{key, action, normCmd}
		if action == "workspace_picker" {
			for _, field := range []string{"navigate_workspace_up", "navigate_workspace_down"} {
				if rawVal, explicit := keys[field]; explicit {
					values, err := shortcuts(rawVal)
					if err != nil || len(values) == 0 {
						return "", nil
					}
				}
			}
		}
	case "tmux", "zellij":
		wantAction, ok := mapping(target, prefix, b)
		if !ok && !g.launcher && wantAction == "" {
			return "", nil
		}
		if b.Table == "prefix" && prefix != "" {
			wantPC, okP := ParseTmuxChord(prefix)
			gotPC1, ok1 := ParseTmuxChord(c.parsed.Prefix)
			gotPC2, ok2 := ParseTmuxChord(c.parsed.Prefix2)
			if !okP || !((ok1 && gotPC1 == wantPC) || (ok2 && gotPC2 == wantPC)) {
				return "", nil
			}
		}
		wantKey, okK := parseBindingChord(b.Key)
		if !okK {
			return "", nil
		}
		matched := false
		for _, installed := range c.parsed.ConfiguredBindings {
			if installed.Table != b.Table {
				continue
			}
			gotKey, okGK := parseBindingChord(installed.Key)
			if !okGK || gotKey != wantKey {
				continue
			}
			if installed.Action == b.Action || targetActionMatches(target, prefix, installed, wantAction) {
				matched = true
				break
			}
		}
		if !matched {
			return "", nil
		}
		identity = []any{b.Table, wantKey, wantAction}
	default:
		return "", fmt.Errorf("unknown binding target %q", target)
	}
	revision := gestureRevision(b.Action)
	raw, err := json.Marshal([]any{target, g.Label(prefix), b, identity, g.Behavior, revision})
	if err != nil {
		return "", err
	}
	return digest(string(raw)), nil
}

func targetActionMatches(target, prefix string, installed Binding, wantAction string) bool {
	if wantAction == "" {
		return false
	}
	got, _ := mapping(target, prefix, installed)
	return got == wantAction
}

func gestureRevision(action string) string {
	switch {
	case action == "session tree" || action == "window tree":
		return "tree-v1"
	case action == "which-key creation menu":
		return "creation-v1"
	case action == "tmux command prompt":
		return "prompt-v1"
	case validNavigator(action):
		return "navigator-v1"
	default:
		return "native-v1"
	}
}

func trialState(target string, h History, exe string) (Trial, string, error) {
	t := Trial{target: target, prefix: h.Prefix, Gestures: h.gestures(), results: map[string]verification{}, current: map[string]string{}}
	if target == "rex" {
		gestures := t.Gestures[:0]
		for _, g := range t.Gestures {
			switch g.Binding.Action {
			case "session tree":
				g.Steps, g.Behavior = "", "Open the Rex session switcher"
			case "window tree":
				g.Steps, g.Behavior = "", "Open Rex Go to Anything"
			case "tmux command prompt":
				if g.Steps != "new -s NAME Enter" {
					continue
				}
				g.Steps, g.Behavior = "", "Open the Rex command palette"
			}
			gestures = append(gestures, g)
		}
		t.Gestures = gestures
	}
	if target == "tern" {
		for i, g := range t.Gestures {
			switch g.Binding.Action {
			case "session tree":
				t.Gestures[i].Steps = ""
				t.Gestures[i].Behavior = "Open the Tern session switcher"
			case "window tree":
				t.Gestures[i].Steps = ""
				t.Gestures[i].Behavior = "Open Tern tab peek"
			case "navigator C-j D", "navigator C-k U":
				t.Gestures[i].Behavior = "Enable Ctrl-J/K navigation in the AgentSwitch palette commands, then test pane focus"
			}
		}
	}
	cfg, err := loadTarget(target)
	if err != nil {
		return t, "", err
	}
	path := filepath.Join(historyDir(), target+"-"+digest(cfg.path)+".trials.json")
	if err := axdir.ReadJSON(path, &t.results); err != nil && !os.IsNotExist(err) {
		return t, path, err
	}
	if t.results == nil {
		return t, path, errors.New("empty binding trial file")
	}
	if target == "rex" {
		exe = cfg.rex.trialCommand(exe)
	}
	for _, g := range t.Gestures {
		f, err := cfg.fingerprint(target, h.Prefix, g, exe)
		if err != nil {
			return t, path, err
		}
		t.current[gestureKey(g)] = f
	}
	return t, path, nil
}

func TrialFor(target string, h History) (Trial, error) {
	exe, err := os.Executable()
	if err != nil {
		return Trial{}, err
	}
	t, _, err := trialState(target, h, exe)
	return t, err
}

func checkApplied(target string, h History, exe string) error {
	cfg, err := loadTarget(target)
	if err != nil {
		return err
	}
	if target == "rex" {
		exe = cfg.rex.trialCommand(exe)
	}
	for _, g := range h.installable(target) {
		f, err := cfg.fingerprint(target, h.Prefix, g, exe)
		if err != nil {
			return err
		}
		if f == "" {
			return fmt.Errorf("%s did not install %s", target, g.Label(h.Prefix))
		}
	}
	return nil
}

func ConfirmBehavior(target string, h History, g Gesture, pass bool) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return locked(filepath.Join(historyDir(), "trial.lock"), func() error {
		t, path, err := trialState(target, h, exe)
		if err != nil {
			return err
		}
		if t.Result(g) == "unsupported" {
			return fmt.Errorf("%s does not support %s", target, g.Label(h.Prefix))
		}
		if !slices.Contains(t.Gestures, g) || t.current[gestureKey(g)] == "" {
			return fmt.Errorf("apply %s in %s before testing", g.Label(h.Prefix), target)
		}
		key := gestureKey(g)
		t.results[key] = verification{Fingerprint: t.current[key], Passed: pass}
		return axdir.WriteJSON(path, t.results)
	})
}
