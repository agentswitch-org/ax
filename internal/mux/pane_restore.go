package mux

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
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

func (t tmux) RestorePane(dst Location, paneID string, expectedPID int, a AgentPlacement) error {
	rawPane, ok := RawTmuxPaneID(paneID)
	if !ok || strings.TrimSpace(a.Command) == "" {
		return errors.New("invalid tmux pane restore request")
	}
	if dst.SessionID == "" || dst.WindowID == "" {
		return errors.New("missing tmux Target for in-place pane restore")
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
	sock := a.Socket
	lockPath := paneRestoreLockPath(sock, rawPane)
	if err := axdir.WithLock(lockPath, func() error {
		out, err := tmuxOutput(tmuxWithSocket(sock, "display-message", "-p", "-t", rawPane,
			"#{session_id}\t#{window_id}\t#{pane_pid}\t#{pane_dead}")...)
		if err != nil {
			return err
		}
		parts := strings.SplitN(out, "\t", 4)
		if len(parts) < 4 {
			return errors.New("unexpected tmux pane state before restore")
		}
		if parts[0] != dst.SessionID || parts[1] != dst.WindowID {
			return errors.New("target pane moved before restore; refusing to overwrite")
		}
		if parts[3] != "1" {
			return errors.New("pane is still active; refusing to overwrite live process")
		}
		gotPID, _ := strconv.Atoi(parts[2])
		if expectedPID > 0 && gotPID != expectedPID {
			return errors.New("pane process changed before restore; refusing to overwrite")
		}
		args := []string{"respawn-pane", "-t", rawPane}
		if a.Dir != "" {
			args = append(args, "-c", tmuxLiteralName(a.Dir))
		}
		args = append(args, "/bin/sh", "-c", command)
		if err := runTmux(tmuxWithSocket(sock, args...)...); err != nil {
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
		cleanup()
		return err
	}
	if _, err := rememberPlacedPaneWithPlacement(dst, rawPane, a); err != nil {
		return err
	}
	return nil
}
