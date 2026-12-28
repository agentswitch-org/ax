package finder

import (
	"time"

	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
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
		if pane.Dead || pane.Target() != inv.OriginPane || (pane.Location.Key() != inv.Origin.Key() && !linked) {
			continue
		}
		if match != "" {
			return ""
		}
		match = key
	}
	return match
}

// OriginKey requires an exact live source pane, never an inherited AX_SESSION_ID.
func (v *View) OriginKey() string {
	if v.InventoryErr != nil || v.Inventory == nil || v.Inventory.OriginPane == "" {
		return ""
	}
	return v.displayKey(originSession(v.Inventory, ""))
}

func (v *View) displayKey(key string) string {
	for id, observation := range v.OMPViews {
		if observation.NativeID == key {
			return id
		}
	}
	return key
}

func (v *View) LastOpenedSession() (session.Session, bool) {
	var latest session.Session
	for i := range v.Sessions {
		if v.Sessions[i].NonAgent {
			continue
		}
		if v.Sessions[i].LastOpened.After(latest.LastOpened) {
			latest = v.Sessions[i]
		}
	}
	return latest, !latest.LastOpened.IsZero()
}

func (p *picker) originOrRecent() (session.Session, string) {
	if !p.locations.unavailable {
		if key := p.OriginKey(); key != "" {
			if s, ok := sessionByKey(key, p.Sessions); ok {
				p.selfID = key
				return s, "origin"
			}
		}
	}
	if s, ok := p.LastOpenedSession(); ok {
		return s, "last opened"
	}
	p.notice = "no origin or recent session"
	return session.Session{}, ""
}

func (p *picker) jumpOrigin() {
	s, source := p.originOrRecent()
	if source == "" {
		return
	}
	p.clearVisual()
	clear(p.marks)
	p.locations.clearSelection()
	p.revealSession(s)
	p.notice = "jumped to " + source
}

func (p *picker) revealSession(s session.Session) {
	key := session.Key(s)
	m := p.Meta[key]
	l := &p.locations
	l.focused, l.typing, p.previewFocused = false, false, false
	if p.hostFilter != "" && p.hostFilter != view.HostLabel(s.Host) {
		p.hostFilter, l.hostFilter = "", ""
		l.rebuild()
	}
	if p.groupFilter != s.Group {
		p.groupFilter = ""
	}
	if !p.includeLocationRow(&s, key, &m) || l.query != "" && len(l.visible) == 0 {
		l.query, l.muxFilter = "", ""
		l.rebuild()
		_, local := l.native[key]
		_, remote := l.remoteLive[key]
		l.selectRow(locationRow{liveOnly: !l.unavailable && (local || remote)})
	}
	if !p.inScopePtr(&s, &m) {
		p.scope = scopeAll
	}
	if !p.inArchive(&s) {
		p.scope, p.archive = scopeAll, retention.All
	}
	if p.committed != 0 || p.mode != mNormal {
		p.resetContentSearch()
		p.mode, p.committed, p.query = mNormal, 0, ""
	}
	p.selectSessionRow(s)
}

func (p *picker) selectSessionRow(s session.Session) {
	if p.groupBy != "" {
		group, _ := p.pivotKey(s)
		delete(p.collapsed, group)
	}
	p.recomputeKeeping(rowRef{sessionKey: session.Key(s)})
}

// Run only on initial load. Background sorting and refresh must not drag the
// cursor back to the origin after the operator has moved it elsewhere.
func (p *picker) selectOpeningSession() {
	if !p.locations.unavailable {
		p.selfID = p.displayKey(originSession(p.Inventory, p.selfID))
		if p.selfID != "" && p.Inventory != nil && p.Inventory.OriginPane != "" {
			if s, ok := sessionByKey(p.selfID, p.Sessions); ok {
				p.revealSession(s)
				return
			}
		}
	}
	var latest string
	var opened time.Time
	for _, i := range p.scoped() {
		s := p.Sessions[i]
		if s.NonAgent {
			continue
		}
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
		m := p.Meta[key]
		if !p.includeLocationRow(&s, key, &m) {
			continue
		}
		if key == p.selfID && p.scope == scopeMain && pickerSubagent(&s) {
			p.scope = scopeAll
		}
		if !p.inScopePtr(&s, &m) || !p.inArchive(&s) {
			continue
		}
		p.selectSessionRow(s)
		return
	}
}
