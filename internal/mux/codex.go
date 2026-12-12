package mux

import (
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
)

func (p *Pane) identifyCodex(harnesses []config.Harness) {
	if p.PID <= 0 || p.Agent != "codex" && p.Cmd != "codex" {
		return
	}
	for _, h := range harnesses {
		if h.Format == "codex" {
			if id := live.CodexOwnedSession(h, p.PID); id != "" {
				p.SessionID = id
				return
			}
		}
	}
}
