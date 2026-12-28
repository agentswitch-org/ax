package axql_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
)

func bareLikeSnapshot(t *testing.T) *axql.Snapshot {
	t.Helper()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	snap, err := axql.NewSnapshot(axql.SnapshotInput{
		Now: now,
		Sessions: []axql.Row{
			{

				axql.SessionFieldID:          "s-roomba",
				axql.SessionFieldDescription: "Fix Roomba Dock",
				axql.SessionFieldLabels:      "project=home ax.parent=coord-1",
				axql.SessionFieldName:        "%Roomba%",
				axql.SessionFieldStatus:      "live",
			},
			{

				axql.SessionFieldID:          "s-literal",
				axql.SessionFieldDescription: "%roomba%",
				axql.SessionFieldLabels:      "ax.parent=coord-2",
				axql.SessionFieldName:        "%roomba%",
				axql.SessionFieldStatus:      "live",
			},
			{

				axql.SessionFieldID:          "s-literal-upper",
				axql.SessionFieldDescription: "%ROOMBA%",
				axql.SessionFieldLabels:      "ax.parent= ",
				axql.SessionFieldName:        "foo_bar",
				axql.SessionFieldStatus:      "live",
			},
			{

				axql.SessionFieldID:          "s-under",
				axql.SessionFieldDescription: "fooXbar 100% deploy failed a;b caf\u00e9\\end",
				axql.SessionFieldLabels:      "project=ops",
				axql.SessionFieldName:        "fooXbar",
				axql.SessionFieldStatus:      "live",
			},
			{

				axql.SessionFieldID:          "s-null",
				axql.SessionFieldDescription: nil,
				axql.SessionFieldLabels:      nil,
				axql.SessionFieldName:        nil,
				axql.SessionFieldStatus:      "dormant",
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func evalIDs(t *testing.T, snap *axql.Snapshot, query string) []string {
	t.Helper()
	res, err := axql.Eval(context.Background(), snap, query, axql.RunOptions{})
	if err != nil {
		t.Fatalf("Eval(%q) error: %v", query, err)
	}
	ids := make([]string, len(res.Rows))
	for i, r := range res.Rows {
		ids[i], _ = r.Values[0].(string)
	}
	return ids
}

func TestBareLikeWildcardsLiteralsAndMultiline(t *testing.T) {
	snap := bareLikeSnapshot(t)

	// Exact prompt pattern: single-line and multiline with trailing semicolon.
	for _, q := range []string{
		`select id from sessions where lower(description) LIKE %roomba% ;`,
		"select id\nfrom sessions\nwhere lower(description)\n  LIKE\n  %roomba%\n;",
		"select id from sessions where lower(description) LIKE -- comment\n %roomba% /* trailing */;",
	} {
		got := evalIDs(t, snap, q)
		want := []string{"s-roomba", "s-literal", "s-literal-upper"}
		if !slices.Equal(got, want) {
			t.Fatalf("%q => %v, want %v", q, got, want)
		}
	}

	cases := []struct {
		name  string
		query string
		want  []string
	}{
		// SQLite patterns use wildcards unless escaped.
		{"quoted_percent", `SELECT id FROM sessions WHERE description LIKE '%roomba%'`, []string{"s-roomba", "s-literal", "s-literal-upper"}},
		{"quoted_percent_ilike", `SELECT id FROM sessions WHERE description ILIKE '%roomba%'`, []string{"s-roomba", "s-literal", "s-literal-upper"}},
		{"quoted_percent_not_like", `SELECT id FROM sessions WHERE description NOT LIKE '%roomba%'`, []string{"s-under"}},
		{"quoted_percent_not_ilike", `SELECT id FROM sessions WHERE description NOT ILIKE '%roomba%'`, []string{"s-under"}},
		{"quoted_underscore", `SELECT id FROM sessions WHERE name LIKE 'foo_bar'`, []string{"s-literal-upper", "s-under"}},
		{"quoted_escape_string", `SELECT id FROM sessions WHERE description LIKE E'%Roomba%'`, []string{"s-roomba", "s-literal", "s-literal-upper"}},
		{"folded_row_const", `SELECT id FROM sessions WHERE description LIKE LOWER('%ROOMBA%')`, []string{"s-roomba", "s-literal", "s-literal-upper"}},
		{"dynamic_column", `SELECT id FROM sessions WHERE description LIKE name`, []string{"s-roomba", "s-literal"}},
		{"literal_percent", `SELECT id FROM sessions WHERE description LIKE '\%roomba\%' ESCAPE '\'`, []string{"s-literal", "s-literal-upper"}},

		// Bare wildcard patterns: %term%, %suffix, prefix%, _, escapes, NOT LIKE, ILIKE, NOT ILIKE.
		{"bare_contains_ascii_fold", `SELECT id FROM sessions WHERE description LIKE %Roomba%`, []string{"s-roomba", "s-literal", "s-literal-upper"}},
		{"bare_ilike", `SELECT id FROM sessions WHERE description ILIKE %roomba%`, []string{"s-roomba", "s-literal", "s-literal-upper"}},
		{"bare_not_like", `SELECT id FROM sessions WHERE description NOT LIKE %Roomba%`, []string{"s-under"}},
		{"bare_not_ilike", `SELECT id FROM sessions WHERE description NOT ILIKE %roomba%`, []string{"s-under"}},
		{"bare_prefix", `SELECT id FROM sessions WHERE description LIKE Fix%`, []string{"s-roomba"}},
		{"bare_suffix", `SELECT id FROM sessions WHERE description LIKE %Dock`, []string{"s-roomba"}},
		{"bare_underscore_wildcard", `SELECT id FROM sessions WHERE name LIKE foo_b%`, []string{"s-literal-upper", "s-under"}},
		{"bare_escaped_underscore", `SELECT id FROM sessions WHERE name LIKE foo\_b%`, []string{"s-literal-upper"}},
		{"bare_escaped_percent", `SELECT id FROM sessions WHERE description LIKE %100\%%`, []string{"s-under"}},
		{"bare_escaped_space", `SELECT id FROM sessions WHERE description LIKE %deploy\ failed%`, []string{"s-under"}},
		{"bare_escaped_semicolon", `SELECT id FROM sessions WHERE description LIKE %a\;b%;`, []string{"s-under"}},
		{"bare_escaped_backslash_unicode", `SELECT id FROM sessions WHERE description LIKE %café\\end`, []string{"s-under"}},
		{"bare_label_delegation_prefix", `SELECT id FROM sessions WHERE labels LIKE ax.parent=_%`, []string{"s-literal", "s-literal-upper"}},
		{"bare_parenthesized_and_comma", `SELECT id FROM sessions WHERE (description LIKE %Roomba%) AND status = 'live'`, []string{"s-roomba", "s-literal", "s-literal-upper"}},
		{"bare_inline_comment_immediately_after", "SELECT id FROM sessions WHERE description LIKE %Roomba%--note\nAND status = 'live'", []string{"s-roomba", "s-literal", "s-literal-upper"}},
		{"bare_block_comment_immediately_after", `SELECT id FROM sessions WHERE description LIKE %Roomba%/*note*/`, []string{"s-roomba", "s-literal", "s-literal-upper"}},

		// Quoted wildcard opt-in via ESCAPE 'c' (multiword, punctuation, custom escape).
		{"quoted_multiword_escape_backslash", `SELECT id FROM sessions WHERE description LIKE '%deploy failed%' ESCAPE '\'`, []string{"s-under"}},
		{"quoted_custom_escape_bang", `SELECT id FROM sessions WHERE description LIKE '%100!%%' ESCAPE '!'`, []string{"s-under"}},
		{"case_sensitive_escape", `SELECT id FROM sessions WHERE name ILIKE 'foox%' ESCAPE 'X'`, []string{"s-under"}},
		{"negated_case_sensitive_escape", `SELECT id FROM sessions WHERE name NOT ILIKE 'foox%' ESCAPE 'X'`, []string{"s-roomba", "s-literal", "s-literal-upper"}},
		{"quoted_underscore_only_with_escape", `SELECT id FROM sessions WHERE name LIKE 'foo_bar' ESCAPE '\'`, []string{"s-literal-upper", "s-under"}},
		{"quoted_escape_not_like", `SELECT id FROM sessions WHERE description NOT LIKE '%deploy failed%' ESCAPE '\'`, []string{"s-roomba", "s-literal", "s-literal-upper"}},
		{"quoted_escape_null_3vl", `SELECT id FROM sessions WHERE description LIKE '%roomba%' ESCAPE NULL`, []string{}},
		{"dynamic_column_with_escape", `SELECT id FROM sessions WHERE description LIKE name ESCAPE '\'`, []string{"s-roomba", "s-literal"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := evalIDs(t, snap, tc.query)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("%q => %v, want %v", tc.query, got, tc.want)
			}
		})
	}
}

func TestBareLikeStatementSplittingAndComments(t *testing.T) {
	script := strings.Join([]string{
		"select *",
		"from sessions",
		"where lower(description)",
		"  LIKE %roomba% -- inline ; comment",
		";",
		`SELECT id FROM sessions WHERE description LIKE %a\;b% AND name LIKE %end\\;`,
		`SELECT id FROM sessions WHERE description LIKE '%roomba%';`,
	}, "\n")

	stmts, err := axql.SplitStatements(script)
	if err != nil {
		t.Fatalf("SplitStatements error: %v", err)
	}
	if len(stmts) != 3 {
		t.Fatalf("got %d statements, want 3: %+v", len(stmts), stmts)
	}
	if !strings.Contains(stmts[0].Text, "LIKE %roomba%") || !stmts[0].Terminated {
		t.Fatalf("stmt[0] = %+v", stmts[0])
	}
	want1 := `SELECT id FROM sessions WHERE description LIKE %a\;b% AND name LIKE %end\\`
	if stmts[1].Text != want1 || !stmts[1].Terminated {
		t.Fatalf("stmt[1] = %q (term=%v), want %q", stmts[1].Text, stmts[1].Terminated, want1)
	}
	if stmts[2].Text != `SELECT id FROM sessions WHERE description LIKE '%roomba%'` || !stmts[2].Terminated {
		t.Fatalf("stmt[2] = %+v", stmts[2])
	}

	// StatementAt on multiline bare LIKE and standalone ';'.
	posLike := strings.Index(script, "%roomba%")
	got, ok, err := axql.StatementAt(script, posLike+3)
	if err != nil || !ok || got.Index != 0 {
		t.Fatalf("StatementAt(bare LIKE) = (%+v, %v, %v)", got, ok, err)
	}
	posSemi := strings.Index(script, "\n;\n") + 1
	gotSemi, okSemi, errSemi := axql.StatementAt(script, posSemi)
	if errSemi != nil || !okSemi || gotSemi.Index != 0 {
		t.Fatalf("StatementAt(standalone ;) = (%+v, %v, %v)", gotSemi, okSemi, errSemi)
	}
}

func TestBareLikeMalformedAndLimits(t *testing.T) {
	cases := []struct {
		name     string
		query    string
		opts     axql.ParseOptions
		wantKind axql.DiagnosticKind
		wantCode string
		wantHint string
	}{
		{
			name:     "bare_with_escape_rejected",
			query:    `SELECT id FROM sessions WHERE description LIKE %roomba% ESCAPE '\'`,
			wantKind: axql.DiagSyntax,
			wantCode: "ERR_UNEXPECTED_ESCAPE",
		},
		{
			name:     "bare_dangling_escape_eof",
			query:    `SELECT id FROM sessions WHERE description LIKE %roomba\`,
			wantKind: axql.DiagSyntax,
			wantCode: "ERR_TRAILING_ESCAPE",
		},
		{
			name:     "bare_dangling_escape_before_newline",
			query:    "SELECT id FROM sessions WHERE description LIKE %roomba\\\nAND live = true",
			wantKind: axql.DiagSyntax,
			wantCode: "ERR_TRAILING_ESCAPE",
		},
		{
			name:     "stray_percent_outside_like",
			query:    `SELECT id FROM sessions WHERE description = %roomba%`,
			wantKind: axql.DiagSyntax,
			wantCode: "ERR_UNEXPECTED_CHAR",
			wantHint: "LIKE or ILIKE",
		},
		{
			name:     "percent_in_parens_after_like",
			query:    `SELECT id FROM sessions WHERE description LIKE (%roomba%)`,
			wantKind: axql.DiagSyntax,
			wantCode: "ERR_UNEXPECTED_CHAR",
			wantHint: "LIKE or ILIKE",
		},
		{
			name:     "stray_percent_arithmetic_rejected_cleanly",
			query:    `SELECT % 2 FROM sessions`,
			wantKind: axql.DiagSyntax,
			wantCode: "ERR_UNEXPECTED_CHAR",
		},
		{
			name:     "bare_trailing_unescaped_quote",
			query:    `SELECT id FROM sessions WHERE description LIKE %roomba'`,
			wantKind: axql.DiagSyntax,
			wantCode: "ERR_UNTERMINATED_STRING",
		},
		{
			name:     "bare_unknown_identifier_helpful_hint",
			query:    `SELECT id FROM sessions WHERE description LIKE roomba`,
			wantKind: axql.DiagSchema,
			wantCode: "ERR_UNKNOWN_FIELD",
			wantHint: "%roomba%",
		},
		{
			name:     "bare_pattern_too_long",
			query:    `SELECT id FROM sessions WHERE description LIKE %` + strings.Repeat("a", 40) + `%`,
			opts:     axql.ParseOptions{Limits: axql.Limits{MaxLikePatternLen: 32}},
			wantKind: axql.DiagLimit,
			wantCode: "ERR_LIKE_PATTERN_TOO_LONG",
		},
		{
			name:     "literal_pattern_too_long",
			query:    `SELECT id FROM sessions WHERE description LIKE '` + strings.Repeat("a", 40) + `'`,
			opts:     axql.ParseOptions{Limits: axql.Limits{MaxLikePatternLen: 32}},
			wantKind: axql.DiagLimit,
			wantCode: "ERR_LIKE_PATTERN_TOO_LONG",
		},
		{
			name:     "quoted_escape_too_many_wildcards",
			query:    `SELECT id FROM sessions WHERE description LIKE '%a%b%c%d%' ESCAPE '\'`,
			opts:     axql.ParseOptions{Limits: axql.Limits{MaxLikeWildcards: 3}},
			wantKind: axql.DiagLimit,
			wantCode: "ERR_TOO_MANY_WILDCARDS",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := axql.ParseWithOptions(tc.query, tc.opts)
			if err == nil {
				t.Fatalf("ParseWithOptions(%q) succeeded, want error %s", tc.query, tc.wantCode)
			}
			axErr, ok := axql.AsError(err)
			if !ok || len(axErr.Diagnostics) == 0 {
				t.Fatalf("unexpected error type %T: %v", err, err)
			}
			d := axErr.Diagnostics[0]
			if d.Kind != tc.wantKind || d.Code != tc.wantCode {
				t.Fatalf("got (%s, %s: %s), want (%s, %s)", d.Kind, d.Code, d.Message, tc.wantKind, tc.wantCode)
			}
			if tc.wantHint != "" && !strings.Contains(d.Hint, tc.wantHint) {
				t.Fatalf("hint = %q, want substring %q", d.Hint, tc.wantHint)
			}
		})
	}

	// Quoted wildcards have exactly the same budget as bare patterns.
	if _, err := axql.ParseWithOptions(
		`SELECT id FROM sessions WHERE description LIKE '%a%b%c%d%'`,
		axql.ParseOptions{Limits: axql.Limits{MaxLikeWildcards: 2}},
	); err == nil || !strings.Contains(err.Error(), "ERR_TOO_MANY_WILDCARDS") {
		t.Fatalf("quoted wildcard budget: %v", err)
	}
}

func TestBareLikeHighlightCompleteAndSchema(t *testing.T) {
	// 1. Highlighting classifies bare LIKE patterns as HighlightString and stray % as HighlightInvalid.
	q := "SELECT id FROM sessions\nWHERE lower(description) LIKE %roomba% -- note\nAND name NOT ILIKE %foo\\_bar%;"
	spans := axql.Highlight(q)
	findKind := func(tok string) (axql.HighlightKind, bool) {
		for _, sp := range spans {
			if q[sp.Span.Start:sp.Span.End] == tok {
				return sp.Kind, true
			}
		}
		return axql.HighlightPlain, false
	}
	for _, want := range []struct {
		tok  string
		kind axql.HighlightKind
	}{
		{"LIKE", axql.HighlightKeyword},
		{"%roomba%", axql.HighlightString},
		{"-- note", axql.HighlightComment},
		{"ILIKE", axql.HighlightKeyword},
		{`%foo\_bar%`, axql.HighlightString},
		{";", axql.HighlightPunct},
	} {
		if got, ok := findKind(want.tok); !ok || got != want.kind {
			t.Fatalf("Highlight(%q) = (%v, ok=%v), want %v", want.tok, got, ok, want.kind)
		}
	}

	bad := "SELECT id FROM sessions WHERE description = %roomba%"
	badSpans := axql.Highlight(bad)
	sawInvalid := false
	for _, sp := range badSpans {
		if bad[sp.Span.Start:sp.Span.End] == "%" && sp.Kind == axql.HighlightInvalid {
			sawInvalid = true
		}
	}
	if !sawInvalid {
		t.Fatalf("stray %% outside LIKE was not marked HighlightInvalid: %+v", badSpans)
	}

	// 2. Completion stays quiet inside bare patterns (including prefix-before-%) and offers clauses after.
	for _, tc := range []struct {
		query  string
		cursor int
	}{
		{"SELECT id FROM sessions WHERE description LIKE %roo", len("SELECT id FROM sessions WHERE description LIKE %roo")},
		{"SELECT id FROM sessions WHERE description LIKE prefix%", len("SELECT id FROM sessions WHERE description LIKE pre")},
	} {
		res := axql.Complete(tc.query, tc.cursor)
		if res.Context != "pattern" || len(res.Candidates) != 0 {
			t.Fatalf("Complete(%q, %d) = ctx=%q cands=%+v, want quiet pattern", tc.query, tc.cursor, res.Context, res.Candidates)
		}
	}

	afterBare := "SELECT id FROM sessions WHERE description LIKE %roomba% "
	resAfterBare := axql.Complete(afterBare, len(afterBare))
	var bareLabels []string
	for _, c := range resAfterBare.Candidates {
		bareLabels = append(bareLabels, c.Label)
	}
	if !slices.Contains(bareLabels, "AND") || !slices.Contains(bareLabels, "ORDER BY") || slices.Contains(bareLabels, "ESCAPE") {
		t.Fatalf("after bare pattern labels = %v, want AND/ORDER BY and no ESCAPE", bareLabels)
	}

	afterQuoted := "SELECT id FROM sessions WHERE description LIKE '%roomba%' ESC"
	resEsc := axql.Complete(afterQuoted, len(afterQuoted))
	if len(resEsc.Candidates) == 0 || resEsc.Candidates[0].Label != "ESCAPE" || resEsc.Candidates[0].InsertText != `ESCAPE '\'` {
		t.Fatalf("after quoted LIKE ESC candidates = %+v", resEsc.Candidates)
	}

	afterEscKW := "SELECT id FROM sessions WHERE description LIKE '%roomba%' ESCAPE "
	resEscVal := axql.Complete(afterEscKW, len(afterEscKW))
	if resEscVal.Context != "like_escape" || len(resEscVal.Candidates) != 1 || resEscVal.Candidates[0].InsertText != `'\'` {
		t.Fatalf("after ESCAPE candidates = %+v", resEscVal)
	}

	// 3. Schema advertises LikeSyntax defensively.
	s1 := axql.Schema()
	if s1.LikeSyntax == nil || s1.LikeSyntax.BareEscape != `\` || !strings.Contains(s1.LikeSyntax.BareWildcard, "%") || !s1.LikeSyntax.StandardWildcards || !strings.Contains(s1.LikeSyntax.QuotedLiteral, "ESCAPE") {
		t.Fatalf("Schema().LikeSyntax = %+v", s1.LikeSyntax)
	}
	s1.LikeSyntax.BareEscape = "mutated"
	if axql.Schema().LikeSyntax.BareEscape != `\` {
		t.Fatal("Schema().LikeSyntax was not defensively cloned")
	}
}
