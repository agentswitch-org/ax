package muxkeys

import (
	"context"
	"encoding/base64"
	"encoding/json"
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

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/shell"
)

const (
	dispatchMarker  = "__ax_mux_binding"
	clientOption    = "@ax_binding_clients"
	condition       = "#{m:*|#{client_pid}|*,#{@ax_binding_clients}}"
	tmuxBlockStart  = "# >>> ax-managed-bindings (do not edit between markers)"
	tmuxBlockEnd    = "# <<< ax-managed-bindings"
	tmuxExecTimeout = 5 * time.Second
)

type tmuxKey struct {
	Binding
	head, original, installed string
}

func tmuxRun(input string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), tmuxExecTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "tmux", args...)
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("tmux %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

func tmuxWord(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, `~`, `\~`, "\n", `\n`, "\r", `\r`, "\t", `\t`).Replace(s) + `"`
}

func joinTmuxCommand(words []string) string {
	parts := make([]string, len(words))
	for i, w := range words {
		switch {
		case w == ";":
			parts[i] = `\;`
		case w == "" || w == "%%" || strings.ContainsAny(w, " \t\"'\\#$;|&<>()"):
			parts[i] = tmuxWord(w)
		default:
			parts[i] = w
		}
	}
	return strings.Join(parts, " ")
}

func tmuxScriptSafe(s string) string {
	return strings.ReplaceAll(s, "#", "##")
}

func isIgnoredTmuxKey(key string) bool {
	if key == "" || key == "Any" || key == "Paste" || key == "FocusIn" || key == "FocusOut" {
		return true
	}
	for _, sub := range []string{"Mouse", "Wheel", "DoubleClick", "TripleClick", "SecondClick"} {
		if strings.Contains(key, sub) {
			return true
		}
	}
	return false
}

func inventory() ([]tmuxKey, error) {
	const sep = "\x1f"
	const rec = "\x1e"
	list, err := tmuxRun("", "list-keys", "-a", "-F", strings.Join([]string{"#{key_table}", "#{key_string}", "#{key_note}", "#{key_repeat}", "#{key_command}"}, sep)+rec)
	if err == nil {
		if parsed, ok := parseFormattedListKeys(list, sep, rec); ok {
			return parsed, nil
		}
	}
	// Fallback for tmux < 3.8 where #{key_table}/#{key_command} format variables are absent.
	raw, rawErr := tmuxRun("", "list-keys")
	if rawErr != nil {
		if err != nil {
			return nil, err
		}
		return nil, rawErr
	}
	return parseRawListKeys(raw), nil
}

func buildTmuxKey(table, key, note, command, installed string, repeat, alwaysNote bool) (tmuxKey, bool) {
	if isIgnoredTmuxKey(key) {
		return tmuxKey{}, false
	}
	if first, rest, hasRest := strings.Cut(command, ` \; `); hasRest && strings.HasPrefix(first, "if-shell -F ") && strings.Contains(first, condition) && strings.Contains(first, dispatchMarker) {
		command = rest
	}
	if command == "" || (table == "root" && (strings.HasPrefix(command, "send-keys ") || len([]rune(key)) == 1)) {
		return tmuxKey{}, false
	}
	head := "bind-key "
	if repeat {
		head += "-r "
	}
	if alwaysNote || note != "" {
		head += "-N " + tmuxWord(note) + " "
	}
	head += "-T " + tmuxWord(table) + " " + tmuxWord(key) + " "
	if installed == "" {
		installed = command
	}
	return tmuxKey{
		Binding:   Binding{Table: table, Key: key, Repeat: repeat, Action: classify(command), Signature: digest(command)},
		head:      head,
		original:  command,
		installed: installed,
	}, true
}

func parseFormattedListKeys(list, sep, rec string) ([]tmuxKey, bool) {
	if strings.TrimSpace(list) == "" {
		return nil, true
	}
	var all []tmuxKey
	for _, rawRecord := range strings.Split(list, rec) {
		line := strings.TrimPrefix(rawRecord, "\n")
		if line == "" {
			continue
		}
		f := strings.SplitN(line, sep, 5)
		if len(f) != 5 || f[0] == "" || f[1] == "" || (f[3] != "0" && f[3] != "1") {
			return nil, false
		}
		if k, ok := buildTmuxKey(f[0], f[1], f[2], f[4], f[4], f[3] == "1", true); ok {
			all = append(all, k)
		}
	}
	return all, true
}

func parseRawListKeys(raw string) []tmuxKey {
	var all []tmuxKey
	for _, line := range strings.Split(raw, "\n") {
		k, ok := parseBindKeyLine(line)
		if !ok {
			continue
		}
		all = append(all, k)
	}
	return all
}

// splitTmuxLine tokenizes a tmux.conf or list-keys line using tmux quoting
// rules (single quotes, double quotes with backslash escapes, backslash
// escapes outside quotes) without interpreting POSIX operators like | or &.
func splitTmuxLine(line string) ([]string, error) {
	return splitTmuxWords(line, true)
}

func splitTmuxWords(line string, allowComments bool) ([]string, error) {
	var words []string
	var cur strings.Builder
	inToken := false
	inSingle := false
	inDouble := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if inSingle {
			if c == '\'' {
				inSingle = false
			} else {
				cur.WriteByte(c)
			}
			continue
		}
		if inDouble {
			if c == '\\' && i+1 < len(line) {
				i++
				switch line[i] {
				case 'n':
					cur.WriteByte('\n')
				case 'r':
					cur.WriteByte('\r')
				case 't':
					cur.WriteByte('\t')
				default:
					cur.WriteByte(line[i])
				}
				continue
			}
			if c == '"' {
				inDouble = false
			} else {
				cur.WriteByte(c)
			}
			continue
		}
		switch c {
		case ' ', '\t':
			if inToken {
				words = append(words, cur.String())
				cur.Reset()
				inToken = false
			}
		case '#':
			if allowComments && !inToken {
				return words, nil
			}
			inToken = true
			cur.WriteByte(c)
		case '\'':
			inSingle = true
			inToken = true
		case '"':
			inDouble = true
			inToken = true
		case '\\':
			inToken = true
			if i+1 < len(line) {
				i++
				cur.WriteByte(line[i])
			} else {
				cur.WriteByte(c)
			}
		default:
			inToken = true
			cur.WriteByte(c)
		}
	}
	if inSingle || inDouble {
		return nil, errors.New("unterminated quote in tmux line")
	}
	if inToken {
		words = append(words, cur.String())
	}
	return words, nil
}

func parseBindKeyLine(line string) (tmuxKey, bool) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return tmuxKey{}, false
	}
	words, err := splitTmuxLine(line)
	if err != nil || len(words) < 3 {
		return tmuxKey{}, false
	}
	if words[0] != "bind-key" && words[0] != "bind" {
		return tmuxKey{}, false
	}
	table := "prefix"
	repeat := false
	note := ""
	i := 1
	for i < len(words) && len(words[i]) > 1 && strings.HasPrefix(words[i], "-") {
		switch words[i] {
		case "-r":
			repeat = true
			i++
		case "-n":
			table = "root"
			i++
		case "-T":
			if i+1 >= len(words) {
				return tmuxKey{}, false
			}
			table = words[i+1]
			i += 2
		case "-N":
			if i+1 >= len(words) {
				return tmuxKey{}, false
			}
			note = words[i+1]
			i += 2
		case "--":
			i++
			goto doneFlags
		default:
			goto doneFlags
		}
	}
doneFlags:
	if i+1 >= len(words) {
		return tmuxKey{}, false
	}
	return buildTmuxKey(table, words[i], note, joinTmuxCommand(words[i+1:]), "", repeat, false)
}

func Record(args []string) error {
	if len(args) != 3 && len(args) != 4 {
		return errors.New("invalid Client binding event")
	}
	enabled, err := HistoryEnabled()
	if err != nil {
		return err
	}
	if !enabled {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(args[2])
	if err != nil {
		return err
	}
	var b Binding
	if err := json.Unmarshal(raw, &b); err != nil {
		return err
	}
	if len(args) == 4 {
		if !strings.HasPrefix(b.Action, "navigator ") || (args[3] != "editor" && args[3] != "pane") {
			return errors.New("invalid navigator context")
		}
		b.Context = args[3]
	}
	return observe(args[1], b)
}

func helper(exe string) string {
	return "exec env " + shell.QuotePosix("AX_CONFIG="+config.Path()) + " " + shell.QuotePosix("XDG_STATE_HOME="+filepath.Dir(axdir.StatePath())) + " " + shell.QuotePosix(exe)
}

const refreshMarker = "__ax_mux_refresh"

func Refresh(args ...string) error {
	if os.Getenv("TMUX") == "" || mux.DetectedName() != "tmux" {
		return nil
	}
	if _, err := tmuxRun("", "set-option", "-gu", "@ax_binding_pending"); err != nil {
		return err
	}
	sessionID, ok, err := refreshSessionID(args)
	if err != nil || !ok {
		return err
	}
	enabled, err := HistoryEnabled()
	if err != nil {
		return err
	}
	return syncTmux(enabled, false, sessionID)
}

func isTmuxSessionID(s string) bool {
	if len(s) < 2 || s[0] != '$' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func tmuxEnvSessionID(env string) string {
	last := strings.LastIndexByte(env, ',')
	if last < 0 {
		return ""
	}
	prev := strings.LastIndexByte(env[:last], ',')
	if prev < 0 || env[:prev] == "" || last-prev < 2 {
		return ""
	}
	for i := prev + 1; i < last; i++ {
		if env[i] < '0' || env[i] > '9' {
			return ""
		}
	}
	id := "$" + env[last+1:]
	if !isTmuxSessionID(id) {
		return ""
	}
	return id
}

func refreshSessionID(args []string) (string, bool, error) {
	if len(args) > 1 {
		return "", false, errors.New("invalid tmux refresh arguments")
	}
	if len(args) == 1 {
		switch s := args[0]; {
		case isTmuxSessionID(s):
			return s, true, nil
		case s == "":
			return "", false, nil
		case s == "#{session_id}":
			id := tmuxEnvSessionID(os.Getenv("TMUX"))
			return id, id != "", nil
		default:
			return "", false, fmt.Errorf("invalid tmux refresh session %q", s)
		}
	}
	id := tmuxEnvSessionID(os.Getenv("TMUX"))
	return id, id != "", nil
}

func tmuxSessionPrefixes(sessionID string) (prefix, prefix2 string, live bool, err error) {
	out, err := tmuxRun("", "list-sessions", "-F", "#{session_id}\t#{prefix}\t#{prefix2}")
	if err != nil {
		return "", "", false, err
	}
	for _, line := range strings.Split(out, "\n") {
		f := strings.SplitN(line, "\t", 3)
		if len(f) != 3 || f[0] != sessionID {
			continue
		}
		prefix, prefix2 = f[1], f[2]
		if prefix == "" {
			prefix, err = tmuxRun("", "show-options", "-Av", "-t", sessionID, "prefix")
			if err != nil {
				return "", "", false, err
			}
			prefix2, _ = tmuxRun("", "show-options", "-Av", "-t", sessionID, "prefix2")
		}
		if prefix2 == "None" || prefix2 == prefix {
			prefix2 = ""
		}
		return prefix, prefix2, true, nil
	}
	return "", "", false, nil
}

func hookEdits(exe string, enabled bool) (string, error) {
	var edit strings.Builder
	wantCmd := tmuxScriptSafe(helper(exe)+" "+refreshMarker) + " '#{session_id}'"
	for _, event := range []string{"after-bind-key", "after-unbind-key"} {
		list, err := tmuxRun("", "show-hooks", "-g", event)
		if err != nil {
			return "", err
		}
		found := false
		for _, line := range strings.Split(list, "\n") {
			name, _, _ := strings.Cut(line, " ")
			if !strings.Contains(line, refreshMarker) {
				continue
			}
			if enabled && strings.Contains(line, wantCmd) {
				found = true
				continue
			}
			fmt.Fprintf(&edit, "set-hook -gu %s\n", name)
		}
		if enabled && !found {
			index := 17000
			for strings.Contains(list, fmt.Sprintf("%s[%d]", event, index)) {
				index++
			}
			guard := "#{&&:#{!=:#{@ax_binding_editing},1},#{!=:#{@ax_binding_pending},1}}"
			fmt.Fprintf(&edit, "set-hook -g %s[%d] { if-shell -F %s { set-option -g @ax_binding_pending 1 ; run-shell -b -d 0.2 %s } }\n", event, index, tmuxWord(guard), tmuxWord(wantCmd))
		}
	}
	return edit.String(), nil
}

func profileID(prefix, prefix2 string, keys []tmuxKey) string {
	var profile strings.Builder
	profile.WriteString("1\n" + prefix + "\n")
	if prefix2 != "" && prefix2 != "None" {
		profile.WriteString("2:" + prefix2 + "\n")
	}
	for _, k := range keys {
		fmt.Fprintf(&profile, "%s\x00%s\x00%t\x00%s\n", k.Table, k.Key, k.Repeat, k.Signature)
	}
	return digest(profile.String())
}

func tabNavigation(keys []tmuxKey) []Binding {
	bindings := []Binding{}
	for _, k := range keys {
		if k.Table == "prefix" && !k.Repeat && (k.Action == "previous-window" || k.Action == "next-window") {
			bindings = append(bindings, k.Binding)
		}
	}
	return bindings
}

func translatableBindings(keys []tmuxKey) []Binding {
	var bindings []Binding
	for _, k := range keys {
		if k.Table != "prefix" && k.Table != "root" {
			continue
		}
		bindings = append(bindings, k.Binding)
	}
	return bindings
}

func newTmuxHistory(prefix, prefix2 string, keys []tmuxKey) History {
	return History{
		ID:                 profileID(prefix, prefix2, keys),
		Source:             "tmux",
		Prefix:             prefix,
		Prefix2:            prefix2,
		Configured:         len(keys),
		TabNavigation:      tabNavigation(keys),
		ConfiguredBindings: translatableBindings(keys),
	}
}

func Sync(enabled bool) error { return syncTmux(enabled, true, "") }

func syncTmux(enabled, enroll bool, sessionID string) error {
	if os.Getenv("TMUX") == "" || mux.DetectedName() != "tmux" {
		return nil
	}
	dir := historyDir()
	return locked(filepath.Join(dir, "sync.lock"), func() error {
		var prefix, prefix2, pid, clients string
		if !enroll {
			var err error
			clients, err = tmuxRun("", "show-options", "-gqv", clientOption)
			if err != nil {
				return err
			}
			if enabled && clients == "" {
				return nil
			}
			var live bool
			prefix, prefix2, live, err = tmuxSessionPrefixes(sessionID)
			if err != nil {
				return err
			}
			if !live {
				return nil
			}
		}
		keys, err := inventory()
		if err != nil {
			return err
		}
		if enroll {
			pane := os.Getenv("TMUX_PANE")
			if pane == "" {
				pane, err = tmuxRun("", "display-message", "-p", "#{pane_id}")
				if err != nil {
					return err
				}
			}
			prefix, err = tmuxRun("", "show-options", "-Av", "-t", pane, "prefix")
			if err != nil {
				return err
			}
			prefix2, _ = tmuxRun("", "show-options", "-Av", "-t", pane, "prefix2")
			if prefix2 == "None" || prefix2 == prefix {
				prefix2 = ""
			}
			pid, err = tmuxRun("", "display-message", "-p", "-t", pane, "#{client_pid}")
			if err != nil {
				return err
			}
			if _, err := strconv.ParseUint(pid, 10, 32); enabled && err != nil {
				return errors.New("cannot identify an attached tmux client")
			}
		}
		id := profileID(prefix, prefix2, keys)
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		if enabled {
			if err := storeInventory(dir, newTmuxHistory(prefix, prefix2, keys)); err != nil {
				return err
			}
		}
		if enroll {
			clients, err = tmuxRun("", "show-options", "-gqv", clientOption)
			if err != nil {
				return err
			}
		}
		var edits strings.Builder
		hooks, err := hookEdits(exe, enabled)
		if err != nil {
			return err
		}
		edits.WriteString(hooks)
		if enabled && enroll && pid != "" && !strings.Contains(clients, "|"+pid+"|") {
			live, err := tmuxRun("", "list-clients", "-F", "#{client_pid}")
			if err != nil {
				return err
			}
			pids := []string{pid}
			for _, n := range strings.Fields(live) {
				if n != pid && strings.Contains(clients, "|"+n+"|") {
					pids = append(pids, n)
				}
			}
			fmt.Fprintf(&edits, "set-option -g %s %s\n", clientOption, tmuxWord("|"+strings.Join(pids, "|")+"|"))
		} else if !enabled && clients != "" {
			fmt.Fprintf(&edits, "set-option -gu %s\n", clientOption)
		}
		wantHelper := tmuxScriptSafe(helper(exe))
		for _, k := range keys {
			body := k.original
			if enabled {
				raw, err := json.Marshal(k.Binding)
				if err != nil {
					return err
				}
				payload := base64.RawURLEncoding.EncodeToString(raw)
				cmd := wantHelper + " " + dispatchMarker + " " + id + " " + payload
				if strings.HasPrefix(k.Action, "navigator ") {
					cmd += " '#{?#{m/ri:^(g?(view|l?n?vim?x?|fzf)(diff)?)$,#{pane_current_command}},editor,pane}'"
				}
				if k.installed != body && strings.Contains(k.installed, cmd) {
					continue
				}
				body = "if-shell -F " + tmuxWord(condition) + " { run-shell -b " + tmuxWord(cmd) + ` } \; ` + body
			}
			if k.installed != body {
				edits.WriteString(k.head + body + "\n")
			}
		}
		if edits.Len() > 0 {
			script := "set-option -g @ax_binding_editing 1\n" + edits.String() + "set-option -gu @ax_binding_editing\n"
			if _, err := tmuxRun(script, "source-file", "-n", "-"); err != nil {
				return err
			}
			if _, err := tmuxRun(script, "source-file", "-"); err != nil {
				_, clearErr := tmuxRun("", "set-option", "-gu", "@ax_binding_editing")
				return errors.Join(err, clearErr)
			}
		}
		if enabled {
			return axdir.WriteFileAtomic(filepath.Join(dir, "tmux-current"), []byte(id), 0600)
		}
		return nil
	})
}

var (
	navigatorLegacy = regexp.MustCompile(`^if-shell "ps -o state= -o comm= -t '#\{pane_tty\}' +\| grep -iqE '\^\[\^TXZ \]\+ \+\(.*\)\?g\?\(view\|l\?n\?vim\?x\?\|fzf\)\(diff\)\?\$'" "send-keys '(C-(?:h|j|k|l|Left|Right))'" "select-pane -([LDUR])"$`)
	navigatorKeyRe  = regexp.MustCompile(`C-(?:h|j|k|l|Left|Right)`)
	navigatorDirRe  = regexp.MustCompile(`select-pane\s+-([LDUR])\b`)
)

const whichKeyRoot = `display-menu -T "#[align=centre,bold]#[fg=green,align=centre,bold]tmux#[align=centre,bold]" -x R -y P Run space command-prompt "Last window" tab last-window "Last pane" ` + "`" + ` last-pane Copy c "show-wk-menu #{@wk_menu_copy}" '' +Windows w "show-wk-menu #{@wk_menu_windows}" +Panes p "show-wk-menu #{@wk_menu_panes}" +Buffers b "show-wk-menu #{@wk_menu_buffers}" +Sessions s "show-wk-menu #{@wk_menu_sessions}" +Client C "show-wk-menu #{@wk_menu_client}" '' Time T clock-mode "Show messages" \~ show-messages +Keys ? "list-keys -N"`

// Match whole commands, not just the verb: a targeted move or a floating
// pane running a program must not turn into a generic client action.
var tmuxExactActions = map[string]string{
	"choose-tree -Zs": "session tree", "choose-tree -Zw": "window tree",
	whichKeyRoot: "which-key creation menu", "command-prompt": "tmux command prompt",
	`command-prompt -I "#S" { rename-session "%%" }`: "rename-session",
	`command-prompt -I "#W" { rename-window "%%" }`:  "rename-window",
	`command-prompt -I "#T" { select-pane -T "%%" }`: "rename-pane",
	"break-pane": "break-pane", "new-pane": "new-pane", "send-prefix": "send-prefix",
}

// A stored profile contains signatures, not the original command strings.
var tmuxSavedActions = func() map[string]string {
	actions := make(map[string]string, len(tmuxExactActions))
	for command, action := range tmuxExactActions {
		actions[digest(command)] = action
	}
	return actions
}()

func whichKeyCreationMenu(command string) bool {
	if !strings.HasPrefix(command, "display-menu ") || strings.Contains(command, ` \; `) {
		return false
	}
	words, err := shell.SplitPosix(strings.ReplaceAll(command, " ` ", " '`' "))
	if err != nil || len(words) < 2 {
		return false
	}
	words = words[1:]
	for len(words) >= 2 && (words[0] == "-T" || words[0] == "-x" || words[0] == "-y") {
		words = words[2:]
	}
	routes := map[string]string{}
	for len(words) > 0 {
		if words[0] == "" {
			words = words[1:]
			continue
		}
		if len(words) < 3 {
			return false
		}
		if words[1] == "s" || words[1] == "w" {
			if _, exists := routes[words[1]]; exists || strings.HasPrefix(words[0], "-") {
				return false
			}
			routes[words[1]] = words[2]
		}
		words = words[3:]
	}
	return routes["s"] == "show-wk-menu #{@wk_menu_sessions}" && routes["w"] == "show-wk-menu #{@wk_menu_windows}"
}

func classifyNavigator(command string) string {
	if m := navigatorLegacy.FindStringSubmatch(command); m != nil {
		return "navigator " + m[1] + " " + m[2]
	}
	// Modern vim-tmux-navigator & smart-splits.nvim use if-shell [-F] checking
	// pane_current_command / @is_vim / is_vim, sending C-h/j/k/l/Left/Right or
	// running select-pane -L/-D/-U/-R.
	if !strings.HasPrefix(command, "if-shell ") || strings.Contains(command, ` \; `) {
		return ""
	}
	lower := strings.ToLower(command)
	isEditorCheck := strings.Contains(lower, "vim") || strings.Contains(lower, "is_vim") || strings.Contains(lower, "smart_splits") || strings.Contains(lower, "smart-splits")
	if !isEditorCheck || !strings.Contains(command, "send-keys") {
		return ""
	}
	km := navigatorKeyRe.FindString(command)
	dm := navigatorDirRe.FindStringSubmatch(command)
	if km != "" && dm != nil {
		return "navigator " + km + " " + dm[1]
	}
	return ""
}

func classify(command string) string {
	command = strings.TrimSpace(command)
	if command == "" {
		return "unsupported "
	}
	if strings.Contains(command, ` \; `) {
		verb, _, _ := strings.Cut(command, " ")
		return "unsupported " + verb
	}
	if whichKeyCreationMenu(command) {
		return "which-key creation menu"
	}
	if action, ok := tmuxExactActions[command]; ok {
		return action
	}
	if nav := classifyNavigator(command); nav != "" {
		return nav
	}
	words, err := splitTmuxWords(command, false)
	if err != nil || len(words) == 0 {
		verb, _, _ := strings.Cut(command, " ")
		return "unsupported " + verb
	}
	verb := words[0]
	args := words[1:]
	switch verb {
	case "if-shell", "if":
		if action := classifyFloatingPaneFallback(args); action != "" {
			return action
		}
	case "display-popup", "popup":
		if action := classifyAXPopup(args); action != "" {
			return action
		}
	case "confirm-before":
		if len(args) > 0 {
			inner := args[len(args)-1]
			switch classify(inner) {
			case "kill-pane":
				return "kill-pane"
			case "kill-window":
				return "kill-window"
			}
		}
	case "command-prompt":
		if len(args) == 0 {
			return "tmux command prompt"
		}
		last := args[len(args)-1]
		if strings.Contains(last, "rename-window") {
			return "rename-window"
		}
		if strings.Contains(last, "rename-session") {
			return "rename-session"
		}
	case "select-pane":
		return classifySelectPane(args)
	case "resize-pane":
		return classifyResizePane(args)
	case "split-window", "splitw":
		return classifySplitWindow(args)
	case "new-window", "neww":
		return classifyNewWindow(args)
	case "new-session", "new":
		if len(args) == 0 {
			return "new-session"
		}
	case "switch-client", "switchc":
		if slices.Contains(args, "-n") {
			return "switch-client -n"
		}
		if slices.Contains(args, "-p") {
			return "switch-client -p"
		}
	case "last-pane", "lastp":
		if len(args) == 0 {
			return "last-pane"
		}
	case "choose-tree":
		if slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "-") && strings.Contains(a, "w") }) {
			return "window tree"
		}
		return "session tree"
	case "select-window", "selectw":
		if action := classifySelectWindow(args); action != "" {
			return action
		}
	default:
		if action, ok := tmuxVerbAliases[verb]; ok {
			return action
		}
	}
	if _, ok := canonicalActions[command]; ok {
		return command
	}
	return "unsupported " + verb
}

var tmuxVerbAliases = map[string]string{
	"previous-window": "previous-window", "prev": "previous-window",
	"next-window": "next-window", "next": "next-window",
	"last-window": "last-window", "last": "last-window",
	"detach-client": "detach-client", "detach": "detach-client",
	"kill-pane": "kill-pane", "killp": "kill-pane",
	"kill-window": "kill-window", "killw": "kill-window",
	"rename-window": "rename-window", "renamew": "rename-window",
	"rename-session": "rename-session", "rename": "rename-session",
	"copy-mode": "copy-mode", "choose-window": "window tree",
}

func classifyAXPopup(args []string) string {
	// Last positional argument to display-popup is the shell command to run.
	cmdStr := ""
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			// Flags taking a separate argument: -b -c -d -e -h -s -S -t -T -w -x -y
			if len(a) == 2 && strings.Contains("bcdehsStTwxy", a[1:]) && i+1 < len(args) {
				i++
			}
			continue
		}
		cmdStr = strings.Join(args[i:], " ")
		break
	}
	if cmdStr == "" {
		return ""
	}
	cmds, err := shell.Commands(cmdStr)
	if err != nil || len(cmds) == 0 {
		return ""
	}
	argv := cmds[len(cmds)-1]
	if len(argv) == 0 || !isAXBinary(argv[0]) {
		return ""
	}
	if len(argv) == 1 || argv[1] == "pick" {
		return "ax pick"
	}
	if argv[1] == "new" {
		return "ax new"
	}
	return ""
}

func classifySelectPane(args []string) string {
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-L", "-D", "-U", "-R":
			return "select-pane " + args[i]
		case "-t":
			if i+1 < len(args) && args[i+1] == ":.+" {
				return "select-pane -t :.+"
			}
			i++
		}
	}
	return "unsupported select-pane"
}

func classifyFloatingPaneFallback(args []string) string {
	formatFlag := false
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		a := args[i]
		if a == "--" {
			i++
			break
		}
		if strings.Contains(a[1:], "F") {
			formatFlag = true
		}
		if len(a) == 2 && a == "-t" && i+1 < len(args) {
			i += 2
			continue
		}
		i++
	}
	if !formatFlag || i >= len(args) {
		return ""
	}
	cond := args[i]
	if cond != "#{?floating_pane_flag}" && cond != "#{floating_pane_flag}" && cond != "#{pane_floating_flag}" {
		return ""
	}
	i++
	readBranch := func() (string, bool) {
		if i >= len(args) {
			return "", false
		}
		if args[i] != "{" {
			b := args[i]
			i++
			return b, true
		}
		i++
		start := i
		depth := 1
		for i < len(args) && depth > 0 {
			switch args[i] {
			case "{":
				depth++
			case "}":
				depth--
			}
			i++
		}
		if depth != 0 {
			return "", false
		}
		return joinTmuxCommand(args[start : i-1]), true
	}
	if _, ok := readBranch(); !ok {
		return ""
	}
	elseBranch, ok := readBranch()
	if !ok || i != len(args) {
		return ""
	}
	action := classify(elseBranch)
	if action == "" || strings.HasPrefix(action, "unsupported") {
		return ""
	}
	return action
}

func classifyResizePane(args []string) string {
	for _, a := range args {
		switch a {
		case "-Z":
			return "resize-pane -Z"
		case "-L", "-D", "-U", "-R":
			return "resize-pane " + a
		}
	}
	return "unsupported resize-pane"
}

func classifySplitWindow(args []string) string {
	horiz := false
	keepCwd := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-h":
			horiz = true
		case a == "-v":
			horiz = false
		case a == "-c" && i+1 < len(args):
			if args[i+1] == "#{pane_current_path}" {
				keepCwd = true
			}
			i++
		case strings.HasPrefix(a, "-") && len(a) > 2 && !strings.HasPrefix(a, "--"):
			if strings.Contains(a, "h") {
				horiz = true
			}
		}
	}
	if horiz {
		if keepCwd {
			return `split-window -h -c "#{pane_current_path}"`
		}
		return "split-window -h"
	}
	if keepCwd {
		return `split-window -v -c "#{pane_current_path}"`
	}
	return "split-window"
}

func classifyNewWindow(args []string) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-c" && i+1 < len(args) {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		// Running a specific shell command in new-window is not a generic new tab.
		return "unsupported new-window"
	}
	return "new-window"
}

func classifySelectWindow(args []string) string {
	for i := 0; i < len(args); i++ {
		if args[i] == "-t" && i+1 < len(args) {
			target := args[i+1]
			if tail, ok := strings.CutPrefix(target, ":="); ok && len(tail) == 1 && tail[0] >= '1' && tail[0] <= '9' {
				return "select-window -t :=" + tail
			}
			if tail, ok := strings.CutPrefix(target, ":"); ok && len(tail) == 1 && tail[0] >= '1' && tail[0] <= '9' {
				return "select-window -t :=" + tail
			}
			i++
		}
	}
	return ""
}

func tmuxPickerExec(binary string) string {
	// The tmux server may predate the shell's custom AX state directory.
	env := "exec env AX_ORIGIN_TMUX_PANE=#{pane_id} "
	if state := os.Getenv("XDG_STATE_HOME"); filepath.IsAbs(state) {
		env += tmuxScriptSafe(shell.QuotePosix("XDG_STATE_HOME="+state)) + " "
	}
	return env + binary + " pick"
}

func tmuxConfPath() (string, error) {
	if p := os.Getenv("TMUX_CONF"); p != "" {
		return p, nil
	}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		p := filepath.Join(xdg, "tmux", "tmux.conf")
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	xdgDefault := filepath.Join(home, ".config", "tmux", "tmux.conf")
	if _, err := os.Stat(xdgDefault); err == nil {
		return xdgDefault, nil
	}
	return filepath.Join(home, ".tmux.conf"), nil
}

// ReadTmux loads tmux bindings from recorded history, live tmux server, or
// static ~/.tmux.conf (in that preference order, merging observed history with
// live/static configured bindings).
func ReadTmux() (History, error) {
	stored, storedErr := Latest()
	if os.Getenv("TMUX") != "" {
		if keys, err := inventory(); err == nil {
			optArgs := []string{"show-options", "-gv"}
			if pane := os.Getenv("TMUX_PANE"); pane != "" {
				optArgs = []string{"show-options", "-Av", "-t", pane}
			}
			prefix, prefix2 := "C-b", ""
			if p, err := tmuxRun("", append(slices.Clone(optArgs), "prefix")...); err == nil && p != "" {
				prefix = p
			}
			if p2, err := tmuxRun("", append(slices.Clone(optArgs), "prefix2")...); err == nil && p2 != "" && p2 != "None" && p2 != prefix {
				prefix2 = p2
			}
			h := newTmuxHistory(prefix, prefix2, keys)
			if storedErr == nil && stored.ID == h.ID {
				h.Observed = stored.Observed
			}
			return h, nil
		}
	}
	if storedErr == nil {
		if stored.Source == "" {
			stored.Source = "tmux"
		}
		return stored, nil
	}
	path, err := tmuxConfPath()
	if err != nil {
		return History{}, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return History{}, errors.New("no tmux server, binding history, or ~/.tmux.conf found")
	}
	return parseTmuxConf(string(raw)), nil
}

func parseTmuxConf(raw string) History {
	h := History{Source: "tmux", Prefix: "C-b"}
	var keys []tmuxKey
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		words, err := splitTmuxLine(trimmed)
		if err != nil || len(words) == 0 {
			continue
		}
		if words[0] == "set" || words[0] == "set-option" {
			for i := 1; i+1 < len(words); i++ {
				if words[i] == "prefix" {
					h.Prefix = words[i+1]
				} else if words[i] == "prefix2" && words[i+1] != "None" {
					h.Prefix2 = words[i+1]
				}
			}
			continue
		}
		if k, ok := parseBindKeyLine(trimmed); ok {
			keys = append(keys, k)
		}
	}
	return newTmuxHistory(h.Prefix, h.Prefix2, keys)
}

func renderTmuxBlock(h History, launcherOnly bool, exe string) (string, error) {
	prefix := h.Prefix
	if prefix == "" {
		prefix = "C-s"
	}
	pc, ok := ParseTmuxChord(prefix)
	if !ok {
		return "", fmt.Errorf("unsupported source prefix %q for tmux", prefix)
	}
	tPrefix, ok := FormatTmuxChord(pc)
	if !ok {
		return "", fmt.Errorf("unsupported tmux prefix %q", prefix)
	}

	var lines []string
	lines = append(lines, tmuxBlockStart)
	lines = append(lines, fmt.Sprintf("set-option -g prefix %s", tmuxWord(tPrefix)))
	if h.Prefix2 != "" && h.Prefix2 != "None" {
		if pc2, ok := ParseTmuxChord(h.Prefix2); ok {
			if tPrefix2, ok := FormatTmuxChord(pc2); ok && tPrefix2 != tPrefix {
				lines = append(lines, fmt.Sprintf("set-option -g prefix2 %s", tmuxWord(tPrefix2)))
			}
		}
	}
	seen := map[[2]string]bool{}
	hasPick := false
	safeExe := tmuxScriptSafe(shell.QuotePosix(exe))

	addBind := func(table, key string, repeat bool, body string) {
		k := [2]string{table, key}
		if seen[k] {
			return
		}
		seen[k] = true
		rFlag := ""
		if repeat {
			rFlag = "-r "
		}
		lines = append(lines, fmt.Sprintf("bind-key %s-T %s %s %s", rFlag, tmuxWord(table), tmuxWord(key), body))
	}

	if !launcherOnly {
		for _, g := range h.installable("tmux") {
			if g.launcher {
				continue
			}
			b := g.Binding
			c, ok := ParseTmuxChord(b.Key)
			if !ok {
				continue
			}
			tKey, ok := FormatTmuxChord(c)
			if !ok {
				continue
			}
			var body string
			switch {
			case b.Action == "ax pick":
				hasPick = true
				body = fmt.Sprintf(`display-popup -EE -w 90%% -h 85%% -d "#{pane_current_path}" %s`, tmuxWord(tmuxPickerExec(safeExe)))
			case b.Action == "ax new":
				body = fmt.Sprintf(`display-popup -EE -w 90%% -h 85%% -d "#{pane_current_path}" %s`, tmuxWord("exec "+safeExe+" new"))
			case validNavigator(b.Action):
				parts := strings.Fields(b.Action)
				body = fmt.Sprintf(`if-shell -F "#{m/ri:^(g?(view|l?n?vim?x?|fzf)(diff)?)$,#{pane_current_command}}" "send-keys %s" "select-pane -%s"`, parts[1], parts[2])
			default:
				if n, ok := selectWindowIndex(b.Action); ok {
					body = fmt.Sprintf("select-window -t :=%d", n)
				} else if spec, ok := canonicalActions[b.Action]; ok && spec.tmux != "" {
					body = spec.tmux
				}
			}
			if body != "" {
				addBind(b.Table, tKey, b.Repeat, body)
			}
		}
	}
	if !hasPick {
		addBind("prefix", "a", false, fmt.Sprintf(`display-popup -EE -w 90%% -h 85%% -d "#{pane_current_path}" %s`, tmuxWord(tmuxPickerExec(safeExe))))
	}
	lines = append(lines, tmuxBlockEnd)
	return strings.Join(lines, "\n") + "\n", nil
}

// ApplyTmux writes translated bindings into the user's tmux.conf inside an
// AX-managed block (with atomic backup & rollback), and reloads the active
// tmux server when running inside tmux.
func ApplyTmux(h History, launcherOnly bool) error {
	path, err := tmuxConfPath()
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	var validate func([]byte) error
	var activate func() error
	if os.Getenv("TMUX") != "" {
		validate = func(next []byte) error {
			_, err := tmuxRun(string(next), "source-file", "-n", "-")
			return err
		}
		activate = func() error {
			_, err := tmuxRun("", "source-file", path)
			return err
		}
	}
	render := func(raw []byte, old ownership) ([]byte, ownership, error) {
		block, err := renderTmuxBlock(h, launcherOnly, exe)
		if err != nil {
			return nil, nil, err
		}
		next, err := replaceManagedBlock(raw, tmuxBlockStart, tmuxBlockEnd, block)
		if err != nil {
			return nil, nil, err
		}
		owned := ownership{"tmux_block": ownedValue{Before: nil, After: digest(block)}}
		return next, owned, nil
	}
	check := func() error { return checkApplied("tmux", h, exe) }
	return updateKeymap(path, true, render, validate, activate, check)
}

func TmuxLauncher() error {
	prefixes := map[string]bool{}
	for _, option := range []string{"prefix", "prefix2"} {
		value, err := tmuxRun("", "show-options", "-gv", option)
		if err != nil {
			return err
		}
		prefixes[value] = true
	}
	if !prefixes["C-s"] && !prefixes["None"] {
		return errors.New("both tmux prefixes are in use; select C-s for prefix or prefix2")
	}
	if keys, err := inventory(); err == nil {
		for _, k := range keys {
			if k.Table == "prefix" && k.Key == "a" && k.Action != "ax pick" {
				return fmt.Errorf("tmux prefix + a is already bound to %q; unbind it or choose another key", k.original)
			}
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	args := []string{"bind-key", "-T", "prefix", "a", "display-popup", "-EE", "-w", "90%", "-h", "85%", "-d", "#{pane_current_path}", tmuxPickerExec(tmuxScriptSafe(shell.QuotePosix(exe)))}
	if !prefixes["C-s"] {
		args = append(args, ";", "set-option", "-g", "prefix2", "C-s")
	}
	_, err = tmuxRun("", args...)
	return err
}
