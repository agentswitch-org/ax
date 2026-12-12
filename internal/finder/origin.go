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
	for key, pane := range inv.LiveSessions {
		if pane.Location.Key() != inv.Origin.Key() {
			continue
		}
		if inv.OriginPane != "" {
			if pane.Target() == inv.OriginPane {
				return key
			}
		} else if key == envID {
			return key
		}
	}
	return ""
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
		if !ok || !p.locations.matches(key) {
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
