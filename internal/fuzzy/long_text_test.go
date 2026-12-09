package fuzzy

import (
	"math"
	"math/rand/v2"
	"strings"
	"testing"
	"unicode"
)

func exhaustiveScore(query, text []rune, fold bool) float64 {
	if len(query) == len(text) && hasMatch(query, text, fold) {
		return math.Inf(1)
	}
	bonus := precomputeBonus(text)
	best := scoreMin
	var visit func(int, int, float64)
	visit = func(qi, previous int, total float64) {
		if qi == len(query) {
			best = math.Max(best, total+float64(len(text)-previous-1)*scoreGapTrailing)
			return
		}
		for j := previous + 1; j < len(text); j++ {
			if !eq(query[qi], text[j], fold) {
				continue
			}
			value := float64(j)*scoreGapLeading + bonus[j]
			if qi > 0 {
				value = total + float64(j-previous-1)*scoreGapInner + bonus[j]
				if j == previous+1 {
					value = math.Max(value, total+scoreMatchConsecutive)
				}
			}
			visit(qi+1, j, value)
		}
	}
	visit(0, -1, 0)
	return best
}

func TestScoreMatchesExhaustiveAlignments(t *testing.T) {
	rng := rand.New(rand.NewPCG(17, 29))
	alphabet := []rune("aaabAB /-._éÉ界")
	for range 12000 {
		text := make([]rune, 1+rng.IntN(12))
		for i := range text {
			text[i] = alphabet[rng.IntN(len(alphabet))]
		}
		query := make([]rune, 1+rng.IntN(4))
		for i := range query {
			query[i] = alphabet[rng.IntN(len(alphabet))]
		}
		for _, fold := range []bool{false, true} {
			if !hasMatch(query, text, fold) {
				continue
			}
			got, want := score(query, text, fold), exhaustiveScore(query, text, fold)
			if got != want && math.Abs(got-want) > 1e-10 {
				t.Fatalf("score(%q, %q, %v) = %v, want %v", query, text, fold, got, want)
			}
		}
	}
}

func BenchmarkRankLongSessionTitles(b *testing.B) {
	items := make([]string, 150)
	for i := range items {
		items[i] = strings.Repeat("Dotfiles instructions for terminal sessions, files, HTTP requests, errors, and installation. ", 210)
	}
	items[0] = "Dotfiles install HTTP errors"
	b.ResetTimer()
	for b.Loop() {
		Rank("Dotfiles install HTTP errors", items, 0, func(i int) string { return items[i] })
	}
}

func hasUpper(rs []rune) bool {
	for _, r := range rs {
		if unicode.IsUpper(r) {
			return true
		}
	}
	return false
}

func eq(a, b rune, fold bool) bool {
	if fold {
		return unicode.ToLower(a) == unicode.ToLower(b)
	}
	return a == b
}

func hasMatch(query, text []rune, fold bool) bool {
	i := 0
	for j := 0; j < len(text) && i < len(query); j++ {
		if eq(query[i], text[j], fold) {
			i++
		}
	}
	return i == len(query)
}

func precomputeBonus(text []rune) []float64 {
	bonus := make([]float64, len(text))
	prev := '/'
	for i, r := range text {
		bonus[i] = charBonus(prev, r)
		prev = r
	}
	return bonus
}

func score(query, text []rune, fold bool) float64 {
	p := Compile(string(query))
	if p.fold != fold {
		p = Pattern{query: append([]rune(nil), query...), cells: make([]matchCell, len(query)), fold: fold, other: map[rune][]int{}}
		for i, r := range query {
			if fold {
				r = unicode.ToLower(r)
			}
			p.query[i] = r
			if r < 128 {
				p.ascii[r] = append(p.ascii[r], i)
			} else {
				p.other[r] = append(p.other[r], i)
			}
		}
	}
	return p.score(string(text))
}
