package finder

import (
	"cmp"
	"fmt"
	"iter"
	"strings"

	"github.com/agentswitch-org/ax/internal/clipboard"
	"github.com/agentswitch-org/ax/internal/fuzzy"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

const jumpRows = 8

func (p *picker) jumpModal() (session.Session, bool) {
	cands := make([]session.Session, 0, len(p.Sessions))
	for _, s := range p.Sessions {
		if s.NonAgent && p.hideNonAgentPanes {
			continue
		}
		cands = append(cands, s)
	}
	view.Sort(p.Config, cands, p.Models, -1, true, p.Meta)
	texts := make([]string, len(cands))
	for i, s := range cands {
		alias := ""
		if s.Format == "antigravity" || s.Harness == "agy" {
			alias = "antigravity"
		}
		texts[i] = strings.Join([]string{
			s.Name, s.Title, view.TildePath(s.Dir), strings.Join(s.Labels, " "), s.Harness, s.Process, s.Mux, alias, s.ID,
		}, " ")
	}
	selected, _, ok := chooseItems(p.sc, func(query string) []session.Session {
		return fuzzy.Rank(strings.TrimSpace(query), cands, jumpRows, func(i int) string { return texts[i] })
	}, func(query string, shown []session.Session, menu *menuState) []string {
		return p.overlay(p.jumpBox(query, shown, menu))
	}, chooseOptions{vim: p.Config.PopupVimOn(), resetOnQuery: true})
	return selected, ok
}

func (p *picker) jumpBox(query string, shown []session.Session, menu *menuState) []string {
	inner := 64
	if m := p.sc.cols - 6; m > 0 && inner > m {
		inner = m
	}
	var body []string
	if len(shown) == 0 {
		body = append(body, view.ANSI("2", "(no match)"))
	}
	for i, s := range shown {
		name := cmp.Or(s.Name, s.Title, "(no title)")
		line := view.Clip(name, inner*2/5) + view.ANSI("2", " · "+view.Clip(view.TildePath(s.Dir), inner*2/5)+" · "+view.UpdatedAge(s, p.Meta[session.Key(s)]))
		if i == menu.cursor {
			line = "\x1b[7m" + view.Pad(view.StripANSI(line), inner) + "\x1b[0m"
		}
		body = append(body, line)
	}
	return menu.box(p.sc, inner, []string{view.ANSI("1;36", "jump ❯ ") + query + menu.filter.caret()}, body, []string{view.ANSI("2", cmp.Or(menu.filter.hint(), "type to find · enter opens · esc closes"))})
}

func (p *picker) yankSel() {
	if p.visual >= 0 || len(p.marks) != 0 {
		var ids []string
		visibleMarks := 0
		for row, i := range p.matches {
			if i < 0 {
				continue
			}
			s := p.Sessions[i]
			if p.marks[session.Key(s)] {
				visibleMarks++
			} else if !p.inVisual(row) {
				continue
			}
			ids = append(ids, p.selectionID(s))
		}
		// Explicit marks persist across filters and collapsed groups. Include
		// any off-list marks after visible rows, in the current Session sort.
		if visibleMarks < len(p.marks) {
			for _, s := range p.Sessions {
				if p.marks[session.Key(s)] {
					ids = append(ids, p.selectionID(s))
				}
			}
		}
		if p.yankSelection(ids, "no Session IDs in selection") {
			p.clearVisual()
			clear(p.marks)
		}
		return
	}
	s, ok := p.cur()
	if !ok {
		return
	}
	if s.NonAgent {
		p.flash("Not an agent Session")
		return
	}
	p.yankID(p.SessionID(s), "")
}

// A routed pane can already have a verified Session ID before first save.
// Never include a pane handle or process row in a list of Session IDs.
func (p *picker) selectionID(s session.Session) string {
	if s.NonAgent || s.ID == "" {
		return ""
	}
	id := p.SessionID(s)
	local := strings.TrimPrefix(id, s.Host+"/")
	if strings.HasPrefix(local, "pane-") || strings.HasPrefix(local, "proc-") {
		return ""
	}
	if s.Host != "" && local == id {
		return s.Host + "/" + id
	}
	return id
}

func (p *picker) yankSelection(ids []string, empty string) bool {
	seen := make(map[string]bool, len(ids))
	unique := ids[:0]
	for _, id := range ids {
		appendUniqueStr(&unique, seen, id)
	}
	if len(unique) == 0 {
		p.notice = empty
		return false
	}
	sep := "\n"
	if p.Config.YankSeparator == "comma" {
		sep = ","
	}
	return p.copyIDs(strings.Join(unique, sep), fmt.Sprintf("%d Session ID%s", len(unique), plural(len(unique))))
}

func (p *picker) yankID(id, source string) {
	if source != "" {
		source = " (" + source + ")"
	}
	p.copyIDs(id, id+source)
}

func (p *picker) copyIDs(text, description string) bool {
	if err := clipboard.Copy(text, p.sc.out); err != nil {
		p.reportError("Copy Session ID: ", err)
		return false
	}
	p.notice = view.ANSI("1;36", "yanked "+description)
	return true
}

func (p *picker) yankOrigin() {
	if s, source := p.originOrRecent(); source != "" {
		p.yankID(p.SessionID(s), source)
	}
}

// Pre-save routed Sessions keep a pane key in the picker until first save.
func (v *View) SessionID(s session.Session) string {
	if s.LivePane != "" && v.Inventory != nil {
		if pane := v.Inventory.LiveSessions[session.Key(s)]; pane.SessionVerified && pane.SessionID != "" {
			return pane.SessionID
		}
	}
	return session.Key(s)
}

// Only a live binding to the exact Target counts. History memberships can
// include stopped Sessions and Sessions that have since moved elsewhere.
func (p *picker) liveTargetKeys(s session.Session) iter.Seq[string] {
	return func(yield func(string) bool) {
		if s.NonAgent {
			return
		}
		key := session.Key(s)
		if rt, ok := p.RemoteState[key]; s.Host != "" && ok && rt.State != state.Live {
			return
		}
		for loc := range p.locations.targets(key, s.Host != "") {
			if loc.IsTarget() && !yield(loc.Key()) {
				return
			}
		}
	}
}

func (p *picker) yankLocationSelection() {
	l := &p.locations
	marked := l.selection()
	// Bucket once in Session order, then emit in displayed Target order.
	type target struct{ host, key string }
	byTarget := make(map[target][]string, len(marked))
	for _, s := range p.Sessions {
		for key := range p.liveTargetKeys(s) {
			if marked[key] {
				t := target{s.Host, key}
				byTarget[t] = append(byTarget[t], p.selectionID(s))
			}
		}
	}
	var ids []string
	for _, r := range l.visible {
		if r.IsTarget() && !r.closed {
			ids = append(ids, byTarget[target{r.host, r.Key()}]...)
		}
	}
	if p.yankSelection(ids, "no live Session IDs in selected Locations") {
		l.clearSelection()
	}
}

func (p *picker) yankLocation() {
	l := &p.locations
	if l.hasSelection() {
		p.yankLocationSelection()
		return
	}
	r := l.selected
	p.notice = "no live session in location"
	if !r.IsTarget() || r.closed || l.unavailable && !r.remote() || len(l.visible) == 0 {
		return
	}
	origin, target := p.OriginKey(), r.Key()
	var best session.Session
	count := 0
	for _, s := range p.Sessions {
		if s.Host != r.host {
			continue
		}
		member := false
		for key := range p.liveTargetKeys(s) {
			if key == target {
				member = true
				break
			}
		}
		if !member {
			continue
		}
		key := session.Key(s)
		count++
		if count == 1 || key == origin || (session.Key(best) != origin && s.LastOpened.After(best.LastOpened)) {
			best = s
		}
	}
	if count > 0 {
		var source string
		if count > 1 {
			source = r.path()
		}
		p.yankID(p.SessionID(best), source)
	}
}
