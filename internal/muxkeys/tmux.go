package muxkeys

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/shell"
)

const dispatchMarker = "__ax_mux_binding"
const clientOption = "@ax_binding_clients"
const condition = "#{m:*|#{client_pid}|*,#{@ax_binding_clients}}"

type tmuxKey struct {
	Binding
	head, original, installed string
}

func tmuxRun(input string, args ...string) (string, error) {
	cmd := exec.Command("tmux", args...)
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

func inventory() ([]tmuxKey, error) {
	const sep = "\x1f"
	list, err := tmuxRun("", "list-keys", "-a", "-F", strings.Join([]string{"#{key_table}", "#{key_string}", "#{key_note}", "#{key_repeat}", "#{key_command}"}, sep))
	if err != nil {
		return nil, err
	}
	var all []tmuxKey
	for _, line := range strings.Split(list, "\n") {
		f := strings.SplitN(line, sep, 5)
		if len(f) != 5 || f[0] == "" || f[1] == "" || (f[3] != "0" && f[3] != "1") {
			return nil, errors.New("tmux does not expose readable binding metadata")
		}
		key := f[1]
		if strings.Contains(key, "Mouse") || strings.Contains(key, "Wheel") || key == "Any" || key == "Paste" || key == "FocusIn" || key == "FocusOut" {
			continue
		}
		command := f[4]
		first, rest, hasRest := strings.Cut(command, ` \; `)
		if hasRest && strings.HasPrefix(first, "if-shell -F ") && strings.Contains(first, condition) && strings.Contains(first, dispatchMarker) {
			command = rest
		}
		if f[0] == "root" && (strings.HasPrefix(command, "send-keys ") || len([]rune(key)) == 1) {
			continue
		}
		if command == "" {
			continue
		}
		head := "bind-key "
		if f[3] == "1" {
			head += "-r "
		}
		head += "-N " + tmuxWord(f[2]) + " -T " + tmuxWord(f[0]) + " " + tmuxWord(key) + " "
		all = append(all, tmuxKey{Binding: Binding{Table: f[0], Key: key, Repeat: f[3] == "1", Action: classify(command), Signature: digest(command)}, head: head, original: command, installed: f[4]})
	}
	return all, nil
}

func Record(args []string) error {
	if len(args) != 3 && len(args) != 4 {
		return errors.New("invalid mux binding event")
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

func Refresh() error {
	if _, err := tmuxRun("", "set-option", "-gu", "@ax_binding_pending"); err != nil {
		return err
	}
	enabled, err := HistoryEnabled()
	if err != nil {
		return err
	}
	return syncTmux(enabled, false)
}

func hookEdits(exe string, enabled bool) (string, error) {
	var edit strings.Builder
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
			if enabled && strings.Contains(line, exe) {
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
			cmd := strings.ReplaceAll(helper(exe)+" "+refreshMarker, "#", "##")
			fmt.Fprintf(&edit, "set-hook -g %s[%d] { if-shell -F %s { set-option -g @ax_binding_pending 1 ; run-shell -b -d 0.2 %s } }\n", event, index, tmuxWord(guard), tmuxWord(cmd))
		}
	}
	return edit.String(), nil
}

func profileID(prefix string, keys []tmuxKey) string {
	var profile strings.Builder
	profile.WriteString("1\n" + prefix + "\n")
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

func Sync(enabled bool) error { return syncTmux(enabled, true) }

func syncTmux(enabled, enroll bool) error {
	if os.Getenv("TMUX") == "" || mux.DetectedName() != "tmux" {
		return nil
	}
	dir := historyDir()
	return locked(filepath.Join(dir, "sync.lock"), func() error {
		keys, err := inventory()
		if err != nil {
			return err
		}
		pane := os.Getenv("TMUX_PANE")
		if pane == "" {
			pane, err = tmuxRun("", "display-message", "-p", "#{pane_id}")
			if err != nil {
				return err
			}
		}
		prefix, err := tmuxRun("", "show-options", "-Av", "-t", pane, "prefix")
		if err != nil {
			return err
		}
		pid, err := tmuxRun("", "display-message", "-p", "-t", pane, "#{client_pid}")
		if err != nil {
			return err
		}
		if _, err := strconv.ParseUint(pid, 10, 32); enabled && err != nil {
			return errors.New("cannot identify an attached tmux client")
		}
		id := profileID(prefix, keys)
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		if enabled {
			profile := History{ID: id, Prefix: prefix, Configured: len(keys), TabNavigation: tabNavigation(keys)}
			if err := storeInventory(dir, profile); err != nil {
				return err
			}
		}
		clients, err := tmuxRun("", "show-options", "-gqv", clientOption)
		if err != nil {
			return err
		}
		var edits strings.Builder
		if enabled && !enroll && clients == "" {
			return nil
		}
		hooks, err := hookEdits(exe, enabled)
		if err != nil {
			return err
		}
		edits.WriteString(hooks)
		if enabled && enroll && !strings.Contains(clients, "|"+pid+"|") {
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
		for _, k := range keys {
			body := k.original
			if enabled {
				raw, err := json.Marshal(k.Binding)
				if err != nil {
					return err
				}
				payload := base64.RawURLEncoding.EncodeToString(raw)
				if k.installed != body && strings.Contains(k.installed, id+" "+payload) && strings.Contains(k.installed, exe) {
					continue
				}
				cmd := helper(exe) + " " + dispatchMarker + " " + id + " " + payload
				cmd = strings.ReplaceAll(cmd, "#", "##")
				if strings.HasPrefix(k.Action, "navigator ") {
					cmd += " '#{?#{m/ri:^(g?(view|l?n?vim?x?|fzf)(diff)?)$,#{pane_current_command}},editor,pane}'"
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

var navigator = regexp.MustCompile(`^if-shell "ps -o state= -o comm= -t '#\{pane_tty\}' +\| grep -iqE '\^\[\^TXZ \]\+ \+\(.*\)\?g\?\(view\|l\?n\?vim\?x\?\|fzf\)\(diff\)\?\$'" "send-keys '(C-(?:h|j|k|l|Left|Right))'" "select-pane -([LDUR])"$`)

const whichKeyRoot = `display-menu -T "#[align=centre,bold]#[fg=green,align=centre,bold]tmux#[align=centre,bold]" -x R -y P Run space command-prompt "Last window" tab last-window "Last pane" ` + "`" + ` last-pane Copy c "show-wk-menu #{@wk_menu_copy}" '' +Windows w "show-wk-menu #{@wk_menu_windows}" +Panes p "show-wk-menu #{@wk_menu_panes}" +Buffers b "show-wk-menu #{@wk_menu_buffers}" +Sessions s "show-wk-menu #{@wk_menu_sessions}" +Client C "show-wk-menu #{@wk_menu_client}" '' Time T clock-mode "Show messages" \~ show-messages +Keys ? "list-keys -N"`

var menuActions = map[string]string{"choose-tree -Zs": "session tree", "choose-tree -Zw": "window tree", whichKeyRoot: "which-key creation menu", "command-prompt": "tmux command prompt"}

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

func classify(command string) string {
	if whichKeyCreationMenu(command) {
		return "which-key creation menu"
	}
	if action, ok := menuActions[command]; ok {
		return action
	}
	if m := navigator.FindStringSubmatch(command); m != nil {
		return "navigator " + m[1] + " " + m[2]
	}
	// Both the legacy close-on-exit and current close-on-success launchers.
	popup := ` -d "#{pane_current_path}" -h "85%" -w "90%" `
	for _, flags := range []string{"-E", "-EE"} {
		body, ok := strings.CutPrefix(command, "display-popup "+flags+popup)
		if !ok {
			continue
		}
		exe, _ := os.Executable()
		for _, verb := range []string{"pick", "new"} {
			for _, binary := range []string{"ax", shell.QuotePosix(exe)} {
				if body == tmuxWord("exec "+binary+" "+verb) || body == tmuxWord(tmuxPickerExec(binary)) && verb == "pick" {
					return "ax " + verb
				}
			}
		}
	}
	if _, ok := nativeActions[command]; ok {
		return command
	}
	if strings.HasPrefix(command, "select-window -t :=") && len(command) == len("select-window -t :=1") {
		return command
	}
	verb, _, _ := strings.Cut(command, " ")
	return "unsupported " + verb
}

func tmuxPickerExec(binary string) string {
	return "exec env AX_ORIGIN_TMUX_PANE=#{pane_id} " + binary + " pick"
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
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	args := []string{"bind-key", "-T", "prefix", "a", "display-popup", "-EE", "-w", "90%", "-h", "85%", "-d", "#{pane_current_path}", tmuxPickerExec(shell.QuotePosix(exe))}
	if !prefixes["C-s"] {
		args = append(args, ";", "set-option", "-g", "prefix2", "C-s")
	}
	_, err = tmuxRun("", args...)
	return err
}
