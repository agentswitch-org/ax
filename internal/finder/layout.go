package finder

import (
	"slices"
	"strconv"
	"strings"

	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

type paneRect struct{ x, y, w, h int }

func (r paneRect) contains(x, y int) bool {
	return x >= r.x && y >= r.y && x < r.x+r.w && y < r.y+r.h
}

type paneGeometry struct {
	editor, editorDiv                       paneRect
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

	var edRect, edDivRect paneRect
	bodyY := 1
	if p.axql.open && h > 1 && w > 0 {
		mainH := max(h-1, 0)
		minTableH := 2 + 2 + helpRows // toolbar + header + >=2 list rows + hint bar
		edH := max(h/3, 6)
		if p.axql.terminal != nil && p.axql.terminal.name == "nano" {
			// Pico needs room for its prompts and shortcut rows.
			edH = max(edH, 10)
		}
		edDivH := 1
		if mainH-edDivH-minTableH < edH {
			edDivH = 0
		}
		maxEdH := max(0, mainH-edDivH-minTableH)
		if maxEdH == 0 {
			maxEdH = max(0, mainH-(2+1+helpRows))
		}
		if maxEdH == 0 && mainH >= 2 {
			edH = 1
		} else {
			edH = min(edH, maxEdH)
		}
		if edH > 0 {
			edRect = paneRect{left, 1, w, edH}
			if edDivH > 0 {
				edDivRect = paneRect{left, 1 + edH, w, 1}
			}
			bodyY = 1 + edH + edDivH
		}
	}

	remH := max(h-bodyY, 0)
	if p.layoutMode() == "side-by-side" && w >= 81 && remH >= 4+helpRows && h >= 8 {
		percent := p.sidePreviewPercent
		if percent == 0 {
			percent = 45
		}
		pw := clamp((w-1)*clamp(percent, 1, 99)/100, 32, w-1-40)
		lw := w - 1 - pw
		return paneGeometry{
			editor: edRect, editorDiv: edDivRect,
			toolbar: paneRect{left, bodyY, lw, 1}, header: paneRect{left, bodyY + 1, lw, 1}, list: paneRect{left, bodyY + 2, lw, max(remH-2-helpRows, 0)},
			divider: paneRect{left + lw, bodyY, 1, max(remH-helpRows, 0)}, preview: paneRect{left + lw + 1, bodyY, pw, max(remH-helpRows, 0)},
			promptY: h - helpRows, sideBySide: true,
		}
	}

	contentRem := max(remH-2-helpRows, 0)
	if edRect.h > 0 && contentRem < 5 {
		return paneGeometry{
			editor: edRect, editorDiv: edDivRect,
			toolbar: paneRect{left, bodyY, w, 1}, header: paneRect{left, bodyY + 1, w, 1}, list: paneRect{left, bodyY + 2, w, contentRem},
			promptY: bodyY + 2 + contentRem,
		}
	}
	available := max(contentRem-1, 0)
	percent := p.stackedPreviewPercent
	if percent == 0 {
		percent = 55
	}
	minSide := min(3, available)
	if edRect.h > 0 && available < 6 {
		minSide = min(2, available/2)
	}
	ph := clamp(available*clamp(percent, 1, 99)/100, minSide, max(available-minSide, minSide))
	lh := max(available-ph, 0)
	return paneGeometry{
		editor: edRect, editorDiv: edDivRect,
		toolbar: paneRect{left, bodyY, w, 1}, header: paneRect{left, bodyY + 1, w, 1}, list: paneRect{left, bodyY + 2, w, lh},
		divider: paneRect{left, bodyY + 2 + lh + helpRows, w, 1}, preview: paneRect{left, bodyY + 3 + lh + helpRows, w, ph},
		promptY: bodyY + 2 + lh,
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
	if p.axqlResultsActive() {
		p.fixGridScroll(p.activeGrid(), p.gridListHeight())
		p.syncAXQLPreview()
		return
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
	if rs := p.axql.activeResult(); rs != nil {
		rs.tableLeft = 0
	}
	p.saveCurrentPrefs()
	if p.axqlResultsActive() {
		p.fixGridScroll(p.activeGrid(), p.gridListHeight())
		p.syncAXQLPreview()
		return
	}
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
	tabs, _ := p.modeHeader(-1)
	width := max(0, p.sc.cols-view.Width(tabs))
	suffix := originBadge(locationRow{Location: p.locations.origin}, width/3)
	if suffix != "" {
		suffix = "  " + suffix
	}
	if width-view.Width(suffix) < view.Width(view.NavbarBrand()) {
		suffix = ""
	}
	bodyWidth := width - view.Width(suffix)
	body := view.Navbar(p.modeName(), p.summary, p.statusSegment(), bodyWidth)
	return view.Fit(tabs+view.Pad(body, bodyWidth), p.sc.cols), suffix
}

func (p *picker) navbar() string {
	body, context := p.navbarParts()
	return body + context
}

func (p *picker) previewFooter(rect paneRect) []string {
	if p.axqlResultsActive() {
		return p.axqlPreviewFooter(rect)
	}
	status := p.footerLine()
	s, ok := p.cur()
	if !ok {
		return []string{status}
	}
	history := p.clientFooter(s, rect.w, rect.h-2)
	rect.h -= len(history)
	return append(history, p.statusFooter(rect, status, s)...)
}

func (p *picker) statusFooter(rect paneRect, status string, s session.Session) []string {
	if s.Model == "" || rect.w <= 2 || rect.h <= 1 {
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
	g := p.geometry()
	if p.axqlResultsActive() && p.previewFocused {
		p.syncAXQLDetail()
	}
	help := p.helpLines()
	w, h := p.sc.cols, p.sc.rows
	grid := p.activeGrid()
	gridFocused := !p.previewFocused && !p.locations.focused && !p.axql.focused
	banner := grid.bannerLines(g.list.w, g.list.h)
	dataH := max(g.list.h-len(banner), 0)
	p.fixGridScroll(grid, max(dataH, 1))
	if ag, ok := grid.(axqlGrid); ok && ag.rs != nil {
		ag.rs.revealCell(ag.fp, g.list.w)
	}
	left := clamp(grid.left(), 0, grid.maxLeft(g.list.w))
	grid.setLeft(left)

	var footer []string
	contentHeight := 0
	if g.preview.h > 0 {
		footer = p.previewFooter(g.preview)
		contentHeight = max(g.preview.h-len(footer), 0)
		p.placePreviewFor(contentHeight)
		p.previewLeft = max(p.previewLeft, 0)
		if p.previewLeft > 0 {
			p.previewLeft = min(p.previewLeft, p.previewMaxLeftFor(g.preview.w, contentHeight))
		}
	}

	lines := make([]string, max(h, 0))
	put := func(y int, s string) {
		if y >= 0 && y < len(lines) {
			lines[y] = s
		}
	}
	put(0, p.navbar())
	if g.editor.h > 0 {
		for i, ln := range p.renderAXQLEditorPane(g.editor.w, g.editor.h) {
			put(g.editor.y+i, ln)
		}
		if g.editorDiv.h > 0 {
			edColor := "90"
			if p.axql.focused {
				edColor = "36"
			}
			put(g.editorDiv.y, view.ANSI(edColor, strings.Repeat("─", max(g.editorDiv.w, 0))))
		}
	}

	put(g.toolbar.y, grid.toolbarLine(g.toolbar.w))
	put(g.header.y, grid.headerLine(g.header.w, gridFocused))
	for i, ln := range banner {
		put(g.list.y+i, ln)
	}
	empty := grid.emptyLines()
	notice := grid.noticeText()
	emptyY := max(0, (dataH-len(empty))/2)
	rowCount := grid.rowCount()
	top := grid.top()
	for r := 0; r < dataH; r++ {
		mi := top + r
		line := ""
		switch {
		case mi < rowCount:
			line = grid.rowLine(mi, g.list.w, gridFocused)
		case r == 0 && notice != "":
			line = view.Fit("  "+notice, g.list.w)
		case r >= emptyY && r-emptyY < len(empty):
			line = view.Fit(empty[r-emptyY], g.list.w)
			line = strings.Repeat(" ", max(0, (g.list.w-view.Width(line))/2)) + line
		}
		put(g.list.y+len(banner)+r, line)
	}
	if !p.axqlResultsActive() && p.gesture.target == "column" {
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
	if g.preview.h > 0 {
		color := "90"
		if p.previewFocused || p.gesture.target == "divider" {
			color = "36"
		}
		if !g.sideBySide && g.divider.h > 0 {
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
				if p.axqlResultsActive() && p.previewFocused {
					line = " " + p.axqlDetailLine(idx, text, max(g.preview.w-1, 0))
				} else {
					line = " " + view.CellWindow(text, p.previewLeft, max(g.preview.w-1, 0))
				}
			}
			if p.axql.open && !p.axqlResultsActive() {
				line = ""
			}
			if g.sideBySide {
				line = view.Pad(lines[y], g.list.w) + separator + line
			}
			put(y, line)
		}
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
