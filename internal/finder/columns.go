package finder

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/fuzzy"
	"github.com/agentswitch-org/ax/internal/view"
)

const (
	colWidthMin  = 2
	colWidthMax  = 240
	colWidthStep = 2
)

type colRow struct {
	key     string
	label   string
	help    string
	visible bool
	width   int
}

func clampColW(w int) int {
	return min(max(w, colWidthMin), colWidthMax)
}

func (p *picker) widthOf(ci view.ColInfo) int {
	if w, ok := p.Config.ColWidths[ci.Key]; ok && w > 0 {
		return clampColW(w)
	}
	return ci.Width
}

func (p *picker) colRows(order []string, settings func(view.ColInfo) (bool, int)) []colRow {
	universe := view.AllColumns(p.Config)
	info := make(map[string]view.ColInfo, len(universe))
	keys := append([]string(nil), order...)
	for _, ci := range universe {
		info[ci.Key] = ci
		keys = append(keys, ci.Key)
	}
	var rows []colRow
	for _, key := range keys {
		key = view.ColKey(key)
		if ci, ok := info[key]; ok {
			visible, width := settings(ci)
			rows = append(rows, colRow{ci.Key, ci.Label, ci.Help, visible, width})
			delete(info, key)
		}
	}
	return rows
}

func (p *picker) currentColRows() []colRow {
	cols := view.WithDefaultColumns(p.Config).Columns
	order := cols
	if len(p.colPrefs) > 0 {
		order = make([]string, 0, len(p.colPrefs)+len(cols))
		for _, pref := range p.colPrefs {
			order = append(order, pref.Key)
		}
		order = append(order, cols...)
	}
	visible := map[string]bool{}
	for _, key := range cols {
		visible[view.ColKey(key)] = true
	}
	return p.colRows(order, func(ci view.ColInfo) (bool, int) {
		return visible[ci.Key], p.widthOf(ci)
	})
}

func (p *picker) defaultColRows() []colRow {
	overrides := map[string]config.ColumnDefault{}
	var order []string
	for _, cd := range p.Config.ColumnDefaults {
		key := view.ColKey(cd.Key)
		order = append(order, key)
		overrides[key] = cd
	}
	return p.colRows(order, func(ci view.ColInfo) (bool, int) {
		visible, width := ci.DefaultVisible, ci.Width
		if override, ok := overrides[ci.Key]; ok {
			if override.Visible != nil {
				visible = *override.Visible
			}
			if override.Width > 0 {
				width = clampColW(override.Width)
			}
		}
		return visible, width
	})
}

func (p *picker) savedColRows() []colRow {
	saved := map[string]colPref{}
	var order []string
	for _, pref := range p.colPrefs {
		key := view.ColKey(pref.Key)
		if _, exists := saved[key]; !exists {
			order = append(order, key)
			saved[key] = pref
		}
	}
	rows := p.colRows(order, func(ci view.ColInfo) (bool, int) {
		if pref, ok := saved[ci.Key]; ok {
			width := pref.Width
			if width <= 0 {
				width = ci.Width
			}
			return pref.Visible, clampColW(width)
		}
		return ci.DefaultVisible, ci.Width
	})
	return rows
}

func (p *picker) setColLayout(rows []colRow) {
	var cols []string
	widths := make(map[string]int, len(rows))
	for _, r := range rows {
		if r.visible {
			cols = append(cols, r.key)
		}
		widths[r.key] = clampColW(r.width)
	}
	p.Config.Columns = cols
	p.Config.ColWidths = widths
}

func (p *picker) applySavedColLayout() {
	if len(p.colPrefs) == 0 && len(p.Config.ColumnDefaults) == 0 {
		return
	}
	if len(p.colPrefs) > 0 {
		p.setColLayout(p.savedColRows())
	} else {
		p.setColLayout(p.defaultColRows())
	}
}

func (p *picker) applyColRows(rows []colRow) bool {
	ref := p.cursorRef()
	sortKey, selKey := view.ColumnKey(p.Config, p.sortCol), view.ColumnKey(p.Config, p.selCol)
	previous := p.colPrefs
	p.colPrefs = make([]colPref, 0, len(rows))
	for _, r := range rows {
		p.colPrefs = append(p.colPrefs, colPref{Key: r.key, Visible: r.visible, Width: clampColW(r.width)})
	}
	if !p.saveCurrentPrefs() {
		p.colPrefs = previous
		return false
	}
	p.setColLayout(rows)
	p.applyExpandedCols()
	p.restoreColumns(sortKey, selKey)
	p.rowText = map[columnTextKey]string{}
	p.applySort()
	p.recomputeKeeping(ref)
	return true
}

func (p *picker) baseColRows() []colRow {
	base := *p
	if len(p.expandedCols) > 0 {
		base.Config.ColWidths = nil
		base.applySavedColLayout()
	}
	return base.currentColRows()
}

func (p *picker) resizeColumn(delta int) {
	key := view.ColumnKey(p.Config, p.selCol)
	rows := p.baseColRows()
	for i := range rows {
		if rows[i].key == key {
			rows[i].width = clampColW(view.ColumnWidth(p.Config, p.selCol) + delta)
			delete(p.expandedCols, key)
			if !p.applyColRows(rows) {
				return
			}
			p.revealColumn()
			p.flash(fmt.Sprintf("%s width %d", rows[i].label, rows[i].width))
			return
		}
	}
}

func (p *picker) columnPreview(rows []colRow, expanded map[string]bool, selected string) picker {
	preview := *p
	preview.locations.activity = nil // summarize rebuilds this map in place
	preview.Config.Columns = slices.Clone(p.Config.Columns)
	preview.Config.ColWidths = maps.Clone(p.Config.ColWidths)
	preview.setColLayout(rows)
	preview.expandedCols = maps.Clone(expanded)
	preview.applyExpandedCols()
	preview.sortCol = view.ColumnIndex(preview.Config, view.ColumnKey(p.Config, p.sortCol))
	preview.selCol = view.ColumnIndex(preview.Config, selected)
	if preview.selCol >= 0 {
		preview.revealColumn()
	}
	if preview.summary.ShowCost != (view.ColumnIndex(preview.Config, "cost") >= 0) {
		grouped := p.mode == mNormal && p.groupBy != ""
		if grouped {
			preview.matches = nil
			for _, group := range p.groupRows {
				preview.matches = append(preview.matches, group.members...)
			}
		}
		preview.summarize()
		if grouped {
			preview.groupMatches()
		}
	}
	return preview
}

func (p *picker) columnEditor() {
	rows := p.currentColRows()
	base := p.baseColRows()
	expanded := maps.Clone(p.expandedCols)
	menu := &menuState{filter: initialFilterMode(p.Config.PopupVimOn()), controls: []menuControl{
		{"Ctrl-U clear", ev{t: evCtrl, r: 'u'}}, {"Ctrl-R reset", ev{t: evCtrl, r: 'r'}},
		{"Enter apply", ev{t: evEnter}}, {"Ctrl-C cancel", ev{t: evCtrlC}},
	}}
	query, selected, notice := "", view.ColumnKey(p.Config, p.selCol), ""
	for {
		matches := colMatches(rows, query)
		if selected != "" {
			menu.cursor = slices.IndexFunc(matches, func(i int) bool { return rows[i].key == selected })
			selected = ""
		}
		menu.viewport(len(matches), p.colBodyRows())
		key := ""
		if len(matches) > 0 {
			key = rows[matches[menu.cursor]].key
		}
		preview := p.columnPreview(rows, expanded, key)
		p.sc.render(preview.overlay(p.colBox(rows, matches, menu, query, notice)))
		e, handled := menu.nextFiltered(p.sc, len(matches), ev{t: evRune, r: ' '})
		notice = ""
		if handled {
			continue
		}
		i := -1
		if len(matches) > 0 {
			i = matches[menu.cursor]
		}
		if menu.filter.navigating() && e.t == evRune && (e.r == '[' || e.r == ']') {
			e.t = evLeft
			if e.r == ']' {
				e.t = evRight
			}
		}
		switch e.t {
		case evEsc, evCtrlC:
			return
		case evEnter:
			if slices.ContainsFunc(rows, func(r colRow) bool { return r.visible }) {
				for i := range rows {
					if expanded[rows[i].key] {
						for _, r := range base {
							if r.key == rows[i].key {
								rows[i].width = r.width
							}
						}
					}
				}
				p.expandedCols = expanded
				if !p.applyColRows(rows) {
					notice = p.notice
					continue
				}
				p.revealColumn()
				p.flash("Columns saved")
				return
			}
		case evLeft, evRight:
			if i >= 0 {
				d := -1
				if e.t == evRight {
					d = 1
				}
				to := clamp(i+d, 0, len(rows)-1)
				rows[i], rows[to] = rows[to], rows[i]
				selected = rows[to].key
			}
		case evBack:
			if !menu.filter.navigating() {
				query, menu.cursor = dropLastRune(query), 0
			}
		case evCtrl:
			switch e.r {
			case 'h':
				if !menu.filter.navigating() {
					query, menu.cursor = dropLastRune(query), 0
				}
			case 'r':
				defaults := p.defaultColRows()
				if slices.ContainsFunc(defaults, func(r colRow) bool { return r.visible }) {
					rows, expanded = defaults, nil
				} else {
					notice = "Keep at least one column visible"
				}
				query, menu.cursor, menu.top = "", 0, 0
			case 'u':
				query = ""
				if i >= 0 {
					selected = rows[i].key
				}
			}
		case evRune:
			switch e.r {
			case ' ':
				if i >= 0 {
					other := slices.ContainsFunc(rows, func(r colRow) bool { return r.visible && r.key != rows[i].key })
					if !rows[i].visible || other {
						rows[i].visible = !rows[i].visible
					} else {
						notice = "Keep at least one column visible"
					}
				}
			case '+', '>', '=', '-', '<', '_':
				if e.r == '_' && !menu.filter.navigating() {
					query += string(e.r)
					menu.cursor = 0
					break
				}
				if i >= 0 {
					d := colWidthStep
					if strings.ContainsRune("-<_", e.r) {
						d = -d
					}
					rows[i].width = clampColW(rows[i].width + d)
					delete(expanded, rows[i].key)
				}
			default:
				if menu.typeFilter() {
					query += string(e.r)
					menu.cursor = 0
				}
			}
		}
	}
}

func colMatches(rows []colRow, query string) []int {
	matches := make([]int, len(rows))
	for i := range matches {
		matches[i] = i
	}
	if query == "" {
		return matches
	}
	pattern := fuzzy.Compile(query)
	return appendMatches(matches[:0], matches, func(i int) bool { return pattern.Matches(rows[i].key + " " + rows[i].label) })
}

func (p *picker) colBox(rows []colRow, matches []int, menu *menuState, query, notice string) []string {
	inner := max(1, min(68, p.sc.cols-6))
	labelW := 4
	for _, r := range rows {
		labelW = max(labelW, view.Width(r.label))
	}
	labelW = min(labelW, 12)
	var body []string
	for i := menu.top; i < min(menu.top+p.colBodyRows(), len(matches)); i++ {
		index := matches[i]
		body = append(body, fmt.Sprintf("%2d ", index+1)+p.colRowText(rows[index], i == menu.cursor, inner-3, labelW))
	}
	if len(matches) == 0 {
		body = append(body, view.ANSI("2", "no matching columns"))
	}
	help := "↑/↓ select · Space toggle · ←/→ order · +/- width"
	menu.hints = []menuControl{
		{"↑", ev{t: evUp}}, {"↓", ev{t: evDown}}, {"select", ev{t: evDown}},
		{"Space toggle", ev{t: evRune, r: ' '}}, {"←", ev{t: evLeft}}, {"→", ev{t: evRight}}, {"order", ev{t: evRight}},
		{"+", ev{t: evRune, r: '+'}}, {"-", ev{t: evRune, r: '-'}}, {"width", ev{t: evRune, r: '+'}},
	}
	if notice != "" {
		help = notice
		menu.hints = nil
	}
	menu.hintLine = view.Clip(help, inner)
	return menu.box(p.sc, inner, []string{view.ANSI("1;36", strings.TrimSpace("columns  "+menu.filter.hint())), "search ❯ " + query + menu.filter.caret()}, body, []string{view.ANSI("2", view.Clip(help, inner))})
}

func (p *picker) colBodyRows() int {
	return max(1, min(10, p.sc.rows-14))
}

func (p *picker) colRowText(r colRow, sel bool, inner, labelW int) string {
	box := "[ ]"
	if r.visible {
		box = "[x]"
	}
	label := view.Pad(view.Clip(r.label, labelW), labelW)
	head := fmt.Sprintf("%s %s  w:%2d  ", box, label, r.width)
	room := inner - view.Width(head)
	help := ""
	if room > 1 {
		help = view.Clip(r.help, room)
	}
	if sel {
		return view.HighlightRow(head+view.ANSI("2", help), inner, true)
	}
	if !r.visible {
		return view.ANSI("2", head+help)
	}
	return head + view.ANSI("2", help)
}

func (p *picker) restoreColumns(sortKey, selKey string) {
	if idx := view.ColumnIndex(p.Config, sortKey); idx >= 0 {
		p.sortCol = idx
	} else if n := view.NumCols(p.Config); n > 0 {
		p.sortCol = view.DefaultSortCol(p.Config)
		p.sortDesc = view.DefaultDescFor(p.Config, p.sortCol)
	}
	if idx := view.ColumnIndex(p.Config, selKey); idx >= 0 {
		p.selCol = idx
	} else {
		p.selCol = max(0, p.sortCol)
	}
}
