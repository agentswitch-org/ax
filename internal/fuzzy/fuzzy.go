package fuzzy

import (
	"cmp"
	"math"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	scoreGapLeading       = -0.005
	scoreGapTrailing      = -0.005
	scoreGapInner         = -0.01
	scoreMatchConsecutive = 1.0
	scoreMatchSlash       = 0.9
	scoreMatchWord        = 0.8
	scoreMatchCapital     = 0.7
	scoreMatchDot         = 0.6
)

var scoreMin = math.Inf(-1)

func Rank[T any](query string, items []T, limit int, text func(int) string) []T {
	if limit <= 0 {
		limit = len(items)
	}
	if query == "" {
		return items[:min(len(items), limit)]
	}
	pattern := Compile(query)
	type scored struct {
		idx   int
		score float64
	}
	var hits []scored
	for i := range items {
		if value := pattern.score(text(i)); value > scoreMin {
			hits = append(hits, scored{i, value})
		}
	}
	slices.SortStableFunc(hits, func(a, b scored) int { return cmp.Compare(b.score, a.score) })
	out := make([]T, min(len(hits), limit))
	for i := range out {
		out[i] = items[hits[i].idx]
	}
	return out
}

type matchCell struct {
	best, last float64
	at         int
}

type Pattern struct {
	query []rune
	ascii [128][]int
	other map[rune][]int
	cells []matchCell
	fold  bool
}

func Compile(query string) Pattern {
	q := []rune(query)
	p := Pattern{query: q, cells: make([]matchCell, len(q)), fold: !strings.ContainsFunc(query, unicode.IsUpper)}
	for i, r := range q {
		if p.fold {
			r = unicode.ToLower(r)
		}
		p.query[i] = r
		if r < 128 {
			p.ascii[r] = append(p.ascii[r], i)
		} else {
			if p.other == nil {
				p.other = map[rune][]int{}
			}
			p.other[r] = append(p.other[r], i)
		}
	}
	return p
}

func (p *Pattern) Matches(text string) bool {
	query := p.query
	for _, r := range text {
		if len(query) == 0 {
			break
		}
		if p.fold {
			r = unicode.ToLower(r)
		}
		if r == query[0] {
			query = query[1:]
		}
	}
	return len(query) == 0
}

func (p *Pattern) score(text string) float64 {
	if !p.Matches(text) {
		return scoreMin
	}
	for i := range p.cells {
		p.cells[i] = matchCell{best: scoreMin, last: scoreMin, at: -1}
	}
	best, length := scoreMin, utf8.RuneCountInString(text)
	previous, j := '/', 0
	for _, r := range text {
		bonus := charBonus(previous, r)
		previous = r
		if p.fold {
			r = unicode.ToLower(r)
		}
		positions := p.other[r]
		if r < 128 {
			positions = p.ascii[r]
		}
		for k := len(positions) - 1; k >= 0; k-- {
			i := positions[k]
			value := float64(j)*scoreGapLeading + bonus
			if i > 0 {
				prior := p.cells[i-1]
				value = prior.best + float64(j-1)*scoreGapInner + bonus
				if prior.at == j-1 {
					value = math.Max(value, prior.last+scoreMatchConsecutive)
				}
			}
			p.cells[i] = matchCell{best: math.Max(p.cells[i].best, value-float64(j)*scoreGapInner), last: value, at: j}
			if i == len(p.cells)-1 {
				best = math.Max(best, value+float64(length-j-1)*scoreGapTrailing)
			}
		}
		j++
	}
	if best > scoreMin && length == len(p.cells) {
		return math.Inf(1)
	}
	return best
}

func charBonus(prev, cur rune) float64 {
	switch prev {
	case '/':
		return scoreMatchSlash
	case '-', '_', ' ':
		return scoreMatchWord
	case '.':
		return scoreMatchDot
	}
	if unicode.IsLower(prev) && unicode.IsUpper(cur) {
		return scoreMatchCapital
	}
	return 0
}
