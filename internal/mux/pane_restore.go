package mux

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
)

// PaneRestorer replaces an idle shell pane in place inside an existing live
// Target with a resumed Session, preserving the Target's split geometry.
type PaneRestorer interface {
	RestorePane(dst Location, paneID string, expectedPID int, a AgentPlacement) error
}

// ScrollbackReader captures recent terminal scrollback lines from a live pane
// (beyond just the visible viewport) for best-effort recovery inspection.
type ScrollbackReader interface {
	ReadScrollback(target string, lines int) (string, error)
}

var (
	_ PaneRestorer     = tmux{}
	_ ScrollbackReader = tmux{}
)

// ParseTmuxInstanceTime extracts the Unix start_time from a tmux Instance ID
// ("pid:start_time" or composite "tmux::pid:start_time"). Returns 0 if absent.
func ParseTmuxInstanceTime(instance string) int64 {
	if _, raw, ok := unwrapComposite(instance); ok {
		instance = raw
	}
	_, startStr, ok := strings.Cut(instance, ":")
	if !ok {
		return 0
	}
	ts, err := strconv.ParseInt(strings.TrimSpace(startStr), 10, 64)
	if err != nil || ts <= 0 {
		return 0
	}
	return ts
}

// ReadScrollback captures the last `lines` lines of scrollback + visible screen
// from a live tmux pane target.
func (tmux) ReadScrollback(target string, lines int) (string, error) {
	if _, raw, ok := unwrapComposite(target); ok {
		target = raw
	}
	if strings.TrimSpace(target) == "" {
		return "", errors.New("missing tmux pane target")
	}
	if lines <= 0 {
		lines = 250
	}
	out, err := tmuxStdout("capture-pane", "-p", "-t", target, "-S", "-"+strconv.Itoa(lines))
	return string(out), err
}

// TmuxIdleShellPanes returns a set of pane targets (keyed by p.Target()) that
// are verified idle interactive shells with no active foreground or child
// processes on their TTY. Uses a single batched `ps` invocation on Unix.
func TmuxIdleShellPanes(panes []Pane) map[string]bool {
	out := make(map[string]bool, len(panes))
	if len(panes) == 0 {
		return out
	}
	type ttyCheck struct {
		key  string
		pid  int
		norm string
	}
	var checks []ttyCheck
	seenTTY := map[string]bool{}
	var ttyArgs []string
	for _, p := range panes {
		key := p.Target()
		if key == "" || !p.Shell() || p.SessionID != "" || p.Agent != "" {
			continue
		}
		if runtime.GOOS == "windows" || p.PID <= 0 || !strings.HasPrefix(p.TTY, "/dev/") {
			out[key] = true
			continue
		}
		short := strings.TrimPrefix(p.TTY, "/dev/")
		norm := normalizeTTYName(short)
		checks = append(checks, ttyCheck{key: key, pid: p.PID, norm: norm})
		if !seenTTY[short] {
			seenTTY[short] = true
			ttyArgs = append(ttyArgs, short)
		}
	}
	if len(checks) == 0 {
		return out
	}
	procsByTTY, err := psShellTTYBatch(ttyArgs)
	if err != nil {
		// Fallback individually if a single tty vanished mid-batch.
		for _, c := range checks {
			single, sErr := psShellTTYBatch([]string{c.norm})
			if sErr != nil {
				continue
			}
			if ttyShellIdle(single[c.norm], c.pid) {
				out[c.key] = true
			}
		}
		return out
	}
	for _, c := range checks {
		if ttyShellIdle(procsByTTY[c.norm], c.pid) {
			out[c.key] = true
		}
	}
	return out
}

type ttyProc struct {
	pid   int
	ppid  int
	pgid  int
	tpgid int
}

func psShellTTYBatch(ttys []string) (map[string][]ttyProc, error) {
	if len(ttys) == 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), psForegroundTimeout)
	defer cancel()
	args := []string{"-ww", "-t", strings.Join(ttys, ","), "-o", "tty=,pid=,ppid=,pgid=,tpgid="}
	raw, err := exec.CommandContext(ctx, "ps", args...).Output()
	if err != nil {
		return nil, err
	}
	grouped := map[string][]ttyProc{}
	for line := range strings.SplitSeq(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		pid, err1 := strconv.Atoi(fields[1])
		ppid, err2 := strconv.Atoi(fields[2])
		pgid, err3 := strconv.Atoi(fields[3])
		tpgid, err4 := strconv.Atoi(fields[4])
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
			continue
		}
		norm := normalizeTTYName(fields[0])
		grouped[norm] = append(grouped[norm], ttyProc{pid: pid, ppid: ppid, pgid: pgid, tpgid: tpgid})
	}
	return grouped, nil
}

func ttyShellIdle(procs []ttyProc, shellPID int) bool {
	if shellPID <= 0 {
		return false
	}
	if len(procs) == 0 {
		return false
	}
	sawShell := false
	for _, pr := range procs {
		if pr.pid == shellPID {
			sawShell = true
			continue
		}
		// Any direct child of the shell or any non-shell process in the active
		// foreground process group indicates the pane is busy (e.g. vim, ssh,
		// build, or another agent).
		if pr.ppid == shellPID {
			return false
		}
		if pr.tpgid > 0 && pr.pgid == pr.tpgid {
			return false
		}
	}
	return sawShell
}

// RestorePane atomically replaces a verified idle shell pane inside dst with
// the resumed Session command, applying AX's standard @ax_session tag and
// remain-on-exit / pane-died shell fallback hook.
func paneRestoreLockPath(sock, rawPane string) string {
	sum := sha256.Sum256([]byte(sock + "\x00" + rawPane))
	return filepath.Join(axdir.State("restore-locks"), hex.EncodeToString(sum[:12])+".lock")
}

func (t tmux) RestorePane(dst Location, paneID string, expectedPID int, a AgentPlacement) error {
	rawPane, ok := RawTmuxPaneID(paneID)
	if !ok || strings.TrimSpace(a.Command) == "" {
		return errors.New("invalid tmux pane restore request")
	}
	if dst.SessionID == "" || dst.WindowID == "" {
		return errors.New("missing tmux Target for in-place pane restore")
	}
	sock := a.Socket
	lockPath := paneRestoreLockPath(sock, rawPane)
	if err := axdir.WithLock(lockPath, func() error {
		out, err := tmuxOutput(tmuxWithSocket(sock, "display-message", "-p", "-t", rawPane,
			"#{session_id}\t#{window_id}\t#{pane_pid}\t#{pane_current_command}\t#{pane_dead}\t#{pane_tty}")...)
		if err != nil {
			return err
		}
		parts := strings.SplitN(out, "\t", 6)
		if len(parts) < 5 {
			return errors.New("unexpected tmux pane state before restore")
		}
		if parts[0] != dst.SessionID || parts[1] != dst.WindowID {
			return errors.New("target pane moved before restore; refusing to overwrite")
		}
		if parts[4] != "0" {
			return errors.New("pane is dead; cannot verify idle shell")
		}
		gotPID, _ := strconv.Atoi(parts[2])
		if expectedPID > 0 && gotPID != expectedPID {
			return errors.New("pane process changed before restore; refusing to overwrite")
		}
		if !isInteractiveShell(parts[3]) {
			return fmt.Errorf("pane foreground is %q, not an idle shell; refusing to overwrite", parts[3])
		}
		if runtime.GOOS != "windows" {
			if len(parts) < 6 || !strings.HasPrefix(parts[5], "/dev/") || gotPID <= 0 {
				return errors.New("cannot verify pane shell tty; refusing to overwrite")
			}
			short := strings.TrimPrefix(parts[5], "/dev/")
			norm := normalizeTTYName(short)
			procs, pErr := psShellTTYBatch([]string{short})
			if pErr != nil {
				return fmt.Errorf("cannot verify pane shell idle state: %w; refusing to overwrite", pErr)
			}
			if !ttyShellIdle(procs[norm], gotPID) {
				return errors.New("pane shell has an active foreground or child process; refusing to overwrite")
			}
		}

		cfg, err := config.Load()
		if err != nil {
			return err
		}
		command, err := tmuxWindowCommand(a.Command, a.Agent, cfg)
		if err != nil {
			return err
		}
		command, cleanup, err := spillLongCmd(command)
		if err != nil {
			return err
		}
		args := []string{"respawn-pane", "-k", "-t", rawPane}
		if a.Dir != "" {
			args = append(args, "-c", tmuxLiteralName(a.Dir))
		}
		args = append(args, "/bin/sh", "-c", command)
		if err := runTmux(tmuxWithSocket(sock, args...)...); err != nil {
			cleanup()
			return err
		}
		if a.Agent != "" {
			_ = runTmux(tmuxWithSocket(sock, "set-option", "-p", "-t", rawPane, "@ax_session", a.Agent)...)
		}
		if a.Title != "" {
			_ = runTmux(tmuxWithSocket(sock, "select-pane", "-t", rawPane, "-T", tmuxLiteralName(a.Title))...)
		}
		return nil
	}); err != nil {
		return err
	}
	if _, err := rememberPlacedPaneWithPlacement(dst, rawPane, a); err != nil {
		return err
	}
	return nil
}
