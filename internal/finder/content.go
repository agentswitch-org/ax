package finder

import (
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/search"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

const (
	localSearch = iota
	remoteSearch
)

type searchResult struct {
	source int
	query  string
	hits   map[string]bool
}

type contentSearch struct {
	query           string
	hits            map[string]bool
	timer           *time.Timer
	inFlight, again bool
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
		fetch = func(query string) map[string]bool { return findContent(cfg, all, searcher, done, query) }
	}
	go func() {
		ready <- searchResult{source: source, query: q, hits: fetch(q)}
	}()
}

func findContent(cfg config.Config, all []session.Session, searcher search.Searcher, done <-chan struct{}, query string) map[string]bool {
	hits := make(map[string]bool)
	for chunk := range slices.Chunk(all, 64) {
		select {
		case <-done:
			return nil
		default:
		}
		files, keys := make([]string, 0, len(chunk)), make([]string, 0, len(chunk))
		for _, s := range chunk {
			if s.Host == "" {
				if f := view.TextFile(cfg, s); f != "" {
					files = append(files, f)
					keys = append(keys, session.Key(s))
				}
			}
		}
		if len(files) > 0 {
			matches := searcher.Matches(query, files, 1)
			for i, f := range files {
				if len(matches[f]) > 0 {
					hits[keys[i]] = true
				}
			}
		}
	}
	return hits
}

func (p *picker) applySearchResult(result searchResult) {
	s := &p.searches[result.source]
	s.inFlight = false
	current := p.contentMode() && result.query == strings.TrimSpace(p.query)
	if current {
		s.hits, s.query = result.hits, result.query
		p.recompute()
	}
	if !current || s.again {
		p.kickSearch(result.source)
	}
}
