package mux

import (
	"slices"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
)

// A Grok TUI can switch conversations without restarting. Neither its
// original command line nor the pane tag proves which Session it now owns.
func identifyGrokPanes(panes []Pane, cfg config.Config) {
	if !slices.ContainsFunc(panes, func(p Pane) bool { return p.Agent == "grok" }) {
		return
	}
	owners := live.ReadGrokOwners(cfg.Harnesses)
	for i, p := range panes {
		if p.Agent == "grok" {
			panes[i].SessionID = owners.SessionFor(p.PID, live.ProcessStartedAt(p.PID).UnixMicro())
		}
	}
}
