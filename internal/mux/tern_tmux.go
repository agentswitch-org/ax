package mux

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/shell"
)

// FocusSession visits a live Session from the interactive picker or attach.
// A tmux switch-client cannot bring a different terminal's client into Tern.
// Share the original PTY through a private grouped client instead. The agent
// and its AX identity stay exclusively in the original tmux Target.
func FocusSession(m Multiplexer, inv *Inventory, target string) error {
	owner, raw, wrapped := unwrapComposite(target)
	if !wrapped || owner != "tmux" || DetectedName() != "tern" {
		return m.Focus(target)
	}
	t := currentTern()
	if inv == nil || inv.memberScopes["tern"] != t.scope() || !isValidTmuxID(raw, '%') {
		return errors.New("refresh the Tern and tmux Locations before opening this Session")
	}
	for _, p := range inv.Panes {
		if p.ID != target {
			continue
		}
		sock, ok := inv.TmuxSocket(p.Location)
		if !ok {
			return errors.New("cannot verify the tmux socket for this Target")
		}
		_, loc, _ := unwrapCompositeLocation(p.Location)
		p.Location, p.ID = loc, raw
		if p.Dead || p.CodexOpenElsewhere || p.Shell() || p.rootPID <= 0 || !isValidTmuxInstance(loc.Instance) || !isValidTmuxID(loc.SessionID, '$') || !isValidTmuxID(loc.WindowID, '@') {
			return errors.New("the tmux Session is no longer available")
		}
		return axdir.WithLock(filepath.Join(axdir.State("locations"), "tern-viewer.lock"), func() error { return t.viewTmux(sock, p, inv.Panes) })
	}
	return errors.New("the selected tmux pane is no longer live")
}

const ternViewerPrefix = "ax-tern-"

func ternViewerCondition(p Pane) string {
	// The pane's root can be a long-lived shell. Check its foreground
	// command and original tmux tag as well as the server and pane IDs.
	p.Cmd = p.rawCmd
	return fmt.Sprintf("#{&&:%s,#{==:#{pid}:#{start_time} #{pane_id} #{synchronize-panes},%s %s 0}}", buildTmuxSendCond(p), p.Location.Instance, p.ID)
}

// Use the same @ax_viewer convention as browser terminals. Grouped sessions
// have their own current window, but tmux shares split focus within a window.
// All values interpolated into the tmux command language are validated numeric
// IDs or generated hex. Never interpolate names, titles, paths or shell text.
func ternViewerArgs(socket string, p Pane) []string {
	var nonce [8]byte
	rand.Read(nonce[:])
	viewer := ternViewerPrefix + hex.EncodeToString(nonce[:])
	loc := p.Location
	src := loc.tmuxTarget() + "." + p.ID
	window := viewer + ":" + loc.WindowID
	cond := ternViewerCondition(p)
	commands := []string{
		"new-session -E -f ignore-size -t " + loc.SessionID + " -s " + viewer,
		"set-option -t " + viewer + " destroy-unattached on",
		"set-option -t " + viewer + " @ax_viewer 1",
		"set-option -t " + viewer + " status off",
		"select-window -t " + window,
		"select-pane -Z -t " + window + "." + p.ID,
	}
	return []string{"-N", "-S", socket, "if-shell", "-F", "-t", src, cond, strings.Join(commands, " ; "), "display-message -p 'AX: tmux Target changed; refresh and retry'"}
}

// Only an attached client in this exact Tern window counts as an existing
// viewer. A title, a cached pane ID, or another window's client is not enough.
func viewerBlock(sock string, p Pane, panes []Pane) (string, error) {
	rows, err := tmuxStdout("-N", "-S", sock,
		"if-shell", "-F", "-t", p.Location.tmuxTarget()+"."+p.ID, ternViewerCondition(p),
		"display-message -p 1", "display-message -p 0", ";",
		"list-clients", "-F", "#{pid}:#{start_time}\t#{window_id}\t#{pane_id}\t#{@ax_viewer}\t#{session_name}\t#{client_pid}")
	if err != nil {
		return "", fmt.Errorf("inspect tmux clients: %w", err)
	}
	verified, clients, _ := strings.Cut(string(rows), "\n")
	if verified != "1" {
		return "", errors.New("tmux pane changed, exited, or has synchronized input; refresh and retry")
	}
	for row := range strings.SplitSeq(clients, "\n") {
		f := strings.Split(row, "\t")
		if len(f) != 6 || f[0] != p.Location.Instance || f[1] != p.Location.WindowID || f[2] != p.ID || f[3] != "1" || !strings.HasPrefix(f[4], ternViewerPrefix) {
			continue
		}
		pid, err := strconv.Atoi(f[5])
		if err != nil || pid <= 0 {
			continue
		}
		for _, block := range panes {
			if block.PID != pid {
				continue
			}
			if owner, raw, ok := unwrapComposite(block.ID); ok && owner == "tern" {
				return raw, nil
			}
		}
	}
	return "", nil
}

func (t ternMux) viewTmux(socket string, p Pane, panes []Pane) error {
	if existing, err := viewerBlock(socket, p, panes); err != nil {
		return err
	} else if existing != "" {
		return t.Focus(existing)
	}
	path, err := exec.LookPath("tmux")
	if err != nil {
		return err
	}
	cmd := "exec env -u TMUX -u TMUX_PANE -u AX_SESSION_ID " + shell.QuotePosix(path) + " " + quoteShellArgv(ternViewerArgs(socket, p))
	return t.Open("", "tmux "+p.Location.DisplayPath(), cmd, "", "", true)
}
