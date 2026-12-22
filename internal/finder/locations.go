package finder

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/fuzzy"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

type locationRow struct {
	mux.Location
	host                        string
	closed, unlocated, liveOnly bool
	action                      string
	sectionHeader               string
	groupKey                    string
	groupDim                    string
}

func locGroupKey(dim, name string) string {
	return "group:" + dim + ":" + name
}

func (r locationRow) remote() bool { return r.host != "" }

func (r locationRow) hostName() string { return cmp.Or(r.host, "local") }

func (r locationRow) remoteHostGroup() bool {
	return r.groupDim == "host" && r.sectionHeader != "" && r.sectionHeader != "local"
}

// A live parent requests a separate Target for each Session, just as in M.
func (r locationRow) moveDestination() bool { return r.SessionID != "" && !r.closed && !r.remote() }

func (r locationRow) includes(l mux.Location) bool {
	return r.ParentKey() == l.ParentKey() && (r.WindowID == "" || r.WindowID == l.WindowID)
}

func (r locationRow) label() string {
	if r.sectionHeader != "" {
		return r.sectionHeader
	}
	if r.liveOnly {
		return "Live Locations"
	}
	if r.unlocated {
		return "No Location"
	}
	if r.SessionID == "" {
		return "All Locations"
	}
	return r.DisplayName()
}

func (r locationRow) path() string {
	if r.WindowID == "" {
		return r.label()
	}
	return r.DisplayPath()
}

func (r locationRow) parentLabel() string {
	r.WindowID = ""
	return r.label()
}

type locationActivity uint8

const (
	locationUnread locationActivity = iota + 1
	locationNeedsInput
)

type locationSidebar struct {
	scope                                          string
	muxFilter                                      string
	hostFilter                                     string
	groupBy                                        string // "", "host", "mux"
	muxNames                                       []string
	hosts, sessionHosts                            []string
	origin                                         mux.Location
	hidden, focused, desc, unavailable, hideClosed bool
	revision, top, width, fitWidth                 int
	rows, visible                                  []locationRow
	query                                          string
	typing                                         bool
	selected                                       locationRow
	visualKey                                      string
	marks                                          map[string]bool
	collapsed                                      map[string]bool
	childCounts                                    map[string]int
	groupCounts                                    map[string]int
	agents                                         map[string]bool
	activity                                       map[string]locationActivity
	records, live                                  map[string]mux.LocationRecord
	native                                         map[string]mux.Pane
	nonAgentPanes                                  map[string]mux.Pane
	remoteRecords                                  map[string]RemoteLocation
	remoteLive                                     map[string]mux.Location
}

func (l *locationSidebar) hasSidebar() bool {
	return l.scope != "" || len(l.remoteRecords) > 0 || len(l.sessionHosts) > 0
}

func (l *locationSidebar) remoteHost() bool {
	return l.hostFilter != "" && l.hostFilter != "local"
}

func (l *locationSidebar) peerOnly() bool {
	return l.remoteHost() || l.selected.remoteHostGroup()
}

func (l *locationSidebar) backend() string { name, _, _ := strings.Cut(l.scope, ":"); return name }

func locationOwner(loc mux.Location) string {
	owner, _, ok := strings.Cut(loc.Instance, "::")
	if !ok {
		return ""
	}
	return owner
}

func (l *locationSidebar) selectedControls() mux.LocationControls {
	owner := locationOwner(l.selected.Location)
	if l.selected.SessionID == "" {
		owner = l.muxFilter
	}
	return mux.Controls(cmp.Or(owner, l.backend()))
}

func (l *locationSidebar) activeMuxes() []string {
	return l.muxes(false)
}

func (l *locationSidebar) browsableMuxes() []string {
	return l.muxes(!l.hideClosed || l.unavailable)
}

func (l *locationSidebar) muxes(includeHistory bool) []string {
	seen := map[string]bool{}
	var out []string
	add := func(name string) {
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	for _, name := range l.muxNames {
		add(name)
	}
	if !l.unavailable {
		for _, rec := range l.live {
			add(locationOwner(rec.Location))
		}
	}
	if includeHistory {
		for _, rec := range l.records {
			add(locationOwner(rec.Location))
		}
	}
	slices.Sort(out)
	return out
}

func (l *locationSidebar) paneMatchesMux(pane mux.Pane) bool {
	return l.muxFilter == "" || locationOwner(pane.Location) == l.muxFilter
}

func (l *locationSidebar) recordMatchesMux(loc mux.Location) bool {
	return l.muxFilter == "" || locationOwner(loc) == l.muxFilter
}

func (l *locationSidebar) markActivity(key string, activity locationActivity) {
	if pane, ok := l.native[key]; ok {
		l.markLocation(pane.Location, activity)
		return
	}
	if loc, ok := l.remoteLive[key]; ok {
		l.markLocation(loc, activity)
	}
}

func (l *locationSidebar) markLocation(loc mux.Location, activity locationActivity) {
	if l.activity == nil {
		l.activity = make(map[string]locationActivity)
	}
	l.activity[loc.Key()] = max(l.activity[loc.Key()], activity)
	loc.WindowID = ""
	l.activity[loc.Key()] = max(l.activity[loc.Key()], activity)
}

func (l *locationSidebar) activityDot(row locationRow) string {
	var activity locationActivity
	if row.sectionHeader != "" && l.collapsed[row.groupKey] {
		activity = l.groupActivity(row.groupKey)
	} else if (!l.unavailable || row.remote()) && row.SessionID != "" {
		activity = l.activity[row.Key()]
	}
	switch activity {
	case locationNeedsInput:
		return " " + view.ANSI("31", "•") + " "
	case locationUnread:
		return " " + view.ANSI("33", "•") + " "
	}
	return ""
}

func (l *locationSidebar) groupActivity(gk string) locationActivity {
	var best locationActivity
	for _, r := range l.rows {
		if r.sectionHeader == "" && r.groupKey == gk && r.SessionID != "" {
			best = max(best, l.activity[r.Key()])
		}
	}
	return best
}

func (l *locationSidebar) selectRow(r locationRow) {
	l.selected = r
	l.agents = nil
	if r.remoteHostGroup() || (r == (locationRow{}) && l.muxFilter == "") {
		return
	}
	l.agents = map[string]bool{}
	allInMux := r.SessionID == "" && !r.unlocated && !r.liveOnly && r.sectionHeader == "" && l.muxFilter != ""
	inSection := func(loc mux.Location, host string) bool {
		if r.sectionHeader == "" {
			return false
		}
		if r.groupDim == "host" {
			return cmp.Or(host, "local") == r.sectionHeader
		}
		if host != "" {
			return host == r.sectionHeader
		}
		return cmp.Or(locationOwner(loc), l.backend(), "mux") == r.sectionHeader
	}
	for key, pane := range l.native {
		if r.unlocated {
			l.agents[key] = true
		} else if (allInMux || r.liveOnly || inSection(pane.Location, "") || (r.sectionHeader == "" && r.includes(pane.Location))) && l.paneMatchesMux(pane) {
			l.agents[key] = true
		}
	}
	latest := map[string]bool{}
	for _, record := range l.records {
		for _, id := range record.Latest {
			latest[id] = true
		}
	}
	for k, record := range l.records {
		_, live := l.live[k]
		if !r.unlocated && !l.recordMatchesMux(record.Location) {
			continue
		}
		resurrected, hasResurrected := l.resurrectedLiveFor(record)
		matches := r.unlocated || allInMux || inSection(record.Location, "") ||
			(r.sectionHeader == "" && r.includes(record.Location)) ||
			(r.liveOnly && (live || hasResurrected) && record.IsTarget()) ||
			(hasResurrected && r.sectionHeader == "" && r.includes(resurrected.Location))
		if matches {
			for _, id := range record.Agents {
				if _, running := l.native[id]; !running && (!latest[id] || slices.Contains(record.Latest, id)) {
					l.agents[id] = true
				}
			}
		}
	}
	for key, loc := range l.remoteLive {
		if r.unlocated {
			l.agents[key] = true
		} else if l.muxFilter == "" {
			host, _, _ := strings.Cut(key, "/")
			if r.liveOnly || inSection(loc, host) || (r.sectionHeader == "" && r.includes(loc)) {
				l.agents[key] = true
			}
		}
	}
}

func (l *locationSidebar) historyRow(key string) bool {
	_, liveLocal := l.native[key]
	_, liveRemote := l.remoteLive[key]
	return !liveLocal && !liveRemote && (l.selected.liveOnly || l.selected.sectionHeader != "" || l.selected.SessionID != "") && l.agents[key]
}

func (p *picker) nonAgentPaneFor(s session.Session) (mux.Pane, bool) {
	key := session.Key(s)
	if pane, ok := p.locations.nonAgentPanes[key]; ok {
		return pane, true
	}
	if p.Inventory != nil && s.LivePane != "" {
		for _, pane := range p.Inventory.Panes {
			if !pane.Dead && pane.Target() == s.LivePane {
				return pane, true
			}
		}
	}
	return mux.Pane{}, false
}

func (p *picker) includeNonAgentLocationRow(s session.Session, m view.RowMeta) bool {
	l := &p.locations
	if l.query != "" && len(l.visible) == 0 {
		return false
	}
	if l.selected.unlocated || l.unavailable {
		return false
	}
	pane, ok := p.nonAgentPaneFor(s)
	if !ok {
		if l.muxFilter != "" {
			return cmp.Or(m.Mux, s.Mux) == l.muxFilter && (l.selected == (locationRow{}) || l.selected.liveOnly)
		}
		if l.selected == (locationRow{}) || l.selected.liveOnly {
			return true
		}
		if l.selected.sectionHeader != "" && l.selected.groupDim == "host" {
			return l.selected.sectionHeader == cmp.Or(s.Host, "local")
		}
		return m.LocationKey != "" && l.selected.Key() == m.LocationKey
	}
	if !l.paneMatchesMux(pane) {
		return false
	}
	if l.selected.sectionHeader != "" {
		if l.selected.groupDim == "host" {
			return l.selected.sectionHeader == cmp.Or(s.Host, "local")
		}
		return cmp.Or(locationOwner(pane.Location), l.backend(), "mux") == l.selected.sectionHeader
	}
	if l.selected.SessionID == "" {
		return true
	}
	return l.selected.includes(pane.Location)
}

func (p *picker) includeLocationRow(key string, m view.RowMeta) bool {
	l := &p.locations
	if !l.unavailable && l.muxFilter == "" && m.State == state.Live {
		r := l.selected
		if r.liveOnly || r.groupDim == "host" && r.sectionHeader == "local" && !strings.Contains(key, "/") {
			return true
		}
	}
	return l.matches(key) && (!l.historyRow(key) || !l.hideClosed && m.State != state.Live)
}

func (l *locationSidebar) matches(key string) bool {
	if l.query != "" && len(l.visible) == 0 {
		return false
	}
	if l.selected.remoteHostGroup() {
		host, _, remote := strings.Cut(key, "/")
		return l.muxFilter == "" && remote && host == l.selected.sectionHeader
	}
	if l.selected.liveOnly {
		if pane, running := l.native[key]; running && l.paneMatchesMux(pane) {
			return !l.unavailable
		}
		if _, running := l.remoteLive[key]; running && l.muxFilter == "" {
			return true
		}
		return !l.unavailable && !l.hideClosed && l.agents[key]
	}
	if l.selected.unlocated {
		return (!l.unavailable || len(l.remoteRecords) > 0) && !l.agents[key]
	}
	return l.agents == nil || l.agents[key]
}

func (l *locationSidebar) availableHosts() []string {
	seen := map[string]bool{}
	var out []string
	add := func(name string) {
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	for _, name := range l.hosts {
		add(name)
	}
	if len(l.records) > 0 || len(l.live) > 0 || l.scope != "" {
		add("local")
	}
	for _, rec := range l.remoteRecords {
		add(rec.Host)
	}
	return out
}

func (l *locationSidebar) groupDims() []string {
	dims := []string{""}
	if l.hostFilter == "" && (len(l.availableHosts()) > 1 || len(l.remoteRecords) > 0) {
		dims = append(dims, "host")
	}
	if l.muxFilter == "" && len(l.browsableMuxes()) > 1 {
		dims = append(dims, "mux")
	}
	return dims
}

func (l *locationSidebar) activeGroupBy() string {
	if l.groupBy != "" && slices.Contains(l.groupDims(), l.groupBy) {
		return l.groupBy
	}
	return ""
}

func (l *locationSidebar) rebuild() {
	if l.muxFilter != "" && !slices.Contains(l.browsableMuxes(), l.muxFilter) {
		l.muxFilter = ""
	}
	activeGroup := l.activeGroupBy()
	if l.muxFilter != "" && l.selected.SessionID != "" && (l.selected.remote() || locationOwner(l.selected.Location) != l.muxFilter) {
		l.selected = locationRow{liveOnly: true}
	}
	if l.hostFilter != "" && l.selected.SessionID != "" && l.selected.hostName() != l.hostFilter {
		l.selected = locationRow{liveOnly: true}
	}
	parents := map[string]locationRow{}
	children := map[string][]locationRow{}
	if !l.remoteHost() {
		for k, record := range l.records {
			_, live := l.live[k]
			if l.hideClosed && !l.unavailable && !live {
				continue
			}
			if !l.recordMatchesMux(record.Location) {
				continue
			}
			child := locationRow{Location: record.Location, closed: !live}
			pk := child.ParentKey()
			if child.WindowID != "" {
				children[pk] = append(children[pk], child)
			}
			if prev, ok := parents[pk]; !ok || prev.closed && live {
				parent := child
				parent.WindowID, parent.Window = "", ""
				parents[pk] = parent
			}
		}
	}
	if l.muxFilter == "" {
		for _, record := range l.remoteRecords {
			if record.Host == "" || record.SessionID == "" {
				continue
			}
			if l.hostFilter != "" && l.hostFilter != record.Host {
				continue
			}
			child := locationRow{Location: record.Location, host: record.Host}
			pk := child.ParentKey()
			if child.WindowID != "" {
				children[pk] = append(children[pk], child)
			}
			if _, ok := parents[pk]; !ok {
				parent := child
				parent.WindowID, parent.Window = "", ""
				parents[pk] = parent
			}
		}
	}
	groupHeaderFor := func(r locationRow) string {
		switch activeGroup {
		case "host":
			return r.hostName()
		case "mux":
			if r.remote() {
				return r.hostName()
			}
			return cmp.Or(locationOwner(r.Location), l.backend(), "mux")
		default:
			return ""
		}
	}
	order := func(a, b locationRow) int {
		if activeGroup != "" {
			if ga, gb := groupHeaderFor(a), groupHeaderFor(b); ga != gb {
				if activeGroup == "host" {
					if ga == "local" {
						return -1
					}
					if gb == "local" {
						return 1
					}
				}
				return strings.Compare(ga, gb)
			}
		}
		if a.closed != b.closed {
			if a.closed {
				return 1
			}
			return -1
		}
		if activeGroup == "" {
			if a.remote() != b.remote() {
				if a.remote() {
					return 1
				}
				return -1
			}
			if a.host != b.host {
				return strings.Compare(a.host, b.host)
			}
		}
		c := strings.Compare(strings.ToLower(a.label()), strings.ToLower(b.label()))
		if l.desc {
			c = -c
		}
		return cmp.Or(c, strings.Compare(a.Key(), b.Key()))
	}
	var groups []locationRow
	for _, r := range parents {
		groups = append(groups, r)
	}
	slices.SortFunc(groups, order)
	l.rows = []locationRow{{}, {liveOnly: true}}
	l.childCounts = make(map[string]int, len(groups))
	l.groupCounts = make(map[string]int)
	lastSection := ""
	for _, parent := range groups {
		gk := ""
		if activeGroup != "" {
			sec := groupHeaderFor(parent)
			gk = locGroupKey(activeGroup, sec)
			if sec != lastSection {
				lastSection = sec
				l.rows = append(l.rows, locationRow{sectionHeader: sec, groupKey: gk, groupDim: activeGroup})
			}
		}
		pk := parent.ParentKey()
		group := children[pk]
		slices.SortFunc(group, order)
		l.childCounts[pk] = len(group)
		if gk != "" {
			l.groupCounts[gk] += max(1, len(group))
			parent.groupKey = gk
			parent.groupDim = activeGroup
			for i := range group {
				group[i].groupKey = gk
				group[i].groupDim = activeGroup
			}
		}
		l.rows = append(l.rows, parent)
		l.rows = append(l.rows, group...)
	}
	// A peer with history but no Targets is a filter, not a foldable tree.
	if activeGroup == "host" && l.muxFilter == "" {
		for _, host := range l.sessionHosts {
			gk := locGroupKey("host", host)
			if l.groupCounts[gk] == 0 {
				l.rows = append(l.rows, locationRow{sectionHeader: host, groupKey: gk, groupDim: "host"})
			}
		}
	}
	l.rows = append(l.rows, locationRow{unlocated: true})
	if l.hideClosed && !l.unavailable && l.selected.WindowID != "" && !l.selected.remote() {
		if _, live := l.live[l.selected.Key()]; !live {
			l.selected.WindowID, l.selected.Window = "", ""
		}
	}
	if l.selected.remote() && l.selected.WindowID != "" {
		if _, ok := l.remoteRecords[l.selected.Key()]; !ok {
			l.selected.WindowID, l.selected.Window = "", ""
		}
	}
	l.filterRows()
}

func (l *locationSidebar) filterRows() {
	var previous map[string]bool
	if l.visualKey != "" {
		previous = l.selection()
	}
	if l.query != "" {
		var searchable []locationRow
		for _, r := range l.rows {
			if r.sectionHeader == "" {
				searchable = append(searchable, r)
			}
		}
		l.visible = fuzzy.Rank(l.query, searchable, 0, func(i int) string {
			if searchable[i].remote() {
				return searchable[i].host + " " + searchable[i].path()
			}
			return searchable[i].path()
		})
	} else if len(l.collapsed) > 0 {
		vis := make([]locationRow, 0, len(l.rows))
		for _, r := range l.rows {
			if r.sectionHeader == "" && r.groupKey != "" && l.collapsed[r.groupKey] {
				continue
			}
			if r.WindowID != "" && l.collapsed[r.ParentKey()] {
				continue
			}
			vis = append(vis, r)
		}
		l.visible = vis
		if l.selected.sectionHeader == "" && l.selected.groupKey != "" && l.collapsed[l.selected.groupKey] {
			for _, r := range vis {
				if r.sectionHeader != "" && r.groupKey == l.selected.groupKey {
					l.selected = r
					break
				}
			}
		} else if l.selected.WindowID != "" && l.collapsed[l.selected.ParentKey()] {
			l.selected.WindowID, l.selected.Window = "", ""
		}
	} else {
		l.visible = l.rows
	}
	if len(l.visible) > 0 {
		l.selectRow(l.visible[l.index()])
	}
	if previous != nil && !maps.Equal(previous, l.selection()) {
		l.marks, l.visualKey = previous, ""
	}
}

func (l *locationSidebar) firstRowY() int {
	first := 2
	if l.unavailable && l.hideClosed {
		first++
	}
	return first
}

func (l *locationSidebar) index() int {
	return max(0, slices.IndexFunc(l.visible, func(r locationRow) bool {
		if l.selected.sectionHeader != "" || r.sectionHeader != "" {
			return r.sectionHeader == l.selected.sectionHeader && r.groupKey == l.selected.groupKey
		}
		return r.liveOnly == l.selected.liveOnly && r.unlocated == l.selected.unlocated && r.Key() == l.selected.Key()
	}))
}

// Remember the sidebar selection, not the Target of the highlighted Session.
func (p *picker) rememberTarget() bool {
	l := &p.locations
	if l.scope == "" || l.unavailable {
		return false
	}
	previous := p.lastTargets[l.scope]
	if p.liveWindowSelected() {
		if p.lastTargets == nil {
			p.lastTargets = map[string]string{}
		}
		p.lastTargets[l.scope] = l.selected.Key()
	} else {
		delete(p.lastTargets, l.scope)
	}
	return previous != p.lastTargets[l.scope]
}

func (p *picker) applyLocations(inv *mux.Inventory, err error) {
	p.applyLocationsWithRecords(inv, err, nil, nil)
}

func (p *picker) applyLocationsWithRecords(inv *mux.Inventory, err error, preloaded map[string]mux.LocationRecord, preloadedErr error) {
	if inv == nil {
		return
	}
	l := &p.locations
	if l.scope == "" && inv.Scope != "" && err == nil && !l.hidden && !l.peerOnly() {
		if target, ok := inv.Windows[p.lastTargets[inv.Scope]]; ok && target.IsTarget() {
			l.selected = locationRow{Location: target.Location}
		} else if p.Config.DefaultLocation != "all" {
			l.selected = locationRow{liveOnly: true}
		}
	}
	if l.scope != inv.Scope {
		l.clearSelection()
	}
	l.scope = inv.Scope
	if cm, ok := p.mx.(interface{ ActiveMembers() []string }); ok {
		l.muxNames = cm.ActiveMembers()
	} else {
		l.muxNames = nil
	}
	if err != nil {
		if l.records == nil {
			var readErr error
			l.records, readErr = mux.EditLocationHistory(inv.Scope, nil)
			if readErr != nil {
				p.reportError("Locations: ", readErr)
			}
		}
		l.unavailable = true
		l.native, l.nonAgentPanes = nil, nil
		p.reportError("Locations: ", err)
	} else {
		records, saveErr := preloaded, preloadedErr
		if records == nil && saveErr == nil {
			records, saveErr = mux.RememberLocations(*inv)
		}
		if saveErr != nil {
			records = inv.Windows
			p.reportError("Location history: ", saveErr)
		}
		if old := l.selected; l.backend() == "tmux" && old.IsTarget() {
			if _, kept := records[old.Key()]; !kept {
				var moved []mux.Location
				for _, record := range inv.Windows {
					if record.Instance == old.Instance && record.WindowID == old.WindowID {
						moved = append(moved, record.Location)
					}
				}
				if len(moved) == 1 {
					l.selected = locationRow{Location: moved[0]}
				}
			}
		}
		l.records, l.live, l.unavailable = records, inv.Windows, false
		if !l.origin.IsTarget() {
			l.origin = inv.Origin // once known, keep the opening Target across refreshes
		}
		l.native = inv.LiveSessions
		if len(p.OMPViews) != 0 {
			l.native = maps.Clone(l.native)
			for id, observation := range p.OMPViews {
				pane := l.native[observation.NativeID]
				delete(l.native, observation.NativeID)
				pane.AgentStatus = observation.Activity()
				l.native[id] = pane
			}
		}
		_, l.nonAgentPanes = adopt.NonAgentPanes(inv, nil, p.Config.HarnessNames())
		p.Inventory = inv
	}
	l.rebuild()
}

func (p *picker) chooseLocation(r locationRow) {
	p.locations.selectRow(r)
	p.marks = map[string]bool{}
	p.clearVisual()
	p.recompute()
}

func (p *picker) toggleLocations() {
	l := &p.locations
	if !l.hasSidebar() {
		return
	}
	l.hidden = !l.hidden
	if l.hidden {
		l.clearSelection()
		l.focused, l.typing = false, false
		l.query = ""
		l.filterRows()
		p.chooseLocation(locationRow{})
	}
	p.saveCurrentPrefs()
}

func (p *picker) focusLocations() {
	l := &p.locations
	if !l.hasSidebar() {
		return
	}
	if l.hidden {
		p.toggleLocations()
	}
	l.focused = true
	p.previewFocused = false
}

func (p *picker) sidebarWidth() int {
	if !p.locations.hasSidebar() || p.locations.hidden || p.sc == nil {
		return 0
	}
	width := cmp.Or(p.locations.fitWidth, p.locations.width)
	if width <= 0 {
		return min(27, p.sc.cols/3)
	}
	return p.boundedSidebarWidth(width)
}

func (p *picker) boundedSidebarWidth(width int) int {
	maxWidth := max(p.sc.cols/3, p.sc.cols-40)
	return clamp(width, min(12, maxWidth), maxWidth)
}

func locationText(rows []locationRow, i, width int, qualified, showClosed bool) string {
	return locationTextFold(rows, i, width, 0, qualified, showClosed, nil, nil)
}

func locationTextFold(rows []locationRow, i, width, gutter int, qualified, showClosed bool, collapsed map[string]bool, childCounts map[string]int) string {
	r := rows[i]
	name := r.label()
	var prefix, style, suffix string
	switch {
	case r.SessionID == "":
		return view.Truncate(name, width, "…")
	case r.WindowID == "":
		style = "1;36"
		nChildren := childCounts[r.ParentKey()]
		if !qualified && nChildren > 0 {
			if collapsed[r.ParentKey()] {
				prefix = "▸ "
				suffix = fmt.Sprintf(" (%d)", nChildren)
			} else {
				prefix = "▾ "
			}
		} else {
			prefix = "▦ "
		}
	case qualified:
		prefix = "▫ "
	default:
		prefix = " └"
		if i+1 < len(rows) && rows[i+1].WindowID != "" && r.ParentKey() == rows[i+1].ParentKey() {
			prefix = " ├"
		}
		// Choose one branch width for the whole tree, not per-row activity.
		if width >= 11 { // four branch cells, two name cells and up to five status cells
			prefix += "─ "
		}
	}
	room := max(0, width-gutter-view.Width(prefix))
	if r.closed && showClosed {
		style, suffix = "2", " · closed"
		if room < view.Width(suffix)+4 {
			suffix = " ◌"
		}
	}
	if suffix != "" {
		if room < view.Width(suffix)+4 {
			suffix = ""
		} else {
			room = max(0, room-view.Width(suffix))
		}
	}
	if qualified && r.WindowID != "" && room >= 8 {
		parent := view.Truncate(r.parentLabel(), max(room/3, room-view.Width(name)-3), "…")
		prefix += parent + " / "
		room -= view.Width(parent) + 3
	}
	title := view.Truncate(name, max(0, room), "…")
	if r.WindowID == "" {
		return view.ANSI(style, prefix+title) + view.ANSI("2", suffix)
	}
	return view.ANSI("2", prefix) + view.ANSI(style, title) + view.ANSI("2", suffix)
}

func (p *picker) setSidebarWidth(width int) {
	p.locations.fitWidth = 0
	p.locations.width = p.boundedSidebarWidth(width)
}

func (l *locationSidebar) toolbarGroupLayout(contentW int) (filterPart, gChip string, start, end int) {
	if l.typing {
		return view.ANSI("36", " /") + l.query + view.ANSI("7", " "), "", -1, -1
	}
	if l.query != "" {
		filterPart = view.ANSI("36", " /") + l.query
	} else {
		filterPart = view.ANSI("2", " /Filter")
	}
	if len(l.groupDims()) <= 1 {
		return filterPart, "", -1, -1
	}
	gChip = view.ANSI("2", "Group: ") + view.ANSI("36", "↻ ") + locGroupLabel(l.activeGroupBy())
	cw := view.Width(gChip)
	if view.Width(filterPart)+1+cw > contentW && l.query == "" {
		filterPart = view.ANSI("2", " /")
	}
	if view.Width(filterPart)+1+cw > contentW {
		return filterPart, "", -1, -1
	}
	return filterPart, gChip, contentW - cw, contentW
}

// rowParts shares the tree depth and right gutter between drawing and auto-fit.
// Width excludes the cursor, mark and divider. Search hides the group headings.
func (l *locationSidebar) rowParts(i, width int, multiMux bool) (string, string) {
	row := l.visible[i]
	indent := ""
	if row.groupKey != "" && row.sectionHeader == "" && l.query == "" {
		indent = "  "
	}
	width -= len(indent)
	suffix := l.activityDot(row)
	var tag string
	switch {
	case row.sectionHeader != "":
		if n := l.groupCounts[row.groupKey]; n > 0 {
			tag = view.ANSI("2", fmt.Sprint(n))
		}
	case l.origin.WindowID != "" && !row.remote() && row.Key() == l.origin.Key():
		tag = view.ANSI("36", "←")
	case row.SessionID != "" && row.WindowID == "":
		var badge string
		if row.remote() && row.groupDim != "host" {
			badge = row.host
		} else if !row.remote() && multiMux && l.muxFilter == "" && row.groupDim != "mux" {
			badge = locationOwner(row.Location)
		}
		if badge != "" {
			withBadge := view.ANSI("2", " "+badge) + cmp.Or(suffix, " ")
			if width-view.Width(withBadge) >= 8 {
				suffix = withBadge
			}
		}
	}
	// A lone count, arrow or dot ends one cell before the divider. When
	// both are present, keep the dot in that same column even on folds.
	if tag != "" {
		if row.IsTarget() && suffix != "" && width < 9 {
			suffix = tag + strings.TrimPrefix(suffix, " ")
		} else {
			suffix = " " + tag + cmp.Or(suffix, " ")
		}
	}
	gutter := view.Width(suffix)
	if row.sectionHeader != "" {
		chev := "  "
		if l.groupCounts[row.groupKey] > 0 {
			chev = "▾ "
			if l.collapsed[row.groupKey] {
				chev = "▸ "
			}
		}
		title := view.Truncate(row.sectionHeader, width-gutter-view.Width(chev), "…")
		return view.ANSI("36", chev) + view.ANSI("1;36", title), suffix
	}
	return indent + locationTextFold(l.visible, i, width, gutter, l.query != "", !l.unavailable, l.collapsed, l.childCounts), suffix
}

func (p *picker) drawLocations(lines []string, w int) {
	l := &p.locations
	selected := l.index()
	marked := l.selection()
	first := l.firstRowY()
	height := max(len(lines)-first, 1)
	l.top = clamp(l.top, max(0, selected-height+1), selected)
	top := p.locationTop()
	color := "90"
	if p.gesture.target == "locations-divider" {
		color = "36"
	}
	multiMux := len(l.browsableMuxes()) > 1
	for y := 1; y < len(lines); y++ {
		label := ""
		i := top + y - first
		switch {
		case y == 1:
			filterPart, gChip, start, _ := l.toolbarGroupLayout(w - 2)
			if gChip != "" {
				gap := max(1, start-view.Width(filterPart))
				label = filterPart + strings.Repeat(" ", gap) + gChip
			} else {
				label = filterPart
			}
		case l.unavailable && l.hideClosed && y == 2:
			label = view.ANSI("2", " Locations unavailable")
		case len(l.visible) == 0 && l.query != "" && y == first:
			label = view.ANSI("2", " No matches")
		case i >= 0 && i < len(l.visible):
			row := l.visible[i]
			name, suffix := l.rowParts(i, w-3, multiMux)
			name = rowWithSuffix(name, suffix, w-3)
			mark := " "
			if marked[row.Key()] {
				mark = view.ANSI("1;35", "+")
			}
			label = " " + mark + name
			if p.gesture.target == "move" && y == p.gesture.y && p.gesture.drop == row && p.dropProblem(p.gesture.drop) == "" {
				label = view.HighlightRow(view.ANSI("1;32", "→")+" "+name, w-1, true)
			} else if i == selected {
				label = view.HighlightRow(view.ANSI("1;36", "›")+mark+name, w-1, l.focused)
			}
		}
		lines[y] = view.Pad(label, w-1) + view.ANSI(color, "│") + lines[y]
	}
}

func (p *picker) resumeLocations(picked []session.Session) (map[string]mux.Location, bool) {
	l := &p.locations
	if !mux.Controls(l.backend()).Restore {
		return nil, true
	}
	if l.unavailable {
		p.notice = "Cannot recover the location while the multiplexer inventory is unavailable"
		return nil, false
	}
	targets := map[string]mux.Location{}
	for _, s := range picked {
		key := session.Key(s)
		if s.LivePane != "" || p.OMPViews[key].NativeID != "" {
			continue
		}
		choices := l.distinctRecoveryWindows(l.rememberedWindows(key))
		if len(choices) == 1 {
			targets[key] = choices[0].Location
			continue
		}
		if locator := p.Meta[key].Locator; locator != "" && p.Inventory != nil {
			found := slices.IndexFunc(p.Inventory.Panes, func(pane mux.Pane) bool { return pane.Locator == locator })
			if found >= 0 && p.Inventory.Panes[found].Location.IsTarget() {
				targets[key] = p.Inventory.Panes[found].Location
				continue
			}
		}
		if len(choices) == 0 && s.Host == "" && mux.Controls(l.backend()).DirectoryRecovery {
			choices = l.distinctRecoveryWindows(p.directoryWindows(s.Dir))
		}
		if len(choices) == 0 {
			continue
		}
		slices.SortFunc(choices, func(a, b locationRow) int {
			return cmp.Or(strings.Compare(a.path(), b.path()), strings.Compare(a.Key(), b.Key()))
		})
		title := "Resume in"
		if len(picked) > 1 {
			title += " · " + view.Clip(cmp.Or(s.Name, s.Title, s.ID), 40)
		}
		chosen, ok := p.chooseLocationFrom(title, append(choices, locationRow{}), false)
		if !ok {
			return nil, false
		}
		if chosen.WindowID != "" {
			targets[key] = chosen.Location
		}
	}
	return targets, true
}

func (p *picker) directoryWindows(dir string) []locationRow {
	if dir == "" || p.Inventory == nil {
		return nil
	}
	dir = filepath.Clean(dir)
	physical, _ := filepath.EvalSymlinks(dir)
	var rows []locationRow
	for _, pane := range p.Inventory.Panes {
		if !pane.Shell() || pane.Cwd == "" || (pane.Cwd != dir && pane.Cwd != physical) {
			continue
		}
		row := locationRow{Location: pane.Location}
		if row.WindowID != "" && !slices.Contains(rows, row) {
			rows = append(rows, row)
		}
	}
	for k, record := range p.locations.records {
		if _, live := p.locations.live[k]; live {
			continue
		}
		if slices.Contains(record.Dirs, dir) || physical != "" && slices.Contains(record.Dirs, physical) {
			rows = append(rows, locationRow{Location: record.Location, closed: true})
		}
	}
	return rows
}

func (l *locationSidebar) distinctRecoveryWindows(rows []locationRow) []locationRow {
	if len(rows) < 2 {
		return rows
	}
	parents := map[string]string{}
	for _, current := range l.live {
		parents[current.ParentKey()] = current.Session
	}
	type path struct{ session, window string }
	seen := map[path]bool{}
	slices.SortFunc(rows, func(a, b locationRow) int {
		if a.closed != b.closed {
			if a.closed {
				return 1
			}
			return -1
		}
		return strings.Compare(a.Key(), b.Key())
	})
	distinct := rows[:0]
	for _, row := range rows {
		row.Session = cmp.Or(parents[row.ParentKey()], row.Session)
		target := path{row.Session, row.Window}
		if row.closed && seen[target] {
			continue
		}
		seen[target] = true
		distinct = append(distinct, row)
	}
	return distinct
}

// resurrectedLiveFor maps a closed Target record from a prior mux server
// Instance onto its matching live Target on the current server Instance (e.g.
// after a tmux failure + tmux-resurrect restored the same session/window under
// a new server PID/start_time). It only projects dim history for the `o`
// toggle and never treats stopped Sessions as live processes.
func (l *locationSidebar) resurrectedLiveFor(closed mux.LocationRecord) (mux.LocationRecord, bool) {
	if !closed.IsTarget() || closed.Instance == "" || len(l.live) == 0 {
		return mux.LocationRecord{}, false
	}
	if _, isLive := l.live[closed.Key()]; isLive {
		return mux.LocationRecord{}, false
	}
	closedOwner := locationOwner(closed.Location)

	// 1. Exact (owner, Session, Window) match on a different live Instance.
	var byName []mux.LocationRecord
	for _, liveRec := range l.live {
		if !liveRec.IsTarget() || liveRec.Instance == "" || liveRec.Instance == closed.Instance {
			continue
		}
		if locationOwner(liveRec.Location) != closedOwner {
			continue
		}
		if liveRec.Session != "" && liveRec.Session == closed.Session && liveRec.Window != "" && liveRec.Window == closed.Window {
			byName = append(byName, liveRec)
		}
	}
	if len(byName) == 1 {
		return byName[0], true
	}
	if len(byName) > 1 {
		for _, liveRec := range byName {
			if liveRec.WindowIndex == closed.WindowIndex {
				return liveRec, true
			}
		}
		return byName[0], true
	}

	// 2. Fallback: exact (owner, Session, WindowIndex) confirmed by overlapping
	// directories when automatic-rename replaced the window name with a shell.
	if closed.Session != "" && len(closed.Dirs) > 0 {
		var byIdx []mux.LocationRecord
		for _, liveRec := range l.live {
			if !liveRec.IsTarget() || liveRec.Instance == "" || liveRec.Instance == closed.Instance {
				continue
			}
			if locationOwner(liveRec.Location) != closedOwner {
				continue
			}
			if liveRec.Session == closed.Session && liveRec.WindowIndex == closed.WindowIndex &&
				(closed.WindowIndex > 0 || len(liveRec.Dirs) > 0) &&
				sharesLocationDir(closed.Dirs, liveRec.Dirs) {
				byIdx = append(byIdx, liveRec)
			}
		}
		if len(byIdx) == 1 {
			return byIdx[0], true
		}
	}
	return mux.LocationRecord{}, false
}

func sharesLocationDir(a, b []string) bool {
	for _, da := range a {
		ca := filepath.Clean(da)
		for _, db := range b {
			if ca == filepath.Clean(db) {
				return true
			}
		}
	}
	return false
}

func (l *locationSidebar) rememberedWindows(key string) []locationRow {
	var choices []locationRow
	best := -1
	for k, record := range l.records {
		if !record.IsTarget() || !slices.Contains(record.Agents, key) {
			continue
		}
		_, live := l.live[k]
		loc := record.Location
		closed := !live
		if !live {
			if resurrected, ok := l.resurrectedLiveFor(record); ok {
				loc = resurrected.Location
				closed = false
			}
		}
		priority := 0
		if l.selected.SessionID != "" && (l.selected.includes(record.Location) || l.selected.includes(loc)) {
			priority = 2
		}
		if slices.Contains(record.Latest, key) {
			priority++
		}
		if priority < best {
			continue
		}
		if priority > best {
			best, choices = priority, nil
		}
		choices = append(choices, locationRow{Location: loc, closed: closed})
	}
	return choices
}

func (p *picker) chooseLocationFrom(title string, rows []locationRow, allowNew bool) (locationRow, bool) {
	paths := map[string]int{}
	for _, r := range rows {
		if r.SessionID != "" {
			paths[r.path()]++
		}
	}
	label := func(r locationRow) string {
		if r.action != "" {
			return r.action
		}
		if r.SessionID == "" {
			if !allowNew {
				return "New target"
			}
			if r.Session != "" {
				return "New target in new " + mux.Controls(p.locations.backend()).ParentName + " “" + r.Session + "”"
			}
			return mux.Controls(p.locations.backend()).NewPathLabel()
		}
		if allowNew && !r.IsTarget() {
			return "Separate target in " + r.label()
		}
		s := r.path()
		if r.closed && !p.locations.unavailable {
			s += " · closed"
		}
		return s
	}
	item, _, ok := chooseItems(p.sc, func(q string) []locationRow {
		trimmed := strings.TrimSpace(q)
		matches := fuzzy.Rank(trimmed, rows, 0, func(i int) string {
			if allowNew && rows[i].SessionID != "" {
				return rows[i].path()
			}
			return label(rows[i])
		})
		if allowNew && trimmed == "" {
			return append([]locationRow{{}}, matches...)
		}
		if allowNew && !slices.ContainsFunc(rows, func(r locationRow) bool { return r.WindowID == "" && r.Session == trimmed }) {
			matches = append(matches, locationRow{Location: mux.Location{Session: trimmed}})
		}
		return matches
	}, func(q string, items []locationRow, m *menuState) []string {
		labels := make([]string, len(items))
		dots := make([]string, len(items))
		qualified := q != "" || !allowNew
		for i, r := range items {
			if r.action != "" {
				labels[i] = view.ANSI("36", r.action)
			} else if r.SessionID == "" || allowNew && !r.IsTarget() {
				labels[i] = view.ANSI("36", "+ ") + label(r)
				dots[i] = p.locations.activityDot(r)
			} else {
				id := ""
				if paths[r.path()] > 1 {
					id = " " + cmp.Or(r.WindowID, r.SessionID)
				}
				dots[i] = p.locations.activityDot(r)
				labels[i] = locationText(items, i, max(0, p.sc.cols-8-view.Width(id)-view.Width(dots[i])), qualified, !p.locations.unavailable) + view.ANSI("2", id)
			}
		}
		return p.overlay(chooseBox(p.sc, title, "", q, labels, dots, m))
	}, chooseOptions{vim: p.Config.PopupVimOn(), resetOnQuery: true})
	return item, ok
}

func (l *locationSidebar) selectedLive() bool {
	if l.unavailable || len(l.visible) == 0 || l.selected.SessionID == "" || l.selected.closed || l.selected.remote() {
		return false
	}
	if _, ok := l.live[l.selected.Key()]; ok {
		return true
	}
	// Some adapters enumerate only children; their parents are synthesized in rebuild.
	if !l.selected.IsTarget() {
		for _, child := range l.live {
			if child.ParentKey() == l.selected.ParentKey() {
				return true
			}
		}
	}
	return false
}

// Resolve placement before the host/harness dialogs. The source Target in
// the header is a breadcrumb, never a fallback launch address.
func (p *picker) newSessionDestination() (locationRow, bool) {
	l := &p.locations
	if l.unavailable {
		p.notice = "Cannot choose a Target while the mux inventory is unavailable"
		return locationRow{}, false
	}
	if l.focused && len(l.visible) == 0 {
		p.notice = "No matching Location"
		return locationRow{}, false
	}
	if l.selectedLive() && (l.selected.IsTarget() || l.focused) {
		return l.selected, true // a parent in Locations requests a new child
	}
	if l.scope == "" {
		// Remote rows can arrive before local inventory on initial load.
		if _, ok := p.mx.(mux.Inspector); ok && p.mx.Active() {
			p.notice = "Waiting for mux Targets"
			return locationRow{}, false
		}
		return locationRow{}, true // outside a mux: normal terminal handoff
	}
	if !l.focused {
		if s, ok := p.cur(); ok {
			if pane, ok := l.native[session.Key(s)]; ok && pane.Location.IsTarget() {
				if record, ok := l.live[pane.Location.Key()]; ok {
					return locationRow{Location: record.Location}, true
				}
			}
		}
	}
	if mux.Controls(l.backend()).ChildName == "" {
		p.notice = "This multiplexer does not support choosing a Target"
		return locationRow{}, false
	}
	var targets []locationRow
	for _, r := range l.rows {
		if r.IsTarget() && !r.closed && !r.remote() {
			targets = append(targets, r)
		}
	}
	return p.chooseLocationFrom("Create in which Target?", append(targets, locationRow{action: NewTargetLabel}), false)
}

func (l *locationSidebar) targetOwners() []mux.Location {
	var owners []mux.Location
	for _, r := range l.rows {
		if !r.closed && !r.remote() && r.SessionID != "" && !r.IsTarget() {
			owners = append(owners, r.Location)
		}
	}
	return owners
}

func (p *picker) liveWindowSelected() bool {
	return p.locations.selected.IsTarget() && p.locations.selectedLive()
}

const (
	enterSessions = "sessions"
	enterNew      = "new session"
	enterFocus    = "focus target"
)

func (p *picker) locationEnterAction() string {
	if p.loading || !p.liveWindowSelected() {
		return enterSessions
	}
	// Search and state filters can hide Sessions that still belong here.
	for _, s := range p.Sessions {
		if s.NonAgent {
			continue // A shell or non-agent process is not a Session.
		}
		key := session.Key(s)
		if p.includeLocationRow(key, p.Meta[key]) {
			return enterSessions
		}
	}
	if p.Inventory != nil {
		found := false
		for _, pane := range p.Inventory.Panes {
			if !p.locations.selected.includes(pane.Location) {
				continue
			}
			if pane.Dead || pane.Agent != "" || pane.SessionID != "" {
				return enterNew
			}
			found = true
		}
		if found {
			return enterFocus
		}
	}
	return enterNew
}

func (p *picker) revealLocationSessions() {
	// Enter on a peer filter changes focus, not the Host, State or query.
	l := &p.locations
	if l.peerOnly() && l.selected.SessionID == "" {
		return
	}
	var members []int
	hasActive, hasArchived := false, false
	for i, s := range p.Sessions {
		key := session.Key(s)
		m := p.Meta[key]
		if !p.includeLocationRow(key, m) {
			continue
		}
		members = append(members, i)
		if s.Archived {
			hasArchived = true
		} else {
			hasActive = true
		}
		if !p.inScope(s, m) {
			p.scope = scopeAll
		}
		if p.hostFilter != "" && p.hostFilter != view.HostLabel(s.Host) {
			p.hostFilter = ""
			if p.locations.hostFilter != "" {
				p.locations.hostFilter = ""
				p.locations.rebuild()
			}
		}
		if p.groupFilter != "" && p.groupFilter != s.Group {
			p.groupFilter = ""
		}
	}
	if hasArchived && !hasActive && p.archive != retention.ArchivedOnly && p.archive != retention.All {
		p.scope, p.archive = scopeAll, retention.ArchivedOnly
	} else if hasArchived && hasActive && p.archive != retention.All {
		p.archive = retention.All
	} else if hasActive && !hasArchived && p.archive == retention.ArchivedOnly {
		p.archive = retention.ActiveOnly
	}
	if len(members) == p.summary.Sessions {
		return
	}
	if len(p.filterSessions(members)) < len(members) {
		p.enter(mNormal)
		return
	}
	p.recompute()
}

func (p *picker) focusTarget() bool {
	dst := p.locations.selected.Location
	// A Target might now host a Session, or a window might have moved. Don't
	// reinterpret the key as a launch or follow a replacement sidebar row.
	if !p.refreshLocations() {
		if !p.locations.unavailable {
			p.notice = "Cannot verify the Target"
		}
		return false
	}
	if p.locations.selected.Key() != dst.Key() || p.locationEnterAction() != enterFocus {
		p.notice = "Target changed; select a live non-Session Target to focus"
		return false
	}
	if _, err := mux.FocusLocation(p.mx, p.Inventory, dst); err != nil {
		p.reportError("Focus target: ", err)
		return false
	}
	return true // native focus succeeded; close AX without opening a Session
}

func (p *picker) handleLocationKey(e ev) bool {
	p.notice, p.flashText = "", ""
	l := &p.locations
	key := evToKey(e)
	if e.t == evEnter {
		l.typing = false
		if p.loading || len(l.visible) == 0 {
			return false
		}
		if l.selected.sectionHeader != "" && l.groupCounts[l.selected.groupKey] > 0 {
			p.toggleLocationFold()
			return false
		}
		switch p.locationEnterAction() {
		case enterFocus:
			return p.focusTarget()
		case enterNew:
			return p.dispatch(keys.New)
		}
		l.focused = false
		p.revealLocationSessions()
		if group, ok := p.rowHeader(p.cursor); ok && len(group.members) > 0 {
			// Enter again should open a Session, not toggle a group header.
			delete(p.collapsed, group.key)
			p.recomputeKeeping(rowRef{sessionKey: session.Key(p.Sessions[group.members[0]])})
		}
		return false
	}
	if l.typing {
		switch e.t {
		case evRune:
			l.query += string(e.r)
		case evBack:
			l.query = dropLastRune(l.query)
		case evCtrl:
			if e.r == 'h' {
				l.query = dropLastRune(l.query)
			} else if e.r == 'u' {
				l.query = ""
			} else {
				return false
			}
		case evEsc:
			l.query = ""
			l.typing = false
		case evRight:
			l.typing = false
			if len(l.visible) > 0 {
				l.focused = false
			}
			return false
		case evCtrlC:
			return true
		case evUp, evDown:
			d := 1
			if e.t == evUp {
				d = -1
			}
			p.moveLocation(l.index() + d)
			return false
		default:
			return false
		}
		l.filterRows()
		p.marks = map[string]bool{}
		p.clearVisual()
		p.recompute()
		return false
	}
	action := p.keyAction(key)
	switch action {
	case keys.Down, keys.Up:
		p.stepLocation(action)
		return false
	case keys.Restore:
		p.openRestoreModal()
		return false
	case keys.ColNarrow, keys.ColWiden:
		step := colWidthStep
		if action == keys.ColNarrow {
			step = -step
		}
		p.setSidebarWidth(p.sidebarWidth() + step)
		p.saveCurrentPrefs()
		return false
	case keys.ColExpand:
		p.toggleLocationsFit()
		return false
	case keys.Locations:
		p.toggleLocations()
		return false
	case keys.FocusLocations:
		return false
	case keys.Yank:
		p.yankLocation()
		return false
	case keys.New, keys.NewArgs, keys.Layout, keys.Columns, keys.JumpOrigin, keys.YankOrigin:
		return p.dispatch(action)
	case keys.Visual:
		l.toggleVisual()
		return false
	case keys.Mark:
		p.toggleLocationMark()
		return false
	case keys.Filter, keys.Search:
		l.clearSelection()
		l.typing = true
		l.filterRows()
		p.recompute()
		return false
	case keys.Scope, keys.Archive:
		// Preserve existing "t" = create an empty Location in Locations focus.
		if key != "t" {
			p.chooseState()
			return false
		}
	case keys.GroupBy:
		p.chooseLocationGroup()
		return false
	case keys.ToggleClosed:
		p.toggleClosed()
		return false
	case keys.TogglePanes:
		p.toggleNonAgentPanes()
		return false
	case keys.MuxFilter:
		p.chooseMux()
		return false
	case keys.Machines:
		p.chooseHost()
		return false
	case keys.Fold:
		p.toggleLocationFold()
		return false
	case keys.CollapseAll:
		p.setLocationsCollapsedAll(true)
		return false
	case keys.ExpandAll:
		p.setLocationsCollapsedAll(false)
		return false
	case keys.HalfDown:
		p.moveLocation(l.index() + max(1, p.listHeight()/2))
		return false
	case keys.HalfUp:
		p.moveLocation(l.index() - max(1, p.listHeight()/2))
		return false
	case keys.FocusSessions:
		if l.selected.sectionHeader != "" && l.groupCounts[l.selected.groupKey] > 0 && l.collapsed[l.selected.groupKey] {
			p.toggleLocationFold()
			return false
		}
		if l.selected.SessionID != "" && l.selected.WindowID == "" && l.collapsed[l.selected.ParentKey()] {
			p.toggleLocationFold()
			return false
		}
		l.focused = false
		return false
	case keys.Help:
		p.showHelp()
		return false
	case keys.Quit:
		return true
	case keys.ResetView:
		p.resetView()
		return false
	}
	if l.peerOnly() && (key == "t" || key == "x") {
		p.flash("Peer host Locations are read-only")
		return false
	}
	switch key {
	case "ctrl-c":
		return true
	case "esc":
		if l.hasSelection() {
			l.clearSelection()
		} else if l.query != "" {
			l.query = ""
			l.filterRows()
			p.recompute()
		} else {
			l.focused = false
		}
	case "left", "h":
		if l.selected.sectionHeader != "" {
			if !l.collapsed[l.selected.groupKey] {
				p.toggleLocationFold()
			}
		} else if l.selected.SessionID != "" {
			if l.selected.WindowID == "" && !l.collapsed[l.selected.ParentKey()] && l.childCounts[l.selected.ParentKey()] > 0 {
				p.toggleLocationFold()
			} else if l.selected.WindowID != "" {
				parent := l.selected
				parent.WindowID, parent.Window = "", ""
				p.chooseLocation(parent)
			} else if l.selected.groupKey != "" {
				for _, r := range l.visible {
					if r.sectionHeader != "" && r.groupKey == l.selected.groupKey {
						p.chooseLocation(r)
						break
					}
				}
			}
		}
	case "right", "l":
		if l.selected.sectionHeader != "" && l.groupCounts[l.selected.groupKey] > 0 && l.collapsed[l.selected.groupKey] {
			p.toggleLocationFold()
		} else if l.selected.SessionID != "" && l.selected.WindowID == "" && l.collapsed[l.selected.ParentKey()] {
			p.toggleLocationFold()
		} else {
			l.focused = false
		}
	case "up":
		p.stepLocation(keys.Up)
	case "down":
		p.stepLocation(keys.Down)
	case "g":
		if l.query != "" {
			l.clearSelection()
			l.query = ""
			l.filterRows()
		}
		p.moveLocation(0)
	case "G":
		p.moveLocation(len(l.visible) - 1)
	case "s":
		l.desc = !l.desc
		l.rebuild()
		p.saveCurrentPrefs()
	case "t":
		p.createLocation()
	case "x":
		if l.hasSelection() || l.canForgetUnused() {
			p.forgetLocations()
		} else {
			p.editLocation("x")
		}
	case "R", "M", "S":
		p.editLocation(key)
	}
	return false
}

func (p *picker) toggleLocationsFit() {
	l := &p.locations
	if l.fitWidth != 0 {
		l.fitWidth = 0
		return
	}
	width := view.Width(l.query) + 4
	multiMux := len(l.browsableMuxes()) > 1
	for i := range l.visible {
		name, suffix := l.rowParts(i, math.MaxInt, multiMux)
		width = max(width, view.Width(name)+view.Width(suffix)+3)
	}
	l.fitWidth = p.boundedSidebarWidth(width)
}

func (p *picker) chooseLocationGroup() {
	dims := p.locations.groupDims()
	if len(dims) <= 1 {
		return
	}
	labels := make([]string, len(dims))
	for i, dim := range dims {
		labels[i] = locGroupLabel(dim)
	}
	if p.cycleView("Group Locations", labels, locGroupLabel(p.locations.activeGroupBy()), p.cycleMenu(keys.GroupBy), func(p *picker, i int) {
		p.locations.groupBy = dims[i]
		p.locations.rebuild()
	}) {
		p.saveCurrentPrefs()
	}
}

func (p *picker) stepLocation(action keys.Action) {
	delta := 1
	if action == keys.Up {
		delta = -1
	}
	p.moveLocation(p.locations.index() + delta)
}

func (p *picker) moveLocation(i int) {
	l := &p.locations
	if len(l.visible) == 0 {
		return
	}
	target := clamp(i, 0, len(l.visible)-1)
	p.chooseLocation(l.visible[target])
}

func (p *picker) toggleLocationFold() {
	l := &p.locations
	if l.selected.sectionHeader != "" {
		gk := l.selected.groupKey
		if l.groupCounts[gk] == 0 {
			return
		}
		if l.collapsed == nil {
			l.collapsed = map[string]bool{}
		}
		if l.collapsed[gk] {
			delete(l.collapsed, gk)
		} else {
			l.collapsed[gk] = true
		}
		l.filterRows()
		p.saveCurrentPrefs()
		p.recompute()
		return
	}
	if l.selected.SessionID == "" {
		return
	}
	pk := l.selected.ParentKey()
	if l.childCounts[pk] == 0 {
		return
	}
	if l.collapsed == nil {
		l.collapsed = map[string]bool{}
	}
	if l.collapsed[pk] {
		delete(l.collapsed, pk)
	} else {
		l.collapsed[pk] = true
	}
	l.filterRows()
	p.saveCurrentPrefs()
	p.recompute()
}

func (p *picker) setLocationsCollapsedAll(collapse bool) {
	l := &p.locations
	if l.collapsed == nil {
		l.collapsed = map[string]bool{}
	}
	clear(l.collapsed)
	if collapse {
		for gk := range l.groupCounts {
			l.collapsed[gk] = true
		}
		for pk, n := range l.childCounts {
			if n > 0 {
				l.collapsed[pk] = true
			}
		}
	}
	l.filterRows()
	p.saveCurrentPrefs()
	p.recompute()
}

func (l *locationSidebar) hasFoldableParents() bool {
	if len(l.groupCounts) > 0 {
		return true
	}
	for _, n := range l.childCounts {
		if n > 0 {
			return true
		}
	}
	return false
}

func (l *locationSidebar) foldHint() string {
	r := l.selected
	if l.query != "" {
		return ""
	}
	if r.sectionHeader != "" {
		if l.groupCounts[r.groupKey] == 0 {
			return ""
		}
		if l.collapsed[r.groupKey] {
			return "expand"
		}
		return "collapse"
	}
	if r.SessionID == "" {
		return ""
	}
	pk := r.ParentKey()
	if l.childCounts[pk] == 0 {
		return ""
	}
	if r.WindowID == "" && l.collapsed[pk] {
		return "expand"
	}
	return "collapse"
}

func (l *locationSidebar) closedHint() string {
	if l.hideClosed {
		return "show closed"
	}
	return "hide closed"
}

func (p *picker) toggleClosed() {
	l := &p.locations
	if l.scope == "" {
		return
	}
	prev := l.selected
	l.clearSelection()
	l.hideClosed = !l.hideClosed
	l.rebuild()
	if l.selected != prev || len(l.visible) == 0 {
		clear(p.marks)
		p.clearVisual()
	} else {
		// Don't operate on now-hidden history rows, or discard live marks.
		for key := range p.marks {
			if !p.includeLocationRow(key, p.Meta[key]) {
				delete(p.marks, key)
			}
		}
	}
	p.recompute()
	p.saveCurrentPrefs()
}

func (p *picker) chooseMux() {
	l := &p.locations
	muxes := l.browsableMuxes()
	if len(muxes) < 2 {
		if l.muxFilter != "" {
			l.muxFilter = ""
			l.rebuild()
			p.recompute()
		}
		if len(muxes) == 1 {
			p.flash("Only one multiplexer active (" + muxes[0] + ")")
		} else {
			p.flash("No multiple multiplexers active")
		}
		return
	}
	values := make([]string, 0, len(muxes)+1)
	labels := make([]string, 0, len(muxes)+1)
	values = append(values, "")
	labels = append(labels, "All")
	for _, m := range muxes {
		values = append(values, m)
		labels = append(labels, m)
	}
	current := cmp.Or(l.muxFilter, "All")
	if p.cycleView("Mux", labels, current, p.cycleMenu(keys.MuxFilter), func(p *picker, i int) {
		p.locations.clearSelection()
		p.locations.muxFilter = values[i]
		if p.locations.muxFilter != "" && p.locations.selected.SessionID != "" && (p.locations.selected.remote() || locationOwner(p.locations.selected.Location) != p.locations.muxFilter) {
			p.locations.selected = locationRow{liveOnly: true}
		}
		p.locations.rebuild()
		p.marks = map[string]bool{}
		p.clearVisual()
	}) {
		if p.locations.muxFilter == "" {
			p.flash("Mux: all (" + strings.Join(muxes, " + ") + ")")
		} else {
			p.flash("Mux: " + p.locations.muxFilter)
		}
	}
}

func (p *picker) refreshLocations() bool {
	l := &p.locations
	l.revision++
	previous := l.native
	update := HostUpdate{Sessions: p.Sessions, Config: p.Config, RemoteState: p.RemoteState}
	update.DiscoverLocal(p.mx, nil, nil, true)
	inv, err := update.Inventory, update.InventoryErr
	if inv != nil && err == nil {
		p.OMPViews = update.OMPViews
		p.RestorePlan = update.WithRestorePlan(p.RestorePlan).RestorePlan
		p.Sessions, p.Meta = update.Sessions, update.Meta
	}
	p.applyLocations(inv, err)
	if inv != nil && err == nil {
		if p.updateUnread(false, previous) {
			p.saveCurrentPrefs()
		}
		p.rowText = nil
		p.applySort()
	}
	p.recompute()
	return inv != nil && err == nil && !l.unavailable
}

// creation resolves both the displayed hint and the native operation. An empty
// kind means there is no destination; never fall back to some other parent.
func (l *locationSidebar) creation() (parent mux.Location, kind string) {
	if l.unavailable || len(l.visible) == 0 || l.remoteHost() || l.selected.unlocated || l.selected.remote() || l.selected.sectionHeader != "" {
		return
	}
	controls := l.selectedControls()
	if l.selected.SessionID == "" {
		if l.muxFilter != "" {
			parent.Instance = l.muxFilter + "::"
		}
		return parent, controls.ParentName
	}
	parentKey := l.selected.ParentKey()
	for _, r := range l.rows {
		if r.WindowID == "" && r.ParentKey() == parentKey && !r.closed {
			return r.Location, controls.ChildName
		}
	}
	return
}

func (p *picker) createLocation() {
	parent, kind := p.locations.creation()
	if kind == "" {
		p.notice = "Cannot create here; select All Locations, Live Locations, or a live " + p.locations.selectedControls().ParentName
		return
	}
	header := ""
	if parent.SessionID != "" {
		header = locationRow{Location: parent}.label()
	}
	name := strings.TrimSpace(p.promptText("New "+kind+" ", header, ""))
	if name == "" {
		return
	}
	loc, err := mux.CreateLocation(p.mx, parent, name)
	if err != nil {
		p.reportError("Create: ", err)
		return
	}
	p.selectCreatedLocation(loc)
}

func (p *picker) selectCreatedLocation(loc mux.Location) {
	l := &p.locations
	l.clearSelection()
	l.query, l.typing = "", false
	l.selected = locationRow{Location: loc}
	if p.refreshLocations() && l.selected.Key() != loc.Key() {
		p.notice = "Created location is no longer present"
	}
}

func (p *picker) editLocation(key string) {
	l := &p.locations
	r := l.selected
	if r.SessionID == "" || len(l.visible) == 0 {
		return
	}
	if r.remote() {
		p.flash("Peer host Locations are read-only")
		return
	}
	controls := l.selectedControls()
	verb, value := "", ""
	var dest locationRow
	switch key {
	case "R":
		value = strings.TrimSpace(p.promptText("Name ", r.path(), r.label()))
		if value == "" || value == r.label() {
			return
		}
		verb = "rename"
	case "x":
		verb = "close"
		msg := "Close " + r.path() + " and its terminals?"
		if r.closed {
			verb = "forget"
			msg = "Forget " + r.path() + " from location history?"
		}
		if !p.askConfirm(msg) {
			return
		}
	case "M", "S":
		if r.closed || r.WindowID == "" {
			return
		}
		if key == "S" && !controls.Swap {
			p.flash("This multiplexer does not support swapping Targets")
			return
		}
		if key == "M" && controls.Reorder {
			choice := p.chooseView("Reorder "+controls.ChildName, []string{"Left", "Right"})
			if choice < 0 {
				return
			}
			verb = []string{"left", "right"}[choice]
		} else {
			verb = "move"
			if key == "S" {
				verb = "swap"
			}
			owner := locationOwner(r.Location)
			var choices []locationRow
			for _, d := range l.rows {
				if d.closed || d.remote() || d.SessionID == "" || locationOwner(d.Location) != owner {
					continue
				}
				if verb == "move" && d.WindowID == "" && d.ParentKey() != r.ParentKey() || verb == "swap" && d.WindowID != "" && d.Key() != r.Key() {
					choices = append(choices, d)
				}
			}
			if len(choices) == 0 {
				p.flash("No destination available")
				return
			}
			var ok bool
			dest, ok = p.chooseLocationFrom("Choose destination", choices, false)
			if !ok {
				return
			}
		}
	}
	if !p.refreshLocations() {
		if !(r.closed && verb == "forget") {
			return
		}
	}
	if (!r.closed || verb != "forget") && (l.selected != r || dest.SessionID != "" && !slices.Contains(l.rows, dest)) {
		p.flash("Location changed")
		return
	}
	if !r.closed {
		if err := mux.ChangeLocation(p.mx, r.Location, verb, value, dest.Location); err != nil {
			p.reportError("Location: ", err)
			return
		}
	}
	if r.closed || verb == "rename" && r.WindowID == "" {
		_, err := mux.EditLocationHistory(l.scope, func(records map[string]mux.LocationRecord) bool {
			snapshot := slices.Collect(maps.Keys(records))
			for _, k := range snapshot {
				record, exists := records[k]
				if !exists || !r.includes(record.Location) {
					continue
				}
				switch verb {
				case "forget":
					delete(records, k)
				case "rename":
					if r.WindowID != "" {
						record.Window = value
					} else {
						record.Session = value
						if controls.NamedParentID && !r.closed {
							delete(records, k)
							record.SessionID = value
						}
					}
					records[record.Key()] = record
				}
			}
			return true
		})
		if err != nil {
			p.reportError("Location history: ", err)
			return
		}
	}
	if !r.closed && controls.NamedParentID && verb == "rename" && r.WindowID == "" {
		l.selected.SessionID = value
	}
	p.refreshLocations()
}
