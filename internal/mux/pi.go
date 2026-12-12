package mux

import (
	"strings"

	"github.com/agentswitch-org/ax/internal/live"
)

// Only inspect clients recognized by the tty foreground check, never the
// pane's root PID (which can be a shell) or a title/directory match.
func identifyPiPanes(panes []Pane) {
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
