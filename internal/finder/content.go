package finder

import (
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/service"
)

const (
	localSearch = iota
	remoteSearch
)

type searchResult struct {
	generation uint64
	source     int
	query      string
	hits       map[string]bool
}

type contentSearch struct {
	generation      uint64
	peers           []config.Host
	query           string
	hits            map[string]bool
	timer           *time.Timer
	inFlight, again bool
}

func (p *picker) resetContentSearch() {
	for i := range p.searches {
		s := &p.searches[i]
		s.generation++
		if s.timer != nil {
			s.timer.Stop()
		}
		s.hits, s.query, s.again = nil, "", false
	}
}

func (p *picker) contentMode() bool {
	return p.mode == mContent || (p.mode == mNormal && p.committed == mContent)
}

func (p *picker) armSearch(source int) {
	if p.contentMode() && p.searches[source].timer != nil {
		p.searches[source].timer.Reset([2]time.Duration{120 * time.Millisecond, 300 * time.Millisecond}[source])
	}
}

func (p *picker) kickSearch(source int) {
	if !p.contentMode() || strings.TrimSpace(p.query) == "" || p.searchReady == nil || source == remoteSearch && p.RemoteSearch == nil {
		return
	}
	s := &p.searches[source]
	if s.inFlight {
		s.again = true
		return
	}
	s.inFlight, s.again = true, false
	q, fetch, ready, done := strings.TrimSpace(p.query), p.RemoteSearch, p.searchReady, p.done
	if source == localSearch {
		all, cfg, searcher := slices.Clone(p.Sessions), p.Config, p.searcher
		fetch = func(query string) map[string]bool {
			hits := make(map[string]bool)
			opts := service.TranscriptSearch{PerFile: 1, Matcher: searcher, Done: done}
			for match := range service.SearchTranscripts(cfg, all, query, opts) {
				hits[match.Row.ID] = true
			}
			return hits
		}
	} else {
		s.peers = p.Config.Hosts
	}
	generation := s.generation
	go func() {
		result := searchResult{generation: generation, source: source, query: q, hits: fetch(q)}
		select {
		case ready <- result:
		case <-done:
		}
	}()
}

// The same host/key may now name an unrelated Session. Invalidate completed
// matches as well as in-flight searches when the picker replaces its roster.
func (p *picker) invalidatePeerSearch() bool {
	s := &p.searches[remoteSearch]
	if !p.contentMode() || !s.inFlight && s.query == "" || slices.Equal(s.peers, p.Config.Hosts) {
		return false
	}
	s.peers = p.Config.Hosts
	s.generation++
	s.hits, s.query = nil, ""
	p.armSearch(remoteSearch)
	return true
}

func (p *picker) applySearchResult(result searchResult) {
	s := &p.searches[result.source]
	s.inFlight = false
	current := result.generation == s.generation && p.contentMode() && result.query == strings.TrimSpace(p.query)
	if current {
		s.hits, s.query = result.hits, result.query
		p.recompute()
	}
	if !current || s.again {
		p.kickSearch(result.source)
	}
}
