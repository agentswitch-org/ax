package harness

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

type claudeAdapter struct{}

func (claudeAdapter) Name() string   { return "claude" }
func (claudeAdapter) Format() string { return "claude" }
func (claudeAdapter) Capabilities() []adapter.Capability {
	return []adapter.Capability{
		adapter.CapDiscover, adapter.CapTurns, adapter.CapLaunch,
		adapter.CapResume, adapter.CapIdentifyPanes, adapter.CapPermissionMode,
		adapter.CapExport, adapter.CapImport,
	}
}

func (claudeAdapter) MatchBinary(argv0 string) bool {
	return strings.EqualFold(strings.TrimSuffix(filepath.Base(argv0), ".exe"), "claude")
}

func (claudeAdapter) NeedsOpenFDs(mux.Pane) bool { return false }

func (claudeAdapter) IdentifyPanes(panes []mux.Pane, harnesses []config.Harness, _ map[int]live.ProcOpenFiles) {
	for i := range panes {
		p := &panes[i]
		if (p.Agent != "claude" && p.Cmd != "claude") || p.PID <= 0 || strings.Contains(p.Tag, "/") {
			continue
		}
		birth := live.ProcessStartedAt(p.PID)
		for _, h := range harnesses {
			if h.Format == "claude" {
				if id := live.ClaudeSession(h, p.PID, birth); id != "" {
					p.SessionID = id
					break
				}
			}
		}
	}
}

func (claudeAdapter) ResumeSupported(s session.Session) error {
	if !s.Subagent {
		return nil
	}
	if s.Parent == "" {
		return fmt.Errorf("Claude subagent %s must be resumed from its parent session; the transcript does not identify the parent", s.ID)
	}
	return fmt.Errorf("Claude subagents resume within their parent session; open %s and ask Claude to resume agent %s", s.Parent, s.ID)
}

func (claudeAdapter) CheckAttachBusy(config.Harness, session.Session) error { return nil }

func (claudeAdapter) StripPermissionPrefix([]string) int { return 0 }

func (claudeAdapter) StripPermissionArg(args []string, i int) (int, bool) {
	if _, next, ok := matchFlagValue(args, i, "--resume", "-r", "--session-id", "--permission-mode"); ok {
		return next, true
	}
	switch args[i] {
	case "--continue", "-c", "--dangerously-skip-permissions", "--allow-dangerously-skip-permissions":
		return i + 1, true
	}
	return i, false
}

func (claudeAdapter) PreserveExtraArg([]string, int) (int, bool) { return 0, false }
