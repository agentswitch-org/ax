package finder

import (
	"strings"

	"github.com/agentswitch-org/ax/internal/view"
)

type paneRect struct{ x, y, w, h int }

func (r paneRect) contains(x, y int) bool {
	return x >= r.x && y >= r.y && x < r.x+r.w && y < r.y+r.h
}

type paneGeometry struct {
	header, list, divider, preview paneRect
	promptY                        int
	sideBySide                     bool
}

func (p *picker) layoutMode() string {
	if p.layout != "" {
		return p.layout
	}
	if p.Config.Layout == "side-by-side" {
		return p.Config.Layout
	}
	return "stacked"
}

func (p *picker) geometry() paneGeometry {
	w, h := p.sc.cols, p.sc.rows
	helpRows := 1
	if p.mode != mNormal {
		helpRows++
	}
	if p.layoutMode() == "side-by-side" && w >= 81 && h >= 8 {
		percent := p.sidePreviewPercent
		if percent == 0 {
			percent = 45
		}
		pw := clamp((w-1)*clamp(percent, 1, 99)/100, 32, w-1-40)
		lw := w - 1 - pw
		return paneGeometry{
			header: paneRect{0, 1, lw, 1}, list: paneRect{0, 2, lw, h - 2 - helpRows},
			divider: paneRect{lw, 1, 1, h - 1 - helpRows}, preview: paneRect{lw + 1, 1, pw, h - 1 - helpRows},
			promptY: h - helpRows, sideBySide: true,
		}
	}
	available := max(h-3-helpRows, 0)
	percent := p.stackedPreviewPercent
	if percent == 0 {
		percent = 55
	}
	ph := clamp(available*clamp(percent, 1, 99)/100, min(3, available), max(available-3, min(3, available)))
	lh := max(available-ph, 0)
	return paneGeometry{
		header: paneRect{0, 1, w, 1}, list: paneRect{0, 2, w, lh},
		divider: paneRect{0, lh + 2 + helpRows, w, 1}, preview: paneRect{0, lh + 3 + helpRows, w, ph},
		promptY: lh + 2,
	}
}

func (p *picker) resizeDivider(x, y int) {
	g := p.geometry()
	if g.sideBySide {
		width := clamp(x, 40, p.sc.cols-33)
		p.sidePreviewPercent = clamp(((p.sc.cols-1-width)*100+p.sc.cols-2)/(p.sc.cols-1), 1, 99)
	} else if available := g.list.h + g.preview.h; available >= 6 {
		ph := clamp(p.sc.rows-y-1, 3, available-3)
		p.stackedPreviewPercent = clamp((ph*100+available-1)/available, 1, 99)
	}
	p.fixScroll()
	p.placePreview()
}

func (p *picker) toggleLayout() {
	p.cancelMouse()
	if p.layoutMode() == "side-by-side" {
		p.layout = "stacked"
	} else {
		p.layout = "side-by-side"
	}
	p.listLeft, p.previewLeft = 0, 0
	p.fixScroll()
	p.placePreview()
}

func (p *picker) frameLines() []string {
	help := p.helpLines()
	g := p.geometry()
	w, h := p.sc.cols, p.sc.rows
	p.fixScroll()
	p.placePreview()
	p.listLeft, p.previewLeft = max(p.listLeft, 0), max(p.previewLeft, 0)
	if p.listLeft > 0 {
		p.listLeft = min(p.listLeft, p.listMaxLeft())
	}
	if p.previewLeft > 0 {
		p.previewLeft = min(p.previewLeft, p.previewMaxLeft())
	}
	lines := make([]string, max(h, 0))
	put := func(y int, s string) {
		if y >= 0 && y < len(lines) {
			lines[y] = s
		}
	}
	put(0, view.Fit(view.Navbar(p.modeName(), p.summary, p.statusSegment(), w), w))
	selected := p.selCol
	if p.previewFocused {
		selected = -1
	}
	put(g.header.y, view.CellWindow("  "+view.Columns(p.Config, selected, p.sortCol, p.sortDesc), p.listLeft, g.header.w))
	empty := p.emptyStateLines()
	for r := 0; r < g.list.h; r++ {
		mi := p.top + r
		line := ""
		switch {
		case mi < len(p.matches):
			line = p.rowLine(mi, g.list.w)
		case r == 0 && p.notice != "":
			line = view.Fit("  "+p.notice, g.list.w)
		case len(empty) > 0 && r >= 1 && r-1 < len(empty):
			line = view.Fit(empty[r-1], g.list.w)
		}
		put(g.list.y+r, line)
	}
	if p.gesture.target == "column" {
		x := 2 - p.listLeft
		for i := 0; i <= p.gesture.index; i++ {
			x += view.ColumnWidth(p.Config, i) + 1
		}
		x--
		if x >= 0 && x < g.list.w {
			for y := g.header.y; y < min(g.list.y+g.list.h, h); y++ {
				lines[y] = view.Pad(view.CellWindow(lines[y], 0, x), x) + view.ANSI("1;36", "│") + view.CellWindow(lines[y], x+1, g.list.w-x-1)
			}
		}
	}
	color := "90"
	if p.previewFocused || p.gesture.target == "divider" {
		color = "36"
	}
	if !g.sideBySide {
		put(g.divider.y, view.ANSI(color, strings.Repeat("─", max(w, 0))))
	}
	separator := view.ANSI(color, "│")
	for r := range g.preview.h {
		line, y, idx := "", g.preview.y+r, p.previewTop+r
		if r == g.preview.h-1 {
			line = view.Fit(p.footerLine(), g.preview.w)
		} else if idx >= 0 && idx < len(p.preview) {
			line = " " + view.CellWindow(p.preview[idx], p.previewLeft, max(g.preview.w-1, 0))
		}
		if g.sideBySide {
			line = view.Pad(lines[y], g.list.w) + separator + line
		}
		put(y, line)
	}
	for i, line := range help {
		put(g.promptY+i, view.Fit(line, w))
	}
	return lines
}

func (p *picker) helpLines() []string {
	if p.mode != mNormal {
		return []string{p.promptLine(), p.hintLine()}
	}
	return []string{p.hintLine()}
}

func (p *picker) listMaxLeft() int {
	width := 2
	for i := 0; i < view.NumCols(p.Config); i++ {
		width += view.ColumnWidth(p.Config, i) + 1
	}
	return max(width-p.geometry().list.w, 0)
}

func (p *picker) previewMaxLeft() int {
	width := 0
	for i := p.previewTop; i < min(p.previewTop+p.previewViewH(), len(p.preview)); i++ {
		if i >= 0 {
			width = max(width, view.Width(p.preview[i]))
		}
	}
	return max(width-p.geometry().preview.w+1, 0)
}

func (p *picker) revealColumn() {
	if p.sc == nil {
		return
	}
	x := 2
	for i := 0; i < p.selCol; i++ {
		x += view.ColumnWidth(p.Config, i) + 1
	}
	w := p.geometry().list.w
	if x < p.listLeft {
		p.listLeft = x
	}
	if end := x + min(view.ColumnWidth(p.Config, p.selCol), w); end > p.listLeft+w {
		p.listLeft = end - w
	}
}
