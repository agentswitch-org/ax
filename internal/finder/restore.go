package finder

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/view"
)

func (p *picker) restoreCount() int {
	if p.OnRestore == nil {
		return 0
	}
	return len(p.RestorePlan.Items)
}

func countRestoreKinds(items []RestoreItem) (regular, subagents int) {
	for _, it := range items {
		if it.Subagent {
			subagents++
		} else {
			regular++
		}
	}
	return regular, subagents
}

func (p *picker) restoreBannerText() string {
	if p.restoreCount() == 0 {
		return ""
	}
	regN, subN := countRestoreKinds(p.RestorePlan.Items)
	key := cmp.Or(p.km.Key(keys.Restore), "r")
	var label string
	switch {
	case regN > 0 && subN > 0:
		label = fmt.Sprintf("↺ Restore %d session%s (+%d sub)? (%s)", regN, plural(regN), subN, key)
	case regN == 0 && subN > 0:
		label = fmt.Sprintf("↺ Restore %d subagent%s? (%s)", subN, plural(subN), key)
	default:
		label = fmt.Sprintf("↺ Restore %d session%s? (%s)", regN, plural(regN), key)
	}
	return view.ANSI("1;36", label)
}

func restoreSlotLabel(it RestoreItem) string {
	if it.InPlace {
		return fmt.Sprintf("pane %d", it.PaneIndex)
	}
	if it.Action == "split_target" {
		return "split"
	}
	return "new location"
}

func restoreItemTags(it RestoreItem) []string {
	var tags []string
	if it.Harness != "" {
		tags = append(tags, it.Harness)
	}
	if it.Yolo {
		tags = append(tags, "YOLO")
	}
	if it.Subagent {
		tags = append(tags, "subagent")
	}
	if it.Inferred {
		tags = append(tags, "inferred")
	}
	return tags
}

func restoreMatches(items []RestoreItem, query string) []int {
	return filterIndices(items, query, func(it RestoreItem) string {
		parts := []string{it.Target, it.Title, it.Harness, it.SessionID, restoreSlotLabel(it)}
		if it.Yolo {
			parts = append(parts, "yolo")
		}
		if it.Subagent {
			parts = append(parts, "subagent")
		}
		if it.Inferred {
			parts = append(parts, "inferred")
		}
		return strings.Join(parts, " ")
	})
}

func countSelectedRestore(selected []bool) int {
	n := 0
	for _, on := range selected {
		if on {
			n++
		}
	}
	return n
}

func allMatchesSelected(selected []bool, matches []int) bool {
	return len(matches) > 0 && !slices.ContainsFunc(matches, func(idx int) bool { return !selected[idx] })
}

func onlyRegularMatchesSelected(items []RestoreItem, selected []bool, matches []int) bool {
	regN, regOn, subOn := 0, 0, 0
	for _, idx := range matches {
		if items[idx].Subagent {
			if selected[idx] {
				subOn++
			}
		} else {
			regN++
			if selected[idx] {
				regOn++
			}
		}
	}
	return regN > 0 && regOn == regN && subOn == 0
}

func toggleRestoreSessions(items []RestoreItem, selected []bool, matches []int) {
	if len(matches) == 0 {
		return
	}
	if _, subTotal := countRestoreKinds(items); subTotal == 0 {
		toggleAllRestore(selected, matches)
		return
	}
	hasReg := slices.ContainsFunc(matches, func(idx int) bool { return !items[idx].Subagent })
	clearAll := !hasReg || onlyRegularMatchesSelected(items, selected, matches)
	for _, idx := range matches {
		selected[idx] = !items[idx].Subagent && !clearAll
	}
}

func toggleAllRestore(selected []bool, matches []int) {
	if len(matches) == 0 {
		return
	}
	next := !allMatchesSelected(selected, matches)
	for _, idx := range matches {
		selected[idx] = next
	}
}

func selectedRestoreItems(items []RestoreItem, selected []bool) []RestoreItem {
	var out []RestoreItem
	for i, it := range items {
		if i < len(selected) && selected[i] {
			out = append(out, it)
		}
	}
	return out
}

func (p *picker) restoreBodyRows() int { return p.backupBodyRows() }

func (p *picker) openRestoreModal() {
	if p.OnRestore == nil {
		p.notice = "Restore is unavailable for this Client"
		return
	}
	if p.PlanRestore != nil && !p.restoreChecked && len(p.RestorePlan.Items) == 0 {
		p.kickReindex()
		p.flash("Checking for Sessions to restore")
		return
	}
	items := slices.Clone(p.RestorePlan.Items)
	if len(items) == 0 {
		p.notice = "No dead sessions to restore"
		return
	}
	if p.sc == nil {
		p.executeRestore(items)
		return
	}
	selected := make([]bool, len(items))
	query, notice := "", ""
	menu := &menuState{filter: filterNormal}
	defer menu.stopHold()
	tryRestore := func() bool {
		chosen := selectedRestoreItems(items, selected)
		if len(chosen) == 0 {
			notice = "Select at least one session to restore"
			return false
		}
		p.executeRestore(chosen)
		return true
	}
	for {
		matches := restoreMatches(items, query)
		bodyRows := p.restoreBodyRows()
		menu.viewport(len(matches), bodyRows)
		p.sc.render(p.overlay(p.restoreModalBox(items, matches, selected, query, notice, menu)))
		e, handled := menu.nextFiltered(p.sc, len(matches), ev{t: evAction, r: 't'})
		notice = ""
		if handled || menu.handleFilterModalKey(&query, e) {
			continue
		}
		curIdx := menu.matchIndex(matches)
		if e.t == evCtrlC {
			return
		}
		if e.t == evEsc {
			if query != "" {
				query, menu.cursor, menu.top = "", 0, 0
				continue
			}
			return
		}
		if e.t == evEnter {
			if tryRestore() {
				return
			}
			continue
		}
		if e.t == evCtrl {
			switch e.r {
			case 'u', 'b', 'd', 'f':
				if e.r == 'u' && query != "" {
					query, menu.cursor, menu.top = "", 0, 0
				} else if len(matches) > 0 {
					delta := bodyRows
					if e.r == 'u' || e.r == 'd' {
						delta = max(1, bodyRows/2)
					}
					if e.r == 'u' || e.r == 'b' {
						delta = -delta
					}
					menu.cursor = clamp(menu.cursor+delta, 0, len(matches)-1)
				}
			case 'a':
				if menu.filter.navigating() {
					toggleRestoreSessions(items, selected, matches)
				}
			}
			continue
		}
		var act rune
		if e.t == evAction {
			act = e.r
		} else if e.t == evRune {
			switch e.r {
			case ' ':
				act = 't'
			case 'a', 'A':
				act = 'a'
			case 's', 'S':
				act = 's'
			case 'c', 'C':
				act = 'c'
			case 'y', 'Y', 'r', 'R':
				act = 'r'
			case 'd', 'D':
				act = 'x'
			case 'n', 'N', 'q':
				act = 'q'
			}
		}
		switch act {
		case 't':
			if curIdx >= 0 {
				selected[curIdx] = !selected[curIdx]
			}
		case 'a':
			toggleRestoreSessions(items, selected, matches)
		case 's':
			toggleAllRestore(selected, matches)
		case 'c':
			clear(selected)
		case 'r':
			if tryRestore() {
				return
			}
		case 'x':
			p.dismissRestore()
			return
		case 'q':
			return
		}
	}
}

func (p *picker) restoreModalBox(items []RestoreItem, matches []int, selected []bool, query, notice string, menu *menuState) []string {
	maxW := 82
	if p.sc != nil && p.sc.cols > 8 {
		maxW = min(maxW, p.sc.cols-6)
	}
	inner := max(44, maxW)
	bodyRows := p.restoreBodyRows()
	menu.viewport(len(matches), bodyRows)
	end := min(len(matches), menu.top+bodyRows)

	selCount := countSelectedRestore(selected)
	regTotal, subTotal := countRestoreKinds(items)
	title := fmt.Sprintf("↺ Restore dead sessions (%d/%d selected)", selCount, len(items))
	if subTotal > 0 {
		title = fmt.Sprintf("↺ Restore (%d/%d selected · %d sess, %d sub)", selCount, len(items), regTotal, subTotal)
	}
	if hint := menu.filter.hint(); hint != "" {
		title += "  " + hint
	}
	heading := []string{
		view.ANSI("1;36", view.Clip(title, inner)),
		view.Clip("filter ❯ "+query+menu.filter.caret(), inner),
	}

	var body []string
	if len(matches) == 0 {
		body = append(body, view.ANSI("2", "  no matching sessions"))
	} else {
		for i := menu.top; i < end; i++ {
			idx := matches[i]
			it := items[idx]
			checked := idx < len(selected) && selected[idx]
			meta := ""
			if tags := restoreItemTags(it); len(tags) > 0 {
				meta = " (" + strings.Join(tags, ", ") + ")"
			}
			row := fmt.Sprintf(" %s %s [%s] → %s%s", checkBox(checked), cmp.Or(it.Target, "location"), restoreSlotLabel(it), cmp.Or(it.Title, it.SessionID), meta)
			clipped := view.Clip(row, inner)
			if i == menu.cursor {
				clipped = view.HighlightRow(clipped, inner, true)
			} else if !checked {
				clipped = view.ANSI("2", clipped)
			}
			body = append(body, clipped)
		}
	}

	var statusParts []string
	if len(matches) > bodyRows {
		arrow := ""
		if menu.top > 0 {
			arrow += "▲"
		}
		if end < len(matches) {
			arrow += "▼"
		}
		statusParts = append(statusParts, fmt.Sprintf("showing %d-%d of %d %s", menu.top+1, end, len(matches), arrow))
	} else if query != "" {
		statusParts = append(statusParts, fmt.Sprintf("%d of %d matching", len(matches), len(items)))
	}
	if p.RestorePlan.Skipped > 0 {
		statusParts = append(statusParts, fmt.Sprintf("%d skipped", p.RestorePlan.Skipped))
	}
	help := "Space toggle · a all/none · / filter · j/k scroll · Enter restore"
	if subTotal > 0 {
		help = "Space toggle · a sessions · s +subagents · / filter · j/k scroll · Enter restore"
	}
	if notice != "" {
		help = notice
	} else if len(statusParts) > 0 {
		help = strings.Join(statusParts, " · ") + " · " + help
	}
	menu.hints, menu.hintLine = nil, view.Clip(help, inner)

	restoreLbl := fmt.Sprintf(" restore %d ", selCount)
	if selCount > 0 {
		restoreLbl = "\x1b[7m" + restoreLbl + "\x1b[0m"
	} else {
		restoreLbl = view.ANSI("2", restoreLbl)
	}
	controls := []menuControl{{text: restoreLbl, event: ev{t: evAction, r: 'r'}}}
	if subTotal > 0 {
		sessLbl := " sessions (a) "
		if onlyRegularMatchesSelected(items, selected, matches) {
			sessLbl = " none (a) "
		}
		allSubLbl := " +sub (s) "
		if allMatchesSelected(selected, matches) {
			allSubLbl = " none (s) "
		}
		controls = append(controls, menuControl{text: sessLbl, event: ev{t: evAction, r: 'a'}}, menuControl{text: allSubLbl, event: ev{t: evAction, r: 's'}})
	} else {
		allLbl := " all (a) "
		if allMatchesSelected(selected, matches) {
			allLbl = " none (a) "
		}
		controls = append(controls, menuControl{text: allLbl, event: ev{t: evAction, r: 'a'}})
	}
	menu.controls = append(controls, menuControl{text: " dismiss (d) ", event: ev{t: evAction, r: 'x'}}, menuControl{text: " cancel ", event: ev{t: evAction, r: 'q'}})
	return menu.box(p.sc, inner, heading, body, []string{view.ANSI("2", view.Clip(help, inner))})
}

func restoreItemKey(it RestoreItem) string {
	return fmt.Sprintf("%s|%s|%s|%d|%s", it.SessionID, it.Target, it.PaneID, it.PaneIndex, it.Action)
}

func (p *picker) executeRestore(items []RestoreItem) {
	if p.OnRestore == nil || len(items) == 0 {
		return
	}
	restored, failed, err := p.OnRestore(items)
	if len(items) >= len(p.RestorePlan.Items) {
		p.RestorePlan = RestoreSummary{}
	} else {
		done := make(map[string]bool, len(items))
		for _, it := range items {
			done[restoreItemKey(it)] = true
		}
		p.RestorePlan.Items = slices.DeleteFunc(p.RestorePlan.Items, func(it RestoreItem) bool { return done[restoreItemKey(it)] })
	}
	switch {
	case err != nil:
		p.reportError("restore: ", err)
	case failed > 0:
		p.notice = fmt.Sprintf("Restored %d, %d failed", restored, failed)
	case restored > 0:
		p.flash(fmt.Sprintf("Restored %d session%s", restored, plural(restored)))
	default:
		p.flash("Nothing to restore")
	}
	p.kickReindex()
}

func (p *picker) dismissRestore() {
	p.RestorePlan = RestoreSummary{}
	if p.OnDismissRestore != nil {
		p.reportError("restore dismiss: ", p.OnDismissRestore())
	}
	p.flash("Dismissed restore prompt")
}
