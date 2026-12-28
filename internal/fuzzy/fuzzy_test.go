package fuzzy

import (
	"cmp"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode"
	"unicode/utf8"
)

func TestRankEmptyQueryReturnsAll(t *testing.T) {
	items := []string{"foo", "bar", "baz"}
	got := rankIndices("", items)
	if len(got) != len(items) {
		t.Fatalf("want %d indices, got %d", len(items), len(got))
	}
	for i, v := range got {
		if v != i {
			t.Errorf("index %d: want %d, got %d", i, i, v)
		}
	}
}

func TestRankEmptyQueryEmptyItems(t *testing.T) {
	got := rankIndices("", nil)
	if len(got) != 0 {
		t.Fatalf("want empty, got %v", got)
	}
}

func TestRankNoMatch(t *testing.T) {
	got := rankIndices("xyz", []string{"abc", "def", "ghi"})
	if len(got) != 0 {
		t.Fatalf("want no matches, got %v", got)
	}
}

func TestRankPartialFilter(t *testing.T) {
	items := []string{"ab", "cd", "axb"}
	got := rankIndices("ab", items)
	if len(got) != 2 {
		t.Fatalf("want 2 matches, got %v", got)
	}
	inResult := map[int]bool{}
	for _, v := range got {
		inResult[v] = true
	}
	if !inResult[0] {
		t.Error("index 0 (\"ab\") should match")
	}
	if inResult[1] {
		t.Error("index 1 (\"cd\") should not match")
	}
	if !inResult[2] {
		t.Error("index 2 (\"axb\") should match")
	}
}

func TestRankExactLengthMatchFirst(t *testing.T) {
	items := []string{"foobar", "foo", "xfoo"}
	got := rankIndices("foo", items)
	if len(got) == 0 {
		t.Fatal("expected matches")
	}
	if got[0] != 1 {
		t.Errorf("exact-length match should rank first; got first index %d", got[0])
	}
}

func TestRankSmartCaseLowerQueryCaseInsensitive(t *testing.T) {
	items := []string{"Foo", "FOO", "foo", "bar"}
	got := rankIndices("foo", items)

	if len(got) != 3 {
		t.Fatalf("want 3 matches, got %d (%v)", len(got), got)
	}
	inResult := map[int]bool{}
	for _, v := range got {
		inResult[v] = true
	}
	for _, want := range []int{0, 1, 2} {
		if !inResult[want] {
			t.Errorf("index %d should match in case-insensitive mode", want)
		}
	}
	if inResult[3] {
		t.Error("\"bar\" should not match \"foo\"")
	}
}

func TestRankSmartCaseUpperQueryCaseSensitive(t *testing.T) {
	items := []string{"foo", "FOO", "Foo"}
	got := rankIndices("Foo", items)
	if len(got) != 1 {
		t.Fatalf("want 1 match (case-sensitive), got %d (%v)", len(got), got)
	}
	if got[0] != 2 {
		t.Errorf("want index 2 (\"Foo\"), got %d", got[0])
	}
}

func TestRankWordBoundaryBeatsInnerConsecutive(t *testing.T) {
	items := []string{"a-bcd", "xabc"}
	got := rankIndices("ab", items)
	if len(got) != 2 {
		t.Fatalf("both should match, got %v", got)
	}
	if got[0] != 0 {
		t.Errorf("word-boundary item should rank first, got index %d first", got[0])
	}
}

func TestRankSlashBoundaryFirst(t *testing.T) {
	items := []string{"mysrcfile", "src/main.go"}
	got := rankIndices("src", items)
	if len(got) != 2 {
		t.Fatalf("both should match, got %v", got)
	}
	if got[0] != 1 {
		t.Errorf("path item (index 1) should rank first, got %d", got[0])
	}
}

func TestRankCapitalBoundaryBonus(t *testing.T) {
	items := []string{"foobar", "FooBar"}
	got := rankIndices("fb", items)
	if len(got) != 2 {
		t.Fatalf("both should match, got %v", got)
	}
	if got[0] != 1 {
		t.Errorf("CamelCase item (index 1) should rank first, got %d", got[0])
	}
}

func TestRankConsecutiveMatchBonus(t *testing.T) {
	items := []string{"axb", "ab_cd"}
	got := rankIndices("ab", items)
	if len(got) != 2 {
		t.Fatalf("both should match, got %v", got)
	}
	if got[0] != 1 {
		t.Errorf("consecutive item (index 1) should rank first, got %d", got[0])
	}
}

func TestRankDotBoundaryBonus(t *testing.T) {
	items := []string{"xbarfoo", "foo.bar"}
	got := rankIndices("b", items)
	if len(got) != 2 {
		t.Fatalf("both should match query \"b\", got %v", got)
	}
	if got[0] != 1 {
		t.Errorf("dot-boundary item (index 1) should rank first, got %d", got[0])
	}
}

func TestRankMultipleMatchesOrdered(t *testing.T) {
	items := []string{"alpha", "beta", "gamma", "delta"}
	got := rankIndices("a", items)

	if len(got) != 4 {
		t.Fatalf("all items contain 'a', got %v", got)
	}
}

func TestRankSingleCharQuery(t *testing.T) {
	items := []string{"xyz", "abc", "mno"}
	got := rankIndices("a", items)
	if len(got) != 1 || got[0] != 1 {
		t.Errorf("want [1], got %v", got)
	}
}

func TestHasMatch(t *testing.T) {
	tests := []struct {
		q, t string
		fold bool
		want bool
	}{
		{"abc", "abcde", true, true},
		{"abc", "axbxcx", true, true},
		{"abc", "ab", true, false},
		{"abc", "xyz", true, false},
		{"ABC", "abc", false, false},
		{"ABC", "abc", true, true},
		{"", "abc", true, true},
	}
	for _, tc := range tests {
		got := hasMatch([]rune(tc.q), []rune(tc.t), tc.fold)
		if got != tc.want {
			t.Errorf("hasMatch(%q, %q, fold=%v) = %v, want %v", tc.q, tc.t, tc.fold, got, tc.want)
		}
	}
}

func TestCharBonus(t *testing.T) {
	tests := []struct {
		prev, cur rune
		want      float64
	}{
		{'/', 'a', scoreMatchSlash},
		{'-', 'a', scoreMatchWord},
		{'_', 'a', scoreMatchWord},
		{' ', 'a', scoreMatchWord},
		{'.', 'a', scoreMatchDot},
		{'a', 'B', scoreMatchCapital},
		{'a', 'b', 0},
		{'A', 'B', 0},
	}
	for _, tc := range tests {
		got := charBonus(tc.prev, tc.cur)
		if got != tc.want {
			t.Errorf("charBonus(%q, %q) = %v, want %v", tc.prev, tc.cur, got, tc.want)
		}
	}
}

func TestHasUpper(t *testing.T) {
	if hasUpper([]rune("abc")) {
		t.Error("\"abc\" should not have uppercase")
	}
	if !hasUpper([]rune("Abc")) {
		t.Error("\"Abc\" should have uppercase")
	}
	if !hasUpper([]rune("ABC")) {
		t.Error("\"ABC\" should have uppercase")
	}
	if hasUpper([]rune("")) {
		t.Error("empty string should not have uppercase")
	}
}

func rankIndices(query string, items []string) []int {
	indices := make([]int, len(items))
	for i := range indices {
		indices[i] = i
	}
	return Rank(query, indices, 0, func(i int) string { return items[i] })
}

func TestRankReturnsOriginalItemsWithStableLimit(t *testing.T) {
	type item struct {
		id    int
		title string
	}
	first, second, third := &item{1, "alpha"}, &item{2, "alpha"}, &item{3, "beta"}
	items := []*item{first, second, third}
	for _, query := range []string{"", "alpha"} {
		for _, limit := range []int{1, 2, 8} {
			got := Rank(query, items, limit, func(i int) string { return items[i].title })
			want := items
			if query != "" {
				want = want[:2]
			}
			want = want[:min(len(want), limit)]
			if len(got) != len(want) {
				t.Fatalf("query=%q limit=%d length=%d, want %d", query, limit, len(got), len(want))
			}
			for i := range got {
				if got[i] != want[i] {
					t.Fatalf("query=%q limit=%d index=%d: identity or tie order changed", query, limit, i)
				}
			}
		}
	}
	if items[0] != first || items[1] != second || items[2] != third {
		t.Fatal("ranking mutated source order")
	}
}

func TestCompiledPatternMatches(t *testing.T) {
	for _, tc := range []struct {
		query, text string
		want        bool
	}{
		{"", "", true}, {"", "anything", true}, {"ab", "", false},
		{"ab", "AXB", true}, {"Ab", "AXB", false}, {"Ab", "Axb", true},
		{"aa", "a", false}, {"aa", "axa", true}, {"界é", "界 café", true},
		{"é", "É", true}, {"É", "é", false}, {"界", "other", false},
	} {
		pattern := Compile(tc.query)
		for range 2 {
			if got := pattern.Matches(tc.text); got != tc.want {
				t.Errorf("Matches(%q, %q) = %v, want %v", tc.query, tc.text, got, tc.want)
			}
		}
	}
}

func TestASCIIFastPathMatchesUnicodeScore(t *testing.T) {
	queries := []string{"parser", "Parser", "fb", "src/main", "aa", "HTTP", "z", "Dotfiles install HTTP errors"}
	texts := []string{
		"claude worker-1 /src/main.go refactor the parser",
		"FooBar/src/main.go",
		"Parser",
		"parser",
		"aaa",
		"a",
		"Dotfiles install HTTP errors",
		"Dotfiles instructions for terminal sessions, files, HTTP requests, errors, and installation.",
		"src/main/café",
		"KELVIN \u212a test",
	}
	for _, q := range queries {
		fast := Compile(q)
		slow := Compile(q)
		slow.asciiQuery = false
		slow.queryBytes = nil
		for _, txt := range texts {
			if gm, wm := fast.Matches(txt), slow.Matches(txt); gm != wm {
				t.Fatalf("Matches(%q, %q): fast=%v slow=%v", q, txt, gm, wm)
			}
			gs, ws := fast.score(txt), slow.score(txt)
			if gs != ws && (gs-ws > 1e-12 || ws-gs > 1e-12) {
				t.Fatalf("score(%q, %q): fast=%v slow=%v", q, txt, gs, ws)
			}
		}
	}
}

// Reference implementation matching the original DP algorithm for differential checks.
func refScore(query, text string) (float64, bool) {
	if query == "" {
		return scoreMin, true
	}
	fold := !strings.ContainsFunc(query, unicode.IsUpper)
	q := []rune(query)
	pos := map[rune][]int{}
	for i, r := range q {
		if fold {
			r = unicode.ToLower(r)
		}
		q[i] = r
		pos[r] = append(pos[r], i)
	}
	qi := 0
	for _, r := range text {
		if qi == len(q) {
			break
		}
		if fold {
			r = unicode.ToLower(r)
		}
		if r == q[qi] {
			qi++
		}
	}
	if qi < len(q) {
		return scoreMin, false
	}
	length := utf8.RuneCountInString(text)
	if length == len(q) {
		return math.Inf(1), true
	}
	type cell struct {
		best, last float64
		at         int
	}
	cells := make([]cell, len(q))
	for i := range cells {
		cells[i] = cell{scoreMin, scoreMin, -1}
	}
	best, prev, j, reached := scoreMin, '/', 0, -1
	lastCell := len(cells) - 1
	for _, raw := range text {
		r := raw
		if fold {
			r = unicode.ToLower(r)
		}
		if ps := pos[r]; len(ps) > 0 {
			bonus := charBonus(prev, raw)
			jf := float64(j)
			for k := len(ps) - 1; k >= 0; k-- {
				i := ps[k]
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
				if nb := value - jf*scoreGapInner; nb > cells[i].best {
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
		prev = raw
		j++
	}
	return best, true
}

func refRank(query string, items []string, limit int) []string {
	if limit <= 0 {
		limit = len(items)
	}
	if query == "" {
		return items[:min(len(items), limit)]
	}
	type item struct {
		idx   int
		score float64
	}
	var hits []item
	for i, s := range items {
		if sc, ok := refScore(query, s); ok && sc > scoreMin {
			hits = append(hits, item{i, sc})
		}
	}
	slices.SortStableFunc(hits, func(a, b item) int { return cmp.Compare(b.score, a.score) })
	out := make([]string, min(len(hits), limit))
	for i := range out {
		out[i] = items[hits[i].idx]
	}
	return out
}

func TestDifferentialAgainstReference(t *testing.T) {
	curatedQueries := []string{
		"", "a", "A", "ab", "parser", "Parser", "regression", "i", "k", "ik", "İ", "É", "é", "界", "界é", "aÉ", "éA",
		strings.Repeat("ab", 32),       // len 64
		strings.Repeat("ab", 32) + "c", // len 65
		strings.Repeat("界a", 35),       // len 70 Unicode
	}
	curatedTexts := []string{
		"", "a", "A", "ab", "parser", "Parser", "claude parser refactor 0 界 parser /parser",
		" regression /regress\u0130on", " k /\u212a", "e\u212a", "\u0130\u212a",
		"\u00e9A", "a\u00c9", "\u00e9\u00c9", "\u00e9/A", "界A", "界/parser",
		"\xff/parser", "a\x80b\xc4\xb0", "x\xe2\x84\xaa", "\xe2\x84parser", "\xc4parser",
		strings.Repeat("ab", 32),
		"x/" + strings.Repeat("ab", 32) + "c-tail",
		"prefix " + strings.Repeat("界a", 35) + " suffix",
	}
	for _, q := range curatedQueries {
		p := Compile(q)
		for _, txt := range curatedTexts {
			wantScore, wantMatch := refScore(q, txt)
			if gotMatch := p.Matches(txt); gotMatch != wantMatch {
				t.Fatalf("Matches(%q, %q) = %v, want %v", q, txt, gotMatch, wantMatch)
			}
			gotScore := p.score(txt)
			if math.Float64bits(gotScore) != math.Float64bits(wantScore) {
				t.Fatalf("score(%q, %q) = %.17g (%x), want %.17g (%x)",
					q, txt, gotScore, math.Float64bits(gotScore), wantScore, math.Float64bits(wantScore))
			}
		}
		for _, limit := range []int{0, 1, 5, 100} {
			got := Rank(q, curatedTexts, limit, func(i int) string { return curatedTexts[i] })
			want := refRank(q, curatedTexts, limit)
			if !slices.Equal(got, want) {
				t.Fatalf("Rank(%q, limit=%d) = %q, want %q", q, limit, got, want)
			}
			buf := make([]string, 0, len(curatedTexts))
			gotApp := RankAppend(buf, q, curatedTexts, limit, func(i int) string { return curatedTexts[i] })
			if !slices.Equal(gotApp, want) {
				t.Fatalf("RankAppend(%q, limit=%d) = %q, want %q", q, limit, gotApp, want)
			}
		}
	}

	// Randomized differential batch across ASCII, Unicode, İ/K, boundaries, and invalid UTF-8.
	rng := rand.New(rand.NewPCG(101, 202))
	tokens := []string{"a", "b", "i", "k", "p", "r", "A", "B", "P", "/", "-", "_", " ", ".", "é", "É", "界", "\u0130", "\u212a", "\xff", "\x80"}
	for trial := range 600 {
		qLen := 1 + rng.IntN(6)
		if trial%40 == 0 {
			qLen = 64 + rng.IntN(4)
		}
		var qb strings.Builder
		for range qLen {
			qb.WriteString(tokens[rng.IntN(len(tokens)-2)]) // valid UTF-8 queries
		}
		q := qb.String()
		p := Compile(q)
		items := make([]string, 16)
		for idx := range items {
			tLen := rng.IntN(24)
			if qLen >= 64 {
				tLen = qLen + rng.IntN(12)
			}
			var tb strings.Builder
			for range tLen {
				tb.WriteString(tokens[rng.IntN(len(tokens))])
			}
			txt := tb.String()
			items[idx] = txt
			wantScore, wantMatch := refScore(q, txt)
			if gotMatch := p.Matches(txt); gotMatch != wantMatch {
				t.Fatalf("trial %d Matches(%q, %q) = %v, want %v", trial, q, txt, gotMatch, wantMatch)
			}
			gotScore := p.score(txt)
			if math.Float64bits(gotScore) != math.Float64bits(wantScore) {
				t.Fatalf("trial %d score(%q, %q) = %.17g (%x), want %.17g (%x)",
					trial, q, txt, gotScore, math.Float64bits(gotScore), wantScore, math.Float64bits(wantScore))
			}
		}
		for _, limit := range []int{0, 3} {
			got := Rank(q, items, limit, func(i int) string { return items[i] })
			want := refRank(q, items, limit)
			if !slices.Equal(got, want) {
				t.Fatalf("trial %d Rank(%q, limit=%d) order mismatch:\ngot:  %q\nwant: %q", trial, q, limit, got, want)
			}
		}
	}
}

func TestConcurrentRankAndMatches(t *testing.T) {
	items := []string{
		"claude parser refactor /src/main.go 界",
		"FooBar/café/parser",
		"KELVIN \u212a test \u0130ndex",
		strings.Repeat("ab", 35),
		"unrelated session",
	}
	queries := []string{"", "parser", "Parser", "fb", "café", "ik", "absent-xyz", strings.Repeat("ab", 33)}
	patterns := make([]Pattern, len(queries))
	for i, q := range queries {
		patterns[i] = Compile(q)
	}
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			var dst []string
			for iter := range 100 {
				qi := (id + iter) % len(queries)
				q := queries[qi]
				want := refRank(q, items, 0)
				got := Rank(q, items, 0, func(i int) string { return items[i] })
				if !slices.Equal(got, want) {
					t.Errorf("concurrent Rank(%q) = %q, want %q", q, got, want)
					return
				}
				dst = RankAppend(dst[:0], q, items, 2, func(i int) string { return items[i] })
				if !slices.Equal(dst, want[:min(len(want), 2)]) {
					t.Errorf("concurrent RankAppend(%q) = %q, want %q", q, dst, want[:min(len(want), 2)])
					return
				}
				for _, txt := range items {
					_, wantMatch := refScore(q, txt)
					if gotMatch := patterns[qi].Matches(txt); gotMatch != wantMatch {
						t.Errorf("concurrent Matches(%q, %q) = %v, want %v", q, txt, gotMatch, wantMatch)
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
}
