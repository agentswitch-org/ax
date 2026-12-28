package finder

import (
	"fmt"
	"strings"

	"github.com/agentswitch-org/ax/internal/view"
)

// The editor and native grid keep their own models. Only the shared preview
// viewport and focus need saving when the grid changes owner.
type pickerFocus struct {
	locations, preview, stick bool
	top, left                 int
}

func (p *picker) captureFocus() pickerFocus {
	return pickerFocus{p.locations.focused, p.previewFocused, p.previewStick, p.previewTop, p.previewLeft}
}

func (p *picker) restoreFocus(f pickerFocus) {
	p.locations.focused = f.locations && p.sidebarWidth() > 0
	p.previewFocused = f.preview
	p.previewTop, p.previewLeft, p.previewStick = f.top, f.left, f.stick
}

type parkedAXQL struct {
	open, focused bool
	focus         pickerFocus
	results       []axqlResultSet
	index         int
}

func (p *picker) inAXQL() bool { return p.axql.open || p.axqlResultsActive() }

func (p *picker) enterAXQLMode() {
	if !p.inAXQL() {
		f := p.captureFocus()
		p.axql.native = &f
		p.axql.parked = nil
	}
}

func (p *picker) leaveAXQLMode() {
	if f := p.axql.native; f != nil {
		p.axql.native = nil
		// Never fetch a remote preview for the previous cursor while Apply
		// is still installing its new membership.
		if s, ok := p.cur(); ok && s.Host != "" {
			p.markPreviewDirty()
		} else {
			p.restoreNativePreviewAfterAXQL()
		}
		p.restoreFocus(*f)
	}
}

func (p *picker) toggleAXQLMode() {
	w := &p.axql
	if w.inFlight || w.ed.inPaste || p.inNonEditorPaste || p.awaitingBind || p.locations.typing || p.mode != mNormal {
		return
	}
	p.stopHold()
	p.cancelMouse()
	if p.inAXQL() {
		p.stopNvim()
		p.syncAXQLDraft()
		p.persistAXQLDraft()
		for i := range w.results {
			rs := &w.results[i]
			if rs.pendingToken != "" {
				w.notice = "Confirmation canceled · run the statement again to preview"
				for j := range rs.pages {
					rs.pages[j].Confirm = ""
					rs.pages[j].RequiresConfirm = false
				}
			}
		}
		w.invalidatePendingOnEdit()
		p.clearAXQLSelection()
		w.detail = axqlDetailCursor{}
		w.parked = &parkedAXQL{w.open, w.focused, p.captureFocus(), w.results, w.resultIdx}
		w.results, w.resultIdx, w.open = nil, 0, false
		p.setAXQLFocus(false)
		p.leaveAXQLMode()
		return
	}
	parked := w.parked
	if parked == nil {
		p.openAXQLEditor(true)
		return
	}
	p.enterAXQLMode()
	w.open, w.results, w.resultIdx = parked.open, parked.results, parked.index
	if p.axqlFilter.active && p.axqlFilter.refreshErr != "" {
		w.notice = "Last refresh failed: " + p.axqlFilter.refreshErr
	}
	p.setAXQLFocus(parked.focused)
	if w.open {
		p.startNativeWorksheet()
	}
	if p.axqlResultsActive() {
		p.syncAXQLPreview()
	}
	p.restoreFocus(parked.focus)
}

// Render and hit-test the same prefix, before the variable-width version,
// status and origin. A narrow terminal gets compact, still clickable counts.
func (p *picker) modeHeader(hit int) (string, string) {
	if p.AXQL == nil && !p.inAXQL() && !p.hasQueryScope() {
		return "", ""
	}
	var line strings.Builder
	x, target := 0, ""
	add := func(text, action, style string) {
		end := x + view.Width(text)
		if hit >= x && hit < end && hit < p.sc.cols {
			target = action
		}
		line.WriteString(view.ANSI(style, text))
		x = end
	}
	ax, sql := "1;7;36", "2"
	if p.inAXQL() {
		ax, sql = sql, ax
	}
	add(" AX ", "mode-ax", ax)
	add("|", "", "2")
	add(" AXQL ", "mode-axql", sql)
	if !p.inAXQL() && p.hasQueryScope() {
		for _, slot := range []struct {
			name, key string
			count     int
			active    bool
		}{
			{"Sessions", "sessions", len(p.axqlFilter.keys), p.axqlFilter.active},
			{"Locations", "locations", len(p.locations.queryLocations), p.locations.queryLocations != nil},
			{"Hosts", "hosts", len(p.queryHostKeys), p.queryHostKeys != nil},
		} {
			if !slot.active {
				continue
			}
			name := slot.name
			if p.sc.cols < 72 {
				name = name[:1]
			}
			add(fmt.Sprintf(" %s:%d×", name, slot.count), "clear-"+slot.key, "1;36")
		}
	}
	return line.String(), target
}
