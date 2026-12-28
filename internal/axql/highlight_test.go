package axql

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func assertValidHighlightSpans(t *testing.T, input string, spans []HighlightSpan) {
	t.Helper()
	prevEnd := 0
	for i, sp := range spans {
		if sp.Span.Start < prevEnd || sp.Span.Start >= sp.Span.End || sp.Span.End > len(input) {
			t.Fatalf("span[%d] out of order/bounds: %+v (prevEnd=%d len=%d) in %q", i, sp, prevEnd, len(input), input)
		}
		if utf8.ValidString(input) {
			if !utf8.RuneStart(input[sp.Span.Start]) || (sp.Span.End < len(input) && !utf8.RuneStart(input[sp.Span.End])) {
				t.Fatalf("span[%d] splits UTF-8 rune: %+v in %q", i, sp, input)
			}
		}
		prevEnd = sp.Span.End
	}
}

func findHighlightKind(input string, spans []HighlightSpan, substr string) (HighlightKind, bool) {
	for _, sp := range spans {
		if input[sp.Span.Start:sp.Span.End] == substr {
			return sp.Kind, true
		}
	}
	return HighlightPlain, false
}

func TestHighlightCoversKeywordsLiteralsFunctionsEntitiesStringsNumbersComments(t *testing.T) {
	query := strings.Join([]string{
		"-- leading comment",
		`SELECT DISTINCT s.id, "my col", COUNT(*), AVG(context_pct), current_date()`,
		`FROM sessions s /* block`,
		`comment */ LEFT JOIN locations l ON s.location_id = l.id`,
		`WHERE s.name = 'alpha''s 界 𠮷' AND s.context_pct >= 42.5 AND s.archived IS NOT NULL AND s.live = true`,
		`GROUP BY s.harness ORDER BY COUNT(*) DESC NULLS LAST LIMIT 10;`,
	}, "\n")

	spans := Highlight(query)
	assertValidHighlightSpans(t, query, spans)

	checks := []struct {
		tok  string
		want HighlightKind
	}{
		{"-- leading comment", HighlightComment},
		{"SELECT", HighlightKeyword},
		{"DISTINCT", HighlightKeyword},
		{`"my col"`, HighlightIdentifier},
		{"COUNT", HighlightFunction},
		{"AVG", HighlightFunction},
		{"current_date", HighlightFunction},
		{"FROM", HighlightKeyword},
		{"sessions", HighlightEntity},
		{"/* block\ncomment */", HighlightComment},
		{"LEFT", HighlightKeyword},
		{"JOIN", HighlightKeyword},
		{"locations", HighlightEntity},
		{"ON", HighlightKeyword},
		{"=", HighlightOperator},
		{"'alpha''s 界 𠮷'", HighlightString},
		{"AND", HighlightKeyword},
		{">=", HighlightOperator},
		{"42.5", HighlightNumber},
		{"IS", HighlightKeyword},
		{"NOT", HighlightKeyword},
		{"NULL", HighlightLiteral},
		{"true", HighlightLiteral},
		{"GROUP", HighlightKeyword},
		{"BY", HighlightKeyword},
		{"ORDER", HighlightKeyword},
		{"DESC", HighlightKeyword},
		{"NULLS", HighlightKeyword},
		{"LAST", HighlightKeyword},
		{"LIMIT", HighlightKeyword},
		{"10", HighlightNumber},
		{";", HighlightPunct},
	}

	for _, tc := range checks {
		got, ok := findHighlightKind(query, spans, tc.tok)
		if !ok || got != tc.want {
			t.Fatalf("token %q highlight = (%v, found=%v), want %v", tc.tok, got, ok, tc.want)
		}
	}
}

func TestHighlightCommonTableExpression(t *testing.T) {
	q := "WITH x AS (SELECT 1) SELECT * FROM x UNION ALL SELECT 2"
	spans := Highlight(q)
	for _, word := range []string{"WITH", "UNION", "ALL"} {
		if k, ok := findHighlightKind(q, spans, word); !ok || k != HighlightKeyword {
			t.Errorf("%s: %+v", word, spans)
		}
	}
}

func TestHighlightContextualKeywordsDoNotMisclassifyFields(t *testing.T) {
	// group and location are real fields on sessions; only keyword in clause positions.
	qField := `SELECT group, location FROM sessions WHERE group = 'run1'`
	spansField := Highlight(qField)
	assertValidHighlightSpans(t, qField, spansField)
	if kind, ok := findHighlightKind(qField, spansField, "group"); ok && kind == HighlightKeyword {
		t.Fatalf("field 'group' misclassified as keyword: %v", kind)
	}
	if kind, ok := findHighlightKind(qField, spansField, "location"); ok && kind == HighlightKeyword {
		t.Fatalf("field 'location' misclassified as keyword: %v", kind)
	}

	qCreate := `CREATE LOCATION 'ops' ON 'box'`
	spansCreate := Highlight(qCreate)
	assertValidHighlightSpans(t, qCreate, spansCreate)
	for _, kw := range []string{"CREATE", "LOCATION", "ON"} {
		if kind, ok := findHighlightKind(qCreate, spansCreate, kw); !ok || kind != HighlightKeyword {
			t.Fatalf("clause keyword %q = (%v, ok=%v), want HighlightKeyword", kw, kind, ok)
		}
	}

	qUpdate := `UPDATE sessions SET location = 'ops'`
	spansUpdate := Highlight(qUpdate)
	assertValidHighlightSpans(t, qUpdate, spansUpdate)
	if kind, ok := findHighlightKind(qUpdate, spansUpdate, "location"); ok && kind == HighlightKeyword {
		t.Fatalf("SET location misclassified as keyword: %v", kind)
	}
	if kind, ok := findHighlightKind(qUpdate, spansUpdate, "sessions"); !ok || kind != HighlightEntity {
		t.Fatalf("UPDATE sessions entity = (%v, ok=%v), want HighlightEntity", kind, ok)
	}
}

func TestHighlightIncompleteMultilineWideRunesAndCommentsInsideStrings(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		wantTok  string
		wantKind HighlightKind
	}{
		{
			name:     "unterminated_single_quoted_string",
			input:    "SELECT id FROM sessions WHERE name = 'typing 界 𠮷",
			wantTok:  "'typing 界 𠮷",
			wantKind: HighlightString,
		},
		{
			name:     "unterminated_escape_string",
			input:    "SELECT id FROM sessions WHERE name = E'line\\nmore",
			wantTok:  "E'line\\nmore",
			wantKind: HighlightString,
		},
		{
			name:     "unterminated_block_comment",
			input:    "SELECT id /* still typing\nacross lines",
			wantTok:  "/* still typing\nacross lines",
			wantKind: HighlightComment,
		},
		{
			name:     "comment_markers_inside_string_stay_string",
			input:    "SELECT '-- not comment /* also string */' -- real comment",
			wantTok:  "'-- not comment /* also string */'",
			wantKind: HighlightString,
		},
		{
			name:     "real_comment_after_string_is_comment",
			input:    "SELECT '-- not comment' -- real comment",
			wantTok:  "-- real comment",
			wantKind: HighlightComment,
		},
		{
			name:     "stray_invalid_char_does_not_break_following_tokens",
			input:    "SELECT @ id FROM sessions",
			wantTok:  "@",
			wantKind: HighlightInvalid,
		},
		{
			name:     "unterminated_quoted_ident",
			input:    `SELECT "partial ident`,
			wantTok:  `"partial ident`,
			wantKind: HighlightIdentifier,
		},
		{
			name:     "incomplete_decimal_number",
			input:    "SELECT id FROM sessions WHERE context_pct > 12.",
			wantTok:  "12.",
			wantKind: HighlightNumber,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spans := Highlight(tc.input)
			assertValidHighlightSpans(t, tc.input, spans)
			got, ok := findHighlightKind(tc.input, spans, tc.wantTok)
			if !ok || got != tc.wantKind {
				t.Fatalf("%s: token %q = (%v, ok=%v), want %v (all spans=%+v)", tc.name, tc.wantTok, got, ok, tc.wantKind, spans)
			}
		})
	}

	// Verify stray '@' did not stop highlighting subsequent keywords/entities.
	stray := "SELECT @ id FROM sessions"
	straySpans := Highlight(stray)
	if kind, ok := findHighlightKind(stray, straySpans, "FROM"); !ok || kind != HighlightKeyword {
		t.Fatalf("token after stray char lost keyword highlight: %v %v", kind, ok)
	}
	if kind, ok := findHighlightKind(stray, straySpans, "sessions"); !ok || kind != HighlightEntity {
		t.Fatalf("entity after stray char lost highlight: %v %v", kind, ok)
	}

	// Empty, whitespace, and malformed UTF-8 inputs never panic.
	for _, weird := range []string{"", "   \n\t ", "\xff\xfeSELECT\x00FROM", "/*"} {
		spans := Highlight(weird)
		assertValidHighlightSpans(t, weird, spans)
	}
}

func TestHighlightReusesAllReservedKeywordsAndFunctions(t *testing.T) {
	for kw, kind := range reservedKeywords {
		spans := Highlight(kw)
		assertValidHighlightSpans(t, kw, spans)
		want := HighlightKeyword
		if kind == tokNull || kind == tokTrue || kind == tokFalse {
			want = HighlightLiteral
		}
		if len(spans) != 1 || spans[0].Kind != want || spans[0].Span != (Span{Start: 0, End: len(kw)}) {
			t.Fatalf("reserved keyword %q spans = %+v, want %v", kw, spans, want)
		}
	}
	for fn := range builtinRegistry.functions {
		src := fn + "()"
		spans := Highlight(src)
		assertValidHighlightSpans(t, src, spans)
		if got, ok := findHighlightKind(src, spans, fn); !ok || got != HighlightFunction {
			t.Fatalf("builtin function %q = (%v, ok=%v), want HighlightFunction", fn, got, ok)
		}
	}
	for entity := range builtinRegistry.entities {
		src := "FROM " + entity
		spans := Highlight(src)
		assertValidHighlightSpans(t, src, spans)
		if got, ok := findHighlightKind(src, spans, entity); !ok || got != HighlightEntity {
			t.Fatalf("builtin entity %q = (%v, ok=%v), want HighlightEntity", entity, got, ok)
		}
	}
}
