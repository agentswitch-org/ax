package app

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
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

// Always use a native argv resume, not shell text pasted into the Session.
func permissionPlan(h config.Harness, s session.Session, mode string) (nativeCommand, string, error) {
	if s.Host != "" || s.Subagent || s.LivePane != "" || s.ID == "" || s.Harness != h.Name || len(h.ResumeArgv) == 0 || h.SkipPermissions == "" || h.GuardedPermissions == "" {
		return nativeCommand{}, "", errors.New("permission changes require a supported, saved local Session")
	}
	flags := h.GuardedPermissions
	if mode == "on" {
		flags = h.SkipPermissions
	} else if mode != "off" {
		return nativeCommand{}, "", errors.New("expected YOLO on or off")
	}
	words, err := shell.Split(flags)
	if err != nil || len(words) == 0 {
		return nativeCommand{}, "", fmt.Errorf("invalid permission flags for %s", h.Name)
	}
	empty := ""
	plan, err := resumePlan(h, s, &empty)
	if err == nil {
		prepareCodexIdentity(h, &plan)
		plan.Argv = append(plan.Argv, words...)
	}
	return plan, flags, err
}

// Refuse to silently discard non-mode launch options (e.g. a deny rule or
// custom sandbox) when interrupting a live owner. Stopped Sessions resume
// like Enter, with just the explicitly chosen permission arguments.
func ordinaryModeLaunch(h config.Harness, s session.Session, e live.Entry) bool {
	empty := ""
	resume := resumeArgv(h, s, &empty)
	launch, err := launchPlan(h, s.Dir, s.ID, "")
	if err != nil {
		return false
	}
	bases := [][]string{resume, launch.Argv}
	if h.Format == "codex" {
		p, err := resumePlan(h, s, &empty)
		if err == nil {
			prepareCodexIdentity(h, &p)
			bases = append(bases, p.Argv)
		}
		prepareCodexIdentity(h, &launch)
		bases = append(bases, launch.Argv)
	}
	if len(resume) > 0 && (h.Format == "grok" || h.Format == "antigravity" || h.Format == "claude") {
		bases = append(bases, resume[:1])
		if h.Format == "claude" {
			bases = append(bases, []string{resume[0], "--resume", s.ID})
		}
	}
	for _, base := range bases {
		for _, flags := range []string{"", h.SkipPermissions, h.GuardedPermissions} {
			words, err := shell.Split(flags)
			if err == nil && nativeShellCommand(append(slices.Clone(base), words...)) == e.Cmd {
				return true
			}
		}
	}
	return false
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
		if w, ok := a.mux.(interface {
			StagePane(mux.Location, string) error
		}); ok {
			return w.StagePane(dst, cmd)
		}
		w, ok := a.mux.(mux.WindowActions)
		if !ok {
			return errors.New("this mux cannot stage a relaunch at the existing Target")
		}
		return w.NewPane(dst, cmd)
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
	if s.Harness == "grok" {
		v, t, _ := session.GrokTurnSignal(s)
		if v != "" && !t.Before(at) {
			status, at = v, t
		}
	}
	return !birth.IsZero() && !at.Before(birth) && (status == "working" || status == "blocked")
}

// The replacement terminal exists before anything is stopped. Recheck the
// exact conversation, effective arguments and original owner in that terminal.
func (a App) ResumePermissions(cfg config.Config, args []string) error {
	if (len(args) != 6 && len(args) != 10) || cfg.Shell != "" {
		return errors.New("invalid permission relaunch")
	}
	id, name, mode := args[0], args[1], args[2]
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
		if e.PID != pid || e.StartToken != args[5] || !ordinaryModeLaunch(h, s, e) {
			return errors.New("Session owner or launch arguments changed; nothing stopped")
		}
		if err := live.StopPermissionOwner(h, id, e); err != nil {
			return err
		}
		deadline := time.Now().Add(5 * time.Second)
		for live.Running(e) {
			if time.Now().After(deadline) {
				return errors.New("previous process did not exit; no replacement launched")
			}
			time.Sleep(50 * time.Millisecond)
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
	// The normal launch claim covers exec. A Windows helper waits for its
	// child, so it must not hold the staging lock for that child's lifetime.
	release()
	release = nil
	return execNativeFn(id, plan)
}
