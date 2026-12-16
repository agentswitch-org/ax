package mux

import (
	"crypto/sha256"
	"encoding/hex"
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

func paneRestoreLockPath(sock, rawPane string) string {
	sum := sha256.Sum256([]byte(sock + "\x00" + rawPane))
	return filepath.Join(axdir.State("restore-locks"), hex.EncodeToString(sum[:12])+".lock")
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

	sock := a.Socket
	lockPath := paneRestoreLockPath(sock, rawPane)
	if err := axdir.WithLock(lockPath, func() error {
		out, err := tmuxOutput(tmuxWithSocket(sock, "if-shell", "-F", "-t", rawPane, cond, respawn.String(), "display-message -p AX_RESTORE_REJECTED")...)
		if err != nil {
			return err
		}
		if strings.TrimSpace(out) == "AX_RESTORE_REJECTED" {
			return errors.New("target pane moved or is still active; refusing to overwrite")
		}
		if a.Agent != "" {
			_ = runTmux(tmuxWithSocket(sock, "set-option", "-p", "-t", rawPane, "@ax_session", a.Agent)...)
		}
		if a.Title != "" {
			_ = runTmux(tmuxWithSocket(sock, "select-pane", "-t", rawPane, "-T", tmuxLiteralName(a.Title))...)
		}
		return nil
	}); err != nil {
		cleanup()
		return err
	}
	if _, err := rememberPlacedPaneWithPlacement(dst, rawPane, a); err != nil {
		return err
	}
	return nil
}
