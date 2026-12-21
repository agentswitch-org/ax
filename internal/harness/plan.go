package harness

import (
	"cmp"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
)

// CommandPlan is the canonical, transport-agnostic launch or resume plan shared
// by the CLI/TUI (internal/app) and the HTTP/MCP service (internal/service).
type CommandPlan struct {
	Argv     []string
	ShellCmd string // optional pre-rendered legacy template command
	Dir      string
	Env      []string
	UnsetEnv []string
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
	path := config.ExpandHome("~/.opencode/bin/opencode")
	if filepath.IsAbs(path) {
		if _, err := exec.LookPath(path); err == nil {
			argv = slices.Clone(argv)
			argv[0] = path
		}
	}
	return argv
}

// PlanLaunch builds the canonical command plan for starting a new session.
func PlanLaunch(cfg config.Config, h config.Harness, opts LaunchPlanOptions) (CommandPlan, error) {
	extra := slices.Clone(opts.Args)
	var rawWords []string
	if strings.TrimSpace(opts.RawArgs) != "" {
		words, err := shell.SplitPosix(opts.RawArgs)
		if err != nil {
			return CommandPlan{}, fmt.Errorf("invalid launch arguments: %w", err)
		}
		rawWords = words
		extra = append(extra, words...)
	}
	if h.Format == "omp" {
		if err := validateOMPArgs(extra); err != nil {
			return CommandPlan{}, err
		}
	}
	if strings.HasPrefix(h.Format, "adapter:") {
		extPlan, handled, err := PlanExternalLaunch(cfg, h, opts.Dir, opts.Model, opts.Yolo, extra)
		if handled {
			if err != nil {
				return CommandPlan{}, err
			}
			if len(extPlan.Argv) == 0 {
				return CommandPlan{}, fmt.Errorf("external harness adapter %q returned empty launch argv", h.Name)
			}
			return CommandPlan{
				Argv: extPlan.Argv,
				Dir:  cmp.Or(extPlan.Dir, opts.Dir),
				Env:  mapToEnvSlice(extPlan.Env),
			}, nil
		}
	}

	p := CommandPlan{Dir: opts.Dir}
	if len(h.LaunchArgv) > 0 {
		template := ResolveOpenCodeArgv(h, h.LaunchArgv)
		values := map[string]string{"newid": opts.NewID, "dir": opts.Dir}
		argv := ExpandArgvTemplate(template, values, "")
		if mName := strings.TrimSpace(opts.Model); mName != "" && !HasModelFlag(extra) {
			argv = append(argv, "--model", mName)
		}
		if opts.Yolo && strings.TrimSpace(h.SkipPermissions) != "" {
			if words, err := shell.SplitPosix(h.SkipPermissions); err == nil {
				argv = append(argv, words...)
			}
		}
		if len(opts.Args) > 0 {
			argv = append(argv, opts.Args...)
		}
		if len(rawWords) > 0 {
			argv = append(argv, rawWords...)
		}
		p.Argv = argv
		appendCodexNoUpdateCheck(h, &p)
		return p, nil
	}

	if strings.TrimSpace(h.Launch) == "" {
		return p, fmt.Errorf("harness %q has no launch command", h.Name)
	}
	if opts.LegacyCmd != nil && !opts.Yolo && strings.TrimSpace(opts.Model) == "" {
		words := make([]string, 0, len(extra))
		for _, arg := range extra {
			words = append(words, shell.Quote(arg))
		}
		raw := strings.TrimSpace(strings.Join(words, " "))
		_, p.Argv = shell.ExecReplaceArgs(opts.LegacyCmd(h, &raw, opts.NewID, opts.Dir))
		return p, nil
	}
	var quotedExtra []string
	if mName := strings.TrimSpace(opts.Model); mName != "" && !HasModelFlag(extra) {
		quotedExtra = append(quotedExtra, "--model", shell.Quote(mName))
	}
	if opts.Yolo && strings.TrimSpace(h.SkipPermissions) != "" {
		if words, err := shell.SplitPosix(h.SkipPermissions); err == nil {
			for _, w := range words {
				quotedExtra = append(quotedExtra, shell.Quote(w))
			}
		}
	}
	for _, a := range extra {
		quotedExtra = append(quotedExtra, shell.Quote(a))
	}
	cmd := strings.TrimSpace(strings.NewReplacer(
		"{newid}", shell.Quote(opts.NewID),
		"{dir}", shell.Quote(opts.Dir),
		"{args}", strings.Join(quotedExtra, " "),
	).Replace(h.Launch))
	p.ShellCmd = cmd
	_, p.Argv = shell.ExecReplaceArgs(cmd)
	return p, nil
}

// PlanResume builds the canonical command plan for resuming an existing session,
// preserving TranscriptEnv (for multi-account stores) and isolation flags.
func PlanResume(cfg config.Config, h config.Harness, s session.Session, opts ResumePlanOptions) (CommandPlan, error) {
	extraStr := strings.TrimSpace(opts.Args)
	var extra []string
	if extraStr != "" {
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
		if err := validateOMPArgs(extra); err != nil {
			return CommandPlan{}, err
		}
		for _, arg := range extra {
			flag, _, _ := strings.Cut(arg, "=")
			if flag == "--" {
				break
			}
			if flag == "--profile" || flag == "--session-dir" {
				return CommandPlan{}, fmt.Errorf("%s overrides the saved omp store", flag)
			}
		}
	}
	model := strings.TrimSpace(opts.Model)
	if strings.HasPrefix(h.Format, "adapter:") {
		extExtra := slices.Clone(extra)
		if model != "" && !HasModelFlag(extExtra) {
			extExtra = append(extExtra, "--model", model)
		}
		extPlan, handled, err := PlanExternalResume(cfg, h, s, opts.Yolo, extExtra)
		if handled {
			if err != nil {
				return CommandPlan{}, err
			}
			if len(extPlan.Argv) == 0 {
				return CommandPlan{}, fmt.Errorf("external harness adapter %q returned empty resume argv", h.Name)
			}
			return CommandPlan{
				Argv: extPlan.Argv,
				Dir:  cmp.Or(extPlan.Dir, s.Dir),
				Env:  mapToEnvSlice(extPlan.Env),
			}, nil
		}
	}

	p := CommandPlan{Dir: s.Dir}
	if len(h.ResumeArgv) > 0 {
		template := ResolveOpenCodeArgv(h, h.ResumeArgv)
		values := ResumeTemplateValues(h, s)
		argv := ExpandArgvTemplate(template, values, "")
		if model != "" && !HasModelFlag(extra) {
			argv = append(argv, "--model", model)
		}
		if opts.Yolo && strings.TrimSpace(h.SkipPermissions) != "" {
			if words, err := shell.SplitPosix(h.SkipPermissions); err == nil {
				argv = append(argv, words...)
			}
		}
		if len(extra) > 0 {
			argv = append(argv, extra...)
		}
		p.Argv = argv
		appendCodexNoUpdateCheck(h, &p)
	} else if strings.TrimSpace(h.Resume) != "" {
		if opts.LegacyCmd != nil && !opts.Yolo && model == "" && len(extra) == 0 {
			_, p.Argv = shell.ExecReplaceArgs(opts.LegacyCmd(h, s, opts.Override))
		} else {
			vals := ResumeTemplateValues(h, s)
			var quotedExtra []string
			if model != "" && !HasModelFlag(extra) {
				quotedExtra = append(quotedExtra, "--model", shell.Quote(model))
			}
			if opts.Yolo && strings.TrimSpace(h.SkipPermissions) != "" {
				if words, err := shell.SplitPosix(h.SkipPermissions); err == nil {
					for _, w := range words {
						quotedExtra = append(quotedExtra, shell.Quote(w))
					}
				}
			}
			for _, a := range extra {
				quotedExtra = append(quotedExtra, shell.Quote(a))
			}
			cmd := strings.TrimSpace(strings.NewReplacer(
				"{id}", shell.Quote(vals["id"]),
				"{session}", shell.Quote(vals["session"]),
				"{transcript}", shell.Quote(vals["transcript"]),
				"{dir}", shell.Quote(cmp.Or(vals["dir"], ".")),
				"{model}", shell.Quote(cmp.Or(model, vals["model"])),
				"{isolation}", vals["isolation"],
				"{args}", strings.Join(quotedExtra, " "),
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
	for i := 1; i < len(p.Argv); i++ {
		switch p.Argv[i] {
		case "-h", "--help", "-V", "--version":
			return
		}
		if p.Argv[i] == "--" {
			break
		}
		if v, _, ok := matchFlagValue(p.Argv, i, "-c", "--config"); ok && strings.HasPrefix(v, "check_for_update_on_startup=") {
			return
		}
	}
	insertAt := 1
	for i := 1; i < len(p.Argv); i++ {
		arg := p.Argv[i]
		if arg == "--" {
			break
		}
		if _, next, ok := matchFlagValue(p.Argv, i, "--model", "-m", "--config", "-c", "--cd", "-C", "--sandbox", "-s",
			"--ask-for-approval", "-a", "--profile", "-p", "--enable", "--disable", "--image", "-i", "--add-dir",
			"--local-provider", "--remote", "--remote-auth-token-env", "--env"); ok {
			i = next - 1
			continue
		}
		if strings.HasPrefix(arg, "-") {
			continue
		}
		switch arg {
		case "resume", "fork":
			insertAt = i + 1
			if insertAt < len(p.Argv) && !strings.HasPrefix(p.Argv[insertAt], "-") {
				insertAt++
			}
		case "agents", "exec", "e", "review", "login", "logout", "mcp", "plugin",
			"app-server", "remote-control", "app", "completion", "update",
			"doctor", "sandbox", "debug", "queue", "archive", "delete",
			"migrate-rollouts", "migrate-nfs-db", "unarchive", "exec-server",
			"features", "help":
			return
		}
		break
	}
	p.Argv = slices.Insert(p.Argv, insertAt, "-c", "check_for_update_on_startup=false")
}

// RenderShellCommand quotes argv as a shell command suitable for passing to a
// multiplexer pane, applying AX_SESSION_ID hygiene and plan Env/UnsetEnv.
func RenderShellCommand(plan CommandPlan, sessionID string) string {
	cmd := strings.TrimSpace(plan.ShellCmd)
	if cmd == "" {
		if len(plan.Argv) == 0 {
			return ""
		}
		words := make([]string, len(plan.Argv))
		words[0] = shell.Invoke(plan.Argv[0])
		for i := 1; i < len(plan.Argv); i++ {
			words[i] = shell.Quote(plan.Argv[i])
		}
		cmd = strings.Join(words, " ")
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
		"isolation":  isolation,
		"id":         s.ID,
		"session":    target,
		"transcript": transcript,
		"dir":        s.Dir,
		"model":      s.Model,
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
	words := make([]string, len(argv))
	if len(argv) > 0 {
		words[0] = shell.Invoke(argv[0])
		for i := 1; i < len(argv); i++ {
			words[i] = shell.Quote(argv[i])
		}
	}
	base := strings.Join(words, " ")
	if runtime.GOOS != "windows" && base != "" {
		base = "exec " + base
	}
	_, wrapped := shell.ExecReplaceArgs(base + " " + rawArgs)
	return wrapped
}

// HasModelFlag reports whether args already specifies a model selection flag.
func HasModelFlag(args []string) bool {
	for _, a := range args {
		if a == "--model" || a == "-m" || strings.HasPrefix(a, "--model=") {
			return true
		}
	}
	return false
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
