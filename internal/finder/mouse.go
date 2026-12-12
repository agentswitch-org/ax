package finder

import (
	"maps"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

type mouseAction uint8

const (
	mouseDown mouseAction = iota
	mouseUp
	mouseDrag
	mouseWheel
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
	case released || code&3 == 3:
		m.action = mouseUp
	case code&32 != 0:
		m.action = mouseDrag
	}
	return sendEv(out, stop, ev{t: evMouse, m: m})
}

type mouseGesture struct {
	geometry   paneGeometry
	target     string
	x, y       int
	row        rowRef
	index      int
	previewTop int
	column     string
	width      int
	event      ev
	dragged    bool
}

func (p *picker) mouseEnabled() bool { return p.Config.Mouse == nil || *p.Config.Mouse }

func (p *picker) cancelMouse() {
	if p.gesture.target == "divider" || p.gesture.target == "locations-divider" && p.gesture.dragged {
		p.saveCurrentPrefs()
	} else if p.gesture.target == "column" && p.gesture.dragged {
		p.resizeColumn(0)
	}
	p.gesture = mouseGesture{}
	p.lastClickKey = ""
}

func (p *picker) handleMouse(m mouseEvent) bool {
	if p.sc == nil || !p.mouseEnabled() {
		return false
	}
	g := p.geometry()
	if g.header.x > 0 && m.x == g.header.x-1 && m.y > 0 && m.y < p.sc.rows && m.action == mouseDown && m.button == 0 {
		p.cancelMouse()
		p.gesture = mouseGesture{target: "locations-divider", geometry: g, x: m.x}
		return false
	}
	if g.header.x > 0 && m.x < g.header.x && m.y > 0 && p.gesture.target == "" {
		if p.mode != mNormal {
			return false
		}
		l := &p.locations
		if m.action == mouseDown && m.button == 0 || m.action == mouseWheel {
			l.focused, p.previewFocused = true, false
			i := l.top + m.y - l.firstRowY()
			if m.action == mouseWheel {
				i = l.index() + 1
				if m.button == 0 {
					i -= 2
				}
				i = clamp(i, 0, len(l.visible)-1)
			}
			if i >= 0 && i < len(l.visible) && (m.y >= l.firstRowY() || m.action == mouseWheel) {
				p.chooseLocation(l.visible[i])
			}
			p.lastClickKey = ""
		}
		return false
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
			idx := p.top + m.y - g.list.y
			if idx >= len(p.matches) {
				break
			}
			p.previewFocused = false
			old := p.cursor
			p.cursor = idx
			p.fixScroll()
			p.previewDirty = true
			p.gesture = mouseGesture{target: "list", row: p.cursorRef(), index: idx, x: m.x, y: m.y}
			if m.mods&16 != 0 {
				if s, ok := p.cur(); ok {
					key := session.Key(s)
					toggleKey(p.marks, key)
				} else if group, ok := p.rowHeader(idx); ok {
					p.toggleGroupMarks(group)
				}
				p.gesture = mouseGesture{}
			} else if m.mods&4 != 0 {
				p.visual = old
				p.toggleVisual()
				p.gesture = mouseGesture{}
			} else {
				p.clearVisual()
				p.marks = map[string]bool{}
			}
		}
		p.gesture.geometry = g
		if p.gesture.target != "list" || m.mods != 0 {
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
		width := clampColW(gesture.width + m.x - gesture.x)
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
		p.resizeDivider(m.x, m.y)
		p.gesture.geometry = p.geometry()
	case "preview":
		if gesture.row.sessionKey != p.previewKey {
			p.cancelMouse()
			return false
		}
		p.scrollPreview(gesture.previewTop + gesture.y - m.y - p.previewTop)
	case "list":
		if gesture.index >= len(p.matches) || p.refAt(gesture.index) != gesture.row {
			p.cancelMouse()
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
		}
	case "state", "group":
		if m.y == 0 && p.navControlAt(m.x) == gesture.target {
			p.cycleNavControl(gesture.target)
		}
	case "locations-divider":
		if gesture.dragged {
			p.saveCurrentPrefs()
		}
	case "divider":
		p.saveCurrentPrefs()
	case "header":
		if m.x == gesture.x && m.y == gesture.y {
			p.sortBy(gesture.index)
		}
	case "list":
		if gesture.dragged {
			p.toggleVisual()
			return false
		}
		if m.x != gesture.x || m.y != gesture.y || p.cursorRef() != gesture.row {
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
		if key == p.lastClickKey && now.Sub(p.lastClickTime) < 400*time.Millisecond {
			p.lastClickKey = ""
			return p.open()
		}
		p.lastClickKey, p.lastClickTime = key, now
	}
	return false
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

func (p *picker) navControlAt(x int) string {
	body, _ := p.navbarParts()
	line := view.StripANSI(body) // Target names are not controls.
	for _, control := range []struct{ key, label string }{
		{"state", "↻ " + view.Pad(p.stateLabel(), stateLabelWidth)}, {"group", "Group: ↻ " + view.Pad(view.Clip(groupLabel(p.groupBy), 9), 9)},
	} {
		if at := strings.Index(line, control.label); at >= 0 {
			left := view.Width(line[:at])
			if x >= left && x < left+view.Width(control.label) {
				return control.key
			}
		}
	}
	return ""
}

func (p *picker) cycleNavControl(control string) {
	if control == "state" {
		choices := p.sessionStates()
		index := 0
		for i, choice := range choices {
			if choice.scope == p.scope && choice.archive == p.archive {
				index = (i + 1) % len(choices)
				break
			}
		}
		p.scope, p.archive = choices[index].scope, choices[index].archive
	} else {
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
