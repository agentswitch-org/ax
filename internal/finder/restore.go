package finder

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/fuzzy"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

func (p *picker) restoreCount() int {
	if p.OnRestore == nil {
		return 0
	}
	return len(p.RestorePlan.Items)
}

func (p *picker) restoreBannerText() string {
	n := p.restoreCount()
	if n == 0 {
		return ""
	}
	noun := "sessions"
	if n == 1 {
		noun = "session"
	}
	key := cmp.Or(p.km.Key(keys.Restore), "r")
	return view.ANSI("1;36", fmt.Sprintf("↺ Restore %d %s? (%s)", n, noun, key))
}

func restoreSlotLabel(it RestoreItem) string {
	if it.InPlace {
		return fmt.Sprintf("pane %d", it.PaneIndex)
	}
	if it.Action == "split_target" {
		return "split"
	}
	return "new target"
}

func restoreMatches(items []RestoreItem, query string) []int {
	matches := make([]int, len(items))
	for i := range matches {
		matches[i] = i
	}
	q := strings.TrimSpace(query)
	if q == "" {
		return matches
	}
	pattern := fuzzy.Compile(q)
	return appendMatches(matches[:0], matches, func(i int) bool {
		it := items[i]
		var extra strings.Builder
		extra.WriteString(it.Target)
		extra.WriteByte(' ')
		extra.WriteString(it.Title)
		extra.WriteByte(' ')
		extra.WriteString(it.Harness)
		extra.WriteByte(' ')
		extra.WriteString(it.SessionID)
		extra.WriteByte(' ')
		extra.WriteString(restoreSlotLabel(it))
		if it.Yolo {
			extra.WriteString(" yolo")
		}
		if it.Inferred {
			extra.WriteString(" inferred")
		}
		return pattern.Matches(extra.String())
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
	if len(matches) == 0 {
		return false
	}
	for _, idx := range matches {
		if !selected[idx] {
			return false
		}
	}
	return true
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

func (p *picker) restoreBodyRows() int {
	if p.sc == nil {
		return 12
	}
	return max(3, min(14, p.sc.rows-12))
}

func (p *picker) openRestoreModal() {
	if p.OnRestore == nil {
		p.notice = "Restore is unavailable for this multiplexer"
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
	for i := range selected {
		selected[i] = true
	}
	query, notice := "", ""
	menu := &menuState{filter: filterNormal}
	for {
		matches := restoreMatches(items, query)
		bodyRows := p.restoreBodyRows()
		menu.viewport(len(matches), bodyRows)
		box := p.restoreModalBox(items, matches, selected, query, notice, menu)
		p.sc.render(p.overlay(box))
		e, handled := menu.nextFiltered(p.sc, len(matches), ev{t: evAction, r: 't'})
		notice = ""
		if handled {
			continue
		}
		curIdx := -1
		if len(matches) > 0 && menu.cursor >= 0 && menu.cursor < len(matches) {
			curIdx = matches[menu.cursor]
		}
		switch e.t {
		case evCtrlC:
			return
		case evEsc:
			if query != "" {
				query, menu.cursor, menu.top = "", 0, 0
				continue
			}
			return
		case evEnter:
			if !menu.filter.navigating() {
				menu.filter = filterNormal
				continue
			}
			chosen := selectedRestoreItems(items, selected)
			if len(chosen) == 0 {
				notice = "Select at least one session to restore"
				continue
			}
			p.executeRestore(chosen)
			return
		case evBack:
			if !menu.filter.navigating() {
				query, menu.cursor, menu.top = dropLastRune(query), 0, 0
			}
		case evAction:
			switch e.r {
			case 't':
				if curIdx >= 0 {
					selected[curIdx] = !selected[curIdx]
				}
			case 'a':
				toggleAllRestore(selected, matches)
			case 'r':
				chosen := selectedRestoreItems(items, selected)
				if len(chosen) == 0 {
					notice = "Select at least one session to restore"
					continue
				}
				p.executeRestore(chosen)
				return
			case 'x':
				p.dismissRestore()
				return
			case 'q':
				return
			}
		case evCtrl:
			switch e.r {
			case 'h':
				if !menu.filter.navigating() {
					query, menu.cursor, menu.top = dropLastRune(query), 0, 0
				}
			case 'u':
				if query != "" {
					query, menu.cursor, menu.top = "", 0, 0
				} else if len(matches) > 0 {
					menu.cursor = max(0, menu.cursor-max(1, bodyRows/2))
				}
			case 'b':
				if len(matches) > 0 {
					menu.cursor = max(0, menu.cursor-bodyRows)
				}
			case 'd':
				if len(matches) > 0 {
					menu.cursor = min(len(matches)-1, menu.cursor+max(1, bodyRows/2))
				}
			case 'f':
				if len(matches) > 0 {
					menu.cursor = min(len(matches)-1, menu.cursor+bodyRows)
				}
			case 'a':
				if menu.filter.navigating() {
					toggleAllRestore(selected, matches)
				}
			}
		case evRune:
			if !menu.filter.navigating() {
				query += string(e.r)
				menu.cursor, menu.top = 0, 0
				continue
			}
			switch e.r {
			case '/':
				menu.filter = filterInsert
			case ' ':
				if curIdx >= 0 {
					selected[curIdx] = !selected[curIdx]
				}
			case 'a', 'A':
				toggleAllRestore(selected, matches)
			case 'y', 'Y', 'r', 'R':
				chosen := selectedRestoreItems(items, selected)
				if len(chosen) == 0 {
					notice = "Select at least one session to restore"
					continue
				}
				p.executeRestore(chosen)
				return
			case 'd', 'D':
				p.dismissRestore()
				return
			case 'n', 'N', 'q':
				return
			}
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
	noun := "sessions"
	if len(items) == 1 {
		noun = "session"
	}
	title := fmt.Sprintf("↺ Restore %d/%d dead %s?", selCount, len(items), noun)
	if selCount == len(items) {
		title = fmt.Sprintf("↺ Restore %d dead %s?", len(items), noun)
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
			box := "[ ]"
			if checked {
				box = "[x]"
			}
			var tags []string
			if it.Harness != "" {
				tags = append(tags, it.Harness)
			}
			if it.Yolo {
				tags = append(tags, "YOLO")
			}
			if it.Inferred {
				tags = append(tags, "inferred")
			}
			meta := ""
			if len(tags) > 0 {
				meta = " (" + strings.Join(tags, ", ") + ")"
			}
			row := fmt.Sprintf(" %s %s [%s] → %s%s", box, cmp.Or(it.Target, "target"), restoreSlotLabel(it), cmp.Or(it.Title, it.SessionID), meta)
			clipped := view.Clip(row, inner)
			if i == menu.cursor {
				body = append(body, view.HighlightRow(clipped, inner, true))
			} else if !checked {
				body = append(body, view.ANSI("2", clipped))
			} else {
				body = append(body, clipped)
			}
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
	if notice != "" {
		help = notice
	} else if len(statusParts) > 0 {
		help = strings.Join(statusParts, " · ") + " · " + help
	}
	menu.hints = nil
	menu.hintLine = view.Clip(help, inner)

	allLbl := " all (a) "
	if allMatchesSelected(selected, matches) {
		allLbl = " none (a) "
	}
	restoreLbl := fmt.Sprintf(" restore %d ", selCount)
	if selCount > 0 {
		restoreLbl = "\x1b[7m" + restoreLbl + "\x1b[0m"
	} else {
		restoreLbl = view.ANSI("2", restoreLbl)
	}
	menu.controls = []menuControl{
		{text: restoreLbl, event: ev{t: evAction, r: 'r'}},
		{text: allLbl, event: ev{t: evAction, r: 'a'}},
		{text: " dismiss (d) ", event: ev{t: evAction, r: 'x'}},
		{text: " cancel ", event: ev{t: evAction, r: 'q'}},
	}
	footer := []string{view.ANSI("2", view.Clip(help, inner))}
	return menu.box(p.sc, inner, heading, body, footer)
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
			done[fmt.Sprintf("%s|%s|%s|%d|%s", it.SessionID, it.Target, it.PaneID, it.PaneIndex, it.Action)] = true
		}
		var rem []RestoreItem
		for _, it := range p.RestorePlan.Items {
			if !done[fmt.Sprintf("%s|%s|%s|%d|%s", it.SessionID, it.Target, it.PaneID, it.PaneIndex, it.Action)] {
				rem = append(rem, it)
			}
		}
		p.RestorePlan.Items = rem
	}
	if err != nil {
		p.reportError("restore: ", err)
	} else if failed > 0 {
		p.notice = fmt.Sprintf("Restored %d, %d failed", restored, failed)
	} else if restored > 0 {
		noun := "sessions"
		if restored == 1 {
			noun = "session"
		}
		p.flash(fmt.Sprintf("Restored %d %s", restored, noun))
	} else {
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

func recordMetaPaneOccupancy(inventories []*mux.Inventory, sessions []session.Session, rows map[string]view.RowMeta) {
	if len(inventories) == 0 || inventories[0] == nil {
		return
	}
	inv := inventories[0]
	now := time.Now().UTC()
	byKey := make(map[string]session.Session, len(sessions))
	for _, s := range sessions {
		if s.LivePane == "" {
			byKey[session.Key(s)] = s
		}
	}
	for key, pane := range inv.LiveSessions {
		if !pane.Location.IsTarget() || adopt.IsNativeID(key) {
			continue
		}
		hName := ""
		yolo := false
		if s, ok := byKey[key]; ok {
			hName = s.Harness
			if m, ok := rows[key]; ok {
				yolo = m.Yolo
			}
		} else if strings.Contains(key, "/") {
			hName = "ssh"
			if m, ok := rows[key]; ok {
				yolo = m.Yolo
			}
		} else {
			continue
		}
		inv.RecordPaneBinding(pane, key, hName, yolo, now)
	}
}
