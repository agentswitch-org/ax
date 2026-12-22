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

type nativeCommand = harness.CommandPlan

var execSessionFn = execSession
var execNativeFn = execNative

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

func resumeArgv(h config.Harness, s session.Session, override *string) []string {
	return harness.ExpandArgvTemplate(harness.ResolveOpenCodeArgv(h, h.ResumeArgv), harness.ResumeTemplateValues(h, s), argsFor(h, override))
}

func resumePlan(h config.Harness, s session.Session, override *string) (nativeCommand, error) {
	return harness.PlanResume(config.Config{}, h, s, harness.ResumePlanOptions{
		Args:      argsFor(h, override),
		LegacyCmd: legacyResumeCmd,
		Override:  override,
	})
}

func launchPlan(h config.Harness, dir, id, args string) (nativeCommand, error) {
	return harness.PlanLaunch(config.Config{}, h, harness.LaunchPlanOptions{
		Dir:       dir,
		NewID:     id,
		RawArgs:   args,
		LegacyCmd: legacyLaunchCmd,
	})
}

func execSession(h config.Harness, s session.Session, override *string) error {
	plan, err := resumePlan(h, s, override)
	if err != nil {
		return err
	}
	prepareOpenCode(h, &plan)
	prepareCodexIdentity(h, &plan)
	preparePiRoute(h, s.ID, s.File, &plan)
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

func remoteInteractiveCommandWithFields(h config.Host, fields []string, args ...string) (string, error) {
	if len(fields) == 0 {
		return "", fmt.Errorf("empty transport for host %q", h.Name)
	}
	if strings.TrimSuffix(strings.ToLower(filepath.Base(fields[0])), ".exe") == "ssh" && !h.RawArgv {
		warnMissingShell(h)
	}
	return nativeShellCommand(append(slices.Clone(fields), h.AXWords(args...)...)), nil
}

func remoteInteractiveCommandResolved(h config.Host, args ...string) (string, error) {
	fields, _, err := h.TransportFields(true)
	if err != nil {
		return "", err
	}
	resolved, ok := mux.ResolveTransportFields(fields)
	if !ok {
		return "", fmt.Errorf("invalid transport for host %q", h.Name)
	}
	return remoteInteractiveCommandWithFields(h, resolved, args...)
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
	omp := id != "" && len(command.Argv) >= 3 && command.Argv[0] == "omp" && (command.Argv[1] == "--session-id" || command.Argv[1] == "--resume")
	trackOMP := omp && runtime.GOOS != "windows" && harness.OMPInteractive(command.Argv[3:])
	if trackOMP {
		if err := prepareOMPRoute(&command); err != nil {
			return err
		}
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
	var release func()
	if id != "" {
		claim := live.Claim
		if omp {
			claim = live.ClaimOMP
		}
		release, err = claim(id)
		if err != nil {
			return err
		}
		defer release()
		if err := live.CheckIdle(id); err != nil {
			return err
		}
		if mux.DetectedName() == "tern" || os.Getenv("HC_TERMINAL_ID") != "" || os.Getenv("TMUX") != "" && os.Getenv("ZELLIJ") == "" {
			pid := 0
			if runtime.GOOS != "windows" {
				pid = os.Getpid()
			}
			mux.RememberCurrentPane(id, pid)
		}
	}
	env := nativeEnvironment(id, command)
	if omp {
		if trackOMP {
			if err := live.StartOMP(id, os.Getpid()); err != nil {
				return err
			}
			mux.RecordZellijOMPLaunch()
		}
		// Never register the launch UUID as a static owner across /new.
		return execOMPProcess(id, path, command.Argv, env, release)
	}
	return execNativeProcess(id, path, command.Argv, env)
}

func nativeEnvironment(id string, command nativeCommand) []string {
	env := shell.MergeEnv(os.Environ(), nil, append([]string{"AX_SESSION_ID", "AX_OMP_RESUME_FILE", "AX_ZELLIJ_OMP"}, command.UnsetEnv...)...)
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

func resumeWindowCommand(h config.Harness, s session.Session, override *string) (string, error) {
	argv := attachArgs(s.ID, override, self())
	if h.Format == "omp" {
		return nativeWindowCommand(argv, s.ID, shell.SetLiteral("AX_OMP_RESUME_FILE", s.File))
	}
	return nativeWindowCommand(argv, s.ID)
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
	plan, err := harness.PlanLaunch(cfg, h, harness.LaunchPlanOptions{
		Dir: dir, NewID: id, Args: args, LegacyCmd: legacyLaunchCmd,
	})
	exitOnError(err, 1, "ax:")
	prepareOpenCode(h, &plan)
	prepareCodexIdentity(h, &plan)
	preparePiRoute(h, id, "", &plan)
	if err := execNativeFn(id, plan); err != nil {
		exitf(1, "ax: %v", err)
	}
}
