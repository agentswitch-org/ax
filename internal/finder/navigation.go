package finder

import (
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/fuzzy"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/agentswitch-org/ax/internal/view"
)

func (p *picker) resetView() {
	ref := p.cursorRef()
	p.locations.clearSelection()
	p.locations.muxFilter = ""
	p.locations.groupBy = ""
	p.locations.hostFilter = ""
	p.locations.query, p.locations.typing = "", false
	p.locations.rebuild()
	p.locations.selectRow(locationRow{})
	p.mode, p.committed = mNormal, 0
	p.query, p.hostFilter, p.groupFilter = "", "", ""
	p.scope, p.archive = scopeMain, retention.ActiveOnly
	p.filterCol, p.filterKey = p.selCol, view.ColumnKey(p.Config, p.selCol)
	p.expandGroups()
	p.marks = map[string]bool{}
	p.clearVisual()
	p.awaitingBind = false
	p.resetContentSearch()
	p.saveCurrentPrefs()
	p.recomputeKeeping(ref)
	p.notice = "view reset: all active sessions"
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

type stateChoice struct {
	label   string
	scope   scopeMode
	archive retention.ArchiveFilter
}

var stateChoices = []stateChoice{
	{"All", scopeMain, retention.ActiveOnly},
	{"Live", scopeLive, retention.ActiveOnly},
	{"Needs you", scopeNeedsYou, retention.ActiveOnly},
	{"Working", scopeWorking, retention.ActiveOnly},
	{"Idle", scopeIdle, retention.ActiveOnly},
	{"All + subagents", scopeAll, retention.ActiveOnly},
	{"Archived", scopeAll, retention.ArchivedOnly},
}

func (p *picker) sessionStates() []stateChoice {
	return stateChoices
}

func (p *picker) stateLabel() string {
	for _, choice := range stateChoices {
		if choice.scope == p.scope && choice.archive == p.archive {
			return choice.label
		}
	}
	if p.archive == retention.All {
		if p.scope == scopeAll {
			return "All + archived"
		}
		return "All"
	}
	return "Filtered"
}

func (p *picker) chooseState() {
	choices := p.sessionStates()
	labels := make([]string, len(choices))
	for i, choice := range choices {
		labels[i] = choice.label
	}
	p.cycleView("State", labels, p.stateLabel(), p.cycleKeys(keys.Scope, keys.Archive), func(p *picker, i int) {
		p.scope, p.archive = choices[i].scope, choices[i].archive
	})
}

func groupLabel(group string) string {
	switch group {
	case "", "none":
		return "None"
	case "host":
		return "Host"
	case "dir":
		return "Directory"
	case "harness":
		return "Harness"
	case "location":
		return "Location"
	case "model":
		return "Model"
	case "run":
		return "Run"
	case "state":
		return "State"
	default:
		return "Tag: " + strings.TrimPrefix(group, "tag:")
	}
}

func locGroupLabel(group string) string {
	switch group {
	case "host":
		return "Host"
	case "mux":
		return "Mux"
	default:
		return "None"
	}
}

func (p *picker) cycleKeys(actions ...keys.Action) []string {
	var bindings []string
	for _, action := range actions {
		for _, key := range p.km.Keys(action) {
			switch key {
			case "", "i", "enter", "esc", "ctrl-c": // reserved by the popup
			default:
				bindings = append(bindings, key)
			}
		}
	}
	return bindings
}

// The opening key is the first toggle. Preview each toggle against the original
// picker so cycling through an empty view can't lose the selected Session.
func (p *picker) cycleView(title string, labels []string, current string, bindings []string, set func(*picker, int)) bool {
	apply := func(i int) bool {
		if i < 0 {
			return false
		}
		set(p, i)
		p.recompute()
		return true
	}
	if !p.Config.PopupVimOn() {
		return apply(p.chooseView(title, labels))
	}

	query, matches := "", labels
	active := (slices.Index(labels, current) + 1) % len(labels)
	menu := &menuState{filter: filterNormal, cycleKeys: bindings, cursor: active}
	var preview picker
	show := func() {
		preview = *p
		preview.locations.activity = nil // summarize rebuilds this map in place
		set(&preview, active)
		preview.recompute()
	}
	show()
	for {
		p.sc.render(preview.overlay(chooseBox(p.sc, title, "", query, matches, nil, menu)))
		e, handled := menu.nextFiltered(p.sc, len(matches), ev{t: evEnter})
		if handled {
			continue
		}
		switch e.t {
		case evCtrlC:
			return false
		case evEsc:
			return apply(active)
		case evEnter, evCycle:
			if len(matches) == 0 {
				continue
			}
			if e.t == evCycle {
				menu.cursor = (menu.cursor + 1) % len(matches)
			}
			active = slices.Index(labels, matches[menu.cursor])
			if e.t == evEnter {
				return apply(active)
			}
			show()
		}
		if edited := menu.editQuery(query, e); edited != query {
			query, menu.cursor = edited, 0
			matches = fuzzy.Rank(query, labels, 0, func(i int) string { return labels[i] })
		}
	}
}

func (p *picker) chooseView(title string, labels []string) int {
	item, _, ok := chooseItems(p.sc, func(query string) []string {
		return fuzzy.Rank(query, labels, 0, func(i int) string { return labels[i] })
	}, func(query string, items []string, menu *menuState) []string {
		return p.overlay(chooseBox(p.sc, title, "", query, items, nil, menu))
	}, chooseOptions{vim: p.Config.PopupVimOn(), resetOnQuery: true})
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
	return ""
}

func (p *picker) filteredEmptyLines() []string {
	message := "No matching sessions"
	if p.locations.selected.liveOnly && len(p.locations.native) == 0 {
		message = "No sessions in live locations"
	}
	if (p.locations.selected.unlocated || p.locations.selected.liveOnly) && p.locations.unavailable {
		message = "Locations unavailable"
	}
	if p.locations.selected.SessionID != "" && len(p.locations.agents) == 0 {
		message = "No sessions in this location"
	}
	if strings.TrimSpace(p.query) != "" && (p.mode != mNormal || p.committed != 0) {
		message = "No sessions match this search"
		q := strings.TrimSpace(p.query)
		if p.contentMode() && (p.searches[localSearch].query != q || (p.RemoteSearch != nil && p.searches[remoteSearch].query != q)) {
			message = "searching transcript text…"
		}
	}
	return []string{view.ANSI("2", message)}
}
