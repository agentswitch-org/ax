package mux

import (
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"strings"
)

func (p *Pane) identifyClaude(harnesses []config.Harness) {
	if (p.Agent != "claude" && p.Cmd != "claude") || p.PID <= 0 || strings.Contains(p.Tag, "/") {
		return
	}
	birth := live.ProcessStartedAt(p.PID)
	for _, h := range harnesses {
		if h.Format == "claude" {
			if id := live.ClaudeSession(h, p.PID, birth); id != "" {
				p.SessionID = id
				return
			}
		}
	}
}
