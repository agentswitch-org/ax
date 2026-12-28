package finder

import (
	"cmp"
	"fmt"
	"strings"

	"github.com/agentswitch-org/ax/internal/pickerview"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/view"
)

// gridSource abstracts the main picker table so live native Sessions and
// arbitrary projected AXQL result sets share one rendering pipeline, viewport,
// horizontal scroll, and navigation model without leaking stale actions.
type gridSource interface {
	rowCount() int
	cursor() int
	setCursor(i int)
	top() int
	setTop(i int)
	left() int
	setLeft(x int)
	maxLeft(width int) int
	toolbarLine(width int) string
	headerLine(width int, focused bool) string
	bannerLines(width, listH int) []string
	rowLine(idx, width int, focused bool) string
	emptyLines() []string
	noticeText() string
}

type axqlDisplayRow struct {
	isHeader bool
	dataIdx  int
	header   string
	count    int
}

// axqlFormattedPage caches sanitized headers, dynamic widths, optional per-row
// group display rows, and pre-joined row strings for one AXQL response page so
// frame rendering is O(visible rows) instead of re-formatting every cell on
// every redraw.
type axqlFormattedPage struct {
	ready         bool
	cols          []string
	widths        []int
	starts        []int
	rendered      []string
	header        string
	tableW        int
	grouped       bool
	display       []axqlDisplayRow
	dataToDisplay []int
}

func formatAXQLPage(resp service.AXQLResponse) axqlFormattedPage {
	return formatAXQLPageWithGroups(resp, nil)
}

func formatAXQLPageWithGroups(resp service.AXQLResponse, groups []pickerview.GroupTuple) axqlFormattedPage {
	cols := make([]string, len(resp.Columns))
	widths := make([]int, len(resp.Columns))
	for i, c := range resp.Columns {
		clean := sanitizeAXQLDisplay(c)
		cols[i] = clean
		widths[i] = clamp(view.Width(clean), 4, 32)
	}

	cells := make([][]string, len(resp.Rows))
	for ri, row := range resp.Rows {
		rc := make([]string, len(cols))
		for ci := range cols {
			if ci < len(row) {
				rc[ci] = formatAXQLValue(row[ci])
			} else {
				rc[ci] = "NULL"
			}
			widths[ci] = clamp(max(widths[ci], view.Width(rc[ci])), 4, 36)
		}
		cells[ri] = rc
	}

	tableW := 0
	starts := make([]int, len(cols))
	var hdr strings.Builder
	for i, c := range cols {
		if i > 0 {
			hdr.WriteString("  ")
			tableW += 2
		}
		starts[i] = tableW
		tableW += widths[i]
		hdr.WriteString(view.Pad(view.Clip(c, widths[i]), widths[i]))
	}

	rendered := make([]string, len(cells))
	for ri, rc := range cells {
		var rb strings.Builder
		rb.Grow(tableW)
		for ci, cell := range rc {
			if ci > 0 {
				rb.WriteString("  ")
			}
			rb.WriteString(view.Pad(view.Clip(cell, widths[ci]), widths[ci]))
		}
		rendered[ri] = rb.String()
	}

	fp := axqlFormattedPage{
		ready:    true,
		cols:     cols,
		widths:   widths,
		starts:   starts,
		rendered: rendered,
		header:   hdr.String(),
		tableW:   tableW,
	}
	if len(groups) > 0 && len(groups) == len(resp.Rows) {
		fp.grouped = true
		fp.dataToDisplay = make([]int, len(resp.Rows))
		fp.display = make([]axqlDisplayRow, 0, len(resp.Rows)+8)
		for i := 0; i < len(groups); {
			key := groups[i].Key
			j := i + 1
			for j < len(groups) && groups[j].Key == key {
				j++
			}
			label := formatGroupTupleLabel(groups[i])
			fp.display = append(fp.display, axqlDisplayRow{
				isHeader: true,
				dataIdx:  -1,
				header:   label,
				count:    j - i,
			})
			for di := i; di < j; di++ {
				fp.dataToDisplay[di] = len(fp.display)
				fp.display = append(fp.display, axqlDisplayRow{
					isHeader: false,
					dataIdx:  di,
				})
			}
			i = j
		}
	}
	return fp
}

func formatGroupTupleLabel(gt pickerview.GroupTuple) string {
	if len(gt.Labels) == 0 {
		return "(none)"
	}
	parts := make([]string, len(gt.Labels))
	for i, lbl := range gt.Labels {
		clean := sanitizeAXQLDisplay(lbl)
		if clean == "" {
			clean = "(none)"
		}
		parts[i] = clean
	}
	return strings.Join(parts, " · ")
}

func (rs *axqlResultSet) formattedPage() axqlFormattedPage {
	if rs == nil || len(rs.pages) == 0 || rs.pageIdx < 0 || rs.pageIdx >= len(rs.pages) {
		return axqlFormattedPage{}
	}
	if len(rs.pageCache) < len(rs.pages) {
		grown := make([]axqlFormattedPage, len(rs.pages))
		copy(grown, rs.pageCache)
		rs.pageCache = grown
	}
	if !rs.pageCache[rs.pageIdx].ready {
		var groups []pickerview.GroupTuple
		if rs.pageIdx < len(rs.pageGroups) {
			groups = rs.pageGroups[rs.pageIdx]
		}
		rs.pageCache[rs.pageIdx] = formatAXQLPageWithGroups(rs.pages[rs.pageIdx], groups)
		rs.formatRuns++
	}
	return rs.pageCache[rs.pageIdx]
}

// sessionGrid adapts the native live Sessions picker directly to gridSource,
// keeping the existing O(visible rows) fast path and internal/view formatting.
type sessionGrid struct{ p *picker }

func (g sessionGrid) rowCount() int     { return len(g.p.matches) }
func (g sessionGrid) cursor() int       { return g.p.cursor }
func (g sessionGrid) setCursor(i int)   { g.p.cursor = i }
func (g sessionGrid) top() int          { return g.p.top }
func (g sessionGrid) setTop(i int)      { g.p.top = i }
func (g sessionGrid) left() int         { return g.p.listLeft }
func (g sessionGrid) setLeft(x int)     { g.p.listLeft = x }
func (g sessionGrid) maxLeft(w int) int { return g.p.listMaxLeftFor(w) }

func (g sessionGrid) toolbarLine(w int) string { return g.p.sessionsToolbarLine(w) }

func (g sessionGrid) headerLine(w int, focused bool) string {
	selected := g.p.selCol
	if !focused {
		selected = -1
	}
	return view.CellWindow("  "+view.Columns(g.p.Config, selected, g.p.sortCol, g.p.sortDesc), g.p.listLeft, w)
}

func (g sessionGrid) bannerLines(int, int) []string { return nil }

func (g sessionGrid) rowLine(idx, w int, _ bool) string { return g.p.rowLine(idx, w) }

func (g sessionGrid) emptyLines() []string { return g.p.emptyStateLines() }

func (g sessionGrid) noticeText() string { return g.p.currentNotice() }

// axqlGrid adapts any projected AXQL result set (sessions, locations, hosts,
// messages, joins, aggregates, UPDATE/CREATE previews) to the shared grid.
type axqlGrid struct {
	p    *picker
	rs   *axqlResultSet
	resp service.AXQLResponse
	fp   axqlFormattedPage
}

func (g axqlGrid) rowCount() int {
	if g.fp.grouped {
		return len(g.fp.display)
	}
	return len(g.resp.Rows)
}

func (g axqlGrid) cursor() int {
	if g.rs == nil {
		return 0
	}
	if g.fp.grouped {
		if len(g.fp.dataToDisplay) == 0 {
			return 0
		}
		di := clamp(g.rs.rowCursor, 0, len(g.fp.dataToDisplay)-1)
		return g.fp.dataToDisplay[di]
	}
	return g.rs.rowCursor
}

func (g axqlGrid) setCursor(i int) {
	if g.rs == nil {
		return
	}
	if !g.fp.grouped {
		g.rs.rowCursor = i
		return
	}
	if len(g.fp.display) == 0 {
		g.rs.rowCursor = 0
		return
	}
	idx := clamp(i, 0, len(g.fp.display)-1)
	if !g.fp.display[idx].isHeader {
		g.rs.rowCursor = g.fp.display[idx].dataIdx
		return
	}
	for k := idx + 1; k < len(g.fp.display); k++ {
		if !g.fp.display[k].isHeader {
			g.rs.rowCursor = g.fp.display[k].dataIdx
			return
		}
	}
	for k := idx - 1; k >= 0; k-- {
		if !g.fp.display[k].isHeader {
			g.rs.rowCursor = g.fp.display[k].dataIdx
			return
		}
	}
	g.rs.rowCursor = 0
}

func (g axqlGrid) top() int {
	if g.rs == nil {
		return 0
	}
	return g.rs.rowTop
}

func (g axqlGrid) setTop(i int) {
	if g.rs != nil {
		g.rs.rowTop = i
	}
}

func (g axqlGrid) left() int {
	if g.rs == nil {
		return 0
	}
	return g.rs.tableLeft
}

func (g axqlGrid) setLeft(x int) {
	if g.rs != nil {
		g.rs.tableLeft = x
	}
}

func (g axqlGrid) maxLeft(w int) int {
	return max(0, g.fp.tableW-max(0, w-2))
}

func (g axqlGrid) toolbarLine(w int) string {
	if g.rs == nil {
		return view.Fit("  AXQL · Run a statement to see results", w)
	}
	return g.p.axqlResultsToolbarLine(g.rs, g.resp, g.maxLeft(w), w)
}

func (g axqlGrid) headerLine(w int, _ bool) string {
	if len(g.fp.cols) == 0 {
		return ""
	}
	line := "  " + view.CellWindow(g.fp.header, g.left(), max(0, w-2))
	return view.ANSI("1;36", view.Fit(line, w))
}

func (g axqlGrid) bannerLines(w, listH int) []string {
	if g.rs == nil || !g.rs.isUpdate || g.resp.Preview == "" || listH < 2 || w <= 2 {
		return nil
	}
	maxLines := 1
	if listH >= 6 {
		maxLines = 2
	}
	if listH >= 10 {
		maxLines = 3
	}
	maxLines = min(maxLines, listH-1)
	wrapped := wrapAXQLText("  ", "  ", g.resp.Preview, w)
	if len(wrapped) > maxLines {
		wrapped = wrapped[:maxLines]
		wrapped[maxLines-1] = view.Clip(wrapped[maxLines-1], w)
	}
	style := "1;33"
	if g.rs.appliedDone {
		style = "1;32"
	}
	out := make([]string, len(wrapped))
	for i, ln := range wrapped {
		out[i] = view.ANSI(style, view.Fit(ln, w))
	}
	return out
}

func (g axqlGrid) rowLine(idx, w int, focused bool) string {
	if g.fp.grouped {
		if idx < 0 || idx >= len(g.fp.display) {
			return ""
		}
		item := g.fp.display[idx]
		if item.isHeader {
			countStr := fmt.Sprintf("%d row%s", item.count, plural(item.count))
			hdr := "  " + view.ANSI("1;36", "▾ "+item.header) + "  " + view.ANSI(axqlMutedStyle, countStr)
			return view.Fit(hdr, w)
		}
		idx = item.dataIdx
	}
	if idx < 0 || idx >= len(g.fp.rendered) {
		return ""
	}
	body := view.CellWindow(g.fp.rendered[idx], g.left(), max(0, w-2))
	gutter := "  "
	if idx == g.rs.rowCursor {
		gutter = "› "
	}
	if focused && len(g.fp.widths) > 0 {
		lo, hi := g.rs.cellRange(len(g.resp.Rows))
		if idx >= lo.row && idx <= hi.row {
			start := g.fp.starts[lo.col] - g.left()
			end := g.fp.starts[hi.col] + g.fp.widths[hi.col] - g.left()
			cursor, cursorEnd := -1, -1
			if idx == g.rs.rowCursor {
				cursor = g.fp.starts[g.rs.colCursor] - g.left()
				cursorEnd = cursor + g.fp.widths[g.rs.colCursor]
			}
			body = axqlMarkedLine(body, start, end, cursor, cursorEnd)
		}
	}
	if idx == g.rs.rowCursor && !focused {
		return view.HighlightRow(gutter+body, w, false)
	}
	return view.Fit(gutter+body, w)
}

func (g axqlGrid) emptyLines() []string {
	if g.rs == nil || len(g.resp.Rows) > 0 {
		return nil
	}
	return []string{view.ANSI(axqlMutedStyle, "(0 rows)")}
}

func (g axqlGrid) noticeText() string {
	if g.p.axql.open {
		// Notice and error are already surfaced inside the visible editor pane.
		return ""
	}
	if g.p.axql.errText != "" {
		return view.ANSI("1;31", "Error: "+g.p.axql.errText)
	}
	return cmp.Or(g.p.axql.notice, g.p.currentNotice())
}

func (p *picker) activeGrid() gridSource {
	if p.inAXQL() {
		rs := p.axql.activeResult()
		resp, _ := p.axql.currentResp()
		return axqlGrid{
			p:    p,
			rs:   rs,
			resp: resp,
			fp:   rs.formattedPage(),
		}
	}
	return sessionGrid{p: p}
}

func (p *picker) fixGridScroll(g gridSource, height int) {
	n := g.rowCount()
	if n <= 0 {
		g.setCursor(0)
		g.setTop(0)
		return
	}
	if ag, ok := g.(axqlGrid); ok && ag.fp.grouped && ag.rs != nil {
		if len(ag.resp.Rows) == 0 {
			ag.rs.rowCursor = 0
			ag.setTop(0)
			return
		}
		ag.rs.rowCursor = clamp(ag.rs.rowCursor, 0, len(ag.resp.Rows)-1)
		cur := ag.cursor()
		top := scrollTop(cur, min(ag.top(), n-height), max(1, height))
		if height > 1 && cur > 0 && top == cur && ag.fp.display[cur-1].isHeader {
			top = cur - 1
		}
		ag.setTop(max(0, top))
		return
	}
	cur := clamp(g.cursor(), 0, n-1)
	g.setCursor(cur)
	g.setTop(scrollTop(cur, min(g.top(), n-height), max(1, height)))
}

func (p *picker) gridBannerHeight(g paneGeometry) int {
	if !p.axqlResultsActive() {
		return 0
	}
	return len(p.activeGrid().bannerLines(g.list.w, g.list.h))
}

func (p *picker) gridListHeight() int {
	if p.sc == nil {
		return 24
	}
	g := p.geometry()
	return max(g.list.h-p.gridBannerHeight(g), 1)
}

func (p *picker) gridMove(delta int) {
	if !p.axqlResultsActive() {
		p.move(delta)
		return
	}
	g := p.activeGrid()
	if ag, ok := g.(axqlGrid); ok && ag.fp.grouped && ag.rs != nil {
		dataN := len(ag.resp.Rows)
		if dataN == 0 {
			return
		}
		prev := ag.rs.rowCursor
		next := clamp(prev+delta, 0, dataN-1)
		if next != prev {
			p.axql.errText, p.axql.errHint, p.axql.notice = "", "", ""
		}
		ag.rs.rowCursor = next
		p.fixGridScroll(ag, p.gridListHeight())
		p.syncAXQLPreview()
		return
	}
	n := g.rowCount()
	if n == 0 {
		return
	}
	prev := g.cursor()
	next := clamp(prev+delta, 0, n-1)
	if next != prev {
		p.axql.errText, p.axql.errHint, p.axql.notice = "", "", ""
	}
	g.setCursor(next)
	p.fixGridScroll(g, p.gridListHeight())
	p.syncAXQLPreview()
}

func (p *picker) gridPan(delta int) {
	g := p.activeGrid()
	w := 80
	if p.sc != nil {
		w = p.geometry().list.w
	}
	g.setLeft(clamp(g.left()+delta, 0, g.maxLeft(w)))
}
