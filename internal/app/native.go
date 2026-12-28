package app

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/caller"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
	"golang.org/x/term"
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
	return execInteractive(h, s.ID, plan)
}

// execInteractive replaces the calling process with the terminal viewer.
// Only the supervisor may claim the Session. A viewer is never a live owner.
func execInteractive(h config.Harness, id string, plan nativeCommand) error {
	// Redirection is not a request for a one-shot. Classify the command
	// before checking whether this terminal can host its viewer.
	plan, err := harness.ManagedPlan(h, id, plan)
	if err != nil {
		return err
	}
	if plan.Managed() {
		return execNativeFn(plan.SessionID, plan)
	}
	prepareOpenCode(h, &plan)
	prepareCodexIdentity(h, &plan)
	if h.Format == "pi" && len(plan.Argv) >= 3 {
		preparePiRoute(h, id, plan.Argv[2], &plan)
	}
	return execNativeFn(id, plan)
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
	words := h.AXWords(args...)
	if h.IsSSHTransport(fields) {
		warnMissingShell(h)
		if len(args) > 0 {
			switch args[0] {
			case "attach":
				words = h.PrefixSSHPeerPolicy(words)
			case "new":
				words[0] = caller.SSH(caller.CLI(context.Background()), words[0], h.Shell)
			}
		}
	}
	return nativeShellCommand(append(slices.Clone(fields), words...)), nil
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
	if command.Managed() && (!term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd()))) {
		return fmt.Errorf("interactive Sessions require terminal input and output; use ax new --detach --dir DIR HARNESS or ax attach --detach ID")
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
	if command.Managed() {
		return execReplaceFn(command.Argv[0], command.Argv, nativeEnvironment(id, command))
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	omp := id != "" && len(command.Argv) >= 3 && filepath.Base(command.Argv[0]) == "omp" && (command.Argv[1] == "--session-id" || command.Argv[1] == "--resume")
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
		if host := mux.DetectedName(); host == "tern" || host == "rex" || os.Getenv("HC_TERMINAL_ID") != "" || os.Getenv("TMUX") != "" && os.Getenv("ZELLIJ") == "" {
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
	env = shell.MergeEnv(env, command.Env)
	if !command.Managed() {
		env = slices.DeleteFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "OSC7577_TOKEN=") })
	}
	return env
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

func nativeWindowCommand(argv []string, id string, extraOps ...shell.Op) (string, error) {
	path, err := filepath.Abs(config.Path())
	if err != nil {
		return "", err
	}
	ops := []shell.Op{shell.SetLiteral("AX_CONFIG", path), shell.Unset("AX_SESSION_ID")}
	if len(argv) > 1 && (argv[1] == "__ax_run" || argv[1] == "attach") {
		ops = append(ops, shell.SetLiteral(caller.Env, caller.LaunchEnv(caller.CLI(context.Background()))))
	}
	if id != "" {
		ops[1] = shell.SetLiteral("AX_SESSION_ID", id)
	}
	keys := append([]string{"HOME", "USERPROFILE", "PATH", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR"}, config.StoreEnvironmentKeys()...)
	for _, key := range keys {
		if value, ok := os.LookupEnv(key); ok {
			if key == "PATH" {
				value = harness.MuxLaunchPath(value)
			}
			ops = append(ops, shell.SetLiteral(key, value))
		} else {
			ops = append(ops, shell.Unset(key))
		}
	}
	for _, key := range []string{"AX_TERN_NATIVE_CHAT", "TERN_TSP"} {
		if value, ok := os.LookupEnv(key); ok {
			ops = append(ops, shell.SetLiteral(key, value))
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
	plan, err := service.PlanInteractiveLaunch(cfg, h, harness.LaunchPlanOptions{
		Dir: dir, Args: args, LegacyCmd: legacyLaunchCmd,
	}, false)
	exitOnError(err, 1, "ax:")
	if err := execInteractive(h, plan.SessionID, plan); err != nil {
		exitf(1, "ax: %v", err)
	}
}
