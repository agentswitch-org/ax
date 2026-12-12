package finder

import (
	"cmp"
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/fuzzy"
	"github.com/agentswitch-org/ax/internal/view"
)

func runChoose(prompt, header string, items []string, browse func(string) []string, expect []string, backdrop []string, popupVim bool) (string, string, error) {
	sc, err := openScreen()
	if err != nil {
		return "", "", err
	}
	defer sc.close()
	cfg, err := config.Load()
	if err != nil {
		return "", "", err
	}
	sc.setMouse(cfg.Mouse == nil || *cfg.Mouse)

	itemsFor := func(query string) []string {
		base := items
		if browse != nil {
			base = browse(query)
		}
		if strings.TrimSpace(query) == "" {
			return base
		}
		return fuzzy.Rank(query, base, 0, func(i int) string { return base[i] })
	}
	item, key, _ := chooseItems(sc, itemsFor, func(query string, matches []string, menu *menuState) []string {
		base := append([]string(nil), backdrop...)
		if len(base) == 0 {
			base = make([]string, sc.rows)
		}
		return composite(base, chooseBox(sc, header, prompt, query, matches, nil, menu), sc.rows, sc.cols)
	}, popupVim, browse != nil, expect)
	return item, key, nil
}

type menuControl struct {
	text  string
	event ev
}

type filterMode uint8

const (
	filterPlain filterMode = iota
	filterInsert
	filterNormal
)

func initialFilterMode(vim bool) filterMode {
	if vim {
		return filterInsert
	}
	return filterPlain
}

func (mode filterMode) hint() string {
	switch mode {
	case filterInsert:
		return "INSERT · Esc navigate"
	case filterNormal:
		return "NORMAL · j/k move · i edit · Esc cancel"
	default:
		return ""
	}
}

type menuState struct {
	filter      filterMode
	cursor, top int
	area        paneRect
	pressed     int
	held        bool
	controls    []menuControl
	controlArea paneRect
	hints       []menuControl
	hintLine    string
	hintArea    paneRect
}

func (m *menuState) viewport(count, height int) int {
	m.cursor = clamp(m.cursor, 0, max(count-1, 0))
	height = max(1, min(count, height))
	m.top = scrollTop(m.cursor, m.top, height)
	return height
}

func (m *menuState) box(sc *screen, width int, heading, body []string, footer ...[]string) []string {
	if len(m.controls) > 0 {
		text := make([]string, len(m.controls))
		for i, control := range m.controls {
			text[i] = control.text
		}
		if len(footer) == 0 {
			footer = [][]string{{}}
		}
		last := len(footer) - 1
		footer[last] = append(footer[last], strings.Join(text, " · "))
	}
	box := frameBox(width, append([][]string{heading, body}, footer...)...)
	bounds := centeredBox(box, sc.rows, sc.cols)
	m.controlArea = paneRect{bounds.x + 2, bounds.y + len(box) - 2, width, 1}
	m.hintArea = paneRect{bounds.x + 2, bounds.y + len(box) - 3, width, 1}
	area := bounds
	area.x++
	area.w -= 2
	area.y += 1 + len(heading)
	if len(heading) > 0 {
		area.y++
	}
	area.h = len(body)
	if area != m.area {
		m.held = false
	}
	m.area = area
	return box
}

func (m *menuState) next(sc *screen, count int, vim bool, activate ev) (ev, bool) {
	e := <-sc.events
	if sc.acceptResize(e) {
		m.held = false
		return e, true
	}
	return m.input(e, count, vim, activate)
}

func (m *menuState) input(e ev, count int, vim bool, activate ev) (ev, bool) {
	if e.t != evMouse {
		m.held = false
	}
	switch {
	case count > 0 && (e.t == evUp || vim && e.t == evRune && e.r == 'k'):
		m.cursor--
	case count > 0 && (e.t == evDown || vim && e.t == evRune && e.r == 'j'):
		m.cursor++
	case vim && e.t == evRune && e.r == 'g':
		m.cursor = 0
	case vim && e.t == evRune && e.r == 'G':
		m.cursor = count - 1
	case e.t == evMouse:
		row := m.top + e.m.y - m.area.y
		inside := m.area.contains(e.m.x, e.m.y) && row < count
		if m.controlArea.contains(e.m.x, e.m.y) {
			x := m.controlArea.x
			for i, control := range m.controls {
				width := view.Width(control.text)
				if e.m.x >= x && e.m.x < x+width {
					inside, row = true, count+i
					break
				}
				x += width + 3
			}
		}
		if m.hintArea.contains(e.m.x, e.m.y) {
			if i, ok := controlHint(m.hintLine, m.hints, e.m.x-m.hintArea.x); ok {
				inside, row = true, count+len(m.controls)+i
			}
		}
		switch e.m.action {
		case mouseWheel:
			m.held = false
			if m.area.contains(e.m.x, e.m.y) && e.m.button < 2 {
				m.cursor += 6*e.m.button - 3
			}
		case mouseDown:
			m.held = inside && row < count+len(m.controls)+len(m.hints) && e.m.button == 0
			if m.held {
				m.pressed = row
				if row < count {
					m.cursor = row
				}
			}
		case mouseUp:
			accept := m.held && inside && row == m.pressed && (e.m.button == 0 || e.m.button == 3)
			m.held = false
			if accept {
				if row >= count+len(m.controls) {
					return m.input(m.hints[row-count-len(m.controls)].event, count, vim, activate)
				}
				if row >= count {
					return m.controls[row-count].event, false
				}
				return activate, false
			}
		}
	default:
		return e, false
	}
	m.cursor = clamp(m.cursor, 0, max(count-1, 0))
	return e, true
}

// Keep the current filter and selection when switching modes. Non-filtering
// menus continue to use next() directly (including their own Esc behavior).
func (m *menuState) nextFiltered(sc *screen, count int, activate ev) (ev, bool) {
	e, handled := m.next(sc, count, m.filter == filterNormal, activate)
	if !handled {
		switch {
		case m.filter == filterInsert && e.t == evEsc:
			m.filter = filterNormal
			return e, true
		case m.filter == filterNormal && e.t == evRune && (e.r == 'i' || e.r == '/'):
			m.filter = filterInsert
			return e, true
		}
	}
	return e, handled
}

func chooseItems[T any](sc *screen, itemsFor func(string) []T, render func(string, []T, *menuState) []string, vim, resetOnQuery bool, acceptCtrl []string) (T, string, bool) {
	query := ""
	menu := &menuState{filter: initialFilterMode(vim)}
	items := itemsFor(query)
	for {
		sc.render(render(query, items, menu))
		e, handled := menu.nextFiltered(sc, len(items), ev{t: evEnter})
		if handled {
			continue
		}
		before := query
		switch e.t {
		case evRune:
			if menu.filter != filterNormal {
				query += string(e.r)
			}
		case evBack:
			if menu.filter != filterNormal {
				query = dropLastRune(query)
			}
		case evEsc, evCtrlC:
			var zero T
			return zero, "", false
		case evEnter:
			if len(items) > 0 {
				return items[menu.cursor], "", true
			}
		case evCtrl:
			if key := evToKey(e); len(items) > 0 && slices.Contains(acceptCtrl, key) {
				return items[menu.cursor], key, true
			}
		}
		if query != before {
			items = itemsFor(query)
			if resetOnQuery {
				menu.cursor = 0
			}
			menu.cursor = clamp(menu.cursor, 0, max(len(items)-1, 0))
		}
	}
}

func rowWithSuffix(label, suffix string, width int) string {
	if suffix == "" {
		return label
	}
	return view.Pad(label, width-view.Width(suffix)) + suffix
}

func chooseBox(sc *screen, header, prompt, query string, matches, suffixes []string, menu *menuState) []string {
	pr := cmp.Or(prompt, "❯ ")
	innerW := max(24, view.Width(pr)+view.Width(query)+1, view.Width(header), view.Width(menu.filter.hint()))
	for i, label := range matches {
		width := view.Width(label) + 2
		if suffixes != nil {
			width += view.Width(suffixes[i])
		}
		innerW = max(innerW, width)
	}
	if sc.cols > 6 {
		innerW = min(innerW, sc.cols-6)
	}
	listH := menu.viewport(len(matches), min(sc.rows-6, 12))

	cell := func(s string) string { return view.Pad(s, innerW) }
	var heading, rows []string
	if header != "" {
		heading = append(heading, view.ANSI("2", cell(header)))
	}
	heading = append(heading, view.ANSI("1;36", pr)+query+"\x1b[7m \x1b[0m")
	for r := 0; r < listH; r++ {
		mi := menu.top + r
		text := ""
		if mi < len(matches) {
			text = "  " + matches[mi]
			if suffixes != nil {
				text = rowWithSuffix(text, suffixes[mi], innerW)
			}
			text = cell(text)
			if mi == menu.cursor {
				text = view.HighlightRow(view.ANSI("36", "›")+text[1:], innerW, true)
			}
		}
		rows = append(rows, text)
	}
	if hint := menu.filter.hint(); hint != "" {
		return menu.box(sc, innerW, heading, rows, []string{view.ANSI("2", cell(hint))})
	}
	return menu.box(sc, innerW, heading, rows)
}

func scrollTop(cursor, top, height int) int {
	return max(0, min(top, cursor), cursor-height+1)
}
