package harness

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
)

type ompAdapter struct{ baseAdapter }

func (ompAdapter) IdentifyPanes(panes []mux.Pane, _ []config.Harness, _ map[int]live.ProcOpenFiles) {
	var owners map[string]live.Entry
	loaded := false
	for i := range panes {
		p := &panes[i]
		if !mux.IsOMPPane(*p) {
			continue
		}
		p.SessionID, p.SessionVerified = "", false
		// Agent and PID must come from a foreground observation, not pane_start_command.
		if p.Agent != "omp" || p.Dead || p.Shell() || p.PID <= 0 || !p.Location.IsTarget() || strings.Contains(p.Tag, "/") {
			continue
		}
		if !loaded {
			owners, loaded = live.OMPOwners(), true
		}
		for id, owner := range owners {
			if owner.PID == p.PID {
				p.SessionID, p.SessionVerified = id, true
				break
			}
		}
	}
}

func (ompAdapter) ResumeSupported(s session.Session) error {
	if s.OMPMoved {
		return fmt.Errorf("omp Session %s moved away; resuming this copy would fork it; use the saved Session on the destination host", s.ID)
	}
	if s.Subagent || s.File == "" || s.ID == "" {
		return fmt.Errorf("omp requires a saved main Session to resume; check the main conversation in the original terminal")
	}
	return nil
}

func ompExecutable(name, dir string) (string, error) {
	env := []string{"HOME=" + os.Getenv("HOME"), "PATH=" + MuxLaunchPath(os.Getenv("PATH"))}
	return launchExecutable(config.ExpandHome(name), dir, env)
}

// A lease is a duplicate-open veto only. It does not identify a Target.
func (ompAdapter) CheckAttachBusy(h config.Harness, s session.Session) error {
	// Even competing fresh reports veto a start; none is an input route.
	if _, reported := live.OMPOwners()[s.ID]; reported {
		return fmt.Errorf("omp already has Session %s open; refusing to open a duplicate", s.ID)
	}
	if id, _ := session.OMPHeader(s.File); id == "" || id != s.ID {
		return fmt.Errorf("omp transcript no longer identifies Session %q", s.ID)
	}
	dir, err := filepath.Abs(s.Dir)
	if err != nil {
		return err
	}
	name := "omp"
	if len(h.ResumeArgv) > 0 {
		name = strings.ReplaceAll(h.ResumeArgv[0], "{dir}", s.Dir)
	} else if h.Resume != "" {
		cmds, err := shell.Commands(h.Resume)
		if err != nil || len(cmds) == 0 || len(cmds[len(cmds)-1]) < 2 || cmds[len(cmds)-1][1] != "--resume" {
			return fmt.Errorf("cannot verify omp Session %s ownership: use a direct resume_argv command", s.ID)
		}
		name = cmds[len(cmds)-1][0]
	}
	bin, err := ompExecutable(name, dir)
	if err != nil {
		return fmt.Errorf("cannot verify omp Session %s ownership: missing or non-executable %q: %w", s.ID, name, err)
	}
	plan := CommandPlan{Env: []string{"PWD=" + dir, "PATH=" + MuxLaunchPath(os.Getenv("PATH"))}}
	applyTranscriptEnv(&plan, h, s.File)
	return live.CheckOMPLease(s.ID, bin, dir, shell.MergeEnv(os.Environ(), plan.Env, plan.UnsetEnv...))
}

func StockOMPLaunch(h config.Harness) bool {
	return h.Name == "omp" && h.Format == "omp" && slices.Equal(h.LaunchArgv, []string{"omp", "--session-id", "{newid}"})
}

// Explicit -e paths work under --no-extensions, but --no-tools disables
// extensions entirely. Headless invocations never authorize terminal input.
func OMPInteractive(args []string) bool {
	if len(args) != 0 && live.OMPUtility(args[0]) {
		return false
	}
	for i, arg := range args {
		flag, _, _ := strings.Cut(arg, "=")
		if flag == "--mode" && textMode(args, i) {
			continue
		}
		switch flag {
		case "--":
			return true
		case "--no-tools", "--mode", "--print", "-p", "--export", "--help", "-h", "--version":
			return false
		}
	}
	return true
}

// WrapRoutedLaunch keeps the allocated ID but registers the process inside
// the Target rather than the picker or service that placed it.
func WrapRoutedLaunch(plan *CommandPlan) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	path, err := filepath.Abs(config.Path())
	if err != nil {
		return err
	}
	if plan.Argv[0] == "omp" {
		// A persistent mux may have a different profile from the caller.
		captureEnvKeys(plan, []string{"OMP_PROFILE", "PI_PROFILE", "PI_CODING_AGENT_DIR"}, false)
	}
	plan.Env = append(plan.Env, "AX_CONFIG="+path, "XDG_STATE_HOME="+filepath.Dir(axdir.StatePath()))
	plan.Argv = append([]string{exe, "__ax_" + plan.Argv[0] + "_launch"}, plan.Argv[2:]...)
	return nil
}

func validateOMPArgs(args []string) error {
	for _, arg := range args {
		flag, _, _ := strings.Cut(arg, "=")
		if flag == "--" {
			break
		}
		switch flag {
		case "--session-id", "--resume", "-r", "--restore", "--continue", "-c", "--fork", "--no-session", "--from-claude", "--from-codex", "--from-agy":
			return fmt.Errorf("%s overrides the omp Session selected by ax; use ax attach for a saved Session", flag)
		}
	}
	return nil
}

// OMPPermissions owns args. Keep the selector first (the broker verifies it),
// and place the requested policy before any prompt or -- separator.
func OMPPermissions(h config.Harness, args []string, mode string) ([]string, error) {
	policy, count := live.OMPApproval(args)
	if mode == "" && count < 2 {
		return args, nil
	}
	var flags []string
	if mode == "" {
		flags = []string{"--approval-mode=" + policy}
	} else {
		raw := h.GuardedPermissions
		if mode == "on" {
			raw = h.SkipPermissions
		}
		var err error
		flags, err = shell.SplitPosix(raw)
		policy, count = live.OMPApproval(flags)
		if err != nil || count != 1 || (policy == "yolo") != (mode == "on") || !slices.Contains([]string{"yolo", "always-ask", "always-ask-cached", "write"}, policy) {
			return nil, fmt.Errorf("invalid omp %s permission flags; check skip_permissions and guarded_permissions", mode)
		}
		if err := validateOMPArgs(flags); err != nil {
			return nil, err
		}
	}
	kept := args[:0]
	for len(args) > 0 {
		name, _, n := live.OMPOption(args)
		if n == 0 {
			if args[0] != "--" && strings.HasPrefix(args[0], "-") {
				return nil, fmt.Errorf("cannot verify omp approval options after an unknown or incomplete flag")
			}
			break
		}
		if name != "--auto-approve" && name != "--approval-mode" {
			kept = append(kept, args[:n]...)
		}
		args = args[n:]
	}
	pos := len(kept)
	return slices.Insert(append(kept, args...), pos, flags...), nil
}

func (ompAdapter) StripPermissionPrefix([]string) int { return 0 }

func (ompAdapter) StripPermissionArg(args []string, i int) (int, bool) {
	name, _, n := live.OMPOption(args[i:])
	switch name {
	case "--session-id", "--resume", "-r", "--approval-mode", "--auto-approve":
		return i + n, true
	}
	return i, false
}

func (ompAdapter) PreserveExtraArg(args []string, i int) (int, bool) {
	name, value, n := live.OMPOption(args[i:])
	switch name {
	case "", "--restore", "--session-dir", "--profile", "--cwd", "--goal", "--plan-yolo", "--api-key", "--no-tools", "--print", "-p":
		return i, false
	case "--mode":
		return i + n, value == "text"
	}
	return i + n, true
}
