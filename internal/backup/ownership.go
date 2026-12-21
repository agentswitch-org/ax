package backup

import (
	"fmt"
	"os/exec"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

// The index identifies the store owner, not the conversation a client is
// currently editing. Share discovery for planning, never for publication.
type overwriteGuard struct {
	cfg     *config.Config
	indexed []session.Session
	probed  bool
	located map[string]string
	err     error
}

func (g *overwriteGuard) check(h config.Harness, s *session.Session, publish bool) error {
	if publish || !g.probed {
		m := mux.ProbeForInventory(mux.NewForConfig(*g.cfg), *g.cfg)
		_, g.located, _, g.err = adopt.Discover(m, g.indexed, g.cfg.HarnessNames())
		g.probed = true
	}
	if s.LivePane != "" || g.located[s.ID] != "" || live.LaunchPendingOrRunning(s.ID) || live.PermissionRestartPending(s.ID) || nativeOpen(h, s) {
		return fmt.Errorf("cannot overwrite active Session %s", s.ID)
	}
	if g.err != nil {
		return fmt.Errorf("cannot verify live ownership of Session %s: %w", s.ID, g.err)
	}
	return nil
}

func nativeOpen(h config.Harness, s *session.Session) bool {
	switch h.Format {
	case "pi":
		return live.PiSessionOpen(s.ID)
	case "claude":
		return live.ClaudeSessionOpen(h, s.ID)
	case "opencode":
		return live.OpenCodeSessions()[s.ID]
	case "omp":
		// Even ambiguous reports veto writes. An offline store may not have
		// the CLI installed; if present also check its native writer lease.
		if _, reported := live.OMPOwners()[s.ID]; reported {
			return true
		}
		if _, err := exec.LookPath("omp"); err != nil {
			return false
		}
	}
	return harness.CheckAttachBusy(h, *s) != nil
}
