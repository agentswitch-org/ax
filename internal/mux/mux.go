package mux

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/config"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/google/uuid"
)

const submitDelay = 200 * time.Millisecond

var ErrSessionInUse = errors.New("Codex already has this thread open in another terminal")

var ErrThreadUnverified = errors.New("codex screen does not identify the active thread")

var ErrTextStaged = errors.New("text reached the terminal. Check the conversation and draft before retrying")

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

type ScreenReader interface {
	ReadScreen(target string) (string, error)
}

type EndpointOpener interface {
	OpenWithEndpoint(dir, title, cmd, sessionID, target, endpoint string, focus bool) error
}

type Pane struct {
	Agent, AgentName, AgentStatus string
	CodexOpenElsewhere            bool
	ScreenModel                   string // structured live footer, not a Session ID
	ScreenThreadID                string
	ScreenObserved                bool
	ScreenInput                   bool // visible confirmation dialog
	ScreenAt                      time.Time
	ScreenWorkingAt               time.Time
	ScreenContext                 string // Pi's displayed percent/limit, not an exact token count
	StatusAt                      time.Time
	OutputAt                      time.Time // terminal output, not a harness status or turn signal
	CompletedTurns                uint64
	Location                      Location
	WindowIndex                   int
	WindowLayout                  string
	PaneIndex                     int
	ID                            string
	SessionID                     string
	Window                        string
	Locator                       string
	Tag                           string
	Endpoint                      string
	Start                         string
	Cmd                           string
	Cwd                           string
	Title                         string
	TTY                           string
	HistorySize                   int
	PID                           int
	rootPID                       int
	rawCmd                        string
	Dead                          bool
	Managed                       bool // PID is the attached terminal client, not the supervised harness.
	SessionVerified               bool
	fgRejected                    bool
	unverifiedStart               bool
	paneUnverified                bool
	paneUnverifiedIDs             string
	paneUnverifiedPi              bool
	foreignTag                    string
	fgCwd                         string
}

func (p *Pane) markUnverified(id string) {
	if id == "" {
		return
	}
	p.paneUnverified = true
	if p.paneUnverifiedIDs == "" {
		p.paneUnverifiedIDs = id
		return
	}
	if !p.hasUnverifiedID(id) {
		p.paneUnverifiedIDs += "\x00" + id
	}
}

func (p Pane) hasUnverifiedID(id string) bool {
	if p.paneUnverifiedIDs == "" || id == "" {
		return false
	}
	return strings.Contains("\x00"+p.paneUnverifiedIDs+"\x00", "\x00"+id+"\x00")
}

func (p Pane) Shell() bool { return isInteractiveShell(p.Cmd) }

func IsInteractiveShell(cmd string) bool { return isInteractiveShell(cmd) }

func (p Pane) Target() string { return cmp.Or(p.ID, p.Window, p.Locator) }

func New(name string) Multiplexer {
	return newMux(name, nil)
}

func newMux(name string, cfg *config.Config) Multiplexer {
	eff := effectiveNameForConfig(name, runtime.GOOS, cfg)
	switch eff {
	case "rex":
		if !rexCaller() {
			if r, ok := probedRex(); ok {
				return r
			}
		}
		return currentRex()
	case "tern":
		return currentTern()
	case "zellij":
		return zellij{}
	case "herdr-app":
		return desktop{}
	case "herdr":
		return currentHerdr()
	case "tmux":
		return tmux{}
	case "none":
		return none{}
	default:
		if fn := lookupFactory(eff); fn != nil {
			return fn()
		}
		if a, ok := resolveMuxAdapter(eff, cfg); ok {
			return newExternalMux(a, cfg)
		}
		return none{}
	}
}

func EffectiveName(name string) string {
	return effectiveName(name, runtime.GOOS)
}

func effectiveName(name, goos string) string {
	return effectiveNameForConfig(name, goos, nil)
}

func effectiveNameForConfig(name, goos string, cfg *config.Config) string {
	switch name {
	case "process":
		return "none"
	case "rex", "tern", "zellij", "none", "tmux", "herdr", "herdr-app":
		return name
	}
	if name != "" {
		if lookupFactory(name) != nil {
			return name
		}
		if _, ok := resolveMuxAdapter(name, cfg); ok {
			return name
		}
	}
	if host := detectedName(goos); host != "" {
		return host
	}
	if goos == "windows" {
		return "none"
	}
	return "tmux"
}

func DetectedName() string {
	return detectedName(runtime.GOOS)
}

func detectedName(goos string) string {
	if currentHerdr().Active() {
		return "herdr"
	}
	if desktopCaller() {
		return "herdr-app"
	}
	if (zellij{}).Active() {
		return "zellij"
	}
	if goos != "windows" && (tmux{}).Active() {
		return "tmux"
	}
	if goos != "windows" && rexCaller() {
		return "rex"
	}
	if goos != "windows" && ternCaller() {
		return "tern"
	}
	return ""
}

func CurrentPane(name string) string {
	if t, ok := New(name).(paneTracker); ok {
		return t.currentPane()
	}
	return ""
}

func prefixName(name string) string {
	cfg, _ := config.Load()
	return prefixedName(name, cfg.MuxPrefix, "ax:")
}

func prefixedName(name, configured, fallback string) string {
	prefix := cmp.Or(configured, fallback)
	if name == "" || prefix == "off" || strings.HasPrefix(name, prefix) {
		return name
	}
	return prefix + name
}

type none struct{}

var errNoMux = errors.New("no active Client; run inside tmux or configure a Client")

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
	return t.OpenWithEndpoint(dir, title, cmd, sessionID, target, "", focus)
}

func (t tmux) OpenWithEndpoint(dir, title, cmd, sessionID, target, endpoint string, focus bool) error {
	if strings.TrimSpace(cmd) == "" {
		return fmt.Errorf("refusing to open empty tmux command for session %s", sessionID)
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	dir, err = resolveRemoteLaunchDir(cfg, sessionID, endpoint, dir, "remote tmux launch")
	if err != nil {
		return err
	}
	ep := cmp.Or(endpoint, remoteEndpointTagForSessionInDir(cfg, sessionID, dir))
	cmd, err = tmuxWindowCommandWithEndpoint(cmd, sessionID, ep, cfg)
	if err != nil {
		return err
	}

	target = prefixedName(target, cfg.MuxPrefix, "ax-")
	if target == "" && os.Getenv("TMUX") == "" {
		if err := runTmux("list-sessions"); isNoTmuxServerErr(err) {
			target = "ax"
		}
	}
	var stray string
	if target != "" {
		var err error
		if stray, err = ensureSession(target); err != nil {
			return err
		}
		defer killStrayWindow(stray)
	}

	cmd, cleanup, err := spillLongCmd(cmd)
	if err != nil {
		return err
	}
	winTarget := target
	if winTarget == "" && os.Getenv("TMUX") != "" {
		if _, _, callingSession := tmuxPopupAddress(os.Getenv("TMUX")); callingSession != "" {
			winTarget = callingSession
		}
	}
	wid, err := tmuxOutput(windowArgs(dir, prefixedName(title, cfg.MuxPrefix, ""), cmd, winTarget, focus)...)
	if err != nil {
		cleanup()
		return err
	}
	if wid != "" && sessionID != "" {
		tagTmuxPane(wid, sessionID, ep)
	}
	rememberPane("tmux", "", wid, sessionID)
	if target != "" && focus {
		focusTarget := wid
		if focusTarget == "" {
			focusTarget = tmuxSessionName(target)
		}
		return runTmux(switchClientArgs(focusTarget)...)
	}
	return nil
}

func tmuxPaneDiedHook() string {
	return `set-hook -pu pane-died; set-option -pu @ax_session; set-option -pu @ax_endpoint; ` +
		`if-shell -F "#{&&:#{pane_dead_status},#{!=:#{pane_dead_status},0}}" "capture-pane -S -20 -b ax-exit; set-option -p @ax_exit_err 1"; ` +
		`respawn-pane /bin/sh -c 'err=$(tmux show-options -pv -t "$TMUX_PANE" @ax_exit_err 2>/dev/null); tmux set-option -pu -t "$TMUX_PANE" @ax_exit_err 2>/dev/null; if [ "$err" = 1 ]; then tmux show-buffer -b ax-exit 2>/dev/null | grep -v "^Pane is dead" | awk NF | tail -n 12 >&2; tmux delete-buffer -b ax-exit 2>/dev/null; printf "\nax: session exited with an error.\n" >&2; fi; exec "${SHELL:-/bin/sh}" -l'; ` +
		`set-option -pu remain-on-exit`
}

func tmuxWindowCommandWithEndpoint(cmd, sessionID, endpoint string, cfg config.Config) (string, error) {
	var setup []string
	if sessionID != "" {
		setup = append(setup, `set-option -p -t "$TMUX_PANE" @ax_session `+shell.QuotePosix(sessionID))
		if endpoint != "" {
			setup = append(setup, `set-option -p -t "$TMUX_PANE" @ax_endpoint `+shell.QuotePosix(endpoint))
		} else {
			setup = append(setup, `set-option -pu -t "$TMUX_PANE" @ax_endpoint`)
		}
	}
	if !cfg.TmuxCloseOnExit && !cfg.MuxCloseOnExit {
		hook := tmuxPaneDiedHook()
		setup = append(setup, `set-option -p -t "$TMUX_PANE" remain-on-exit on`, `set-hook -p -t "$TMUX_PANE" pane-died `+shell.QuotePosix(hook))
	}
	if len(setup) == 0 {
		return cmd, nil
	}
	binary, err := tmuxExecutable()
	if err != nil {
		return "", err
	}
	return shell.QuotePosix(binary) + " " + strings.Join(setup, ` \; `) + " && {\n" + cmd + "\n}", nil
}

const muxCmdTimeout = 5 * time.Second

// Rex launches the picker without a login shell, in the source block's cwd.
// Don't run a mise shim there: project settings could select a different
// executable. Use only an unambiguous installed version, not a moving alias.
func tmuxExecutable() (string, error) {
	path, err := exec.LookPath("tmux")
	if !rexCaller() {
		return path, err
	}
	home := os.Getenv("HOME")
	data := cmp.Or(os.Getenv("XDG_DATA_HOME"), filepath.Join(home, ".local", "share"))
	mise := cmp.Or(os.Getenv("MISE_DATA_DIR"), filepath.Join(data, "mise"))
	if err == nil && filepath.IsAbs(path) && (os.Getenv("AX_REX_ORIGIN") == "" || path != filepath.Join(mise, "shims", "tmux")) {
		return path, nil
	}
	// Never search relative to the picker, even with GODEBUG=execerrdot=0.
	if filepath.IsAbs(home) {
		if bin, err := filepath.EvalSymlinks(filepath.Join(home, ".local", "bin", "tmux")); err == nil && filepath.Base(bin) == "tmux" {
			if bin, err := exec.LookPath(bin); err == nil {
				return bin, nil
			}
		}
	}
	if filepath.IsAbs(mise) {
		root := filepath.Join(mise, "installs", "tmux")
		versions, _ := os.ReadDir(root)
		var installed string
		for _, v := range versions {
			if !v.IsDir() || !isVersionSuffix(v.Name()) {
				continue
			}
			for _, sub := range []string{"", "bin"} {
				bin := filepath.Join(root, v.Name(), sub, "tmux")
				if info, err := os.Lstat(bin); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
					if installed != "" {
						return "", errors.New("multiple tmux installations; run ax from Rex with tmux on PATH")
					}
					installed = bin
				}
			}
		}
		if installed != "" {
			return installed, nil
		}
	}
	return "", &exec.Error{Name: "tmux", Err: exec.ErrNotFound}
}

func tmuxOutput(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), muxCmdTimeout)
	defer cancel()
	bin, err := tmuxExecutable()
	if err != nil {
		return "", err
	}
	out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		return "", fmt.Errorf("tmux %s: %w: %s", args[0], err, text)
	}
	return text, nil
}

func tmuxStdout(args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), muxCmdTimeout)
	defer cancel()
	bin, err := tmuxExecutable()
	if err != nil {
		return nil, err
	}
	return exec.CommandContext(ctx, bin, args...).Output()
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
	args = append(args, "-n", tmuxLiteralName(title))
	if dir != "" {
		args = append(args, "-c", tmuxLiteralName(dir))
	}
	if target != "" {
		args = append(args, "-t", tmuxSessionName(target)+":")
	}
	return append(args, "/bin/sh", "-c", cmd)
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
	if _, err := tmuxStdout("has-session", "-t", "="+sessName); err == nil {
		return "", nil
	}
	return tmuxOutput("new-session", "-d", "-s", tmuxLiteralName(sessName), "-P", "-F", "#{window_id}")
}

func killStrayWindow(stray string) {
	if stray == "" {
		return
	}
	if err := runTmux("kill-window", "-t", stray); err != nil {
		axlog.Printf("tmux cleanup %s: %v", stray, err)
	}
}

func SessionPane(panes []Pane, id string) (Pane, bool) {
	var fallback Pane
	var idFallback Pane
	if id == "" {
		return fallback, false
	}
	var harnesses []config.Harness
	var names map[string]bool
	cfgLoaded := false
	loadCfg := func() (map[string]bool, []config.Harness) {
		if !cfgLoaded {
			cfgLoaded = true
			if cfg, err := config.Load(); err == nil {
				harnesses = cfg.Harnesses
				names = cfg.HarnessNames()
			} else {
				names = harnessNamesFromHarnesses(nil)
			}
		}
		return names, harnesses
	}
	var screenRejectedPaneID map[string]bool
	for _, p := range panes {
		if p.ID != "" && p.ScreenObserved && !p.SessionVerified && p.ScreenThreadID != "" && p.ScreenThreadID != id {
			if screenRejectedPaneID == nil {
				screenRejectedPaneID = map[string]bool{}
			}
			screenRejectedPaneID[p.ID] = true
		}
	}
	for _, p := range panes {
		if p.CodexOpenElsewhere || (p.ID != "" && screenRejectedPaneID[p.ID]) {
			continue
		}
		if p.SessionID == id {
			if IsOMPPane(p) && !VerifiedOMP(p, id) {
				continue
			}
			if p.ScreenObserved && !p.SessionVerified && p.ScreenThreadID != "" && p.ScreenThreadID != id {
				continue
			}
			if p.Tag == id {
				return p, true
			}
			if fallback.Locator == "" {
				fallback = p
			}
			continue
		}
		if idFallback.Locator != "" {
			continue
		}
		if p.ID == id {
			idFallback = p
			continue
		}
		if !strings.Contains(id, "/") && p.SessionID == "" && p.Tag == id && !p.fgRejected && !p.paneUnverifiedPi && !isInteractiveShell(p.Cmd) && !interpreter(p.Cmd) && !(p.ScreenObserved && p.ScreenThreadID != id) {
			n, hs := loadCfg()
			if !IsOMPPane(p) && !isOpenCodePaneForConfig(p, n, hs) && !isFormatPaneForConfig(p, n, hs, "pi") && !isNonInteractivePaneStart(p, cmp.Or(p.harnessForConfig(n, hs), normalizeExecBase(p.Cmd)), hs) {
				idFallback = p
			}
		}
	}
	if fallback.Locator != "" {
		return fallback, true
	}
	return idFallback, idFallback.Locator != ""
}

var interactiveShellNames = []string{
	"sh", "bash", "zsh", "fish", "ksh", "dash", "ash", "tcsh", "csh",
	"pwsh", "powershell", "powershell.exe", "cmd", "cmd.exe", "nu", "xonsh",
}

func isInteractiveShell(cmd string) bool {
	return slices.Contains(interactiveShellNames, strings.ToLower(strings.TrimSpace(cmd)))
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

func (p Pane) Harness(names map[string]bool) string {
	return p.harnessForConfig(names, nil)
}

func (p Pane) HarnessForConfig(names map[string]bool, harnesses []config.Harness) string {
	return p.harnessForConfig(names, harnesses)
}

func findHarnessInStart(start string, names map[string]bool, getHarnesses func() []config.Harness, checkInteractive, exactArgv bool) string {
	commands, _ := shell.Commands(start)
	for _, raw := range commands {
		argv := unwrapEnvFields(raw)
		if len(argv) == 0 {
			continue
		}
		base := filepath.Base(argv[0])
		if !interpreter(base) && names[base] {
			if checkInteractive && isNonInteractiveHarnessArgv(base, argv, getHarnesses(), exactArgv) {
				continue
			}
			return base
		}
		if interpreter(base) {
			if script, ok := interpreterScriptArg(base, argv[1:]); ok {
				hs := getHarnesses()
				if hName := matchInterpreterScriptHarness(script, names, hs); hName != "" {
					if checkInteractive && isNonInteractiveHarnessArgv(hName, argv, hs, exactArgv) {
						continue
					}
					return hName
				}
			}
		}
	}
	return ""
}

func (p Pane) harnessForConfig(names map[string]bool, harnesses []config.Harness) string {
	if p.Agent != "" {
		return p.Agent
	}
	if p.fgRejected || p.Shell() {
		return ""
	}
	loadHarnesses := func() []config.Harness {
		if harnesses != nil {
			return harnesses
		}
		if cfg, err := config.Load(); err == nil {
			harnesses = cfg.Harnesses
		}
		return harnesses
	}
	if cmd := filepath.Base(p.Cmd); !interpreter(cmd) && names[cmd] {
		if isNonInteractivePaneStart(p, cmd, loadHarnesses()) {
			return ""
		}
		return cmd
	}
	if interpreter(p.Cmd) {
		return findHarnessInStart(p.Start, names, loadHarnesses, true, !p.unverifiedStart)
	}
	return ""
}

func hasPlainWordAfter(args []string) bool {
	for _, tok := range args {
		if tok == "--" {
			return false
		}
		if !strings.HasPrefix(tok, "-") {
			return true
		}
	}
	return false
}

func isCodexValueFlag(flag string) bool {
	switch flag {
	case "--model", "-m", "--config", "-c", "--cd", "-C", "--sandbox", "-s",
		"--ask-for-approval", "-a", "--profile", "-p", "--enable", "--disable",
		"--image", "-i", "--add-dir", "--local-provider", "--remote",
		"--remote-auth-token-env", "--env":
		return true
	}
	return false
}

func isGeneralHarnessValueFlag(flag string) bool {
	switch flag {
	case "-m", "--model", "-s", "--session", "--session-id", "-r", "--resume",
		"--conversation", "--agent", "--title", "--dir", "--cwd", "-C", "--cd",
		"--port", "--hostname", "--log-level", "-f", "--file", "--provider",
		"--thinking", "--permission-mode", "--effort", "--add-dir", "--tools",
		"--allowedTools", "--allowed-tools", "--disallowedTools",
		"--system-prompt", "--append-system-prompt", "--output-format",
		"--input-format", "--mcp-config", "--settings", "--setting-sources",
		"--fallback-model", "--max-turns", "--max-budget-usd", "--extension",
		"-e", "--config", "--profile":
		return true
	}
	return false
}

// isNonInteractiveHarnessArgv reports whether argv invokes a known helper,
// daemon, server, or one-shot subcommand/flag of harnessName rather than an
// interactive TUI Session. When exactArgv is false (flattened ps output),
// ordinary English words that could begin a prompt require no trailing plain
// prose words, while unambiguous daemon/server subcommands and flags still match.
func isNonInteractiveHarnessArgv(harnessName string, argv []string, harnesses []config.Harness, exactArgv bool) bool {
	if len(argv) == 0 {
		return false
	}
	execArgs := unwrapEnvFields(argv)
	if len(execArgs) == 0 {
		return false
	}
	argStart := 1
	if bin := filepath.Base(execArgs[0]); interpreter(bin) {
		_, idx := interpreterScriptArgIndex(bin, execArgs[1:])
		if idx < 0 {
			return false
		}
		argStart = idx + 2
	}
	if argStart >= len(execArgs) {
		return false
	}
	args := execArgs[argStart:]
	format := formatForHarnessName(harnessName, harnesses)
	if format == "" {
		format = strings.ToLower(strings.TrimSpace(harnessName))
	}
	if format == "codex" {
		for _, arg := range args {
			if arg == "--" {
				break
			}
			flag, _, _ := strings.Cut(arg, "=")
			if flag == "-h" || flag == "--help" || flag == "-V" || flag == "--version" {
				return true
			}
		}
		for i := 0; i < len(args); i++ {
			arg := args[i]
			if arg == "--" {
				return false
			}
			flag, _, hasEq := strings.Cut(arg, "=")
			if isCodexValueFlag(flag) {
				if !hasEq && i+1 < len(args) {
					i++
				}
				continue
			}
			if strings.HasPrefix(arg, "-") {
				continue
			}
			switch arg {
			case "resume", "fork":
				return false
			case "app-server", "mcp-server", "exec-server", "mcp", "remote-control",
				"migrate-rollouts", "migrate-nfs-db", "completion", "doctor":
				return true
			case "exec", "e", "review", "login", "logout", "plugin", "agents", "app",
				"update", "sandbox", "debug", "queue", "archive", "delete",
				"unarchive", "features", "help":
				return exactArgv || !hasPlainWordAfter(args[i+1:])
			}
			return false
		}
		return false
	}
	ompSelected := format == "omp" && live.OMPHasSelector(args)
	if ompSelected {
		args = args[2:]
	}
	seenPositional := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return false
		}
		flag, _, hasEq := strings.Cut(arg, "=")
		switch flag {
		case "--print", "-p", "--help", "-h", "--version", "-V", "--non-interactive", "--headless":
			return true
		case "--mode", "--export", "--list-models":
			if format == "pi" || format == "omp" {
				return true
			}
		case "--prompt":
			if format == "antigravity" || format == "grok" {
				return true
			}
		}
		if strings.HasPrefix(arg, "-") {
			if isGeneralHarnessValueFlag(flag) && !hasEq && i+1 < len(args) {
				i++
			}
			continue
		}
		if seenPositional {
			continue
		}
		seenPositional = true
		switch format {
		case "opencode":
			switch arg {
			case "serve", "web", "acp", "mcp", "completion", "uninstall", "upgrade", "debug", "db":
				return true
			case "run", "auth", "models", "agent", "session", "stats", "export", "import", "github":
				return exactArgv || !hasPlainWordAfter(args[i+1:])
			}
		case "claude":
			switch arg {
			case "mcp", "setup-token", "doctor", "remote-control":
				return true
			case "auth", "plugin", "agents", "install", "update", "upgrade":
				return exactArgv || !hasPlainWordAfter(args[i+1:])
			}
		case "omp", "pi":
			if format == "omp" && live.OMPUtility(arg) {
				return exactArgv || !hasPlainWordAfter(args[i+1:])
			}
			if ompSelected {
				continue // e.g. "list" is a prompt; later flags can still select print mode.
			}
			switch arg {
			case "serve", "rpc", "mcp", "daemon":
				return true
			case "session", "install", "remove", "update", "list", "config", "stats", "export":
				return exactArgv || !hasPlainWordAfter(args[i+1:])
			}
		default:
			switch arg {
			case "app-server", "mcp-server", "exec-server", "serve", "acp", "rpc", "daemon":
				return true
			}
		}
	}
	return false
}

// paneCandidateHarness identifies the harness name a pane's foreground command
// or argv appears to invoke by executable/script name alone, before applying
// non-interactive helper/daemon exclusions.
func paneCandidateHarness(p Pane, argv []string, names map[string]bool, harnesses []config.Harness) string {
	if p.Agent != "" {
		return p.Agent
	}
	cmd := filepath.Base(strings.TrimSpace(p.Cmd))
	if cmd == "" || isInteractiveShell(cmd) {
		return ""
	}
	cmdBase := normalizeExecBase(cmd)
	if !interpreter(cmd) {
		switch {
		case names[cmd]:
			return cmd
		case names[cmdBase]:
			return cmdBase
		case names["claude"] && len(argv) > 0 && isClaudeVersionedForeground(argv[0], p.PID, harnesses):
			return "claude"
		case names["grok"] && live.IsGrokBinary(cmd):
			return "grok"
		}
		if h := harnessNameForExec(cmd, harnesses); h != "" {
			return h
		}
		return ""
	}
	if len(argv) > 1 {
		if script, ok := interpreterScriptArg(cmd, argv[1:]); ok {
			if h := matchInterpreterScriptHarness(script, names, harnesses); h != "" {
				return h
			}
		}
	}
	if strings.TrimSpace(p.Start) != "" {
		return findHarnessInStart(p.Start, names, func() []config.Harness { return harnesses }, false, false)
	}
	return ""
}

func isNonInteractivePaneStart(p Pane, harnessName string, harnesses []config.Harness) bool {
	if strings.TrimSpace(p.Start) == "" || harnessName == "" {
		return false
	}
	commands, err := shell.Commands(p.Start)
	if err != nil || len(commands) == 0 {
		return false
	}
	wantName := strings.TrimSpace(harnessName)
	wantCmd := normalizeExecBase(p.Cmd)
	m, wantFmt := buildMatcherForHarness(wantName, harnesses, false, true)
	matchedAny := false
	for _, raw := range commands {
		argv := unwrapEnvFields(raw)
		if len(argv) == 0 {
			continue
		}
		bin := normalizeExecBase(argv[0])
		matches := false
		if interpreter(bin) {
			if script, ok := interpreterScriptArg(bin, argv[1:]); ok {
				sBase := filepath.Base(script)
				if m.scriptPaths[filepath.Clean(script)] || m.scriptBases[sBase] || normalizeExecBase(sBase) == normalizeExecBase(wantName) {
					matches = true
				}
			}
		} else {
			if m.execs[bin] || bin == normalizeExecBase(wantName) || (wantCmd != "" && bin == wantCmd) {
				matches = true
			} else if wantFmt == "claude" && isClaudeVersionedPath(argv[0]) {
				matches = true
			} else if wantFmt == "grok" && live.IsGrokBinary(filepath.Base(argv[0])) {
				matches = true
			}
		}
		if !matches {
			continue
		}
		matchedAny = true
		if !isNonInteractiveHarnessArgv(wantName, argv, harnesses, !p.unverifiedStart) {
			return false
		}
	}
	return matchedAny
}

func PaneCmdMayOwnTag(p Pane, names map[string]bool, harnesses []config.Harness) bool {
	return paneCmdMayOwnTagForConfig(p, names, harnesses)
}

func tmuxWindowCommandBody(start string) string {
	for _, sep := range []struct{ open, close string }{
		{`&& {\n`, `\n}`},
		{"&& {\n", "\n}"},
	} {
		if idx := strings.LastIndex(start, sep.open); idx >= 0 {
			body := start[idx+len(sep.open):]
			if end := strings.LastIndex(body, sep.close); end >= 0 {
				body = body[:end]
			}
			if sep.open == `&& {\n` {
				body = strings.NewReplacer(`\"`, `"`, `\$`, `$`, `\\`, `\`, `\n`, "\n").Replace(body)
			}
			return body
		}
	}
	return start
}

func isSpillRestoreScriptStart(start, tag string) bool {
	marker := restoreWrapperMarker(tag)
	if !strings.Contains(start, marker) {
		return false
	}
	fields := strings.Fields(start)
	if len(fields) < 2 {
		return false
	}
	if normalizeExecBase(fields[0]) != "sh" {
		return false
	}
	for _, arg := range fields[1:] {
		if strings.Contains(arg, marker) && strings.HasSuffix(strings.Trim(arg, `'"`), ".sh") {
			return true
		}
	}
	return false
}

func paneCmdLaunchedForTag(p Pane) bool {
	if p.Tag == "" || p.Cmd == "" || p.Start == "" {
		return false
	}
	want := normalizeExecBase(p.Cmd)
	if want == "" || want == "tmux" || isInteractiveShell(want) {
		return false
	}
	hasTagMarker := strings.Contains(p.Start, restoreWrapperMarker(p.Tag)) ||
		strings.Contains(p.Start, "@ax_session "+shell.QuotePosix(p.Tag)) ||
		strings.Contains(p.Start, "@ax_session "+p.Tag)
	if !hasTagMarker {
		return false
	}
	body := tmuxWindowCommandBody(p.Start)
	commands, err := shell.Commands(body)
	if err != nil {
		return false
	}
	for _, argv := range commands {
		if len(argv) > 0 && normalizeExecBase(argv[0]) == want {
			return true
		}
	}
	return false
}

func paneCmdMayOwnTag(p Pane, names map[string]bool) bool {
	return paneCmdMayOwnTagForConfig(p, names, nil)
}

func paneCmdMayOwnTagForConfig(p Pane, names map[string]bool, harnesses []config.Harness) bool {
	if p.fgRejected || isInteractiveShell(p.Cmd) {
		return false
	}
	if p.Cmd == "" || p.Agent != "" {
		return true
	}
	if p.harnessForConfig(names, harnesses) != "" {
		return true
	}
	base := normalizeExecBase(p.Cmd)
	if isNonInteractivePaneStart(p, base, harnesses) {
		return false
	}
	if base == "ax" || semverBinaryName(base) || live.IsGrokBinary(base) || base == "muse" || museBinary.MatchString(base) {
		return true
	}
	return paneCmdLaunchedForTag(p)
}

func interpreterScriptArg(bin string, args []string) (string, bool) {
	arg, idx := interpreterScriptArgIndex(bin, args)
	return arg, idx >= 0
}

func bundledShortFlagEffect(arg, inlineChars, reqValueChars, optInlineChars, colonInlineChars string) (inlineEval, takesNextArg bool) {
	if len(arg) < 2 || arg[0] != '-' || arg[1] == '-' {
		return false, false
	}
	for i := 1; i < len(arg); i++ {
		c := arg[i]
		if strings.IndexByte(inlineChars, c) >= 0 {
			return true, false
		}
		if strings.IndexByte(reqValueChars, c) >= 0 {
			return false, i == len(arg)-1
		}
		if strings.IndexByte(optInlineChars, c) >= 0 {
			return false, false
		}
		if strings.IndexByte(colonInlineChars, c) >= 0 && i+1 < len(arg) && arg[i+1] == ':' {
			return false, false
		}
	}
	return false, false
}

type interpFlagSpec struct {
	inlineChars, reqValueChars, optInlineChars, colonInlineChars string
	evalFlags, valueFlags                                        []string
}

var interpFlagSpecs = map[string]interpFlagSpec{
	"python": {
		inlineChars: "cm", reqValueChars: "WX",
		evalFlags:  []string{"-c", "-m"},
		valueFlags: []string{"-W", "-X", "--check-hash-based-pycs"},
	},
	"ruby": {
		inlineChars: "e", reqValueChars: "IrCFE", optInlineChars: "ixK", colonInlineChars: "W",
		evalFlags:  []string{"-e"},
		valueFlags: []string{"-I", "-r", "-C", "-F", "-E", "-K", "--encoding", "--external-encoding", "--internal-encoding"},
	},
	"perl": {
		inlineChars: "eE", reqValueChars: "I", optInlineChars: "MmFiDCxV", colonInlineChars: "d",
		evalFlags:  []string{"-e", "-E"},
		valueFlags: []string{"-I", "-M", "-m"},
	},
	"node": {
		inlineChars: "ep", reqValueChars: "rC",
		evalFlags:  []string{"-e", "--eval", "-p", "--print"},
		valueFlags: []string{"-r", "--require", "--import", "--loader", "--env-file", "--env-file-if-exists", "--conditions", "-C", "--input-type", "--title", "--redirect-warnings", "--diagnostic-dir"},
	},
	"bun": {
		inlineChars: "ep", reqValueChars: "rcb",
		evalFlags:  []string{"-e", "--eval", "-p", "--print"},
		valueFlags: []string{"-r", "--preload", "--env-file", "-c", "--config", "--cwd", "--conditions", "--tsconfig-override", "--define", "--loader", "-b"},
	},
	"deno": {
		valueFlags: []string{"-c", "--config", "--import-map", "--lock", "--env-file", "--cert", "--ext"},
	},
}

func interpreterScriptArgIndex(bin string, args []string) (string, int) {
	base := cmp.Or(interpreterFamily(bin), normalizeExecBase(bin))
	spec, known := interpFlagSpecs[base]
	subcommandSkipped := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "-" {
			return "", -1
		}
		if arg == "--" {
			if i+1 < len(args) {
				return args[i+1], i + 1
			}
			return "", -1
		}
		flag, _, hasEq := strings.Cut(arg, "=")
		if known {
			if base == "deno" && !subcommandSkipped && arg == "eval" {
				return "", -1
			}
			inlineEval, takesNext := bundledShortFlagEffect(arg, spec.inlineChars, spec.reqValueChars, spec.optInlineChars, spec.colonInlineChars)
			if inlineEval || slices.Contains(spec.evalFlags, flag) {
				return "", -1
			}
			if takesNext {
				i++
				continue
			}
			if slices.Contains(spec.valueFlags, flag) {
				if !hasEq {
					i++
				}
				continue
			}
		} else if flag == "-e" || flag == "--eval" || flag == "-p" || flag == "--print" {
			return "", -1
		}
		if strings.HasPrefix(arg, "-") {
			continue
		}
		if !subcommandSkipped && (base == "bun" || base == "deno") && (arg == "run" || arg == "x" || arg == "exec") {
			subcommandSkipped = true
			continue
		}
		return arg, i
	}
	return "", -1
}

func harnessCommandArgvs(h config.Harness) [][]string {
	var out [][]string
	for _, spec := range []struct {
		argv []string
		text string
	}{{h.LaunchArgv, h.Launch}, {h.ResumeArgv, h.Resume}} {
		if argv, ok := shell.LastCommandArgv(spec.argv, spec.text); ok {
			out = append(out, argv)
		}
	}
	return out
}

func harnessPinsInterpreterDir(h config.Harness) bool {
	for _, argv := range harnessCommandArgvs(h) {
		if len(argv) < 2 || !interpreter(normalizeExecBase(argv[0])) {
			continue
		}
		if arg, ok := interpreterScriptArg(argv[0], argv[1:]); ok && strings.ContainsAny(arg, `/\`) {
			return true
		}
	}
	return false
}

func matchInterpreterScriptHarness(script string, names map[string]bool, harnesses []config.Harness) string {
	if hName := harnessNameForScript(script, harnesses); hName != "" && (len(names) == 0 || names[hName]) {
		return hName
	}
	base := filepath.Base(script)
	if interpreter(base) || isInteractiveShell(base) || !names[base] {
		return ""
	}
	for _, h := range harnesses {
		if h.Name == base && harnessPinsInterpreterDir(h) {
			return ""
		}
	}
	return base
}

type formatHarnessMatcher struct {
	names                map[string]bool
	execs                map[string]bool
	scriptPaths          map[string]bool
	scriptBases          map[string]bool
	otherNonAdapterNames map[string]bool
}

func normalizeExecBase(raw string) string {
	return strings.TrimSuffix(strings.ToLower(filepath.Base(strings.TrimSpace(raw))), ".exe")
}

func buildHarnessMatcher(
	harnesses []config.Harness,
	seed formatHarnessMatcher,
	matchFn func(config.Harness) bool,
	onNonMatch func(config.Harness, *formatHarnessMatcher),
) formatHarnessMatcher {
	m := seed
	if m.names == nil {
		m.names = map[string]bool{}
	}
	if m.execs == nil {
		m.execs = map[string]bool{}
	}
	m.scriptPaths = map[string]bool{}
	m.scriptBases = map[string]bool{}
	if m.otherNonAdapterNames == nil {
		m.otherNonAdapterNames = map[string]bool{}
	}
	candBases := map[string]bool{}
	otherBases := map[string]bool{}
	for _, h := range harnesses {
		match := matchFn(h)
		if match {
			if name := strings.TrimSpace(h.Name); name != "" && !interpreter(name) && !isInteractiveShell(name) {
				m.names[name] = true
			}
		} else {
			onNonMatch(h, &m)
		}
		for _, argv := range harnessCommandArgvs(h) {
			if strings.TrimSpace(argv[0]) == "" {
				continue
			}
			bin := normalizeExecBase(argv[0])
			if interpreter(bin) {
				if arg, ok := interpreterScriptArg(bin, argv[1:]); ok {
					hasDir := strings.ContainsAny(arg, `/\`)
					sBase := filepath.Base(arg)
					if match {
						if hasDir {
							m.scriptPaths[filepath.Clean(arg)] = true
						} else if !interpreter(sBase) && !isInteractiveShell(sBase) {
							candBases[sBase] = true
						}
					} else {
						otherBases[sBase] = true
					}
				}
				continue
			}
			if match && bin != "" && !isInteractiveShell(bin) && bin != "ax" {
				m.execs[bin] = true
			}
		}
	}
	for b := range candBases {
		if !otherBases[b] {
			m.scriptBases[b] = true
		}
	}
	return m
}

func buildFormatHarnessMatcher(harnesses []config.Harness, format string) formatHarnessMatcher {
	seed := formatHarnessMatcher{
		names:                map[string]bool{format: true},
		execs:                map[string]bool{format: true},
		otherNonAdapterNames: map[string]bool{},
	}
	for _, builtin := range []string{"claude", "codex", "pi", "omp", "opencode", "grok", "agy", "antigravity", "muse"} {
		if !strings.EqualFold(builtin, format) {
			seed.otherNonAdapterNames[builtin] = true
		}
	}
	return buildHarnessMatcher(
		harnesses,
		seed,
		func(h config.Harness) bool {
			return strings.EqualFold(strings.TrimSpace(h.Format), format)
		},
		func(h config.Harness, m *formatHarnessMatcher) {
			fmtTrim := strings.TrimSpace(h.Format)
			name := strings.TrimSpace(h.Name)
			if strings.HasPrefix(strings.ToLower(fmtTrim), "adapter:") {
				if name != "" {
					delete(m.otherNonAdapterNames, name)
					if name == "agy" {
						delete(m.otherNonAdapterNames, "antigravity")
					}
				}
				return
			}
			if name != "" && !interpreter(name) && !isInteractiveShell(name) {
				m.otherNonAdapterNames[name] = true
			}
		},
	)
}

func (m formatHarnessMatcher) matchesPane(p Pane, names map[string]bool, harnesses []config.Harness) bool {
	if p.fgRejected || strings.Contains(p.Tag, "/") {
		return false
	}
	agent := strings.TrimSpace(p.Agent)
	if agent != "" {
		if m.names[agent] || m.execs[normalizeExecBase(agent)] {
			return true
		}
	}
	if cmd := normalizeExecBase(p.Cmd); cmd != "" && m.execs[cmd] {
		if !isNonInteractivePaneStart(p, cmd, harnesses) {
			return true
		}
		return false
	}
	if h := p.harnessForConfig(names, harnesses); h != "" && m.names[h] {
		return true
	}
	conflictingHarness := agent != "" && m.otherNonAdapterNames[agent]
	if !conflictingHarness {
		noAgent := p
		noAgent.Agent = ""
		if h := noAgent.harnessForConfig(names, harnesses); h != "" && m.names[h] {
			return true
		}
		if p.Start != "" && (p.Cmd == "" || interpreter(p.Cmd)) {
			commands, _ := shell.Commands(p.Start)
			for _, raw := range commands {
				argv := unwrapEnvFields(raw)
				if len(argv) == 0 {
					continue
				}
				bin := normalizeExecBase(argv[0])
				if !interpreter(bin) {
					if m.execs[bin] && !isNonInteractiveHarnessArgv(bin, argv, harnesses, !p.unverifiedStart) {
						return true
					}
					continue
				}
				if arg, ok := interpreterScriptArg(bin, argv[1:]); ok {
					if m.scriptPaths[filepath.Clean(arg)] || m.scriptBases[filepath.Base(arg)] {
						hName := matchInterpreterScriptHarness(arg, names, harnesses)
						if hName == "" {
							hName = filepath.Base(arg)
						}
						if !isNonInteractiveHarnessArgv(hName, argv, harnesses, !p.unverifiedStart) {
							return true
						}
					}
				}
			}
		}
	}
	return false
}

func harnessNamesFromHarnesses(harnesses []config.Harness) map[string]bool {
	names := map[string]bool{
		"claude": true, "codex": true, "pi": true, "omp": true, "opencode": true,
		"grok": true, "agy": true, "antigravity": true,
	}
	for _, h := range harnesses {
		if n := strings.TrimSpace(h.Name); n != "" {
			names[n] = true
		}
	}
	return names
}

func formatForHarnessName(wantHarness string, harnesses []config.Harness) string {
	want := strings.TrimSpace(wantHarness)
	if want == "" {
		return ""
	}
	for _, h := range harnesses {
		if strings.EqualFold(strings.TrimSpace(h.Name), want) {
			return strings.ToLower(strings.TrimSpace(h.Format))
		}
	}
	switch strings.ToLower(want) {
	case "claude", "codex", "pi", "omp", "opencode", "grok", "antigravity", "muse":
		return strings.ToLower(want)
	case "agy":
		return "antigravity"
	}
	return ""
}

func buildSpecificHarnessMatcher(wantHarness string, harnesses []config.Harness) formatHarnessMatcher {
	want := strings.TrimSpace(wantHarness)
	wantLower := strings.ToLower(want)
	seed := formatHarnessMatcher{
		names:                map[string]bool{want: true, wantLower: true},
		execs:                map[string]bool{normalizeExecBase(want): true},
		otherNonAdapterNames: map[string]bool{},
	}
	return buildHarnessMatcher(
		harnesses,
		seed,
		func(h config.Harness) bool {
			return strings.EqualFold(strings.TrimSpace(h.Name), want)
		},
		func(h config.Harness, m *formatHarnessMatcher) {
			if name := strings.TrimSpace(h.Name); name != "" && !interpreter(name) && !isInteractiveShell(name) {
				m.otherNonAdapterNames[name] = true
			}
		},
	)
}

func buildMatcherForHarness(wantName string, harnesses []config.Harness, addLowerName, addExecBase bool) (formatHarnessMatcher, string) {
	wantFmt := formatForHarnessName(wantName, harnesses)
	if wantFmt != "" && !strings.HasPrefix(wantFmt, "adapter:") {
		m := buildFormatHarnessMatcher(harnesses, wantFmt)
		m.names[wantName] = true
		if addLowerName {
			m.names[strings.ToLower(wantName)] = true
		}
		if addExecBase {
			m.execs[normalizeExecBase(wantName)] = true
		}
		if wantFmt == "antigravity" {
			m.names["agy"] = true
			m.execs["agy"] = true
		}
		return m, wantFmt
	}
	return buildSpecificHarnessMatcher(wantName, harnesses), wantFmt
}

func resolveConfigHarnesses(names map[string]bool, harnesses []config.Harness) (map[string]bool, []config.Harness) {
	if harnesses == nil {
		if cfg, err := config.Load(); err == nil {
			harnesses = cfg.Harnesses
			if names == nil {
				names = cfg.HarnessNames()
			}
		}
	}
	if names == nil {
		names = harnessNamesFromHarnesses(harnesses)
	}
	return names, harnesses
}

func PaneCmdMayOwnHarness(p Pane, wantHarness string, names map[string]bool) bool {
	return PaneCmdMayOwnHarnessForConfig(p, wantHarness, names, nil)
}

func PaneCmdMayOwnHarnessForConfig(p Pane, wantHarness string, names map[string]bool, harnesses []config.Harness) bool {
	names, harnesses = resolveConfigHarnesses(names, harnesses)
	if !paneCmdMayOwnTagForConfig(p, names, harnesses) {
		return false
	}
	want := strings.TrimSpace(wantHarness)
	if want == "" {
		return true
	}
	if p.Agent == "" && strings.TrimSpace(p.Cmd) == "" {
		return true
	}
	m, wantFmt := buildMatcherForHarness(want, harnesses, true, false)
	if got := p.harnessForConfig(names, harnesses); got != "" {
		return m.names[got] || m.names[strings.ToLower(got)] || strings.EqualFold(got, want)
	}
	if m.matchesPane(p, names, harnesses) {
		return true
	}
	cmdBase := normalizeExecBase(p.Cmd)
	if cmdBase == "ax" {
		return true
	}
	if wantFmt == "claude" && semverBinaryName(cmdBase) {
		return true
	}
	if wantFmt == "grok" && live.IsGrokBinary(cmdBase) {
		return true
	}
	if (wantFmt == "muse" || strings.EqualFold(want, "muse")) && (cmdBase == "muse" || museBinary.MatchString(cmdBase)) {
		return true
	}
	if paneCmdLaunchedForTag(p) {
		for _, otherFmt := range []string{"claude", "codex", "pi", "omp", "opencode", "grok", "antigravity"} {
			if otherFmt == wantFmt {
				continue
			}
			om := buildFormatHarnessMatcher(harnesses, otherFmt)
			if om.execs[cmdBase] || om.names[cmdBase] {
				return false
			}
		}
		return true
	}
	return false
}

func PaneMatchesRegisteredEntry(p Pane, entry live.Entry, wantHarness string, names map[string]bool, harnesses []config.Harness) bool {
	return PaneMatchesRegisteredEntryWithArgv(p, nil, entry, wantHarness, names, harnesses)
}

func PaneMatchesRegisteredEntryWithArgv(p Pane, fgArgv []string, entry live.Entry, wantHarness string, names map[string]bool, harnesses []config.Harness) bool {
	if p.PID <= 0 || entry.PID != p.PID || !live.Running(entry) || p.Shell() || p.fgRejected {
		return false
	}
	if wantHarness != "" && !PaneCmdMayOwnHarnessForConfig(p, wantHarness, names, harnesses) {
		return false
	}
	if len(fgArgv) == 0 {
		fgArgv = processArgvFn(p.PID)
	}
	if len(fgArgv) > 0 {
		return registeredEntryMatchesArgv(entry.Cmd, fgArgv)
	}
	return false
}

func isFormatPaneForConfig(p Pane, names map[string]bool, harnesses []config.Harness, format string) bool {
	if strings.Contains(p.Tag, "/") {
		return false
	}
	hadNames := names != nil
	names, harnesses = resolveConfigHarnesses(names, harnesses)
	if !hadNames && format != "" {
		names[format] = true
	}
	return buildFormatHarnessMatcher(harnesses, format).matchesPane(p, names, harnesses)
}

func isOpenCodePaneForConfig(p Pane, names map[string]bool, harnesses []config.Harness) bool {
	return isFormatPaneForConfig(p, names, harnesses, "opencode")
}

func isOpenCodePane(p Pane, names map[string]bool) bool {
	return isOpenCodePaneForConfig(p, names, nil)
}

func IsOpenCodePane(p Pane, names map[string]bool, harnesses []config.Harness) bool {
	return isOpenCodePaneForConfig(p, names, harnesses)
}

func isCodexPaneForConfig(p Pane, names map[string]bool, harnesses []config.Harness) bool {
	return isFormatPaneForConfig(p, names, harnesses, "codex")
}

func IsCodexPane(p Pane, names map[string]bool) bool {
	return isCodexPaneForConfig(p, names, nil)
}

func IsCodexPaneForConfig(p Pane, names map[string]bool, harnesses []config.Harness) bool {
	return isCodexPaneForConfig(p, names, harnesses)
}

// IsAntigravityPane keeps the foreground probe's veto through FD identification.
// A rejected helper can still have the executable name "agy".
func IsAntigravityPane(p Pane) bool {
	return p.Cmd == "agy" && !p.fgRejected && !strings.Contains(p.Tag, "/") &&
		(p.Agent == "agy" || p.Agent == "" && !isNonInteractivePaneStart(p, "agy", nil))
}

func IsOMPPane(p Pane) bool {
	if p.fgRejected {
		return false
	}
	if p.Agent == "omp" {
		return true
	}
	if p.Agent == "" && normalizeExecBase(p.Cmd) == "omp" {
		return !isNonInteractivePaneStart(p, "omp", nil)
	}
	return false
}

// OMPPane deliberately has no tag, working-directory or command fallback.
func OMPPane(panes []Pane, id string) (Pane, bool) {
	for _, p := range panes {
		if VerifiedOMP(p, id) {
			return p, true
		}
	}
	return Pane{}, false
}

func VerifiedOMP(p Pane, id string) bool {
	return id != "" && p.Agent == "omp" && p.PID > 0 && !p.Dead && !p.Shell() && p.Location.IsTarget() &&
		p.SessionVerified && p.SessionID == id && (p.Managed || live.OMPOwners()[id].PID == p.PID)
}

func IsPiPaneForConfig(p Pane, names map[string]bool, harnesses []config.Harness) bool {
	return p.Agent == "pi" || isFormatPaneForConfig(p, names, harnesses, "pi")
}

func isFormatHarnessName(name, format string, harnesses []config.Harness, loadIfNil bool) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	if name == format {
		return true
	}
	if loadIfNil && harnesses == nil {
		if cfg, err := config.Load(); err == nil {
			harnesses = cfg.Harnesses
		}
	}
	return buildFormatHarnessMatcher(harnesses, format).names[name]
}

func isPiHarnessName(name string, harnesses []config.Harness) bool {
	return isFormatHarnessName(name, "pi", harnesses, true)
}

func IsCodexHarnessName(name string, harnesses []config.Harness) bool {
	return isFormatHarnessName(name, "codex", harnesses, true)
}

func paneSessionID(p Pane, names map[string]bool, checkStale bool) string {
	return paneSessionIDForConfig(p, names, nil, checkStale)
}

func paneSessionIDForConfig(p Pane, names map[string]bool, harnesses []config.Harness, checkStale bool) string {
	if IsOMPPane(p) {
		return ""
	}
	if isOpenCodePaneForConfig(p, names, harnesses) {
		if p.PID <= 0 {
			return ""
		}
		if id, observed := live.OpenCodeRoute(p.PID); observed {
			return id
		}
	}
	if IsPiPaneForConfig(p, names, harnesses) {
		if p.PID > 0 {
			if launch, active, fresh := live.PiRouteStatus(p.PID); launch != "" {
				if !fresh || active == "" || (p.Tag != "" && p.Tag != launch && p.Tag != active) {
					return ""
				}
				if active != launch && live.LaunchPendingOrRunning(active) {
					return ""
				}
				return active
			}
		}
	}
	if p.Tag != "" && !strings.Contains(p.Tag, "/") && (!checkStale || paneCmdMayOwnTagForConfig(p, names, harnesses)) {
		return p.Tag
	}
	if p.unverifiedStart {
		return ""
	}
	id := sessionIDFromCmdForConfig(p.Start, names, harnesses)
	if p.Tag != "" && id == p.Tag && (!checkStale || paneCmdMayOwnTagForConfig(p, names, harnesses) || isInteractiveShell(p.Cmd)) {
		return id
	}
	if p.Tag == "" && !isInteractiveShell(p.Cmd) {
		return id
	}
	return ""
}

func SessionIDFromCmd(cmd string, names map[string]bool) string {
	return sessionIDFromCmd(cmd, names)
}

func sessionIDFromCmd(cmd string, names map[string]bool) string {
	return sessionIDFromCmdForConfig(cmd, names, nil)
}

func sessionIDFromArgvForConfig(argv []string, names map[string]bool, harnesses []config.Harness) string {
	if len(argv) == 0 {
		return ""
	}
	return sessionIDFromCommandsForConfig([][]string{argv}, names, harnesses)
}

func sessionIDFromCmdForConfig(cmd string, names map[string]bool, harnesses []config.Harness) string {
	commands, err := shell.Commands(cmd)
	if err != nil {
		return ""
	}
	return sessionIDFromCommandsForConfig(commands, names, harnesses)
}

func sessionIDFromCommandsForConfig(commands [][]string, names map[string]bool, harnesses []config.Harness) string {
	return sessionIDFromCommandsModeForConfig(commands, names, harnesses, false)
}

func sessionIDFromFlagArgsForConfig(effective string, ax bool, args []string, harnesses []config.Harness, fromFlattenedPS bool) (string, bool) {
	if harnesses == nil {
		if cfg, err := config.Load(); err == nil {
			harnesses = cfg.Harnesses
		}
	}
	ocMatcher := buildFormatHarnessMatcher(harnesses, "opencode")
	cxMatcher := buildFormatHarnessMatcher(harnesses, "codex")
	base := normalizeExecBase(effective)
	if base == "omp" {
		return "", true // argv identifies a launch, not the current Session
	}
	isOC := effective == "opencode" || ocMatcher.names[effective] || ocMatcher.execs[base] || ocMatcher.scriptBases[filepath.Base(effective)]
	allowResumeSub := ax || base == "codex" || cxMatcher.names[effective] || cxMatcher.execs[base] || cxMatcher.scriptBases[filepath.Base(effective)]
	if ax && (len(args) == 0 || args[0] != "attach") {
		return "", true
	}
	id := ""
	seenPositional := false
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			break
		}
		flag, value, inline := strings.Cut(args[i], "=")
		switch flag {
		case "--resume", "--conversation", "-r", "--session", "--session-id":
		case "resume":
			if !allowResumeSub || seenPositional {
				if fromFlattenedPS {
					return id, true
				}
				seenPositional = true
				continue
			}
		case "-s":
			if !isOC {
				if allowResumeSub && !inline && i+1 < len(args) {
					i++
				}
				continue
			}
		case "attach":
			if !ax || seenPositional {
				if fromFlattenedPS {
					return id, true
				}
				seenPositional = true
				continue
			}
		default:
			if strings.HasPrefix(flag, "-") {
				if fromFlattenedPS {
					switch flag {
					case "--prompt", "--system-prompt", "--append-system-prompt", "-c", "--config", "-C", "--cd", "--dir", "--cwd", "--title", "--add-dir", "--tools":
						return id, true
					case "-p":
						if !allowResumeSub {
							return id, true
						}
						if !inline && i+1 < len(args) {
							i++
						}
					case "-m", "--model", "-a", "--ask-for-approval", "--sandbox", "--profile", "--provider", "--thinking", "--permission-mode", "--mode", "--extension":
						if !inline && i+1 < len(args) {
							i++
						}
					}
					continue
				}
				if allowResumeSub && !inline && i+1 < len(args) {
					switch flag {
					case "-c", "--config", "-m", "--model", "-a", "--ask-for-approval", "--sandbox", "-p", "--profile", "-C", "--cd":
						i++
					}
				}
				continue
			}
			if fromFlattenedPS {
				return id, true
			}
			seenPositional = true
			continue
		}
		if !inline && i+1 < len(args) {
			i++
			value = args[i]
		}
		if fromFlattenedPS {
			value, i = resolveFlattenedJSONLArg(args, i, value)
		}
		value = sessionArgumentID(value)
		if value == "" || strings.HasPrefix(value, "-") || id != "" && value != id {
			return "", false
		}
		id = value
	}
	return id, true
}

func resolveFlattenedJSONLArg(args []string, i int, value string) (string, int) {
	if value == "" || strings.HasSuffix(value, ".jsonl") || isCanonicalSessionIDToken(value) {
		return value, i
	}
	for k := i + 1; k < len(args); k++ {
		if isFlattenedPathStopToken(args[k]) {
			break
		}
		if strings.HasSuffix(args[k], ".jsonl") {
			if cand := sessionArgumentID(args[k]); cand != args[k] {
				return cand, k
			}
			break
		}
	}
	return value, i
}

func isFlattenedPathStopToken(tok string) bool {
	if tok == "--" {
		return true
	}
	if !strings.HasPrefix(tok, "--") {
		return false
	}
	flag, _, _ := strings.Cut(tok, "=")
	switch flag {
	case "--resume", "--conversation", "--session", "--session-id",
		"--model", "--prompt", "--system-prompt", "--append-system-prompt",
		"--config", "--cd", "--dir", "--cwd", "--sandbox", "--profile",
		"--title", "--provider", "--thinking", "--permission-mode",
		"--mode", "--tools", "--extension", "--add-dir",
		"--ask-for-approval", "--yolo", "--dangerously-skip-permissions", "--full-auto":
		return true
	}
	return false
}

func isCanonicalSessionIDToken(s string) bool {
	if len(s) == 36 {
		_, err := uuid.Parse(s)
		return err == nil
	}
	return strings.HasPrefix(s, "ses_") && len(s) >= 12
}

func isClaudeVersionedPath(argv0 string) bool {
	if !semverBinaryName(normalizeExecBase(argv0)) {
		return false
	}
	slash := filepath.ToSlash(strings.ToLower(argv0))
	return strings.Contains(slash, "/claude/versions/") || strings.Contains(slash, "/.claude/")
}

func recognizeHarnessExec(args []string, names map[string]bool, getHarnesses func() []config.Harness) (effective string, ax bool, argStart int, recognized bool) {
	name := filepath.Base(args[0])
	ax = normalizeExecBase(args[0]) == "ax"
	argStart = 1
	effective = name
	recognized = (!interpreter(name) && names[name]) || ax ||
		(names["claude"] && isClaudeVersionedPath(args[0])) ||
		(names["grok"] && live.IsGrokBinary(name))
	if !recognized && !interpreter(name) && !isInteractiveShell(name) {
		if hName := harnessNameForExec(name, getHarnesses()); hName != "" {
			recognized, effective = true, hName
		}
	}
	if !recognized && interpreter(name) && len(args) > 1 {
		if script, idx := interpreterScriptArgIndex(name, args[1:]); idx >= 0 {
			if hName := matchInterpreterScriptHarness(script, names, getHarnesses()); hName != "" {
				recognized, effective, argStart = true, hName, idx+2
			}
		}
	}
	return effective, ax, argStart, recognized
}

func sessionIDFromCommandsModeForConfig(commands [][]string, names map[string]bool, harnesses []config.Harness, fromFlattenedPS bool) string {
	var loadedHarnesses []config.Harness
	harnessesLoaded := harnesses != nil
	if harnessesLoaded {
		loadedHarnesses = harnesses
	}
	getHarnesses := func() []config.Harness {
		if !harnessesLoaded {
			harnessesLoaded = true
			if cfg, err := config.Load(); err == nil {
				loadedHarnesses = cfg.Harnesses
			}
		}
		return loadedHarnesses
	}
	id := ""
	for _, raw := range commands {
		args := unwrapEnvFields(raw)
		if len(args) == 0 {
			continue
		}
		effective, ax, argStart, recognized := recognizeHarnessExec(args, names, getHarnesses)
		if !recognized {
			continue
		}
		if !ax && isNonInteractiveHarnessArgv(effective, args, getHarnesses(), !fromFlattenedPS) {
			continue
		}
		got, ok := sessionIDFromFlagArgsForConfig(effective, ax, args[argStart:], getHarnesses(), fromFlattenedPS)
		if !ok {
			return ""
		}
		if got != "" {
			if id != "" && got != id {
				return ""
			}
			id = got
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

func (t tmux) Panes() []Pane {
	inv, _ := t.Inventory()
	return inv.Panes
}

func (t tmux) Inventory() (Inventory, error) { return managedInventory(t) }

func (t tmux) nativeInventory() (Inventory, error) { return t.inventory("") }

func (t tmux) nativeInventoryWithConfig(cfg config.Config) (Inventory, error) {
	return t.inventoryWithConfig("", cfg)
}

func (t tmux) inventory(sock string) (Inventory, error) {
	cfg, err := config.Load()
	if err != nil {
		scope := locationScope("tmux")
		if sock != "" {
			scope = "tmux:" + sock
		}
		return Inventory{Scope: scope, Windows: map[string]LocationRecord{}}, err
	}
	return t.inventoryWithConfig(sock, cfg)
}

func (t tmux) inventoryWithConfig(sock string, cfg config.Config) (Inventory, error) {
	return t.inventoryWithConfigAndHosts(sock, cfg, hostreg.Merge(cfg.Hosts))
}

func (tmux) inventoryWithConfigAndHosts(sock string, cfg config.Config, hosts []config.Host) (Inventory, error) {
	scope := locationScope("tmux")
	if sock != "" {
		scope = "tmux:" + sock
	}
	inv := Inventory{Scope: scope, Windows: map[string]LocationRecord{}, harnesses: cfg.Harnesses}
	out, err := tmuxStdout(tmuxWithSocket(sock, "-u", "list-panes", "-a", "-F",
		"#{pid}:#{start_time}\t#{session_id}\t#{window_name}\t#{pane_id}\t#{session_name}\t#{window_index}\t#{pane_index}\t#{window_id}\t#{@ax_session}\t#{pane_current_command}\t#{pane_current_path}\t#{pane_pid}\t#{pane_dead}\t#{pane_tty}\t#{pane_start_command}\t#{@ax_viewer}\t#{socket_path}\t#{window_layout}:#{window_zoomed_flag}:#{window_active}\t#{pane_active}\t#{pane_title}\t#{history_size}\t#{@ax_endpoint}")...)
	if err != nil {
		return inv, err
	}
	names := cfg.HarnessNames()
	var ps []Pane
	var deadPS []Pane
	var ttys []string
	origin := os.Getenv("AX_ORIGIN_TMUX_PANE")
	// display-popup can pass our format literally instead of expanding it.
	// Treat only that placeholder as absent, never a stale explicit pane ID.
	if origin == "" || origin == "#{pane_id}" {
		origin = os.Getenv("TMUX_PANE")
	}
	caller := strings.Split(os.Getenv("TMUX"), ",")
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		fields := strings.SplitN(line, "\t", 22)
		if len(fields) < 15 {
			return inv, fmt.Errorf("invalid tmux pane inventory")
		}
		if len(fields) >= 17 {
			if sock := strings.TrimSpace(fields[16]); sock != "" {
				inv.Scope = "tmux:" + sock
			}
		}
		if len(fields) >= 16 && strings.TrimSpace(fields[15]) == "1" {
			continue
		}
		f := fields[3:]
		loc := Location{Instance: fields[0], SessionID: fields[1], Session: f[1], WindowID: f[4], Window: fields[2]}
		serverPID, _, _ := strings.Cut(loc.Instance, ":")
		callerSession := len(caller) >= 3 && caller[len(caller)-2] == serverPID && loc.SessionID == "$"+caller[len(caller)-1]
		if origin != "" && f[0] == origin && (inv.OriginPane == "" || callerSession) ||
			origin == "" && callerSession && len(fields) >= 19 && strings.HasSuffix(fields[17], ":1") && fields[18] == "1" {
			inv.Origin, inv.OriginPane = loc, f[0]
		}
		inv.add(loc, "")
		winIdx, _ := strconv.Atoi(f[2])
		paneIdx, _ := strconv.Atoi(f[3])
		{
			key := loc.Key()
			record := inv.Windows[key]
			record.WindowIndex = winIdx
			if len(fields) >= 18 && fields[17] != "" {
				// fields[17] is "#{window_layout}:#{window_zoomed_flag}:#{window_active}".
				if rawLayout := stripWindowLayoutSuffix(fields[17]); rawLayout != "" {
					record.WindowLayout = rawLayout
				}
			}
			appendUniqueDir(&record.Dirs, f[7])
			inv.Windows[key] = record
		}
		pid, _ := strconv.Atoi(f[8])
		paneTitle := ""
		if len(fields) >= 20 {
			paneTitle = fields[19]
		}
		historySize := 0
		if len(fields) >= 21 {
			historySize, _ = strconv.Atoi(strings.TrimSpace(fields[20]))
		}
		endpoint := ""
		if len(fields) >= 22 {
			endpoint = strings.TrimSpace(fields[21])
		}
		pane := Pane{
			Location:    loc,
			WindowIndex: winIdx,
			PaneIndex:   paneIdx,
			ID:          f[0],
			Window:      f[4],
			Locator:     f[1] + ":" + f[2] + "." + f[3],
			Tag:         strings.TrimSpace(f[5]),
			Endpoint:    endpoint,
			Cmd:         f[6],
			Cwd:         f[7],
			Title:       paneTitle,
			TTY:         f[10],
			HistorySize: historySize,
			PID:         pid,
			rootPID:     pid,
			Start:       tmuxStartCommand(f[11]),
		}
		if f[9] != "0" {
			pane.Dead = true
			deadPS = append(deadPS, pane)
			continue
		}
		pane.rawCmd = f[6]
		if len(fields) >= 19 && fields[18] == "1" {
			pane.WindowLayout = fields[17] + ":" + pane.ID
		}
		pane.SessionID = paneSessionIDForConfig(pane, names, cfg.Harnesses, true)
		// window_activity includes sibling panes. The PTY's modification
		// time belongs to this pane alone, even in a split Target.
		if tty := f[10]; strings.HasPrefix(tty, "/dev/") {
			if info, err := os.Stat(tty); err == nil && info.Mode()&os.ModeCharDevice != 0 {
				pane.OutputAt = info.ModTime()
			}
		}
		ps = append(ps, pane)
		ttys = append(ttys, f[10])
	}
	inv.unverifiedTags, inv.unverifiedPi = inspectTmuxForegroundBatchStatusForConfig(ps, ttys, names, cfg.Harnesses, hosts)
	for i := range ps {
		if ps[i].PID > 0 {
			if launch, _, fresh := live.PiRouteStatus(ps[i].PID); launch != "" && !fresh {
				inv.unverifiedPi = true
				ps[i].paneUnverifiedPi = true
			}
		}
		if strings.Contains(ps[i].Tag, "/") && sessionEndpointIsLegacyRelativeHosts(hosts, ps[i].Tag, ps[i].Endpoint) && isRestoreWrapperPaneForEndpoint(ps[i], ps[i].Tag, "") {
			if inv.unverifiedTags == nil {
				inv.unverifiedTags = map[string]bool{}
			}
			inv.unverifiedTags[ps[i].Tag] = true
			ps[i].markUnverified(ps[i].Tag)
		}
	}
	IdentifyPanesForConfig(ps, cfg)
	inv.recordExternalIdentified(cfg)
	inv.indexPanes(ps)
	inv.DeadPanes = deadPS
	inv.completeTmux = true
	inv.Complete = true
	return inv, nil
}

func isVersionSuffix(s string) bool {
	if s == "" || s[0] < '0' || s[0] > '9' {
		return false
	}
	prevDot := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '.' {
			if prevDot || i == len(s)-1 {
				return false
			}
			prevDot = true
			continue
		}
		if c < '0' || c > '9' {
			return false
		}
		prevDot = false
	}
	return true
}

func interpreterFamily(cmd string) string {
	base := normalizeExecBase(cmd)
	switch base {
	case "node", "bun", "deno", "python", "ruby", "perl":
		return base
	}
	for _, fam := range []string{"python", "node", "ruby", "perl"} {
		if rest, ok := strings.CutPrefix(base, fam); ok && isVersionSuffix(rest) {
			return fam
		}
	}
	return ""
}

func interpreter(cmd string) bool {
	return interpreterFamily(cmd) != ""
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
	out, err := tmuxStdout("list-clients", "-F", "#{client_name}\t#{pane_id}")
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
	out, err := tmuxStdout("display-message", "-p", "#{client_name}")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

var pasteSequence atomic.Uint64

type PaneVerifier func(Pane) error

type VerifiedSender interface {
	SendVerified(target, expectedSessionID, text string, enter bool) error
	InterruptVerified(target, expectedSessionID string) error
}

type CheckedSender interface {
	SendChecked(target, expectedSessionID, text string, enter bool, verify PaneVerifier) error
	InterruptChecked(target, expectedSessionID string, verify PaneVerifier) error
}

func loadHarnessNamesForSend() map[string]bool {
	if cfg, err := config.Load(); err == nil {
		return cfg.HarnessNames()
	}
	return config.Default().HarnessNames()
}

func effectiveExpectedSessionID(p Pane, target, expectedSessionID string) string {
	if expectedSessionID != "" {
		return expectedSessionID
	}
	if target == "" || p.ID == target || p.Target() == target || strings.HasPrefix(target, "%") || strings.HasPrefix(target, "@") || isNativePaneID(target) {
		return ""
	}
	if _, raw, ok := unwrapComposite(target); ok && (p.ID == raw || p.Target() == raw || strings.HasPrefix(raw, "%") || strings.HasPrefix(raw, "@") || isNativePaneID(raw)) {
		return ""
	}
	return target
}

func verifyBlockOwner(muxName string, p Pane, target, expected string, checkMismatch bool, verify PaneVerifier) error {
	expected = effectiveExpectedSessionID(p, target, expected)
	if expected == "" && verify == nil {
		expected = p.SessionID
		if expected == "" {
			return fmt.Errorf("no identified Session in %s block", muxName)
		}
	}
	if checkMismatch && expected != "" && p.SessionID != "" && p.SessionID != expected {
		return fmt.Errorf("%s Session changed; refresh before retrying", muxName)
	}
	if err := verifyPaneOwner(p, expected, loadHarnessNamesForSend(), verify); err != nil {
		return err
	}
	if IsOMPPane(p) && !VerifiedOMP(p, cmp.Or(expected, p.SessionID)) {
		return fmt.Errorf("omp has not confirmed the %s Session", muxName)
	}
	return nil
}

func verifyPaneOwner(p Pane, expectedSessionID string, names map[string]bool, verify PaneVerifier) error {
	if p.Shell() || isInteractiveShell(p.Cmd) {
		return fmt.Errorf("pane foreground is a shell (%s), not the harness", p.Cmd)
	}
	if p.Cmd != "" && !paneCmdMayOwnTag(p, names) {
		return fmt.Errorf("pane is running %q, not the expected harness", p.Cmd)
	}
	if verify != nil {
		return verify(p)
	}
	return tmuxPaneMatchesExpected(p, expectedSessionID, names)
}

func tmuxPaneMatchesExpected(p Pane, expectedSessionID string, names map[string]bool) error {
	if expectedSessionID == "" {
		if p.Cmd != "" && !paneCmdMayOwnTag(p, names) {
			return fmt.Errorf("tmux pane is running %q, not the expected harness", p.Cmd)
		}
		return nil
	}
	if p.Cmd != "" && !paneCmdMayOwnTag(p, names) {
		return fmt.Errorf("session %q: tmux pane is running %q, not the expected harness", expectedSessionID, p.Cmd)
	}
	if p.SessionID == "" {
		if isOpenCodePane(p, names) {
			return fmt.Errorf("session %q: opencode pane is no longer on that session", expectedSessionID)
		}
		return fmt.Errorf("session %q: pane has no verified session identity", expectedSessionID)
	}
	if p.SessionID != expectedSessionID {
		return fmt.Errorf("session %q: pane switched to %q before input delivery", expectedSessionID, p.SessionID)
	}
	return nil
}

// CloseChecked retains the selected Session identity for backends where a
// long-lived block can acquire a different foreground process.
func CloseChecked(m Multiplexer, target, expected string, verify PaneVerifier) error {
	if closer, ok := m.(interface {
		closeChecked(string, string, PaneVerifier) error
	}); ok {
		return closer.closeChecked(target, expected, verify)
	}
	if err := verifyFallbackTargetOwner(m, target, expected, "close", verify); err != nil {
		return err
	}
	return m.CloseWindow(target)
}

func verifyFallbackTargetOwner(m Multiplexer, target, expectedSessionID, action string, verify PaneVerifier) error {
	if expectedSessionID == "" && verify == nil {
		return nil
	}
	insp, ok := m.(Inspector)
	if !ok {
		return fmt.Errorf("session %q: Client cannot verify pane ownership before %s", expectedSessionID, action)
	}
	inv, err := insp.Inventory()
	if err != nil {
		return err
	}
	p, found := SessionPane(inv.Panes, target)
	if !found {
		return fmt.Errorf("session %q is no longer open in the Client", cmp.Or(expectedSessionID, target))
	}
	return verifyPaneOwner(p, expectedSessionID, loadHarnessNamesForSend(), verify)
}

func SendCheckedOrVerified(m Multiplexer, target, expectedSessionID, text string, enter bool, verify PaneVerifier) error {
	if cs, ok := m.(CheckedSender); ok {
		return cs.SendChecked(target, expectedSessionID, text, enter, verify)
	}
	if vs, ok := m.(VerifiedSender); ok && verify == nil {
		return vs.SendVerified(target, expectedSessionID, text, enter)
	}
	if err := verifyFallbackTargetOwner(m, target, expectedSessionID, "input delivery", verify); err != nil {
		return err
	}
	return m.Send(target, text, enter)
}

func InterruptCheckedOrVerified(m Multiplexer, target, expectedSessionID string, verify PaneVerifier) error {
	if cs, ok := m.(CheckedSender); ok {
		return cs.InterruptChecked(target, expectedSessionID, verify)
	}
	if vs, ok := m.(VerifiedSender); ok && verify == nil {
		return vs.InterruptVerified(target, expectedSessionID)
	}
	if err := verifyFallbackTargetOwner(m, target, expectedSessionID, "interrupt", verify); err != nil {
		return err
	}
	return m.Interrupt(target)
}

func directStartMatchesTag(p Pane, expectedSessionID string, names map[string]bool) bool {
	if expectedSessionID == "" || p.Cmd == "" || p.Start == "" || isInteractiveShell(p.Cmd) {
		return false
	}
	if p.Tag == "" {
		return sessionIDFromCmd(p.Start, names) == expectedSessionID
	}
	if p.Tag != expectedSessionID || p.Cmd == "opencode" || p.Agent == "opencode" || IsOMPPane(p) {
		return false
	}
	fields := strings.Fields(p.Start)
	if len(fields) != 1 {
		return false
	}
	return filepath.Base(fields[0]) == filepath.Base(strings.TrimSpace(p.Cmd))
}

func (t tmux) verifySendPane(sessionID, expectedSessionID string, strict bool, orig Pane, names map[string]bool, verify PaneVerifier) error {
	inv, err := t.Inventory()
	if err != nil {
		return err
	}
	cur, ok := SessionPane(inv.Panes, sessionID)
	if !ok {
		return fmt.Errorf("session %q is no longer open in tmux", sessionID)
	}
	if isInteractiveShell(cur.Cmd) {
		return fmt.Errorf("session %q: pane foreground is a shell (%s), not the harness; refusing to type into it — the text would run as shell commands", sessionID, cur.Cmd)
	}
	if cur.Target() != orig.Target() || cur.SessionID != orig.SessionID || cur.SessionVerified != orig.SessionVerified || cur.Tag != orig.Tag || cur.Cmd != orig.Cmd || (orig.rootPID > 0 && cur.rootPID != orig.rootPID) || (orig.PID > 0 && cur.PID != orig.PID) {
		return fmt.Errorf("session %q: tmux pane changed before input delivery", sessionID)
	}
	if !strict && verify == nil && directStartMatchesTag(cur, expectedSessionID, names) {
		return nil
	}
	return verifyPaneOwner(cur, expectedSessionID, names, verify)
}

func tmuxFormatSafeValue(s string) bool {
	return !strings.ContainsAny(s, ",}#{\r\n\x00")
}

func buildTmuxSendCond(p Pane) string {
	cond := fmt.Sprintf("#{&&:#{==:#{pane_dead},0},#{==:#{pane_pid},%d}}", p.rootPID)
	for _, sh := range interactiveShellNames {
		cond = fmt.Sprintf("#{&&:%s,#{!=:#{pane_current_command},%s}}", cond, sh)
	}
	if p.Cmd != "" && tmuxFormatSafeValue(p.Cmd) {
		cond = fmt.Sprintf("#{&&:%s,#{==:#{pane_current_command},%s}}", cond, p.Cmd)
	}
	if tmuxFormatSafeValue(p.Tag) {
		cond = fmt.Sprintf("#{&&:%s,#{==:#{@ax_session},%s}}", cond, p.Tag)
	}
	if p.Location.SessionID != "" && isValidTmuxID(p.Location.SessionID, '$') {
		cond = fmt.Sprintf("#{&&:%s,#{==:#{session_id},%s}}", cond, p.Location.SessionID)
	}
	if p.Location.WindowID != "" && isValidTmuxID(p.Location.WindowID, '@') {
		cond = fmt.Sprintf("#{&&:%s,#{==:#{window_id},%s}}", cond, p.Location.WindowID)
	}
	return cond
}

func tmuxSendSingleArg(s string) string {
	if len(s) == 1 && ((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z') || (s[0] >= '0' && s[0] <= '9')) {
		return s
	}
	return tmuxQuoteArg(s)
}

func runGuardedTmuxSend(sessionID string, p Pane, tmuxCmd string, directArgs ...string) error {
	if p.rootPID > 0 && isValidTmuxID(p.Target(), '%') {
		// A bare pane ID can resolve through a linked viewer instead of the
		// original Target. Evaluate the same guards in the verified context.
		target := p.Target()
		if isValidTmuxID(p.Location.SessionID, '$') && isValidTmuxID(p.Location.WindowID, '@') {
			target = p.Location.tmuxTarget() + "." + target
		}
		out, err := tmuxOutput("if-shell", "-F", "-t", target, buildTmuxSendCond(p), tmuxCmd, "display-message -p AX_SEND_REJECTED")
		if err != nil {
			return err
		}
		if strings.TrimSpace(out) == "AX_SEND_REJECTED" {
			return fmt.Errorf("session %q: tmux pane changed or exited to shell before input delivery", sessionID)
		}
		return nil
	}
	return runTmux(directArgs...)
}

func (t tmux) prepareSendPane(sessionID, expectedSessionID string, verify PaneVerifier, shellMsg string) (Pane, string, map[string]bool, bool, error) {
	names := loadHarnessNamesForSend()
	strict := expectedSessionID != "" || verify != nil
	inv, err := t.Inventory()
	if err != nil {
		return Pane{}, "", nil, false, err
	}
	p, ok := SessionPane(inv.Panes, sessionID)
	if !ok {
		return Pane{}, "", nil, false, fmt.Errorf("session %q not open in tmux", sessionID)
	}
	effectiveExpected := effectiveExpectedSessionID(p, sessionID, expectedSessionID)
	if isInteractiveShell(p.Cmd) {
		return Pane{}, "", nil, false, fmt.Errorf(shellMsg, sessionID, p.Cmd)
	}
	if strict || !directStartMatchesTag(p, effectiveExpected, names) {
		if err := verifyPaneOwner(p, effectiveExpected, names, verify); err != nil {
			return Pane{}, "", nil, false, err
		}
	}
	return p, effectiveExpected, names, strict, nil
}

func (t tmux) Send(sessionID, text string, enter bool) error {
	return t.sendChecked(sessionID, "", text, enter, nil)
}

func (t tmux) SendVerified(target, expectedSessionID, text string, enter bool) error {
	return t.sendChecked(target, expectedSessionID, text, enter, nil)
}

func (t tmux) SendChecked(target, expectedSessionID, text string, enter bool, verify PaneVerifier) error {
	return t.sendChecked(target, expectedSessionID, text, enter, verify)
}

func (t tmux) sendChecked(sessionID, expectedSessionID, text string, enter bool, verify PaneVerifier) error {
	p, effectiveExpected, names, strict, err := t.prepareSendPane(sessionID, expectedSessionID, verify,
		"session %q: pane foreground is a shell (%s), not the harness; refusing to type into it — the text would run as shell commands")
	if err != nil {
		return err
	}

	if strings.ContainsAny(text, "\r\n") || len(text) > 1 {
		buffer := fmt.Sprintf("axsend-%d-%d-%d", os.Getpid(), time.Now().UnixNano(), pasteSequence.Add(1))
		if err := runTmux("set-buffer", "-b", buffer, "--", text); err != nil {
			return err
		}
		defer runTmux("delete-buffer", "-b", buffer)
		if err := t.verifySendPane(sessionID, effectiveExpected, strict, p, names, verify); err != nil {
			return err
		}
		pasteCmd := fmt.Sprintf("paste-buffer -d -p -b %s -t %s", buffer, p.Target())
		if err := runGuardedTmuxSend(sessionID, p, pasteCmd, "paste-buffer", "-d", "-p", "-b", buffer, "-t", p.Target()); err != nil {
			return err
		}
	} else if text != "" {
		sendCmd := fmt.Sprintf("send-keys -t %s -l -- %s", p.Target(), tmuxSendSingleArg(text))
		if err := runGuardedTmuxSend(sessionID, p, sendCmd, "send-keys", "-t", p.Target(), "-l", "--", text); err != nil {
			return err
		}
	}
	if enter {
		if text != "" {
			time.Sleep(submitDelay)
			if err := t.verifySendPane(sessionID, effectiveExpected, strict, p, names, verify); err != nil {
				return fmt.Errorf("%w: %w", ErrTextStaged, err)
			}
		}
		enterCmd := fmt.Sprintf("send-keys -t %s Enter", p.Target())
		err := runGuardedTmuxSend(sessionID, p, enterCmd, "send-keys", "-t", p.Target(), "Enter")
		if text != "" && err != nil {
			return fmt.Errorf("%w: %w", ErrTextStaged, err)
		}
		return err
	}
	return nil
}

func (t tmux) Interrupt(sessionID string) error {
	return t.InterruptChecked(sessionID, "", nil)
}

func (t tmux) InterruptVerified(target, expectedSessionID string) error {
	return t.InterruptChecked(target, expectedSessionID, nil)
}

func (t tmux) InterruptChecked(sessionID, expectedSessionID string, verify PaneVerifier) error {
	p, _, _, _, err := t.prepareSendPane(sessionID, expectedSessionID, verify,
		"session %q: pane foreground is a shell (%s), not the harness")
	if err != nil {
		return err
	}
	cmd := fmt.Sprintf("send-keys -t %s C-c", p.Target())
	return runGuardedTmuxSend(sessionID, p, cmd, "send-keys", "-t", p.Target(), "C-c")
}

func (t tmux) MoveWindow(sessionID, target string) error {
	p, ok := SessionPane(t.Panes(), sessionID)
	if !ok {
		return fmt.Errorf("no window running %s", sessionID)
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	target = prefixedName(target, cfg.MuxPrefix, "ax-")
	stray, err := ensureSession(target)
	if err != nil {
		return err
	}
	defer killStrayWindow(stray)
	if err := runTmux("move-window", "-d", "-s", p.Target(), "-t", tmuxSessionName(target)+":"); err != nil {
		return err
	}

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

func (tmux) ReadScreen(target string) (string, error) {
	out, err := tmuxStdout("capture-pane", "-p", "-t", target)
	return string(out), err
}

func (t tmux) PaneTail(sessionID string, lines int) string {
	p, ok := SessionPane(t.Panes(), sessionID)
	if !ok {
		return ""
	}
	out, err := tmuxStdout("capture-pane", "-p", "-t", p.Target(), "-S", "-"+strconv.Itoa(lines))
	if err != nil {
		return ""
	}
	return string(out)
}
