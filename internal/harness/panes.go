package harness

import (
	"runtime"
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
)

func init() {
	mux.SetPaneIdentifier(IdentifyPanes)
}

// IdentifyPanes resolves harness-specific live session ownership for raw mux
// panes using a single batched open-FD lookup plus harness-native registries.
func IdentifyPanes(panes []mux.Pane, harnesses []config.Harness) {
	var fdPIDs []int
	for i := range panes {
		p := &panes[i]
		if p.PID <= 0 {
			continue
		}
		if (p.Cmd == "agy" && !strings.Contains(p.Tag, "/")) || p.Agent == "codex" || p.Cmd == "codex" {
			fdPIDs = append(fdPIDs, p.PID)
		}
	}
	batch := live.BatchOpenFiles(fdPIDs)
	for i := range panes {
		identifyAntigravityPane(&panes[i], harnesses, batch)
		identifyClaudePane(&panes[i], harnesses)
		identifyCodexPane(&panes[i], harnesses, batch)
	}
	identifyGrokPanes(panes, harnesses)
	identifyPiPanes(panes)
}

func identifyAntigravityPane(p *mux.Pane, harnesses []config.Harness, batch map[int]live.ProcOpenFiles) {
	if p.Cmd != "agy" || strings.Contains(p.Tag, "/") || (runtime.GOOS != "darwin" && runtime.GOOS != "linux") {
		return
	}
	// Without a foreground PID (e.g. Zellij), retain explicit resume IDs.
	// A real agy process must never be paired by working directory alone.
	p.Agent = "agy"
	if p.PID > 0 {
		p.SessionID = live.AntigravitySessionFromBatch(harnesses, p.PID, batch)
	}
}

func identifyClaudePane(p *mux.Pane, harnesses []config.Harness) {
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

func identifyCodexPane(p *mux.Pane, harnesses []config.Harness, batch map[int]live.ProcOpenFiles) {
	if (p.Agent != "codex" && p.Cmd != "codex") || p.PID <= 0 || strings.Contains(p.Tag, "/") {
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

func identifyGrokPanes(panes []mux.Pane, harnesses []config.Harness) {
	if !slices.ContainsFunc(panes, func(p mux.Pane) bool { return p.Agent == "grok" }) {
		return
	}
	owners := live.ReadGrokOwners(harnesses)
	for i, p := range panes {
		if p.Agent == "grok" {
			panes[i].SessionID = owners.SessionFor(p.PID, live.ProcessStartedAt(p.PID).UnixMicro())
		}
	}
}

func identifyPiPanes(panes []mux.Pane) {
	routes := map[string]string{}
	for i := range panes {
		p := &panes[i]
		if p.Agent != "pi" || strings.Contains(p.Tag, "/") {
			continue
		}
		launch, active := live.PiRoute(p.PID)
		if launch == "" {
			continue // No AX extension: leave existing explicit resume routes alone.
		}
		p.SessionID = ""
		if active == "" || (p.Tag != "" && p.Tag != launch) {
			continue
		}
		if active != launch && live.LaunchPendingOrRunning(active) {
			continue // Another AX process already owns the selected Session.
		}
		p.SessionID = active
		routes[active] = p.ID
	}
	if len(routes) == 0 {
		return
	}
	// Two clients may select the same conversation. A linked tmux window
	// has multiple addresses but the same pane ID; that is not a conflict.
	for _, p := range panes {
		if pane, ok := routes[p.SessionID]; ok && pane != p.ID {
			routes[p.SessionID] = ""
		}
	}
	for i, p := range panes {
		if pane, ok := routes[p.SessionID]; ok && pane == "" {
			panes[i].SessionID = ""
		}
	}
}
