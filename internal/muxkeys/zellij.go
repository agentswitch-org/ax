package muxkeys

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	zellijBlockStart = "// >>> ax-managed-bindings (do not edit between markers)"
	zellijBlockEnd   = "// <<< ax-managed-bindings"
)

func zellijPath() (string, error) {
	if p := os.Getenv("ZELLIJ_CONFIG_FILE"); p != "" {
		return p, nil
	}
	if dir := os.Getenv("ZELLIJ_CONFIG_DIR"); dir != "" {
		return filepath.Join(dir, "config.kdl"), nil
	}
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "zellij", "config.kdl"), nil
}

func kdlQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\r", `\r`, "\t", `\t`).Replace(s) + `"`
}

func zellijActionFor(b Binding, exe string) (string, bool) {
	switch b.Action {
	case "ax pick":
		return fmt.Sprintf(`Run %s "pick" { floating true; close_on_exit true; }`, kdlQuote(exe)), true
	case "ax new":
		return fmt.Sprintf(`Run %s "new" { floating true; close_on_exit true; }`, kdlQuote(exe)), true
	}
	if n, ok := selectWindowIndex(b.Action); ok {
		return fmt.Sprintf("GoToTab %d", n), true
	}
	if spec, ok := canonicalActions[b.Action]; ok && spec.zellij != "" {
		return spec.zellij, true
	}
	return "", false
}

// zellijDefaultModeTrigger maps a canonical Zellij chord to the stock Zellij
// mode block that owns it by default, so we can emit a targeted `unbind` before
// reassigning that chord as the user's tmux-style prefix.
var zellijDefaultModeTriggers = map[string]string{
	"Ctrl b": `shared_except "tmux" "locked"`,
	"Ctrl g": `shared_except "locked"`,
	"Ctrl h": `shared_except "move" "locked"`,
	"Ctrl n": `shared_except "resize" "locked"`,
	"Ctrl o": `shared_except "session" "locked"`,
	"Ctrl p": `shared_except "pane" "locked"`,
	"Ctrl s": `shared_except "scroll" "locked"`,
	"Ctrl t": `shared_except "tab" "locked"`,
}

func renderZellijBlock(h History, launcherOnly bool, exe string) (string, error) {
	prefix := h.Prefix
	if prefix == "" {
		prefix = "C-s"
	}
	prefixChord, ok := ParseTmuxChord(prefix)
	if !ok {
		return "", fmt.Errorf("unsupported source prefix %q for Zellij", prefix)
	}
	zPrefix, ok := FormatZellijChord(prefixChord)
	if !ok {
		return "", fmt.Errorf("unsupported Zellij prefix %q", prefix)
	}

	prefixes := []string{zPrefix}
	if h.Prefix2 != "" && h.Prefix2 != "None" {
		if c2, ok := ParseTmuxChord(h.Prefix2); ok {
			if z2, ok := FormatZellijChord(c2); ok && !slices.Contains(prefixes, z2) {
				prefixes = append(prefixes, z2)
			}
		}
	}

	var tmuxLines []string
	var rootLines []string
	seenTmux := map[string]bool{}
	seenRoot := map[string]bool{}

	addTmux := func(key, body string, stayInMode bool) {
		if seenTmux[key] {
			return
		}
		seenTmux[key] = true
		if !stayInMode && !strings.Contains(body, "SwitchToMode") && body != "Detach" {
			body += `; SwitchToMode "Normal"`
		}
		tmuxLines = append(tmuxLines, fmt.Sprintf("        bind %s { %s; }", kdlQuote(key), body))
	}
	addRoot := func(key, body string) {
		if seenRoot[key] {
			return
		}
		seenRoot[key] = true
		rootLines = append(rootLines, fmt.Sprintf("        bind %s { %s; }", kdlQuote(key), body))
	}

	// AX launcher on prefix + a (unless source explicitly mapped ax pick elsewhere).
	hasPick := false
	if !launcherOnly {
		for _, g := range h.installable("zellij") {
			if g.launcher {
				continue
			}
			b := g.Binding
			if b.Action == "ax pick" {
				hasPick = true
			}
			c, ok := ParseTmuxChord(b.Key)
			if !ok {
				continue
			}
			zKey, ok := FormatZellijChord(c)
			if !ok {
				continue
			}
			body, ok := zellijActionFor(b, exe)
			if !ok {
				continue
			}
			switch b.Table {
			case "prefix":
				addTmux(zKey, body, b.Repeat)
			case "root":
				addRoot(zKey, body)
			}
		}
	}
	if !hasPick {
		pickBody, _ := zellijActionFor(Binding{Action: "ax pick"}, exe)
		addTmux("a", pickBody, false)
	}

	var out strings.Builder
	out.WriteString(zellijBlockStart + "\n")
	out.WriteString("keybinds {\n")

	// Unbind conflicting stock Zellij mode triggers for chosen prefix(es).
	unbindBySection := map[string][]string{}
	for _, p := range prefixes {
		if sec, exists := zellijDefaultModeTriggers[p]; exists && sec != `shared_except "tmux" "locked"` {
			unbindBySection[sec] = append(unbindBySection[sec], p)
		}
	}
	sections := make([]string, 0, len(unbindBySection))
	for sec := range unbindBySection {
		sections = append(sections, sec)
	}
	slices.Sort(sections)
	for _, sec := range sections {
		out.WriteString("    " + sec + " {\n")
		for _, p := range unbindBySection[sec] {
			fmt.Fprintf(&out, "        unbind %s\n", kdlQuote(p))
		}
		out.WriteString("    }\n")
	}

	// Bind prefix(es) to enter Zellij's native tmux mode.
	out.WriteString(`    shared_except "tmux" "locked" {` + "\n")
	for _, p := range prefixes {
		fmt.Fprintf(&out, "        bind %s { SwitchToMode \"Tmux\"; }\n", kdlQuote(p))
	}
	out.WriteString("    }\n")

	if len(tmuxLines) > 0 {
		out.WriteString("    tmux {\n")
		for _, line := range tmuxLines {
			out.WriteString(line + "\n")
		}
		out.WriteString("    }\n")
	}
	if len(rootLines) > 0 {
		out.WriteString(`    shared_except "locked" {` + "\n")
		for _, line := range rootLines {
			out.WriteString(line + "\n")
		}
		out.WriteString("    }\n")
	}
	out.WriteString("}\n")
	out.WriteString(zellijBlockEnd + "\n")
	return out.String(), nil
}

func replaceManagedBlock(raw []byte, startMarker, endMarker, block string) ([]byte, error) {
	text := string(raw)
	start := strings.Index(text, startMarker)
	end := strings.Index(text, endMarker)
	if (start >= 0) != (end >= 0) || (start >= 0 && end < start) {
		return nil, errors.New("incomplete AgentSwitch managed bindings block; fix or remove the markers before reapplying")
	}
	if start >= 0 {
		afterEnd := end + len(endMarker)
		if afterEnd < len(text) && text[afterEnd] == '\r' {
			afterEnd++
		}
		if afterEnd < len(text) && text[afterEnd] == '\n' {
			afterEnd++
		}
		return []byte(text[:start] + block + text[afterEnd:]), nil
	}
	var out bytes.Buffer
	out.Write(raw)
	if len(raw) > 0 && raw[len(raw)-1] != '\n' {
		out.WriteByte('\n')
	}
	if len(raw) > 0 {
		out.WriteByte('\n')
	}
	out.WriteString(block)
	return out.Bytes(), nil
}

func ApplyZellij(h History, launcherOnly bool) error {
	path, err := zellijPath()
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	var validate func([]byte) error
	if _, err := exec.LookPath("zellij"); err == nil {
		validate = func(next []byte) error {
			f, err := os.CreateTemp(filepath.Dir(path), ".ax-zellij-check-*.kdl")
			if err != nil {
				return err
			}
			defer os.Remove(f.Name())
			_, werr := f.Write(next)
			if err := errors.Join(werr, f.Close()); err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "zellij", "--config", f.Name(), "setup", "--check")
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("Zellij config check: %w: %s", err, strings.TrimSpace(string(out)))
			}
			return nil
		}
	}
	render := func(raw []byte, old ownership) ([]byte, ownership, error) {
		block, err := renderZellijBlock(h, launcherOnly, exe)
		if err != nil {
			return nil, nil, err
		}
		next, err := replaceManagedBlock(raw, zellijBlockStart, zellijBlockEnd, block)
		if err != nil {
			return nil, nil, err
		}
		owned := ownership{"zellij_block": ownedValue{Before: nil, After: digest(block)}}
		return next, owned, nil
	}
	check := func() error { return checkApplied("zellij", h, exe) }
	return updateKeymap(path, true, render, validate, nil, check)
}

// ReadZellij reads configured keybindings from Zellij's config.kdl into a
// canonical History suitable for applying to tmux, Herdr TUI, or Herdr Desktop.
func ReadZellij() (History, error) {
	path, err := zellijPath()
	if err != nil {
		return History{}, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return History{}, err
	}
	return parseZellijConfig(string(raw)), nil
}

var (
	zellijBindRe       = regexp.MustCompile(`^\s*bind\s+((?:"(?:\\.|[^"\\])*"\s*)+)\{(.*)\}\s*$`)
	zellijQuotedRe     = regexp.MustCompile(`"((?:\\.|[^"\\])*)"`)
	zellijGoToTabRe    = regexp.MustCompile(`\bGoToTab\s+([1-9])\b`)
	zellijModeSwitchRe = regexp.MustCompile(`\bSwitchToMode\s+"([^"]+)"`)
	zellijMoveFocusRe  = regexp.MustCompile(`\bMoveFocus(?:OrTab)?\s+"(Left|Right|Up|Down)"`)
	zellijNewPaneRe    = regexp.MustCompile(`\bNewPane(?:\s+"(Right|Down)")?`)
	zellijResizeRe     = regexp.MustCompile(`\bResize\s+"(?:Increase\s+)?(Left|Right|Up|Down)"`)
)

func unescapeKDL(s string) string {
	return strings.NewReplacer(`\"`, `"`, `\\`, `\`, `\n`, "\n", `\r`, "\r", `\t`, "\t").Replace(s)
}

func parseZellijConfig(raw string) History {
	h := History{Source: "zellij", Prefix: "C-b"}
	// Flatten multi-line bind blocks and strip // line comments outside quotes.
	cleaned := stripKDLComments(raw)

	// Walk brace-delimited sections inside keybinds { ... }.
	inKeybinds := false
	keybindsDepth := 0
	depth := 0
	currentSection := ""
	sectionDepth := 0

	var stmt strings.Builder
	var bindings []Binding
	seen := map[string]bool{}
	prefixes := []string{}

	addBinding := func(table, key, action string, repeat bool) {
		k := table + "\x00" + key
		if seen[k] || action == "" {
			return
		}
		seen[k] = true
		b := Binding{Table: table, Key: key, Action: action, Repeat: repeat, Signature: digest("zellij:" + table + ":" + key + ":" + action)}
		bindings = append(bindings, b)
	}

	flushBind := func(section, line string) {
		m := zellijBindRe.FindStringSubmatch(line)
		if m == nil {
			return
		}
		keyMatches := zellijQuotedRe.FindAllStringSubmatch(m[1], -1)
		body := strings.TrimSpace(m[2])
		if len(keyMatches) == 0 || body == "" {
			return
		}
		if sm := zellijModeSwitchRe.FindStringSubmatch(body); sm != nil && strings.EqualFold(sm[1], "Tmux") {
			if strings.Contains(section, "shared_except") || section == "normal" {
				for _, km := range keyMatches {
					if c, ok := ParseZellijChord(unescapeKDL(km[1])); ok {
						if tk, ok := FormatTmuxChord(c); ok && !slices.Contains(prefixes, tk) {
							prefixes = append(prefixes, tk)
						}
					}
				}
			}
			return
		}
		table := ""
		switch {
		case section == "tmux":
			table = "prefix"
		case section == "normal" || section == `shared_except "locked"` || section == "shared":
			table = "root"
		default:
			return
		}
		action := zellijBodyToCanonical(body)
		if action == "" {
			return
		}
		repeat := table == "prefix" && !strings.Contains(body, `SwitchToMode "Normal"`) && canonicalActions[action].repeat
		for _, km := range keyMatches {
			c, ok := ParseZellijChord(unescapeKDL(km[1]))
			if !ok {
				continue
			}
			tk, ok := FormatTmuxChord(c)
			if !ok {
				continue
			}
			if table == "root" && !c.Ctrl && !c.Alt && !c.Super && len(c.Key) == 1 {
				continue
			}
			addBinding(table, tk, action, repeat)
		}
	}

	// Tokenize line-by-line tracking braces and multi-line bind { ... } statements.
	inBind := false
	bindDepth := 0
	for _, rawLine := range strings.Split(cleaned, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if inBind {
			stmt.WriteByte(' ')
			stmt.WriteString(line)
			bindDepth += kdlBraceDelta(line)
			if bindDepth <= 0 {
				flushBind(currentSection, stmt.String())
				stmt.Reset()
				inBind = false
				bindDepth = 0
			}
			continue
		}
		delta := kdlBraceDelta(line)
		if !inKeybinds {
			if strings.HasPrefix(line, "keybinds") && strings.Contains(line, "{") {
				inKeybinds = true
				keybindsDepth = depth + delta
			}
			depth += delta
			continue
		}
		if depth == keybindsDepth && strings.Contains(line, "{") && !strings.HasPrefix(line, "bind ") {
			header := strings.TrimSpace(strings.Split(line, "{")[0])
			currentSection = header
			sectionDepth = depth + delta
			depth += delta
			continue
		}
		if currentSection != "" && depth == sectionDepth && strings.HasPrefix(line, "bind ") {
			if delta == 0 && strings.Contains(line, "{") && strings.Contains(line, "}") {
				flushBind(currentSection, line)
				continue
			}
			if delta > 0 {
				inBind = true
				bindDepth = delta
				stmt.Reset()
				stmt.WriteString(line)
				continue
			}
		}
		depth += delta
		if currentSection != "" && depth < sectionDepth {
			currentSection = ""
			sectionDepth = 0
		}
		if depth < keybindsDepth {
			inKeybinds = false
		}
	}

	if len(prefixes) > 0 {
		h.Prefix = prefixes[0]
		if len(prefixes) > 1 {
			h.Prefix2 = prefixes[1]
		}
	}
	h.Configured = len(bindings)
	h.ConfiguredBindings = bindings
	h.ID = digest("zellij:" + h.Prefix + ":" + strconv.Itoa(len(bindings)))
	return h
}

func zellijBodyToCanonical(body string) string {
	if strings.Contains(body, "Run ") {
		quoted := zellijQuotedRe.FindAllStringSubmatch(body, -1)
		if len(quoted) >= 2 {
			exe := unescapeKDL(quoted[0][1])
			verb := unescapeKDL(quoted[1][1])
			if isAXBinary(exe) && (verb == "pick" || verb == "new") {
				return "ax " + verb
			}
		}
	}
	if m := zellijMoveFocusRe.FindStringSubmatch(body); m != nil {
		return "select-pane -" + m[1][:1]
	}
	if m := zellijResizeRe.FindStringSubmatch(body); m != nil {
		return "resize-pane -" + m[1][:1]
	}
	if m := zellijGoToTabRe.FindStringSubmatch(body); m != nil {
		return "select-window -t :=" + m[1]
	}
	if strings.Contains(body, "GoToPreviousTab") {
		return "previous-window"
	}
	if strings.Contains(body, "GoToNextTab") {
		return "next-window"
	}
	if strings.Contains(body, "ToggleTab") {
		return "last-window"
	}
	if strings.Contains(body, "NewTab") {
		return "new-window"
	}
	if strings.Contains(body, "CloseTab") {
		return "kill-window"
	}
	if strings.Contains(body, "CloseFocus") {
		return "kill-pane"
	}
	if strings.Contains(body, "ToggleFocusFullscreen") {
		return "resize-pane -Z"
	}
	if strings.Contains(body, "FocusNextPane") {
		return "select-pane -t :.+"
	}
	if strings.Contains(body, "Detach") {
		return "detach-client"
	}
	if strings.Contains(body, "session-manager") {
		return "session tree"
	}
	if m := zellijModeSwitchRe.FindStringSubmatch(body); m != nil {
		switch m[1] {
		case "Scroll":
			return "copy-mode"
		case "RenameTab":
			return "rename-window"
		}
	}
	if m := zellijNewPaneRe.FindStringSubmatch(body); m != nil {
		if m[1] == "Right" {
			return "split-window -h"
		}
		return "split-window"
	}
	return ""
}

func stripKDLComments(raw string) string {
	var out strings.Builder
	inQuote := false
	escaped := false
	inBlock := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if inBlock {
			if c == '*' && i+1 < len(raw) && raw[i+1] == '/' {
				inBlock = false
				i++
			}
			continue
		}
		if inQuote {
			out.WriteByte(c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inQuote = false
			}
			continue
		}
		if c == '"' {
			inQuote = true
			out.WriteByte(c)
			continue
		}
		if c == '/' && i+1 < len(raw) && raw[i+1] == '/' {
			for i < len(raw) && raw[i] != '\n' {
				i++
			}
			if i < len(raw) {
				out.WriteByte('\n')
			}
			continue
		}
		if c == '/' && i+1 < len(raw) && raw[i+1] == '*' {
			inBlock = true
			i++
			continue
		}
		out.WriteByte(c)
	}
	return out.String()
}

func kdlBraceDelta(s string) int {
	delta := 0
	inQuote := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inQuote {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inQuote = false
			}
			continue
		}
		switch c {
		case '"':
			inQuote = true
		case '{':
			delta++
		case '}':
			delta--
		}
	}
	return delta
}
