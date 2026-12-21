package harness

import (
	"errors"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

type antigravityAdapter struct{}

func (antigravityAdapter) Name() string   { return "agy" }
func (antigravityAdapter) Format() string { return "antigravity" }
func (antigravityAdapter) Capabilities() []adapter.Capability {
	return []adapter.Capability{
		adapter.CapDiscover, adapter.CapTurns, adapter.CapLaunch,
		adapter.CapResume, adapter.CapIdentifyPanes, adapter.CapPermissionMode,
		adapter.CapExport, adapter.CapImport,
	}
}

func (antigravityAdapter) MatchBinary(argv0 string) bool {
	return strings.EqualFold(strings.TrimSuffix(filepath.Base(argv0), ".exe"), "agy")
}

func (antigravityAdapter) NeedsOpenFDs(p mux.Pane) bool {
	return p.Cmd == "agy" && !strings.Contains(p.Tag, "/")
}

func (antigravityAdapter) IdentifyPanes(panes []mux.Pane, harnesses []config.Harness, batch map[int]live.ProcOpenFiles) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return
	}
	for i := range panes {
		p := &panes[i]
		if p.Cmd != "agy" || strings.Contains(p.Tag, "/") {
			continue
		}
		// Without a foreground PID (e.g. Zellij), retain explicit resume IDs.
		// A real agy process must never be paired by working directory alone.
		p.Agent = "agy"
		if p.PID > 0 {
			p.SessionID = live.AntigravitySessionFromBatch(harnesses, p.PID, batch)
		}
	}
}

func (antigravityAdapter) ResumeSupported(session.Session) error { return nil }

func (antigravityAdapter) CheckAttachBusy(_ config.Harness, s session.Session) error {
	if live.AntigravityOpen(s.Database, s.ID) {
		return errors.New("Antigravity has this Session open but no pane was verified; refusing to launch a duplicate")
	}
	return nil
}

func (antigravityAdapter) StripPermissionPrefix([]string) int { return 0 }

func (antigravityAdapter) StripPermissionArg(args []string, i int) (int, bool) {
	if _, next, ok := matchFlagValue(args, i, "--conversation", "--resume", "-r"); ok {
		return next, true
	}
	if v, next, ok := matchFlagValue(args, i, "--mode"); ok && v == "plan" {
		return next, true
	}
	switch args[i] {
	case "--continue", "-c", "--dangerously-skip-permissions", "--dangerously-skip-permissions=true", "--dangerously-skip-permissions=false":
		return i + 1, true
	}
	return i, false
}

func (antigravityAdapter) PreserveExtraArg(args []string, i int) (int, bool) {
	if args[i] == "--sandbox" {
		return i + 1, true
	}
	return i, false
}
