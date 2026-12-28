package harness

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
)

// CommandPlan is the canonical, transport-agnostic launch or resume plan shared
// by the CLI/TUI (internal/app) and the HTTP/MCP service (internal/service).
type CommandPlan struct {
	SessionID string // original launch or resume identity, before any shell wrapping
	Argv      []string
	ShellCmd  string // optional pre-rendered legacy template command
	Dir       string
	Env       []string
	UnsetEnv  []string
}

// LaunchPlanOptions parameterizes a new harness session command plan.
type LaunchPlanOptions struct {
	Dir       string
	NewID     string
	Model     string
	Yolo      bool
	Args      []string
	RawArgs   string
	LegacyCmd func(h config.Harness, args *string, id, dir string) string
}

// ResumePlanOptions parameterizes resuming an existing harness session.
type ResumePlanOptions struct {
	Model     string
	Yolo      bool
	Args      string
	LegacyCmd func(h config.Harness, s session.Session, override *string) string
	Override  *string
}

// LookupConfig resolves a configured harness by exact name, with the built-in
// "antigravity" alias falling back to the antigravity format entry ("agy").
func LookupConfig(harnesses []config.Harness, name string) (config.Harness, bool) {
	for _, h := range harnesses {
		if h.Name == name {
			return h, true
		}
	}
	if name == "antigravity" {
		for _, h := range harnesses {
			if h.Format == "antigravity" {
				return h, true
			}
		}
	}
	return config.Harness{}, false
}

// ResolveOpenCodeArgv falls back to ~/.opencode/bin/opencode when mux hotkeys
// run with a minimal PATH that predates OpenCode's installer.
func ResolveOpenCodeArgv(h config.Harness, argv []string) []string {
	if h.Format != "opencode" || runtime.GOOS == "windows" || len(argv) == 0 || argv[0] != "opencode" {
		return argv
	}
	if _, err := exec.LookPath("opencode"); !errors.Is(err, exec.ErrNotFound) {
		return argv
	}
	if path := config.ExpandHome("~/.opencode/bin/opencode"); filepath.IsAbs(path) {
		if _, err := exec.LookPath(path); err == nil {
			argv = slices.Clone(argv)
			argv[0] = path
		}
	}
	return argv
}

func externalCommandPlan(extPlan adapter.LaunchPlan, handled bool, err error, hName, verb, id, dir string) (CommandPlan, bool, error) {
	if !handled {
		return CommandPlan{}, false, nil
	}
	if err != nil {
		return CommandPlan{}, true, err
	}
	if len(extPlan.Argv) == 0 {
		return CommandPlan{}, true, fmt.Errorf("external harness adapter %q returned empty %s argv", hName, verb)
	}
	return CommandPlan{
		Argv: extPlan.Argv, Dir: cmp.Or(extPlan.Dir, dir),
		SessionID: id, Env: mapToEnvSlice(extPlan.Env),
	}, true, nil
}

func quoteLegacyExtra(h config.Harness, model string, yolo bool, extra []string) string {
	var quoted []string
	if model != "" && !HasModelFlag(extra) {
		quoted = append(quoted, "--model", shell.Quote(model))
	}
	if yolo && strings.TrimSpace(h.SkipPermissions) != "" {
		if words, err := shell.SplitPosix(h.SkipPermissions); err == nil {
			for _, w := range words {
				quoted = append(quoted, shell.Quote(w))
			}
		}
	}
	for _, a := range extra {
		quoted = append(quoted, shell.Quote(a))
	}
	return strings.Join(quoted, " ")
}

func quoteArgv(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	words := make([]string, len(argv))
	words[0] = shell.Invoke(argv[0])
	for i := 1; i < len(argv); i++ {
		words[i] = shell.Quote(argv[i])
	}
	return strings.Join(words, " ")
}

func preparePlanExtra(h config.Harness, extra []string, yolo, launch, hasArgv bool) ([]string, bool, error) {
	if h.Format == "omp" {
		if err := validateOMPArgs(extra); err != nil {
			return nil, false, err
		}
		if !launch {
			for _, arg := range extra {
				flag, _, _ := strings.Cut(arg, "=")
				if flag == "--" {
					break
				}
				if flag == "--profile" || flag == "--session-dir" {
					return nil, false, fmt.Errorf("%s overrides the saved omp store", flag)
				}
			}
		}
		if !hasArgv {
			var err error
			if extra, err = ompPlanArgs(h, extra, yolo); err != nil {
				return nil, false, err
			}
			yolo = false
		}
		return extra, yolo, nil
	}
	return extra, yolo, checkSessionSelectors(h, extra, launch)
}

func buildArgvPlan(h config.Harness, tmpl []string, vals map[string]string, model string, extra []string, yolo, resolveOMP bool, ompDir string, p *CommandPlan) error {
	argv := ExpandArgvTemplate(ResolveOpenCodeArgv(h, tmpl), vals, "")
	if resolveOMP && h.Format == "omp" && len(argv) > 0 {
		// Resolve the same executable used for the native lease check.
		if bin, err := ompExecutable(argv[0], ompDir); err == nil {
			argv[0] = bin
		}
	}
	if model != "" && !HasModelFlag(extra) {
		argv = append(argv, "--model", model)
	}
	var err error
	if p.Argv, err = planArguments(h, argv, extra, yolo); err != nil {
		return err
	}
	appendCodexNoUpdateCheck(h, p)
	return nil
}

// PlanLaunch builds the canonical command plan for starting a new session.
func PlanLaunch(cfg config.Config, h config.Harness, opts LaunchPlanOptions) (CommandPlan, error) {
	extra := slices.Clone(opts.Args)
	if strings.TrimSpace(opts.RawArgs) != "" {
		words, err := shell.SplitPosix(opts.RawArgs)
		if err != nil {
			return CommandPlan{}, fmt.Errorf("invalid launch arguments: %w", err)
		}
		extra = append(extra, words...)
	}
	var err error
	if extra, opts.Yolo, err = preparePlanExtra(h, extra, opts.Yolo, true, len(h.LaunchArgv) > 0); err != nil {
		return CommandPlan{}, err
	}
	model := strings.TrimSpace(opts.Model)
	if strings.HasPrefix(h.Format, "adapter:") {
		extPlan, handled, err := PlanExternalLaunch(cfg, h, opts.Dir, opts.Model, opts.Yolo, extra)
		if p, ok, pErr := externalCommandPlan(extPlan, handled, err, h.Name, "launch", opts.NewID, opts.Dir); ok {
			return p, pErr
		}
	}

	p := CommandPlan{Dir: opts.Dir, SessionID: opts.NewID}
	if len(h.LaunchArgv) > 0 {
		if err := buildArgvPlan(h, h.LaunchArgv, map[string]string{"newid": opts.NewID, "dir": opts.Dir}, model, extra, opts.Yolo, false, "", &p); err != nil {
			return CommandPlan{}, err
		}
		return p, nil
	}
	if strings.TrimSpace(h.Launch) == "" {
		return p, fmt.Errorf("harness %q has no launch command", h.Name)
	}
	if opts.LegacyCmd != nil && !opts.Yolo && model == "" {
		raw := strings.TrimSpace(quoteLegacyExtra(h, "", false, extra))
		_, p.Argv = shell.ExecReplaceArgs(opts.LegacyCmd(h, &raw, opts.NewID, opts.Dir))
		return p, nil
	}
	cmd := strings.TrimSpace(strings.NewReplacer(
		"{newid}", shell.Quote(opts.NewID),
		"{dir}", shell.Quote(opts.Dir),
		"{args}", quoteLegacyExtra(h, model, opts.Yolo, extra),
	).Replace(h.Launch))
	p.ShellCmd = cmd
	_, p.Argv = shell.ExecReplaceArgs(cmd)
	return p, nil
}

// PlanResume builds the canonical command plan for resuming an existing session,
// preserving TranscriptEnv (for multi-account stores) and isolation flags.
func PlanResume(cfg config.Config, h config.Harness, s session.Session, opts ResumePlanOptions) (CommandPlan, error) {
	var extra []string
	if extraStr := strings.TrimSpace(opts.Args); extraStr != "" {
		words, err := shell.SplitPosix(extraStr)
		if err != nil {
			return CommandPlan{}, fmt.Errorf("invalid resume arguments: %w", err)
		}
		extra = words
	}
	if h.Format == "omp" {
		if err := ResumeSupported(h, s); err != nil {
			return CommandPlan{}, err
		}
	}
	var err error
	if extra, opts.Yolo, err = preparePlanExtra(h, extra, opts.Yolo, false, len(h.ResumeArgv) > 0); err != nil {
		return CommandPlan{}, err
	}
	model := strings.TrimSpace(opts.Model)
	if strings.HasPrefix(h.Format, "adapter:") {
		extExtra := slices.Clone(extra)
		if model != "" && !HasModelFlag(extExtra) {
			extExtra = append(extExtra, "--model", model)
		}
		extPlan, handled, err := PlanExternalResume(cfg, h, s, opts.Yolo, extExtra)
		if p, ok, pErr := externalCommandPlan(extPlan, handled, err, h.Name, "resume", s.ID, s.Dir); ok {
			return p, pErr
		}
	}

	p := CommandPlan{Dir: s.Dir, SessionID: s.ID}
	vals := ResumeTemplateValues(h, s)
	if len(h.ResumeArgv) > 0 {
		if err := buildArgvPlan(h, h.ResumeArgv, vals, model, extra, opts.Yolo, true, s.Dir, &p); err != nil {
			return CommandPlan{}, err
		}
	} else if strings.TrimSpace(h.Resume) != "" {
		if opts.LegacyCmd != nil && !opts.Yolo && model == "" && len(extra) == 0 {
			_, p.Argv = shell.ExecReplaceArgs(opts.LegacyCmd(h, s, opts.Override))
		} else {
			cmd := strings.TrimSpace(strings.NewReplacer(
				"{id}", shell.Quote(vals["id"]),
				"{session}", shell.Quote(vals["session"]),
				"{transcript}", shell.Quote(vals["transcript"]),
				"{dir}", shell.Quote(cmp.Or(vals["dir"], ".")),
				"{model}", shell.Quote(cmp.Or(model, vals["model"])),
				"{isolation}", vals["isolation"],
				"{args}", quoteLegacyExtra(h, model, opts.Yolo, extra),
			).Replace(h.Resume))
			p.ShellCmd = cmd
			_, p.Argv = shell.ExecReplaceArgs(cmd)
		}
	} else {
		return p, fmt.Errorf("harness %q has no resume command", h.Name)
	}

	applyTranscriptEnv(&p, h, cmp.Or(s.Database, s.File))
	return p, nil
}

func planArguments(h config.Harness, argv, extra []string, yolo bool) ([]string, error) {
	if h.Format == "omp" {
		argv = append(argv, extra...)
		args, err := ompPlanArgs(h, argv[1:], yolo)
		if err != nil {
			return nil, err
		}
		return append(argv[:1], args...), nil
	}
	if yolo && strings.TrimSpace(h.SkipPermissions) != "" {
		if words, err := shell.SplitPosix(h.SkipPermissions); err == nil {
			argv = append(argv, words...)
		}
	}
	return append(argv, extra...), nil
}

func ompPlanArgs(h config.Harness, args []string, yolo bool) ([]string, error) {
	mode := ""
	if yolo {
		mode = "on"
	}
	return OMPPermissions(h, args, mode)
}

func applyTranscriptEnv(p *CommandPlan, h config.Harness, path string) {
	if h.Format == "omp" {
		// A named profile takes precedence over PI_CODING_AGENT_DIR.
		// Pin the saved store even if the caller changed profiles.
		p.UnsetEnv = append(p.UnsetEnv, "OMP_PROFILE", "PI_PROFILE", "PI_CODING_AGENT_DIR")
	}
	if name, root := h.TranscriptEnv(path); name != "" {
		if root == "" {
			p.UnsetEnv = append(p.UnsetEnv, name)
		} else {
			p.Env = append(p.Env, name+"="+root)
		}
	}
}

func appendCodexNoUpdateCheck(h config.Harness, p *CommandPlan) {
	if h.Format != "codex" || p == nil || len(p.Argv) == 0 || !MatchBinary(p.Argv[0], h) {
		return
	}
	// With an explicit Node script, argv[1] belongs to the interpreter.
	// Never insert Codex's -c option before the script.
	if filepath.Base(p.Argv[0]) == "node" {
		return
	}
	insertAt := codexInteractivePosition(p.Argv)
	if insertAt == 0 {
		return
	}
	for i := 1; i < len(p.Argv) && p.Argv[i] != "--"; i++ {
		if v, _, ok := matchFlagValue(p.Argv, i, "-c", "--config"); ok && strings.HasPrefix(v, "check_for_update_on_startup=") {
			return
		}
	}
	p.Argv = slices.Insert(p.Argv, insertAt, "-c", "check_for_update_on_startup=false")
}

var (
	sessionSelectorFlags = map[string][]string{
		"claude":      {"--session-id", "--resume", "-r", "--continue", "-c", "--fork-session"},
		"grok":        {"--session-id", "-s", "--resume", "-r", "--continue", "-c"},
		"pi":          {"--session-id", "--session", "--resume", "-r", "--continue", "-c"},
		"antigravity": {"--conversation", "--resume", "-r", "--continue", "-c"},
		"opencode":    {"--session", "-s", "--continue", "-c", "--fork"},
	}
	resumeOnlySelectorFlags = map[string][]string{
		"codex":    {"--last"},
		"pi":       {"--no-session", "--session-dir", "--fork"},
		"opencode": {"--standalone"},
	}
)

// A new launch claims a fresh ID. Don't let extra native arguments turn it
// into a resume, or redirect a checked resume to a different conversation.
func checkSessionSelectors(h config.Harness, args []string, launch bool) error {
	if h.Format == "codex" && launch {
		if i := codexCommandIndex(args); i >= 0 && args[i] == "resume" && !codexHelp(args) {
			return errors.New("codex resume selects existing history; use ax attach for a saved Session")
		}
		return nil
	}
	base, extra := sessionSelectorFlags[h.Format], resumeOnlySelectorFlags[h.Format]
	if len(base) == 0 && (launch || len(extra) == 0) {
		return nil
	}
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if flag, _, _ := strings.Cut(arg, "="); slices.Contains(base, flag) || (!launch && slices.Contains(extra, flag)) {
			return fmt.Errorf("%s overrides the %s Session selected by ax; use ax attach for a saved Session", flag, h.Name)
		}
	}
	return nil
}

func codexHelp(args []string) bool {
	for _, arg := range args {
		switch arg {
		case "--":
			return false
		case "-h", "--help", "-V", "--version":
			return true
		}
	}
	return false
}

// Zero denotes a non-interactive invocation. Skip option values before
// interpreting a word such as "exec" as a subcommand rather than a model.
func codexInteractivePosition(argv []string) int {
	if codexHelp(argv[1:]) {
		return 0
	}
	insertAt := 1
	if i := codexCommandIndex(argv[1:]); i >= 0 {
		i++ // account for argv[0]
		switch argv[i] {
		case "resume", "fork":
			insertAt = i + 1
			if insertAt < len(argv) && !strings.HasPrefix(argv[insertAt], "-") {
				insertAt++
			}
		case "agents", "exec", "e", "review", "login", "logout", "mcp", "plugin",
			"app-server", "mcp-server", "remote-control", "app", "completion", "update",
			"doctor", "sandbox", "debug", "queue", "archive", "delete",
			"migrate-rollouts", "migrate-nfs-db", "unarchive", "exec-server",
			"features", "help":
			return 0
		}
	}
	return insertAt
}

func codexCommandIndex(args []string) int {
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			break
		}
		if _, next, ok := matchFlagValue(args, i, "--model", "-m", "--config", "-c", "--cd", "-C", "--sandbox", "-s",
			"--ask-for-approval", "-a", "--profile", "-p", "--enable", "--disable", "--image", "-i", "--add-dir",
			"--local-provider", "--remote", "--remote-auth-token-env", "--env"); ok {
			i = next - 1
			continue
		}
		if !strings.HasPrefix(args[i], "-") {
			return i
		}
	}
	return -1
}

// RenderShellCommand quotes argv as a shell command suitable for passing to a
// multiplexer pane, applying AX_SESSION_ID hygiene and plan Env/UnsetEnv.
func RenderShellCommand(plan CommandPlan, sessionID string) string {
	cmd := strings.TrimSpace(plan.ShellCmd)
	if cmd == "" {
		if cmd = quoteArgv(plan.Argv); cmd == "" {
			return ""
		}
	}
	var ops []shell.Op
	if sessionID != "" {
		ops = append(ops, shell.SetLiteral("AX_SESSION_ID", sessionID))
	} else {
		ops = append(ops, shell.Unset("AX_SESSION_ID"))
	}
	for _, name := range plan.UnsetEnv {
		if name != "" {
			ops = append(ops, shell.Unset(name))
		}
	}
	for _, kv := range plan.Env {
		if k, v, ok := strings.Cut(kv, "="); ok && k != "" {
			ops = append(ops, shell.SetLiteral(k, v))
		}
	}
	if runtime.GOOS != "windows" && plan.ShellCmd == "" && !strings.HasPrefix(cmd, "exec ") {
		cmd = "exec " + cmd
	}
	if len(ops) > 0 {
		cmd = shell.InheritEnv(ops, cmd)
	}
	return cmd
}

func ResumeTemplateValues(h config.Harness, s session.Session) map[string]string {
	transcript := cmp.Or(s.File, s.ID)
	target := s.ID
	if h.Format == "pi" || h.Format == "omp" {
		target = transcript
	}
	isolation := ""
	if s.Isolated {
		isolation = h.IsolationArg
	}
	return map[string]string{
		"isolation": isolation, "id": s.ID, "session": target,
		"transcript": transcript, "dir": s.Dir, "model": s.Model,
	}
}

func ExpandArgvTemplate(template []string, values map[string]string, rawArgs string) []string {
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
	if strings.TrimSpace(rawArgs) != "" {
		argv = appendRawArgs(argv, rawArgs)
	}
	return argv
}

func appendRawArgs(argv []string, rawArgs string) []string {
	if words, err := shell.SplitPosix(rawArgs); err == nil && len(words) > 0 {
		return append(argv, words...)
	}
	base := quoteArgv(argv)
	if runtime.GOOS != "windows" && base != "" {
		base = "exec " + base
	}
	_, wrapped := shell.ExecReplaceArgs(base + " " + rawArgs)
	return wrapped
}

// HasModelFlag reports whether args already specifies a model selection flag.
func HasModelFlag(args []string) bool {
	return slices.ContainsFunc(args, func(a string) bool {
		return a == "--model" || a == "-m" || strings.HasPrefix(a, "--model=")
	})
}

func mapToEnvSlice(env map[string]string) []string {
	if len(env) == 0 {
		return nil
	}
	out := make([]string, 0, len(env))
	for _, k := range slices.Sorted(maps.Keys(env)) {
		out = append(out, k+"="+env[k])
	}
	return out
}
