package mux

import (
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/meta"
)

// Store the member's native address, not its position in a composite or its
// display names. Scope distinguishes servers even for muxes without Instance.
func (inv *Inventory) targetIdentity(loc Location) string {
	scope := inv.Scope
	if strings.HasPrefix(scope, "composite:") {
		owner, raw, ok := UnwrapLocation(loc)
		if !ok {
			return ""
		}
		scope, loc = inv.memberScopes[owner], raw
	}
	if scope == "" || !loc.IsTarget() {
		return ""
	}
	return scope + "\x00" + loc.Key()
}

func verifiedViewer(p Pane, run *broker.Info) bool {
	return run != nil && run.RunID != "" && p.Managed && p.SessionVerified && !p.Dead && p.ID != "" && p.Locator != "" && p.PID > 1 &&
		p.SessionID == run.ID && p.Agent == run.Harness && p.Location.IsTarget() && slices.Contains(run.Clients, p.PID)
}

// PreferredViewers projects only current physical bindings. Keep LiveSessions
// caller-relative: it is also used to identify the opening terminal.
func (inv *Inventory) PreferredViewers(runs map[string]*broker.Info) map[string]Pane {
	if len(runs) == 0 {
		return nil
	}
	first := make(map[string]int, len(runs))
	for i, p := range inv.Panes {
		run := runs[p.SessionID]
		if !verifiedViewer(p, run) {
			continue
		}
		// The broker reports attachment order, independent of the size owner.
		prev, ok := first[p.SessionID]
		if !ok || slices.Index(run.Clients, p.PID) < slices.Index(run.Clients, inv.Panes[prev].PID) {
			first[p.SessionID] = i
		}
	}
	if len(first) == 0 {
		return nil
	}
	wanted := make(map[string]string, len(first))
	for id, i := range first {
		initial := inv.targetIdentity(inv.Panes[i].Location)
		key, err := meta.PreferredTarget(id, initial)
		if err != nil {
			axlog.Printf("read preferred Location for %q: %v", id, err)
		} else if key != "" {
			wanted[id] = key
		}
	}
	var out map[string]Pane
	for _, p := range inv.Panes {
		if key := wanted[p.SessionID]; key != "" && key == inv.targetIdentity(p.Location) && verifiedViewer(p, runs[p.SessionID]) {
			if out == nil {
				out = make(map[string]Pane, len(wanted))
			}
			out[p.SessionID] = p
			delete(wanted, p.SessionID)
		}
	}
	return out
}
