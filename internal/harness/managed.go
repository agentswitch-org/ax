package harness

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
	"strings"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/caller"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/google/uuid"
	"golang.org/x/term"
)

// ManagedPlan wraps an already expanded command. Keep argument boundaries all
// the way to exec; the mux only renders the outer AX invocation. A persistent
// server may have neither the caller's PATH nor the caller's store settings.
func ManagedPlan(h config.Harness, id string, p CommandPlan) (CommandPlan, error) {
	if !broker.Available() || p.Managed() {
		return p, nil
	}
	argv := p.Argv
	if len(argv) == 0 && strings.TrimSpace(p.ShellCmd) != "" {
		path, args := shell.ExecReplaceArgs(p.ShellCmd)
		args[0] = path
		argv = args
	}
	if len(argv) == 0 {
		return CommandPlan{}, errors.New("missing harness command; check launch_argv or resume_argv")
	}
	if !InteractiveCommand(h, argv) {
		return p, nil
	}
	p.Argv = argv
	if p.Argv[0] == "" || h.Name == "" {
		return CommandPlan{}, errors.New("empty harness command or name")
	}
	exe, err := os.Executable()
	if err != nil {
		return CommandPlan{}, err
	}
	cfg, err := filepath.Abs(config.Path())
	if err != nil {
		return CommandPlan{}, err
	}
	state, err := filepath.Abs(filepath.Dir(axdir.StatePath()))
	if err != nil {
		return CommandPlan{}, err
	}
	if id != "" && p.SessionID != "" && p.SessionID != id {
		return CommandPlan{}, errors.New("harness plan identifies another Session")
	}
	id = cmp.Or(id, p.SessionID)
	if len(p.Argv) >= 3 && p.Argv[1] == "--session-id" {
		if id != "" && id != p.Argv[2] {
			return CommandPlan{}, errors.New("harness arguments identify another Session")
		}
		id = p.Argv[2]
	}
	if id == "" {
		id = uuid.NewString()
	}
	if err := axdir.ValidateSessionID(id); err != nil {
		return CommandPlan{}, err
	}
	p.SessionID = id
	p.Env, p.UnsetEnv = slices.Clone(p.Env), slices.Clone(p.UnsetEnv)
	captureEnvKeys(&p, append([]string{"HOME", "XDG_CONFIG_HOME", "XDG_RUNTIME_DIR", "PATH", "AX_AGENT_FEED"}, config.StoreEnvironmentKeys()...), true)
	p.Env = append(p.Env, "AX_CONFIG="+cfg, "XDG_STATE_HOME="+state)
	// The launch key identifies this particular command, not a conversation.
	// Replaying it after /new must not start a second process for the old ID.
	argv = append([]string{exe, "__ax_run", uuid.NewString(), id, h.Name, h.Format}, p.Argv...)
	// Prefer an absolute executable even when a configured shell resets PATH.
	// A relative script in a split must resolve after inheriting its directory.
	if h.Format == "omp" {
		argv[6] = config.ExpandHome(argv[6])
	}
	if path, err := launchExecutable(argv[6], p.Dir, p.Env); err == nil {
		argv[6] = path
	}
	p.Argv, p.ShellCmd = argv, ""
	return p, nil
}

// Managed reports whether a plan will place an AX terminal viewer.
func (p CommandPlan) Managed() bool {
	return len(p.Argv) >= 7 && p.Argv[1] == "__ax_run" && p.Argv[3] == p.SessionID
}

// CheckManagedExecutable uses the child's directory and PATH, just like
// startManaged. ManagedPlan alone permits an unresolved mux-side executable.
func (p CommandPlan) CheckManagedExecutable() error {
	if !p.Managed() {
		return errors.New("permission resume is not an interactive managed launch")
	}
	if info, err := os.Stat(p.Dir); err != nil || !info.IsDir() {
		return errors.New("managed launch directory unavailable")
	}
	_, err := launchExecutable(p.Argv[6], p.Dir, p.Env)
	return err
}

// InteractiveCommand excludes non-interactive modes of a known harness.
// The invocation alone does not establish process or Session ownership.
func InteractiveCommand(h config.Harness, argv []string) bool {
	if cmds, err := shell.ArgvCommands(argv); err == nil && len(cmds) > 0 {
		argv = cmds[len(cmds)-1]
	}
	if len(argv) < 2 {
		return true
	}
	if (argv[0] == os.Args[0] || filepath.Base(argv[0]) == "ax") && (strings.HasPrefix(argv[1], "__ax_") || argv[1] == "attach") {
		return false
	}
	if h.Format == "codex" {
		return codexInteractivePosition(argv) != 0
	}
	args := argv[1:]
	ompSelected := h.Format == "omp" && live.OMPHasSelector(args)
	if ompSelected || len(args) >= 2 && args[0] == "--session-id" {
		args = args[2:]
	}
	// AX can prepend a model before a native helper subcommand. Only
	// consume known global options; a resume operand isn't a subcommand.
	for len(args) > 0 {
		_, next, ok := matchFlagValue(args, 0, "--model", "-m", "--profile")
		if !ok {
			break
		}
		args = args[next:]
	}
	for i, arg := range args {
		flag, _, _ := strings.Cut(arg, "=")
		switch flag {
		case "--":
			return true
		case "--print", "--help", "-h", "--version", "-V", "--non-interactive", "--headless":
			return false
		case "-p":
			if h.Format != "opencode" { // OpenCode's interactive --prompt
				return false
			}
		case "--single", "--prompt-file", "--prompt-json":
			if h.Format == "grok" {
				return false
			}
		case "--mode":
			if (h.Format == "pi" || h.Format == "omp") && !textMode(args, i) {
				return false
			}
		case "--export", "--list-models":
			if h.Format == "pi" || h.Format == "omp" {
				return false
			}
		case "--prompt":
			if h.Format == "antigravity" || h.Format == "grok" {
				return false
			}
		}
		if i == 0 && !strings.HasPrefix(arg, "-") {
			if h.Format == "omp" && live.OMPUtility(arg) {
				return false
			}
			if (h.Format != "omp" || !ompSelected) && slices.Contains(nonInteractiveSubcmds[h.Format], arg) {
				return false
			}
		}
	}
	return true
}

func captureEnvKeys(p *CommandPlan, keys []string, preserveExisting bool) {
	for _, key := range keys {
		if preserveExisting && (slices.Contains(p.UnsetEnv, key) || slices.ContainsFunc(p.Env, func(kv string) bool { return strings.HasPrefix(kv, key+"=") })) {
			continue // The saved transcript or external adapter takes precedence.
		}
		if value, ok := os.LookupEnv(key); ok {
			if preserveExisting && key == "PATH" {
				value = MuxLaunchPath(value)
			}
			p.Env = append(p.Env, key+"="+value)
		} else {
			p.UnsetEnv = append(p.UnsetEnv, key)
		}
	}
}

// Don't apply bare-command or Pi helper heuristics to an OMP conversation.
// "serve", "export", "rpc" and "list" are messages there; --export and --mode are still flags.
var nonInteractiveSubcmds = map[string][]string{
	"opencode": {"run", "serve", "web", "acp", "auth", "mcp", "models", "agent", "session", "stats", "export", "import", "upgrade", "uninstall", "debug", "completion", "github", "db"},
	"claude":   {"auth", "mcp", "plugin", "agents", "install", "update", "upgrade", "doctor", "setup-token", "remote-control"},
	"pi":       {"session", "install", "remove", "update", "list", "config", "stats", "export", "serve", "rpc"},
	"omp":      {"session", "install", "remove", "update", "list", "config", "stats", "export", "serve", "rpc"},
}

func textMode(args []string, i int) bool {
	mode, _, _ := matchFlagValue(args, i, "--mode")
	return mode == "text"
}

// MuxLaunchPath falls back to stable mise shims only when a hotkey inherited
// a versioned install directory that disappeared during an upgrade.
func MuxLaunchPath(path string) string {
	if runtime.GOOS == "windows" {
		return path
	}
	data := cmp.Or(os.Getenv("XDG_DATA_HOME"), filepath.Join(os.Getenv("HOME"), ".local", "share"))
	mise := cmp.Or(os.Getenv("MISE_DATA_DIR"), filepath.Join(data, "mise"))
	shims := filepath.Join(mise, "shims")
	dirs := filepath.SplitList(path)
	if !filepath.IsAbs(shims) || strings.ContainsRune(shims, os.PathListSeparator) || slices.Contains(dirs, shims) {
		return path
	}
	installs := filepath.Join(mise, "installs") + "/"
	for _, dir := range dirs {
		if strings.HasPrefix(dir, installs) && !config.DirExists(dir) && config.DirExists(shims) {
			return path + ":" + shims
		}
	}
	return path
}

func launchExecutable(name, dir string, env []string) (string, error) {
	if strings.ContainsRune(name, os.PathSeparator) {
		if !filepath.IsAbs(name) {
			if !filepath.IsAbs(dir) {
				return "", errors.New("unknown launch directory")
			}
			name = filepath.Join(dir, name)
		}
		return exec.LookPath(name)
	}
	var home string
	for _, kv := range env {
		if value, ok := strings.CutPrefix(kv, "HOME="); ok {
			home = value
		}
		if path, ok := strings.CutPrefix(kv, "PATH="); ok {
			for _, root := range filepath.SplitList(path) {
				if filepath.IsAbs(root) {
					if bin, err := exec.LookPath(filepath.Join(root, name)); err == nil {
						return bin, nil
					}
				}
			}
		}
	}
	// A GUI terminal may not inherit the installer's PATH. Never replace
	// an explicit executable, or search relative to the caller's cwd.
	if name == "omp" && runtime.GOOS != "windows" && filepath.IsAbs(home) {
		if bin, err := exec.LookPath(filepath.Join(home, ".local", "bin", "omp")); err == nil {
			return bin, nil
		}
		if runtime.GOOS == "darwin" {
			if bin, err := exec.LookPath(filepath.Join(home, "Library", "Application Support", "Tern", "omp", "bin", "omp")); err == nil {
				return bin, nil
			}
		}
	}
	return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
}

// StartDetached starts the same supervised child as a terminal launch, but
// does not register the service as a viewer or inherit its terminal size.
func StartDetached(ctx context.Context, h config.Harness, id, dir string, p CommandPlan) (broker.Info, error) {
	p, err := ManagedPlan(h, id, p)
	if err != nil {
		return broker.Info{}, err
	}
	if !p.Managed() || p.Argv[4] != h.Name || p.Argv[5] != h.Format || id != "" && id != p.SessionID {
		return broker.Info{}, errors.New("detached Sessions require an interactive harness command; run helpers and one-shots directly")
	}
	env := shell.MergeEnv(os.Environ(), p.Env, p.UnsetEnv...)
	return startManaged(ctx, p.Argv[2], p.Argv[3:], cmp.Or(p.Dir, dir), env, 0, 0)
}

// RunManaged is the __ax_run terminal entry. Never resume after an attach
// failure. Concurrent starts may join only the verified current owner.
func RunManaged(ctx context.Context, args []string, pick broker.ViewerPicker) error {
	return RunManagedWith(ctx, args, pick, broker.Attach)
}

// RunManagedWith is RunManaged with an injectable terminal viewer attach
// function (such as ternchat.Attach with plain broker.Attach fallback).
func RunManagedWith(ctx context.Context, args []string, pick broker.ViewerPicker, attachFn func(context.Context, string, string, broker.ViewerPicker) error) error {
	if attachFn == nil {
		attachFn = broker.Attach
	}
	if len(args) < 5 || uuid.Validate(args[0]) != nil || !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return errors.New("managed launch requires a terminal and a harness command")
	}
	key, args := args[0], args[1:]
	matches := func(info broker.Info) bool {
		return info.LaunchKey == key && info.ID == args[0] && info.Harness == args[1] && info.Format == args[2] && info.RunID != ""
	}
	// A mux can replay its initial launch command on restore. A switched
	// process is neither an alias for its old ID nor a reason to spawn again.
	for _, info := range broker.List() {
		if info.LaunchKey == key && info.ID != args[0] {
			return errors.New("managed Session changed since launch; select its current ID")
		}
		if matches(info) {
			return attachFn(ctx, info.ID, info.RunID, pick)
		}
	}
	cols, rows, _ := term.GetSize(int(os.Stdin.Fd()))
	// The launcher can be a remote browser; the physical viewer that joins
	// below has its own terminal identity, including on mux replay.
	info, err := startManaged(caller.CLI(ctx), key, args, "", os.Environ(), uint16(cols), uint16(rows))
	if err != nil {
		current, ok := broker.Lookup(args[0])
		if !ok || !matches(current) {
			return err
		}
		info = current
	}
	return attachFn(ctx, info.ID, info.RunID, pick)
}

func startManaged(ctx context.Context, key string, args []string, dir string, env []string, cols, rows uint16) (broker.Info, error) {
	if err := axdir.ValidateSessionID(args[0]); err != nil {
		return broker.Info{}, err
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return broker.Info{}, err
	}
	exe, err := os.Executable()
	if err != nil {
		return broker.Info{}, err
	}
	bin, err := launchExecutable(args[3], dir, env)
	if err != nil {
		return broker.Info{}, fmt.Errorf("harness launch: %w", err)
	}
	argv := append([]string{exe, "__ax_child"}, args...)
	argv[5] = bin
	env = slices.DeleteFunc(env, func(kv string) bool {
		key, _, _ := strings.Cut(kv, "=")
		switch key {
		case "AX_SESSION_ID", "AX_OMP_RESUME_FILE", "AX_OMP_ROUTE_DIR", "AX_DESKTOP_ORIGIN", "AX_PERMISSIONS_DETACHED", "TMUX", "ZELLIJ", "TERM_PROGRAM", "TERM_PROGRAM_VERSION", "SSH_TTY", "PWD":
			return true
		}
		for _, prefix := range []string{"AX_ORIGIN_", "AX_REX_", "AX_ZELLIJ_", "TMUX_", "ZELLIJ_", "REX_", "TERN_", "HERDR_", "HC_"} {
			if strings.HasPrefix(key, prefix) {
				return true
			}
		}
		return false
	})
	env = append(env, "AX_SESSION_ID="+args[0], "PWD="+dir)
	return broker.Start(ctx, broker.Spec{ID: args[0], LaunchKey: key, Harness: args[1], Format: args[2], Dir: dir, Argv: argv, Env: env, Cols: cols, Rows: rows})
}
