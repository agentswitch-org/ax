package harness

import (
	"path/filepath"
	"strings"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
)

// PiRouteAllowed excludes non-interactive invocations and arguments that
// override the conversation AX asked Pi to open.
func PiRouteAllowed(extra []string) bool {
	for _, arg := range extra {
		flag, _, _ := strings.Cut(arg, "=")
		switch flag {
		case "--no-extensions", "-ne", "--no-session", "--print", "-p", "--mode", "--session-id", "--session", "--continue", "-c", "--resume", "-r":
			return false
		}
	}
	return true
}

type piAdapter struct{}

func (piAdapter) Name() string   { return "pi" }
func (piAdapter) Format() string { return "pi" }
func (piAdapter) Capabilities() []adapter.Capability {
	return []adapter.Capability{
		adapter.CapDiscover, adapter.CapTurns, adapter.CapLaunch,
		adapter.CapResume, adapter.CapIdentifyPanes,
		adapter.CapExport, adapter.CapImport,
	}
}

func (piAdapter) MatchBinary(argv0 string) bool {
	return strings.EqualFold(strings.TrimSuffix(filepath.Base(argv0), ".exe"), "pi")
}

func (piAdapter) NeedsOpenFDs(mux.Pane) bool { return false }

func (piAdapter) IdentifyPanes(panes []mux.Pane, harnesses []config.Harness, _ map[int]live.ProcOpenFiles) {
	identifyPiPanesForConfig(panes, harnesses)
}

func identifyPiPanes(panes []mux.Pane) {
	identifyPiPanesForConfig(panes, nil)
}

func identifyPiPanesForConfig(panes []mux.Pane, harnesses []config.Harness) {
	routes := map[string]string{}
	for i := range panes {
		p := &panes[i]
		if !mux.IsPiPaneForConfig(*p, nil, harnesses) || strings.Contains(p.Tag, "/") {
			continue
		}
		launch, active := live.PiRoute(p.PID)
		if launch == "" {
			continue // No AX extension: leave existing explicit resume routes alone.
		}
		p.SessionID = ""
		p.SessionVerified = false
		if active == "" || (p.Tag != "" && p.Tag != launch && p.Tag != active) {
			continue
		}
		if active != launch && live.LaunchPendingOrRunning(active) {
			continue // Another AX process already owns the selected Session.
		}
		p.SessionID = active
		p.SessionVerified = true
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
			panes[i].SessionVerified = false
		}
	}
}
