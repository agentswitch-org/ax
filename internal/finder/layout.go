package finder

import (
	"slices"
	"strconv"
	"strings"

	"github.com/agentswitch-org/ax/internal/view"
)

type paneRect struct{ x, y, w, h int }

func (r paneRect) contains(x, y int) bool {
	return x >= r.x && y >= r.y && x < r.x+r.w && y < r.y+r.h
}

type paneGeometry struct {
	toolbar, header, list, divider, preview paneRect
	promptY                                 int
	sideBySide                              bool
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
	left := p.sidebarWidth()
	w, h := p.sc.cols-left, p.sc.rows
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
			toolbar: paneRect{left, 1, lw, 1}, header: paneRect{left, 2, lw, 1}, list: paneRect{left, 3, lw, max(h-3-helpRows, 0)},
			divider: paneRect{left + lw, 1, 1, h - 1 - helpRows}, preview: paneRect{left + lw + 1, 1, pw, h - 1 - helpRows},
			promptY: h - helpRows, sideBySide: true,
		}
	}
	available := max(h-4-helpRows, 0)
	percent := p.stackedPreviewPercent
	if percent == 0 {
		percent = 55
	}
	ph := clamp(available*clamp(percent, 1, 99)/100, min(3, available), max(available-3, min(3, available)))
	lh := max(available-ph, 0)
	return paneGeometry{
		toolbar: paneRect{left, 1, w, 1}, header: paneRect{left, 2, w, 1}, list: paneRect{left, 3, w, lh},
		divider: paneRect{left, lh + 3 + helpRows, w, 1}, preview: paneRect{left, lh + 4 + helpRows, w, ph},
		promptY: lh + 3,
	}
}

func (p *picker) resizeDivider(x, y int) {
	g := p.geometry()
	if g.sideBySide {
		available := p.sc.cols - g.header.x
		width := clamp(x-g.header.x, 40, available-33)
		p.sidePreviewPercent = clamp(((available-1-width)*100+available-2)/(available-1), 1, 99)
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
	p.saveCurrentPrefs()
	p.fixScroll()
	p.placePreview()
}

func originBadge(r locationRow, width int) string {
	if !r.IsTarget() || width < 4 {
		return ""
	}
	room := width - 2 // ← and a space
	parent, child := r.parentLabel(), r.label()
	path := r.path()
	if view.Width(path) > room {
		if room < 9 {
			path = view.Clip(child, room)
		} else {
			// Keep the child distinguishable even if its parent has a long name.
			pw := min(view.Width(parent), max(room/3, room-3-view.Width(child)))
			path = view.Clip(parent, pw) + " / " + view.Clip(child, room-pw-3)
		}
	}
	return view.ANSI("36", "← "+path)
}

func (p *picker) muxControlLabel() string {
	if p.locations.muxFilter != "" {
		return p.locations.muxFilter
	}
	muxes := p.locations.activeMuxes()
	if len(muxes) <= 1 {
		return ""
	}
	primary := muxes[0]
	if p.hostMux != "" && slices.Contains(muxes, p.hostMux) {
		primary = p.hostMux
	}
	return primary + " +" + strconv.Itoa(len(muxes)-1)
}

func (p *picker) singleMuxLabel() string {
	if p.muxControlLabel() != "" {
		return ""
	}
	backend := p.locations.backend()
	if backend == "" || backend == "composite" {
		if muxes := p.locations.activeMuxes(); len(muxes) > 0 {
			backend = muxes[0]
		} else {
			backend = p.hostMux
		}
	}
	return backend
}

func (p *picker) navbarParts() (string, string) {
	width := p.sc.cols
	suffix := originBadge(locationRow{Location: p.locations.origin}, width/3)
	if suffix != "" {
		suffix = "  " + suffix
	}
	if width-view.Width(suffix) < view.Width(view.NavbarBrand()) {
		suffix = ""
	}
	bodyWidth := width - view.Width(suffix)
	body := view.Navbar(p.modeName(), p.summary, p.statusSegment(), bodyWidth)
	return view.Pad(body, bodyWidth), suffix
}

func (p *picker) navbar() string {
	body, context := p.navbarParts()
	return body + context
}

func (p *picker) previewFooter(rect paneRect) []string {
	status := p.footerLine()
	s, ok := p.cur()
	if !ok || s.Model == "" || rect.w <= 2 || rect.h <= 1 {
		return []string{status}
	}
	label := strings.Join(strings.Fields(view.StripANSI(view.SessionModelLabel(s))), " ")
	if view.Width(status)+view.Width(label)+3 <= rect.w {
		return []string{status + view.ANSI("2", " · "+label)}
	}
	lines := []string{}
	if view.Width(label) > (rect.w-2)*(rect.h-2) {
		label = strings.Join(strings.Fields(view.StripANSI(s.Model)), " ")
	}
	for label != "" && len(lines) < rect.h-2 {
		line := view.Fit(label, rect.w-2)
		if line == "" {
			break
		}
		lines = append(lines, view.ANSI("2", "  "+line))
		label = label[len(line):]
	}
	return append(lines, status)
}

func (p *picker) frameLines() []string {
	help := p.helpLines()
	g := p.geometry()
	w, h := p.sc.cols, p.sc.rows
	p.fixScrollFor(max(g.list.h, 1))
	footer := p.previewFooter(g.preview)
	contentHeight := max(g.preview.h-len(footer), 0)
	p.placePreviewFor(contentHeight)
	p.listLeft, p.previewLeft = max(p.listLeft, 0), max(p.previewLeft, 0)
	if p.listLeft > 0 {
		p.listLeft = min(p.listLeft, p.listMaxLeftFor(g.list.w))
	}
	if p.previewLeft > 0 {
		p.previewLeft = min(p.previewLeft, p.previewMaxLeftFor(g.preview.w, contentHeight))
	}
	lines := make([]string, max(h, 0))
	put := func(y int, s string) {
		if y >= 0 && y < len(lines) {
			lines[y] = s
		}
	}
	put(0, p.navbar())
	put(g.toolbar.y, p.sessionsToolbarLine(g.toolbar.w))
	selected := p.selCol
	if p.previewFocused || p.locations.focused {
		selected = -1
	}
	put(g.header.y, view.CellWindow("  "+view.Columns(p.Config, selected, p.sortCol, p.sortDesc), p.listLeft, g.header.w))
	empty := p.emptyStateLines()
	emptyY := max(0, (g.list.h-len(empty))/2)
	for r := 0; r < g.list.h; r++ {
		mi := p.top + r
		line := ""
		switch {
		case mi < len(p.matches):
			line = p.rowLine(mi, g.list.w)
		case r == 0 && p.notice != "":
			line = view.Fit("  "+p.notice, g.list.w)
		case r >= emptyY && r-emptyY < len(empty):
			line = view.Fit(empty[r-emptyY], g.list.w)
			line = strings.Repeat(" ", max(0, (g.list.w-view.Width(line))/2)) + line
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
		put(g.divider.y, view.ANSI(color, strings.Repeat("─", max(w-g.header.x, 0))))
	}
	separator := view.ANSI(color, "│")
	for r := range g.preview.h {
		line, y, idx := "", g.preview.y+r, p.previewTop+r
		if r >= contentHeight {
			line = view.Fit(footer[r-contentHeight], g.preview.w)
		} else if idx >= 0 && idx < len(p.preview) {
			text := p.preview[idx]
			if idx == 1 && p.isPreviewLoading() && strings.HasPrefix(text, "  ") {
				text = "  " + view.ANSI("36", loadSpinner[p.frame%len(loadSpinner)]) + " " + strings.TrimPrefix(text, "  ")
			}
			line = " " + view.CellWindow(text, p.previewLeft, max(g.preview.w-1, 0))
		}
		if g.sideBySide {
			line = view.Pad(lines[y], g.list.w) + separator + line
		}
		put(y, line)
	}
	for i, line := range help {
		put(g.promptY+i, view.Fit(line, w-g.header.x))
	}
	if g.header.x > 0 {
		p.drawLocations(lines, g.header.x)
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
	return p.listMaxLeftFor(p.geometry().list.w)
}

func (p *picker) listMaxLeftFor(listW int) int {
	width := 2
	for i := 0; i < view.NumCols(p.Config); i++ {
		width += view.ColumnWidth(p.Config, i) + 1
	}
	return max(width-listW, 0)
}

func (p *picker) previewMaxLeft() int {
	g := p.geometry()
	return p.previewMaxLeftFor(g.preview.w, max(g.preview.h-len(p.previewFooter(g.preview)), 0))
}

func (p *picker) previewMaxLeftFor(previewW, viewH int) int {
	width := 0
	for i := p.previewTop; i < min(p.previewTop+viewH, len(p.preview)); i++ {
		if i >= 0 {
			width = max(width, view.Width(p.preview[i]))
		}
	}
	return max(width-previewW+1, 0)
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
