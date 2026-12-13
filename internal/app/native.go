package app

import (
	"cmp"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/google/uuid"
)

type nativeCommand struct {
	Argv     []string
	Dir      string
	Env      []string
	UnsetEnv []string
}

var execSessionFn = execSession
var execNativeFn = execNative

func nativeArgv(template []string, values map[string]string, args string) []string {
	argv := make([]string, 0, len(template))
	pairs := make([]string, 0, len(values)*2)
	for k, v := range values {
		pairs = append(pairs, "{"+k+"}", v)
	}
	replace := strings.NewReplacer(pairs...)
	for _, word := range template {
		if word != "{isolation}" || values["isolation"] != "" {
			argv = append(argv, replace.Replace(word))
		}
	}
	if strings.TrimSpace(args) != "" {
		if words, err := shell.SplitPosix(args); err == nil && len(words) > 0 {
			argv = append(argv, words...)
		} else {
			_, argv = shell.ExecReplaceArgs(nativeExecCommand(argv) + " " + args)
		}
	}
	return argv
}

func nativeShellCommand(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	words := []string{shell.Invoke(argv[0])}
	for _, arg := range argv[1:] {
		words = append(words, shell.Quote(arg))
	}
	return strings.Join(words, " ")
}

func nativeExecCommand(argv []string) string {
	command := nativeShellCommand(argv)
	if runtime.GOOS != "windows" {
		command = "exec " + command
	}
	return command
}

func resumeValues(h config.Harness, s session.Session) map[string]string {
	transcript := cmp.Or(s.File, s.ID)
	target := s.ID
	if h.Format == "pi" {
		target = transcript
	}
	isolation := ""
	if s.Isolated {
		isolation = h.IsolationArg
	}
	return map[string]string{"isolation": isolation, "id": s.ID, "session": target, "transcript": transcript, "dir": s.Dir, "model": s.Model}
}

func resumeArgv(h config.Harness, s session.Session, override *string) []string {
	return nativeArgv(openCodeArgv(h, h.ResumeArgv), resumeValues(h, s), argsFor(h, override))
}

func mapToEnvSlice(env map[string]string) []string {
	if len(env) == 0 {
		return nil
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+env[k])
	}
	return out
}

func resumePlan(h config.Harness, s session.Session, override *string) (nativeCommand, error) {
	if strings.HasPrefix(h.Format, "adapter:") {
		var extra []string
		if raw := strings.TrimSpace(argsFor(h, override)); raw != "" {
			if words, err := shell.SplitPosix(raw); err == nil {
				extra = words
			}
		}
		if extPlan, handled, err := harness.PlanExternalResume(config.Config{}, h, s, false, extra); handled {
			if err != nil {
				return nativeCommand{}, err
			}
			if len(extPlan.Argv) == 0 {
				return nativeCommand{}, fmt.Errorf("external harness adapter %q returned empty resume argv", h.Name)
			}
			return nativeCommand{
				Argv: extPlan.Argv,
				Dir:  cmp.Or(extPlan.Dir, s.Dir),
				Env:  mapToEnvSlice(extPlan.Env),
			}, nil
		}
	}
	p := nativeCommand{Dir: s.Dir}
	if len(h.ResumeArgv) > 0 {
		p.Argv = resumeArgv(h, s, override)
	} else if strings.TrimSpace(h.Resume) != "" {
		_, p.Argv = shell.ExecReplaceArgs(resumeCmd(h, s, override))
	} else {
		return p, fmt.Errorf("harness %q has no resume command", h.Name)
	}
	if name, root := h.TranscriptEnv(cmp.Or(s.Database, s.File)); name != "" {
		if root == "" {
			p.UnsetEnv = []string{name}
		} else {
			p.Env = []string{name + "=" + root}
		}
	}
	return p, nil
}

func launchPlan(h config.Harness, dir, id, args string) (nativeCommand, error) {
	if strings.HasPrefix(h.Format, "adapter:") {
		var extra []string
		if raw := strings.TrimSpace(args); raw != "" {
			if words, err := shell.SplitPosix(raw); err == nil {
				extra = words
			}
		}
		if extPlan, handled, err := harness.PlanExternalLaunch(config.Config{}, h, dir, "", false, extra); handled {
			if err != nil {
				return nativeCommand{}, err
			}
			if len(extPlan.Argv) == 0 {
				return nativeCommand{}, fmt.Errorf("external harness adapter %q returned empty launch argv", h.Name)
			}
			return nativeCommand{
				Argv: extPlan.Argv,
				Dir:  cmp.Or(extPlan.Dir, dir),
				Env:  mapToEnvSlice(extPlan.Env),
			}, nil
		}
	}
	p := nativeCommand{Dir: dir}
	if len(h.LaunchArgv) > 0 {
		p.Argv = nativeArgv(openCodeArgv(h, h.LaunchArgv), map[string]string{"newid": id, "dir": dir}, args)
	} else if strings.TrimSpace(h.Launch) != "" {
		_, p.Argv = shell.ExecReplaceArgs(launchCmd(h, &args, id, dir))
	} else {
		return p, fmt.Errorf("harness %q has no launch command", h.Name)
	}
	return p, nil
}

func execSession(h config.Harness, s session.Session, override *string) error {
	plan, err := resumePlan(h, s, override)
	if err != nil {
		return err
	}
	prepareOpenCode(h, &plan)
	prepareCodexIdentity(h, &plan)
	return execNativeFn(s.ID, plan)
}

func configuredNativeArgv(argv []string, setting string) ([]string, error) {
	fields, err := shell.Split(setting)
	if err != nil {
		return nil, fmt.Errorf("shell: %w", err)
	}
	if len(fields) == 0 {
		return argv, nil
	}
	if fields[0] == "" {
		return nil, fmt.Errorf("empty shell command")
	}
	return append(fields, nativeExecCommand(argv)), nil
}

func remoteInteractiveCommand(h config.Host, args ...string) (string, error) {
	argv, err := transportArgv(h, transportInteractive, args...)
	return nativeShellCommand(argv), err
}

// A mux may remove a pane as soon as SSH exits. Keep the remote diagnostic
// in that pane until acknowledged; never wait when there is no terminal.
func holdRemoteLaunchFailure(command string) string {
	return holdLaunchFailure(command, "remote session")
}

func holdLaunchFailure(command, label string) string {
	if runtime.GOOS == "windows" {
		return `try { ` + command + `; $axCode = [int]$LASTEXITCODE } catch { [Console]::Error.WriteLine($_); $axCode = 1 }
if ($axCode -ne 0) {
  [Console]::Error.WriteLine("ax: ` + label + ` exited with status $axCode.")
  if (-not [Console]::IsInputRedirected -and -not [Console]::IsErrorRedirected) {
    [Console]::Error.Write('Press Enter to dismiss. '); [void][Console]::ReadLine()
  }
  exit $axCode
}`
	}
	return "(\n(\n" + command + "\n)" + `
ax_status=$?
if [ "$ax_status" -ne 0 ]; then
  printf '\nax: ` + label + ` exited with status %s.\n' "$ax_status" >&2
  if [ -t 0 ] && [ -t 2 ]; then
    printf 'Press Enter to dismiss. ' >&2
    IFS= read -r ax_ack || :
  fi
fi
exit "$ax_status"
)`
}

func execNative(id string, command nativeCommand) error {
	if len(command.Argv) == 0 || command.Argv[0] == "" {
		return fmt.Errorf("empty harness command")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	command.Argv, err = configuredNativeArgv(command.Argv, cfg.Shell)
	if err != nil {
		return err
	}
	if command.Dir != "" {
		old, oldErr := os.Getwd()
		if err := os.Chdir(command.Dir); err != nil {
			return err
		}
		if oldErr == nil {
			defer os.Chdir(old)
		}
	}
	path, err := exec.LookPath(command.Argv[0])
	if err != nil {
		return err
	}
	if id != "" {
		release, err := live.Claim(id)
		if err != nil {
			return err
		}
		defer release()
		if err := live.CheckIdle(id); err != nil {
			return err
		}
		if os.Getenv("HC_TERMINAL_ID") != "" || os.Getenv("TMUX") != "" && os.Getenv("ZELLIJ") == "" {
			pid := 0
			if runtime.GOOS != "windows" {
				pid = os.Getpid()
			}
			mux.RememberCurrentPane(id, pid)
		}
	}
	return execNativeProcess(id, path, command.Argv, nativeEnvironment(id, command))
}

func nativeEnvironment(id string, command nativeCommand) []string {
	env := shell.MergeEnv(os.Environ(), nil, append([]string{"AX_SESSION_ID"}, command.UnsetEnv...)...)
	if id != "" {
		env = append(env, "AX_SESSION_ID="+id)
	}
	return shell.MergeEnv(env, command.Env)
}

func transcriptCommand(h config.Harness, transcript, command string) string {
	name, root := h.TranscriptEnv(transcript)
	if name == "" {
		return command
	}
	op := shell.SetLiteral(name, root)
	if root == "" {
		op = shell.Unset(name)
	}
	return shell.InheritEnv([]shell.Op{op}, command)
}

func attachArgs(id string, override *string, prefix ...string) []string {
	argv := make([]string, len(prefix), len(prefix)+4)
	copy(argv, prefix)
	argv = append(argv, "attach", id)
	if override != nil {
		argv = append(argv, "--args", *override)
	}
	return argv
}

// A mux hotkey can inherit versioned mise directories long after an upgrade
// removed them. Keep the original lookup order and use stable shims only as
// a fallback, without sourcing an interactive shell or changing the server.
func muxLaunchPath(path string) string {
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

func nativeWindowCommand(argv []string, id string, extraOps ...shell.Op) (string, error) {
	path, err := filepath.Abs(config.Path())
	if err != nil {
		return "", err
	}
	ops := []shell.Op{shell.SetLiteral("AX_CONFIG", path), shell.Unset("AX_SESSION_ID")}
	if id != "" {
		ops[1] = shell.SetLiteral("AX_SESSION_ID", id)
	}
	keys := append([]string{"HOME", "USERPROFILE", "PATH", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR"}, config.StoreEnvironmentKeys()...)
	for _, key := range keys {
		if value, ok := os.LookupEnv(key); ok {
			if key == "PATH" {
				value = muxLaunchPath(value)
			}
			ops = append(ops, shell.SetLiteral(key, value))
		} else {
			ops = append(ops, shell.Unset(key))
		}
	}
	ops = append(ops, extraOps...)
	return shell.InheritEnv(ops, nativeExecCommand(argv)), nil
}

func (a App) LaunchNative(name string, args []string) {
	cfg := loadConfig()
	h, ok := harnessByName(cfg.Harnesses)[name]
	if !ok {
		exitf(2, "ax: unknown harness %q", name)
		return
	}
	dir, err := os.Getwd()
	exitOnError(err, 1, "ax:")
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	id := ""
	if strings.Contains(h.Launch+strings.Join(h.LaunchArgv, " "), "{newid}") {
		id = uuid.NewString()
	}
	var plan nativeCommand
	if strings.HasPrefix(h.Format, "adapter:") {
		if extPlan, handled, extErr := harness.PlanExternalLaunch(cfg, h, dir, "", false, args); handled {
			err = extErr
			if err == nil && len(extPlan.Argv) == 0 {
				err = fmt.Errorf("external harness adapter %q returned empty launch argv", h.Name)
			}
			plan = nativeCommand{
				Argv: extPlan.Argv,
				Dir:  cmp.Or(extPlan.Dir, dir),
				Env:  mapToEnvSlice(extPlan.Env),
			}
		} else {
			err = fmt.Errorf("external harness adapter %q does not support launch", h.Name)
		}
	} else if len(h.LaunchArgv) > 0 {
		plan, err = launchPlan(h, dir, id, "")
		plan.Argv = append(plan.Argv, args...)
	} else {
		words := make([]string, len(args))
		for i, arg := range args {
			words[i] = shell.Quote(arg)
		}
		plan, err = launchPlan(h, dir, id, strings.Join(words, " "))
	}
	exitOnError(err, 1, "ax:")
	prepareOpenCode(h, &plan)
	prepareCodexIdentity(h, &plan)
	preparePiRoute(h, id, &plan)
	if err := execNativeFn(id, plan); err != nil {
		exitf(1, "ax: %v", err)
	}
}
