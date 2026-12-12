package finder

import (
	"fmt"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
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
}

func (p *picker) cachePreview(result previewResult) {
	if p.previewCache == nil {
		p.previewCache = make(map[previewID]previewResult)
	}
	p.previewCache[result.previewID] = result
	bytes := 0
	for _, cached := range p.previewCache {
		for _, line := range cached.lines {
			bytes += len(line)
		}
	}
	for id, cached := range p.previewCache {
		if len(p.previewCache) <= maxCachedPreviews && bytes <= maxPreviewCacheBytes {
			break
		}
		if id == result.previewID {
			continue
		}
		for _, line := range cached.lines {
			bytes -= len(line)
		}
		delete(p.previewCache, id)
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
	}
	p.cachePreview(result)
	if cur, ok := p.cur(); ok && session.Key(cur) == result.key && p.previewQuery() == result.query {
		p.usePreview(result)
	}
}

func (p *picker) markPreviewDirty() {
	p.previewDirty = true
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

func (p *picker) loadingPreview(s session.Session, query string) {
	p.shownPreview = previewID{}
	p.previewStick = query == ""
	label := "  loading preview"
	if query != "" {
		label = "  loading search preview"
	}
	if s.Host != "" && p.RemotePreview != nil {
		label += " from " + s.Host
	}
	p.preview, p.matchLines = []string{"", label + " …"}, nil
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
	case s.LivePane != "":
		screen, err := adopt.ReadNativeScreen(mx, inventory, s.ID, v.Config.HarnessNames())
		if err != nil {
			screen = "Cannot read Session preview: " + err.Error()
		}
		screen = strings.Map(func(r rune) rune {
			if r != '\n' && r != '\t' && unicode.IsControl(r) {
				return -1
			}
			return r
		}, view.StripANSI(screen))
		screen = strings.TrimRight(screen, " \t\n")
		if screen == "" {
			screen = "No terminal output"
		}
		result.lines = strings.Split(screen, "\n")
	case s.Host != "" && v.RemotePreview != nil:
		result.lines = v.RemotePreview(s)
	case query != "":
		data, err := os.ReadFile(view.TextFile(v.Config, s))
		if err != nil {
			result.lines, result.rev = []string{fmt.Sprintf("Cannot read transcript: %v", err)}, previewRevision{}
			return result
		}
		result.lines = strings.Split(string(data), "\n")
	default:
		result.lines = strings.Split(view.Preview(v.Config, v.Models, s), "\n")
	}
	lowerQuery := strings.ToLower(query)
	for i, line := range result.lines {
		line = expandTabs(line)
		result.lines[i] = line
		if query != "" {
			result.lines[i] = view.Highlight(line, query)
			if strings.Contains(strings.ToLower(line), lowerQuery) {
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
	other := previewRevisionFor(s)
	return r.file == other.file && r.last.Equal(other.last) && r.mtimeOK == other.mtimeOK && (!r.mtimeOK || r.mtime.Equal(other.mtime))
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
	return max(p.previewHeight()-1, 0)
}

func (p *picker) previewMaxTop() int {
	return max(len(p.preview)-p.previewViewH(), 0)
}

func (p *picker) placePreview() {
	maxTop := p.previewMaxTop()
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
