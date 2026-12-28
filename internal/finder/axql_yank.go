package finder

import (
	"errors"
	"strings"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/view"
)

const maxAXQLYankBytes = 4 << 20

var errAXQLYankSize = errors.New("selection exceeds 4 MiB; select fewer rows or columns")

// An asynchronous yank owns its builder. Only the picker may commit it to the
// clipboard, after checking the originating page and selection are still active.
type axqlColumnYank struct {
	page   *service.AXQLResponse
	lo, hi axqlPoint
	text   strings.Builder
}

func (y *axqlColumnYank) current(p *picker) bool {
	rs := p.axql.activeResult()
	resp, ok := p.axql.currentResp()
	if !ok || p.axql.focused || p.previewFocused || p.locations.focused || rs.isUpdate || rs.selection.kind != 'V' || &rs.pages[rs.pageIdx] != y.page {
		return false
	}
	lo, hi := rs.cellRange(len(resp.Rows))
	return lo == y.lo && hi == y.hi
}

func (y *axqlColumnYank) addRows(rows [][]any, previous bool) error {
	for _, row := range rows {
		if y.lo.col < 0 || y.hi.col >= len(row) {
			return errors.New("incomplete AXQL row; press r to refresh")
		}
		if previous {
			y.text.WriteByte('\n')
		}
		for col := y.lo.col; col <= y.hi.col; col++ {
			if col != y.lo.col {
				y.text.WriteByte('\t')
			}
			value := row[col]
			if s, ok := value.(string); ok && len(s) > maxAXQLYankBytes {
				return errAXQLYankSize
			}
			// Match the table's sanitized one-line representation, before
			// display clipping and padding. Never include group labels or ANSI.
			cell := formatAXQLValue(value)
			if len(cell) > maxAXQLYankBytes-y.text.Len() {
				return errAXQLYankSize
			}
			y.text.WriteString(cell)
		}
		previous = true
	}
	return nil
}

func (p *picker) yankAXQLGrid(rs *axqlResultSet, resp service.AXQLResponse) {
	lo, hi := rs.cellRange(len(resp.Rows))
	if lo.row < 0 || hi.row >= len(resp.Rows) || hi.col >= len(resp.Columns) {
		p.setAXQLError(errors.New("selection out of range; press r to refresh"))
		return
	}
	y := &axqlColumnYank{page: &rs.pages[rs.pageIdx], lo: lo, hi: hi}
	if rs.selection.kind == 'V' && !rs.isUpdate {
		if p.axql.inFlight || p.axql.focused || p.previewFocused || p.locations.focused {
			return
		}
		// No page-one replay and no permission escalation, even for a
		// malformed response or an earlier statement in a paused batch.
		if rs.pages[len(rs.pages)-1].NextCursor != "" {
			if _, err := axql.ParseReadOnlySelect(rs.stmt.Text, axql.ParseOptions{Limits: p.axqlParseLimits()}); err != nil || p.AXQL == nil {
				p.setAXQLError(errors.New("cannot verify read-only AXQL paging; press r to refresh"))
				return
			}
		}
		p.collectAXQLPages(rs, y)
		return
	}
	if err := y.addRows(resp.Rows[lo.row:hi.row+1], false); err != nil {
		p.setAXQLErrorAt(err, 0, "Copy failed: ")
		return
	}
	p.copyAXQLText(y.text.String())
}

func (p *picker) yankAXQLDetail() {
	d := p.axql.detail
	lo, hi := d.bounds()
	var b strings.Builder
	for row := lo.row; row <= hi.row; row++ {
		text := view.StripANSI(p.preview[row])
		start, end := d.lineRange(row, text)
		if row > lo.row {
			b.WriteByte('\n')
		}
		part := view.CellWindow(text, start, end-start)
		if len(part) > maxAXQLYankBytes-b.Len() {
			p.setAXQLErrorAt(errAXQLYankSize, 0, "Copy failed: ")
			return
		}
		b.WriteString(part)
	}
	p.copyAXQLText(b.String())
}
