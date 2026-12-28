package finder

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/fuzzy"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/agentswitch-org/ax/internal/uistate"
	"github.com/agentswitch-org/ax/internal/view"
)

func (p *picker) resetView() {
	ref := p.cursorRef()
	p.clearLocationQuery()
	p.dismissed = nil
	p.locations.dismissed = nil
	p.locations.clearSelection()
	p.queryHostKeys, p.queryHostPrev, p.queryLocationPrev = nil, nil, nil
	p.locations.queryHosts, p.locations.queryLocations = nil, nil
	p.locations.muxFilter = ""
	p.locations.groupBy = ""
	p.locations.hostFilter = ""
	p.locations.query, p.locations.typing = "", false
	p.resetPresetSelections()
	p.locations.rebuild()
	p.locations.selectRow(locationRow{})
	p.mode, p.committed = mNormal, 0
	p.query, p.hostFilter, p.groupFilter = "", "", ""
	p.dismissAXQLResults()
	p.resetAXQLState()
	p.filterCol, p.filterKey = p.selCol, view.ColumnKey(p.Config, p.selCol)
	p.expandGroups()
	p.marks = map[string]bool{}
	p.clearVisual()
	p.awaitingBind = false
	p.resetContentSearch()
	p.saveCurrentPrefs()
	p.recomputeKeeping(ref)
	p.notice = "view reset: active top-level sessions"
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
	{"Top-level", scopeMain, retention.ActiveOnly},
	{"Live top-level", scopeLive, retention.ActiveOnly},
	{"Needs you", scopeNeedsYou, retention.ActiveOnly},
	{"Working", scopeWorking, retention.ActiveOnly},
	{"Idle", scopeIdle, retention.ActiveOnly},
	{"All + subagents", scopeAll, retention.ActiveOnly},
	{"Live + subagents", scopeLiveAll, retention.ActiveOnly},
	{"Subagents", scopeSubagents, retention.ActiveOnly},
	{"Archived", scopeAll, retention.ArchivedOnly},
}

func (p *picker) sessionStates() []stateChoice {
	return stateChoices
}

func (p *picker) stateLabel() string {
	return p.presetStateLabel()
}

func (p *picker) chooseState() {
	choices := p.presetStateChoices()
	labels := make([]string, len(choices))
	for i, choice := range choices {
		labels[i] = choice.label
	}
	p.cycleView("State", labels, p.stateLabel(), p.cycleMenu(keys.Scope, keys.Archive), func(p *picker, i int) {
		if p.axqlFilter.active {
			p.exitAXQLFilterPreserving("state")
		}
		p.setSessionStatePreset(choices[i].id)
	})
}

func allPrefixed(items []string) (values, labels []string) {
	values = make([]string, 0, len(items)+1)
	labels = make([]string, 0, len(items)+1)
	values = append(values, "")
	labels = append(labels, "All")
	return append(values, items...), append(labels, items...)
}

func (p *picker) chooseHost() {
	hosts := p.machineNames()
	if len(hosts) < 2 {
		if p.queryHostKeys != nil {
			p.clearQueryScope("clear-hosts")
		}
		if p.hostFilter != "" || p.locations.hostFilter != "" {
			p.hostFilter = ""
			if p.locations.hostFilter != "" {
				p.locations.hostFilter = ""
				p.locations.rebuild()
			}
			p.recompute()
		}
		only := "local"
		if len(hosts) == 1 {
			only = hosts[0]
		}
		p.flash("Only one host active (" + only + ")")
		return
	}
	values, labels := allPrefixed(hosts)
	p.cycleView("Host", labels, cmp.Or(p.hostFilter, "All"), p.cycleMenu(keys.Machines), func(p *picker, i int) {
		if p.axqlFilter.active {
			p.exitAXQLFilterPreserving("host")
		}
		l := &p.locations
		p.queryHostKeys, p.queryHostPrev, l.queryHosts = nil, nil, nil
		p.hostFilter, l.hostFilter = values[i], values[i]
		if l.remoteHost() {
			// A peer can have saved Sessions without a single live Target.
			l.clearSelection()
			l.muxFilter, l.query, l.typing = "", "", false
			l.selected = locationRow{}
			p.marks = map[string]bool{}
			p.clearVisual()
		}
		l.rebuild()
	})
}

var groupLabels = map[string]string{
	"":            "None",
	"host":        "Host",
	"dir":         "Directory",
	"harness":     "Harness",
	"location":    "Location",
	"mux":         "Client",
	"model":       "Model",
	"run":         "Run",
	"state":       "State",
	"status":      "Status",
	"lifecycle":   "Lifecycle",
	"activity":    "Activity",
	"effort":      "Effort",
	"yolo":        "YOLO",
	"archived":    "Archived",
	"tag:project": "Project",
}

func groupLabel(group string) string {
	group = uistate.CanonicalGroupBy(group)
	if label, ok := groupLabels[group]; ok {
		return label
	}
	return "Tag: " + strings.TrimPrefix(group, "tag:")
}

func locGroupLabel(group string) string {
	if group == "host" || group == "mux" {
		return groupLabels[group]
	}
	return "None"
}

func (p *picker) cycleMenu(actions ...keys.Action) *menuState {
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
	return &menuState{filter: filterNormal, cycleKeys: bindings, cancelOnEsc: slices.Contains(actions, keys.Machines)}
}

func (p *picker) previewCopy() picker {
	preview := *p
	preview.matches, preview.baseBuf, preview.matchBuf = nil, nil, nil
	preview.collapsed = maps.Clone(p.collapsed)
	preview.marks = maps.Clone(p.marks)
	preview.axqlFilter.keys = maps.Clone(p.axqlFilter.keys)
	preview.axqlFilter.keyOrder = slices.Clone(p.axqlFilter.keyOrder)
	preview.locations.activity = nil // summarize rebuilds this map in place
	preview.locations.marks = maps.Clone(p.locations.marks)
	preview.locations.collapsed = maps.Clone(p.locations.collapsed)
	preview.locations.agents = maps.Clone(p.locations.agents)
	preview.locations.childCounts = maps.Clone(p.locations.childCounts)
	preview.locations.groupCounts = maps.Clone(p.locations.groupCounts)
	preview.locations.rows = slices.Clone(p.locations.rows)
	preview.locations.visible = slices.Clone(p.locations.visible)
	preview.presets = p.clonePresetStateForPreview()
	preview.wireLocationPresets()
	return preview
}

// The opening key is the first toggle. Preview each toggle against the original
// picker so cycling through an empty view can't lose the selected Session.
func (p *picker) cycleView(title string, labels []string, current string, menu *menuState, set func(*picker, int)) bool {
	if len(labels) == 0 {
		return false
	}
	apply := func(i int) bool {
		if i < 0 {
			return false
		}
		wasAXQL := p.axqlFilter.active
		set(p, i)
		p.recompute()
		if wasAXQL && !p.axqlFilter.active {
			p.pruneInvisibleMarks()
		}
		return true
	}
	if !p.Config.PopupVimOn() {
		return apply(p.chooseView(title, labels))
	}

	query, matches := "", labels
	active := (slices.Index(labels, current) + 1) % len(labels)
	menu.cursor = active
	defer menu.stopHold()
	var preview picker
	show := func() {
		preview = p.previewCopy()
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
			return !menu.cancelOnEsc && apply(active)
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
	if cur, ok := p.cur(); ok && cur.NonAgent {
		return "focus pane"
	}
	return ""
}

func (p *picker) filteredEmptyLines() []string {
	if p.axqlFilter.active {
		return p.axqlEmptyLines()
	}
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
	lines := []string{view.ANSI("2", message)}
	if p.hiddenSubagents > 0 && message != "Locations unavailable" && message != "searching transcript text…" {
		hint := fmt.Sprintf("%d subagent%s hidden by %s", p.hiddenSubagents, plural(p.hiddenSubagents), p.stateLabel())
		key := p.stateShortcutKey()
		if p.filterKind() == mFilter && p.filterColumn() < 0 && strings.TrimSpace(p.query) != "" {
			if p.mode == mNormal && key != "" {
				hint += " — search an exact/8+ char ID or press " + key
			} else {
				hint += " — search an exact/8+ char ID or switch State"
			}
		} else if key != "" {
			hint += " — press " + key + " for + subagents"
		} else {
			hint += " — switch State to + subagents"
		}
		lines = append(lines, view.ANSI("2", hint))
	}
	return lines
}
