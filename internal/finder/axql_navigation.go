package finder

import (
	"strings"

	"github.com/agentswitch-org/ax/internal/view"
	"github.com/charmbracelet/x/ansi"
)

// Grid coordinates are data rows (never group headers) and projected columns.
// In detail they are rendered lines and terminal cells at grapheme boundaries.
type axqlPoint struct{ row, col int }

type axqlSelection struct {
	kind   rune
	anchor axqlPoint
}

func (s *axqlSelection) toggle(kind rune, at axqlPoint) {
	if s.kind == kind {
		*s = axqlSelection{}
		return
	}
	if s.kind == 0 {
		s.anchor = at
	}
	s.kind = kind
}

func (p *picker) clearAXQLSelection() {
	if rs := p.axql.activeResult(); rs != nil {
		rs.selection = axqlSelection{}
	}
	p.axql.detail.selection = axqlSelection{}
}

func (p *picker) axqlSelecting() bool {
	if p.previewFocused {
		return p.axql.detail.selection.kind != 0
	}
	rs := p.axql.activeResult()
	return rs != nil && rs.selection.kind != 0
}

func (p *picker) jumpAXQLPane(key rune) {
	if !p.axqlResultsActive() || p.sc == nil {
		return
	}
	g := p.geometry()
	switch {
	case key == 'J' && p.axql.focused && g.list.h > 0:
		p.setAXQLFocus(false)
	case key == 'J' && !p.previewFocused && g.preview.w > 1 && p.previewViewH() > 0 && len(p.preview) > 0:
		p.setAXQLFocus(false)
		p.previewFocused = true
		p.syncAXQLDetail()
	case key == 'K' && p.previewFocused && g.list.h > 0:
		p.previewFocused = false
	case key == 'K' && !p.axql.focused && g.editor.h > 0:
		// Unlike i, keep the existing buffer, cursor, mode and selection.
		p.setAXQLFocus(true)
	default:
		return
	}
	p.clearAXQLSelection()
	p.lastClickKey = ""
}

func (p *picker) axqlMotion(e ev) bool {
	key := e.r
	switch e.t {
	case evLeft:
		key = 'h'
	case evRight:
		key = 'l'
	case evUp:
		key = 'k'
	case evDown:
		key = 'j'
	case evHome:
		key = '0'
	case evEnd:
		key = '$'
	case evEsc:
		if p.axqlSelecting() {
			p.clearAXQLSelection()
			p.clearAXQLCopyError()
		} else if p.previewFocused {
			p.previewFocused = false
		} else {
			return false
		}
		return true
	case evRune:
		if !strings.ContainsRune("hjklgG0$duvVy", key) {
			return false
		}
	default:
		return false
	}
	p.lastClickKey = ""
	if p.previewFocused {
		p.moveAXQLDetail(key)
		return true
	}
	rs := p.axql.activeResult()
	resp, ok := p.axql.currentResp()
	if !ok {
		return true
	}
	if key == 'y' && rs.selection.kind == 0 && rs.isUpdate {
		if rs.pendingToken != "" {
			p.confirmAXQLUpdate()
		}
		return true
	}
	if len(resp.Rows) == 0 || len(resp.Columns) == 0 {
		return true
	}
	switch key {
	case 'j', 'k', 'd', 'u', 'g', 'G':
		p.gridMove(axqlRowDelta(key, len(resp.Rows), p.gridListHeight()))
	case 'v', 'V':
		rs.selection.toggle(key, axqlPoint{rs.rowCursor, rs.colCursor})
	case 'y':
		p.yankAXQLGrid(rs, resp)
	default:
		switch key {
		case 'h':
			rs.colCursor--
		case 'l':
			rs.colCursor++
		case '0':
			rs.colCursor = 0
		case '$':
			rs.colCursor = len(resp.Columns) - 1
		}
		w := 80
		if p.sc != nil {
			w = p.geometry().list.w
		}
		rs.revealCell(rs.formattedPage(), w)
	}
	return true
}

func axqlRowDelta(key rune, rows, height int) int {
	switch key {
	case 'k':
		return -1
	case 'd':
		return max(1, height/2)
	case 'u':
		return -max(1, height/2)
	case 'g':
		return -rows
	case 'G':
		return rows
	}
	return 1
}

func revealAXQLSpan(left, width, start, end int) int {
	return clamp(left, max(0, min(start, end-width)), start)
}

func (rs *axqlResultSet) revealCell(fp axqlFormattedPage, w int) {
	if len(fp.widths) == 0 {
		rs.colCursor, rs.tableLeft = 0, 0
		return
	}
	rs.colCursor = clamp(rs.colCursor, 0, len(fp.widths)-1)
	x := fp.starts[rs.colCursor]
	rs.tableLeft = revealAXQLSpan(rs.tableLeft, w-2, x, x+fp.widths[rs.colCursor])
}

func (rs *axqlResultSet) cellRange(rows int) (lo, hi axqlPoint) {
	lo = axqlPoint{rs.rowCursor, rs.colCursor}
	hi = lo
	if s := rs.selection; s.kind != 0 {
		lo.col, hi.col = min(lo.col, s.anchor.col), max(hi.col, s.anchor.col)
		if s.kind == 'V' {
			lo.row, hi.row = 0, rows-1
		} else {
			lo.row, hi.row = min(lo.row, s.anchor.row), max(hi.row, s.anchor.row)
		}
	}
	return lo, hi
}

// Style only the visible window. Input is plain text; inserting escapes before
// clipping must not move the pinned gutter or split a wide character.
func axqlMarkedLine(text string, start, end, cursor, cursorEnd int) string {
	width := view.Width(text)
	if end <= 0 || start >= width {
		return text
	}
	start, end = max(start, 0), min(end, width)
	var b strings.Builder
	b.WriteString(view.CellWindow(text, 0, start))
	if cursor >= start && cursor < end {
		if cursor > start {
			b.WriteString(view.ANSI("7;35", view.CellWindow(text, start, cursor-start)))
		}
		b.WriteString(view.ANSI("1;4;7", view.CellWindow(text, cursor, min(cursorEnd, end)-cursor)))
		start = cursorEnd
	}
	if end > start {
		b.WriteString(view.ANSI("7;35", view.CellWindow(text, start, end-start)))
	}
	b.WriteString(view.CellWindow(text, end, width-end))
	return b.String()
}

type axqlDetailCursor struct {
	axqlPoint
	selection axqlSelection
	first     *string // preview slices are immutable; replacement invalidates the range
	goal      int
}

func (p *picker) syncAXQLDetail() {
	d := &p.axql.detail
	h := p.previewViewH()
	if len(p.preview) == 0 || h == 0 {
		p.previewFocused = false
		*d = axqlDetailCursor{}
		return
	}
	p.placePreviewFor(h)
	if d.first != &p.preview[0] {
		*d = axqlDetailCursor{first: &p.preview[0], axqlPoint: axqlPoint{row: p.previewTop}}
	}
	// Scrolling the preview independently must not snap back to the cursor.
	d.row = clamp(d.row, p.previewTop, min(len(p.preview), p.previewTop+h)-1)
	var end int
	text := view.StripANSI(p.preview[d.row])
	d.col, end = axqlGrapheme(text, d.goal)
	// A wheel pan can put a short cursor line entirely left of the window.
	// Only keyboard movement should bring that line back into view.
	if p.sc != nil && (d.col >= p.previewLeft || view.Width(text) > p.previewLeft) {
		p.previewLeft = revealAXQLSpan(p.previewLeft, p.geometry().preview.w-1, d.col, end)
	}
}

func (p *picker) panAXQLDetail(delta, width int) {
	p.syncAXQLDetail()
	if !p.previewFocused || width < 1 {
		return
	}
	d := &p.axql.detail
	text := view.StripANSI(p.preview[d.row])
	left := clamp(p.previewLeft+delta, 0, p.previewMaxLeft())
	p.previewLeft = left
	if view.Width(text) <= left {
		// Pan the whole viewport without extending a selection into a
		// different row just to find a visible character.
		return
	}
	right := left + width
	// Move a displaced cursor onto the nearest fully visible grapheme;
	// leaving it where it was would undo the pan on the next redraw.
	start, end := axqlGrapheme(text, clamp(d.col, left, right-1))
	if start < left {
		start, _ = axqlGrapheme(text, end)
	} else if end > right {
		start, _ = axqlGrapheme(text, start-1)
	}
	d.col, d.goal = start, start
}

// Return the start and exclusive end of the grapheme at a terminal column.
func axqlGrapheme(text string, goal int) (start, end int) {
	for len(text) != 0 {
		cluster, width := ansi.FirstGraphemeCluster(text, ansi.GraphemeWidth)
		text = text[len(cluster):]
		if width == 0 {
			continue
		}
		start, end = end, end+width
		if end > goal {
			break
		}
	}
	return start, end
}

func (p *picker) moveAXQLDetail(key rune) {
	selecting := p.axqlSelecting()
	p.syncAXQLDetail()
	if !p.previewFocused || p.isPreviewLoading() || selecting && !p.axqlSelecting() {
		return
	}
	d := &p.axql.detail
	h := p.previewViewH()
	switch key {
	case 'v', 'V':
		d.selection.toggle(key, d.axqlPoint)
		return
	case 'y':
		p.yankAXQLDetail()
		return
	case 'h':
		d.goal = max(0, d.col-1)
	case 'l':
		_, d.goal = axqlGrapheme(view.StripANSI(p.preview[d.row]), d.col)
	case '0':
		d.goal = 0
	case '$':
		d.goal = len(p.preview[d.row]) * 2
	default:
		delta := axqlRowDelta(key, len(p.preview), h)
		d.row = clamp(d.row+delta, 0, len(p.preview)-1)
		if key == 'd' || key == 'u' {
			p.scrollPreview(delta)
		}
	}
	p.previewStick = false
	p.previewTop = scrollTop(d.row, p.previewTop, h)
	var end int
	d.col, end = axqlGrapheme(view.StripANSI(p.preview[d.row]), d.goal)
	if strings.ContainsRune("hl0$", key) {
		d.goal = d.col
	}
	if p.sc != nil {
		p.previewLeft = revealAXQLSpan(p.previewLeft, p.geometry().preview.w-1, d.col, end)
	}
}

func (d axqlDetailCursor) bounds() (lo, hi axqlPoint) {
	if d.selection.kind == 0 {
		return d.axqlPoint, d.axqlPoint
	}
	lo, hi = d.selection.anchor, d.axqlPoint
	if lo.row > hi.row || lo.row == hi.row && lo.col > hi.col {
		lo, hi = hi, lo
	}
	return lo, hi
}

func (d axqlDetailCursor) lineRange(row int, text string) (start, end int) {
	lo, hi := d.bounds()
	end = view.Width(text)
	if d.selection.kind != 'V' {
		if row == lo.row {
			start = lo.col
		}
		if row == hi.row {
			_, end = axqlGrapheme(text, hi.col)
		}
	}
	return start, end
}

func (p *picker) axqlDetailLine(row int, text string, width int) string {
	d := p.axql.detail
	lo, hi := d.bounds()
	left := p.previewLeft
	if row < lo.row || row > hi.row || p.isPreviewLoading() {
		return view.CellWindow(text, left, width)
	}
	plain := view.StripANSI(text)
	if plain == "" {
		plain = " "
	}
	start, end := d.lineRange(row, plain)
	cursor, cursorEnd := -1, -1
	if row == d.row {
		cursor, cursorEnd = axqlGrapheme(plain, d.col)
	}
	return axqlMarkedLine(view.CellWindow(plain, left, width), start-left, end-left, cursor-left, cursorEnd-left)
}
