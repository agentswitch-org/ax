package mux

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/shell"
)

type PaneRestorer interface {
	RestorePane(dst Location, paneID string, expectedPID int, a AgentPlacement) error
	RestoreSplit(dst Location, a AgentPlacement) error
}

type ScrollbackReader interface {
	ReadScrollback(target string, lines int) (string, error)
}

var (
	_ PaneRestorer     = tmux{}
	_ ScrollbackReader = tmux{}
)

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

func resolvedTmuxRestoreLockPath(sock string) string {
	sock = strings.TrimSpace(sock)
	if sock == "" {
		if envSock, _, ok := strings.Cut(os.Getenv("TMUX"), ","); ok && strings.TrimSpace(envSock) != "" {
			sock = strings.TrimSpace(envSock)
		} else if out, err := tmuxOutput("display-message", "-p", "#{socket_path}"); err == nil && strings.TrimSpace(out) != "" {
			sock = strings.TrimSpace(out)
		}
	}
	scope := locationScope("tmux")
	if sock != "" {
		scope = "tmux:" + sock
	}
	return locationHistoryPath(scope) + ".restore.lock"
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isValidTmuxID(s string, prefix byte) bool {
	return len(s) >= 2 && s[0] == prefix && isDigits(s[1:])
}

func isValidTmuxInstance(s string) bool {
	pid, start, ok := strings.Cut(s, ":")
	return ok && isDigits(pid) && isDigits(start)
}

func tmuxQuoteArg(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\', '"', '$':
			b.WriteByte('\\')
		}
		b.WriteByte(s[i])
	}
	b.WriteByte('"')
	return b.String()
}

func appendPaneTagCommands(b *strings.Builder, rawPane string, a AgentPlacement) {
	if a.Agent != "" && !strings.ContainsAny(a.Agent, "\x00\r\n") {
		b.WriteString(" ; set-option -p -t ")
		b.WriteString(rawPane)
		b.WriteString(" @ax_session ")
		b.WriteString(tmuxQuoteArg(a.Agent))
	}
	if a.Title != "" && !strings.ContainsAny(a.Title, "\x00\r\n") {
		b.WriteString(" ; select-pane -t ")
		b.WriteString(rawPane)
		b.WriteString(" -T ")
		b.WriteString(tmuxQuoteArg(tmuxLiteralName(a.Title)))
	}
}

func spillRestoreScript(dir, cmd string) (string, func(), error) {
	f, err := os.CreateTemp("", "ax-restore-*.sh")
	if err != nil {
		return "", func() {}, fmt.Errorf("tmux restore pane: create script: %w", err)
	}
	if err := f.Chmod(0o700); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", func() {}, fmt.Errorf("tmux restore pane: chmod script: %w", err)
	}
	var body strings.Builder
	body.WriteString("rm -f \"$0\"\n")
	if dir != "" {
		body.WriteString("cd ")
		body.WriteString(shell.QuotePosix(dir))
		body.WriteString(" || exit 1\n")
	}
	body.WriteString(cmd)
	body.WriteByte('\n')
	if _, err := f.WriteString(body.String()); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", func() {}, fmt.Errorf("tmux restore pane: write script: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return "", func() {}, fmt.Errorf("tmux restore pane: close script: %w", err)
	}
	name := f.Name()
	return name, func() { _ = os.Remove(name) }, nil
}

func buildAtomicRestoreCond(dst Location, expectedPID int) (string, error) {
	if !isValidTmuxID(dst.SessionID, '$') || !isValidTmuxID(dst.WindowID, '@') {
		return "", errors.New("invalid tmux Target IDs for in-place pane restore")
	}
	cond := fmt.Sprintf("#{&&:#{==:#{session_id},%s},#{&&:#{==:#{window_id},%s},#{==:#{pane_dead},1}}}", dst.SessionID, dst.WindowID)
	rawInst := dst.Instance
	if _, raw, ok := unwrapComposite(rawInst); ok {
		rawInst = raw
	}
	if rawInst != "" {
		if !isValidTmuxInstance(rawInst) {
			return "", errors.New("invalid tmux Instance ID for in-place pane restore")
		}
		cond = fmt.Sprintf("#{&&:#{==:#{pid}:#{start_time},%s},%s}", rawInst, cond)
	}
	if expectedPID > 0 {
		cond = fmt.Sprintf("#{&&:#{==:#{pane_pid},%d},%s}", expectedPID, cond)
	}
	return cond, nil
}

func buildAtomicSplitCond(dst Location) (string, error) {
	if !isValidTmuxID(dst.SessionID, '$') || !isValidTmuxID(dst.WindowID, '@') {
		return "", errors.New("invalid tmux Target IDs for live Target split")
	}
	rawInst := dst.Instance
	if _, raw, ok := unwrapComposite(rawInst); ok {
		rawInst = raw
	}
	if !isValidTmuxInstance(rawInst) {
		return "", errors.New("missing or invalid tmux Instance ID for live Target split")
	}
	return fmt.Sprintf("#{&&:#{==:#{pid}:#{start_time},%s},#{&&:#{==:#{session_id},%s},#{==:#{window_id},%s}}}", rawInst, dst.SessionID, dst.WindowID), nil
}

func (t tmux) sessionAlreadyLive(sock, agent string) (bool, error) {
	if agent == "" {
		return false, nil
	}
	inv, err := t.inventory(sock)
	if err != nil {
		return false, err
	}
	_, ok := SessionPane(inv.Panes, agent)
	return ok, nil
}

func (t tmux) RestorePane(dst Location, paneID string, expectedPID int, a AgentPlacement) error {
	rawPane, ok := RawTmuxPaneID(paneID)
	if !ok || !isValidTmuxID(rawPane, '%') || strings.TrimSpace(a.Command) == "" {
		return errors.New("invalid tmux pane restore request")
	}
	cond, err := buildAtomicRestoreCond(dst, expectedPID)
	if err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	command, err := tmuxWindowCommand(a.Command, a.Agent, cfg)
	if err != nil {
		return err
	}
	scriptPath, cleanup, err := spillRestoreScript(a.Dir, command)
	if err != nil {
		return err
	}
	var respawn strings.Builder
	respawn.WriteString("respawn-pane -t ")
	respawn.WriteString(rawPane)
	if a.Dir != "" && !strings.ContainsAny(a.Dir, "\x00\r\n") {
		respawn.WriteString(" -c ")
		respawn.WriteString(tmuxQuoteArg(tmuxLiteralName(a.Dir)))
	}
	respawn.WriteString(" /bin/sh ")
	respawn.WriteString(tmuxQuoteArg(scriptPath))
	appendPaneTagCommands(&respawn, rawPane, a)

	sock := a.Socket
	lockPath := resolvedTmuxRestoreLockPath(sock)
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		cleanup()
		return err
	}
	alreadyLive := false
	if err := axdir.WithLock(lockPath, func() error {
		liveNow, err := t.sessionAlreadyLive(sock, a.Agent)
		if err != nil {
			return err
		}
		if liveNow {
			alreadyLive = true
			return nil
		}
		out, err := tmuxOutput(tmuxWithSocket(sock, "if-shell", "-F", "-t", rawPane, cond, respawn.String(), "display-message -p AX_RESTORE_REJECTED")...)
		if err != nil {
			return err
		}
		if strings.TrimSpace(out) == "AX_RESTORE_REJECTED" {
			return errors.New("target pane moved or is still active; refusing to overwrite")
		}
		_, err = rememberPlacedPaneWithPlacement(dst, rawPane, a)
		return err
	}); err != nil {
		cleanup()
		return err
	}
	if alreadyLive {
		cleanup()
	}
	return nil
}

func (t tmux) RestoreSplit(dst Location, a AgentPlacement) error {
	if strings.TrimSpace(a.Command) == "" {
		return errors.New("invalid tmux split restore request")
	}
	cond, err := buildAtomicSplitCond(dst)
	if err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	command, err := tmuxWindowCommand(a.Command, a.Agent, cfg)
	if err != nil {
		return err
	}
	scriptPath, cleanup, err := spillRestoreScript(a.Dir, command)
	if err != nil {
		return err
	}
	target := dst.SessionID + ":" + dst.WindowID
	var split strings.Builder
	split.WriteString("split-window -d -t ")
	split.WriteString(target)
	if a.Dir != "" && !strings.ContainsAny(a.Dir, "\x00\r\n") {
		split.WriteString(" -c ")
		split.WriteString(tmuxQuoteArg(tmuxLiteralName(a.Dir)))
	}
	split.WriteString(" -P -F '#{pane_id}' /bin/sh ")
	split.WriteString(tmuxQuoteArg(scriptPath))

	sock := a.Socket
	lockPath := resolvedTmuxRestoreLockPath(sock)
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		cleanup()
		return err
	}
	alreadyLive := false
	if err := axdir.WithLock(lockPath, func() error {
		liveNow, err := t.sessionAlreadyLive(sock, a.Agent)
		if err != nil {
			return err
		}
		if liveNow {
			alreadyLive = true
			return nil
		}
		out, err := tmuxOutput(tmuxWithSocket(sock, "if-shell", "-F", "-t", target, cond, split.String(), "display-message -p AX_RESTORE_REJECTED")...)
		if err != nil {
			return err
		}
		pane := strings.TrimSpace(out)
		if pane == "AX_RESTORE_REJECTED" || !isValidTmuxID(pane, '%') {
			return errors.New("confirmed tmux target changed or no longer exists")
		}
		var tagCmd strings.Builder
		appendPaneTagCommands(&tagCmd, pane, a)
		if cmds := strings.TrimPrefix(tagCmd.String(), " ; "); cmds != "" {
			tagOut, tagErr := tmuxOutput(tmuxWithSocket(sock, "if-shell", "-F", "-t", pane, cond, cmds, "display-message -p AX_RESTORE_REJECTED")...)
			if tagErr != nil {
				return tagErr
			}
			if strings.TrimSpace(tagOut) == "AX_RESTORE_REJECTED" {
				return errors.New("confirmed tmux target changed before tagging restored pane")
			}
		}
		_, err = rememberPlacedPaneWithPlacement(dst, pane, a)
		return err
	}); err != nil {
		cleanup()
		return err
	}
	if alreadyLive {
		cleanup()
	}
	return nil
}
