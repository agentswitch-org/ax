package app

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/agentswitch-org/ax/internal/view"
)

type permissionPreStopError struct{ err error }

func (e permissionPreStopError) Error() string { return e.err.Error() }
func (e permissionPreStopError) Unwrap() error { return e.err }

// IsPermissionPreStop reports whether a permission relaunch failed before
// stopping the original live Session process.
func IsPermissionPreStop(err error) bool {
	var target permissionPreStopError
	return errors.As(err, &target)
}

func permissionSupported(h config.Harness) bool {
	return len(h.ResumeArgv) > 0 && h.SkipPermissions != "" && !(h.AlwaysYOLO && h.GuardedPermissions == "")
}

// Always use a native argv resume, not shell text pasted into the Session.
func permissionPlan(h config.Harness, s session.Session, mode string) (nativeCommand, string, error) {
	return permissionPlanWithExtra(h, s, mode, nil)
}

func harnessMatchesSession(h config.Harness, s session.Session) bool {
	if h.Name == "" {
		return false
	}
	if s.Harness == h.Name {
		return true
	}
	return h.Format == "antigravity" && (s.Harness == "antigravity" || s.Harness == "agy")
}

func permissionPlanWithExtra(h config.Harness, s session.Session, mode string, extra []string) (nativeCommand, string, error) {
	if s.Host != "" || s.Subagent || s.LivePane != "" || s.ID == "" || !harnessMatchesSession(h, s) || !permissionSupported(h) {
		return nativeCommand{}, "", errors.New("permission changes require a supported, saved local Session")
	}
	flags := h.GuardedPermissions
	if mode == "on" {
		flags = h.SkipPermissions
	} else if mode != "off" {
		return nativeCommand{}, "", errors.New("expected YOLO on or off")
	}
	var words []string
	if strings.TrimSpace(flags) != "" {
		var err error
		words, err = shell.Split(flags)
		if err != nil || len(words) == 0 {
			return nativeCommand{}, "", fmt.Errorf("invalid permission flags for %s", h.Name)
		}
	} else if mode == "on" {
		return nativeCommand{}, "", fmt.Errorf("invalid permission flags for %s", h.Name)
	}
	empty := ""
	plan, err := resumePlan(h, s, &empty)
	if err == nil {
		prepareOpenCode(h, &plan)
		prepareCodexIdentity(h, &plan)
		plan.Argv = append(plan.Argv, extra...)
		plan.Argv = append(plan.Argv, words...)
	}
	return plan, flags, err
}

func unwrapLiteralArgv(cmd string) ([]string, bool) {
	trimmed := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(cmd), "& "))
	if trimmed == "" {
		return nil, false
	}
	argv, err := shell.SplitPosix(trimmed)
	if err != nil || len(argv) == 0 {
		return nil, false
	}
	for range 4 {
		base := filepath.Base(argv[0])
		switch base {
		case "exec", "command", "nohup":
			argv = argv[1:]
			if len(argv) > 0 && argv[0] == "--" {
				argv = argv[1:]
			}
		case "env":
			argv = argv[1:]
			for len(argv) > 0 && (argv[0] == "--" || strings.Contains(argv[0], "=")) {
				argv = argv[1:]
			}
		case "sh", "bash", "zsh", "dash", "ksh":
			if len(argv) >= 3 && argv[1] == "-c" {
				inner, err := shell.SplitPosix(argv[2])
				if err != nil || len(inner) == 0 {
					return nil, false
				}
				argv = inner
				continue
			}
			return nil, false
		default:
			return argv, true
		}
		if len(argv) == 0 {
			return nil, false
		}
	}
	return nil, false
}

func matchesExpectedHarnessArgv0(argv0 string, h config.Harness) bool {
	base := filepath.Base(argv0)
	trimmed := strings.TrimSuffix(base, ".exe")
	if len(h.ResumeArgv) > 0 {
		want := strings.TrimSuffix(filepath.Base(h.ResumeArgv[0]), ".exe")
		if strings.EqualFold(trimmed, want) {
			return true
		}
	}
	switch h.Format {
	case "grok":
		return live.IsGrokBinary(base)
	case "antigravity":
		return strings.EqualFold(trimmed, "agy")
	case "claude", "codex", "opencode":
		return strings.EqualFold(trimmed, h.Format)
	}
	return false
}

// Refuse to silently discard restrictive or unrecognized launch options (e.g.
// a deny rule or custom profile) when interrupting a live owner, while
// preserving safe interactive options (model, effort, tools, etc.) across the
// permission toggle. Stopped Sessions resume like Enter, with just the chosen
// permission arguments.
func ordinaryModeLaunch(h config.Harness, s session.Session, e live.Entry) bool {
	_, ok := preservedPermissionArgs(h, s, e)
	return ok
}

func preservedPermissionArgs(h config.Harness, s session.Session, e live.Entry) ([]string, bool) {
	empty := ""
	resume := resumeArgv(h, s, &empty)
	launch, err := launchPlan(h, s.Dir, s.ID, "")
	if err != nil {
		return nil, false
	}
	bases := [][]string{resume, launch.Argv}
	if h.Format == "codex" {
		if p, err := resumePlan(h, s, &empty); err == nil {
			prepareCodexIdentity(h, &p)
			bases = append(bases, p.Argv)
		}
		prepareCodexIdentity(h, &launch)
		bases = append(bases, launch.Argv)
	}
	if len(resume) > 0 && (h.Format == "grok" || h.Format == "antigravity" || h.Format == "claude" || h.Format == "opencode") {
		bases = append(bases, resume[:1])
		if h.Format == "claude" {
			bases = append(bases, []string{resume[0], "--resume", s.ID})
		}
	}
	for _, base := range bases {
		for _, flags := range []string{"", h.SkipPermissions, h.GuardedPermissions} {
			words, err := shell.Split(flags)
			if err == nil && nativeShellCommand(append(slices.Clone(base), words...)) == e.Cmd {
				return nil, true
			}
		}
	}

	argv, ok := unwrapLiteralArgv(e.Cmd)
	if !ok || !matchesExpectedHarnessArgv0(argv[0], h) {
		return nil, false
	}
	skipWords, _ := shell.Split(h.SkipPermissions)
	guardedWords, _ := shell.Split(h.GuardedPermissions)
	return filterPermissionLaunchArgs(h.Format, argv[1:], skipWords, guardedWords)
}

func matchFlagValue(args []string, i int, names ...string) (val string, next int, matched bool) {
	a := args[i]
	for _, name := range names {
		if a == name {
			if i+1 < len(args) {
				return args[i+1], i + 2, true
			}
			return "", i, false
		}
		if v, ok := strings.CutPrefix(a, name+"="); ok {
			return v, i + 1, true
		}
	}
	return "", i, false
}

func matchExactSequence(args []string, i int, seq []string) bool {
	if len(seq) == 0 || i+len(seq) > len(args) {
		return false
	}
	return slices.Equal(args[i:i+len(seq)], seq)
}

func filterPermissionLaunchArgs(format string, args, skipWords, guardedWords []string) ([]string, bool) {
	var preserved []string
	i := 0
	if format == "codex" && len(args) > 0 && args[0] == "resume" {
		i = 1
		if i < len(args) && !strings.HasPrefix(args[i], "-") {
			i++
		}
	}
	for i < len(args) {
		if matchExactSequence(args, i, skipWords) {
			i += len(skipWords)
			continue
		}
		if matchExactSequence(args, i, guardedWords) {
			i += len(guardedWords)
			continue
		}
		a := args[i]
		// Identity and previous permission-mode flags are replaced cleanly by permissionPlan.
		switch format {
		case "claude":
			if _, next, ok := matchFlagValue(args, i, "--resume", "-r", "--session-id", "--permission-mode"); ok {
				i = next
				continue
			}
			switch a {
			case "--continue", "-c", "--dangerously-skip-permissions", "--allow-dangerously-skip-permissions":
				i++
				continue
			}
		case "codex":
			if v, next, ok := matchFlagValue(args, i, "-c", "--config"); ok && strings.HasPrefix(v, "tui.status_line=") {
				i = next
				continue
			}
			if _, next, ok := matchFlagValue(args, i, "--sandbox", "-s", "--ask-for-approval", "-a"); ok {
				i = next
				continue
			}
			switch a {
			case "--dangerously-bypass-approvals-and-sandbox", "--approve-for-me", "--last":
				i++
				continue
			}
		case "grok":
			if _, next, ok := matchFlagValue(args, i, "--resume", "-r", "--session-id", "-s", "--permission-mode"); ok {
				i = next
				continue
			}
			switch a {
			case "--continue", "-c", "--always-approve":
				i++
				continue
			}
		case "antigravity":
			if _, next, ok := matchFlagValue(args, i, "--conversation", "--resume", "-r"); ok {
				i = next
				continue
			}
			if v, next, ok := matchFlagValue(args, i, "--mode"); ok && v == "plan" {
				i = next
				continue
			}
			switch a {
			case "--continue", "-c", "--dangerously-skip-permissions", "--dangerously-skip-permissions=true", "--dangerously-skip-permissions=false":
				i++
				continue
			}
		case "opencode":
			if _, next, ok := matchFlagValue(args, i, "--session", "-s"); ok {
				i = next
				continue
			}
			switch a {
			case "--continue", "-c", "--standalone", "--auto", "--auto=true", "--auto=false":
				i++
				continue
			}
		}

		// Preserve known safe interactive flags so options like --model or
		// --reasoning-effort are carried across the permission toggle.
		if _, next, ok := matchFlagValue(args, i,
			"--model", "-m",
			"--effort", "--reasoning-effort",
			"--agent", "--add-dir", "--tools",
			"--allowedTools", "--allowed-tools", "--allow",
			"--project",
		); ok {
			preserved = append(preserved, args[i:next]...)
			i = next
			continue
		}
		if format == "grok" {
			if _, next, ok := matchFlagValue(args, i, "--sandbox"); ok {
				preserved = append(preserved, args[i:next]...)
				i = next
				continue
			}
		}
		switch a {
		case "--no-memory", "--no-subagents", "--disable-web-search", "--no-plan",
			"--search", "--no-alt-screen", "--no-daemon", "--worktree",
			"--debug", "--verbose":
			preserved = append(preserved, a)
			i++
			continue
		case "--sandbox":
			if format == "antigravity" {
				preserved = append(preserved, a)
				i++
				continue
			}
		}
		// Any unrecognized flag (including --deny, --disallowedTools, --profile,
		// custom --config, etc.) or positional argument refuses automatic restart.
		return nil, false
	}
	return preserved, true
}

func (a App) changePermissions(c finder.Choice) error {
	if len(c.Picked) != 1 {
		return errors.New("select exactly one Session")
	}
	s := c.Picked[0]
	cfg := c.Config
	h := harnessByName(cfg.Harnesses)[s.Harness]
	_, flags, err := permissionPlan(h, s, c.Permissions)
	if err != nil {
		return err
	}
	if cfg.Shell != "" {
		return errors.New("permission relaunch with a custom shell is unsupported")
	}
	_, loc, inv, err := adopt.Discover(a.mux, c.Sessions, cfg.HarnessNames())
	if err != nil {
		return err
	}
	dst := c.ResumeLocations[s.ID]
	args := []string{s.ID, h.Name, c.Permissions, flags, strconv.Itoa(c.OwnerPID), c.OwnerStart}
	if c.OwnerPID != 0 {
		e := live.PermissionOwner(h, s.ID, c.OwnerPID)
		if !live.Running(e) || e.PID != c.OwnerPID || e.StartToken != c.OwnerStart || inv == nil {
			return errors.New("Session owner changed; nothing stopped")
		}
		p := inv.LiveSessions[s.ID]
		if !dst.IsTarget() || p.PID != e.PID || p.Location.Key() != dst.Key() || p.Location.Instance != dst.Instance {
			return errors.New("Session Target changed; nothing stopped")
		}
		args = append(args, p.ID, dst.Instance, dst.SessionID, dst.WindowID)
		if !ordinaryModeLaunch(h, s, e) {
			return errors.New("cannot preserve this process's launch options; use the harness's native permissions control")
		}
	} else if loc[s.ID] != "" || live.LaunchPendingOrRunning(s.ID) {
		return errors.New("Session is already live; reopen the permissions menu")
	}
	live.ClearPermissionError(s.ID)
	if !muxHasWindows(a.mux) {
		if c.OwnerPID != 0 {
			return errors.New("no live Target; nothing stopped")
		}
		return a.ResumePermissions(cfg, args)
	}
	cmd, err := nativeWindowCommand(append([]string{self(), "__ax_permissions"}, args...), "")
	if err != nil {
		return err
	}
	// Exec the helper in-place. A shell waiting around the harness would
	// become the mux's apparent owner and break the next Y toggle.
	if c.OwnerPID != 0 {
		detached := shell.InheritEnv([]shell.Op{shell.SetLiteral("AX_PERMISSIONS_DETACHED", "1")}, cmd)
		if w, ok := a.mux.(interface {
			StagePane(mux.Location, string) error
		}); ok {
			return w.StagePane(dst, detached)
		}
		w, ok := a.mux.(mux.WindowActions)
		if !ok {
			return errors.New("this mux cannot stage a relaunch at the existing Target")
		}
		return w.NewPane(dst, detached)
	}
	if dst.IsTarget() {
		r, ok := a.mux.(mux.WindowRestorer)
		if !ok {
			return errors.New("cannot restore the selected Target")
		}
		return r.RestoreWindow(dst, mux.AgentPlacement{Dir: s.Dir, Title: dst.Window, Agent: s.ID, Command: cmd}, true)
	}
	return a.mux.Open(s.Dir, view.WindowTitle(s, mux.EffectiveName(cfg.Mux)), cmd, s.ID, muxTargetFor(s.Labels, cfg.MuxGroup), true)
}

// Do not interrupt a turn that the harness still reports as running or
// waiting for input. An earlier process's last turn does not belong to the
// current owner. This is intentionally not inferred from transcript mtime.
func permissionTurnBusy(s session.Session, birth time.Time) bool {
	status, at := s.TurnState, s.TurnAt
	if cmp.Or(s.Format, s.Harness) == "grok" {
		v, t, _ := session.GrokTurnSignal(s)
		if v != "" && !t.Before(at) {
			status, at = v, t
		}
	}
	return !birth.IsZero() && !at.Before(birth) && (status == "working" || status == "blocked")
}

// The replacement terminal exists before anything is stopped. Recheck the
// exact conversation, effective arguments and original owner in that terminal.
func (a App) ResumePermissions(cfg config.Config, args []string) (retErr error) {
	if (len(args) != 6 && len(args) != 10) || cfg.Shell != "" {
		return permissionPreStopError{errors.New("invalid permission relaunch")}
	}
	id, name, mode := args[0], args[1], args[2]
	live.ClearPermissionError(id)
	stoppedOld := false
	defer func() {
		if retErr != nil {
			live.WritePermissionError(id, retErr)
			if !stoppedOld {
				retErr = permissionPreStopError{retErr}
			}
		}
	}()
	pid, err := strconv.Atoi(args[4])
	if err != nil || pid < 0 || (pid == 0) != (args[5] == "") || (pid != 0) != (len(args) == 10) {
		return errors.New("invalid expected owner")
	}
	var s session.Session
	for _, row := range session.Index(cfg) {
		if row.ID == id && row.Host == "" {
			if s.ID != "" {
				return errors.New("ambiguous local Session")
			}
			s = row
		}
	}
	h := harnessByName(cfg.Harnesses)[name]
	plan, flags, err := permissionPlan(h, s, mode)
	if err != nil {
		return err
	}
	if h.Format == "codex" {
		loaded, err := codexPermissions(h, s, "")
		if err != nil {
			return err
		}
		if loaded {
			return errors.New("Codex already has this thread loaded; reopen Y to change its native settings without restarting")
		}
	}
	if flags != args[3] {
		return errors.New("permission configuration changed; select the mode again")
	}
	if !config.DirExists(s.Dir) {
		return errors.New("Session directory unavailable")
	}
	if _, err := exec.LookPath(plan.Argv[0]); err != nil {
		return err
	}
	release, err := live.ClaimPermissionRestart(id)
	if err != nil {
		return err
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	if pid != 0 {
		birth := live.ProcessStartedAt(pid)
		if permissionTurnBusy(s, birth) {
			fmt.Fprintln(os.Stderr, "AX: permission change queued until the active turn finishes; no approval will be answered.")
		}
		for permissionTurnBusy(s, birth) {
			if !live.Running(live.Entry{PID: pid, StartToken: args[5]}) {
				return errors.New("original process exited while waiting; nothing restarted")
			}
			time.Sleep(time.Second)
			rows := session.Index(cfg)
			i := slices.IndexFunc(rows, func(r session.Session) bool {
				return r.ID == id && r.Host == "" && r.Harness == s.Harness && r.File == s.File && r.Database == s.Database
			})
			if i < 0 {
				return errors.New("original Session disappeared while waiting")
			}
			s = rows[i]
		}
		mx := a.mux
		if mx == nil {
			mx = mux.New(cfg.Mux)
		}
		_, _, inv, err := adopt.Discover(mx, []session.Session{s}, cfg.HarnessNames())
		if err != nil {
			return err
		}
		if inv == nil {
			return errors.New("cannot recheck the original Target; nothing stopped")
		}
		p := inv.LiveSessions[id]
		if p.ID != args[6] || p.PID != pid || p.Location.Instance != args[7] || p.Location.SessionID != args[8] || p.Location.WindowID != args[9] {
			return errors.New("original pane or Target changed; nothing stopped")
		}
		e := live.PermissionOwner(h, id, pid)
		extra, ok := preservedPermissionArgs(h, s, e)
		if e.PID != pid || e.StartToken != args[5] || !ok {
			return errors.New("Session owner or launch arguments changed; nothing stopped")
		}
		if len(extra) > 0 {
			plan, _, err = permissionPlanWithExtra(h, s, mode, extra)
			if err != nil {
				return err
			}
		}
		restoreOldPane := mux.DisarmTmuxPaneExit(p.ID, pid)
		if err := live.StopPermissionOwner(h, id, e); err != nil {
			if restoreOldPane != nil {
				restoreOldPane()
			}
			return err
		}
		stoppedOld = true
		grace := time.Now().Add(2500 * time.Millisecond)
		for live.Running(e) && time.Now().Before(grace) {
			time.Sleep(50 * time.Millisecond)
		}
		// Some interactive TUIs (e.g. Claude Code, OpenCode) trap or ignore
		// SIGTERM while idle at the prompt. Re-verify exact PID + birth token
		// before escalating to SIGKILL so the replacement can proceed cleanly.
		if live.Running(e) {
			_ = live.ForceStopPermissionOwner(h, id, e)
			deadline := time.Now().Add(2500 * time.Millisecond)
			for live.Running(e) {
				if time.Now().After(deadline) {
					return errors.New("previous process did not exit; no replacement launched")
				}
				time.Sleep(50 * time.Millisecond)
			}
		}
	}
	if live.LaunchPendingOrRunning(id) {
		return errors.New("previous launch is still running or in onboarding; no replacement launched")
	}
	if live.CodexWriterBusy(h, s.File, s.ID) {
		return errors.New("Codex still has this thread open; no duplicate launched")
	}
	if err := localAttachPreflight(h, s, strings.Join(plan.Argv, " ")); err != nil {
		return err
	}
	if os.Getenv("TMUX_PANE") != "" && os.Getenv("AX_PERMISSIONS_DETACHED") == "1" {
		mux.ArmTmuxPaneExit(os.Getenv("TMUX_PANE"), id, cfg)
	}
	// The normal launch claim covers exec. A Windows helper waits for its
	// child, so it must not hold the staging lock for that child's lifetime.
	release()
	release = nil
	live.ClearPermissionError(id)
	return execNativeFn(id, plan)
}
