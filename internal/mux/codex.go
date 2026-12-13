package mux

import (
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
)

func (p *Pane) identifyCodex(harnesses []config.Harness) {
	p.identifyCodexWithBatch(harnesses, nil)
}

func (p *Pane) identifyCodexWithBatch(harnesses []config.Harness, batch map[int]live.ProcOpenFiles) {
	if p.PID <= 0 || p.Agent != "codex" && p.Cmd != "codex" {
		return
	}
	for _, h := range harnesses {
		if h.Format == "codex" {
			if id := live.CodexOwnedSessionFromBatch(h, p.PID, batch); id != "" {
				p.SessionID = id
				return
			}
		}
	}
}
