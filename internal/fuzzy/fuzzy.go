package fuzzy

import (
	"cmp"
	"math"
	"math/bits"
	"slices"
	"strings"
	"sync"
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

var asciiPrevBonus = [256]float64{
	'/': scoreMatchSlash,
	'-': scoreMatchWord,
	'_': scoreMatchWord,
	' ': scoreMatchWord,
	'.': scoreMatchDot,
}

type scored struct {
	idx   int
	score float64
}

var scoredPool = sync.Pool{
	New: func() any { return new([]scored) },
}

func Rank[T any](query string, items []T, limit int, text func(int) string) []T {
	if limit <= 0 {
		limit = len(items)
	}
	if query == "" {
		return items[:min(len(items), limit)]
	}
	return RankAppend(nil, query, items, limit, text)
}

func RankAppend[T any](dst []T, query string, items []T, limit int, text func(int) string) []T {
	if limit <= 0 {
		limit = len(items)
	}
	if query == "" {
		return append(dst, items[:min(len(items), limit)]...)
	}
	pattern := Compile(query)
	var cells matchCells
	var hits []scored
	var pooled *[]scored
	for i := range items {
		if value := pattern.scoreWith(text(i), &cells); value > scoreMin {
			if pooled == nil {
				pooled = scoredPool.Get().(*[]scored)
				hits = (*pooled)[:0]
				if cap(hits) < 64 {
					hits = make([]scored, 0, min(len(items), 256))
				}
			}
			hits = append(hits, scored{i, value})
		}
	}
	if pooled == nil {
		if dst == nil {
			return make([]T, 0)
		}
		return dst
	}
	defer func() {
		if cap(hits) <= 1<<16 {
			*pooled = hits[:0]
			scoredPool.Put(pooled)
		}
	}()
	slices.SortStableFunc(hits, func(a, b scored) int { return cmp.Compare(b.score, a.score) })
	n := min(len(hits), limit)
	if dst == nil {
		dst = make([]T, 0, n)
	} else {
		dst = slices.Grow(dst, n)
	}
	for i := range n {
		dst = append(dst, items[hits[i].idx])
	}
	return dst
}

type matchCells struct {
	best [64]float64
	last [64]float64
	at   [64]int
}

type Pattern struct {
	rawQuery   string
	query      []rune
	queryBytes []byte
	asciiMask  [128]uint64
	otherMask  map[rune]uint64
	longPos    map[rune][]int
	fold       bool
	asciiQuery bool
	hasFoldIK  bool
}

func Compile(query string) Pattern {
	return compileWithFold(query, !strings.ContainsFunc(query, unicode.IsUpper))
}

func compileWithFold(query string, fold bool) Pattern {
	q := []rune(query)
	p := Pattern{rawQuery: query, query: q, fold: fold, asciiQuery: true}
	long := len(q) > 64
	for i, r := range q {
		if fold {
			r = unicode.ToLower(r)
		}
		p.query[i] = r
		if r < utf8.RuneSelf {
			if fold && (r == 'i' || r == 'k') {
				p.hasFoldIK = true
			}
			if !long {
				bit := uint64(1) << uint(i)
				p.asciiMask[r] |= bit
				if fold && r >= 'a' && r <= 'z' {
					p.asciiMask[r-'a'+'A'] |= bit
				}
			}
		} else {
			p.asciiQuery = false
			if !long {
				if p.otherMask == nil {
					p.otherMask = map[rune]uint64{}
				}
				p.otherMask[r] |= uint64(1) << uint(i)
			}
		}
		if long {
			if p.longPos == nil {
				p.longPos = map[rune][]int{}
			}
			p.longPos[r] = append(p.longPos[r], i)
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

func foldMask(b byte) byte {
	if b >= 'a' && b <= 'z' {
		return 0x20
	}
	return 0
}

func indexByteFold(s string, lower byte) int {
	if len(s) > 0 && (s[0]|foldMask(lower)) == lower {
		return 0
	}
	li := strings.IndexByte(s, lower)
	if li == 0 || lower < 'a' || lower > 'z' {
		return li
	}
	if li > 0 {
		s = s[:li]
	}
	if ui := strings.IndexByte(s, lower-'a'+'A'); ui >= 0 {
		return ui
	}
	return li
}

func extraBytesIn(s string) int {
	extra := 0
	for len(s) >= 8 {
		_ = s[7]
		w := uint64(s[0]) | uint64(s[1])<<8 | uint64(s[2])<<16 | uint64(s[3])<<24 |
			uint64(s[4])<<32 | uint64(s[5])<<40 | uint64(s[6])<<48 | uint64(s[7])<<56
		if w&0x8080808080808080 == 0 {
			s = s[8:]
			continue
		}
		i := 0
		for i < 8 {
			if s[i] < utf8.RuneSelf {
				i++
				continue
			}
			_, size := utf8.DecodeRuneInString(s[i:])
			extra += size - 1
			i += size
		}
		s = s[i:]
	}
	for i := 0; i < len(s); {
		if s[i] < utf8.RuneSelf {
			i++
			continue
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		extra += size - 1
		i += size
	}
	return extra
}

func (p *Pattern) Matches(text string) bool {
	if len(p.query) == 0 {
		return true
	}
	if p.asciiQuery {
		_, ok := p.scanASCII(text)
		return ok
	}
	return p.matchesUnicode(text)
}

func (p *Pattern) matchesUnicode(text string) bool {
	query := p.query
	for _, r := range text {
		if p.fold {
			r = unicode.ToLower(r)
		}
		if r == query[0] {
			query = query[1:]
			if len(query) == 0 {
				return true
			}
		}
	}
	return len(query) == 0
}

func findFoldIK(text string, i int, q0 byte) int {
	for ; i < len(text); i++ {
		b := text[i]
		if (b | 0x20) == q0 {
			return i
		}
		if b >= utf8.RuneSelf && (q0 == 'i' && b == 0xC4 && i+1 < len(text) && text[i+1] == 0xB0 ||
			q0 == 'k' && b == 0xE2 && i+2 < len(text) && text[i+1] == 0x84 && text[i+2] == 0xAA) {
			return i
		}
	}
	return -1
}

func (p *Pattern) scanASCII(text string) (firstByte int, matched bool) {
	qb := p.queryBytes
	if len(qb) == 0 {
		return 0, true
	}
	i := 0
	for qi, q0 := range qb {
		if !p.fold {
			off := strings.IndexByte(text[i:], q0)
			if off < 0 {
				return 0, false
			}
			i += off
		} else if p.hasFoldIK && (q0 == 'i' || q0 == 'k') {
			i = findFoldIK(text, i, q0)
			if i < 0 {
				return 0, false
			}
		} else {
			off := indexByteFold(text[i:], q0)
			if off < 0 {
				return 0, false
			}
			i += off
		}
		if qi == 0 {
			firstByte = i
		}
		if text[i] >= utf8.RuneSelf {
			_, size := utf8.DecodeRuneInString(text[i:])
			i += size
		} else {
			i++
		}
	}
	return firstByte, true
}

// scoreContiguousASCII uses an exact bound of the scoring function: any
// non-contiguous alignment loses at least (1.0 - 0.9) + 0.005 = 0.105 below
// the contiguous ceiling, so its score is <= C + 0.795. Thus whenever a
// contiguous match sits on a word/slash boundary (bonus >= 0.8), the global
// optimum is guaranteed to be a contiguous match with maximal boundary bonus.
func (p *Pattern) scoreContiguousASCII(text string, firstByte, firstExtra, totalExtra, length int) (float64, bool) {
	qb := p.queryBytes
	m := len(qb)
	limit := len(text) - m
	if firstByte > limit {
		return scoreMin, false
	}
	q0 := qb[0]
	foldFirst := p.fold && q0 >= 'a' && q0 <= 'z' && strings.IndexByte(text[firstByte:limit+1], q0-'a'+'A') >= 0
	bestBonus, best := 0.0, scoreMin
	extraPos, extraAcc := firstByte, firstExtra

	for k := firstByte; k <= limit; k++ {
		var off int
		if foldFirst {
			off = indexByteFold(text[k:limit+1], q0)
		} else {
			off = strings.IndexByte(text[k:limit+1], q0)
		}
		if off < 0 {
			break
		}
		k += off
		var bonus float64
		if k == 0 {
			bonus = scoreMatchSlash
		} else if bonus = asciiPrevBonus[text[k-1]]; bonus < scoreMatchWord || bonus < bestBonus {
			continue
		}
		if p.fold {
			j := 1
			for ; j < m && (text[k+j]|foldMask(qb[j])) == qb[j]; j++ {
			}
			if j < m {
				continue
			}
		} else if text[k:k+m] != p.rawQuery {
			continue
		}
		j := k
		if totalExtra > 0 {
			if k > extraPos {
				extraAcc += extraBytesIn(text[extraPos:k])
				extraPos = k
			}
			j = k - extraAcc
		}
		v := float64(j)*scoreGapLeading + bonus
		for range m - 1 {
			v += scoreMatchConsecutive
		}
		if total := v + float64(length-j-m)*scoreGapTrailing; bonus > bestBonus || total > best {
			bestBonus, best = bonus, total
		}
	}
	return best, bestBonus >= scoreMatchWord
}

func (p *Pattern) score(text string) float64 {
	var cells matchCells
	return p.scoreWith(text, &cells)
}

func (p *Pattern) scoreWith(text string, cells *matchCells) float64 {
	m := len(p.query)
	if m == 0 {
		return scoreMin
	}
	firstByte := 0
	if p.asciiQuery {
		var ok bool
		firstByte, ok = p.scanASCII(text)
		if !ok {
			return scoreMin
		}
	} else if !p.matchesUnicode(text) {
		return scoreMin
	}
	firstExtra := 0
	if firstByte > 0 {
		firstExtra = extraBytesIn(text[:firstByte])
	}
	totalExtra := firstExtra + extraBytesIn(text[firstByte:])
	length := len(text) - totalExtra
	if length == m {
		return math.Inf(1)
	}
	if p.asciiQuery && (!p.hasFoldIK || totalExtra == 0) {
		if score, ok := p.scoreContiguousASCII(text, firstByte, firstExtra, totalExtra, length); ok {
			return score
		}
	}
	if m > 64 {
		return p.scoreLong(text, length)
	}
	return p.scoreMask(text, firstByte, firstExtra, length, cells)
}

// scoreMaskASCII runs the hot ASCII DP segment as a leaf function (zero calls)
// so the compiler keeps loop state in registers without stack spills.
func scoreMaskASCII(text string, k, extraBytes, length, lastCell, reached int, availMask uint64, best float64, asciiMask *[128]uint64, cells *matchCells) (int, int, uint64, float64) {
	for ; k < len(text); k++ {
		raw := text[k]
		if raw >= utf8.RuneSelf {
			break
		}
		mask := asciiMask[raw] & availMask
		if mask == 0 {
			continue
		}
		var bonus float64
		if k == 0 {
			bonus = scoreMatchSlash
		} else if pb := text[k-1]; pb < utf8.RuneSelf {
			bonus = asciiPrevBonus[pb]
			if uint8(raw-'A') < 26 && uint8(pb-'a') < 26 {
				bonus = scoreMatchCapital
			}
		} else if uint8(raw-'A') < 26 {
			break
		}
		j := k - extraBytes
		jf := float64(j)
		jInner := float64(j-1) * scoreGapInner
		jSelfInner := jf * scoreGapInner
		for mask != 0 {
			i := 63 - bits.LeadingZeros64(mask)
			mask &^= 1 << uint(i)
			var value float64
			if i == 0 {
				value = jf*scoreGapLeading + bonus
			} else {
				pIdx := (i - 1) & 63
				value = cells.best[pIdx] + jInner + bonus
				if cells.at[pIdx] == j-1 {
					if c := cells.last[pIdx] + scoreMatchConsecutive; c > value {
						value = c
					}
				}
			}
			nb := value - jSelfInner
			cIdx := i & 63
			if i > reached {
				reached, availMask, cells.best[cIdx] = i, (availMask<<1)|1, nb
			} else if nb > cells.best[cIdx] {
				cells.best[cIdx] = nb
			}
			cells.last[cIdx], cells.at[cIdx] = value, j
			if i == lastCell {
				if total := value + float64(length-j-1)*scoreGapTrailing; total > best {
					best = total
				}
			}
		}
	}
	return k, reached, availMask, best
}

func stepCell(bestCell, lastCellVal []float64, atCell []int, i, j, lastCell, length int, bonus float64, reached int, best float64) (int, float64) {
	jf := float64(j)
	var value float64
	if i == 0 {
		value = jf*scoreGapLeading + bonus
	} else {
		value = bestCell[i-1] + float64(j-1)*scoreGapInner + bonus
		if atCell[i-1] == j-1 {
			if c := lastCellVal[i-1] + scoreMatchConsecutive; c > value {
				value = c
			}
		}
	}
	nb := value - jf*scoreGapInner
	if i > reached {
		reached = i
		bestCell[i] = nb
	} else if nb > bestCell[i] {
		bestCell[i] = nb
	}
	lastCellVal[i] = value
	atCell[i] = j
	if i == lastCell {
		if total := value + float64(length-j-1)*scoreGapTrailing; total > best {
			best = total
		}
	}
	return reached, best
}

func (p *Pattern) scoreMask(text string, firstByte, extraBytes, length int, cells *matchCells) float64 {
	lastCell := len(p.query) - 1
	best := scoreMin
	reached := -1
	availMask := uint64(1)
	asciiMask := &p.asciiMask
	k := firstByte

	for k < len(text) {
		k, reached, availMask, best = scoreMaskASCII(text, k, extraBytes, length, lastCell, reached, availMask, best, asciiMask, cells)
		if k >= len(text) {
			break
		}
		raw := text[k]
		var mask uint64
		var bonus float64
		j := k - extraBytes
		if raw < utf8.RuneSelf {
			mask = asciiMask[raw] & availMask
			if prev, _ := utf8.DecodeLastRuneInString(text[:k]); unicode.IsLower(prev) {
				bonus = scoreMatchCapital
			}
			k++
		} else {
			r, size := utf8.DecodeRuneInString(text[k:])
			if p.otherMask != nil {
				lr := r
				if p.fold {
					lr = unicode.ToLower(r)
				}
				if lr < utf8.RuneSelf {
					mask = asciiMask[lr] & availMask
				} else {
					mask = p.otherMask[lr] & availMask
				}
			} else if p.hasFoldIK {
				if r == '\u0130' {
					mask = asciiMask['i'] & availMask
				} else if r == '\u212A' {
					mask = asciiMask['k'] & availMask
				}
			}
			if mask != 0 {
				prev := '/'
				if k > 0 {
					prev, _ = utf8.DecodeLastRuneInString(text[:k])
				}
				bonus = charBonus(prev, r)
			}
			extraBytes += size - 1
			k += size
		}
		for mask != 0 {
			i := 63 - bits.LeadingZeros64(mask)
			mask &^= 1 << uint(i)
			prevReached := reached
			reached, best = stepCell(cells.best[:], cells.last[:], cells.at[:], i, j, lastCell, length, bonus, reached, best)
			if reached > prevReached {
				availMask = (availMask << 1) | 1
			}
		}
	}
	return best
}

func (p *Pattern) scoreLong(text string, length int) float64 {
	bestCell := make([]float64, len(p.query))
	lastCellVal := make([]float64, len(p.query))
	atCell := make([]int, len(p.query))
	lastCell := len(p.query) - 1
	best, previous, j, reached := scoreMin, '/', 0, -1
	for _, raw := range text {
		r := raw
		if p.fold {
			r = unicode.ToLower(r)
		}
		if positions := p.longPos[r]; len(positions) > 0 {
			bonus := charBonus(previous, raw)
			for k := len(positions) - 1; k >= 0; k-- {
				if i := positions[k]; i <= reached+1 {
					reached, best = stepCell(bestCell, lastCellVal, atCell, i, j, lastCell, length, bonus, reached, best)
				}
			}
		}
		previous = raw
		j++
	}
	return best
}

func charBonus(prev, cur rune) float64 {
	if uint32(prev) < utf8.RuneSelf {
		if b := asciiPrevBonus[prev]; b != 0 {
			return b
		}
		if prev >= 'a' && prev <= 'z' && cur >= 'A' && cur <= 'Z' {
			return scoreMatchCapital
		}
	}
	if (prev|cur) >= utf8.RuneSelf && unicode.IsLower(prev) && unicode.IsUpper(cur) {
		return scoreMatchCapital
	}
	return 0
}
