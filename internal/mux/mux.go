package mux

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/google/uuid"
)

const submitDelay = 150 * time.Millisecond

type Multiplexer interface {
	Active() bool
	HasWindows() bool
	Open(dir, title, cmd, sessionID, target string, focus bool) error
	Panes() []Pane
	Focus(window string) error
	Send(sessionID, text string, enter bool) error
	Interrupt(sessionID string) error
	PaneTail(sessionID string, lines int) string
	MoveWindow(sessionID, target string) error
	CloseWindow(sessionID string) error
}

type Pane struct {
	ID        string
	SessionID string
	Window    string
	Locator   string
	Tag       string
	Start     string
	Cmd       string
	Cwd       string
	PID       int
}

func (p Pane) Target() string { return cmp.Or(p.ID, p.Window, p.Locator) }

func New(name string) Multiplexer {
	switch name {
	case "zellij":
		return zellij{}
	case "process", "none":
		return none{}
	default:
		return defaultMux(name)
	}
}

func EffectiveName(name string) string {
	return effectiveName(name, runtime.GOOS)
}

func effectiveName(name, goos string) string {
	switch name {
	case "process":
		return "none"
	case "zellij", "none", "tmux":
		return name
	}
	if goos == "windows" {
		return "none"
	}
	return "tmux"
}

func resolvePrefix(raw string) string {
	switch raw {
	case "":
		return "ax:"
	case "off":
		return ""
	default:
		return raw
	}
}

func namePrefix() string {
	cfg, _ := config.Load()
	return resolvePrefix(cfg.MuxPrefix)
}

func prefixName(name string) string {
	if name == "" {
		return name
	}
	if p := namePrefix(); p != "" && !strings.HasPrefix(name, p) {
		return p + name
	}
	return name
}

type none struct{}

var errNoMux = errors.New("no multiplexer backend; run inside tmux or configure a multiplexer")

func (none) Active() bool                            { return false }
func (none) HasWindows() bool                        { return false }
func (none) Open(_, _, _, _, _ string, _ bool) error { return errNoMux }
func (none) Panes() []Pane                           { return nil }
func (none) Focus(string) error                      { return errNoMux }
func (none) Send(string, string, bool) error         { return errNoMux }
func (none) Interrupt(string) error                  { return errNoMux }
func (none) PaneTail(string, int) string             { return "" }
func (none) MoveWindow(string, string) error         { return errNoMux }
func (none) CloseWindow(string) error                { return errNoMux }

type tmux struct{}

func (tmux) Active() bool     { return os.Getenv("TMUX") != "" }
func (tmux) HasWindows() bool { return true }

func (t tmux) Open(dir, title, cmd, sessionID, target string, focus bool) error {
	if strings.TrimSpace(cmd) == "" {
		return fmt.Errorf("refusing to open empty tmux command for session %s", sessionID)
	}

	target = prefixName(target)
	var stray string
	if target != "" {
		var err error
		if stray, err = ensureSession(target); err != nil {
			return err
		}
	}

	cmd, cleanup, err := spillLongCmd(cmd)
	if err != nil {
		return err
	}
	wid, err := tmuxOutput(windowArgs(dir, prefixName(title), cmd, target, focus)...)
	if err != nil {
		cleanup()
		return err
	}
	if wid != "" && sessionID != "" {
		if err := runTmux("set-option", "-p", "-t", wid, "@ax_session", sessionID); err != nil {
			return err
		}
	}

	killStrayWindow(stray)
	if target != "" && focus {
		focusTarget := wid
		if focusTarget == "" {
			focusTarget = tmuxSessionName(target)
		}
		return runTmux(switchClientArgs(focusTarget)...)
	}
	return nil
}

func tmuxOutput(args ...string) (string, error) {
	out, err := exec.Command("tmux", args...).CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		return "", fmt.Errorf("tmux %s: %w: %s", args[0], err, text)
	}
	return text, nil
}

func runTmux(args ...string) error {
	_, err := tmuxOutput(args...)
	return err
}

func windowArgs(dir, title, cmd, target string, focus bool) []string {
	args := []string{"new-window", "-P", "-F", "#{pane_id}"}
	if !focus {
		args = append(args, "-d")
	}
	args = append(args, "-n", title)
	if dir != "" {
		args = append(args, "-c", dir)
	}
	if target != "" {
		args = append(args, "-t", tmuxSessionName(target)+":")
	}
	return append(args, cmd)
}

const spillCmdThreshold = 12 * 1024

func spillLongCmd(cmd string) (out string, cleanup func(), err error) {
	if len(cmd) <= spillCmdThreshold {
		return cmd, func() {}, nil
	}
	f, err := os.CreateTemp("", "ax-win-*.sh")
	if err != nil {
		return "", func() {}, fmt.Errorf("tmux new-window: spill command: %w", err)
	}

	if _, err := fmt.Fprintf(f, "rm -f \"$0\"\n%s\n", cmd); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", func() {}, fmt.Errorf("tmux new-window: spill command: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return "", func() {}, fmt.Errorf("tmux new-window: spill command: %w", err)
	}
	name := f.Name()
	return "sh " + shell.QuotePosix(name), func() { os.Remove(name) }, nil
}

func tmuxSessionName(s string) string {
	return strings.NewReplacer(":", "_", ".", "_").Replace(s)
}

func ensureSession(target string) (stray string, err error) {
	sessName := tmuxSessionName(target)
	if exec.Command("tmux", "has-session", "-t", "="+sessName).Run() == nil {
		return "", nil
	}
	return tmuxOutput("new-session", "-d", "-s", sessName, "-P", "-F", "#{window_id}")
}

func killStrayWindow(stray string) {
	if stray == "" {
		return
	}
	exec.Command("tmux", "kill-window", "-t", stray).Run()
}

func SessionPane(panes []Pane, id string) (Pane, bool) {
	var fallback Pane
	if id == "" {
		return fallback, false
	}
	for _, p := range panes {
		if p.SessionID == id {
			if p.Tag == id {
				return p, true
			}
			if fallback.Locator == "" {
				fallback = p
			}
		}
	}
	return fallback, fallback.Locator != ""
}

func isInteractiveShell(cmd string) bool {
	switch strings.ToLower(strings.TrimSpace(cmd)) {
	case "sh", "bash", "zsh", "fish", "pwsh", "powershell", "powershell.exe", "cmd", "cmd.exe", "nu", "xonsh":
		return true
	}
	return false
}

func Live(panes []Pane) map[string]string {
	located := make(map[string]string, len(panes))
	for _, p := range panes {
		if p.SessionID != "" && located[p.SessionID] == "" {
			located[p.SessionID] = p.Locator
		}
	}
	return located
}

func identifyPanes(panes []Pane, checkStale bool) []Pane {
	cfg, _ := config.Load()
	names := cfg.HarnessNames()
	for i, p := range panes {
		panes[i].SessionID = paneSessionID(p, names, checkStale)
	}
	return panes
}

func paneSessionID(p Pane, names map[string]bool, checkStale bool) string {
	if p.Tag != "" && (!checkStale || !isInteractiveShell(p.Cmd)) {
		return p.Tag
	}
	id := sessionIDFromCmd(p.Start, names)
	if p.Tag != "" && id == p.Tag || p.Tag == "" && !isInteractiveShell(p.Cmd) {
		return id
	}
	return ""
}

func sessionIDFromCmd(cmd string, names map[string]bool) string {
	commands, err := shell.Commands(cmd)
	if err != nil {
		return ""
	}
	id := ""
	for _, args := range commands {
		name := filepath.Base(args[0])
		ax := name == "ax" || name == "ax.exe"
		if !names[name] && !ax {
			continue
		}
		for i := 1; i < len(args); i++ {
			if args[i] == "--" {
				break
			}
			flag, value, inline := strings.Cut(args[i], "=")
			switch flag {
			case "--resume", "--conversation", "-r", "--session", "--session-id", "resume":
			case "attach":
				if !ax {
					continue
				}
			default:
				continue
			}
			if !inline && i+1 < len(args) {
				i++
				value = args[i]
			}
			value = sessionArgumentID(value)
			if value == "" || strings.HasPrefix(value, "-") || id != "" && value != id {
				return ""
			}
			id = value
		}
	}
	return id
}

func sessionArgumentID(value string) string {
	if strings.HasSuffix(value, ".jsonl") {
		base := strings.TrimSuffix(filepath.Base(strings.ReplaceAll(value, "\\", "/")), ".jsonl")
		if len(base) == 36 || len(base) > 36 && strings.ContainsRune("_-", rune(base[len(base)-37])) {
			candidate := base[len(base)-36:]
			if _, err := uuid.Parse(candidate); err == nil {
				return candidate
			}
		}
	}
	return value
}

func tmuxStartCommand(raw string) string {
	if commands, err := shell.Commands(raw); err == nil && len(commands) == 1 && len(commands[0]) == 1 {
		return commands[0][0]
	}
	return raw
}

func (tmux) Panes() []Pane {
	out, err := exec.Command("tmux", "list-panes", "-a", "-F",
		"#{pane_id}\t#{session_name}\t#{window_index}\t#{pane_index}\t#{window_id}\t#{@ax_session}\t#{pane_current_command}\t#{pane_current_path}\t#{pane_pid}\t#{pane_dead}\t#{pane_start_command}").Output()
	if err != nil {
		return nil
	}
	var ps []Pane
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		f := strings.SplitN(line, "\t", 11)
		if len(f) < 11 || f[9] != "0" {
			continue
		}
		pid, _ := strconv.Atoi(f[8])
		pane := Pane{
			ID:      f[0],
			Window:  f[4],
			Locator: f[1] + ":" + f[2] + "." + f[3],
			Tag:     strings.TrimSpace(f[5]),
			Cmd:     f[6],
			Cwd:     f[7],
			PID:     pid,
			Start:   tmuxStartCommand(f[10]),
		}
		ps = append(ps, pane)
	}
	return identifyPanes(ps, true)
}

func (tmux) Focus(window string) error {
	if strings.HasPrefix(window, "%") || strings.Contains(window, ".") {
		if err := runTmux("select-pane", "-t", window); err != nil {
			return err
		}
	}
	if os.Getenv("TMUX") == "" {
		return runTmux("select-window", "-t", window)
	}
	return runTmux(switchClientArgs(window)...)
}

func switchClientArgs(target string) []string {
	args := []string{"switch-client"}
	if client := currentTmuxClient(); client != "" {
		args = append(args, "-c", client)
	}
	return append(args, "-t", target)
}

func currentTmuxClient() string {
	if os.Getenv("TMUX") == "" {
		return ""
	}

	if client := currentTmuxClientFromDisplayMessage(); client != "" {
		return client
	}
	pane := os.Getenv("TMUX_PANE")
	if pane == "" {
		return ""
	}
	out, err := exec.Command("tmux", "list-clients", "-F", "#{client_name}\t#{pane_id}").Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		f := strings.SplitN(line, "\t", 2)
		if len(f) == 2 && f[1] == pane {
			return f[0]
		}
	}
	return ""
}

func currentTmuxClientFromDisplayMessage() string {
	out, err := exec.Command("tmux", "display-message", "-p", "#{client_name}").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

var pasteSequence atomic.Uint64

func (t tmux) Send(sessionID, text string, enter bool) error {
	p, ok := SessionPane(t.Panes(), sessionID)
	if !ok {
		return fmt.Errorf("session %q not open in tmux", sessionID)
	}

	if isInteractiveShell(p.Cmd) {
		return fmt.Errorf("session %q: pane foreground is a shell (%s), not the harness; refusing to type into it — the text would run as shell commands", sessionID, p.Cmd)
	}

	if strings.Contains(text, "\n") {
		buffer := fmt.Sprintf("axsend-%d-%d-%d", os.Getpid(), time.Now().UnixNano(), pasteSequence.Add(1))
		if err := runTmux("set-buffer", "-b", buffer, "--", text); err != nil {
			return err
		}
		defer exec.Command("tmux", "delete-buffer", "-b", buffer).Run()
		if err := runTmux("paste-buffer", "-d", "-p", "-b", buffer, "-t", p.Target()); err != nil {
			return err
		}
	} else if text != "" {
		if err := runTmux("send-keys", "-t", p.Target(), "-l", "--", text); err != nil {
			return err
		}
	}
	if enter {
		if text != "" {
			time.Sleep(submitDelay)
		}
		return runTmux("send-keys", "-t", p.Target(), "Enter")
	}
	return nil
}

func (t tmux) Interrupt(sessionID string) error {
	p, ok := SessionPane(t.Panes(), sessionID)
	if !ok {
		return fmt.Errorf("session %q not open in tmux", sessionID)
	}
	if isInteractiveShell(p.Cmd) {
		return fmt.Errorf("session %q: pane foreground is a shell (%s), not the harness", sessionID, p.Cmd)
	}
	return runTmux("send-keys", "-t", p.Target(), "C-c")
}

func (t tmux) MoveWindow(sessionID, target string) error {
	p, ok := SessionPane(t.Panes(), sessionID)
	if !ok {
		return fmt.Errorf("no window running %s", sessionID)
	}
	target = prefixName(target)
	stray, err := ensureSession(target)
	if err != nil {
		return err
	}
	if err := runTmux("move-window", "-d", "-s", p.Target(), "-t", tmuxSessionName(target)+":"); err != nil {
		return err
	}

	killStrayWindow(stray)
	return nil
}

func (t tmux) CloseWindow(sessionID string) error {
	p, ok := SessionPane(t.Panes(), sessionID)
	if !ok {
		return fmt.Errorf("no window running %s", sessionID)
	}
	return runTmux(closeWindowArgs(p.Target())...)
}

func closeWindowArgs(window string) []string {
	if strings.HasPrefix(window, "%") {
		return []string{"kill-pane", "-t", window}
	}
	return []string{"kill-window", "-t", window}
}

func (t tmux) PaneTail(sessionID string, lines int) string {
	p, ok := SessionPane(t.Panes(), sessionID)
	if !ok {
		return ""
	}
	out, err := exec.Command("tmux", "capture-pane", "-p", "-t", p.Target(), "-S", "-"+strconv.Itoa(lines)).Output()
	if err != nil {
		return ""
	}
	return string(out)
}
