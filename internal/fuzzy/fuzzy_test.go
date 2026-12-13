package fuzzy

import (
	"testing"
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
