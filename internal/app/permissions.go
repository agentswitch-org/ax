package app

import (
	"cmp"
	"context"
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
	"github.com/agentswitch-org/ax/internal/caller"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/agentswitch-org/ax/internal/state"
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
	if h.Format == "omp" {
		plan, err := ompPermissionPlan(h, s, mode, extra)
		return plan, flags, err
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
		if s.Managed {
			prepareManagedCodexIdentity(h, &plan)
		} else {
			prepareCodexIdentity(h, &plan)
		}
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
	return harness.MatchBinary(argv0, h)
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
		prepare := prepareCodexIdentity
		if s.Managed {
			prepare = prepareManagedCodexIdentity
		}
		if p, err := resumePlan(h, s, &empty); err == nil {
			prepare(h, &p)
			bases = append(bases, p.Argv)
		}
		prepare(h, &launch)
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

func filterPermissionLaunchArgs(format string, args, skipWords, guardedWords []string) ([]string, bool) {
	return harness.FilterPermissionArgs(format, args, skipWords, guardedWords)
}

// SetSessionPermissions applies a YOLO permission mode change ("on" or "off")
// for a single local Session, trying native harness controls (external adapter
// RPC or Codex control socket) before staging a safe multiplexer relaunch.
func SetSessionPermissions(ctx context.Context, cfg config.Config, m mux.Multiplexer, s session.Session, mode string) error {
	return (App{mux: m}).applyPermissions(ctx, cfg, nil, s, mode, nil)
}

func (a App) changePermissions(c finder.Choice) error {
	if len(c.Picked) != 1 {
		return errors.New("select exactly one Session")
	}
	s := c.Picked[0]
	expected := service.PermissionTarget{PID: c.OwnerPID, Start: c.OwnerStart, Location: c.ResumeLocations[session.Key(s)]}
	return a.applyPermissions(caller.CLI(context.Background()), c.Config, c.Sessions, s, c.Permissions, &expected)
}

func (a App) applyPermissions(ctx context.Context, cfg config.Config, rows []session.Session, s session.Session, mode string, expected *service.PermissionTarget) error {
	change, err := service.ChangePermissions(cfg, a.mux, rows, s, mode, expected, codexPermissions)
	if err != nil || change.Applied {
		return err
	}
	h := change.Harness
	if change.Managed != nil {
		return restartManagedPermissions(ctx, cfg, h, s, *change.Managed, mode)
	}
	plan, flags, err := permissionPlan(h, s, mode)
	if err != nil {
		return err
	}
	if h.Format == "omp" {
		if err := service.CheckResume(h, s); err != nil {
			return err
		}
	}
	args := []string{s.ID, h.Name, mode, flags, strconv.Itoa(change.PID), change.Start}
	if change.PID != 0 {
		dst := change.Location
		args = append(args, change.Pane.ID, dst.Instance, dst.SessionID, dst.WindowID)
		if !ordinaryModeLaunch(h, s, change.Owner) {
			return errors.New("cannot preserve this process's launch options; use the harness's native permissions control")
		}
		if !config.DirExists(s.Dir) {
			return errors.New("Session directory unavailable")
		}
		if _, err := exec.LookPath(plan.Argv[0]); err != nil {
			return err
		}
	}
	live.ClearPermissionError(s.ID)
	if !muxHasWindows(a.mux) {
		if change.PID != 0 {
			return errors.New("no live Location; nothing stopped")
		}
		if expected == nil {
			return errors.New("permission relaunch without an active window-capable Client is unsupported in server mode")
		}
		return a.ResumePermissions(cfg, args)
	}
	if change.InPlace {
		return startDetachedPermissionHelper(append([]string{"__ax_permissions", "--inplace"}, args...))
	}
	cmd, err := nativeWindowCommand(append([]string{self(), "__ax_permissions"}, args...), "")
	if err != nil {
		return err
	}
	return change.Stage(cfg, a.mux, s, cmd)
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

func startDetachedPermissionHelper(args []string) error {
	cmd := exec.Command(self(), args...)
	env := os.Environ()
	var overrides []string
	if path, err := filepath.Abs(config.Path()); err == nil && path != "" {
		overrides = append(overrides, "AX_CONFIG="+path)
	}
	if pathVal, ok := os.LookupEnv("PATH"); ok {
		overrides = append(overrides, "PATH="+harness.MuxLaunchPath(pathVal))
	}
	cmd.Env = shell.MergeEnv(env, overrides)
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	detachBackgroundCmd(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

func lookupUniqueLocalSession(cfg config.Config, id string) (session.Session, error) {
	var s session.Session
	for _, row := range session.Index(cfg) {
		if row.ID == id && row.Host == "" {
			if s.ID != "" {
				return session.Session{}, errors.New("ambiguous local Session")
			}
			s = row
		}
	}
	return s, nil
}

func preparePermissionExecPlan(h config.Harness, s session.Session, mode, expectedFlags string, extra []string) (nativeCommand, string, error) {
	plan, flags, err := permissionPlanWithExtra(h, s, mode, extra)
	if err != nil {
		return nativeCommand{}, "", err
	}
	if flags != expectedFlags {
		return nativeCommand{}, "", errors.New("permission configuration changed; select the mode again")
	}
	if !config.DirExists(s.Dir) {
		return nativeCommand{}, "", errors.New("Session directory unavailable")
	}
	if _, err := exec.LookPath(plan.Argv[0]); err != nil {
		return nativeCommand{}, "", err
	}
	return plan, flags, nil
}

func checkPermissionPreLaunch(h config.Harness, s session.Session, plan nativeCommand) error {
	if live.LaunchPendingOrRunning(s.ID) {
		return errors.New("previous launch is still running or in onboarding; no replacement launched")
	}
	if live.CodexWriterBusy(h, s.File, s.ID) {
		return errors.New("Codex still has this thread open; no duplicate launched")
	}
	return localAttachPreflight(h, s, strings.Join(plan.Argv, " "))
}

// The replacement terminal exists before anything is stopped. Recheck the
// exact conversation, effective arguments and original owner in that terminal.
func (a App) ResumePermissions(cfg config.Config, args []string) (retErr error) {
	inplace := false
	if len(args) > 0 && args[0] == "--inplace" {
		inplace = true
		args = args[1:]
	}
	if (len(args) != 6 && len(args) != 10) || cfg.Shell != "" || (inplace && len(args) != 10) {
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
	if err != nil || pid < 0 || (pid == 0) != (args[5] == "") || (pid != 0) != (len(args) == 10) || (inplace && pid == 0) {
		return errors.New("invalid expected owner")
	}
	s, err := lookupUniqueLocalSession(cfg, id)
	if err != nil {
		return err
	}
	if s.Managed {
		return errManagedChanged
	}
	h := harnessByName(cfg.Harnesses)[name]
	if h.Format == "omp" && pid != 0 {
		return errors.New("cannot safely restart unmanaged OMP; nothing stopped")
	}
	if h.Format == "codex" {
		if _, _, err := permissionPlan(h, s, mode); err != nil {
			return err
		}
		loaded, err := codexPermissions(h, s, "")
		if err != nil {
			return err
		}
		if loaded {
			return errors.New("Codex already has this thread loaded; reopen Y to change its native settings without restarting")
		}
	}
	plan, flags, err := preparePermissionExecPlan(h, s, mode, args[3], nil)
	if err != nil {
		return err
	}
	release, err := live.ClaimPermissionRestartMode(id, mode)
	if err != nil {
		return err
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	var (
		inplaceSock    string
		inplacePane    mux.Pane
		inplacePanePID int
		inplaceRestore func()
		extra          []string
	)
	if pid != 0 {
		birth := live.ProcessStartedAt(pid)
		if !inplace && permissionTurnBusy(s, birth) {
			fmt.Fprintln(os.Stderr, "ax: permission change queued until the active turn finishes; no approval will be answered.")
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
			mx = mux.ProbeForInventory(mux.NewForConfig(cfg), cfg)
		}
		_, _, inv, err := adopt.Discover(mx, []session.Session{s}, cfg.HarnessNames())
		if err != nil {
			return err
		}
		if inv == nil {
			return errors.New("cannot recheck the original Location; nothing stopped")
		}
		p := inv.LiveSessions[id]
		if p.ID != args[6] || p.PID != pid || p.Location.Instance != args[7] || p.Location.SessionID != args[8] || p.Location.WindowID != args[9] {
			return errors.New("original pane or Location changed; nothing stopped")
		}
		e := live.PermissionOwner(h, id, pid)
		var ok bool
		extra, ok = preservedPermissionArgs(h, s, e)
		if e.PID != pid || e.StartToken != args[5] || !ok {
			return errors.New("Session owner or launch arguments changed; nothing stopped")
		}
		if len(extra) > 0 {
			plan, _, err = permissionPlanWithExtra(h, s, mode, extra)
			if err != nil {
				return err
			}
		}
		s, err = permissionRestartRow(cfg, h, s, "")
		if err != nil {
			return err
		}
		if _, err := exec.LookPath(plan.Argv[0]); err != nil {
			return err
		}
		var restoreOldPane func()
		if inplace {
			sock, ok := inv.TmuxSocket(p.Location)
			if !ok {
				return errors.New("tmux socket unavailable; nothing stopped")
			}
			panePID, restore, err := mux.PrepareTmuxPaneReplace(sock, p.Location.SessionID, p.Location.WindowID, p.ID, pid)
			if err != nil {
				return err
			}
			inplaceSock = sock
			inplacePane = p
			inplacePanePID = panePID
			inplaceRestore = restore
			restoreOldPane = restore
		} else {
			restoreOldPane = mux.DisarmTmuxPaneExit(p.ID, pid)
		}
		if err := live.StopPermissionOwner(h, id, e); err != nil {
			if restoreOldPane != nil {
				restoreOldPane()
			}
			return err
		}
		stoppedOld = true
		waitExit := func(d time.Duration) bool {
			deadline := time.Now().Add(d)
			for live.Running(e) && time.Now().Before(deadline) {
				time.Sleep(50 * time.Millisecond)
			}
			return !live.Running(e)
		}
		// Some interactive TUIs (e.g. Claude Code, OpenCode) trap or ignore
		// SIGTERM while idle at the prompt. Re-verify exact PID + birth token
		// before escalating to SIGKILL so the replacement can proceed cleanly.
		if !waitExit(2500 * time.Millisecond) {
			_ = live.ForceStopPermissionOwner(h, id, e)
			if !waitExit(2500 * time.Millisecond) {
				if inplace && inplaceRestore != nil {
					inplaceRestore()
				}
				return errors.New("previous process did not exit; no replacement launched")
			}
		}
	}
	recoverInplace := func() {
		if !inplace {
			return
		}
		if respawned, _ := mux.RespawnTmuxShell(inplaceSock, inplacePane.ID, s.Dir); !respawned && inplaceRestore != nil {
			inplaceRestore()
		}
	}
	if stoppedOld {
		current, err := permissionRestartRow(cfg, h, s, "")
		if err != nil {
			recoverInplace()
			return err
		}
		s = current
	}
	if err := checkPermissionPreLaunch(h, s, plan); err != nil {
		recoverInplace()
		return err
	}
	if inplace {
		execArgs := append([]string{self(), "__ax_permissions_exec", id, name, mode, flags}, extra...)
		cmdStr, err := nativeWindowCommand(execArgs, "")
		if err != nil {
			recoverInplace()
			return err
		}
		live.ClearPermissionError(id)
		startedAt := time.Now()
		if err := mux.RespawnTmuxPane(inplaceSock, inplacePane.Location.SessionID, inplacePane.Location.WindowID, inplacePane.ID, inplacePanePID, s.Dir, cmdStr); err != nil {
			recoverInplace()
			return err
		}
		wantYolo := mode == "on" && state.IsYolo(flags)
		deadline := startedAt.Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if live.ReadPermissionError(id, startedAt) != "" {
				return nil
			}
			e := live.Snapshot()[id]
			if live.Running(e) && e.PID != pid && state.IsYolo(e.Cmd) == wantYolo {
				time.Sleep(150 * time.Millisecond)
				if live.ReadPermissionError(id, startedAt) != "" {
					return nil
				}
				if cur := live.Snapshot()[id]; live.Running(cur) && cur.PID == e.PID {
					return nil
				}
			}
			time.Sleep(80 * time.Millisecond)
		}
		return nil
	}
	if os.Getenv("TMUX_PANE") != "" && os.Getenv("AX_PERMISSIONS_DETACHED") == "1" {
		mux.ArmTmuxPaneExit(os.Getenv("TMUX_PANE"), id, cfg)
	}
	// The normal launch claim covers exec. A Windows helper waits for its
	// child, so it must not hold the staging lock for that child's lifetime.
	release()
	release = nil
	live.ClearPermissionError(id)
	return execInteractive(h, id, plan)
}

func (a App) ExecPermissions(cfg config.Config, args []string) (retErr error) {
	if len(args) < 4 || cfg.Shell != "" {
		return errors.New("invalid permission relaunch")
	}
	id, name, mode, expectedFlags, extra := args[0], args[1], args[2], args[3], args[4:]
	defer func() {
		if retErr != nil {
			live.WritePermissionError(id, retErr)
			if pane := os.Getenv("TMUX_PANE"); pane != "" {
				mux.ArmTmuxPaneExit(pane, "", cfg)
			}
		}
	}()
	s, err := lookupUniqueLocalSession(cfg, id)
	if err != nil {
		return err
	}
	h := harnessByName(cfg.Harnesses)[name]
	plan, _, err := preparePermissionExecPlan(h, s, mode, expectedFlags, extra)
	if err != nil {
		return err
	}
	if err := checkPermissionPreLaunch(h, s, plan); err != nil {
		return err
	}
	if pane := os.Getenv("TMUX_PANE"); pane != "" {
		mux.ArmTmuxPaneExit(pane, id, cfg)
	}
	live.ClearPermissionError(id)
	return execInteractive(h, id, plan)
}
