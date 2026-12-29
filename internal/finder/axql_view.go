package finder

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/clipboard"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/queryfile"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/view"
)

type axqlErrWriter struct{ err error }

func (w axqlErrWriter) Write([]byte) (int, error) { return 0, w.err }

// Inline bracketed paste handling: absorb every character & newline safely
// without redrawing per byte, executing queries, firing shortcuts, or silently
// truncating oversize pastes.
func (p *picker) startAXQLPaste() {
	w := &p.axql
	p.setAXQLFocus(true)
	if w.nvim == nil && w.terminal == nil {
		w.ed.enterInsert()
	}
	w.ed.inPaste, w.ed.lastCR = true, false
	w.paste, w.pasteOverflow, w.notice = nil, false, ""
}

func (p *picker) handleAXQLPasteEvent(e ev) {
	w := &p.axql
	lastCR := w.ed.lastCR
	w.ed.lastCR = e.t == evEnter
	if e.t == evPasteEnd {
		w.ed.inPaste = false
		data, overflow := w.paste, w.pasteOverflow
		w.paste, w.pasteOverflow = nil, false
		if w.nvim != nil {
			select {
			case <-w.nvim.done:
				p.handleNvimUpdate()
				return
			default:
			}
		}
		if t := w.terminal; t != nil {
			select {
			case <-t.done:
				return
			default:
			}
			switch {
			case overflow:
				w.notice = "Paste rejected: exceeds 8192 bytes"
			case !t.bracketed && t.name != "nano":
				// Unbracketed text in vi Normal mode would execute commands.
				w.notice = "Paste unavailable; enable bracketed paste or use builtin"
			case len(data) > 0:
				text := string(data)
				if !t.bracketed {
					// Pico treats LF as Ctrl-J (justify), not Enter.
					text = strings.ReplaceAll(text, "\n", "\r")
				}
				t.vt.Paste(text)
			}
			return
		}
		if !overflow && len(data) > 0 {
			if w.nvim != nil {
				p.nvimPaste(string(data))
				return
			}
			var inserted bool
			inserted, overflow = w.ed.insertString(string(data))
			if inserted {
				w.invalidatePendingOnEdit()
				p.syncAXQLDraft()
			}
		}
		if overflow {
			w.errText = fmt.Sprintf("Paste rejected: exceeds maximum query size of %d bytes", w.ed.maxBytes())
			w.errHint = ""
		}
		return
	}
	if w.pasteOverflow {
		return
	}
	switch e.t {
	case evEnter:
		w.paste = append(w.paste, '\n')
	case evCtrl:
		if e.r == 'j' && !lastCR {
			w.paste = append(w.paste, '\n')
		}
	case evTab:
		w.paste = append(w.paste, ' ', ' ')
	case evRune:
		if !isUnsafeTerminalRune(e.r) {
			w.paste = utf8.AppendRune(w.paste, e.r)
		}
	}
	w.pasteOverflow = len(w.paste) > w.ed.maxBytes()
}

func (p *picker) dispatchAXQLControl(act rune) bool {
	if act == 'b' || act == 'B' {
		if !p.axql.focused && p.axqlResultsActive() {
			if act == 'B' {
				p.axqlMotion(ev{t: evEsc})
			} else if p.axqlSelecting() || p.previewFocused {
				p.axqlMotion(ev{t: evRune, r: 'y'})
			}
		}
		return false
	}
	if p.axql.nvim != nil && p.axql.focused {
		p.nvimControl(act)
		return false
	}
	if act == 'E' {
		return p.editAXQLExternally()
	}
	p.axql.notice = ""
	switch act {
	case 'r':
		if !p.axql.focused && p.axqlResultsActive() {
			p.refreshActiveAXQLResult()
		} else {
			p.runAXQLQuery()
		}
	case 'e', 'i':
		p.openAXQLEditor(true)
	case 'H':
		p.toggleAXQLEditor()
	case ';':
		p.toggleAXQLMode()
	case 'v':
		p.axql.open = true
		p.setAXQLFocus(true)
		if p.axql.ed.mode == axqlModeInsert {
			p.axql.ed.enterNormal()
		} else if len(p.axql.ed.text) > 0 {
			p.axql.ed.enterVisual()
		}
	case 'X':
		p.axql.notice = ""
		p.clearAXQLCopyError()
		p.axql.ed.enterNormal()
	case 'Y':
		p.yankAXQLVisualSelection()
	case 'd':
		if p.axql.ed.deleteSelection() {
			p.axql.invalidatePendingOnEdit()
			p.syncAXQLDraft()
		}
	case 'C':
		if p.axql.ed.changeSelection() {
			p.axql.invalidatePendingOnEdit()
			p.syncAXQLDraft()
		}
	case 'j':
		if p.axql.ed.mode != axqlModeInsert {
			if ok, over := p.axql.ed.openLineBelow(); ok {
				p.axql.invalidatePendingOnEdit()
				p.syncAXQLDraft()
			} else if over {
				p.axql.errText = fmt.Sprintf("Query exceeds maximum size of %d bytes", p.axql.ed.maxBytes())
			}
		} else if ok, over := p.axql.ed.insertString("\n"); ok {
			p.axql.invalidatePendingOnEdit()
			p.syncAXQLDraft()
		} else if over {
			p.axql.errText = fmt.Sprintf("Query exceeds maximum size of %d bytes", p.axql.ed.maxBytes())
		}
	case 't':
		if accepted, over := p.axql.ed.acceptCompletion(); accepted {
			p.axql.invalidatePendingOnEdit()
			p.syncAXQLDraft()
		} else if over {
			p.axql.errText = fmt.Sprintf("Query exceeds maximum size of %d bytes", p.axql.ed.maxBytes())
		}
	case 'x':
		p.axql.ed.stepCompletion(1)
	case 'a':
		p.applyAXQLFilterFromResults()
	case 'O':
		return p.openSelectedAXQLSession()
	case 'y':
		p.confirmAXQLUpdate()
	case 'n':
		p.nextAXQLPage()
	case 'p':
		p.prevAXQLPage()
	case '}':
		p.nextAXQLResult()
	case '{':
		p.prevAXQLResult()
	case 'f':
		if rs := p.axql.activeResult(); rs != nil && rs.named != nil {
			p.openAXQLResultsMenu()
		}
	case 'o':
		p.loadSavedAXQLQuery()
	case 's':
		p.saveCurrentAXQLQuery()
	case 'c':
		if p.clearAXQLFilter() {
			p.axql.notice = "Active AXQL filter cleared — previous picker state restored"
		} else if p.clearNamedViewRefinements() {
			p.axql.notice = "View filters and grouping cleared"
		}
	case '|':
		p.toggleLayout()
	case 'q':
		if p.axql.focused && p.axqlResultsActive() {
			p.setAXQLFocus(false)
		} else if p.axqlResultsActive() {
			p.dismissAXQLResults()
		} else {
			p.closeAXQLEditor()
		}
	}
	return false
}

func (p *picker) handleAXQLEditorKey(e ev) bool {
	if p.axql.nvim != nil {
		p.nvimInput(e)
		return false
	}
	if e.t == evCtrl && e.r == 'x' {
		return p.editAXQLExternally()
	}
	p.axql.notice = ""
	switch p.axql.ed.mode {
	case axqlModeNormal, axqlModeVisual:
		return p.handleAXQLEditorNormalOrVisualKey(e)
	default:
		return p.handleAXQLEditorInsertKey(e)
	}
}

func (p *picker) handleAXQLEditorInsertKey(e ev) bool {
	switch e.t {
	case evEsc:
		p.axql.ed.enterNormal()
		return false
	case evShiftEnter:
		p.runAXQLQuery()
	case evEnter:
		if ok, over := p.axql.ed.insertString("\n"); ok {
			p.axql.invalidatePendingOnEdit()
			p.syncAXQLDraft()
		} else if over {
			p.axql.errText = fmt.Sprintf("Query exceeds maximum size of %d bytes", p.axql.ed.maxBytes())
		}
	case evTab:
		accepted, over := p.axql.ed.acceptCompletion()
		if over {
			p.axql.errText = fmt.Sprintf("Query exceeds maximum size of %d bytes", p.axql.ed.maxBytes())
		} else if accepted {
			p.axql.invalidatePendingOnEdit()
			p.syncAXQLDraft()
		} else if p.axqlResultsActive() {
			p.setAXQLFocus(false)
		}
	case evBack:
		if p.axql.ed.deleteBefore() {
			p.axql.invalidatePendingOnEdit()
			p.syncAXQLDraft()
		}
	case evDelete:
		if p.axql.ed.deleteAt() {
			p.axql.invalidatePendingOnEdit()
			p.syncAXQLDraft()
		}
	case evLeft:
		p.axql.ed.moveLeft()
	case evRight:
		p.axql.ed.moveRight()
	case evHome:
		p.axql.ed.moveHome()
	case evEnd:
		p.axql.ed.moveEnd()
	case evUp:
		if p.axql.ed.isMultiline() {
			p.axql.ed.moveLine(-1)
		} else {
			p.axql.ed.stepCompletion(-1)
		}
	case evDown:
		if p.axql.ed.isMultiline() {
			p.axql.ed.moveLine(1)
		} else {
			p.axql.ed.stepCompletion(1)
		}
	case evCtrl:
		switch e.r {
		case 'j':
			if ok, over := p.axql.ed.insertString("\n"); ok {
				p.axql.invalidatePendingOnEdit()
				p.syncAXQLDraft()
			} else if over {
				p.axql.errText = fmt.Sprintf("Query exceeds maximum size of %d bytes", p.axql.ed.maxBytes())
			}
		case 'r':
			p.runAXQLQuery()
		case 'n':
			p.axql.ed.stepCompletion(1)
		case 'p':
			p.axql.ed.stepCompletion(-1)
		case 'a':
			p.axql.ed.moveHome()
		case 'e':
			p.axql.ed.moveEnd()
		case 'h':
			if p.axql.ed.deleteBefore() {
				p.axql.invalidatePendingOnEdit()
				p.syncAXQLDraft()
			}
		case 'd':
			if p.axql.ed.deleteAt() {
				p.axql.invalidatePendingOnEdit()
				p.syncAXQLDraft()
			}
		case 'w':
			if p.axql.ed.deleteWordBefore() {
				p.axql.invalidatePendingOnEdit()
				p.syncAXQLDraft()
			}
		case 'u':
			if p.axql.ed.deleteToLineStartOrClear() {
				p.axql.invalidatePendingOnEdit()
				p.syncAXQLDraft()
			}
		case 'k':
			if p.axql.ed.deleteToLineEnd() {
				p.axql.invalidatePendingOnEdit()
				p.syncAXQLDraft()
			}
		case 'o':
			p.loadSavedAXQLQuery()
		case 's':
			p.saveCurrentAXQLQuery()
		case 'l':
			if p.clearAXQLFilter() {
				p.axql.notice = "Active AXQL filter cleared — previous picker state restored"
			}
		}
	case evRune:
		if ok, over := p.axql.ed.insertRune(e.r); ok {
			p.axql.invalidatePendingOnEdit()
			p.syncAXQLDraft()
		} else if over {
			p.axql.errText = fmt.Sprintf("Query exceeds maximum size of %d bytes", p.axql.ed.maxBytes())
		}
	}
	return false
}

func (p *picker) clearAXQLCopyError() {
	if strings.HasPrefix(p.axql.errText, "Copy failed:") {
		p.axql.errText = ""
		p.axql.errHint = ""
	}
}

func (p *picker) yankAXQLVisualSelection() {
	text, ok := p.axql.ed.selectedText()
	if !ok || text == "" {
		p.axql.notice = "Nothing selected to yank — press v or V to select"
		return
	}
	p.copyAXQLText(text)
}

func (p *picker) copyAXQLText(text string) {
	var out io.Writer = axqlErrWriter{err: errors.New("terminal clipboard output unavailable")}
	if p.sc != nil && p.sc.out != nil {
		out = p.sc.out
	}
	if err := clipboard.Copy(text, out); err != nil {
		p.axql.errText = "Copy failed: " + sanitizeAXQLDisplay(err.Error())
		p.axql.errHint = ""
		p.axql.ed.errSpan = nil
		p.axql.notice = ""
		return
	}
	p.clearAXQLCopyError()
	if p.axql.focused {
		p.axql.ed.enterNormal()
	} else {
		p.clearAXQLSelection()
	}
	runes := utf8.RuneCountInString(text)
	lines := strings.Count(text, "\n") + 1
	if lines > 1 {
		p.axql.notice = fmt.Sprintf("Yanked %d lines (%d char%s) to clipboard", lines, runes, plural(runes))
	} else {
		p.axql.notice = fmt.Sprintf("Yanked %d char%s to clipboard", runes, plural(runes))
	}
}

func (p *picker) handleAXQLEditorNormalOrVisualKey(e ev) bool {
	ed := &p.axql.ed
	isVisual := ed.mode == axqlModeVisual
	toggleIfFree := func() {
		if !isVisual && p.km.Lookup(evToKey(e)) == keys.Query {
			p.toggleAXQLMode()
		}
	}
	move := p.axql.ed.moveNormal
	if isVisual {
		move = p.axql.ed.moveVisual
	}
	switch e.t {
	case evEsc:
		if isVisual {
			// Esc during active Visual selection clears selection and returns
			// to actual NORMAL mode in one key, retaining text and caret.
			p.clearAXQLCopyError()
			p.axql.ed.enterNormal()
			return false
		}
		// Esc from NORMAL with no selection returns focus to active results
		// (keeping the inline editor visible) or closes the editor back to Sessions.
		p.syncAXQLDraft()
		if p.axqlResultsActive() {
			p.persistAXQLDraft()
			p.setAXQLFocus(false)
		} else {
			p.closeAXQLEditor()
		}
		return false
	case evShiftEnter:
		p.runAXQLQuery()
	case evEnter:
		// Keep Enter as newline (not run) in editor modes.
		if ok, over := p.axql.ed.openLineBelow(); ok {
			p.axql.invalidatePendingOnEdit()
			p.syncAXQLDraft()
		} else if over {
			p.axql.errText = fmt.Sprintf("Query exceeds maximum size of %d bytes", p.axql.ed.maxBytes())
		}
	case evTab:
		if p.axqlResultsActive() {
			p.setAXQLFocus(false)
		} else if accepted, over := p.axql.ed.acceptCompletion(); over {
			p.axql.errText = fmt.Sprintf("Query exceeds maximum size of %d bytes", p.axql.ed.maxBytes())
		} else if accepted {
			p.axql.invalidatePendingOnEdit()
			p.syncAXQLDraft()
		}
	case evLeft:
		move(p.axql.ed.moveLeft)
	case evRight:
		move(p.axql.ed.moveRightVisual)
	case evUp:
		move(func() { p.axql.ed.moveLine(-1) })
	case evDown:
		move(func() { p.axql.ed.moveLine(1) })
	case evHome:
		move(p.axql.ed.moveHome)
	case evEnd:
		move(p.axql.ed.moveEndVisual)
	case evBack, evDelete:
		if p.axql.ed.deleteSelection() {
			p.axql.invalidatePendingOnEdit()
			p.syncAXQLDraft()
		}
	case evCtrl:
		switch e.r {
		case 'r':
			p.runAXQLQuery()
		case 'j':
			if ok, over := p.axql.ed.openLineBelow(); ok {
				p.axql.invalidatePendingOnEdit()
				p.syncAXQLDraft()
			} else if over {
				p.axql.errText = fmt.Sprintf("Query exceeds maximum size of %d bytes", p.axql.ed.maxBytes())
			}
		case 'n':
			p.axql.ed.stepCompletion(1)
		case 'p':
			p.axql.ed.stepCompletion(-1)
		case 'a':
			move(p.axql.ed.moveHome)
		case 'e':
			move(p.axql.ed.moveEndVisual)
		case 'o':
			p.loadSavedAXQLQuery()
		case 's':
			p.saveCurrentAXQLQuery()
		case 'l':
			if p.clearAXQLFilter() {
				p.axql.notice = "Active AXQL filter cleared — previous picker state restored"
			}
		default:
			toggleIfFree()
		}
	case evRune:
		switch e.r {
		case 'J', 'K':
			if !isVisual {
				p.jumpAXQLPane(e.r)
			}
		case 'h':
			move(p.axql.ed.moveLeft)
		case 'l':
			move(p.axql.ed.moveRightVisual)
		case 'k':
			move(func() { p.axql.ed.moveLine(-1) })
		case 'j':
			move(func() { p.axql.ed.moveLine(1) })
		case '0':
			move(p.axql.ed.moveHome)
		case '^':
			move(p.axql.ed.moveFirstNonBlank)
		case '$':
			move(p.axql.ed.moveEndVisual)
		case 'g':
			move(p.axql.ed.moveBufferStart)
		case 'G':
			move(p.axql.ed.moveBufferEndVisual)
		case 'v':
			if isVisual {
				if p.axql.ed.visualLine {
					p.axql.ed.visualLine = false
				} else {
					p.clearAXQLCopyError()
					p.axql.ed.enterNormal()
				}
			} else if len(p.axql.ed.text) > 0 {
				p.axql.ed.enterVisual()
			}
		case 'V':
			if isVisual && p.axql.ed.visualLine {
				p.clearAXQLCopyError()
				p.axql.ed.enterNormal()
			} else if isVisual {
				p.axql.ed.visualLine = true
			} else {
				p.axql.ed.selectCurrentLine()
			}
		case 'i':
			if !isVisual && p.axql.returnEditor != "" {
				p.openAXQLEditor(true)
			} else {
				p.axql.ed.enterInsert()
			}
		case 'a':
			p.axql.ed.enterInsertAfter()
		case 'I':
			p.axql.ed.moveFirstNonBlank()
			p.axql.ed.enterInsert()
		case 'A':
			p.axql.ed.moveEnd()
			p.axql.ed.enterInsert()
		case 'o':
			if ok, over := p.axql.ed.openLineBelow(); ok {
				p.axql.invalidatePendingOnEdit()
				p.syncAXQLDraft()
			} else if over {
				p.axql.errText = fmt.Sprintf("Query exceeds maximum size of %d bytes", p.axql.ed.maxBytes())
			}
		case 'O':
			if ok, over := p.axql.ed.openLineAbove(); ok {
				p.axql.invalidatePendingOnEdit()
				p.syncAXQLDraft()
			} else if over {
				p.axql.errText = fmt.Sprintf("Query exceeds maximum size of %d bytes", p.axql.ed.maxBytes())
			}
		case 'y':
			p.yankAXQLVisualSelection()
		case 'd', 'x', 'c', 's':
			if !isVisual && e.r != 'x' {
				return false
			}
			edit := ed.deleteSelection
			if e.r == 'c' || e.r == 's' {
				edit = ed.changeSelection
			}
			if edit() {
				p.axql.invalidatePendingOnEdit()
				p.syncAXQLDraft()
			}
		default:
			toggleIfFree()
		}
	}
	return false
}

// handleAXQLResultsKey handles navigation and explicit AXQL result controls in
// the main grid without letting stale underlying native Session mutations fire.
func (p *picker) handleAXQLResultsKey(e ev) bool {
	rs := p.axql.activeResult()
	resp, ok := p.axql.currentResp()
	if e.t == evRune && (e.r == 'J' || e.r == 'K') {
		p.jumpAXQLPane(e.r)
		return false
	}
	if p.axqlSelecting() && (e.t == evEnter || e.t == evRune && e.r == 'a') {
		// Never interpret a visual operation as an open or apply.
		return false
	}
	if e.t == evRune && e.r == 'y' && (p.axqlSelecting() || p.previewFocused || rs != nil && rs.pendingToken != "") {
		p.axqlMotion(e)
		return false
	}

	// Support configurable non-conflicting workspace keys (mode, layout,
	// sidebar, preview scroll, help, quit) before explicit AXQL result bindings.
	if key := evToKey(e); key != "" {
		switch p.km.Lookup(key) {
		case keys.Query:
			if e.t != evRune || e.r != 'a' {
				p.toggleAXQLMode()
				return false
			}
		case keys.Filters:
			if rs != nil && rs.named != nil {
				p.openAXQLResultsMenu()
				return false
			}
		case keys.Layout:
			p.toggleLayout()
			return false
		case keys.Locations:
			p.toggleLocations()
			return false
		case keys.FocusLocations:
			p.focusLocations()
			return false
		case keys.Help:
			p.withSuspendedAXQLEditorModes(p.showHelp)
			return false
		case keys.PreviewDown:
			p.scrollPreview(1)
			return false
		case keys.PreviewUp:
			p.scrollPreview(-1)
			return false
		case keys.PreviewHalfDown, keys.PreviewHalfUp:
			delta, key := max(1, p.previewViewH()/2), 'd'
			if p.km.Lookup(evToKey(e)) == keys.PreviewHalfUp {
				delta, key = -delta, 'u'
			}
			if p.previewFocused {
				p.moveAXQLDetail(key)
			} else {
				p.scrollPreview(delta)
			}
			return false
		case keys.PreviewTop:
			p.previewTop, p.previewStick = 0, false
			return false
		case keys.PreviewBottom:
			p.previewTop, p.previewStick = p.previewMaxTop(), true
			return false
		}
	}

	if p.axqlMotion(e) {
		return false
	}
	switch e.t {
	case evEsc:
		p.dismissAXQLResults()
		return false
	case evEnter:
		if ok && rs != nil && !rs.isUpdate && !axqlResponseIsAggregated(resp, rs) && axql.HasSessionOwner(resp.Entity) {
			return p.openSelectedAXQLSession()
		}
	case evPgDn:
		p.nextAXQLPage()
	case evPgUp:
		p.prevAXQLPage()
	case evTab:
		p.openAXQLEditor(true)
	case evShiftEnter:
		p.refreshActiveAXQLResult()
	case evCtrl:
		switch e.r {
		case 'r':
			p.refreshActiveAXQLResult()
		case 'o':
			p.loadSavedAXQLQuery()
		case 's':
			p.saveCurrentAXQLQuery()
		case 'l':
			if p.clearAXQLFilter() {
				p.axql.notice = "Active AXQL filter cleared — previous picker state restored"
			}
		}
	case evRune:
		switch e.r {
		case 'q':
			p.dismissAXQLResults()
			return false
		case 'i', '/':
			p.openAXQLEditor(true)
		case 'e':
			p.toggleAXQLEditor()
		case ']', 'n':
			p.nextAXQLPage()
		case '[', 'p':
			p.prevAXQLPage()
		case '}':
			p.nextAXQLResult()
		case '{':
			p.prevAXQLResult()
		case 'r':
			p.refreshActiveAXQLResult()
		case 'a':
			p.applyAXQLFilterFromResults()
		case 'o':
			p.loadSavedAXQLQuery()
		case 's':
			p.saveCurrentAXQLQuery()
		case 'c':
			if p.clearAXQLFilter() {
				p.axql.notice = "Active AXQL filter cleared — previous picker state restored"
			} else if p.clearNamedViewRefinements() {
				p.axql.notice = "View filters and grouping cleared"
			}
		}
	}
	return false
}

// Inline top-third editor & toolbar rendering (responsive down to 40x12).

type axqlVisualRow struct {
	logicalIdx   int
	continuation bool
	byteStart    int
	byteEnd      int
	lineEnd      int
	isLastOfLine bool
	cellWidth    int
}

func wrapAXQLText(firstPrefix, contPrefix, text string, width int) []string {
	text = sanitizeAXQLDisplay(text)
	if width <= 0 {
		return nil
	}
	if text == "" {
		return []string{view.Clip(firstPrefix, width)}
	}
	words := strings.Fields(text)
	if len(words) == 0 {
		return []string{view.Clip(firstPrefix, width)}
	}

	var lines []string
	curPrefix := firstPrefix
	curAvail := max(1, width-view.Width(curPrefix))
	var cur strings.Builder
	curW := 0

	flush := func() {
		lines = append(lines, curPrefix+cur.String())
		cur.Reset()
		curW = 0
		curPrefix = contPrefix
		curAvail = max(1, width-view.Width(curPrefix))
	}

	for _, w := range words {
		ww := view.Width(w)
		if curW > 0 {
			if curW+1+ww <= curAvail {
				cur.WriteByte(' ')
				cur.WriteString(w)
				curW += 1 + ww
				continue
			}
			flush()
		}
		if ww <= curAvail {
			cur.WriteString(w)
			curW = ww
			continue
		}
		// Hard-break an overlong token cleanly by rune display width.
		for _, r := range w {
			s := string(r)
			rw := max(1, view.Width(s))
			if curW > 0 && curW+rw > curAvail {
				flush()
			}
			if rw > curAvail {
				s = view.Clip(s, curAvail)
				rw = view.Width(s)
			}
			cur.WriteString(s)
			curW += rw
		}
	}
	if curW > 0 || len(lines) == 0 {
		flush()
	}
	return lines
}

func (p *picker) axqlResultsBadge() string {
	rs := p.axql.activeResult()
	var badge string
	switch {
	case rs != nil && rs.isDelete && rs.appliedDone:
		badge = view.ANSI("1;32", "[DELETE APPLIED]")
	case rs != nil && rs.isDelete:
		badge = view.ANSI("1;33", "[DELETE PREVIEW]")
	case rs != nil && rs.isCreate && rs.appliedDone:
		badge = view.ANSI("1;32", "[CREATE APPLIED]")
	case rs != nil && rs.isCreate:
		badge = view.ANSI("1;33", "[CREATE PREVIEW]")
	case rs != nil && rs.isUpdate && rs.appliedDone:
		badge = view.ANSI("1;32", "[UPDATE APPLIED]")
	case rs != nil && rs.isUpdate && rs.partialApplied > 0:
		badge = view.ANSI("1;33", "[UPDATE PARTIAL]")
	case rs != nil && rs.isUpdate:
		badge = view.ANSI("1;33", "[UPDATE PREVIEW]")
	case rs != nil && rs.named != nil:
		badge = view.ANSI("1;36", "[VIEW: "+sanitizeAXQLDisplay(rs.named.label)+"]")
	default:
		badge = view.ANSI("1;36", "[RESULTS]")
	}
	if rs != nil && (len(p.axql.results) > 1 || rs.stmtTotal > 1) {
		total := max(len(p.axql.results), rs.stmtTotal)
		badge += " " + view.ANSI(axqlMutedStyle, fmt.Sprintf("%d/%d", p.axql.resultIdx+1, total))
	}
	return badge
}

func (p *picker) renderAXQLHeading(width int, scrollMeta string) string {
	inner := max(1, width-2)
	var badge string
	switch {
	case !p.axql.focused && p.axqlResultsActive():
		badge = p.axqlResultsBadge()
	case p.axql.terminal != nil:
		badge = view.ANSI("1;36", "[PTY]")
		if p.axql.notice != "" {
			badge = view.ANSI("1;33", sanitizeAXQLDisplay(p.axql.notice))
		}
	case p.axql.nvim != nil:
		badge = view.ANSI("1;36", p.axql.nvim.badge())
	case p.axql.ed.mode == axqlModeVisual:
		badge = view.ANSI("1;35", "[VISUAL]")
		if p.axql.ed.hasIntentionalSelection() {
			if selN := p.axql.ed.selectionRuneCount(); selN > 0 {
				badge += " " + view.ANSI(axqlMutedStyle, fmt.Sprintf("%d sel", selN))
			}
		}
	case p.axql.ed.mode == axqlModeNormal:
		badge = view.ANSI("1;36", "[NORMAL]")
	default:
		badge = view.ANSI("1;32", "[INSERT]")
	}
	provider := view.ANSI("1", p.axql.editorLabel())
	left := provider + "  " + badge
	if view.Width(left)+6 <= inner {
		left = view.ANSI("1", "AXQL") + "  " + left
	}
	leftW := view.Width(left)

	hostLabel := "All"
	if rs := p.axql.activeResult(); !p.axql.focused && rs != nil && rs.named != nil {
		if nh := sanitizeAXQLDisplay(strings.TrimSpace(rs.named.controls.host)); nh != "" {
			hostLabel = nh
		} else if rs.transcript {
			hostLabel = "local"
		}
	} else if hf := sanitizeAXQLDisplay(strings.TrimSpace(p.hostFilter)); hf != "" {
		hostLabel = hf
	} else if rs := p.axql.activeResult(); !p.axql.focused && rs != nil && rs.transcript {
		hostLabel = "local"
	}
	if rs := p.axql.activeResult(); !p.axql.focused && rs != nil && rs.isUpdate {
		if resp, ok := p.axql.currentResp(); ok && resp.Host != "" {
			hostLabel = strconv.Quote(resp.Host)
		}
	}
	rightParts := []string{"Host: " + hostLabel}
	if p.axql.savedName != "" {
		rightParts = append(rightParts, sanitizeAXQLDisplay(p.axql.savedName)+queryfile.Ext)
	}
	if p.axqlFilter.active {
		fLabel := fmt.Sprintf("filter:%d", len(p.axqlFilter.keyOrder))
		if p.axqlFilter.staleCount > 0 {
			fLabel += fmt.Sprintf("(%d stale)", p.axqlFilter.staleCount)
		}
		rightParts = append(rightParts, fLabel)
	}
	if scrollMeta != "" {
		rightParts = append(rightParts, scrollMeta)
	}

	room := inner - leftW - 2
	if room <= 0 {
		return " " + view.Clip(left, inner)
	}

	rightText := ""
	for _, part := range rightParts {
		cand := part
		if rightText != "" {
			cand = rightText + " · " + part
		}
		if view.Width(cand) <= room {
			rightText = cand
			continue
		}
		if rightText == "" {
			rightText = view.Clip(part, room)
		} else if rem := room - view.Width(rightText) - 3; rem >= 8 {
			rightText += " · " + view.Clip(part, rem)
		}
		break
	}
	if rightText == "" {
		return " " + view.Clip(left, inner)
	}
	right := view.ANSI(axqlMutedStyle, rightText)
	gap := max(1, inner-leftW-view.Width(right))
	return " " + left + strings.Repeat(" ", gap) + right
}

func (p *picker) renderAXQLErrorLines(inner int) []string {
	if p.axql.errText == "" {
		return nil
	}
	var out []string
	errWrapped := wrapAXQLText("Error: ", "  ", p.axql.errText, inner)
	for i, ln := range errWrapped {
		if i == 0 && strings.HasPrefix(ln, "Error: ") {
			out = append(out, view.ANSI("1;31", "Error: ")+view.ANSI("31", strings.TrimPrefix(ln, "Error: ")))
		} else {
			out = append(out, view.ANSI("31", ln))
		}
	}
	if p.axql.errHint != "" {
		hintWrapped := wrapAXQLText("Hint: ", "  ", p.axql.errHint, inner)
		for i, ln := range hintWrapped {
			if i == 0 && strings.HasPrefix(ln, "Hint: ") {
				out = append(out, view.ANSI("33", "Hint: ")+view.ANSI(axqlMutedStyle, strings.TrimPrefix(ln, "Hint: ")))
			} else {
				out = append(out, view.ANSI(axqlMutedStyle, ln))
			}
		}
	}
	return out
}

func axqlGutterDigits(lineCount, inner int) int {
	minDigits := 1
	if inner >= 44 {
		minDigits = 2
	}
	return max(minDigits, len(strconv.Itoa(max(1, lineCount))))
}

func buildTextVisualRows(lines []axqlLineSpan, contentW int, showCaret bool, cursorByte int) []axqlVisualRow {
	contentW = max(1, contentW)
	out := make([]axqlVisualRow, 0, len(lines))
	for li, ln := range lines {
		if len(ln.text) == 0 {
			out = append(out, axqlVisualRow{
				logicalIdx:   li,
				byteStart:    ln.start,
				byteEnd:      ln.end,
				lineEnd:      ln.end,
				isLastOfLine: true,
			})
			continue
		}
		rowStart := ln.start
		rowW := 0
		cont := false
		for off := 0; off < len(ln.text); {
			r, sz := utf8.DecodeRuneInString(ln.text[off:])
			rw := max(1, view.Width(string(r)))
			if rowW > 0 && rowW+rw > contentW {
				out = append(out, axqlVisualRow{
					logicalIdx:   li,
					continuation: cont,
					byteStart:    rowStart,
					byteEnd:      ln.start + off,
					lineEnd:      ln.end,
					cellWidth:    rowW,
				})
				rowStart = ln.start + off
				rowW = 0
				cont = true
			}
			rowW += rw
			off += sz
		}
		out = append(out, axqlVisualRow{
			logicalIdx:   li,
			continuation: cont,
			byteStart:    rowStart,
			byteEnd:      ln.end,
			lineEnd:      ln.end,
			isLastOfLine: true,
			cellWidth:    rowW,
		})
		// If the caret sits at EOL on an exactly full visual row, emit a
		// continuation row so the block caret never overflows the frame.
		if showCaret && cursorByte == ln.end && rowW >= contentW {
			out[len(out)-1].isLastOfLine = false
			out = append(out, axqlVisualRow{
				logicalIdx:   li,
				continuation: true,
				byteStart:    ln.end,
				byteEnd:      ln.end,
				lineEnd:      ln.end,
				isLastOfLine: true,
				cellWidth:    0,
			})
		}
	}
	return out
}

func axqlEditorPaneSplits(height int) (canvasH, auxH int) {
	if height <= 1 {
		return 0, 0
	}
	innerH := height - 1 // row 0 is heading
	if innerH <= 1 {
		return innerH, 0
	}
	auxH = min(1+axqlMaxVisibleSuggestions, innerH/2)
	if height >= 12 {
		auxH = min(1+axqlMaxVisibleSuggestions, max(1, innerH-5))
	}
	canvasH = max(1, innerH-auxH)
	return canvasH, auxH
}

func (p *picker) renderAXQLEditorPane(width, height int) []string {
	if width <= 0 || height <= 0 {
		return nil
	}
	if p.axql.nvim != nil {
		return p.renderNvim(width, height)
	}
	if p.axql.terminal != nil {
		return p.renderWorksheetTerminal(width, height)
	}
	inner := max(1, width-2)
	canvasH, auxH := axqlEditorPaneSplits(height)
	errLines := p.renderAXQLErrorLines(inner)

	// Keep total editor height strictly fixed while letting wrapped diagnostics
	// borrow canvas rows down to 1 so errors are never clipped.
	if len(errLines) > auxH && canvasH > 1 {
		need := min(len(errLines)-auxH, canvasH-1)
		auxH += need
		canvasH -= need
	}

	edLines := splitAXQLLines(p.axql.ed.text)
	numW := axqlGutterDigits(len(edLines), inner)
	contentW := max(1, inner-(numW+3))
	pos := clampByteCursor(p.axql.ed.text, p.axql.ed.cursor)
	visRows := buildTextVisualRows(edLines, contentW, p.axql.focused, pos)

	scrollMeta := ""
	if canvasH > 0 && len(visRows) > canvasH {
		curLine, _ := byteOffsetLineCol(p.axql.ed.text, pos)
		scrollMeta = fmt.Sprintf("L%d/%d ↕", curLine, len(edLines))
	}

	out := make([]string, 0, height)
	out = append(out, view.Fit(p.renderAXQLHeading(width, scrollMeta), width))
	if canvasH > 0 {
		for _, ln := range p.renderAXQLEditorSection(inner, canvasH, edLines, visRows) {
			out = append(out, view.Fit(" "+ln, width))
		}
	}
	if auxH > 0 {
		for _, ln := range p.renderAXQLEditorAuxSection(inner, auxH, errLines) {
			out = append(out, view.Fit(" "+ln, width))
		}
	}
	for len(out) < height {
		out = append(out, "")
	}
	return out[:height]
}

func (p *picker) renderAXQLEditorAuxSection(inner, auxH int, errLines []string) []string {
	if auxH <= 0 {
		return nil
	}
	var out []string

	if p.axql.busyShown && p.axql.busyLabel != "" {
		busyLine := sanitizeAXQLDisplay(p.axql.busyLabel)
		switch {
		case view.Width(busyLine+" · Esc cancels") <= inner:
			busyLine += " · Esc cancels"
		case view.Width(busyLine+" · Esc") <= inner:
			busyLine += " · Esc"
		}
		out = append(out, view.ANSI("1;33", view.Clip(busyLine, inner)))
		for len(out) < auxH {
			out = append(out, "")
		}
		return out
	}

	// Fresh status/yank notice surfaces cleanly at the top of the reserved aux
	// panel without changing editor dimensions.
	if p.axql.notice != "" {
		maxNotice := 1
		if auxH >= 2 && view.Width(sanitizeAXQLDisplay(p.axql.notice)) > inner {
			maxNotice = 2
		}
		wrapped := wrapAXQLText("", "", p.axql.notice, inner)
		if len(wrapped) > maxNotice {
			wrapped = wrapped[:maxNotice]
			wrapped[maxNotice-1] = view.Clip(wrapped[maxNotice-1], inner)
		}
		for _, ln := range wrapped {
			out = append(out, view.ANSI("1;36", ln))
		}
	}

	// Errors sit right under the query and take priority over suggestions.
	if len(errLines) > 0 && len(out) < auxH {
		rem := auxH - len(out)
		if len(errLines) > rem {
			errLines = errLines[:rem]
		}
		out = append(out, errLines...)
	}

	// Secondary suggestions: INSERT mode while editor is focused, bounded to
	// remaining reserved rows, with clean blank space when empty or in VISUAL.
	if p.axql.focused && p.axql.ed.mode == axqlModeInsert && len(p.axql.ed.comp.Candidates) > 0 && len(out) < auxH {
		rem := auxH - len(out)
		if len(out) > 0 && rem >= 3 {
			out = append(out, "")
			rem--
		}
		if len(out) == 0 || rem >= 2 {
			out = append(out, p.renderAXQLCompletionSection(inner, rem)...)
		}
	}

	if len(out) > auxH {
		out = out[:auxH]
	}
	for len(out) < auxH {
		out = append(out, "")
	}
	return out
}

func (p *picker) renderAXQLEditorSection(inner, edH int, lines []axqlLineSpan, visRows []axqlVisualRow) []string {
	pos := clampByteCursor(p.axql.ed.text, p.axql.ed.cursor)
	curLogical := 0
	for i, ln := range lines {
		if pos >= ln.start && pos <= ln.end {
			curLogical = i
			break
		}
	}
	curVis := 0
	for i, vr := range visRows {
		if (pos >= vr.byteStart && pos < vr.byteEnd) || (vr.isLastOfLine && pos == vr.lineEnd) {
			curVis = i
			break
		}
	}
	maxScroll := max(0, len(visRows)-edH)
	p.axql.ed.scrollY = clamp(scrollTop(curVis, p.axql.ed.scrollY, edH), 0, maxScroll)

	numW := axqlGutterDigits(len(lines), inner)
	gutterW := numW + 3
	contentW := max(1, inner-gutterW)

	activeAccent := "1;32"
	switch p.axql.ed.mode {
	case axqlModeNormal:
		activeAccent = "1;36"
	case axqlModeVisual:
		activeAccent = "1;35"
	}

	selStart, selEnd, hasSel := p.axql.ed.selectionRange()
	if !p.axql.focused {
		hasSel = false
	}
	hlSpans := p.axql.ed.highlightSpans()

	out := make([]string, 0, edH)
	for row := 0; row < edH; row++ {
		vi := p.axql.ed.scrollY + row
		if vi >= len(visRows) {
			out = append(out, view.ANSI(axqlBorderStyle, strings.Repeat(" ", numW)+" │ "))
			continue
		}
		vr := visRows[vi]
		isActiveLine := p.axql.focused && vr.logicalIdx == curLogical
		var gutter string
		if vr.continuation {
			if isActiveLine {
				gutter = view.ANSI(activeAccent, strings.Repeat(" ", numW)+" ▎ ")
			} else {
				gutter = view.ANSI(axqlBorderStyle, strings.Repeat(" ", numW)+" │ ")
			}
		} else {
			num := strconv.Itoa(vr.logicalIdx + 1)
			pad := strings.Repeat(" ", max(0, numW-len(num)))
			if isActiveLine {
				gutter = view.ANSI(activeAccent, pad+num+" ▎ ")
			} else {
				gutter = view.ANSI(axqlMutedStyle, pad+num) + view.ANSI(axqlBorderStyle, " │ ")
			}
		}

		rendered := p.renderAXQLEditorVisualRow(vr, p.axql.focused && vi == curVis, pos, contentW, selStart, selEnd, hasSel, hlSpans)
		if p.axql.ed.text == "" && row == 0 && contentW > 12 {
			placeholder := view.Clip("SELECT id, description, updated_timestamp FROM sessions", contentW-2)
			rendered += " " + view.ANSI(axqlMutedStyle, placeholder)
		}
		out = append(out, gutter+rendered)
	}
	return out
}

func axqlHighlightStyle(kind axql.HighlightKind) string {
	switch kind {
	case axql.HighlightKeyword:
		return "1;38;5;75"
	case axql.HighlightLiteral:
		return "1;38;5;140"
	case axql.HighlightFunction:
		return "38;5;80"
	case axql.HighlightEntity:
		return "38;5;215"
	case axql.HighlightString:
		return "38;5;114"
	case axql.HighlightNumber:
		return "38;5;210"
	case axql.HighlightComment:
		return "2;3;38;5;244"
	case axql.HighlightIdentifier:
		return "38;5;140"
	case axql.HighlightOperator:
		return "38;5;80"
	case axql.HighlightPunct:
		return "2"
	case axql.HighlightInvalid:
		return "4;31"
	default:
		return ""
	}
}

func firstHighlightSpanAt(spans []axql.HighlightSpan, byteOff int) int {
	lo, hi := 0, len(spans)
	for lo < hi {
		mid := lo + (hi-lo)/2
		if spans[mid].Span.End <= byteOff {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

func (p *picker) renderAXQLEditorVisualRow(vr axqlVisualRow, showCaret bool, cursorByte, width, selStart, selEnd int, hasSel bool, hlSpans []axql.HighlightSpan) string {
	var b strings.Builder
	written := 0
	inErr := func(byteOff int) bool {
		return p.axql.ed.errSpan != nil && byteOff >= p.axql.ed.errSpan.Start && byteOff < p.axql.ed.errSpan.End
	}
	inSel := func(byteOff int) bool {
		return hasSel && byteOff >= selStart && byteOff < selEnd
	}

	hlIdx := firstHighlightSpanAt(hlSpans, vr.byteStart)
	var runBuf strings.Builder
	runStyle := ""
	flushRun := func() {
		if runBuf.Len() == 0 {
			return
		}
		if runStyle != "" {
			b.WriteString(view.ANSI(runStyle, runBuf.String()))
		} else {
			b.WriteString(runBuf.String())
		}
		runBuf.Reset()
		runStyle = ""
	}

	slice := p.axql.ed.text[vr.byteStart:vr.byteEnd]
	for off := 0; off < len(slice); {
		r, sz := utf8.DecodeRuneInString(slice[off:])
		s := string(r)
		if isUnsafeTerminalRune(r) {
			s = " "
		}
		rw := max(1, view.Width(s))
		if written+rw > width {
			break
		}
		absByte := vr.byteStart + off
		for hlIdx < len(hlSpans) && hlSpans[hlIdx].Span.End <= absByte {
			hlIdx++
		}
		switch {
		case showCaret && absByte == cursorByte:
			flushRun()
			b.WriteString(view.ANSI("1;7", s))
		case inSel(absByte):
			flushRun()
			b.WriteString(view.ANSI("7;35", s))
		case inErr(absByte):
			flushRun()
			b.WriteString(view.ANSI("4;31", s))
		default:
			style := ""
			if hlIdx < len(hlSpans) && absByte >= hlSpans[hlIdx].Span.Start && absByte < hlSpans[hlIdx].Span.End {
				style = axqlHighlightStyle(hlSpans[hlIdx].Kind)
			}
			if style != runStyle {
				flushRun()
				runStyle = style
			}
			runBuf.WriteString(s)
		}
		written += rw
		off += sz
	}
	flushRun()

	if vr.isLastOfLine && written < width {
		switch {
		case showCaret && cursorByte == vr.lineEnd:
			b.WriteString(view.ANSI("7", " "))
		case hasSel && vr.lineEnd < len(p.axql.ed.text) && inSel(vr.lineEnd):
			b.WriteString(view.ANSI("7;35", " "))
		}
	}
	return b.String()
}

func (p *picker) renderAXQLCompletionSection(inner, avail int) []string {
	cands := p.axql.ed.comp.Candidates
	if len(cands) == 0 || avail <= 0 {
		return nil
	}

	p.axql.ed.compIdx = clamp(p.axql.ed.compIdx, 0, len(cands)-1)
	if avail == 1 {
		c := cands[p.axql.ed.compIdx]
		label, _ := formatSuggestionParts(c)
		count := fmt.Sprintf("%d/%d", p.axql.ed.compIdx+1, len(cands))
		maxLabel := max(1, inner-2-len(count)-2)
		row := view.ANSI("1;36", "› ") + view.Clip(label, maxLabel)
		gap := max(1, inner-view.Width(row)-len(count))
		return []string{row + strings.Repeat(" ", gap) + view.ANSI(axqlMutedStyle, count)}
	}

	listH := min(avail-1, axqlMaxVisibleSuggestions, len(cands))
	p.axql.ed.compTop = scrollTop(p.axql.ed.compIdx, p.axql.ed.compTop, listH)

	hdrLeft := "Suggestions"
	hdrRight := fmt.Sprintf("%d/%d", p.axql.ed.compIdx+1, len(cands))
	if len(cands) > listH {
		hdrRight += " ↕"
	}
	hdrGap := max(1, inner-view.Width(hdrLeft)-view.Width(hdrRight))
	var lines []string
	if view.Width(hdrLeft)+1+view.Width(hdrRight) <= inner {
		lines = append(lines, view.ANSI(axqlMutedStyle, hdrLeft+strings.Repeat(" ", hdrGap)+hdrRight))
	} else {
		lines = append(lines, view.ANSI(axqlMutedStyle, view.Clip(hdrLeft+" "+hdrRight, inner)))
	}

	labelW := 10
	maxLabelW := clamp(inner/2, 10, 28)
	for r := 0; r < listH && p.axql.ed.compTop+r < len(cands); r++ {
		lbl, _ := formatSuggestionParts(cands[p.axql.ed.compTop+r])
		labelW = max(labelW, min(view.Width(lbl), maxLabelW))
	}
	if inner-2-labelW-2 < 10 {
		labelW = max(8, inner-2)
	}

	for r := 0; r < listH && p.axql.ed.compTop+r < len(cands); r++ {
		ci := p.axql.ed.compTop + r
		c := cands[ci]
		label, meta := formatSuggestionParts(c)
		clippedLabel := view.Pad(view.Clip(label, labelW), labelW)

		marker := "  "
		if ci == p.axql.ed.compIdx {
			marker = view.ANSI("1;36", "› ")
		}

		row := marker + clippedLabel
		metaRoom := inner - 2 - labelW - 2
		if meta != "" && metaRoom >= 8 {
			row += "  " + view.ANSI(axqlMutedStyle, view.Clip(meta, metaRoom))
		}
		lines = append(lines, row)
	}
	return lines
}

func formatSuggestionParts(c axql.CompletionCandidate) (label, meta string) {
	label = sanitizeAXQLDisplay(c.Label)
	detail := sanitizeAXQLDisplay(c.Detail)
	desc := sanitizeAXQLDisplay(c.Description)

	switch c.Kind {
	case axql.CompFunction:
		if detail != "" {
			label = detail
		}
		meta = desc
	case axql.CompField:
		switch {
		case detail != "" && desc != "":
			meta = detail + " · " + desc
		case detail != "":
			meta = detail
		default:
			meta = desc
		}
	case axql.CompEntity:
		switch {
		case strings.Contains(detail, "read-only") && desc != "":
			meta = "read-only · " + desc
		case desc != "":
			meta = desc
		default:
			meta = detail
		}
	default:
		if desc != "" {
			meta = desc
		} else if detail != "" && !strings.EqualFold(detail, label) {
			meta = detail
		}
	}
	return label, meta
}

// ON can target a peer even from All Hosts. Put the service-resolved host
// first so a long destination or key sample cannot push it off the screen.
func axqlWritePrefix(host string) string {
	if host == "" || strings.EqualFold(host, "local") {
		return ""
	}
	return "Host: " + strconv.Quote(host) + " · "
}

func axqlCreateLabels(host, mux string) (location, client string) {
	client = sanitizeAXQLDisplay(mux)
	if host == "" || strings.EqualFold(host, "local") {
		return "local Location", cmp.Or(client, "local")
	}
	return "Location", cmp.Or(client, "unknown")
}

func (p *picker) axqlResultsSummaryLine(rs *axqlResultSet, resp service.AXQLResponse) string {
	entity := cmp.Or(sanitizeAXQLDisplay(resp.Entity), "sessions")
	prefix := ""
	if rs != nil && (len(p.axql.results) > 1 || rs.stmtTotal > 1) {
		total := max(len(p.axql.results), rs.stmtTotal)
		prefix = fmt.Sprintf("Result %d/%d · ", p.axql.resultIdx+1, total)
	}
	if rs != nil && rs.isUpdate {
		prefix = axqlWritePrefix(resp.Host) + prefix
		if rs.isDelete {
			if rs.appliedDone {
				return fmt.Sprintf("%sDELETE %s · removed=%d", prefix, entity, resp.Applied)
			}
			return fmt.Sprintf("%sDELETE %s · %d local AX records to remove", prefix, entity, resp.Total)
		}
		if rs.isCreate || resp.Kind == string(axql.StmtCreate) || resp.Action == "create" {
			dest := sanitizeAXQLDisplay(resp.Destination)
			_, muxLabel := axqlCreateLabels(resp.Host, resp.DestinationMux)
			if rs.appliedDone {
				return fmt.Sprintf("%sCREATE %s · %q (Client: %s, parent_id=%s)", prefix, entity, dest, muxLabel, sanitizeAXQLDisplay(resp.DestinationParentID))
			}
			if rs.pendingToken != "" {
				if rem := p.axql.remainingQueuedCount(); rem > 0 {
					return fmt.Sprintf("%sCREATE %s · %q (Client: %s, %d queued)", prefix, entity, dest, muxLabel, rem)
				}
				return fmt.Sprintf("%sCREATE %s · %q (Client: %s)", prefix, entity, dest, muxLabel)
			}
			return fmt.Sprintf("%sCREATE %s · 0 pending changes", prefix, entity)
		}
		if rs.partialApplied > 0 {
			if len(rs.partialFailed) > 0 {
				return fmt.Sprintf("%sUPDATE %s · partial: applied=%d · failed=%d · refresh (r)", prefix, entity, rs.partialApplied, len(rs.partialFailed))
			}
			return fmt.Sprintf("%sUPDATE %s · partial: applied=%d · refresh (r)", prefix, entity, rs.partialApplied)
		}
		if resp.Action == "place" {
			dest := sanitizeAXQLDisplay(resp.Destination)
			toPlace := max(0, resp.Total-resp.AlreadyPlaced)
			if rs.appliedDone {
				return fmt.Sprintf("%sUPDATE %s · placed=%d · total=%d · dest=%q", prefix, entity, resp.Applied, resp.Total, dest)
			}
			if rs.pendingToken != "" {
				if rem := p.axql.remainingQueuedCount(); rem > 0 {
					return fmt.Sprintf("%sUPDATE %s · %d to place in %q (%d queued)", prefix, entity, toPlace, dest, rem)
				}
				return fmt.Sprintf("%sUPDATE %s · %d to place in %q (%d already placed)", prefix, entity, toPlace, dest, resp.AlreadyPlaced)
			}
			return fmt.Sprintf("%sUPDATE %s · %d matched · 0 pending changes", prefix, entity, resp.Total)
		}
		if resp.Action == "metadata" {
			toUpdate := max(0, resp.Total-resp.Unchanged)
			if rs.appliedDone {
				if resp.Unchanged > 0 {
					return fmt.Sprintf("%sUPDATE %s · updated=%d · unchanged=%d · total=%d", prefix, entity, resp.Applied, resp.Unchanged, resp.Total)
				}
				return fmt.Sprintf("%sUPDATE %s · updated=%d · total=%d", prefix, entity, resp.Applied, resp.Total)
			}
			if rs.pendingToken != "" {
				if rem := p.axql.remainingQueuedCount(); rem > 0 {
					return fmt.Sprintf("%sUPDATE %s · %d to update (%d queued)", prefix, entity, toUpdate, rem)
				}
				return fmt.Sprintf("%sUPDATE %s · %d to update (%d unchanged)", prefix, entity, toUpdate, resp.Unchanged)
			}
			return fmt.Sprintf("%sUPDATE %s · %d matched · 0 pending changes", prefix, entity, resp.Total)
		}
		toArchive := max(0, resp.Total-resp.AlreadyArchived)
		if rs.appliedDone {
			return fmt.Sprintf("%sUPDATE %s · applied=%d · total=%d", prefix, entity, resp.Applied, resp.Total)
		}
		if rs.pendingToken != "" {
			if rem := p.axql.remainingQueuedCount(); rem > 0 {
				return fmt.Sprintf("%sUPDATE %s · %d to archive (%d queued)", prefix, entity, toArchive, rem)
			}
			return fmt.Sprintf("%sUPDATE %s · %d to archive (%d already archived)", prefix, entity, toArchive, resp.AlreadyArchived)
		}
		return fmt.Sprintf("%sUPDATE %s · %d matched · 0 pending changes", prefix, entity, resp.Total)
	}
	startRow := 0
	pageIdx := 0
	if rs != nil {
		pageIdx = rs.pageIdx
		for i := 0; i < rs.pageIdx && i < len(rs.pages); i++ {
			startRow += len(rs.pages[i].Rows)
		}
	}
	endRow := startRow + len(resp.Rows)
	rangeStr := "0 rows"
	if len(resp.Rows) > 0 {
		rangeStr = fmt.Sprintf("rows %d-%d of %d", startRow+1, endRow, resp.Total)
	}
	label := entity
	if resp.Entity == "query" {
		label += " (inspect only)"
	} else if axqlResponseIsAggregated(resp, rs) {
		label += " (grouped)"
	} else if rs != nil && len(rs.sources) > 1 {
		label += " (joined)"
	}
	if rs != nil && rs.named != nil {
		return p.namedViewSummaryLine(rs, resp, prefix, label, rangeStr, pageIdx)
	}
	return fmt.Sprintf("%s%s · %s · page %d", prefix, label, rangeStr, pageIdx+1)
}

func (p *picker) axqlResultsToolbarLine(rs *axqlResultSet, resp service.AXQLResponse, maxLeft, width int) string {
	if width <= 0 {
		return ""
	}
	summary := p.axqlResultsSummaryLine(rs, resp)
	if !p.axql.focused && !p.locations.focused {
		switch {
		case p.previewFocused:
			summary = "DETAIL · " + summary
		case rs.selection.kind == 'V' && !rs.isUpdate:
			summary = fmt.Sprintf("COLUMNS · all %d rows · %s", resp.Total, summary)
		case rs.selection.kind == 'V':
			summary = "COLUMNS · preview only · " + summary
		case rs.selection.kind == 'v':
			summary = "VISUAL · this page · " + summary
		case maxLeft > 0 && view.Width(summary+" · h/l cells")+4 <= width:
			summary += " · h/l cells"
		}
	}
	left := "  "
	if !p.axql.open {
		left += p.axqlResultsBadge() + "  "
	}
	left += view.ANSI(axqlMutedStyle, summary)

	// When the inline editor is hidden, surface any active error/notice cleanly
	// on the right side of the results toolbar.
	var right string
	if !p.axql.open {
		switch {
		case p.axql.busyShown && p.axql.busyLabel != "":
			right = view.ANSI("1;33", sanitizeAXQLDisplay(p.axql.busyLabel))
		case p.axql.errText != "":
			right = view.ANSI("1;31", "Error: "+p.axql.errText)
		case p.axql.notice != "":
			right = view.ANSI("1;36", sanitizeAXQLDisplay(p.axql.notice))
		}
	}
	if right == "" {
		return view.Fit(left, width)
	}
	leftW := view.Width(left)
	avail := width - leftW - 3
	if avail < 12 {
		// On narrow/sidebar terminals with the editor hidden, never silently
		// drop active busy/error/notice feedback behind the summary string.
		prefix := "  " + p.axqlResultsBadge() + "  "
		if room := width - view.Width(prefix); room >= 12 {
			return prefix + view.Clip(right, room)
		}
		return "  " + view.Clip(right, max(0, width-2))
	}
	right = view.Clip(right, avail)
	gap := max(2, width-leftW-view.Width(right)-1)
	return left + strings.Repeat(" ", gap) + right
}

func fitActionStrip(all []menuControl, inner int) ([]menuControl, string) {
	if len(all) == 0 || inner <= 0 {
		return nil, ""
	}
	// Always keep first (primary) and last (Esc) controls when possible, filling
	// middle controls in priority order without mid-word clipping.
	if len(all) == 1 {
		txt := view.Clip(all[0].text, inner)
		return []menuControl{{text: txt, event: all[0].event}}, txt
	}
	first := all[0]
	last := all[len(all)-1]
	firstW := view.Width(first.text)
	lastW := view.Width(last.text)
	if firstW+3+lastW > inner {
		if firstW <= inner {
			return []menuControl{first}, first.text
		}
		txt := view.Clip(first.text, inner)
		return []menuControl{{text: txt, event: first.event}}, txt
	}

	chosen := []menuControl{first}
	used := firstW + 3 + lastW
	for _, mid := range all[1 : len(all)-1] {
		mw := view.Width(mid.text)
		if used+3+mw > inner {
			break
		}
		chosen = append(chosen, mid)
		used += 3 + mw
	}
	chosen = append(chosen, last)

	sep := view.ANSI(axqlBorderStyle, " · ")
	var b strings.Builder
	for i, c := range chosen {
		if i > 0 {
			b.WriteString(sep)
		}
		b.WriteString(c.text)
	}
	return chosen, b.String()
}

func (p *picker) axqlHintActive() bool {
	if p.loading {
		return false
	}
	return p.axql.busyShown || (p.axql.open && p.axql.focused) || (p.axqlResultsActive() && !p.locations.focused)
}

func (p *picker) axqlHintControls(inner int) ([]menuControl, string) {
	if p.axql.busyShown && p.axql.busyLabel != "" {
		busyLabel := sanitizeAXQLDisplay(p.axql.busyLabel)
		cancelLabel := "cancel (Esc)"
		if view.Width(busyLabel)+3+view.Width(cancelLabel) > inner {
			cancelLabel = "Esc"
			if maxBusy := inner - 3 - view.Width(cancelLabel); maxBusy > 0 && view.Width(busyLabel) > maxBusy {
				busyLabel = view.Clip(busyLabel, maxBusy)
			}
		}
		all := []menuControl{
			{text: view.ANSI("1;33", busyLabel)},
			{text: view.ANSI(axqlMutedStyle, cancelLabel), event: ev{t: evEsc}},
		}
		return fitActionStrip(all, inner)
	}

	var all []menuControl
	editor := menuControl{text: view.ANSI(axqlMutedStyle, "Ctrl-X editor"), event: ev{t: evAction, r: 'E'}}
	switch {
	case p.axql.terminal != nil:
		hint := ":wq return"
		if p.axql.terminal.name == "nano" {
			hint = "^O Enter ^X return"
		}
		all = append(all, menuControl{text: view.ANSI("1;36", hint)}, menuControl{text: view.ANSI(axqlMutedStyle, "then Ctrl-R run · i reopen")})
	case p.axql.nvim != nil && p.axql.focused:
		all = append(all,
			menuControl{text: view.ANSI("1;36", "run (Shift-Enter/^R)"), event: ev{t: evAction, r: 'r'}},
			menuControl{text: view.ANSI(axqlMutedStyle, ":w draft · :q quit")},
			menuControl{text: view.ANSI(axqlMutedStyle, "Ctrl-S save"), event: ev{t: evAction, r: 's'}},
			menuControl{text: view.ANSI(axqlMutedStyle, "Ctrl-O load"), event: ev{t: evAction, r: 'o'}},
		)
		if p.axqlResultsActive() {
			all = append(all, menuControl{text: view.ANSI(axqlMutedStyle, "Normal J/Tab results"), event: ev{t: evAction, r: 'q'}})
		}
		all = append(all, menuControl{text: view.ANSI(axqlMutedStyle, "Insert Tab next · ^Y accept")})
	case p.axql.open && p.axql.focused && p.axql.ed.mode == axqlModeInsert:
		all = append(all, menuControl{text: view.ANSI("1;36", "run (Shift-Enter/^R)"), event: ev{t: evAction, r: 'r'}}, editor)
		if len(p.axql.ed.comp.Candidates) > 0 {
			all = append(all, menuControl{text: view.ANSI(axqlMutedStyle, "Tab complete"), event: ev{t: evAction, r: 't'}})
		}
		if len(p.axql.ed.comp.Candidates) > 1 {
			all = append(all, menuControl{text: view.ANSI(axqlMutedStyle, "Ctrl-N/P"), event: ev{t: evAction, r: 'x'}})
		}
		if len(p.axql.ed.comp.Candidates) == 0 {
			all = append(all, menuControl{text: view.ANSI(axqlMutedStyle, "Enter line"), event: ev{t: evAction, r: 'j'}})
		}
		all = append(all,
			menuControl{text: view.ANSI(axqlMutedStyle, "Ctrl-O load"), event: ev{t: evAction, r: 'o'}},
			menuControl{text: view.ANSI(axqlMutedStyle, "Ctrl-S save"), event: ev{t: evAction, r: 's'}},
		)
		if p.axqlFilter.active {
			all = append(all, menuControl{text: view.ANSI(axqlMutedStyle, "Ctrl-L clear"), event: ev{t: evAction, r: 'c'}})
		}
		all = append(all, menuControl{text: view.ANSI(axqlMutedStyle, "normal (Esc)"), event: ev{t: evAction, r: 'v'}})

	case p.axql.open && p.axql.focused && p.axql.ed.mode == axqlModeNormal:
		insert := "insert (i)"
		if p.axql.returnEditor != "" {
			insert = "reopen " + p.axql.returnEditor + " (i)"
		}
		all = append(all,
			menuControl{text: view.ANSI("1;32", insert), event: ev{t: evAction, r: 'i'}},
			menuControl{text: view.ANSI("1;35", "select (v/V)"), event: ev{t: evAction, r: 'v'}},
			editor,
			menuControl{text: view.ANSI("36", "run (Shift-Enter/^R)"), event: ev{t: evAction, r: 'r'}},
			menuControl{text: view.ANSI(axqlMutedStyle, "hjkl move"), event: ev{}},
			menuControl{text: view.ANSI(axqlMutedStyle, "del (x)"), event: ev{t: evAction, r: 'd'}},
			menuControl{text: view.ANSI(axqlMutedStyle, "o/O line"), event: ev{t: evAction, r: 'j'}},
			menuControl{text: view.ANSI(axqlMutedStyle, "Ctrl-O load"), event: ev{t: evAction, r: 'o'}},
			menuControl{text: view.ANSI(axqlMutedStyle, "Ctrl-S save"), event: ev{t: evAction, r: 's'}},
		)
		if p.axqlFilter.active {
			all = append(all, menuControl{text: view.ANSI(axqlMutedStyle, "Ctrl-L clear"), event: ev{t: evAction, r: 'c'}})
		}
		if p.axqlResultsActive() {
			all = append(all, menuControl{text: view.ANSI(axqlMutedStyle, "J down · results (Esc)"), event: ev{t: evAction, r: 'q'}})
		} else {
			all = append(all, menuControl{text: view.ANSI(axqlMutedStyle, "close (Esc)"), event: ev{t: evAction, r: 'q'}})
		}

	case p.axql.open && p.axql.focused && p.axql.ed.mode == axqlModeVisual:
		all = append(all,
			menuControl{text: view.ANSI("1;35", "yank (y)"), event: ev{t: evAction, r: 'Y'}},
			menuControl{text: view.ANSI("36", "run sel (Shift-Enter/^R)"), event: ev{t: evAction, r: 'r'}},
			editor,
			menuControl{text: view.ANSI(axqlMutedStyle, "del (d)"), event: ev{t: evAction, r: 'd'}},
			menuControl{text: view.ANSI(axqlMutedStyle, "change (c)"), event: ev{t: evAction, r: 'C'}},
			menuControl{text: view.ANSI(axqlMutedStyle, "hjkl/V extend"), event: ev{}},
			menuControl{text: view.ANSI(axqlMutedStyle, "insert (i)"), event: ev{t: evAction, r: 'i'}},
		)
		if p.axqlFilter.active {
			all = append(all, menuControl{text: view.ANSI(axqlMutedStyle, "Ctrl-L clear"), event: ev{t: evAction, r: 'c'}})
		}
		all = append(all, menuControl{text: view.ANSI(axqlMutedStyle, "normal (Esc)"), event: ev{t: evAction, r: 'X'}})

	case p.axqlSelecting(), p.previewFocused:
		mode, back := "DETAIL", "grid (K/Esc)"
		if p.axqlSelecting() {
			back = "clear (Esc)"
			mode = "VISUAL"
			if p.previewFocused && p.axql.detail.selection.kind == 'V' {
				mode = "LINES"
			} else if !p.previewFocused && p.axql.activeResult().selection.kind == 'V' {
				mode = "COLUMNS"
			}
		}
		all = append(all,
			menuControl{text: view.ANSI("1;35", mode+" · y copy"), event: ev{t: evAction, r: 'b'}},
			menuControl{text: view.ANSI(axqlMutedStyle, "hjkl · v/V · g/G · 0/$")},
			menuControl{text: view.ANSI(axqlMutedStyle, back), event: ev{t: evAction, r: 'B'}},
		)
	default:
		rs := p.axql.activeResult()
		resp, hasResp := p.axql.currentResp()
		if hasResp && rs != nil && rs.isUpdate && rs.pendingToken != "" {
			all = append(all, menuControl{text: view.ANSI("1;33", "confirm (y)"), event: ev{t: evAction, r: 'y'}})
		} else if hasResp && rs != nil && !rs.isUpdate {
			canOpen := p.canOpenSelectedAXQLSession(resp)
			canApply := p.canApplyAXQLFilter(resp)
			switch {
			case canOpen && canApply:
				all = append(all, menuControl{text: view.ANSI("1;36", "open (Enter)"), event: ev{t: evAction, r: 'O'}})
				all = append(all, menuControl{text: view.ANSI(axqlMutedStyle, "apply (a)"), event: ev{t: evAction, r: 'a'}})
			case canOpen:
				all = append(all, menuControl{text: view.ANSI("1;36", "open (Enter)"), event: ev{t: evAction, r: 'O'}})
			case canApply:
				all = append(all, menuControl{text: view.ANSI("1;36", "apply (a)"), event: ev{t: evAction, r: 'a'}})
			}
		}
		if rs != nil && rs.named != nil {
			fKey := cmp.Or(p.km.Key(keys.Filters), "f")
			viewsLabel := fmt.Sprintf("views/filters (%s)", fKey)
			if len(all) == 0 {
				all = append(all, menuControl{text: view.ANSI("1;36", viewsLabel), event: ev{t: evAction, r: 'f'}})
			} else {
				all = append(all, menuControl{text: view.ANSI(axqlMutedStyle, viewsLabel), event: ev{t: evAction, r: 'f'}})
			}
		}
		editText := view.ANSI(axqlMutedStyle, "edit (i)")
		if len(all) == 0 {
			editText = view.ANSI("1;36", "edit (i)")
		}
		all = append(all, menuControl{text: editText, event: ev{t: evAction, r: 'e'}})
		if p.axql.open {
			all = append(all, menuControl{text: view.ANSI(axqlMutedStyle, "hide (e)"), event: ev{t: evAction, r: 'H'}})
		} else {
			all = append(all, menuControl{text: view.ANSI(axqlMutedStyle, "show (e)"), event: ev{t: evAction, r: 'H'}})
		}
		if key := p.km.Key(keys.Query); key != "" {
			all = append(all, menuControl{text: view.ANSI(axqlMutedStyle, "AX ("+key+")"), event: ev{t: evAction, r: ';'}})
		}
		if len(p.axql.results) > 1 {
			if p.axql.resultIdx > 0 {
				all = append(all, menuControl{text: view.ANSI(axqlMutedStyle, "prev res ({)"), event: ev{t: evAction, r: '{'}})
			}
			if p.axql.resultIdx+1 < len(p.axql.results) {
				all = append(all, menuControl{text: view.ANSI(axqlMutedStyle, "next res (})"), event: ev{t: evAction, r: '}'}})
			}
		}
		if hasResp && rs != nil && !rs.isUpdate && (resp.NextCursor != "" || rs.pageIdx+1 < len(rs.pages)) {
			all = append(all, menuControl{text: view.ANSI(axqlMutedStyle, "next (])"), event: ev{t: evAction, r: 'n'}})
		}
		if hasResp && rs != nil && !rs.isUpdate && rs.pageIdx > 0 {
			all = append(all, menuControl{text: view.ANSI(axqlMutedStyle, "prev ([)"), event: ev{t: evAction, r: 'p'}})
		}
		all = append(all,
			menuControl{text: view.ANSI(axqlMutedStyle, "J/K panes")},
			menuControl{text: view.ANSI(axqlMutedStyle, "hjkl · v/V")},
			menuControl{text: view.ANSI(axqlMutedStyle, "refresh (r)"), event: ev{t: evAction, r: 'r'}},
			menuControl{text: view.ANSI(axqlMutedStyle, "load (o)"), event: ev{t: evAction, r: 'o'}},
			menuControl{text: view.ANSI(axqlMutedStyle, "save (s)"), event: ev{t: evAction, r: 's'}},
		)
		if p.axqlFilter.active || (rs != nil && rs.named != nil && rs.named.hasAnyRefinements) {
			all = append(all, menuControl{text: view.ANSI(axqlMutedStyle, "clear (c)"), event: ev{t: evAction, r: 'c'}})
		}
		all = append(all, menuControl{text: view.ANSI(axqlMutedStyle, "layout (|)"), event: ev{t: evAction, r: '|'}})
		all = append(all, menuControl{text: view.ANSI(axqlMutedStyle, "back (Esc)"), event: ev{t: evAction, r: 'q'}})
	}
	return fitActionStrip(all, inner)
}

func (p *picker) axqlHintBar(hit, width int) (string, ev, bool) {
	inner := max(1, width-2)
	controls, line := p.axqlHintControls(inner)
	if hit >= 2 {
		if idx, ok := controlHint(line, controls, hit-2); ok && controls[idx].event != (ev{}) {
			return view.Fit("  "+line, width), controls[idx].event, true
		}
	}
	return view.Fit("  "+line, width), ev{}, false
}

// axqlEditorClick focuses the inline editor, moves the cursor to a clicked
// line/column in the editor canvas, or accepts a clicked completion suggestion.
func (p *picker) axqlEditorClick(m mouseEvent, g paneGeometry) {
	p.setAXQLFocus(true)
	relY := m.y - g.editor.y
	if p.axql.nvim != nil {
		if relY > 0 {
			p.nvimMouse("left", "press", relY-1, m.x-g.editor.x-1)
		}
		return
	}
	if relY <= 0 {
		p.axql.ed.enterInsert()
		return
	}
	inner := max(1, g.editor.w-2)
	canvasH, auxH := axqlEditorPaneSplits(g.editor.h)
	errLines := p.renderAXQLErrorLines(inner)
	if len(errLines) > auxH && canvasH > 1 {
		canvasH -= min(len(errLines)-auxH, canvasH-1)
	}
	row := relY - 1
	if row >= canvasH {
		auxRow := row - canvasH
		if p.axql.ed.mode == axqlModeInsert && !p.axql.busyShown && p.axql.notice == "" && len(errLines) == 0 && len(p.axql.ed.comp.Candidates) > 0 && auxRow >= 0 && auxRow < auxH {
			ci := -1
			if auxH == 1 {
				ci = clamp(p.axql.ed.compIdx, 0, len(p.axql.ed.comp.Candidates)-1)
			} else if auxRow >= 1 {
				listH := min(auxH-1, axqlMaxVisibleSuggestions, len(p.axql.ed.comp.Candidates))
				top := scrollTop(clamp(p.axql.ed.compIdx, 0, len(p.axql.ed.comp.Candidates)-1), p.axql.ed.compTop, listH)
				if idx := top + auxRow - 1; auxRow-1 < listH && idx < len(p.axql.ed.comp.Candidates) {
					ci = idx
				}
			}
			if ci >= 0 {
				p.axql.ed.compIdx = ci
				if accepted, over := p.axql.ed.acceptCompletion(); accepted {
					p.axql.invalidatePendingOnEdit()
					p.syncAXQLDraft()
				} else if over {
					p.axql.errText = fmt.Sprintf("Query exceeds maximum size of %d bytes", p.axql.ed.maxBytes())
				}
				return
			}
		}
		p.axql.ed.enterInsert()
		return
	}
	if row < 0 {
		p.axql.ed.enterInsert()
		return
	}
	edLines := splitAXQLLines(p.axql.ed.text)
	numW := axqlGutterDigits(len(edLines), inner)
	gutterW := numW + 3
	contentW := max(1, inner-gutterW)
	pos := clampByteCursor(p.axql.ed.text, p.axql.ed.cursor)
	visRows := buildTextVisualRows(edLines, contentW, true, pos)
	vi := p.axql.ed.scrollY + row
	if vi < 0 || vi >= len(visRows) {
		return
	}
	vr := visRows[vi]
	col := max(0, m.x-g.editor.x-1-gutterW)
	bytePos := vr.byteStart
	accW := 0
	for bytePos < vr.byteEnd {
		r, sz := utf8.DecodeRuneInString(p.axql.ed.text[bytePos:])
		rw := max(1, view.Width(string(r)))
		if accW+rw > col {
			break
		}
		accW += rw
		bytePos += sz
	}
	p.axql.ed.cursor = clampByteCursor(p.axql.ed.text, bytePos)
	p.axql.ed.enterInsert()
}
