package finder

import (
	"container/list"
	"os"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/messageindex"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

const (
	maxCachedPreviews        = 32
	maxPreviewCacheBytes     = 8 << 20
	unavailablePreviewMarker = "\x00ax-preview-unavailable\x00"
)

// UnavailablePreview tags diagnostic lines returned by a RemotePreview
// callback so live Sessions still display the diagnostic while AXQL results
// detect the failure, skip caching transient peer errors, and fall back to row
// detail.
func UnavailablePreview(lines ...string) []string {
	out := make([]string, 0, len(lines)+1)
	out = append(out, unavailablePreviewMarker)
	out = append(out, lines...)
	return out
}

func unwrapUnavailablePreview(lines []string) ([]string, bool) {
	if len(lines) > 0 && lines[0] == unavailablePreviewMarker {
		return lines[1:], true
	}
	return lines, false
}

type previewID struct{ key, query string }
type previewIdentity struct {
	peer                         config.Host
	pane, owner, target, run, db string
	nonAgent                     bool
}

type previewRevision struct {
	identity    previewIdentity
	file        string
	last, mtime time.Time
	mtimeOK     bool
}

type previewResult struct {
	previewID
	rev         previewRevision
	lines       []string
	matches     []int
	bytes       int
	unavailable bool
	canceled    bool
	msg         *messageindex.Message
}

func previewBytes(lines []string) int {
	n := 0
	for _, line := range lines {
		n += len(line)
	}
	return n
}

func previewResultBytes(r previewResult) int {
	n := previewBytes(r.lines)
	if r.msg != nil {
		n += len(r.msg.Content) + len(r.msg.Role) + len(r.msg.Origin) + len(r.msg.SenderSessionID) + 64
	}
	return n
}

func (p *picker) touchPreviewLRU(id previewID) {
	if p.previewLRU == nil || p.previewElems == nil {
		return
	}
	if el, ok := p.previewElems[id]; ok {
		p.previewLRU.MoveToFront(el)
	}
}

func (p *picker) evictPreviewKey(id previewID) {
	if cached, ok := p.previewCache[id]; ok {
		p.previewCacheBytes -= cached.bytes
		delete(p.previewCache, id)
	}
	if el, ok := p.previewElems[id]; ok {
		if p.previewLRU != nil {
			p.previewLRU.Remove(el)
		}
		delete(p.previewElems, id)
	}
}

func (p *picker) cachePreview(result previewResult) {
	if p.previewCache == nil {
		p.previewCache = make(map[previewID]previewResult)
	}
	if p.previewLRU == nil {
		p.previewLRU = list.New()
		p.previewElems = make(map[previewID]*list.Element)
		// Synchronize if tests pre-populated previewCache directly.
		p.previewCacheBytes = 0
		for id, existing := range p.previewCache {
			b := previewResultBytes(existing)
			existing.bytes = b
			p.previewCache[id] = existing
			p.previewCacheBytes += b
			p.previewElems[id] = p.previewLRU.PushBack(id)
		}
	}
	result.bytes = previewResultBytes(result)
	if old, exists := p.previewCache[result.previewID]; exists {
		p.previewCacheBytes -= old.bytes
		if el, ok := p.previewElems[result.previewID]; ok {
			p.previewLRU.MoveToFront(el)
		} else {
			p.previewElems[result.previewID] = p.previewLRU.PushFront(result.previewID)
		}
	} else {
		p.previewElems[result.previewID] = p.previewLRU.PushFront(result.previewID)
	}
	p.previewCache[result.previewID] = result
	p.previewCacheBytes += result.bytes
	for p.previewLRU.Len() > 1 && (len(p.previewCache) > maxCachedPreviews || p.previewCacheBytes > maxPreviewCacheBytes) {
		back := p.previewLRU.Back()
		if back == nil {
			break
		}
		evictID := back.Value.(previewID)
		if evictID == result.previewID {
			break
		}
		p.previewLRU.Remove(back)
		delete(p.previewElems, evictID)
		if cached, ok := p.previewCache[evictID]; ok {
			p.previewCacheBytes -= cached.bytes
			delete(p.previewCache, evictID)
		}
	}
}

func (p *picker) previewQuery() string {
	if p.contentMode() {
		return strings.TrimSpace(p.query)
	}
	return ""
}

func (p *picker) usePreview(result previewResult) {
	p.preview, p.matchLines = result.lines, result.matches
	if p.shownPreview != result.previewID {
		p.matchIdx = 0
		p.previewStick = result.query == ""
		if len(p.matchLines) > 0 {
			p.previewTop = max(p.matchLines[0]-2, 0)
		}
	}
	p.shownPreview = result.previewID
	p.clearAXQLLoadingID()
	p.matchIdx = clamp(p.matchIdx, 0, max(len(p.matchLines)-1, 0))
	p.previewKey = result.key
	p.placePreview()
}

func (p *picker) applyPreview(result previewResult) {
	delete(p.fetching, result.previewID)
	isAXQLMsg := strings.HasPrefix(result.query, axqlMessagePreviewPref)
	if result.query != "" && !isAXQLMsg {
		p.contentInFlight = false
		p.previewDirty = true
		p.previewReset = true
	}
	if result.canceled {
		if p.axqlResultsActive() {
			cur := p.currentPreviewSubject()
			if target, wantID := p.axqlPreviewPlan(cur); target != axqlPreviewRowDetail && wantID == result.previewID && p.shownPreview != wantID {
				p.kickAXQLPreviewFetch(target, cur, wantID)
			}
		}
		return
	}
	if p.axqlResultsActive() {
		cur := p.currentPreviewSubject()
		target, wantID := p.axqlPreviewPlan(cur)
		selected := target != axqlPreviewRowDetail && wantID == result.previewID
		if selected && (!result.rev.belongs(p.View, cur.session) || (target == axqlPreviewVerifiedMessage && !result.rev.same(cur.session))) {
			p.previewDirty = true
			p.previewReset = true
			return
		}
		transientPeerErr := result.unavailable && strings.Contains(result.key, "/")
		if !transientPeerErr {
			p.cachePreview(result)
		}
		if selected {
			if transientPeerErr {
				p.axqlPreviewState(true).failedID = wantID
			}
			p.applyAXQLCachedPreview(result, target, cur)
		}
		return
	}
	p.clearAXQLPreviewState()
	if isAXQLMsg {
		p.cachePreview(result)
		return
	}
	cur, ok := p.cur()
	selected := ok && session.Key(cur) == result.key && p.previewQuery() == result.query
	if selected && !result.rev.belongs(p.View, cur) {
		p.previewDirty = true
		return
	}
	if !(result.unavailable && strings.Contains(result.key, "/")) {
		p.cachePreview(result)
	}
	if selected {
		p.usePreview(result)
	}
}

func (p *picker) markPreviewDirty() {
	if p.axqlResultsActive() {
		p.syncAXQLPreview()
		return
	}
	hadAXQL := p.clearAXQLPreviewState()
	if p.invalidatePeerSearch() {
		p.recompute()
		return
	}
	p.previewDirty = true
	p.previewReset = true
	s, ok := p.cur()
	if !ok {
		p.clearPreview()
		return
	}
	key, query := session.Key(s), p.previewQuery()
	if p.previewKey == "" {
		// Only bypass the empty-key fast path when returning directly from an
		// active AXQL preview so normal native picker behavior stays untouched
		// while stale AXQL lines never flash across the 60ms debounce window.
		if !hadAXQL {
			return
		}
	} else if key == p.previewKey {
		if shown, ok := p.previewCache[p.shownPreview]; !ok || shown.rev.belongs(p.View, s) {
			return
		}
	}
	p.previewLeft, p.previewTop, p.previewKey = 0, 0, key
	if cached, ok := p.previewCache[previewID{key, query}]; ok && cached.rev.belongs(p.View, s) {
		p.touchPreviewLRU(cached.previewID)
		p.usePreview(cached)
		return
	}
	p.loadingPreview(s, query)
}

func (p *picker) clearPreview() {
	p.clearAXQLPreviewState()
	p.preview, p.matchLines = nil, nil
	p.previewTop, p.previewLeft, p.previewKey = 0, 0, ""
	p.shownPreview = previewID{}
}

func (p *picker) isPreviewLoading() bool {
	if p.shownPreview != (previewID{}) || len(p.fetching) == 0 {
		return false
	}
	if p.axqlResultsActive() {
		subj := p.currentPreviewSubject()
		target, wantID := p.axqlPreviewPlan(subj)
		return target != axqlPreviewRowDetail && p.fetching[wantID]
	}
	cur, ok := p.cur()
	if !ok {
		return false
	}
	return p.fetching[previewID{key: session.Key(cur), query: p.previewQuery()}]
}

func (p *picker) kickLivePreviewRefresh() {
	if p.loading || p.previewReady == nil || p.mx == nil {
		return
	}
	var cur session.Session
	var key, query string
	if p.axqlResultsActive() {
		subj := p.currentPreviewSubject()
		target, wantID := p.axqlPreviewPlan(subj)
		if target != axqlPreviewSessionTranscript {
			return
		}
		cur, key, query = subj.session, wantID.key, wantID.query
	} else {
		var ok bool
		cur, ok = p.cur()
		if !ok {
			return
		}
		key, query = session.Key(cur), p.previewQuery()
	}
	if p.fetching[previewID{key: key, query: query}] {
		return
	}
	if cur.LivePane != "" && p.Meta[key].State == state.Live {
		now := time.Now()
		interval := livePreviewIdleEvery
		if p.Meta[key].Activity == state.Working {
			interval = livePreviewWorkEvery
		}
		if p.lastLivePreviewKey == key && !p.lastLivePreviewAt.IsZero() && now.Sub(p.lastLivePreviewAt) < interval {
			return
		}
		p.lastLivePreviewKey = key
		p.lastLivePreviewAt = now
		// A timer tick is not a new inventory observation.
		p.kickPreviewFetch(cur, query, nil)
		return
	}
	if cur.File != "" && cur.Host == "" && p.Meta[key].State == state.Live {
		if cached, ok := p.previewCache[previewID{key: key, query: query}]; ok && !cached.rev.same(cur) {
			p.kickPreviewFetch(cur, query, nil)
		}
	}
}

func (p *picker) loadingPreview(s session.Session, query string) {
	p.shownPreview = previewID{}
	p.previewStick = query == ""
	label := "loading preview"
	if query != "" {
		label = "loading search preview"
	}
	if s.Host != "" && p.RemotePreview != nil {
		label += " from " + s.Host
	}
	p.preview, p.matchLines = []string{"", "  " + label + " …"}, nil
	p.previewTop = 0
}

func (p *picker) buildPreview() {
	p.previewDirty = false
	if p.axqlResultsActive() {
		p.buildAXQLPreview()
		return
	}
	p.clearAXQLPreviewState()
	s, ok := p.cur()
	if !ok {
		p.clearPreview()
		return
	}
	key, query := session.Key(s), p.previewQuery()
	if key != p.previewKey {
		p.previewStick = true
		p.previewLeft, p.previewTop, p.previewKey = 0, 0, key
	}
	if cached, ok := p.previewCache[previewID{key, query}]; ok && cached.rev.belongs(p.View, s) {
		p.touchPreviewLRU(cached.previewID)
		p.usePreview(cached)
		if !cached.rev.same(s) {
			p.kickPreviewFetch(s, query, nil)
		}
		return
	}
	if p.previewReady == nil {
		result := previewLines(p.View, p.mx, nil, s, query)
		if !(result.unavailable && s.Host != "") {
			p.cachePreview(result)
		}
		p.usePreview(result)
		return
	}
	p.loadingPreview(s, query)
	p.kickPreviewFetch(s, query, nil)
}

func (p *picker) kickPreviewFetch(s session.Session, query string, inventory *mux.Inventory) {
	id := previewID{session.Key(s), query}
	if p.fetching[id] || p.previewReady == nil || query != "" && p.contentInFlight {
		return
	}
	if p.fetching == nil {
		p.fetching = map[previewID]bool{}
	}
	p.fetching[id] = true
	if query != "" {
		p.contentInFlight = true
	}
	v, mx, ready, done := p.View, p.mx, p.previewReady, p.done
	source := previewSource(v, s)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				axlog.Printf("preview panic: %v", r)
				select {
				case ready <- previewResult{previewID: id, rev: previewRevision{file: s.File, identity: source}, lines: []string{"Preview unavailable"}, unavailable: true}:
				case <-done:
				}
			}
		}()
		result := loadPreview(v, mx, inventory, s, query, source)
		select {
		case ready <- result:
		case <-done:
		}
	}()
}

func previewLines(v View, mx mux.Multiplexer, inventory *mux.Inventory, s session.Session, query string) previewResult {
	return loadPreview(v, mx, inventory, s, query, previewSource(v, s))
}

func loadPreview(v View, mx mux.Multiplexer, inventory *mux.Inventory, s session.Session, query string, source previewIdentity) previewResult {
	result := previewResult{previewID: previewID{session.Key(s), query}, rev: previewRevisionFor(s)}
	result.rev.identity = source
	if s.Host != "" {
		if v.RemotePreview == nil {
			result.unavailable = true
			result.lines = []string{"Preview unavailable from " + s.Host}
			return result
		}
		lines, markedUnavailable := unwrapUnavailablePreview(v.RemotePreview(s))
		result.lines = lines
		if markedUnavailable || len(lines) == 0 || (len(lines) == 1 && strings.TrimSpace(lines[0]) == "") {
			result.unavailable = true
		}
	} else {
		body, err := service.ReadLocalPreview(v.Config, mx, inventory, s, result.rev.identity.target, query != "")
		if err != nil {
			result.unavailable = true
			label := "transcript"
			if s.NonAgent {
				label = "pane preview"
			} else if s.LivePane != "" {
				label = "Session preview"
			}
			result.lines = []string{"Cannot read " + label + ": " + err.Error()}
			return result
		}
		switch body.Kind {
		case service.PreviewScreen:
			result.lines = strings.Split(view.ScreenText(body.Text), "\n")
		case service.PreviewText:
			if query != "" {
				result.lines = strings.Split(body.Text, "\n")
				if body.Truncated {
					result.lines = append(result.lines, "… (transcript truncated at 8 MiB)")
				}
			} else {
				result.lines = strings.Split(view.PreviewText(body.Text, body.Truncated), "\n")
			}
		case service.PreviewTurns:
			if len(body.Turns) == 0 && s.LivePane == "" {
				result.unavailable = true
			}
			result.lines = strings.Split(view.Preview(v.Models, s, body.Turns), "\n")
		}
	}
	for i, line := range result.lines {
		line = expandTabs(line)
		result.lines[i] = line
		if query != "" {
			var hit bool
			result.lines[i], hit = view.HighlightMatch(line, query)
			if hit {
				result.matches = append(result.matches, i)
			}
		}
	}
	return result
}

func previewSource(v View, s session.Session) previewIdentity {
	id := previewIdentity{pane: s.LivePane, owner: s.ArchiveOwner, run: s.ManagedRunID, db: s.Database, nonAgent: s.NonAgent}
	if s.LivePane != "" {
		id.target = v.Meta[session.Key(s)].LocationKey
	}
	if s.Host != "" {
		for _, h := range v.Config.Hosts {
			if h.Name == s.Host {
				id.peer = h
				break
			}
		}
	}
	return id
}

func (r previewRevision) belongs(v View, s session.Session) bool {
	return r.file == s.File && r.identity == previewSource(v, s)
}

func previewRevisionFor(s session.Session) previewRevision {
	mtime, ok := service.PreviewModTime(s)
	if !ok && s.Host == "" && s.File == "" && s.Database != "" && s.LivePane == "" && !s.NonAgent {
		if st, err := os.Stat(s.Database); err == nil {
			mtime, ok = st.ModTime(), true
		}
	}
	return previewRevision{file: s.File, last: s.Last, mtime: mtime, mtimeOK: ok}
}

func (r previewRevision) same(s session.Session) bool {
	if r.file != s.File || !r.last.Equal(s.Last) {
		return false
	}
	other := previewRevisionFor(s)
	return r.mtimeOK == other.mtimeOK && (!r.mtimeOK || r.mtime.Equal(other.mtime))
}

func expandTabs(s string) string { return strings.ReplaceAll(s, "\t", "    ") }

func (p *picker) stepMatch(d int) {
	if len(p.matchLines) == 0 {
		return
	}
	p.matchIdx = clamp(p.matchIdx+d, 0, len(p.matchLines)-1)
	p.previewTop = max(p.matchLines[p.matchIdx]-2, 0)
	p.previewStick = false
}

func (p *picker) previewViewH() int {
	if p.sc == nil {
		return 24
	}
	rect := p.geometry().preview
	return max(rect.h-len(p.previewFooter(rect)), 0)
}

func (p *picker) previewMaxTop() int {
	return max(len(p.preview)-p.previewViewH(), 0)
}

func (p *picker) placePreview() {
	p.placePreviewFor(p.previewViewH())
}

func (p *picker) placePreviewFor(viewH int) {
	maxTop := max(len(p.preview)-viewH, 0)
	if p.previewStick {
		p.previewTop = maxTop
		return
	}
	p.previewTop = clamp(p.previewTop, 0, maxTop)
}

func (p *picker) scrollPreview(d int) {
	maxTop := p.previewMaxTop()
	p.previewTop = clamp(p.previewTop+d, 0, maxTop)
	p.previewStick = p.previewTop >= maxTop
}
