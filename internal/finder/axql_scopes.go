package finder

import (
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/view"
)

// Nil means no scope. A non-nil empty set is an explicit zero-row filter.
type queryLocationView struct {
	pickerViewSnapshot
	hidden, hideClosed bool
	scroll             int
	collapsed, marks   map[string]bool
	visual             string
}

func (p *picker) hasQueryScope() bool {
	return p.axqlFilter.active || p.locations.queryLocations != nil || p.queryHostKeys != nil
}

func (p *picker) restoreQueryCursor(prev pickerViewSnapshot) {
	p.marks = maps.Clone(prev.marks)
	p.top, p.listLeft = prev.top, prev.left
	p.recomputeKeeping(prev.cursorRef)
	p.pruneInvisibleMarks()
	if !p.inAXQL() {
		p.restoreFocus(prev.focus)
	}
}

func (p *picker) clearLocationQuery() {
	prev := p.queryLocationPrev
	if prev == nil {
		return
	}
	l := &p.locations
	p.queryLocationPrev, l.queryLocations = nil, nil
	l.hidden, l.hideClosed, l.top = prev.hidden, prev.hideClosed, prev.scroll
	l.query, l.selected, l.collapsed = prev.locQuery, prev.locSelected, prev.collapsed
	l.marks, l.visualKey = prev.marks, prev.visual
	l.rebuild()
}

func (p *picker) clearQueryScope(action string) {
	if action == "" {
		switch {
		case p.locations.focused && p.queryLocationPrev != nil:
			action = "clear-locations"
		case p.locations.focused && p.queryHostPrev != nil:
			action = "clear-hosts"
		case p.axqlFilter.active:
			action = "clear-sessions"
		case p.queryLocationPrev != nil:
			action = "clear-locations"
		default:
			action = "clear-hosts"
		}
	}
	switch action {
	case "clear-sessions":
		p.clearAXQLFilter()
		return
	case "clear-locations":
		prev := p.queryLocationPrev
		if prev == nil {
			return
		}
		p.clearLocationQuery()
		p.restoreQueryCursor(prev.pickerViewSnapshot)
	case "clear-hosts":
		prev := p.queryHostPrev
		if prev == nil {
			return
		}
		p.queryHostPrev, p.queryHostKeys, p.locations.queryHosts = nil, nil, nil
		if p.queryLocationPrev == nil {
			p.locations.selected = prev.locSelected
		}
		p.locations.rebuild()
		p.restoreQueryCursor(*prev)
	}
	p.flash("AXQL scope cleared")
}

func (l *locationSidebar) queryAllowsHost(host string) bool {
	return l.queryHosts == nil || l.queryHosts[host]
}

// Re-resolve canonical keys on every accepted inventory, never by display
// name. Losing verification (including alias reuse) removes access immediately.
func (p *picker) resolveQueryHosts(keys map[string]bool) map[string]bool {
	allowed := make(map[string]bool, len(keys))
	if keys["host:local"] {
		allowed[""] = true
	}
	aliases := make(map[string]string, len(keys))
	for _, h := range p.Hosts {
		if h.State != view.HostOnline || h.Name == "" || strings.EqualFold(h.Name, "local") || h.AXQLKey == "" || h.AXQLKey == "host:local" || !keys[h.AXQLKey] {
			continue
		}
		if _, seen := aliases[h.AXQLKey]; seen {
			aliases[h.AXQLKey] = "" // never choose between ambiguous reports
		} else {
			aliases[h.AXQLKey] = h.Name
		}
	}
	for _, alias := range aliases {
		if alias != "" {
			allowed[alias] = true
		}
	}
	return allowed
}

// Only base rows have entity keys. Joins use opaque composite row keys;
// Session-owned joins are actionable through their separate SessionKeys.
func queryRowKeys(first, pg service.AXQLResponse, aggregated bool) ([]string, error) {
	if aggregated || pg.Aggregated || pg.Kind != string(axql.StmtSelect) || pg.RequiresConfirm || pg.Confirm != "" || pg.Action != "" || pg.Preview != "" {
		return nil, errors.New("only non-aggregated SELECT rows can be applied")
	}
	if axql.HasSessionOwner(pg.Entity) {
		return axqlRowSessionKeys(pg, false)
	}
	if len(pg.SessionKeys) != 0 || len(pg.Keys) != len(pg.Rows) {
		return nil, errors.New("missing or inconsistent AXQL row identities")
	}
	switch pg.Entity {
	case axql.EntityLocations, axql.EntityLocationOccupancy:
		for _, key := range pg.Keys {
			if !strings.HasPrefix(key, "loc:") || len(key) != 36 {
				return nil, errors.New("result does not identify individual Locations")
			}
		}
	case axql.EntityHosts, axql.EntityHostSummary:
		for _, key := range pg.Keys {
			if key != "host:local" && !first.VerifiedHosts[key] {
				return nil, errors.New("cannot apply historical or unverified hosts; select local or online hosts")
			}
		}
	default:
		return nil, errors.New("result has no applicable row identities")
	}
	return pg.Keys, nil
}

func (p *picker) sessionOwnerCounts(host string, keys []string) map[string]int {
	counts := make(map[string]int, len(keys))
	for _, k := range keys {
		counts[k] = 0
	}
	if len(keys) == 0 {
		return counts
	}
	for i := range p.Sessions {
		s := &p.Sessions[i]
		k := sessionKey(s)
		if s.NonAgent || p.Meta[k].NonAgent || p.dismissed[p.dismissal(s)] || !axqlHostAllowsSession(host, s.Host) {
			continue
		}
		if _, ok := counts[k]; ok {
			counts[k]++
		}
		if pre := p.axqlPreSaveKey(s); pre != "" {
			if _, ok := counts[pre]; ok {
				counts[pre]++
			}
		}
	}
	return counts
}

func (p *picker) applyEntityQuery(rs *axqlResultSet, keys []string) error {
	l := &p.locations
	switch rs.pages[0].Entity {
	case axql.EntityLocations, axql.EntityLocationOccupancy:
		snap, err := p.liveSnapshot()
		if err != nil {
			return err
		}
		matched := make(map[string]bool, len(keys))
		for _, k := range keys {
			loc, ok := snap.LocationByKey(k)
			if !ok || loc.AXQLKey != k || !axqlHostAllowsSession(rs.host, loc.Host) {
				return errors.New("Location is stale or outside the current scope; refresh before applying")
			}
			matched[loc.Host+"\x00"+loc.RawKey] = true
		}
		p.toggleAXQLMode()
		if p.queryLocationPrev == nil {
			p.queryLocationPrev = &queryLocationView{p.captureViewSnapshot(), l.hidden, l.hideClosed, l.top, l.collapsed, l.marks, l.visualKey}
		}
		l.queryLocations = matched
		l.hidden, l.hideClosed, l.query, l.top = false, false, "", 0
		l.collapsed, l.marks, l.visualKey = map[string]bool{}, nil, ""
		if !matched[l.selected.host+"\x00"+l.selected.Key()] {
			l.selected = locationRow{}
		}
		l.rebuild()
		l.focused, p.previewFocused = p.sidebarWidth() > 0, false
		p.flash(fmt.Sprintf("AXQL: %d Locations · Esc restores", len(keys)))
	case axql.EntityHosts, axql.EntityHostSummary:
		matched := make(map[string]bool, len(keys))
		for _, k := range keys {
			matched[k] = true
		}
		allowed := p.resolveQueryHosts(matched)
		if len(allowed) != len(keys) {
			return errors.New("host is stale or unverified; refresh before applying")
		}
		for alias := range allowed {
			if !axqlHostAllowsSession(rs.host, alias) {
				return errors.New("host outside query scope")
			}
		}
		p.toggleAXQLMode()
		if p.queryHostPrev == nil {
			prev := p.captureViewSnapshot()
			p.queryHostPrev = &prev
		}
		p.queryHostKeys, l.queryHosts = matched, allowed
		l.rebuild()
		p.flash(fmt.Sprintf("AXQL: %d Hosts · Esc restores", len(keys)))
	default:
		return errors.New("result has no applicable identity")
	}
	p.clearVisual()
	p.recompute()
	p.pruneInvisibleMarks()
	return nil
}
