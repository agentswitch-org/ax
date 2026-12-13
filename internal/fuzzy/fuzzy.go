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
	query      []rune
	queryBytes []byte
	ascii      [128][]int
	other      map[rune][]int
	cells      []matchCell
	fold       bool
	asciiQuery bool
}

func Compile(query string) Pattern {
	q := []rune(query)
	p := Pattern{
		query:      q,
		cells:      make([]matchCell, len(q)),
		fold:       !strings.ContainsFunc(query, unicode.IsUpper),
		asciiQuery: true,
	}
	for i, r := range q {
		if p.fold {
			r = unicode.ToLower(r)
		}
		p.query[i] = r
		if r < 128 {
			p.ascii[r] = append(p.ascii[r], i)
		} else {
			p.asciiQuery = false
			if p.other == nil {
				p.other = map[rune][]int{}
			}
			p.other[r] = append(p.other[r], i)
		}
	}
	if p.asciiQuery && len(q) > 0 {
		p.queryBytes = make([]byte, len(q))
		for i, r := range p.query {
			p.queryBytes[i] = byte(r)
		}
	}
	return p
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func (p *Pattern) Matches(text string) bool {
	if len(p.query) == 0 {
		return true
	}
	if p.asciiQuery {
		qb := p.queryBytes
		qi := 0
		q0 := qb[0]
		if p.fold {
			for i := 0; i < len(text); i++ {
				b := text[i]
				if b >= utf8.RuneSelf {
					return p.matchesUnicode(text[i:], qi)
				}
				if b >= 'A' && b <= 'Z' {
					b += 'a' - 'A'
				}
				if b == q0 {
					qi++
					if qi == len(qb) {
						return true
					}
					q0 = qb[qi]
				}
			}
		} else {
			for i := 0; i < len(text); i++ {
				b := text[i]
				if b >= utf8.RuneSelf {
					return p.matchesUnicode(text[i:], qi)
				}
				if b == q0 {
					qi++
					if qi == len(qb) {
						return true
					}
					q0 = qb[qi]
				}
			}
		}
		return false
	}
	return p.matchesUnicode(text, 0)
}

func (p *Pattern) matchesUnicode(text string, qi int) bool {
	query := p.query[qi:]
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

func (p *Pattern) matchASCII(text string) (firstIdx int, matched bool, ascii bool) {
	qb := p.queryBytes
	if len(qb) == 0 {
		return 0, true, isASCII(text)
	}
	qi := 0
	q0 := qb[0]
	firstIdx = -1
	if p.fold {
		for i := 0; i < len(text); i++ {
			b := text[i]
			if b >= utf8.RuneSelf {
				return 0, p.matchesUnicode(text[i:], qi), false
			}
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if b == q0 {
				if qi == 0 {
					firstIdx = i
				}
				qi++
				if qi == len(qb) {
					return firstIdx, true, isASCII(text[i+1:])
				}
				q0 = qb[qi]
			}
		}
	} else {
		for i := 0; i < len(text); i++ {
			b := text[i]
			if b >= utf8.RuneSelf {
				return 0, p.matchesUnicode(text[i:], qi), false
			}
			if b == q0 {
				if qi == 0 {
					firstIdx = i
				}
				qi++
				if qi == len(qb) {
					return firstIdx, true, isASCII(text[i+1:])
				}
				q0 = qb[qi]
			}
		}
	}
	return 0, false, true
}

func (p *Pattern) score(text string) float64 {
	if len(p.cells) == 0 {
		return scoreMin
	}
	if p.asciiQuery {
		firstIdx, ok, ascii := p.matchASCII(text)
		if !ok {
			return scoreMin
		}
		if ascii {
			if len(text) == len(p.cells) {
				return math.Inf(1)
			}
			return p.scoreASCII(text, firstIdx)
		}
	} else if !p.Matches(text) {
		return scoreMin
	}
	return p.scoreUnicode(text)
}

func (p *Pattern) scoreASCII(text string, firstIdx int) float64 {
	cells := p.cells
	for i := range cells {
		cells[i] = matchCell{best: scoreMin, last: scoreMin, at: -1}
	}
	best, length := scoreMin, len(text)
	lastCell := len(cells) - 1
	prev := byte('/')
	if firstIdx > 0 {
		prev = text[firstIdx-1]
	}
	reached := -1
	if p.fold {
		for j := firstIdx; j < length; j++ {
			raw := text[j]
			b := raw
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			positions := p.ascii[b]
			if len(positions) == 0 {
				prev = raw
				continue
			}
			bonus := charBonusASCII(prev, raw)
			prev = raw
			jf := float64(j)
			for k := len(positions) - 1; k >= 0; k-- {
				i := positions[k]
				if i > reached+1 {
					continue
				}
				var value float64
				if i == 0 {
					value = jf*scoreGapLeading + bonus
				} else {
					prior := cells[i-1]
					value = prior.best + float64(j-1)*scoreGapInner + bonus
					if prior.at == j-1 {
						if c := prior.last + scoreMatchConsecutive; c > value {
							value = c
						}
					}
				}
				nb := value - jf*scoreGapInner
				if nb > cells[i].best {
					cells[i].best = nb
				}
				cells[i].last = value
				cells[i].at = j
				if i > reached {
					reached = i
				}
				if i == lastCell {
					if total := value + float64(length-j-1)*scoreGapTrailing; total > best {
						best = total
					}
				}
			}
		}
	} else {
		for j := firstIdx; j < length; j++ {
			raw := text[j]
			positions := p.ascii[raw]
			if len(positions) == 0 {
				prev = raw
				continue
			}
			bonus := charBonusASCII(prev, raw)
			prev = raw
			jf := float64(j)
			for k := len(positions) - 1; k >= 0; k-- {
				i := positions[k]
				if i > reached+1 {
					continue
				}
				var value float64
				if i == 0 {
					value = jf*scoreGapLeading + bonus
				} else {
					prior := cells[i-1]
					value = prior.best + float64(j-1)*scoreGapInner + bonus
					if prior.at == j-1 {
						if c := prior.last + scoreMatchConsecutive; c > value {
							value = c
						}
					}
				}
				nb := value - jf*scoreGapInner
				if nb > cells[i].best {
					cells[i].best = nb
				}
				cells[i].last = value
				cells[i].at = j
				if i > reached {
					reached = i
				}
				if i == lastCell {
					if total := value + float64(length-j-1)*scoreGapTrailing; total > best {
						best = total
					}
				}
			}
		}
	}
	return best
}

func (p *Pattern) scoreUnicode(text string) float64 {
	cells := p.cells
	for i := range cells {
		cells[i] = matchCell{best: scoreMin, last: scoreMin, at: -1}
	}
	length := utf8.RuneCountInString(text)
	if length == len(cells) {
		return math.Inf(1)
	}
	best := scoreMin
	lastCell := len(cells) - 1
	previous, j, reached := '/', 0, -1
	for _, raw := range text {
		r := raw
		if p.fold {
			if r >= 'A' && r <= 'Z' {
				r += 'a' - 'A'
			} else if r >= utf8.RuneSelf {
				r = unicode.ToLower(r)
			}
		}
		var positions []int
		if r < 128 {
			positions = p.ascii[r]
		} else if p.other != nil {
			positions = p.other[r]
		}
		if len(positions) == 0 {
			previous = raw
			j++
			continue
		}
		bonus := charBonus(previous, raw)
		previous = raw
		jf := float64(j)
		for k := len(positions) - 1; k >= 0; k-- {
			i := positions[k]
			if i > reached+1 {
				continue
			}
			var value float64
			if i == 0 {
				value = jf*scoreGapLeading + bonus
			} else {
				prior := cells[i-1]
				value = prior.best + float64(j-1)*scoreGapInner + bonus
				if prior.at == j-1 {
					if c := prior.last + scoreMatchConsecutive; c > value {
						value = c
					}
				}
			}
			nb := value - jf*scoreGapInner
			if nb > cells[i].best {
				cells[i].best = nb
			}
			cells[i].last = value
			cells[i].at = j
			if i > reached {
				reached = i
			}
			if i == lastCell {
				if total := value + float64(length-j-1)*scoreGapTrailing; total > best {
					best = total
				}
			}
		}
		j++
	}
	return best
}

func charBonusASCII(prev, cur byte) float64 {
	switch prev {
	case '/':
		return scoreMatchSlash
	case '-', '_', ' ':
		return scoreMatchWord
	case '.':
		return scoreMatchDot
	}
	if prev >= 'a' && prev <= 'z' && cur >= 'A' && cur <= 'Z' {
		return scoreMatchCapital
	}
	return 0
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
