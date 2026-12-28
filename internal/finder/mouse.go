package finder

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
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

type axqlRowRef struct {
	page       *service.AXQLResponse
	resultIdx  int
	pageIdx    int
	dataIdx    int
	displayIdx int
	grouped    bool
	rowKey     string
	sessionKey string
}

func (r axqlRowRef) clickKey() string {
	return fmt.Sprintf("axql:%p:%d:%d:%d:%d:%t:%d:%s:%s",
		r.page, r.resultIdx, r.pageIdx, r.displayIdx, r.dataIdx, r.grouped, len(r.rowKey), r.rowKey, r.sessionKey)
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
	moveRows    []session.Session
	axqlRow     axqlRowRef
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
	if p.handleLocationMouse(m, g) {
		return false
	}
	if m.action == mouseWheel && p.gesture.target == "move" && m.x < g.header.x-1 && m.button < 2 {
		height := max(1, p.sc.rows-p.locations.firstRowY())
		step := 2*m.button - 1
		p.gesture.dropTop = clamp(p.gesture.dropTop+step, 0, max(0, len(p.locations.visible)-height))
		m.action, m.button = mouseDrag, 0 // update the preview under the pointer
	}
	if m.action == mouseWheel {
		p.handleMouseWheel(m, g)
		return false
	}
	if m.action == mouseDown {
		p.handleMouseDown(m, g)
		return false
	}
	gesture := p.gesture
	if gesture.target != "" && gesture.geometry != g {
		p.cancelMouse()
		return false
	}
	if gesture.target == "" || (m.button != 0 && m.button != 3) || (m.action != mouseDrag && m.action != mouseUp) {
		return false
	}
	if p.updateMouseGesture(m, g) || m.action != mouseUp {
		return false
	}
	return p.finishMouseGesture(m, g)
}

func (p *picker) handleLocationMouse(m mouseEvent, g paneGeometry) bool {
	if g.header.x <= 0 || m.y <= 0 {
		return false
	}
	if m.x == g.header.x-1 && m.y < p.sc.rows && m.action == mouseDown && m.button == 0 {
		keepClick := p.lastClickKey == "loc-divider"
		prevTime := p.lastClickTime
		p.cancelMouse()
		if keepClick {
			p.lastClickKey, p.lastClickTime = "loc-divider", prevTime
		}
		p.gesture = mouseGesture{target: "locations-divider", geometry: g, x: m.x}
		return true
	}
	if m.x >= g.header.x || p.gesture.target != "" {
		return false
	}
	if p.mode != mNormal {
		return true
	}
	l := &p.locations
	if m.action == mouseDown && m.button == 0 || (m.action == mouseWheel && m.button < 2) {
		p.setAXQLFocus(false)
		l.focused, p.previewFocused = true, false
		if m.action == mouseWheel {
			i := l.index() + 1
			if m.button == 0 {
				i -= 2
			}
			p.moveLocation(i)
		} else if m.y == 1 {
			if p.locGroupAt(m.x, g.header.x-1) {
				p.gesture = mouseGesture{target: "loc-group", geometry: g}
			} else {
				l.clearSelection()
				l.typing = true
				l.filterRows()
				p.recompute()
			}
		} else if row, hit := p.locationAt(m, g); hit {
			if p.axqlResultsActive() && row.sectionHeader == "" {
				p.toggleAXQLMode()
				l.focused, p.previewFocused = true, false
			}
			p.chooseLocation(row)
			if row.sectionHeader != "" {
				p.toggleLocationFold()
			}
		}
		p.lastClickKey = ""
	}
	return true
}

func (p *picker) handleMouseWheel(m mouseEvent, g paneGeometry) {
	if p.axql.open && !p.axqlResultsActive() && !g.editor.contains(m.x, m.y) {
		return
	}
	p.locations.focused, p.locations.typing = false, false
	p.cancelMouse()
	delta := 3
	if m.button == 0 || m.button == 2 {
		delta = -3
	}
	if g.editor.h > 0 && g.editor.contains(m.x, m.y) {
		p.setAXQLFocus(true)
		if p.axql.nvim != nil {
			direction := "down"
			if delta < 0 {
				direction = "up"
			}
			p.nvimMouse("wheel", direction, m.y-g.editor.y-1, m.x-g.editor.x-1)
			return
		}
		step := 1
		if delta < 0 {
			step = -1
		}
		switch p.axql.ed.mode {
		case axqlModeVisual:
			// Never corrupt an active VISUAL selection on wheel scroll.
		case axqlModeNormal:
			p.axql.ed.moveNormal(func() { p.axql.ed.moveLine(step) })
		default:
			if !p.axql.ed.moveLine(step) {
				p.axql.ed.stepCompletion(step)
			}
		}
	} else if g.preview.h > 0 && g.preview.contains(m.x, m.y) {
		p.previewFocused = true
		p.setAXQLFocus(false)
		if m.mods&4 != 0 || m.button >= 2 {
			if p.axqlResultsActive() {
				p.panAXQLDetail(delta*3, g.preview.w-1)
			} else {
				p.previewLeft = clamp(p.previewLeft+delta*3, 0, p.previewMaxLeft())
			}
		} else {
			p.scrollPreview(delta)
		}
	} else if g.list.contains(m.x, m.y) || g.header.contains(m.x, m.y) {
		p.previewFocused = false
		p.setAXQLFocus(false)
		if m.mods&4 != 0 || m.button >= 2 {
			if p.axqlResultsActive() {
				if delta > 0 {
					p.axqlMotion(ev{t: evRight})
				} else {
					p.axqlMotion(ev{t: evLeft})
				}
			} else {
				p.gridPan(delta * 3)
			}
		} else {
			p.gridMove(delta)
		}
	}
}

func (p *picker) handleMouseDown(m mouseEvent, g paneGeometry) {
	if p.gesture.target != "" {
		p.cancelMouse()
	}
	p.gesture = mouseGesture{}
	if m.button != 0 || m.x < 0 || m.y < 0 || m.x >= p.sc.cols || m.y >= p.sc.rows {
		p.lastClickKey = ""
		return
	}
	if m.y == 0 && !p.loading && !p.awaitingBind && p.mode == mNormal && !p.locations.typing {
		if _, action := p.modeHeader(m.x); action != "" {
			p.gesture = mouseGesture{target: action, geometry: g}
			return
		}
	}
	if p.axql.open && !p.axqlResultsActive() && m.y >= g.toolbar.y {
		if _, ok := p.hintAt(m.x, m.y); !ok {
			return
		}
	}
	p.notice, p.rejection = "", ""
	p.flashText = ""
	p.awaitingBind = false
	hint, onHint := p.hintAt(m.x, m.y)
	if !onHint {
		p.locations.focused, p.locations.typing = false, false
		if p.axqlResultsActive() && p.axqlSelecting() {
			p.clearAXQLSelection()
			p.lastClickKey = ""
		}
	}
	switch {
	case onHint:
		p.gesture = mouseGesture{target: "hint", event: hint}
	case g.editor.h > 0 && g.editor.contains(m.x, m.y):
		p.axqlEditorClick(m, g)
	case m.y == 0 && !p.loading:
		p.previewFocused = false
		p.setAXQLFocus(false)
		if !p.axqlResultsActive() {
			p.gesture = mouseGesture{target: p.navControlAt(m.x)}
		}
	case g.toolbar.contains(m.x, m.y) && !p.loading:
		p.previewFocused = false
		p.setAXQLFocus(false)
		if !p.axqlResultsActive() {
			p.gesture = mouseGesture{target: p.toolbarControlAt(m.x, g)}
		}
	case g.divider.h > 0 && g.divider.contains(m.x, m.y):
		p.setAXQLFocus(false)
		p.gesture = mouseGesture{target: "divider"}
	case g.preview.h > 0 && g.preview.contains(m.x, m.y):
		p.previewFocused = true
		p.setAXQLFocus(false)
		p.gesture = mouseGesture{target: "preview", y: m.y, previewTop: p.previewTop, row: rowRef{sessionKey: p.previewKey}}
	case g.header.contains(m.x, m.y) && !p.loading:
		p.previewFocused = false
		p.setAXQLFocus(false)
		if p.axqlResultsActive() {
			break
		}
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
		p.setAXQLFocus(false)
		if p.axqlResultsActive() {
			p.pressAXQLListRow(m, g)
		} else {
			p.pressListRow(m, g)
		}
	}
	p.gesture.geometry = g
	if (p.gesture.target != "list" && p.gesture.target != "axql-list" && p.gesture.target != "column") || m.mods != 0 {
		p.lastClickKey = ""
	}
}

func (p *picker) updateMouseGesture(m mouseEvent, g paneGeometry) bool {
	gesture := p.gesture
	switch gesture.target {
	case "column":
		if view.ColumnKey(p.Config, gesture.index) != gesture.column {
			p.gesture = mouseGesture{}
			return true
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
			return true
		}
		p.scrollPreview(gesture.previewTop + gesture.y - m.y - p.previewTop)
	case "axql-list":
		if m.action == mouseDrag {
			if _, ok := p.axqlGestureMatches(gesture, g, gesture.x, gesture.y); !ok {
				p.cancelMouse()
				return true
			}
			dx := m.x - gesture.x
			if dx > 2 || dx < -2 || m.y != gesture.y || !g.list.contains(m.x, m.y) {
				p.gesture.dragged = true
				p.lastClickKey = ""
			}
		}
	case "list", "move":
		if p.refAt(gesture.index) != gesture.row || gesture.scope != p.locations.scope {
			if gesture.target == "move" || m.x < g.header.x {
				p.notice = "Session list changed; drag again"
			}
			p.cancelMouse()
			return true
		}
		if gesture.target == "move" || m.x < g.header.x {
			p.dragToLocation(m, g)
			return true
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
	return false
}

func (p *picker) consumeDoubleClick(key string) bool {
	now := time.Now()
	if p.lastClickKey == key && now.Sub(p.lastClickTime) < 500*time.Millisecond {
		p.lastClickKey = ""
		return true
	}
	p.lastClickKey, p.lastClickTime = key, now
	return false
}

func (p *picker) finishMouseGesture(m mouseEvent, g paneGeometry) bool {
	gesture := p.gesture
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
		} else if p.consumeDoubleClick("col:" + gesture.column) {
			p.selCol = gesture.index
			p.toggleColExpand()
		}
	case "mode-ax", "mode-axql", "clear-sessions", "clear-locations", "clear-hosts":
		if _, action := p.modeHeader(m.x); m.y == 0 && action == gesture.target {
			switch action {
			case "mode-ax", "mode-axql":
				if p.inAXQL() != (action == "mode-axql") {
					p.toggleAXQLMode()
				}
			default:
				p.clearQueryScope(action)
			}
		}
	case "mux", "host", "needs_you":
		if m.y == 0 && p.navControlAt(m.x) == gesture.target {
			return p.cycleNavControl(gesture.target)
		}
	case "state", "group", "panes", "axql":
		if g.toolbar.contains(m.x, m.y) && p.toolbarControlAt(m.x, g) == gesture.target {
			return p.cycleNavControl(gesture.target)
		}
	case "loc-group":
		if m.y == 1 && p.locGroupAt(m.x, g.header.x-1) {
			p.chooseLocationGroup()
		}
	case "locations-divider":
		if gesture.dragged {
			p.saveCurrentPrefs()
			p.lastClickKey = ""
		} else if p.consumeDoubleClick("loc-divider") {
			p.toggleLocationsFit()
		}
	case "divider":
		if gesture.dragged {
			p.saveCurrentPrefs()
		}
	case "header":
		if m.x == gesture.x && m.y == gesture.y {
			p.sortBy(gesture.index)
		}
	case "axql-list":
		dx := m.x - gesture.x
		if gesture.dragged || dx > 2 || dx < -2 || m.y != gesture.y {
			p.lastClickKey = ""
			return false
		}
		ag, ok := p.axqlGestureMatches(gesture, g, m.x, m.y)
		if !ok || !p.canOpenSelectedAXQLSession(ag.resp) {
			p.lastClickKey = ""
			return false
		}
		if p.consumeDoubleClick(gesture.axqlRow.clickKey()) {
			return p.openSelectedAXQLSession()
		}
	case "list":
		clear(p.marks)
		if gesture.dragged {
			p.toggleVisual()
			return false
		}
		if dx := m.x - gesture.x; dx > 2 || dx < -2 || m.y != gesture.y || p.cursorRef() != gesture.row {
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
		if gesture.wasSelected {
			p.lastClickKey = ""
			return p.open()
		}
		if p.consumeDoubleClick(key) {
			return p.open()
		}
	}
	return false
}

func (p *picker) axqlRowAt(ag axqlGrid, g paneGeometry, bannerH, x, y int) (axqlRowRef, bool) {
	rs := ag.rs
	resp := ag.resp
	fp := ag.fp
	if rs == nil || !fp.ready || len(resp.Rows) == 0 || rs.pageIdx < 0 || rs.pageIdx >= len(rs.pages) {
		return axqlRowRef{}, false
	}
	if !g.list.contains(x, y) || bannerH < 0 || g.list.h-bannerH <= 0 || y < g.list.y+bannerH {
		return axqlRowRef{}, false
	}
	displayIdx := ag.top() + (y - g.list.y - bannerH)
	if displayIdx < 0 || displayIdx >= ag.rowCount() {
		return axqlRowRef{}, false
	}
	dataIdx := displayIdx
	if fp.grouped {
		if displayIdx >= len(fp.display) || fp.display[displayIdx].isHeader {
			return axqlRowRef{}, false
		}
		dataIdx = fp.display[displayIdx].dataIdx
	}
	if dataIdx < 0 || dataIdx >= len(resp.Rows) || dataIdx >= len(fp.rendered) {
		return axqlRowRef{}, false
	}
	ref := axqlRowRef{
		page:       &rs.pages[rs.pageIdx],
		resultIdx:  p.axql.resultIdx,
		pageIdx:    rs.pageIdx,
		dataIdx:    dataIdx,
		displayIdx: displayIdx,
		grouped:    fp.grouped,
	}
	if dataIdx < len(resp.Keys) {
		ref.rowKey = resp.Keys[dataIdx]
	}
	if dataIdx < len(resp.SessionKeys) {
		ref.sessionKey = resp.SessionKeys[dataIdx]
	}
	return ref, true
}

func (p *picker) axqlGestureMatches(gesture mouseGesture, g paneGeometry, x, y int) (axqlGrid, bool) {
	if !p.axqlResultsActive() {
		return axqlGrid{}, false
	}
	ag, ok := p.activeGrid().(axqlGrid)
	if !ok || ag.rs == nil || ag.rs.rowCursor != gesture.index {
		return axqlGrid{}, false
	}
	bannerH := len(ag.bannerLines(g.list.w, g.list.h))
	ref, ok := p.axqlRowAt(ag, g, bannerH, x, y)
	if !ok || ref != gesture.axqlRow {
		return axqlGrid{}, false
	}
	return ag, true
}

func (p *picker) pressAXQLListRow(m mouseEvent, g paneGeometry) {
	ag, ok := p.activeGrid().(axqlGrid)
	if !ok || ag.rs == nil || len(ag.resp.Rows) == 0 || !ag.fp.ready {
		return
	}
	bannerH := len(ag.bannerLines(g.list.w, g.list.h))
	ref, hit := p.axqlRowAt(ag, g, bannerH, m.x, m.y)
	if !hit {
		return
	}
	p.previewFocused = false
	p.setAXQLFocus(false)
	if ref.dataIdx != ag.rs.rowCursor {
		p.axql.errText, p.axql.errHint, p.axql.notice = "", "", ""
	}
	ag.rs.rowCursor = ref.dataIdx
	x := m.x - g.list.x - 2 + ag.left()
	for col, start := range ag.fp.starts {
		if x >= start && x < start+ag.fp.widths[col] {
			ag.rs.colCursor = col
			break
		}
	}
	p.fixGridScroll(ag, max(g.list.h-bannerH, 1))
	p.syncAXQLPreview()
	p.gesture = mouseGesture{
		target:  "axql-list",
		index:   ref.dataIdx,
		x:       m.x,
		y:       m.y,
		axqlRow: ref,
	}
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
	if len(p.marks) > 0 {
		p.gesture.moveRows = p.selection()
	} else if s, ok := p.cur(); ok {
		p.gesture.moveRows = []session.Session{s}
	}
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
		controls := mux.Controls(p.locations.backend())
		child := locationChildLabel(controls)
		if controls.ParentName != "" && !strings.EqualFold(controls.ParentName, "location") {
			return "Drop on a live " + child + " or " + controls.ParentName
		}
		return "Drop on a live Location"
	}
	return ""
}

func (p *picker) dropHint() string {
	dest := p.gesture.drop
	if problem := p.dropProblem(dest); problem != "" {
		return problem
	}
	n := max(1, len(p.marks))
	if targets, problem := p.managedMoveTargets(p.gesture.moveRows); problem != "" {
		return problem
	} else if targets != nil {
		if targets[dest.Key()] != n {
			return noAttachedTarget
		}
		return fmt.Sprintf("Prefer %s for %d", dest.path(), n)
	}
	if !dest.IsTarget() {
		child := locationChildLabel(mux.Controls(p.locations.backend()))
		return fmt.Sprintf("Move %d → separate %s%s in %s", n, child, plural(n), dest.label())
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
	picked := gesture.moveRows
	if p.viewOnly(picked) {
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
	if slices.ContainsFunc(picked, func(s session.Session) bool { return s.NonAgent }) {
		p.flash("Not an agent Session")
		return
	}
	if len(picked) != max(1, len(p.marks)) {
		p.notice = "Selection changed; drop again"
		return
	}
	if targets, problem := p.managedMoveTargets(picked); problem != "" {
		p.notice = problem
		return
	} else if targets != nil && targets[dest.Key()] != len(picked) {
		p.notice = noAttachedTarget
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
	_, gChip, start, end := p.locations.toolbarGroupLayout(sidebarW - 1)
	return gChip != "" && x >= start && x < end
}

type controlSpan struct{ key, label string }

func matchControlSpan(plain string, x int, controls []controlSpan) string {
	for _, control := range controls {
		if hitLabeledSpan(plain, x, control.label) {
			return control.key
		}
	}
	return ""
}

func (p *picker) toolbarControlAt(x int, g paneGeometry) string {
	seg := view.StripANSI(p.sessionsToolbarSegment())
	if seg == "" || x < g.toolbar.x+2 || x >= g.toolbar.x+g.toolbar.w {
		return ""
	}
	if x-g.toolbar.x >= view.Width(view.StripANSI(p.sessionsToolbarLine(g.toolbar.w))) {
		return ""
	}
	stateCtrl := "State: ↻ " + p.stateLabel()
	if p.axqlFilter.active {
		stateCtrl = "State: (AXQL)"
	}
	controls := []controlSpan{
		{"state", stateCtrl},
		{"group", "Group: ↻ " + p.presetGroupLabel(p.groupBy)},
	}
	if p.hasNonAgentPanes() || p.hideNonAgentPanes || p.hasCustomPanesConfig() {
		controls = append(controls, controlSpan{"panes", p.panesToolbarLabel()})
	}
	if filtersSeg := view.StripANSI(p.filtersToolbarSegment()); filtersSeg != "" {
		controls = append(controls, controlSpan{"filters", filtersSeg})
	}
	if hidden := p.hiddenSubagentsLabel(); hidden != "" {
		controls = append(controls, controlSpan{"state", hidden})
	}
	if axqlSeg := view.StripANSI(p.axqlToolbarSegment()); axqlSeg != "" {
		controls = append(controls, controlSpan{"axql", axqlSeg})
	}
	return matchControlSpan(seg, x-(g.toolbar.x+2), controls)
}

func (p *picker) navControlAt(x int) string {
	body, _ := p.navbarParts()
	status := view.StripANSI(p.statusSegment())
	if status == "" || x < 0 || x >= view.Width(view.StripANSI(body)) {
		return ""
	}
	var controls []controlSpan
	if hostSeg := view.StripANSI(p.hostControlSegment()); hostSeg != "" {
		controls = append(controls, controlSpan{"host", hostSeg})
	}
	if label := p.muxControlLabel(); label != "" {
		controls = append(controls, controlSpan{"mux", "Client: ↻ " + label})
	}
	if n := p.attention; n > 0 {
		controls = append(controls, controlSpan{"needs_you", fmt.Sprintf("⚑ %d need%s you", n, singularS(n))})
	}
	if len(controls) == 0 {
		return ""
	}
	tabs, _ := p.modeHeader(-1)
	x -= view.Width(tabs) + view.Width(view.NavbarPrefix(p.modeName()))
	if x < 0 {
		return ""
	}
	return matchControlSpan(status, x, controls)
}

func (p *picker) cycleNavControl(control string) bool {
	switch control {
	case "mux":
		p.withSuspendedAXQLEditorModes(p.chooseMux)
	case "host":
		p.withSuspendedAXQLEditorModes(p.chooseHost)
	case "needs_you":
		exitingAXQL := p.axqlFilter.active
		if exitingAXQL {
			p.exitAXQLFilterPreserving("state")
		}
		p.activateNeedsYouState()
		p.recompute()
		if exitingAXQL {
			p.pruneInvisibleMarks()
		}
	case "state":
		p.withSuspendedAXQLEditorModes(p.chooseState)
	case "group":
		p.withSuspendedAXQLEditorModes(p.chooseGroupBy)
	case "panes":
		p.toggleNonAgentPanes()
	case "filters":
		p.openPresetMenu()
	case "axql":
		p.toggleAXQLMode()
		return false
	}
	return false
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
