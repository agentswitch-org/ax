package finder

import (
	"fmt"
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/fuzzy"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/agentswitch-org/ax/internal/view"
)

func (p *picker) resetView() {
	ref := p.cursorRef()
	p.mode, p.committed = mNormal, 0
	p.query, p.hostFilter, p.groupFilter = "", "", ""
	p.scope, p.archive = scopeAll, retention.All
	p.filterCol, p.filterKey = p.selCol, view.ColumnKey(p.Config, p.selCol)
	p.expandGroups()
	p.marks = map[string]bool{}
	p.clearVisual()
	p.awaitingBind = false
	for i := range p.searches {
		s := &p.searches[i]
		if s.timer != nil {
			s.timer.Stop()
		}
		s.hits, s.query, s.again = nil, "", false
	}
	p.saveCurrentPrefs()
	p.recomputeKeeping(ref)
	p.notice = "view reset: all indexed sessions, including archived"
}

func (p *picker) expandGroups() {
	p.collapsed = map[string]bool{}
	if p.groupBy != "" {
		for _, s := range p.Sessions {
			key, _ := p.pivotKey(s)
			p.collapsed[key] = false
		}
	}
}

func (p *picker) resetHint() string {
	key := p.km.Key(keys.ResetView)
	if key == "" || p.km.Lookup(keys.NormKey(key)) != keys.ResetView {
		return hintKey(p.km.Key(keys.Help), "view controls", false)
	}
	return hintKey(key, "reset view", true)
}

var stateChoices = []struct {
	label   string
	scope   scopeMode
	archive retention.ArchiveFilter
}{
	{"All sessions", scopeAll, retention.All},
	{"Running", scopeLive, retention.All},
	{"Working", scopeWorking, retention.All},
	{"Unarchived", scopeAll, retention.ActiveOnly},
	{"Archived", scopeAll, retention.ArchivedOnly},
}

func (p *picker) stateLabel() string {
	for _, choice := range stateChoices {
		if choice.scope == p.scope && choice.archive == p.archive {
			return choice.label
		}
	}
	return "Filtered sessions"
}

func (p *picker) chooseState() {
	labels := make([]string, len(stateChoices))
	for i, choice := range stateChoices {
		labels[i] = choice.label
	}
	if i := p.chooseView("State", labels); i >= 0 {
		p.scope, p.archive = stateChoices[i].scope, stateChoices[i].archive
		p.recompute()
	}
}

func groupLabel(group string) string {
	switch group {
	case "":
		return "None"
	case "dir":
		return "Directory"
	case "host":
		return "Host"
	case "run":
		return "Group"
	default:
		return "Tag: " + strings.TrimPrefix(group, "tag:")
	}
}

func (p *picker) chooseView(title string, labels []string) int {
	item, _, ok := chooseItems(p.sc, func(query string) []string {
		return fuzzy.Rank(query, labels, 0, func(i int) string { return labels[i] })
	}, func(query string, items []string, menu *menuState) []string {
		return p.overlay(chooseBox(p.sc, title, "", query, items, menu))
	}, p.Config.PopupVimOn(), true, false)
	if ok {
		return slices.Index(labels, item)
	}
	return -1
}

func (p *picker) enterHint() string {
	if g, ok := p.rowHeader(p.cursor); ok {
		if g.collapsed {
			return "expand group"
		}
		return "collapse group"
	}
	if p.visual >= 0 {
		return "mark selection"
	}
	_, ok := p.cur()
	if len(p.marks) > 0 {
		picked := p.selection()
		if len(picked) > 1 {
			return fmt.Sprintf("open %d sessions", len(picked))
		}
		if len(picked) == 1 {
			ok = true
		}
	}
	if !ok {
		return ""
	}
	return "open"
}

func (p *picker) filteredEmptyLines() []string {
	message := "no sessions match this view"
	if strings.TrimSpace(p.query) != "" && (p.mode != mNormal || p.committed != 0) {
		message = "no sessions match this search"
		q := strings.TrimSpace(p.query)
		if p.contentMode() && (p.searches[localSearch].query != q || (p.RemoteSearch != nil && p.searches[remoteSearch].query != q)) {
			message = "searching transcript text…"
		}
	}
	filters := p.statusSegment()
	return []string{
		"  " + view.ANSI("1", message),
		"  " + filters,
		"  " + p.resetHint() + view.ANSI("2", " · includes archived sessions"),
	}
}
