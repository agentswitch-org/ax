package finder

import (
	"cmp"
	"strings"

	"github.com/agentswitch-org/ax/internal/clipboard"
	"github.com/agentswitch-org/ax/internal/fuzzy"
	"github.com/agentswitch-org/ax/internal/session"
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
	s, ok := p.cur()
	if !ok {
		return
	}
	if s.NonAgent {
		p.flash("Not an agent Session")
		return
	}
	p.yankID(s.ID, "")
}

func (p *picker) yankID(id, source string) {
	if err := clipboard.Copy(id, p.sc.out); err != nil {
		p.reportError("Copy Session ID: ", err)
		return
	}
	if source != "" {
		source = " (" + source + ")"
	}
	p.notice = view.ANSI("1;36", "yanked "+id+source)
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

func (p *picker) yankLocation() {
	l := &p.locations
	r := l.selected
	p.notice = "no live session in target"
	if !r.IsTarget() || r.closed || l.unavailable && !r.remote() || len(l.visible) == 0 {
		return
	}
	origin := p.OriginKey()
	var best session.Session
	count := 0
	for _, s := range p.Sessions {
		if s.NonAgent {
			continue
		}
		key := session.Key(s)
		if r.remote() {
			loc, ok := l.remoteLive[key]
			if !ok || s.Host != r.host || !r.includes(loc) {
				continue
			}
		} else if pane, ok := l.native[key]; !ok || pane.Dead || !r.includes(pane.Location) {
			continue
		}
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
