package finder

import (
	"container/list"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

const maxCachedPreviews = 32
const maxPreviewCacheBytes = 8 << 20

type previewID struct{ key, query string }
type previewRevision struct {
	file        string
	last, mtime time.Time
	mtimeOK     bool
}
type previewResult struct {
	previewID
	rev     previewRevision
	lines   []string
	matches []int
	bytes   int
}

func previewBytes(lines []string) int {
	n := 0
	for _, line := range lines {
		n += len(line)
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
			b := previewBytes(existing.lines)
			existing.bytes = b
			p.previewCache[id] = existing
			p.previewCacheBytes += b
			p.previewElems[id] = p.previewLRU.PushBack(id)
		}
	}
	result.bytes = previewBytes(result.lines)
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
	p.matchIdx = clamp(p.matchIdx, 0, max(len(p.matchLines)-1, 0))
	p.previewKey = result.key
	p.placePreview()
}

func (p *picker) applyPreview(result previewResult) {
	delete(p.fetching, result.previewID)
	if result.query != "" {
		p.contentInFlight = false
		p.previewDirty = true
		p.previewReset = true
	}
	p.cachePreview(result)
	if cur, ok := p.cur(); ok && session.Key(cur) == result.key && p.previewQuery() == result.query {
		p.usePreview(result)
	}
}

func (p *picker) markPreviewDirty() {
	p.previewDirty = true
	p.previewReset = true
	s, ok := p.cur()
	if !ok {
		p.clearPreview()
		return
	}
	key, query := session.Key(s), p.previewQuery()
	if p.previewKey == "" || key == p.previewKey {
		return
	}
	p.previewLeft, p.previewTop, p.previewKey = 0, 0, key
	if cached, ok := p.previewCache[previewID{key, query}]; ok {
		p.touchPreviewLRU(cached.previewID)
		p.usePreview(cached)
		return
	}
	p.loadingPreview(s, query)
}

func (p *picker) clearPreview() {
	p.preview, p.matchLines = nil, nil
	p.previewTop, p.previewLeft, p.previewKey = 0, 0, ""
	p.shownPreview = previewID{}
}

func (p *picker) isPreviewLoading() bool {
	if p.shownPreview != (previewID{}) || len(p.fetching) == 0 {
		return false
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
	cur, ok := p.cur()
	if !ok {
		return
	}
	key, query := session.Key(cur), p.previewQuery()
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
		var inv *mux.Inventory
		if p.Inventory != nil && p.InventoryErr == nil {
			inv = p.Inventory
		}
		p.kickPreviewFetch(cur, query, inv)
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
	if cached, ok := p.previewCache[previewID{key, query}]; ok {
		p.touchPreviewLRU(cached.previewID)
		p.usePreview(cached)
		if !cached.rev.same(s) {
			p.kickPreviewFetch(s, query, nil)
		}
		return
	}
	if p.previewReady == nil {
		result := previewLines(p.View, p.mx, nil, s, query)
		p.cachePreview(result)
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
	go func() {
		defer func() {
			if r := recover(); r != nil {
				axlog.Printf("preview panic: %v", r)
				select {
				case ready <- previewResult{previewID: id, lines: []string{"Preview unavailable"}}:
				case <-done:
				}
			}
		}()
		result := previewLines(v, mx, inventory, s, query)
		select {
		case ready <- result:
		case <-done:
		}
	}()
}

func previewLines(v View, mx mux.Multiplexer, inventory *mux.Inventory, s session.Session, query string) previewResult {
	result := previewResult{previewID: previewID{session.Key(s), query}, rev: previewRevisionFor(s)}
	switch {
	case s.NonAgent:
		_, screen, err := adopt.ReadNonAgentScreen(mx, inventory, s.ID, v.Config.HarnessNames())
		if err != nil {
			screen = "Cannot read pane preview: " + err.Error()
		}
		result.lines = strings.Split(view.ScreenText(screen), "\n")
	case s.LivePane != "":
		_, screen, err := adopt.ReadNativeScreen(mx, inventory, s.ID, v.Config.HarnessNames())
		if err != nil {
			screen = "Cannot read Session preview: " + err.Error()
		}
		result.lines = strings.Split(view.ScreenText(screen), "\n")
	case s.Host != "" && v.RemotePreview != nil:
		result.lines = v.RemotePreview(s)
	case query != "":
		f, err := os.Open(view.TextFile(v.Config, s))
		if err != nil {
			result.lines, result.rev = []string{fmt.Sprintf("Cannot read transcript: %v", err)}, previewRevision{}
			return result
		}
		data, err := io.ReadAll(io.LimitReader(f, maxPreviewCacheBytes+1))
		_ = f.Close()
		if err != nil {
			result.lines, result.rev = []string{fmt.Sprintf("Cannot read transcript: %v", err)}, previewRevision{}
			return result
		}
		truncated := len(data) > maxPreviewCacheBytes
		if truncated {
			data = data[:maxPreviewCacheBytes]
		}
		result.lines = strings.Split(string(data), "\n")
		if truncated {
			result.lines = append(result.lines, "… (transcript truncated at 8 MiB)")
		}
	default:
		result.lines = strings.Split(view.Preview(v.Config, v.Models, s), "\n")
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

func previewRevisionFor(s session.Session) previewRevision {
	rev := previewRevision{file: s.File, last: s.Last}
	if s.File != "" && s.Host == "" {
		if st, err := os.Stat(s.File); err == nil {
			rev.mtime, rev.mtimeOK = st.ModTime(), true
		}
	}
	return rev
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
