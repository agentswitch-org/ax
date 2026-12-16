package finder

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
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
	// Plain confirmation popup: Esc and Ctrl-C cancel immediately.
	// Buttons: 0 = restore (default), 1 = dismiss, 2 = cancel.
	btn := 0
	top := 0
	menu := &menuState{}
	for {
		box := p.restoreModalBox(items, btn, &top, menu)
		p.sc.render(p.overlay(box))
		e, handled := menu.next(p.sc, 0, false, ev{})
		if handled {
			continue
		}
		switch e.t {
		case evEsc, evCtrlC:
			return
		case evEnter:
			switch btn {
			case 0:
				p.executeRestore(items)
			case 1:
				p.dismissRestore()
			}
			return
		case evLeft:
			btn = (btn + 2) % 3
		case evRight, evTab:
			btn = (btn + 1) % 3
		case evUp:
			if top > 0 {
				top--
			}
		case evDown:
			top++
		case evRune:
			switch e.r {
			case 'y', 'Y', 'r', 'R':
				p.executeRestore(items)
				return
			case 'd', 'D':
				p.dismissRestore()
				return
			case 'n', 'N', 'q':
				return
			case 'h', 'H':
				btn = (btn + 2) % 3
			case 'l', 'L':
				btn = (btn + 1) % 3
			case 'k':
				if top > 0 {
					top--
				}
			case 'j':
				top++
			}
		}
	}
}

func (p *picker) restoreModalBox(items []RestoreItem, btn int, top *int, menu *menuState) []string {
	maxW := 76
	maxRows := 12
	if p.sc != nil {
		if p.sc.cols > 8 {
			maxW = min(maxW, p.sc.cols-6)
		}
		if p.sc.rows > 12 {
			maxRows = min(maxRows, max(4, p.sc.rows-10))
		}
	}
	inner := max(44, maxW)
	if *top > max(0, len(items)-maxRows) {
		*top = max(0, len(items)-maxRows)
	}
	end := min(len(items), *top+maxRows)

	noun := "sessions"
	if len(items) == 1 {
		noun = "session"
	}
	lines := []string{
		view.ANSI("1;36", fmt.Sprintf("↺ Restore %d dead %s?", len(items), noun)),
		"",
	}
	for _, it := range items[*top:end] {
		slot := "[new target]"
		if it.InPlace {
			slot = fmt.Sprintf("[pane %d]", it.PaneIndex)
		} else if it.Action == "split_target" {
			slot = "[split]"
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
		title := cmp.Or(it.Title, it.SessionID)
		meta := ""
		if len(tags) > 0 {
			meta = " (" + strings.Join(tags, ", ") + ")"
		}
		row := fmt.Sprintf("  %s %s → %s%s", cmp.Or(it.Target, "target"), slot, title, meta)
		lines = append(lines, view.Clip(row, inner))
	}
	if len(items) > maxRows {
		lines = append(lines, view.ANSI("2", fmt.Sprintf("  showing %d-%d of %d (j/k to scroll)", *top+1, end, len(items))))
	}
	if p.RestorePlan.Skipped > 0 {
		lines = append(lines, view.ANSI("2", fmt.Sprintf("  %d skipped (busy, missing dir, or ambiguous)", p.RestorePlan.Skipped)))
	}

	labels := [3]string{"  restore  ", "  dismiss  ", "  cancel  "}
	events := [3]ev{{t: evRune, r: 'y'}, {t: evRune, r: 'd'}, {t: evRune, r: 'n'}}
	controls := make([]menuControl, 3)
	for i := range labels {
		text := labels[i]
		if i == btn {
			text = "\x1b[7m" + text + "\x1b[0m"
		}
		controls[i] = menuControl{text: text, event: events[i]}
	}
	menu.controls = controls
	return menu.box(p.sc, inner, lines, nil)
}

func (p *picker) executeRestore(items []RestoreItem) {
	if p.OnRestore == nil || len(items) == 0 {
		return
	}
	restored, failed, err := p.OnRestore(items)
	p.RestorePlan = RestoreSummary{}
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
