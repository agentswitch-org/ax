package finder

import (
	"cmp"
	"fmt"
	"iter"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/fuzzy"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/pickerview"
	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/agentswitch-org/ax/internal/service"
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
	filterKey, filterLabel      string
}

func locGroupKey(dim, name string) string {
	return "group:" + dim + ":" + name
}

// canonicalParentKey returns the canonical parent Location key (with trailing
// NUL matching mux.Location{Instance, SessionID}.Key()) used across pickerview
// and sidebar preset filtering/grouping.
func canonicalParentKey(loc mux.Location) string {
	loc.WindowID, loc.Window = "", ""
	return loc.Key()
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
	if r.filterKey != "" {
		return r.filterLabel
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
	if r.filterLabel != "" {
		return r.groupDim + " / " + r.filterLabel
	}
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
	restoredFilter                                 bool
	visualKey                                      string
	marks                                          map[string]bool
	collapsed                                      map[string]bool
	childCounts                                    map[string]int
	groupCounts                                    map[string]int
	agents                                         map[string]bool
	logical                                        map[logicalSession]logicalInfo
	members                                        map[string]map[logicalSession]bool
	activity                                       map[string]locationActivity
	records, live                                  map[string]mux.LocationRecord
	dismissed                                      map[dismissedLocation]bool
	native                                         map[string]mux.Pane
	nonAgentPanes                                  map[string]mux.Pane
	rexBadges                                      map[string]string
	remoteRecords                                  map[string]RemoteLocation
	remoteLive                                     map[string]mux.Location
	otherLocal, otherRemote                        map[string][]mux.Location
	syncPresets                                    func()
	presetGroupDimsFn                              func() []string
	presetGroupLabelFn                             func(string) string
	presetFilterActive                             bool
	queryLocations, queryHosts                     map[string]bool
	presetMatched                                  map[string]bool
	presetAncestors                                map[string]bool
	presetGroupActive                              bool
	presetGroup                                    map[string]pickerview.GroupTuple
	presetRowGroupKey                              map[string]string
	presetSplitParents                             map[string]bool
}

func (l *locationSidebar) hasSidebar() bool {
	return l.scope != "" || len(l.remoteRecords) > 0 || len(l.sessionHosts) > 0 || len(l.members) > 0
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

// Remote Client groups use the literal host name. An empty local owner is
// a separate group, not a host named "mux".
func (l *locationSidebar) clientGroup(loc mux.Location, host string) string {
	if host != "" {
		return host
	}
	return cmp.Or(locationOwner(loc), l.backend())
}

func (l *locationSidebar) selectedControls() mux.LocationControls {
	owner := locationOwner(l.selected.Location)
	if l.selected.SessionID == "" {
		owner = l.muxFilter
	}
	return mux.Controls(cmp.Or(owner, l.backend()))
}

func (l *locationSidebar) draftInstance() string {
	if l.selectedLive() && strings.HasPrefix(l.selected.Instance, "rex:") {
		return l.selected.Instance
	}
	if l.backend() == "composite" && l.muxFilter != "" {
		return l.muxFilter + "::"
	}
	return ""
}

func (l *locationSidebar) activeMuxes() []string {
	return l.muxes(false)
}

func (l *locationSidebar) browsableMuxes() []string {
	return l.muxes(!l.hideClosed || l.unavailable)
}

func appendUniqueStr(dst *[]string, seen map[string]bool, value string) {
	if value != "" && !seen[value] {
		seen[value] = true
		*dst = append(*dst, value)
	}
}

func (l *locationSidebar) muxes(includeHistory bool) []string {
	seen := map[string]bool{}
	var out []string
	for _, name := range l.muxNames {
		appendUniqueStr(&out, seen, name)
	}
	if !l.unavailable {
		for _, rec := range l.live {
			appendUniqueStr(&out, seen, locationOwner(rec.Location))
		}
	}
	if includeHistory {
		for _, rec := range l.records {
			appendUniqueStr(&out, seen, locationOwner(rec.Location))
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

func (l *locationSidebar) targets(key string, remote bool) iter.Seq[mux.Location] {
	return func(yield func(mux.Location) bool) {
		var first mux.Location
		var others []mux.Location
		if remote {
			first, others = l.remoteLive[key], l.otherRemote[key]
		} else if p, ok := l.native[key]; ok && !p.Dead && !l.unavailable {
			first, others = p.Location, l.otherLocal[key]
		}
		if first.SessionID == "" || !yield(first) {
			return
		}
		for _, loc := range others {
			if !yield(loc) {
				return
			}
		}
	}
}

func (l *locationSidebar) markActivity(key string, activity locationActivity) {
	for loc := range l.targets(key, false) {
		l.markLocation(loc, activity)
	}
	for loc := range l.targets(key, true) {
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
	if r.filterKey != "" || r.remoteHostGroup() || (r == (locationRow{}) && l.muxFilter == "") {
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
		if r.groupDim == "mux" {
			return locGroupKey("mux", l.clientGroup(loc, host)) == r.groupKey
		}
		if l.presetRowGroupKey != nil {
			if gk, ok := l.presetRowGroupKey[host+"\x00"+loc.Key()]; ok {
				return gk == r.groupKey
			}
			if !l.presetFilterActive {
				if gk, ok := l.presetRowGroupKey[host+"\x00"+canonicalParentKey(loc)]; ok {
					return gk == r.groupKey
				}
			}
		}
		return false
	}
	matchesRow := func(loc mux.Location, host string) bool {
		if r.sectionHeader != "" || !r.includes(loc) {
			return false
		}
		if r.WindowID == "" && r.groupKey != "" && l.presetSplitParents[host+"\x00"+r.ParentKey()] {
			if l.presetRowGroupKey != nil {
				return l.presetRowGroupKey[host+"\x00"+loc.Key()] == r.groupKey
			}
		}
		return true
	}
	for key := range l.native {
		for loc := range l.targets(key, false) {
			if r.unlocated || (allInMux || r.liveOnly || inSection(loc, "") || matchesRow(loc, "")) && l.recordMatchesMux(loc) {
				l.agents[key] = true
				break
			}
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
			matchesRow(record.Location, "") ||
			(r.liveOnly && (live || hasResurrected) && record.IsTarget()) ||
			(hasResurrected && matchesRow(resurrected.Location, ""))
		if matches {
			for _, id := range record.Agents {
				if _, running := l.native[id]; !running && (!latest[id] || slices.Contains(record.Latest, id)) {
					l.agents[id] = true
				}
			}
		}
	}
	for key := range l.remoteLive {
		host, _, _ := strings.Cut(key, "/")
		for loc := range l.targets(key, true) {
			if r.unlocated || l.muxFilter == "" && (r.liveOnly || inSection(loc, host) || matchesRow(loc, host)) {
				l.agents[key] = true
				break
			}
		}
	}
}

func (l *locationSidebar) historyRow(key string) bool {
	if !l.selected.liveOnly && l.selected.sectionHeader == "" && l.selected.SessionID == "" || !l.agents[key] {
		return false
	}
	_, liveLocal := l.native[key]
	_, liveRemote := l.remoteLive[key]
	return !liveLocal && !liveRemote
}

func (p *picker) includeNonAgentLocationRow(s *session.Session, key string, m *view.RowMeta) bool {
	l := &p.locations
	if l.query != "" && len(l.visible) == 0 {
		return false
	}
	if l.selected.filterKey != "" || l.selected.unlocated || l.unavailable {
		return false
	}
	pane, ok := l.nonAgentPanes[key]
	if !ok {
		if l.muxFilter != "" {
			return cmp.Or(m.Mux, s.Mux) == l.muxFilter && (l.selected == (locationRow{}) || l.selected.liveOnly)
		}
		if l.selected == (locationRow{}) || l.selected.liveOnly {
			return true
		}
		if l.selected.sectionHeader != "" {
			if l.selected.groupDim == "host" {
				return l.selected.sectionHeader == cmp.Or(s.Host, "local")
			}
			if l.selected.groupDim != "mux" && l.presetRowGroupKey != nil && m.LocationKey != "" {
				return l.presetRowGroupKey[s.Host+"\x00"+m.LocationKey] == l.selected.groupKey
			}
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
		if l.selected.groupDim == "mux" {
			return locGroupKey("mux", l.clientGroup(pane.Location, "")) == l.selected.groupKey
		}
		if l.presetRowGroupKey != nil {
			if gk, ok := l.presetRowGroupKey["\x00"+pane.Location.Key()]; ok {
				return gk == l.selected.groupKey
			}
			if !l.presetFilterActive {
				if gk, ok := l.presetRowGroupKey["\x00"+canonicalParentKey(pane.Location)]; ok {
					return gk == l.selected.groupKey
				}
			}
		}
		return false
	}
	if l.selected.SessionID == "" {
		return true
	}
	if !l.selected.includes(pane.Location) {
		return false
	}
	if l.selected.WindowID == "" && l.selected.groupKey != "" && l.presetSplitParents["\x00"+l.selected.ParentKey()] {
		if l.presetRowGroupKey != nil {
			return l.presetRowGroupKey["\x00"+pane.Location.Key()] == l.selected.groupKey
		}
	}
	return true
}

func (p *picker) includeLocationRow(s *session.Session, key string, m *view.RowMeta) bool {
	l := &p.locations
	if l.query != "" && len(l.visible) == 0 {
		return false
	}
	if filter := l.selected.filterKey; filter != "" {
		return len(l.visible) > 0 && l.members[filter][logicalSession{key, s.Harness}]
	}
	if (!l.unavailable || m.ManagedRunID != "" || s.Host != "") && l.muxFilter == "" && m.State == state.Live {
		if l.selected.unlocated && m.ManagedRunID != "" && !l.unavailable && m.Locator == "" && !l.remoteLive[key].IsTarget() {
			return true
		}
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
		if pane, running := l.native[key]; running && (l.paneMatchesMux(pane) || l.agents[key]) {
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
	for _, name := range l.hosts {
		appendUniqueStr(&out, seen, name)
	}
	if len(l.records) > 0 || len(l.live) > 0 || l.scope != "" {
		appendUniqueStr(&out, seen, "local")
	}
	for _, rec := range l.remoteRecords {
		appendUniqueStr(&out, seen, rec.Host)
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

func (l *locationSidebar) effectiveGroupDims() []string {
	if l.presetGroupDimsFn != nil {
		return l.presetGroupDimsFn()
	}
	return l.groupDims()
}

func (l *locationSidebar) effectiveGroupBy() string {
	if l.groupBy != "" && slices.Contains(l.effectiveGroupDims(), l.groupBy) {
		return l.groupBy
	}
	return ""
}

func (l *locationSidebar) effectiveGroupLabel(dim string) string {
	if l.presetGroupLabelFn != nil {
		return l.presetGroupLabelFn(dim)
	}
	return locGroupLabel(dim)
}

func compareBoolAsc(a, b bool) int {
	if a == b {
		return 0
	}
	if a {
		return 1
	}
	return -1
}

func (l *locationSidebar) rebuild() {
	if l.muxFilter != "" && !slices.Contains(l.browsableMuxes(), l.muxFilter) {
		l.muxFilter = ""
	}
	if l.syncPresets != nil {
		l.syncPresets()
	}
	activeGroup := l.effectiveGroupBy()
	l.presetRowGroupKey = nil
	l.presetSplitParents = nil
	if l.muxFilter != "" && l.selected.SessionID != "" && (l.selected.remote() || locationOwner(l.selected.Location) != l.muxFilter) {
		l.selected = locationRow{liveOnly: true}
	}
	if l.hostFilter != "" && l.selected.SessionID != "" && l.selected.hostName() != l.hostFilter {
		l.selected = locationRow{liveOnly: true}
	}
	parents := map[string]locationRow{}
	children := map[string][]locationRow{}
	addEntry := func(loc mux.Location, host string, closed bool) {
		child := locationRow{Location: loc, host: host, closed: closed}
		pk := host + "\x00" + child.ParentKey()
		if child.WindowID != "" {
			children[pk] = append(children[pk], child)
		}
		if prev, ok := parents[pk]; !ok || (host == "" && prev.closed && !closed) {
			parent := child
			parent.WindowID, parent.Window = "", ""
			parents[pk] = parent
		}
	}
	addFilteredEntry := func(loc mux.Location, host string, closed bool) {
		if !l.queryAllowsHost(host) {
			return
		}
		matched, ancestors := l.presetMatched, l.presetAncestors
		if l.queryLocations != nil {
			matched, ancestors = l.queryLocations, nil
		} else if !l.presetFilterActive {
			addEntry(loc, host, closed)
			return
		}
		mk := host + "\x00" + loc.Key()
		if loc.WindowID == "" {
			if matched[mk] || ancestors[mk] {
				addEntry(loc, host, closed)
			}
			return
		}
		if matched[mk] {
			addEntry(loc, host, closed)
			return
		}
		pk := host + "\x00" + canonicalParentKey(loc)
		if matched[pk] {
			parentOnly := loc
			parentOnly.WindowID, parentOnly.Window = "", ""
			addEntry(parentOnly, host, closed)
		}
	}
	if !l.remoteHost() {
		for k, record := range l.records {
			if l.dismissed[dismissedLocation{l.scope, "", k}] {
				continue
			}
			_, live := l.live[k]
			if l.hideClosed && !l.unavailable && !live || !l.recordMatchesMux(record.Location) {
				continue
			}
			addFilteredEntry(record.Location, "", !live)
		}
	}
	if l.muxFilter == "" {
		for k, record := range l.remoteRecords {
			if record.Host == "" || record.SessionID == "" || l.dismissed[dismissedLocation{l.scope, record.Host, k}] {
				continue
			}
			if l.hostFilter != "" && l.hostFilter != record.Host {
				continue
			}
			addFilteredEntry(record.Location, record.Host, false)
		}
	}
	groupHeaderFor := func(r locationRow) string {
		switch activeGroup {
		case "host":
			return r.hostName()
		case "mux":
			return l.clientGroup(r.Location, r.host)
		default:
			return ""
		}
	}
	rowOrder := func(a, b locationRow) int {
		if c := compareBoolAsc(a.closed, b.closed); c != 0 {
			return c
		}
		if activeGroup == "" {
			if c := compareBoolAsc(a.remote(), b.remote()); c != 0 {
				return c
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
		return rowOrder(a, b)
	}
	l.rows = []locationRow{{}, {liveOnly: true}}
	l.childCounts = make(map[string]int, len(parents))
	l.groupCounts = make(map[string]int)
	customPresetGroup := l.presetGroupActive && activeGroup != "" && activeGroup != "host" && activeGroup != "mux"
	if customPresetGroup {
		type partEntry struct {
			sec    string
			gk     string
			parent locationRow
			kids   []locationRow
		}
		var parts []partEntry
		parentSectionCount := make(map[string]int, len(parents))
		tupleToSec := func(gt pickerview.GroupTuple, ok bool) (string, string) {
			sec := "(none)"
			gk := locGroupKey(activeGroup, sec)
			if ok {
				if len(gt.Labels) > 0 {
					sec = strings.Join(gt.Labels, " / ")
				}
				if gt.Key != "" {
					gk = locGroupKey(activeGroup, gt.Key)
				}
			}
			return sec, gk
		}
		for hostPK, parent := range parents {
			kids := children[hostPK]
			if len(kids) == 0 {
				gt, ok := l.presetGroup[parent.host+"\x00"+canonicalParentKey(parent.Location)]
				sec, gk := tupleToSec(gt, ok)
				parentSectionCount[hostPK] = 1
				parts = append(parts, partEntry{sec: sec, gk: gk, parent: parent})
				continue
			}
			// Partition concrete siblings by each child's own GroupTuple while
			// preserving parent ancestry within each section.
			byGK := make(map[string]*partEntry)
			var gkOrder []string
			for _, ch := range kids {
				gt, ok := l.presetGroup[ch.host+"\x00"+ch.Key()]
				sec, gk := tupleToSec(gt, ok)
				pe := byGK[gk]
				if pe == nil {
					pCopy := parent
					pCopy.closed = ch.closed
					pe = &partEntry{sec: sec, gk: gk, parent: pCopy}
					byGK[gk] = pe
					gkOrder = append(gkOrder, gk)
				} else if pe.parent.closed && !ch.closed {
					pe.parent.closed = false
				}
				pe.kids = append(pe.kids, ch)
			}
			parentSectionCount[hostPK] = len(gkOrder)
			for _, gk := range gkOrder {
				parts = append(parts, *byGK[gk])
			}
		}
		slices.SortFunc(parts, func(a, b partEntry) int {
			if c := strings.Compare(a.sec, b.sec); c != 0 {
				return c
			}
			if c := strings.Compare(a.gk, b.gk); c != 0 {
				return c
			}
			return rowOrder(a.parent, b.parent)
		})
		l.presetRowGroupKey = make(map[string]string, len(parts)*2)
		l.presetSplitParents = make(map[string]bool)
		lastSection := ""
		for _, pe := range parts {
			if pe.gk != lastSection {
				lastSection = pe.gk
				l.rows = append(l.rows, locationRow{sectionHeader: pe.sec, groupKey: pe.gk, groupDim: activeGroup})
			}
			slices.SortFunc(pe.kids, rowOrder)
			rawPK := pe.parent.ParentKey()
			hostPK := pe.parent.host + "\x00" + rawPK
			split := parentSectionCount[hostPK] > 1
			if split {
				l.presetSplitParents[hostPK] = true
			}
			l.childCounts[rawPK] += len(pe.kids)
			l.groupCounts[pe.gk] += max(1, len(pe.kids))
			pe.parent.groupKey = pe.gk
			pe.parent.groupDim = activeGroup
			if !split {
				l.presetRowGroupKey[pe.parent.host+"\x00"+canonicalParentKey(pe.parent.Location)] = pe.gk
			}
			for i := range pe.kids {
				pe.kids[i].groupKey = pe.gk
				pe.kids[i].groupDim = activeGroup
				l.presetRowGroupKey[pe.kids[i].host+"\x00"+pe.kids[i].Key()] = pe.gk
			}
			l.rows = append(l.rows, pe.parent)
			l.rows = append(l.rows, pe.kids...)
		}
	} else {
		var groups []locationRow
		for _, r := range parents {
			groups = append(groups, r)
		}
		slices.SortFunc(groups, order)
		lastSection := ""
		for _, parent := range groups {
			gk := ""
			if activeGroup != "" {
				sec := groupHeaderFor(parent)
				gk = locGroupKey(activeGroup, sec)
				if gk != lastSection {
					lastSection = gk
					l.rows = append(l.rows, locationRow{sectionHeader: cmp.Or(sec, "Unknown Client"), groupKey: gk, groupDim: activeGroup})
				}
			}
			hostPK := parent.host + "\x00" + parent.ParentKey()
			rawPK := parent.ParentKey()
			group := children[hostPK]
			slices.SortFunc(group, order)
			l.childCounts[rawPK] = len(group)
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
	}
	// A peer with history but no Targets is a filter, not a foldable tree.
	if activeGroup == "host" && l.muxFilter == "" && l.queryLocations == nil {
		for _, host := range l.sessionHosts {
			if !l.queryAllowsHost(host) {
				continue
			}
			gk := locGroupKey("host", host)
			if l.groupCounts[gk] == 0 {
				l.rows = append(l.rows, locationRow{sectionHeader: host, groupKey: gk, groupDim: "host"})
			}
		}
	}
	if l.queryLocations == nil {
		l.appendLogicalRows()
	} else {
		l.members = nil
	}
	if !l.hasSidebar() {
		l.focused, l.typing, l.query = false, false, ""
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
			if hdr, ok := findSectionHeader(vis, l.selected.groupKey); ok {
				l.selected = hdr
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
	match := func(r locationRow, matchGroup bool) bool {
		if l.selected.filterKey != "" || r.filterKey != "" {
			return r.filterKey == l.selected.filterKey
		}
		if l.selected.sectionHeader != "" || r.sectionHeader != "" {
			return r.sectionHeader == l.selected.sectionHeader && r.groupKey == l.selected.groupKey
		}
		if matchGroup && l.selected.groupKey != "" && r.groupKey != l.selected.groupKey {
			return false
		}
		return r.liveOnly == l.selected.liveOnly && r.unlocated == l.selected.unlocated && r.host == l.selected.host && r.Key() == l.selected.Key()
	}
	if l.selected.groupKey != "" && l.selected.sectionHeader == "" && l.selected.filterKey == "" {
		if i := slices.IndexFunc(l.visible, func(r locationRow) bool { return match(r, true) }); i >= 0 {
			return i
		}
	}
	return max(0, slices.IndexFunc(l.visible, func(r locationRow) bool { return match(r, false) }))
}

// Remember the sidebar selection, not the Target of the highlighted Session.
func (p *picker) rememberTarget() bool {
	l := &p.locations
	if l.scope == "" || l.unavailable || l.queryLocations != nil || l.queryHosts != nil {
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
	p.wireLocationPresets()
	l := &p.locations
	if l.scope == "" && inv.Scope != "" && err == nil && !l.hidden && !l.peerOnly() {
		if target, ok := inv.Windows[p.lastTargets[inv.Scope]]; ok && target.IsTarget() {
			l.selected = locationRow{Location: target.Location}
			l.restoredFilter = true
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
	c := service.Catalog{Inventory: inv, InventoryErr: err, OMPViews: p.OMPViews}
	if err != nil {
		if l.records == nil {
			var readErr error
			l.records, readErr = c.Locations()
			if readErr != nil {
				p.reportError("Locations: ", readErr)
			}
		}
		l.unavailable = true
		p.InventoryErr = err
		l.native, l.nonAgentPanes, l.rexBadges = nil, nil, nil
		l.otherLocal = nil
		p.reportError("Locations: ", err)
	} else {
		records, saveErr := preloaded, preloadedErr
		if records == nil && saveErr == nil {
			records, saveErr = c.Locations()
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
		targets := p.Targets
		if targets == nil {
			current, _ := c.Targets(p.Config.HarnessNames(), true)
			targets = &current
		}
		l.native, l.nonAgentPanes = targets.Native, targets.NonAgent
		l.rexBadges = targets.RexBadges
		l.otherLocal = targets.OtherLocations(inv)
		p.Inventory = inv
	}
	l.rebuild()
}

func (p *picker) applyLocationFilter(r locationRow) {
	if r == (locationRow{}) || r.liveOnly {
		p.clearLocationQuery()
	}
	p.exitAXQLFilterPreserving("location")
	p.locations.selectRow(r)
}

func (p *picker) chooseLocation(r locationRow) {
	changed := p.locations.selected != r
	p.locations.restoredFilter = false
	p.applyLocationFilter(r)
	p.marks = map[string]bool{}
	p.clearVisual()
	if changed && (r.liveOnly || r == (locationRow{})) {
		// A Session near the top of Live can be hundreds of rows into All.
		p.recomputeFromTop()
		return
	}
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
		if !p.axqlFilter.active {
			p.chooseLocation(locationRow{})
		}
	}
	p.saveCurrentPrefs()
	if p.axqlResultsActive() {
		p.syncAXQLPreview()
	}
}

func (p *picker) focusLocations() {
	l := &p.locations
	if !l.hasSidebar() {
		return
	}
	if l.hidden {
		p.toggleLocations()
	}
	p.setAXQLFocus(false)
	l.focused = true
	p.previewFocused = false
}

// Match the Target column's full address, never its clipped text. Peer
// reports without a representative are usable only with one live Target.
func (p *picker) highlightedTarget(s session.Session) (locationRow, bool) {
	l := &p.locations
	key, host := session.Key(s), s.Host
	displayed := p.Meta[key].LocationKey
	target := ""
	// A peer Session can be displayed at its local SSH viewer.
	if pane, ok := l.native[key]; ok && host != "" && !pane.Dead && !l.unavailable && pane.Location.Key() == displayed {
		host, target = "", displayed
	} else {
		for k := range p.liveTargetKeys(s) {
			if displayed != "" && k != displayed {
				continue
			}
			if target != "" && target != k {
				return locationRow{}, false
			}
			target = k
		}
	}
	// rows respects Host, Mux and dismissals, but precedes search and folds.
	for _, r := range l.rows {
		if r.host == host && r.IsTarget() && !r.closed && r.Key() == target {
			return r, true
		}
	}
	return locationRow{}, false
}

func (p *picker) goToTarget() {
	s, ok := p.cur()
	if !ok || s.NonAgent {
		p.notice = "Highlight a Session to go to its Location"
		return
	}
	r, ok := p.highlightedTarget(s)
	if !ok {
		p.notice = "No unique live Location for this Session in the current view"
		return
	}

	l := &p.locations
	l.clearSelection()
	l.typing, l.restoredFilter = false, false
	if l.query != "" && !slices.Contains(l.visible, r) {
		l.query = ""
	}
	save := l.hidden || l.collapsed[r.groupKey] || l.collapsed[r.ParentKey()]
	delete(l.collapsed, r.groupKey)
	delete(l.collapsed, r.ParentKey())
	l.hidden = false
	l.selected = r
	l.filterRows()
	p.focusLocations()
	p.clearVisual()
	p.recompute()
	if save {
		p.saveCurrentPrefs()
	}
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
	case r.filterKey != "":
		if qualified {
			name = r.path()
		}
		return view.Truncate(name, max(0, width-gutter), "…")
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
	if p.axqlResultsActive() {
		p.syncAXQLPreview()
	}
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
	if len(l.effectiveGroupDims()) <= 1 {
		return filterPart, "", -1, -1
	}
	gChip = view.ANSI("2", "Group: ") + view.ANSI("36", "↻ ") + l.effectiveGroupLabel(l.effectiveGroupBy())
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
	case row.filterKey != "":
		tag = view.ANSI("2", fmt.Sprint(len(l.members[row.filterKey])))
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
	if l.rexBadges != nil && row.IsTarget() && !row.remote() && !row.closed {
		if badge := l.rexBadges[row.Key()]; badge != "" {
			tag = badge + tag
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
		title := view.Truncate(row.label(), width-gutter-view.Width(chev), "…")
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

var isVerifiedSplitFn = mux.IsVerifiedSplit

func (p *picker) resumeLocations(picked []session.Session, focus bool) (map[string]mux.Location, bool) {
	l := &p.locations
	if !mux.Controls(l.backend()).Restore || !slices.ContainsFunc(picked, func(s session.Session) bool { return !s.Managed }) {
		return nil, true
	}
	if l.unavailable {
		p.notice = "Cannot recover the Location while the Client inventory is unavailable"
		return nil, false
	}
	normalDefault := focus && len(picked) == 1 && (l.restoredFilter || !l.selected.IsTarget() || l.selected.remote())
	// In a verified split, normal default single foreground Enter/E follows
	// live-reuse-then-split placement instead of prompting directory recovery
	// or silently restoring an old remembered Target.
	if normalDefault && isVerifiedSplitFn(p.mx) {
		return nil, true
	}
	// A restored sidebar filter is not a request to visit another mux.
	// Apply the caller's normal recovery policy before choosing a Target.
	caller := ""
	if normalDefault && picked[0].Host == "" && l.backend() == "composite" {
		if detected := mux.DetectedName(); slices.Contains(l.muxNames, detected) {
			caller = detected
		}
		if caller != "" && !mux.Controls(caller).Restore {
			return nil, true
		}
	}
	targets := map[string]mux.Location{}
	for _, s := range picked {
		key := session.Key(s)
		if s.Managed || s.LivePane != "" || p.OMPViews.ViewOnly(s) {
			continue
		}
		choices := l.rememberedWindows(key)
		if caller != "" {
			choices = slices.DeleteFunc(choices, func(r locationRow) bool { return locationOwner(r.Location) != caller })
		}
		choices = l.distinctRecoveryWindows(choices)
		if len(choices) == 1 {
			targets[key] = choices[0].Location
			continue
		}
		if locator := p.Meta[key].Locator; locator != "" && p.Inventory != nil {
			found := slices.IndexFunc(p.Inventory.Panes, func(pane mux.Pane) bool { return pane.Locator == locator })
			if found >= 0 {
				loc := p.Inventory.Panes[found].Location
				if loc.IsTarget() && (caller == "" || locationOwner(loc) == caller) {
					targets[key] = loc
					continue
				}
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
		return cmp.Or(compareBoolAsc(a.closed, b.closed), strings.Compare(a.Key(), b.Key()))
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
	// A Rex server restart can preserve the native session and window IDs.
	// Repeated labels, indices and directories are never equivalent evidence.
	if strings.HasPrefix(closed.Instance, "rex:") {
		for _, live := range l.live {
			if locationOwner(live.Location) == closedOwner && live.SessionID == closed.SessionID && live.WindowID == closed.WindowID {
				return live, true
			}
		}
		return mux.LocationRecord{}, false
	}

	matchLive := func(keep func(mux.LocationRecord) bool) []mux.LocationRecord {
		var out []mux.LocationRecord
		for _, liveRec := range l.live {
			if liveRec.IsTarget() && liveRec.Instance != "" && liveRec.Instance != closed.Instance &&
				locationOwner(liveRec.Location) == closedOwner && keep(liveRec) {
				out = append(out, liveRec)
			}
		}
		return out
	}

	// 1. Exact (owner, Session, Window) match on a different live Instance.
	byName := matchLive(func(liveRec mux.LocationRecord) bool {
		return liveRec.Session != "" && liveRec.Session == closed.Session && liveRec.Window != "" && liveRec.Window == closed.Window
	})
	if len(byName) > 0 {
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
		byIdx := matchLive(func(liveRec mux.LocationRecord) bool {
			return liveRec.Session == closed.Session && liveRec.WindowIndex == closed.WindowIndex &&
				(closed.WindowIndex > 0 || len(liveRec.Dirs) > 0) &&
				sharesLocationDir(closed.Dirs, liveRec.Dirs)
		})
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
				return NewTargetLabel
			}
			if r.Session != "" {
				controls := p.locations.selectedControls()
				return "New " + locationChildLabel(controls) + " in new " + controls.ParentName + " “" + r.Session + "”"
			}
			return NewTargetLabel
		}
		if allowNew && !r.IsTarget() {
			return "Separate " + locationChildLabel(p.locations.selectedControls()) + " in " + r.label()
		}
		s := r.path()
		if r.closed && !p.locations.unavailable {
			s += " · closed"
			if owner := locationOwner(r.Location); owner != "" {
				s += " · " + owner
			}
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
				if r.SessionID != "" && paths[r.path()] > 1 {
					labels[i] += view.ANSI("2", " "+cmp.Or(r.WindowID, r.SessionID))
				}
			} else if r.SessionID == "" || allowNew && !r.IsTarget() {
				labels[i] = view.ANSI("36", "+ ") + label(r)
				dots[i] = p.locations.activityDot(r)
			} else {
				id := ""
				if paths[r.path()] > 1 {
					id = " " + cmp.Or(r.WindowID, r.SessionID)
				}
				if owner := locationOwner(r.Location); r.closed && owner != "" {
					id = " · " + owner + id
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
		p.notice = "Cannot choose a Location while the Client inventory is unavailable"
		return locationRow{}, false
	}
	if l.focused && len(l.visible) == 0 {
		p.notice = "No matching Location"
		return locationRow{}, false
	}
	if l.selected.remote() || l.peerOnly() {
		p.notice = "Choose a local Location to create a Session"
		return locationRow{}, false
	}
	if (l.selected.IsTarget() || l.focused) && l.selected.SessionID != "" {
		if l.selectedLive() || l.selected.closed {
			return l.selected, true // a parent in Locations requests a new child
		}
		p.notice = "Location changed; select it again"
		return locationRow{}, false
	}
	if l.scope == "" {
		// Remote rows can arrive before local inventory on initial load.
		if _, ok := p.mx.(mux.Inspector); ok && p.mx.Active() {
			p.notice = "Waiting for Client Locations"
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
		p.notice = "This Client does not support choosing a Location"
		return locationRow{}, false
	}
	rows := l.rows
	if l.hideClosed {
		// Project the same local records and filters without changing the
		// sidebar's visibility, folds, selection or preset state on cancel.
		all := *l
		all.hideClosed, all.syncPresets, all.logical = false, nil, nil
		all.query, all.visualKey, all.collapsed = "", "", nil
		all.rebuild()
		rows = all.rows
	}
	// Keep the previous live choices (and default) ahead of history.
	var targets []locationRow
	for _, r := range rows {
		if r.IsTarget() && !r.closed && !r.remote() {
			targets = append(targets, r)
		}
	}
	seenParents := make(map[string]bool)
	for _, r := range rows {
		if !r.closed || r.remote() || r.SessionID == "" {
			continue
		}
		if !r.IsTarget() {
			// Preset grouping can repeat the same synthesized parent.
			if seenParents[r.ParentKey()] {
				continue
			}
			seenParents[r.ParentKey()] = true
		}
		targets = append(targets, r)
	}
	draft := locationRow{action: NewTargetLabel, Location: mux.Location{Instance: l.draftInstance()}}
	return p.chooseLocationFrom("Create in which Location?", append(targets, draft), false)
}

func locationChildLabel(controls mux.LocationControls) string {
	if controls.ChildName == "" || strings.EqualFold(controls.ChildName, "target") {
		return "child Location"
	}
	return controls.ChildName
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
	enterFocus    = "focus location"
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
		key := sessionKey(&s)
		m := p.Meta[key]
		if p.includeLocationRow(&s, key, &m) {
			return enterSessions
		}
	}
	c := service.Catalog{Inventory: p.Inventory, InventoryErr: p.InventoryErr}
	if c.NonAgentTarget(p.locations.selected.Location) {
		return enterFocus
	}
	return enterNew
}

func (p *picker) revealLocationSessions() {
	// Enter on an aggregate filter changes focus, not the Host, State or
	// query. Only reveal hidden Sessions when browsing a specific Location.
	l := &p.locations
	if l.selected == (locationRow{}) || l.selected.liveOnly || l.peerOnly() && l.selected.SessionID == "" {
		return
	}
	exitingAXQL := p.axqlFilter.active
	if exitingAXQL {
		p.applyLocationFilter(l.selected)
		defer p.pruneInvisibleMarks()
	}
	var members []int
	hasActive, hasArchived := false, false
	changed := false
	for i := range p.Sessions {
		s := &p.Sessions[i]
		key := sessionKey(s)
		m := p.Meta[key]
		if s.NonAgent || m.NonAgent || !p.includeLocationRow(s, key, &m) {
			continue
		}
		members = append(members, i)
		if s.Archived {
			hasArchived = true
		} else {
			hasActive = true
		}
		if p.hostFilter != "" && p.hostFilter != view.HostLabel(s.Host) {
			p.hostFilter = ""
			changed = true
			if p.locations.hostFilter != "" {
				p.locations.hostFilter = ""
				p.locations.rebuild()
			}
		}
		if p.groupFilter != "" && p.groupFilter != s.Group {
			p.groupFilter = ""
			changed = true
		}
	}
	allMembersVisible := func() bool {
		if len(members) == 0 {
			return true
		}
		base, _ := p.scopedAndHidden()
		inBase := make(map[int]bool, len(base))
		for _, idx := range base {
			inBase[idx] = true
		}
		for _, idx := range members {
			if !inBase[idx] {
				return false
			}
		}
		return true
	}
	if len(members) > 0 && !allMembersVisible() {
		// First clear active preset filters; avoid widening State unnecessarily
		// if dropping blocking preset filters already reveals every member.
		if len(p.presets.sessionFilterIDs) > 0 {
			p.presets.sessionFilterIDs = nil
			changed = true
		}
		if !allMembersVisible() {
			changed = true
			targetArchive := p.archive
			if hasArchived && !hasActive && p.archive != retention.ArchivedOnly && p.archive != retention.All {
				targetArchive = retention.ArchivedOnly
			} else if hasArchived && hasActive && p.archive != retention.All {
				targetArchive = retention.All
			} else if hasActive && !hasArchived && p.archive == retention.ArchivedOnly {
				targetArchive = retention.ActiveOnly
			}
			p.setRevealState(scopeAll, targetArchive)
		}
	}
	if !exitingAXQL && !changed && len(members) == p.summary.Sessions {
		return
	}
	if len(p.filterSessions(members)) < len(members) {
		p.enter(mNormal)
		return
	}
	p.recompute()
}

// A stable composite scope can hide a replacement member socket. Pin the
// same observation across a prompt, not just the reused native row IDs.
func (p *picker) refreshLocationAction() (service.LocalLocations, bool) {
	before := p.Inventory
	if !p.refreshLocations() || before == nil || before.ScopeSignature() != p.Inventory.ScopeSignature() {
		if !p.locations.unavailable {
			p.notice = "Cannot verify the Location; Locations changed"
		}
		return service.LocalLocations{}, false
	}
	return service.LocalLocations{Config: p.Config, Mux: p.mx, Picker: p.Inventory}, true
}

func (p *picker) focusTarget() bool {
	dst := p.locations.selected.Location
	// A Location might now host a Session, or a window might have moved. Don't
	// reinterpret the key as a launch or follow a replacement sidebar row.
	actions, ok := p.refreshLocationAction()
	if !ok {
		return false
	}
	if p.locations.selected.Key() != dst.Key() || p.locationEnterAction() != enterFocus {
		p.notice = "Location changed; select a live non-Session Location to focus"
		return false
	}
	if _, err := actions.Focus(dst); err != nil {
		p.reportError("Focus location: ", err)
		return false
	}
	return true // native focus succeeded; close AX without opening a Session
}

func (p *picker) handleLocationKey(e ev) bool {
	p.notice, p.flashText = "", ""
	key := evToKey(e)
	if e.t == evEnter {
		return p.handleLocationEnter()
	}
	if p.locations.typing {
		return p.handleLocationTyping(e)
	}
	if quit, handled := p.handleLocationAction(p.keyAction(key), key); handled {
		return quit
	}
	return p.handleLocationRawKey(key)
}

func (p *picker) handleLocationEnter() bool {
	l := &p.locations
	l.typing = false
	if p.loading || len(l.visible) == 0 {
		return false
	}
	if l.selected.sectionHeader != "" && l.groupCounts[l.selected.groupKey] > 0 {
		p.toggleLocationFold()
		return false
	}
	if l.queryLocations != nil && (l.selected == (locationRow{}) || l.selected.liveOnly) {
		p.chooseLocation(l.selected)
		return false
	}
	switch p.locationEnterAction() {
	case enterFocus:
		return p.focusTarget()
	case enterNew:
		return p.dispatch(keys.New)
	}
	l.focused = false
	l.restoredFilter = false
	if p.axqlResultsActive() {
		p.dismissAXQLResults()
	}
	p.revealLocationSessions()
	if group, ok := p.rowHeader(p.cursor); ok && len(group.members) > 0 {
		// Enter again should open a Session, not toggle a group header.
		delete(p.collapsed, group.key)
		p.recomputeKeeping(rowRef{sessionKey: session.Key(p.Sessions[group.members[0]])})
	}
	return false
}

func (p *picker) handleLocationTyping(e ev) bool {
	l := &p.locations
	switch {
	case e.t == evRune:
		l.query += string(e.r)
	case e.t == evBack || e.t == evCtrl && e.r == 'h':
		l.query = dropLastRune(l.query)
	case e.t == evCtrl && e.r == 'u':
		l.query = ""
	case e.t == evEsc:
		l.query = ""
		l.typing = false
	case e.t == evRight:
		l.typing = false
		if len(l.visible) > 0 {
			l.focused = false
		}
		return false
	case e.t == evCtrlC:
		return true
	case e.t == evUp || e.t == evDown:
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
	p.recomputeFromTop()
	return false
}

func (p *picker) expandOrFocusSessions() {
	l := &p.locations
	if l.selected.sectionHeader != "" && l.groupCounts[l.selected.groupKey] > 0 && l.collapsed[l.selected.groupKey] {
		p.toggleLocationFold()
	} else if l.selected.SessionID != "" && l.selected.WindowID == "" && l.collapsed[l.selected.ParentKey()] {
		p.toggleLocationFold()
	} else {
		l.focused = false
	}
}

func (p *picker) handleLocationAction(action keys.Action, key string) (quit, handled bool) {
	l := &p.locations
	if l.selected.filterKey != "" && (action == keys.New || action == keys.NewArgs || action == keys.Restore) {
		p.flash("Filter only · choose a native Location")
		return false, true
	}
	switch action {
	case keys.Down, keys.Up:
		p.stepLocation(action)
	case keys.Restore:
		p.openRestoreModal()
	case keys.ColNarrow, keys.ColWiden:
		step := colWidthStep
		if action == keys.ColNarrow {
			step = -step
		}
		p.setSidebarWidth(p.sidebarWidth() + step)
		p.saveCurrentPrefs()
	case keys.ColExpand:
		p.toggleLocationsFit()
	case keys.Locations:
		p.toggleLocations()
	case keys.FocusLocations:
	case keys.Yank:
		p.yankLocation()
	case keys.New, keys.NewArgs, keys.Layout, keys.Columns, keys.JumpOrigin, keys.YankOrigin:
		return p.dispatch(action), true
	case keys.Visual:
		l.toggleVisual()
	case keys.Mark:
		p.toggleLocationMark()
	case keys.ToggleArchived:
		p.removeLocations(true)
	case keys.Filter, keys.Search:
		l.clearSelection()
		l.typing = true
		l.filterRows()
		p.recompute()
	case keys.Query:
		p.toggleAXQLMode()
		return false, true
	case keys.Scope, keys.Archive:
		// Preserve existing "t" = create an empty Location in Locations focus.
		if key == "t" {
			return false, false
		}
		p.chooseState()
	case keys.GroupBy:
		p.chooseLocationGroup()
	case keys.Filters:
		p.openPresetMenu()
	case keys.ToggleClosed:
		p.toggleClosed()
	case keys.TogglePanes:
		p.toggleNonAgentPanes()
	case keys.MuxFilter:
		p.chooseMux()
	case keys.Machines:
		p.chooseHost()
	case keys.Fold:
		p.toggleLocationFold()
	case keys.CollapseAll:
		p.setLocationsCollapsedAll(true)
	case keys.ExpandAll:
		p.setLocationsCollapsedAll(false)
	case keys.HalfDown:
		p.moveLocation(l.index() + max(1, p.listHeight()/2))
	case keys.HalfUp:
		p.moveLocation(l.index() - max(1, p.listHeight()/2))
	case keys.FocusSessions:
		p.expandOrFocusSessions()
	case keys.Help:
		p.showHelp()
	case keys.Quit:
		return true, true
	case keys.ResetView:
		p.resetView()
	default:
		return false, false
	}
	return false, true
}

func (p *picker) handleLocationRawKey(key string) bool {
	l := &p.locations
	if l.peerOnly() && key == "t" {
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
		} else if !p.inAXQL() && (l.queryLocations != nil || l.queryHosts != nil) {
			p.clearQueryScope("")
		} else {
			l.focused = false
		}
	case "left", "h":
		p.collapseOrParentLocation()
	case "right", "l":
		p.expandOrFocusSessions()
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
		p.removeLocations(false)
	case "R", "M", "S":
		p.editLocation(key)
	}
	return false
}

func (p *picker) collapseOrParentLocation() {
	l := &p.locations
	if l.selected.sectionHeader != "" {
		if !l.collapsed[l.selected.groupKey] {
			p.toggleLocationFold()
		}
		return
	}
	if l.selected.SessionID == "" && l.selected.filterKey == "" {
		return
	}
	if l.selected.WindowID == "" && !l.collapsed[l.selected.ParentKey()] && l.childCounts[l.selected.ParentKey()] > 0 {
		p.toggleLocationFold()
	} else if l.selected.WindowID != "" {
		parent := l.selected
		parent.WindowID, parent.Window = "", ""
		p.chooseLocation(parent)
	} else if l.selected.groupKey != "" {
		if hdr, ok := findSectionHeader(l.visible, l.selected.groupKey); ok {
			p.chooseLocation(hdr)
		}
	}
}

func findSectionHeader(rows []locationRow, groupKey string) (locationRow, bool) {
	for _, r := range rows {
		if r.sectionHeader != "" && r.groupKey == groupKey {
			return r, true
		}
	}
	return locationRow{}, false
}

func (p *picker) toggleLocationsFit() {
	l := &p.locations
	if l.fitWidth != 0 {
		l.fitWidth = 0
		if p.axqlResultsActive() {
			p.syncAXQLPreview()
		}
		return
	}
	width := view.Width(l.query) + 4
	multiMux := len(l.browsableMuxes()) > 1
	for i := range l.visible {
		name, suffix := l.rowParts(i, math.MaxInt, multiMux)
		width = max(width, view.Width(name)+view.Width(suffix)+3)
	}
	l.fitWidth = p.boundedSidebarWidth(width)
	if p.axqlResultsActive() {
		p.syncAXQLPreview()
	}
}

func (p *picker) chooseLocationGroup() {
	p.wireLocationPresets()
	dims := p.presetLocationGroupDims()
	if len(dims) <= 1 {
		return
	}
	labels := make([]string, len(dims))
	for i, dim := range dims {
		labels[i] = p.presetLocGroupLabel(dim)
	}
	if p.cycleView("Group Locations", labels, p.presetLocGroupLabel(p.locations.effectiveGroupBy()), p.cycleMenu(keys.GroupBy), func(p *picker, i int) {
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
	if l.queryLocations != nil {
		// Browsing past All or Live keeps the scope, but changes the
		// Session list just like chooseLocation. Never carry marks across.
		l.restoredFilter = false
		l.selectRow(l.visible[target])
		clear(p.marks)
		p.clearVisual()
		p.recompute()
		return
	}
	p.chooseLocation(l.visible[target])
}

func (l *locationSidebar) foldTarget() (key string, canExpand, ok bool) {
	r := l.selected
	if r.sectionHeader != "" {
		if l.groupCounts[r.groupKey] == 0 {
			return "", false, false
		}
		return r.groupKey, l.collapsed[r.groupKey], true
	}
	if r.SessionID == "" {
		return "", false, false
	}
	pk := r.ParentKey()
	if l.childCounts[pk] == 0 {
		return "", false, false
	}
	return pk, r.WindowID == "" && l.collapsed[pk], true
}

func (p *picker) toggleLocationFold() {
	l := &p.locations
	key, _, ok := l.foldTarget()
	if !ok {
		return
	}
	if l.collapsed == nil {
		l.collapsed = map[string]bool{}
	}
	toggleKey(l.collapsed, key)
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
	if l.query != "" {
		return ""
	}
	_, canExpand, ok := l.foldTarget()
	if !ok {
		return ""
	}
	if canExpand {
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
	} else if len(p.marks) > 0 {
		// Don't operate on now-hidden history rows, or discard live marks.
		for _, s := range p.Sessions {
			key := session.Key(s)
			m := p.Meta[key]
			if p.marks[key] && !p.includeLocationRow(&s, key, &m) {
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
			p.flash("Only one Client active (" + muxes[0] + ")")
		} else {
			p.flash("No active Clients")
		}
		return
	}
	values, labels := allPrefixed(muxes)
	if p.cycleView("Client", labels, cmp.Or(l.muxFilter, "All"), p.cycleMenu(keys.MuxFilter), func(p *picker, i int) {
		if p.axqlFilter.active {
			p.exitAXQLFilterPreserving("mux")
		}
		p.locations.clearSelection()
		p.locations.muxFilter = values[i]
		p.locations.rebuild()
		p.marks = map[string]bool{}
		p.clearVisual()
	}) {
		if p.locations.muxFilter == "" {
			p.flash("Client: all (" + strings.Join(muxes, " + ") + ")")
		} else {
			p.flash("Client: " + p.locations.muxFilter)
		}
	}
}

func (p *picker) refreshLocations() bool {
	l := &p.locations
	l.revision++
	previous := l.native
	ref := p.cursorRef()
	c := service.RefreshCatalogWithMux(p.Config, p.mx, slices.Clone(p.Sessions))
	update := HostUpdate{Sessions: c.Sessions, Config: p.Config, RemoteState: p.RemoteState}
	update.DiscoverLocal(p.mx, c.Inventory, c.InventoryErr, true)
	inv, err := update.Inventory, update.InventoryErr
	if inv != nil && err == nil {
		p.Targets, p.OMPViews, p.InventoryErr = update.Targets, update.OMPViews, nil
		p.RestorePlan = update.WithRestorePlan(p.RestorePlan).RestorePlan
		p.Sessions, p.Meta = update.Sessions, update.Meta
		p.syncLogicalLocations(p.Sessions, true)
	}
	p.applyLocations(inv, err)
	if inv != nil && err == nil {
		if p.updateUnread(false, previous) {
			p.saveCurrentPrefs()
		}
		p.rowText = nil
		p.applySort()
	}
	p.recomputeKeeping(ref)
	return inv != nil && err == nil && !l.unavailable
}

// creation resolves both the displayed hint and the native operation. An empty
// kind means there is no destination; never fall back to some other parent.
func (l *locationSidebar) creation() (parent mux.Location, kind string) {
	if l.unavailable || len(l.visible) == 0 || l.remoteHost() || l.selected.unlocated || l.selected.remote() || l.selected.sectionHeader != "" || l.selected.filterKey != "" {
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
			return r.Location, locationChildLabel(controls)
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
	actions, ok := p.refreshLocationAction()
	if !ok {
		return
	}
	if current, currentKind := p.locations.creation(); current != parent || currentKind != kind {
		p.flash("Location changed")
		return
	}
	loc, err := actions.Create(parent, name)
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
	case "M", "S":
		if r.closed || r.WindowID == "" {
			return
		}
		if key == "S" && !controls.Swap {
			p.flash("This Client does not support swapping Locations")
			return
		}
		if key == "M" && controls.Reorder {
			choice := p.chooseView("Reorder "+locationChildLabel(controls), []string{"Left", "Right"})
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
	actions, ok := p.refreshLocationAction()
	if !ok {
		return
	}
	if l.selected != r || dest.SessionID != "" && !slices.Contains(l.rows, dest) {
		p.flash("Location changed")
		return
	}
	var err error
	if r.closed {
		err = actions.RenameClosed(r.Location, value)
	} else {
		err = actions.Change(l.scope, r.Location, verb, value, dest.Location)
	}
	if err != nil {
		p.reportError("Location: ", err)
		return
	}
	if !r.closed && controls.NamedParentID && verb == "rename" && r.WindowID == "" {
		l.selected.SessionID = value
	}
	p.refreshLocations()
}
