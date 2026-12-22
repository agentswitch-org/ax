package finder

import (
	"fmt"
	"maps"
	"slices"

	"github.com/agentswitch-org/ax/internal/mux"
)

func (l *locationSidebar) hasSelection() bool {
	return l.visualKey != "" || len(l.marks) != 0
}

func (l *locationSidebar) clearSelection() {
	l.visualKey, l.marks = "", nil
}

// Virtual rows share an empty mux address. They can anchor a range but
// are never themselves marked or expanded into child Targets.
func (r locationRow) anchorKey() string {
	switch {
	case r.sectionHeader != "":
		return r.groupKey
	case r.liveOnly:
		return "live"
	case r.unlocated:
		return "unlocated"
	default:
		return r.Key()
	}
}

// Keep the anchor and marks by mux address, not by position or display name.
// The cursor still filters Sessions independently of the marked Locations.
func (l *locationSidebar) selection() map[string]bool {
	if l.visualKey == "" {
		return l.marks
	}
	keys := map[string]bool{}
	maps.Copy(keys, l.marks)
	anchor := slices.IndexFunc(l.visible, func(r locationRow) bool { return r.anchorKey() == l.visualKey })
	if anchor < 0 {
		keys[l.visualKey] = true // missing rows must fail validation, not retarget the action
		return keys
	}
	cursor := l.index()
	for _, r := range l.visible[min(anchor, cursor) : max(anchor, cursor)+1] {
		if r.SessionID != "" {
			keys[r.Key()] = true
		}
	}
	return keys
}

func (l *locationSidebar) toggleVisual() {
	if l.visualKey != "" {
		l.marks, l.visualKey = l.selection(), ""
	} else if len(l.visible) > 0 {
		l.visualKey = l.selected.anchorKey()
	}
}

func (p *picker) toggleLocationMark() {
	l := &p.locations
	if len(l.visible) == 0 || l.selected.SessionID == "" {
		return
	}
	if l.visualKey != "" {
		l.toggleVisual()
	} else {
		if l.marks == nil {
			l.marks = map[string]bool{}
		}
		toggleKey(l.marks, l.selected.Key())
	}
	p.moveLocation(l.index() + 1)
}

func (l *locationSidebar) canForgetUnused() bool {
	return l.scope != "" && !l.remoteHost() && !l.hideClosed && !l.unavailable && l.query == "" && l.selected == (locationRow{}) && !l.hasSelection()
}

// A nil selection means the explicit All Locations cleanup. Use the full
// history, not the filtered Session list or just the most recent memberships.
func (l *locationSidebar) forgetKeys(records map[string]mux.LocationRecord, marked map[string]bool) map[string]bool {
	remove := map[string]bool{}
	keepParents := map[string]bool{}
	for key, r := range records {
		if r.SessionID == "" {
			continue
		}
		_, live := l.live[key]
		parent := r.Location
		parent.WindowID = ""
		if marked != nil {
			// As with single-row forget, a closed parent includes its Targets.
			if marked[key] || marked[parent.Key()] {
				if live {
					return nil
				}
				remove[key] = true
			}
		} else if live || len(r.Agents) != 0 || len(r.Latest) != 0 {
			keepParents[parent.Key()] = true
		} else {
			remove[key] = true
		}
	}
	for key := range keepParents {
		delete(remove, key)
	}
	return remove
}

func (p *picker) forgetLocations() {
	l := &p.locations
	if l.unavailable || l.scope == "" || l.hideClosed {
		p.notice = "Show closed Locations with a working mux connection to forget them"
		return
	}
	var marked map[string]bool
	includesParent := false
	if l.hasSelection() {
		marked = l.selection()
		found := 0
		for _, r := range l.visible {
			if marked[r.Key()] {
				if r.remote() || !r.closed {
					p.notice = "Selection includes a live Location; nothing forgotten"
					return
				}
				includesParent = includesParent || !r.IsTarget()
				found++
			}
		}
		if found == 0 || found != len(marked) {
			p.notice = "Locations changed; clear the selection and try again"
			return
		}
	} else if !l.canForgetUnused() {
		return
	}

	scope, before := l.scope, l.records
	remove := l.forgetKeys(before, marked)
	n := len(remove)
	if n == 0 {
		p.notice = "No unused closed Locations in this mux"
		return
	}
	msg := fmt.Sprintf("Forget %d closed Location%s from history?", n, plural(n))
	if marked == nil {
		msg = fmt.Sprintf("Forget %d unused closed Location%s in this mux?", n, plural(n))
	} else if includesParent {
		msg = fmt.Sprintf("Forget %d closed Location%s (including child Targets)?", n, plural(n))
	}
	if !p.askConfirm(msg) {
		return
	}
	// The confirmation can stay open while Targets reopen or another AX
	// records a Session. Recheck the exact set under the history write lock.
	if !p.refreshLocations() || l.scope != scope {
		p.notice = "Could not verify Locations; nothing forgotten"
		return
	}
	applied := false
	records, err := mux.EditLocationHistory(scope, func(records map[string]mux.LocationRecord) bool {
		if !maps.Equal(remove, l.forgetKeys(records, marked)) {
			return false
		}
		for key := range remove {
			old, current := before[key], records[key]
			if old.Location != current.Location || !slices.Equal(old.Agents, current.Agents) || !slices.Equal(old.Latest, current.Latest) {
				return false
			}
		}
		for key := range remove {
			delete(records, key)
		}
		applied = true
		return true
	})
	if err != nil {
		p.reportError("Forget Locations: ", err)
		return
	}
	if !applied {
		p.notice = "Locations changed; nothing forgotten. Review and try again"
		return
	}
	l.clearSelection()
	l.records = records
	l.rebuild()
	p.chooseLocation(l.selected)
	p.notice = fmt.Sprintf("Forgot %d closed Location%s", n, plural(n))
}
