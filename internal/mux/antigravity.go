package mux

import (
	"runtime"
	"strings"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
)

func (p *Pane) identifyAntigravity(harnesses []config.Harness) {
	p.identifyAntigravityWithBatch(harnesses, nil)
}

func (p *Pane) identifyAntigravityWithBatch(harnesses []config.Harness, batch map[int]live.ProcOpenFiles) {
	if p.Cmd != "agy" || strings.Contains(p.Tag, "/") || runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return
	}
	// Without a foreground PID (e.g. Zellij), retain explicit resume IDs.
	// A real agy process must never be paired by working directory alone.
	p.Agent = "agy"
	if p.PID > 0 {
		p.SessionID = live.AntigravitySessionFromBatch(harnesses, p.PID, batch)
	}
}
