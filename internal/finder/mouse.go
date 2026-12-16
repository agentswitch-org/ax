package finder

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

type mouseAction uint8

const (
	mouseDown mouseAction = iota
	mouseUp
	mouseDrag
	mouseWheel
	mouseHover // motion with no button held (SGR 35)
)

type mouseEvent struct {
	x, y   int
	button int
	mods   int
	action mouseAction
}

func emitMouse(out chan<- ev, stop <-chan struct{}, code, x, y int, released bool) bool {
	if code < 0 || code > 127 || x < 0 || y < 0 || x > 65535 || y > 65535 {
		return true
	}
	m := mouseEvent{x: x, y: y, button: code & 3, mods: code & 28}
	switch {
	case code&64 != 0:
		if released {
			return true
		}
		m.action = mouseWheel
	case !released && code&35 == 35:
		m.action = mouseHover
	case released || code&3 == 3:
		m.action = mouseUp
	case code&32 != 0:
		m.action = mouseDrag
	}
	return sendEv(out, stop, ev{t: evMouse, m: m})
}

type mouseGesture struct {
	geometry    paneGeometry
	target      string
	x, y        int
	row         rowRef
	index       int
	previewTop  int
	column      string
	width       int
	event       ev
	dragged     bool
	wasSelected bool
	scope       string
	drop        locationRow
	dropTop     int
}

func (p *picker) mouseEnabled() bool { return p.Config.Mouse == nil || *p.Config.Mouse }

func (p *picker) cancelMouse() {
	if (p.gesture.target == "divider" || p.gesture.target == "locations-divider") && p.gesture.dragged {
		p.saveCurrentPrefs()
	} else if p.gesture.target == "column" && p.gesture.dragged {
		p.resizeColumn(0)
	} else if p.gesture.target == "list" && p.gesture.dragged {
		p.clearVisual()
	}
	p.gesture = mouseGesture{}
	p.lastClickKey = ""
}

// Scrolling during a move must not change the Location filtering Sessions.
func (p *picker) locationTop() int {
	if p.gesture.target == "move" {
		return p.gesture.dropTop
	}
	return p.locations.top
}

func (p *picker) locationAt(m mouseEvent, g paneGeometry) (locationRow, bool) {
	l := &p.locations
	first := l.firstRowY()
	i := p.locationTop() + m.y - first
	if m.x < 0 || m.x >= g.header.x-1 || m.y < first || m.y >= p.sc.rows || i < 0 || i >= len(l.visible) {
		return locationRow{}, false
	}
	return l.visible[i], true
}

func (p *picker) handleMouse(m mouseEvent) bool {
	if p.sc == nil || !p.mouseEnabled() || m.action == mouseHover {
		return false
	}
	g := p.geometry()
	if g.header.x > 0 && m.x == g.header.x-1 && m.y > 0 && m.y < p.sc.rows && m.action == mouseDown && m.button == 0 {
		keepClick := p.lastClickKey == "loc-divider"
		prevTime := p.lastClickTime
		p.cancelMouse()
		if keepClick {
			p.lastClickKey, p.lastClickTime = "loc-divider", prevTime
		}
		p.gesture = mouseGesture{target: "locations-divider", geometry: g, x: m.x}
		return false
	}
	if g.header.x > 0 && m.x < g.header.x && m.y > 0 && p.gesture.target == "" {
		if p.mode != mNormal {
			return false
		}
		l := &p.locations
		if m.action == mouseDown && m.button == 0 || (m.action == mouseWheel && m.button < 2) {
			l.focused, p.previewFocused = true, false
			if m.action == mouseWheel {
				i := l.index() + 1
				if m.button == 0 {
					i -= 2
				}
				p.moveLocation(i)
			} else if m.y == 1 {
				if p.locGroupAt(m.x, g.header.x-1) {
					p.cycleLocationGroup()
				} else {
					l.clearSelection()
					l.typing = true
					l.filterRows()
					p.recompute()
				}
			} else if row, hit := p.locationAt(m, g); hit && row.sectionHeader == "" {
				p.chooseLocation(row)
			}
			p.lastClickKey = ""
		}
		return false
	}
	if m.action == mouseWheel && p.gesture.target == "move" && m.x < g.header.x-1 && m.button < 2 {
		height := max(1, p.sc.rows-p.locations.firstRowY())
		step := 2*m.button - 1
		p.gesture.dropTop = clamp(p.gesture.dropTop+step, 0, max(0, len(p.locations.visible)-height))
		m.action, m.button = mouseDrag, 0 // update the preview under the pointer
	}
	if m.action == mouseWheel {
		p.locations.focused, p.locations.typing = false, false
		p.cancelMouse()
		delta := 3
		if m.button == 0 || m.button == 2 {
			delta = -3
		}
		if g.preview.contains(m.x, m.y) {
			p.previewFocused = true
			if m.mods&4 != 0 || m.button >= 2 {
				p.previewLeft = clamp(p.previewLeft+delta*3, 0, p.previewMaxLeft())
			} else {
				p.scrollPreview(delta)
			}
		} else if g.list.contains(m.x, m.y) || g.header.contains(m.x, m.y) {
			p.previewFocused = false
			if m.mods&4 != 0 || m.button >= 2 {
				p.listLeft = clamp(p.listLeft+delta*3, 0, p.listMaxLeft())
			} else {
				p.move(delta)
			}
		}
		return false
	}
	if m.action == mouseDown {
		if p.gesture.target != "" {
			p.cancelMouse()
		}
		p.gesture = mouseGesture{}
		if m.button != 0 || m.x < 0 || m.y < 0 || m.x >= p.sc.cols || m.y >= p.sc.rows {
			p.lastClickKey = ""
			return false
		}
		p.notice = ""
		p.flashText = ""
		p.awaitingBind = false
		hint, onHint := p.hintAt(m.x, m.y)
		if !onHint {
			p.locations.focused, p.locations.typing = false, false
		}
		switch {
		case onHint:
			p.gesture = mouseGesture{target: "hint", event: hint}
		case m.y == 0 && !p.loading:
			p.previewFocused = false
			p.gesture = mouseGesture{target: p.navControlAt(m.x)}
		case g.toolbar.contains(m.x, m.y) && !p.loading:
			p.previewFocused = false
			p.gesture = mouseGesture{target: p.toolbarControlAt(m.x, g)}
		case g.divider.contains(m.x, m.y):
			p.gesture = mouseGesture{target: "divider"}
		case g.preview.contains(m.x, m.y):
			p.previewFocused = true
			p.gesture = mouseGesture{target: "preview", y: m.y, previewTop: p.previewTop, row: rowRef{sessionKey: p.previewKey}}
		case g.header.contains(m.x, m.y) && !p.loading:
			p.previewFocused = false
			if col := p.columnBoundaryAt(m.x); col >= 0 {
				p.selCol = col
				p.gesture = mouseGesture{target: "column", index: col, column: view.ColumnKey(p.Config, col), width: view.ColumnWidth(p.Config, col), x: m.x}
				break
			}
			col := view.ColumnAt(p.Config, m.x-g.header.x+p.listLeft-2)
			if col >= 0 {
				p.selCol = col
				p.gesture = mouseGesture{target: "header", index: col, x: m.x, y: m.y}
			}
		case g.list.contains(m.x, m.y) && !p.loading:
			p.pressListRow(m, g)
		}
		p.gesture.geometry = g
		if (p.gesture.target != "list" && p.gesture.target != "column") || m.mods != 0 {
			p.lastClickKey = ""
		}
		return false
	}
	gesture := p.gesture
	if gesture.target != "" && gesture.geometry != g {
		p.cancelMouse()
		return false
	}
	if gesture.target == "" || (m.button != 0 && m.button != 3) {
		return false
	}
	if m.action != mouseDrag && m.action != mouseUp {
		return false
	}
	switch gesture.target {
	case "column":
		if view.ColumnKey(p.Config, gesture.index) != gesture.column {
			p.gesture = mouseGesture{}
			return false
		}
		width := view.ClampColumnWidthFor(gesture.column, gesture.width+m.x-gesture.x)
		if width != view.ColumnWidth(p.Config, gesture.index) {
			if !p.gesture.dragged {
				p.Config.ColWidths = maps.Clone(p.Config.ColWidths)
				if p.Config.ColWidths == nil {
					p.Config.ColWidths = map[string]int{}
				}
			}
			p.gesture.dragged = true
			delete(p.expandedCols, gesture.column)
			p.Config.ColWidths[gesture.column] = width
		}
	case "locations-divider":
		if m.x != gesture.x || gesture.dragged {
			p.setSidebarWidth(m.x + 1)
			p.gesture.dragged = true
			p.gesture.geometry = p.geometry()
		}
	case "divider":
		if m.action == mouseDrag {
			p.gesture.dragged = true
			p.resizeDivider(m.x, m.y)
			p.gesture.geometry = p.geometry()
		}
	case "preview":
		if gesture.row.sessionKey != p.previewKey {
			p.cancelMouse()
			return false
		}
		p.scrollPreview(gesture.previewTop + gesture.y - m.y - p.previewTop)
	case "list", "move":
		if p.refAt(gesture.index) != gesture.row || gesture.scope != p.locations.scope {
			if gesture.target == "move" || m.x < g.header.x {
				p.notice = "Session list changed; drag again"
			}
			p.cancelMouse()
			return false
		}
		if gesture.target == "move" || m.x < g.header.x {
			p.dragToLocation(m, g)
			return false
		}
		if m.action == mouseDrag && m.y != gesture.y {
			p.gesture.dragged = true
			p.lastClickKey = ""
			if m.y < g.list.y {
				p.move(-1)
			} else if m.y >= g.list.y+g.list.h {
				p.move(1)
			} else {
				p.move(p.top + m.y - g.list.y - p.cursor)
			}
			p.visual = gesture.index
			p.visualKey = gesture.row.sessionKey
		}
	}
	if m.action != mouseUp {
		return false
	}
	gesture = p.gesture
	p.gesture = mouseGesture{}
	switch gesture.target {
	case "hint":
		if event, ok := p.hintAt(m.x, m.y); ok && event == gesture.event {
			return p.activateHint(event)
		}
	case "column":
		if gesture.dragged {
			p.resizeColumn(0)
			p.lastClickKey = ""
		} else {
			colClickKey := "col:" + gesture.column
			now := time.Now()
			if p.lastClickKey == colClickKey && now.Sub(p.lastClickTime) < 500*time.Millisecond {
				p.lastClickKey = ""
				p.selCol = gesture.index
				p.toggleColExpand()
			} else {
				p.lastClickKey, p.lastClickTime = colClickKey, now
			}
		}
	case "mux", "host", "needs_you":
		if m.y == 0 && p.navControlAt(m.x) == gesture.target {
			p.cycleNavControl(gesture.target)
		}
	case "state", "group":
		if g.toolbar.contains(m.x, m.y) && p.toolbarControlAt(m.x, g) == gesture.target {
			p.cycleNavControl(gesture.target)
		}
	case "locations-divider":
		if gesture.dragged {
			p.saveCurrentPrefs()
			p.lastClickKey = ""
		} else {
			now := time.Now()
			if p.lastClickKey == "loc-divider" && now.Sub(p.lastClickTime) < 500*time.Millisecond {
				p.lastClickKey = ""
				p.toggleLocationsFit()
			} else {
				p.lastClickKey, p.lastClickTime = "loc-divider", now
			}
		}
	case "divider":
		if gesture.dragged {
			p.saveCurrentPrefs()
		}
	case "header":
		if m.x == gesture.x && m.y == gesture.y {
			p.sortBy(gesture.index)
		}
	case "list":
		clear(p.marks)
		if gesture.dragged {
			p.toggleVisual()
			return false
		}
		dx := m.x - gesture.x
		if dx < 0 {
			dx = -dx
		}
		if dx > 2 || m.y != gesture.y || p.cursorRef() != gesture.row {
			p.lastClickKey = ""
			return false
		}
		if p.headerToggle() {
			p.lastClickKey = ""
			return false
		}
		s, ok := p.cur()
		if !ok {
			return false
		}
		key := session.Key(s)
		now := time.Now()
		if gesture.wasSelected || (key == p.lastClickKey && now.Sub(p.lastClickTime) < 500*time.Millisecond) {
			p.lastClickKey = ""
			return p.open()
		}
		p.lastClickKey, p.lastClickTime = key, now
	}
	return false
}

func (p *picker) pressListRow(m mouseEvent, g paneGeometry) {
	idx := p.top + m.y - g.list.y
	if idx >= len(p.matches) {
		return
	}
	row := p.refAt(idx)
	wasSelected := idx == p.cursor && p.cursorRef() == row && len(p.marks) == 0 && p.visual < 0
	p.previewFocused = false
	ctrl, shift := m.mods&16 != 0, m.mods&4 != 0
	if ctrl || shift {
		old := p.cursor
		p.move(idx - old)
		if ctrl {
			if group, ok := p.rowHeader(idx); ok {
				p.toggleGroupMarks(group)
			} else {
				toggleKey(p.marks, row.sessionKey)
			}
		} else {
			p.visual = old
			p.toggleVisual()
		}
		return
	}
	// Freeze the existing selection before changing its visual endpoint.
	// A plain click still clears it on release.
	if g.header.x > 0 && row.sessionKey != "" && (p.marks[row.sessionKey] || p.inVisual(idx)) {
		if p.visual >= 0 {
			p.toggleVisual()
		}
	} else {
		p.clearVisual()
		clear(p.marks)
	}
	p.move(idx - p.cursor)
	p.gesture = mouseGesture{target: "list", row: row, index: idx, x: m.x, y: m.y, wasSelected: wasSelected, scope: p.locations.scope}
}

func (p *picker) dropProblem(dest locationRow) string {
	switch {
	case p.OnPlace == nil:
		return moveUnsupported
	case p.locations.unavailable:
		return "Cannot move Sessions while Locations are unavailable"
	case dest.remote():
		return "Cannot drop on a peer host Location"
	case dest.closed:
		return "Cannot drop on a closed Location"
	case !dest.moveDestination():
		return "Drop on a live Target or " + mux.Controls(p.locations.backend()).ParentName
	}
	return ""
}

func (p *picker) dropHint() string {
	dest := p.gesture.drop
	if problem := p.dropProblem(dest); problem != "" {
		return problem
	}
	n := max(1, len(p.marks))
	if !dest.IsTarget() {
		return fmt.Sprintf("Move %d → separate Target%s in %s", n, plural(n), dest.label())
	}
	return fmt.Sprintf("Move %d → %s", n, dest.path())
}

func (p *picker) dragToLocation(m mouseEvent, g paneGeometry) {
	gesture := p.gesture
	if gesture.row.sessionKey == "" {
		p.cancelMouse()
		return
	}
	if gesture.target == "list" {
		// A diagonal drag may have crossed other Sessions. Discard only
		// that tentative range, not the marks present at mouse-down.
		p.clearVisual()
		p.move(gesture.index - p.cursor)
		p.lastClickKey = ""
		p.gesture.dropTop = p.locations.top
	}
	dest, hit := p.locationAt(m, g)
	if m.action == mouseDrag {
		p.gesture.target, p.gesture.drop, p.gesture.y = "move", dest, m.y
		if !hit {
			p.gesture.y = -1
		}
		return
	}
	p.gesture = mouseGesture{}
	if !hit {
		return
	}
	if problem := p.dropProblem(dest); problem != "" {
		p.notice = problem
		return
	}
	// A background update can replace the row under a stationary pointer.
	// Check the preview, then verify the exact address against fresh inventory.
	if gesture.target == "move" && gesture.y == m.y && gesture.drop != dest {
		p.notice = "Location changed; drop again"
		return
	}
	if !p.refreshLocations() {
		if !p.locations.unavailable {
			p.notice = "Cannot verify the destination"
		}
		return
	}
	if gesture.scope != p.locations.scope || !slices.Contains(p.locations.rows, dest) {
		p.notice = "Location changed; drop again"
		return
	}
	if !p.restoreCursorRef(gesture.row) {
		p.notice = "Session changed; drop again"
		return
	}
	p.fixScroll()
	picked := p.selection()
	if len(picked) != max(1, len(p.marks)) {
		p.notice = "Selection changed; drop again"
		return
	}
	p.placeSessions(picked, dest.Location)
}

func (p *picker) columnBoundaryAt(x int) int {
	edge := p.geometry().header.x + 2 - p.listLeft
	for col := 0; col < view.NumCols(p.Config); col++ {
		edge += view.ColumnWidth(p.Config, col)
		if x == edge {
			return col
		}
		edge++
	}
	return -1
}

func (p *picker) locGroupAt(x, sidebarW int) bool {
	l := &p.locations
	if l.typing || len(l.groupDims()) <= 1 {
		return false
	}
	filterW := view.Width(" /Filter")
	if l.query != "" {
		filterW = view.Width(" /" + l.query)
	}
	chip := "Grp:↻" + locGroupLabel(l.activeGroupBy())
	cw := view.Width(chip)
	right := sidebarW - 1
	if filterW+1+cw > right {
		return false
	}
	return x >= right-cw && x < right
}

func (p *picker) toolbarControlAt(x int, g paneGeometry) string {
	seg := view.StripANSI(p.sessionsToolbarSegment())
	if seg == "" || x < g.toolbar.x+2 || x >= g.toolbar.x+g.toolbar.w {
		return ""
	}
	rendered := view.StripANSI(p.sessionsToolbarLine(g.toolbar.w))
	if x-g.toolbar.x >= view.Width(rendered) {
		return ""
	}
	rel := x - (g.toolbar.x + 2)
	controls := []struct{ key, label string }{
		{"state", "State: ↻ " + p.stateLabel()},
		{"group", "Group: ↻ " + groupLabel(p.groupBy)},
	}
	for _, control := range controls {
		if at := strings.Index(seg, control.label); at >= 0 {
			left := view.Width(seg[:at])
			if rel >= left && rel < left+view.Width(control.label) {
				return control.key
			}
		}
	}
	return ""
}

func (p *picker) navControlAt(x int) string {
	body, _ := p.navbarParts()
	line := view.StripANSI(body)
	status := view.StripANSI(p.statusSegment())
	if status == "" || x < 0 || x >= view.Width(line) {
		return ""
	}
	var controls []struct{ key, label string }
	if hostSeg := view.StripANSI(p.hostControlSegment()); hostSeg != "" {
		controls = append(controls, struct{ key, label string }{"host", hostSeg})
	}
	if label := p.muxControlLabel(); label != "" {
		controls = append(controls, struct{ key, label string }{"mux", "Mux: ↻ " + label})
	}
	if n := p.attention; n > 0 {
		controls = append(controls, struct{ key, label string }{"needs_you", fmt.Sprintf("⚑ %d need%s you", n, singularS(n))})
	}
	if len(controls) == 0 {
		return ""
	}
	var anchor string
	switch {
	case strings.HasPrefix(status, "Host: "):
		anchor = "Host: "
	case strings.HasPrefix(status, "Mux: "):
		anchor = "Mux: "
	case strings.HasPrefix(status, "⚑ "):
		anchor = "⚑ "
	default:
		return ""
	}
	prefix, _, found := strings.Cut(line, anchor)
	if !found {
		return ""
	}
	x -= view.Width(prefix)
	if x < 0 {
		return ""
	}
	for _, control := range controls {
		if at := strings.Index(status, control.label); at >= 0 {
			left := view.Width(status[:at])
			if x >= left && x < left+view.Width(control.label) {
				return control.key
			}
		}
	}
	return ""
}

func (p *picker) cycleNavControl(control string) {
	switch control {
	case "mux":
		p.cycleMuxFilter()
		return
	case "host":
		p.cycleFilter(p.machineNames(), &p.hostFilter)
		if p.locations.hostFilter != p.hostFilter {
			p.locations.hostFilter = p.hostFilter
			p.locations.rebuild()
		}
		return
	case "needs_you":
		p.scope, p.archive = scopeNeedsYou, retention.ActiveOnly
	case "state":
		choices := p.sessionStates()
		index := 0
		for i, choice := range choices {
			if choice.scope == p.scope && choice.archive == p.archive {
				index = (i + 1) % len(choices)
				break
			}
		}
		p.scope, p.archive = choices[index].scope, choices[index].archive
	default:
		p.groupBy = cycleNext(p.groupByDims(), p.groupBy)
		p.collapsed = map[string]bool{}
		p.saveCurrentPrefs()
	}
	p.recompute()
}

func (p *picker) refAt(index int) rowRef {
	if g, ok := p.rowHeader(index); ok {
		return rowRef{headerKey: g.key}
	}
	if s, ok := p.rowSession(index); ok {
		return rowRef{sessionKey: session.Key(s)}
	}
	return rowRef{}
}
