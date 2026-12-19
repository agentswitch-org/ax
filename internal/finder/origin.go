package finder

import (
	"time"

	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

// originSession resolves the source pane, not whichever row sorts first and
// not the temporary terminal hosting the picker. A Target alone isn't proof:
// the source might have been a shell alongside an agent in a split.
func originSession(inv *mux.Inventory, envID string) string {
	if inv == nil || !inv.Origin.IsTarget() {
		return envID
	}
	if inv.OriginPane == "" {
		if pane, ok := inv.LiveSessions[envID]; ok && pane.Location.Key() == inv.Origin.Key() {
			return envID
		}
		return ""
	}
	var match string
	for key, pane := range inv.LiveSessions {
		linked := inv.Origin.Instance != "" && pane.Location.Instance == inv.Origin.Instance && pane.Location.WindowID == inv.Origin.WindowID
		if pane.Target() != inv.OriginPane || (pane.Location.Key() != inv.Origin.Key() && !linked) {
			continue
		}
		if match != "" {
			return ""
		}
		match = key
	}
	return match
}

// Run only on initial load. Background sorting and refresh must not drag the
// cursor back to the origin after the operator has moved it elsewhere.
func (p *picker) selectOpeningSession() {
	if !p.locations.unavailable {
		p.selfID = originSession(p.Inventory, p.selfID)
	}
	var latest string
	var opened time.Time
	for _, i := range p.scoped() {
		s := p.Sessions[i]
		if s.LastOpened.After(opened) {
			latest, opened = session.Key(s), s.LastOpened
		}
	}
	for _, key := range []string{p.selfID, p.lastSession, latest} {
		if key == "" {
			continue
		}
		s, ok := sessionByKey(key, p.Sessions)
		if !ok {
			continue
		}
		if key == p.selfID && p.Inventory != nil && p.Inventory.OriginPane != "" && !p.includeLocationRow(key, p.Meta[key]) && p.locations.selected.IsTarget() {
			p.locations.selectRow(locationRow{liveOnly: true})
		}
		if !p.includeLocationRow(key, p.Meta[key]) {
			continue
		}
		if key == p.selfID && s.Subagent && p.scope == scopeMain {
			p.scope = scopeAll
		}
		if !p.inScope(s, p.Meta[key]) || !p.inArchive(s) {
			continue
		}
		if p.groupBy != "" {
			group, _ := p.pivotKey(s)
			delete(p.collapsed, group)
		}
		p.recomputeKeeping(rowRef{sessionKey: key})
		return
	}
}
