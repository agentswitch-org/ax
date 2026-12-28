package service

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"strings"

	"github.com/agentswitch-org/ax/internal/mux"
)

type tmuxStreamPane struct {
	root int
	tty  string
}

func sameTmuxStream(a, b *PaneStreamConfig) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Socket == b.Socket && a.instance == b.instance && a.SessionID == b.SessionID && a.WindowID == b.WindowID &&
		a.PaneID == b.PaneID && maps.Equal(a.panes, b.panes)
}

// Keep untrusted titles and command strings out of the record. Match launch
// markers in tmux itself, including the gap before a physical viewer joins.
const tmuxStreamFormat = "#{pid}:#{start_time}\t#{session_id}\t#{window_id}\t#{pane_id}\t#{pane_pid}\t#{pane_tty}\t#{pane_dead}\t#{==:#{@ax_viewer},1}\t#{m:*__ax_run*,#{pane_start_command}}\t#{m:*__ax_view*,#{pane_start_command}}\t#{socket_path}"

// Check revalidates a stream against its original server, Target and PTYs.
// A pane stream only exposes its pane. A linked viewer exposes every split.
// The pinned evidence is immutable: input and output check it concurrently.
func (cfg *PaneStreamConfig) Check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	server, started, _ := strings.Cut(cfg.instance, ":")
	if !isAllASCIIUint(server) || !isAllASCIIUint(started) || len(cfg.panes) == 0 || len(cfg.panes) != len(cfg.roots) {
		return ErrNotFound
	}
	out, err := tmuxQueryRunner(ctx, cfg.TmuxBin, cfg.Socket, "-u", "list-panes", "-t", cfg.SessionID+":"+cfg.WindowID, "-F", tmuxStreamFormat)
	if err != nil || !cfg.matchesStream(string(out)) {
		return fmt.Errorf("%w: tmux stream Location changed", ErrNotFound)
	}
	if err := mux.CheckTmuxViewers(ctx, cfg.roots); err != nil {
		return fmt.Errorf("%w: cannot verify unmanaged tmux terminal: %v", ErrInvalidInput, err)
	}
	return ctx.Err()
}

func (cfg *PaneStreamConfig) matchesStream(out string) bool {
	seen := make(map[string]bool, len(cfg.panes))
	for line := range strings.SplitSeq(strings.TrimSuffix(out, "\n"), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 11 || f[0] != cfg.instance || f[1] != cfg.SessionID || f[2] != cfg.WindowID || !isCanonicalTmuxPaneID(f[3]) ||
			seen[f[3]] || f[7] != "0" || f[10] != cfg.Socket || !isAllASCIIUint(f[4]) || !strings.HasPrefix(f[5], "/dev/") ||
			(f[6] != "0" && f[6] != "1") || (f[8] != "0" && f[8] != "1") || (f[9] != "0" && f[9] != "1") {
			return false
		}
		seen[f[3]] = true
		if !cfg.window && f[3] != cfg.PaneID {
			continue
		}
		p, ok := cfg.panes[f[3]]
		if !ok || p.root <= 1 || f[4] != strconv.Itoa(p.root) || f[5] != p.tty ||
			f[6] != "0" || f[8] != "0" || f[9] != "0" {
			return false
		}
	}
	if cfg.window {
		return len(seen) == len(cfg.panes)
	}
	return seen[cfg.PaneID]
}
