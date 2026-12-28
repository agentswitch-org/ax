package service

import (
	"bufio"
	"iter"
	"os"
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/search"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/textcache"
)

type TranscriptSearch struct {
	PerFile int
	Raw     bool // report original file line numbers rather than visible text lines
	Done    <-chan struct{}
	Matcher search.Searcher
}

type TranscriptMatch struct {
	Row   *session.Session
	File  string
	Lines []int
}

func transcriptTextFile(cfg config.Config, row session.Session) string {
	if row.File == "" {
		return ""
	}
	format := row.Format
	if format == "" {
		if h, ok := lookupHarness(cfg.Harnesses, row.Harness); ok {
			format = h.Format
		}
	}
	if format == "" || format == "opencode" {
		return row.File
	}
	return textcache.Ensure(format, row.File)
}

// SearchTranscripts scans an immutable catalog in bounded batches. It never
// indexes Sessions, searches a peer's path locally, or reads a terminal.
func SearchTranscripts(cfg config.Config, rows []session.Session, query string, opts TranscriptSearch) iter.Seq[TranscriptMatch] {
	return func(yield func(TranscriptMatch) bool) {
		if strings.TrimSpace(query) == "" {
			return
		}
		matcher := opts.Matcher
		if matcher == nil {
			matcher = search.New(cfg)
		}
		const batch = 64
		files := make([]string, 0, min(batch, len(rows)))
		var indices [batch]int
		for chunk := range slices.Chunk(rows, batch) {
			files = files[:0]
			for i := range chunk {
				select {
				case <-opts.Done:
					return
				default:
				}
				r := &chunk[i]
				if r.Host != "" || r.NonAgent || r.LivePane != "" || r.File == "" || !validPeerSessionID(r.ID) || adopt.IsNativeID(r.ID) || adopt.IsNonAgentID(r.ID) {
					continue
				}
				file := r.File
				if !opts.Raw {
					file = transcriptTextFile(cfg, *r)
				}
				if file != "" {
					indices[len(files)] = i
					files = append(files, file)
				}
			}
			if len(files) == 0 {
				continue
			}
			matches := matcher.Matches(query, files, opts.PerFile)
			for i, f := range files {
				if lines := matches[f]; len(lines) > 0 && !yield(TranscriptMatch{Row: &chunk[indices[i]], File: f, Lines: lines}) {
					return
				}
			}
		}
	}
}

// ReadSnippetLines preserves hit order even when the requested lines are not sorted.
func ReadSnippetLines(file string, lines []int, limit int) []string {
	if len(lines) == 0 || limit <= 0 {
		return nil
	}
	wanted := make(map[int]string, len(lines))
	maxLine := 0
	for _, n := range lines {
		if n >= 1 {
			wanted[n] = ""
			maxLine = max(maxLine, n)
		}
	}
	if maxLine == 0 {
		return nil
	}
	f, err := os.Open(file)
	if err != nil {
		return nil
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 32*1024)
	for lineNo := 1; lineNo <= maxLine; lineNo++ {
		text, err := r.ReadString('\n')
		if _, need := wanted[lineNo]; need {
			wanted[lineNo] = strings.TrimSpace(text)
		}
		if err != nil {
			break
		}
	}
	out := make([]string, 0, min(limit, len(lines)))
	for _, n := range lines {
		if s := wanted[n]; s != "" {
			out = append(out, s)
			if len(out) >= limit {
				break
			}
		}
	}
	return out
}
