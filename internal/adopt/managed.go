package adopt

import (
	"slices"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

func managedViewer(p mux.Pane) bool {
	return p.Managed && p.SessionVerified && !p.Dead && p.PID > 0 && p.SessionID != "" && p.Locator != "" && p.Location.IsTarget()
}

// The mux and transcript index can be collected concurrently. On a detach or
// /new across those snapshots, never project a stale viewer onto either ID.
func alignManaged(panes []mux.Pane, inv *mux.Inventory, sessions []session.Session, loc map[string]string) {
	runs := map[string]*broker.Info{}
	for i := range sessions {
		s := &sessions[i]
		if s.Host == "" && s.ManagedRun != nil {
			runs[s.ID] = s.ManagedRun
			delete(loc, s.ID)
		}
	}
	for i := range panes {
		p := &panes[i]
		if !p.Managed {
			continue
		}
		id := p.SessionID
		run := runs[id]
		if !managedViewer(*p) || run == nil || run.Harness != p.Agent || !slices.Contains(run.Clients, p.PID) {
			if run == nil {
				delete(loc, id)
			}
			if inv != nil {
				inv.Disassociate(*p, id)
				delete(inv.LiveSessions, id)
			}
			p.SessionID, p.SessionVerified = "", false
		}
	}
	for _, p := range panes {
		if !managedViewer(p) {
			continue
		}
		if inv != nil {
			if inv.Windows == nil {
				inv.Windows = map[string]mux.LocationRecord{}
			}
			inv.Associate(p, p.SessionID)
		}
		if loc[p.SessionID] == "" || inv != nil && (inv.LiveSessions[p.SessionID] == p || inv.OriginPane == p.Target() && inv.Origin.Key() == p.Location.Key()) {
			loc[p.SessionID] = p.Locator
		}
	}
}

// LiveTargetKeys returns current concrete Target keys by Session key, never
// remembered placements. LiveSessions alone has room for just one viewer.
func LiveTargetKeys(inv *mux.Inventory) map[string][]string {
	if inv == nil {
		return nil
	}
	out := make(map[string][]string, len(inv.LiveSessions))
	for id, p := range inv.LiveSessions {
		if p.SessionVerified && p.SessionID == id && !p.Dead && p.Location.IsTarget() && (!p.Managed || managedViewer(p)) {
			out[id] = []string{p.Location.Key()}
		}
	}
	for _, p := range inv.Panes {
		if !managedViewer(p) {
			continue
		}
		key := p.Location.Key()
		if !slices.Contains(out[p.SessionID], key) {
			out[p.SessionID] = append(out[p.SessionID], key)
		}
	}
	return out
}
