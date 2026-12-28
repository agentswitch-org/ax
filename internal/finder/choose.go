package finder

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/fuzzy"
	"github.com/agentswitch-org/ax/internal/keys"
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
	item, key, accepted := chooseItems(sc, itemsFor, func(query string, matches []string, menu *menuState) []string {
		base := append([]string(nil), backdrop...)
		if len(base) == 0 {
			base = make([]string, sc.rows)
		}
		return composite(base, chooseBox(sc, header, prompt, query, matches, nil, menu), sc.rows, sc.cols)
	}, chooseOptions{vim: popupVim, resetOnQuery: browse != nil, acceptCtrl: expect})
	if !accepted {
		return "", "", context.Canceled
	}
	return item, key, nil
}

type menuControl struct {
	text  string
	event ev
}

type filterMode uint8

const (
	filterPlain  filterMode = iota
	filterBrowse            // initial list focus: navigation plus type-ahead
	filterInsert
	filterNormal
)

func initialFilterMode(vim bool) filterMode {
	if vim {
		return filterBrowse
	}
	return filterPlain
}

func (mode filterMode) hint() string {
	switch mode {
	case filterBrowse:
		return "NORMAL · j/k move · i filter · Esc cancel"
	case filterInsert:
		return "INSERT · Esc/Tab navigate · Ctrl-C cancel"
	case filterNormal:
		return "NORMAL · j/k move · i edit · Esc cancel"
	default:
		return ""
	}
}

func (mode filterMode) navigating() bool { return mode == filterBrowse || mode == filterNormal }

func (mode filterMode) caret() string {
	if mode.navigating() {
		return ""
	}
	return "\x1b[7m \x1b[0m"
}

// A fresh list accepts type-ahead. After leaving an edit, explicitly focus
// the filter again; stray letters in normal mode don't alter the query.
func (m *menuState) typeFilter() bool {
	if m.filter == filterBrowse {
		m.filter = filterInsert
	}
	return !m.filter.navigating()
}

func (m *menuState) matchIndex(matches []int) int {
	if len(matches) == 0 || m.cursor < 0 || m.cursor >= len(matches) {
		return -1
	}
	return matches[m.cursor]
}

// handleFilterModalKey handles shared insert-mode filter edits (Backspace,
// Ctrl-H, runes, Enter-to-normal) and normal-mode '/' to focus the filter.
func (m *menuState) handleFilterModalKey(query *string, e ev) bool {
	if m.filter.navigating() {
		if e.t == evRune && e.r == '/' {
			m.filter = filterInsert
			return true
		}
		return false
	}
	switch e.t {
	case evEnter:
		m.filter = filterNormal
		return true
	case evBack:
		*query, m.cursor, m.top = dropLastRune(*query), 0, 0
		return true
	case evCtrl:
		if e.r == 'h' {
			*query, m.cursor, m.top = dropLastRune(*query), 0, 0
			return true
		}
	case evRune:
		*query += string(e.r)
		m.cursor, m.top = 0, 0
		return true
	}
	return false
}

func filterIndices[T any](items []T, query string, text func(T) string) []int {
	out := make([]int, len(items))
	for i := range out {
		out[i] = i
	}
	q := strings.TrimSpace(query)
	if q == "" {
		return out
	}
	pat := fuzzy.Compile(q)
	return appendMatches(out[:0], out, func(i int) bool {
		return pat.Matches(text(items[i]))
	})
}

func (m *menuState) editQuery(query string, e ev) string {
	switch e.t {
	case evRune:
		if m.typeFilter() {
			return query + string(e.r)
		}
	case evBack:
		if !m.filter.navigating() {
			return dropLastRune(query)
		}
	case evCtrl:
		if e.r == 'h' && !m.filter.navigating() {
			return dropLastRune(query)
		}
	}
	return query
}

type keyHold struct {
	holdKey   rune
	holdUntil time.Time
	holdTimer *time.Timer
}

func (h *keyHold) holdTimerCh() <-chan time.Time {
	if h.holdKey == 0 || h.holdTimer == nil {
		return nil
	}
	return h.holdTimer.C
}

func (h *keyHold) stopHold() {
	h.holdKey = 0
	if h.holdTimer != nil {
		h.holdTimer.Stop()
		h.holdTimer = nil
	}
}

func (h *keyHold) startHold(key rune, now time.Time, canHold bool, step func(rune) bool) bool {
	h.stopHold()
	h.holdKey = key
	h.holdUntil = now.Add(holdRepeatMaxDur)
	return h.tickHold(now, canHold, step)
}

func (h *keyHold) tickHold(now time.Time, canHold bool, step func(rune) bool) bool {
	if h.holdKey == 0 || !canHold || !now.Before(h.holdUntil) {
		h.stopHold()
		return false
	}
	moved := step(h.holdKey)
	if h.holdTimer == nil {
		h.holdTimer = time.NewTimer(holdRepeatInterval)
	} else {
		h.holdTimer.Reset(holdRepeatInterval)
	}
	return moved
}

type menuState struct {
	keyHold
	filter      filterMode
	cycleKeys   []string
	cancelOnEsc bool
	cursor, top int
	area        paneRect
	filterArea  paneRect
	pressed     int
	held        bool
	controls    []menuControl
	controlArea paneRect
	hints       []menuControl
	hintLine    string
	hintArea    paneRect
}

func (m *menuState) hasCycleKey(r rune) bool {
	if !m.filter.navigating() {
		return false
	}
	want := keys.NormKey(string(r))
	return slices.ContainsFunc(m.cycleKeys, func(key string) bool { return keys.NormKey(key) == want })
}

func (m *menuState) stepHoldKey(key rune, count int) bool {
	if count <= 0 {
		return false
	}
	prev := m.cursor
	switch key {
	case 'j':
		m.cursor++
	case 'k':
		m.cursor--
	default:
		return false
	}
	m.cursor = clamp(m.cursor, 0, count-1)
	return m.cursor != prev
}

func (m *menuState) handleHoldTick(count int, now time.Time) bool {
	return m.tickHold(now, count > 0, func(r rune) bool { return m.stepHoldKey(r, count) })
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
	// In filterable menus the input is the last heading line, immediately
	// before the divider. Non-filtering menus never enter INSERT.
	m.filterArea = paneRect{bounds.x + 2, bounds.y + len(heading), width, 1}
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
	canHold := vim && sc != nil && sc.tsp && count > 0
	if !canHold {
		m.stopHold()
	}
	for {
		var (
			e  ev
			ok bool
		)
		select {
		case e, ok = <-sc.events:
		case <-m.holdTimerCh():
			// Prioritize queued real input or hold-off over a concurrent tick.
			select {
			case e, ok = <-sc.events:
			default:
				key := m.holdKey
				if m.handleHoldTick(count, time.Now()) {
					return ev{t: evHold, r: key, holdOn: true}, true
				}
				continue
			}
		}
		if !ok || e.t == evEOF {
			m.stopHold()
			return ev{t: evCtrlC}, false
		}
		if e.t == evHold {
			if canHold && e.holdOn && (e.r == 'j' || e.r == 'k') && !m.hasCycleKey(e.r) {
				if m.holdKey != e.r {
					m.startHold(e.r, time.Now(), true, func(r rune) bool { return m.stepHoldKey(r, count) })
				}
			} else if !e.holdOn && (e.r == 0 || m.holdKey == e.r) {
				m.stopHold()
			}
			return e, true
		}
		m.stopHold()
		if sc.acceptResize(e) {
			m.held = false
			return e, true
		}
		return m.input(e, count, vim, activate)
	}
}

func (m *menuState) input(e ev, count int, vim bool, activate ev) (ev, bool) {
	if e.t != evMouse {
		m.held = false
	}
	// A remapped cycle key can also be a navigation key, such as j.
	if m.filter.navigating() {
		for _, key := range m.cycleKeys {
			if evToKey(e) == keys.NormKey(key) {
				return ev{t: evCycle}, false
			}
		}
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
			if e.m.button == 0 && m.filter.navigating() && m.filterArea.contains(e.m.x, e.m.y) {
				m.filter, m.held = filterInsert, false
				return e, true
			}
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
	e, handled := m.next(sc, count, m.filter.navigating(), activate)
	if !handled {
		switch {
		case m.filter == filterInsert && e.t == evEsc, m.filter != filterPlain && e.t == evTab:
			m.filter = filterNormal
			return e, true
		case m.filter.navigating() && e.t == evRune && e.r == 'i':
			m.filter = filterInsert
			return e, true
		}
	}
	return e, handled
}

type chooseOptions struct {
	vim, resetOnQuery bool
	acceptCtrl        []string
}

func chooseItems[T any](sc *screen, itemsFor func(string) []T, render func(string, []T, *menuState) []string, opts chooseOptions) (T, string, bool) {
	query := ""
	menu := &menuState{filter: initialFilterMode(opts.vim)}
	defer menu.stopHold()
	items := itemsFor(query)
	inPaste := false
	pasteDirty := false
	for {
		if !inPaste {
			sc.render(render(query, items, menu))
		}
		if inPaste {
			e, ok := <-sc.events
			if !ok || e.t == evEOF || e.t == evCtrlC {
				var zero T
				return zero, "", false
			}
			if sc.acceptResize(e) {
				continue
			}
			switch e.t {
			case evPasteEnd:
				inPaste = false
				if pasteDirty {
					pasteDirty = false
					items = itemsFor(query)
					if opts.resetOnQuery {
						menu.cursor = 0
					}
					menu.cursor = clamp(menu.cursor, 0, max(len(items)-1, 0))
				}
			case evRune:
				if !isUnsafeTerminalRune(e.r) && menu.typeFilter() {
					query += string(e.r)
					pasteDirty = true
				}
			}
			continue
		}
		e, handled := menu.nextFiltered(sc, len(items), ev{t: evEnter})
		if handled {
			continue
		}
		switch e.t {
		case evPasteStart:
			inPaste = true
			pasteDirty = false
			continue
		case evEsc, evCtrlC:
			var zero T
			return zero, "", false
		case evEnter:
			if len(items) > 0 {
				return items[menu.cursor], "", true
			}
		case evCtrl:
			if key := evToKey(e); len(items) > 0 && slices.Contains(opts.acceptCtrl, key) {
				return items[menu.cursor], key, true
			}
		}
		if edited := menu.editQuery(query, e); edited != query {
			query = edited
			items = itemsFor(query)
			if opts.resetOnQuery {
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
	hint := menu.filter.hint()
	if menu.filter.navigating() && len(menu.cycleKeys) > 0 {
		esc := "close"
		if menu.cancelOnEsc {
			esc = "cancel"
		}
		hint = "NORMAL · " + menu.cycleKeys[0] + " cycle · i search · Enter choose · Esc " + esc
	}
	innerW := max(24, view.Width(pr)+view.Width(query)+1, view.Width(header), view.Width(hint))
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
	heading = append(heading, view.ANSI("1;36", pr)+query+menu.filter.caret())
	for r := 0; r < listH; r++ {
		mi := menu.top + r
		text := ""
		if mi < len(matches) {
			prefix := "  "
			if mi == menu.cursor {
				prefix = view.ANSI("36", "›") + " "
			}
			text = prefix + matches[mi]
			if suffixes != nil {
				text = rowWithSuffix(text, suffixes[mi], innerW)
			}
			text = cell(text)
			if mi == menu.cursor {
				text = view.HighlightRow(text, innerW, true)
			}
		}
		rows = append(rows, text)
	}
	if hint != "" {
		return menu.box(sc, innerW, heading, rows, []string{view.ANSI("2", cell(hint))})
	}
	return menu.box(sc, innerW, heading, rows)
}

func scrollTop(cursor, top, height int) int {
	return max(0, min(top, cursor), cursor-height+1)
}
