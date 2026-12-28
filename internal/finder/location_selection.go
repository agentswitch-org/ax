package finder

import (
	"fmt"
	"maps"
	"slices"

	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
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
	case r.filterKey != "":
		return r.filterKey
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

// Dismissals are local to this picker. Keep the inventory intact for owner
// checks, including when a peer or unavailable mux can only be hidden.
type dismissedLocation struct {
	scope, host, key string
}

func (l *locationSidebar) selectedLocations() []locationRow {
	if !l.hasSelection() {
		if len(l.visible) == 0 || l.selected.SessionID == "" {
			return nil
		}
		return []locationRow{l.selected}
	}
	marked := l.selection()
	found := 0
	var rows []locationRow
	for _, r := range l.rows {
		if r.SessionID == "" || !marked[r.Key()] {
			continue
		}
		found++
		parent := r.Location
		parent.WindowID = ""
		if r.IsTarget() && marked[parent.Key()] {
			continue // closing the parent already closes this Target
		}
		rows = append(rows, r)
	}
	if found != len(marked) {
		return nil
	}
	return rows
}

func (p *picker) removeLocations(hideOnly bool) {
	l := &p.locations
	rows := l.selectedLocations()
	cleanup := !hideOnly && l.canForgetUnused()
	if len(rows) == 0 && !cleanup {
		if l.hasSelection() {
			p.notice = "Locations changed; clear the selection and try again"
		}
		return
	}
	var local []mux.Location
	var hidden []dismissedLocation
	for _, r := range rows {
		if !r.remote() {
			local = append(local, r.Location)
			continue
		}
		for k, rec := range l.remoteRecords {
			if r.host == rec.Host && r.includes(rec.Location) {
				hidden = append(hidden, dismissedLocation{l.scope, rec.Host, k})
			}
		}
	}
	plan := service.PlanLocationRemoval(p.Inventory, l.records, local, cleanup)
	n := 0
	for key := range plan.Keys() {
		hidden = append(hidden, dismissedLocation{l.scope, "", key})
		n++
	}
	if cleanup && n == 0 {
		p.notice = "No unused closed Locations for this Client"
		return
	}
	hideOnly = hideOnly || l.unavailable || !cleanup && len(local) == 0
	live := plan.LiveCount()
	var msg string
	switch {
	case cleanup:
		msg = fmt.Sprintf("Forget %d unused closed Location%s for this Client?", n, plural(n))
	case hideOnly:
		msg = "Hide selected Locations in this picker? Terminals stay open."
	case live != 0:
		msg = fmt.Sprintf("Close %d live Location%s including terminals and forget selected history?", live, plural(live))
		if len(rows) == 1 {
			msg = "Close " + rows[0].path() + " and its terminals?"
			if !rows[0].IsTarget() {
				msg = "Close all terminals and forget history under " + rows[0].path() + "?"
			}
		}
	case len(rows) == 1 && !l.hasSelection():
		msg = "Forget " + rows[0].path() + " from location history?"
	default:
		msg = fmt.Sprintf("Forget %d closed Location%s from history?", n, plural(n))
	}
	if !p.askConfirm(msg) {
		return
	}

	// Paint before any mux calls or history locks. Reject an older in-flight
	// refresh even if it finishes while the confirmation is open.
	index := l.index()
	if l.visualKey != "" {
		for i, row := range l.visible[:index] {
			if row.anchorKey() == l.visualKey {
				index = i
				break
			}
		}
	}
	p.notice = ""
	l.revision++
	l.clearSelection()
	if l.dismissed == nil {
		l.dismissed = make(map[dismissedLocation]bool)
	}
	for _, key := range hidden {
		l.dismissed[key] = true
	}
	l.rebuild()
	if len(l.visible) > 0 {
		p.chooseLocation(l.visible[min(index, len(l.visible)-1)])
	} else {
		p.chooseLocation(locationRow{})
	}
	p.paintRemoval()
	if hideOnly {
		p.notice = "Hidden in this picker; Ctrl-R restores"
		return
	}
	records, err := plan.Apply(p.Config, p.mx)
	if err != nil {
		p.reportError("Hidden here; nothing forgotten: ", err)
	} else {
		l.records = records
		l.rebuild()
		p.recompute()
	}
	if live != 0 {
		p.kickReindex()
	}
}
