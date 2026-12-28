//go:build darwin || linux

package mux

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/agentswitch-org/ax/internal/live"
)

// NativeForeground is a display observation, not a Session binding. The
// process reader must also check the kernel foreground group and, when given,
// match TTY to its controlling device. Compare observations around the read.
type NativeForeground struct {
	TTY     string
	started time.Time
	socket  uint64
}

func ObserveForeground(ctx context.Context, m Multiplexer, p Pane) (NativeForeground, bool) {
	if ctx.Err() != nil || p.Dead || p.ID == "" || p.PID <= 1 || !p.Location.IsTarget() || p.Location.Instance == "" {
		return NativeForeground{}, false
	}
	if c, composite := m.(*compositeMux); composite {
		owner, loc, ok := unwrapCompositeLocation(p.Location)
		member, found := c.memberByName(owner)
		id, matches := strings.CutPrefix(p.ID, owner+compositeSep)
		if !ok || !found || !matches || id == "" {
			return NativeForeground{}, false
		}
		m, p.Location, p.ID = member.backend, loc, id
	}
	fg := NativeForeground{started: live.ProcessStartedAt(p.PID)}
	if fg.started.IsZero() {
		return NativeForeground{}, false
	}
	if probed, ok := m.(*probedHerdr); ok {
		m = probed.resolve()
	}
	switch backend := m.(type) {
	case tmux, *probedTmux, *bootstrapTmux:
		// pane_pid is the root, often a shell. Bind its PTY to the
		// foreground group separately; never substitute it for p.PID.
		const format = "#{pid}:#{start_time}\t#{session_id}\t#{window_id}\t#{pane_id}\t#{pane_pid}\t#{pane_tty}\t#{pane_dead}\t#{==:#{@ax_viewer},1}"
		bin, err := tmuxExecutable()
		if err != nil {
			return NativeForeground{}, false
		}
		out, err := exec.CommandContext(ctx, bin, "list-panes", "-a", "-F", format).Output()
		if err != nil || !sameTmuxPane(string(out), p) {
			return NativeForeground{}, false
		}
		fg.TTY = p.TTY
	case herdr:
		if backend.socket != p.Location.Instance {
			return NativeForeground{}, false
		}
		before, err := os.Stat(backend.socket)
		if err != nil || before.Mode()&os.ModeSocket == 0 || !ownedByCurrentUser(before) {
			return NativeForeground{}, false
		}
		snap, err := backend.snapshot()
		if err != nil || ctx.Err() != nil || !sameHerdrPane(snap, p) {
			return NativeForeground{}, false
		}
		info, err := backend.processInfo(p.ID)
		if err != nil || len(info.Processes) != 1 || info.Processes[0].PID != p.PID {
			return NativeForeground{}, false
		}
		after, err := os.Stat(backend.socket)
		if err != nil || !os.SameFile(before, after) {
			return NativeForeground{}, false
		}
		fg.socket = before.Sys().(*syscall.Stat_t).Ino
		fg.TTY = info.TTY
	case rexMux:
		if err := backend.guard(ctx, p, "observe", "", nil); err != nil {
			return NativeForeground{}, false
		}
	case desktop, *probedDesktop:
		var hello struct {
			Generation int
			Core       struct{ ID string }
		}
		if desktopCore("hello", nil, &hello) != nil || hello.Generation != 1 || hello.Core.ID != p.Location.Instance || ctx.Err() != nil {
			return NativeForeground{}, false
		}
		out, err := desktopCommand(ctx, nil, "herdr-app", "ls")
		var layout desktopLayout
		if err != nil || json.Unmarshal(out, &layout) != nil || !sameDesktopPane(layout, p) || ctx.Err() != nil {
			return NativeForeground{}, false
		}
		var terminal desktopTerminal
		if desktopCore("terminal.get", desktopArgs{"terminal": p.ID}, &terminal) != nil || terminal.Address != p.ID || terminal.State != "live" || terminal.Foreground == nil || terminal.Foreground.PID != p.PID {
			return NativeForeground{}, false
		}
	default:
		// Zellij list-panes has neither a PID nor a PTY. Tern needs its own
		// block, daemon generation and journal checks, even in a composite.
		return NativeForeground{}, false
	}
	return fg, ctx.Err() == nil && fg.started.Equal(live.ProcessStartedAt(p.PID))
}

func sameTmuxPane(out string, p Pane) bool {
	if p.rootPID <= 1 || p.TTY == "" {
		return false
	}
	found := false
	for line := range strings.SplitSeq(strings.TrimSuffix(out, "\n"), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 8 {
			return false
		}
		if f[3] != p.ID || f[7] == "1" {
			continue
		}
		if found || f[0] != p.Location.Instance || f[1] != p.Location.SessionID || f[2] != p.Location.WindowID || f[4] != strconv.Itoa(p.rootPID) || f[5] != p.TTY || f[6] != "0" {
			return false
		}
		found = true
	}
	return found
}

func sameHerdrPane(s herdrSnapshot, p Pane) bool {
	found := false
	for _, pane := range s.Panes {
		if pane.ID == p.ID {
			if found || pane.Workspace != p.Location.SessionID || pane.Tab != p.Location.WindowID {
				return false
			}
			found = true
		}
	}
	return found
}

func sameDesktopPane(layout desktopLayout, p Pane) bool {
	found := false
	for _, space := range layout.Spaces {
		if space.Machine != "" {
			continue
		}
		for _, tab := range space.Tabs {
			for _, v := range tab.Terminals {
				if v.Terminal == p.ID {
					if found || space.ID != p.Location.SessionID || tab.ID != p.Location.WindowID {
						return false
					}
					found = true
				}
			}
		}
	}
	return found
}
