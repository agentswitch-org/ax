package axql_test

import (
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/axql"
)

func TestSplitStatementsQuotesEscapesCommentsUnicodeAndEmptyDelimiters(t *testing.T) {
	input := strings.Join([]string{
		"-- leading comment with ; ignored",
		"; ;",
		"SELECT id, 'a;b''c;d' AS s1, E'x\\';y\\\\' AS s2, \"col;\"\"name\" FROM sessions -- inline ;",
		";",
		"/* block ; comment */",
		"SELECT name, 'café;界' FROM locations WHERE path != 'work;1'",
		";;;",
		"SELECT name, status FROM hosts ORDER BY last_seen DESC",
	}, "\n")

	stmts, err := axql.SplitStatements(input)
	if err != nil {
		t.Fatalf("SplitStatements error: %v", err)
	}
	if len(stmts) != 3 {
		t.Fatalf("got %d statements, want 3: %+v", len(stmts), stmts)
	}
	if !strings.HasPrefix(stmts[0].Text, "SELECT id, 'a;b''c;d'") || !strings.HasSuffix(stmts[0].Text, "FROM sessions") || !stmts[0].Terminated {
		t.Fatalf("stmt[0] unexpected: %+v", stmts[0])
	}
	if stmts[1].Text != "SELECT name, 'café;界' FROM locations WHERE path != 'work;1'" || !stmts[1].Terminated {
		t.Fatalf("stmt[1] unexpected: %+v", stmts[1])
	}
	if stmts[2].Text != "SELECT name, status FROM hosts ORDER BY last_seen DESC" || stmts[2].Terminated {
		t.Fatalf("stmt[2] unexpected: %+v", stmts[2])
	}
	for i, s := range stmts {
		if s.Index != i {
			t.Fatalf("stmt[%d].Index = %d", i, s.Index)
		}
		if input[s.Span.Start:s.Span.End] != s.Text {
			t.Fatalf("stmt[%d] span text mismatch: %q != %q", i, input[s.Span.Start:s.Span.End], s.Text)
		}
	}

	// Empty / comment-only / semicolon-only input produces zero statements without error.
	for _, empty := range []string{"", "   \n\t  ", ";; ;", "-- comment ;\n/* block ; */\n;"} {
		got, err := axql.SplitStatements(empty)
		if err != nil || len(got) != 0 {
			t.Fatalf("SplitStatements(%q) = %+v, %v; want empty", empty, got, err)
		}
	}

	// Unterminated strings, block comments, and stray invalid chars are preserved
	// as non-empty statements so strict parsing surfaces exact diagnostics.
	for _, invalid := range []string{"@@@", "/* unterminated; SELECT 1", "SELECT 'unterminated; SELECT 2"} {
		got, err := axql.SplitStatements(invalid)
		if err != nil || len(got) != 1 || got[0].Text != invalid {
			t.Fatalf("SplitStatements(%q) = %+v, %v; want single preserved fragment", invalid, got, err)
		}
	}

	// Exceeding MaxScriptStatements fails fast instead of silently dropping statements.
	many := strings.Repeat("SELECT id FROM sessions; ", axql.MaxScriptStatements+1)
	if _, err := axql.SplitStatements(many); err == nil {
		t.Fatal("expected ERR_TOO_MANY_STATEMENTS when exceeding MaxScriptStatements")
	} else if axErr, ok := axql.AsError(err); !ok || len(axErr.Diagnostics) == 0 || axErr.Diagnostics[0].Code != "ERR_TOO_MANY_STATEMENTS" {
		t.Fatalf("unexpected error for too many statements: %v", err)
	}
}

func TestStatementAtMultilineStandaloneSemiSameLineAndBlankLines(t *testing.T) {
	// Multiline statement with internal blank line and standalone semicolon line,
	// followed by same-line multiple queries, an extra empty semicolon line, and
	// an unterminated final statement.
	buf := strings.Join([]string{
		"-- header comment",
		"",
		"  SELECT id,",
		"",
		"  description",
		"FROM sessions",
		"  ;",
		"",
		"SELECT id FROM locations; SELECT name FROM hosts;",
		"  ;  ",
		"SELECT id FROM sessions WHERE live = true",
		"",
	}, "\n")

	check := func(name string, needle string, offsetInNeedle int, wantPrefix string) {
		t.Helper()
		idx := strings.Index(buf, needle)
		if idx < 0 {
			t.Fatalf("%s: needle %q not found", name, needle)
		}
		stmt, ok, err := axql.StatementAt(buf, idx+offsetInNeedle)
		if err != nil || !ok {
			t.Fatalf("%s: StatementAt failed: ok=%v err=%v", name, ok, err)
		}
		if !strings.HasPrefix(stmt.Text, wantPrefix) {
			t.Fatalf("%s: got %q, want prefix %q", name, stmt.Text, wantPrefix)
		}
	}
	checkNone := func(name string, pos int) {
		t.Helper()
		stmt, ok, err := axql.StatementAt(buf, pos)
		if err != nil || ok {
			t.Fatalf("%s (pos=%d): expected no statement, got ok=%v stmt=%+v err=%v", name, pos, ok, stmt, err)
		}
	}

	check("leading indent same line", "  SELECT id,", 0, "SELECT id,")
	check("multiline line 1", "  SELECT id,", 5, "SELECT id,")
	check("internal blank line inside stmt", "  SELECT id,\n\n  description", len("  SELECT id,\n"), "SELECT id,")
	check("multiline line 3", "  description", 5, "SELECT id,")
	check("multiline line 4", "FROM sessions", 5, "SELECT id,")
	check("standalone semicolon before", "  ;\n", 0, "SELECT id,")
	check("standalone semicolon on semi", "  ;\n", 2, "SELECT id,")
	check("standalone semicolon after", "  ;\n", 3, "SELECT id,")
	check("same-line first stmt", "SELECT id FROM locations;", 10, "SELECT id FROM locations")
	check("same-line first semi", "SELECT id FROM locations;", len("SELECT id FROM locations"), "SELECT id FROM locations")
	check("same-line second stmt start", "SELECT name FROM hosts;", 0, "SELECT name FROM hosts")
	check("same-line second stmt mid", "SELECT name FROM hosts;", 12, "SELECT name FROM hosts")
	check("unterminated final stmt", "WHERE live = true", 6, "SELECT id FROM sessions WHERE live = true")
	check("unterminated final EOL", "WHERE live = true", len("WHERE live = true"), "SELECT id FROM sessions WHERE live = true")

	// Lines OUTSIDE any statement and empty delimiters must NOT unexpectedly run neighboring statements!
	checkNone("comment line above first stmt", 3)
	checkNone("blank line above first stmt", strings.Index(buf, "-- header comment\n\n")+len("-- header comment\n"))
	checkNone("blank line between statements", strings.Index(buf, "  ;\n\n")+len("  ;\n"))
	emptySemiLine := strings.Index(buf, "\n  ;  \n") + 1
	checkNone("empty semicolon line before", emptySemiLine)
	checkNone("empty semicolon line on semi", emptySemiLine+2)
	checkNone("empty semicolon line after", emptySemiLine+3)
	checkNone("trailing blank line after final stmt", len(buf))

	// Same-line empty delimiter must not unexpectedly run neighboring statements.
	sameLineEmpty := "SELECT id FROM sessions; ; SELECT name FROM hosts;"
	extraSemi := strings.Index(sameLineEmpty, "; ;") + 2
	if s, ok, err := axql.StatementAt(sameLineEmpty, extraSemi); err != nil || ok {
		t.Fatalf("cursor on same-line empty ';' ran %+v (ok=%v err=%v)", s, ok, err)
	}
	if s, ok, err := axql.StatementAt(sameLineEmpty, extraSemi+1); err != nil || ok {
		t.Fatalf("cursor right after same-line empty ';' ran %+v (ok=%v err=%v)", s, ok, err)
	}

	// Adjacent same-line statements with NO space after semicolon: cursor on ';' picks first,
	// cursor on 'S' of second picks second.
	tight := "SELECT id FROM sessions;SELECT name FROM hosts;"
	semiPos := strings.IndexByte(tight, ';')
	s0, ok0, _ := axql.StatementAt(tight, semiPos)
	s1, ok1, _ := axql.StatementAt(tight, semiPos+1)
	if !ok0 || s0.Text != "SELECT id FROM sessions" {
		t.Fatalf("tight cursor on semi = %+v", s0)
	}
	if !ok1 || s1.Text != "SELECT name FROM hosts" {
		t.Fatalf("tight cursor on next S = %+v", s1)
	}

	// Touching ";;" before immediate next SELECT: first ';' belongs to first statement,
	// second ';' is an empty delimiter (must NOT run previous statement), and 'S' of the
	// immediate next SELECT still executes that next statement.
	doubleSemi := "SELECT id FROM sessions;;SELECT name FROM hosts"
	firstSemi := strings.Index(doubleSemi, ";;")
	if s, ok, err := axql.StatementAt(doubleSemi, firstSemi); err != nil || !ok || s.Text != "SELECT id FROM sessions" {
		t.Fatalf("touching ;; first semi = %+v, ok=%v, err=%v", s, ok, err)
	}
	if s, ok, err := axql.StatementAt(doubleSemi, firstSemi+1); err != nil || ok {
		t.Fatalf("touching ;; second empty semi unexpectedly ran %+v (ok=%v err=%v)", s, ok, err)
	}
	if s, ok, err := axql.StatementAt(doubleSemi, firstSemi+2); err != nil || !ok || s.Text != "SELECT name FROM hosts" {
		t.Fatalf("touching ;; immediate next S = %+v, ok=%v, err=%v", s, ok, err)
	}

	// Spaced-before touching ";;" (space before first ';') obeys the same boundary.
	spacedDoubleSemi := "SELECT id FROM sessions ;;SELECT name FROM hosts"
	spFirst := strings.Index(spacedDoubleSemi, ";;")
	if s, ok, err := axql.StatementAt(spacedDoubleSemi, spFirst); err != nil || !ok || s.Text != "SELECT id FROM sessions" {
		t.Fatalf("spaced ;; first semi = %+v, ok=%v, err=%v", s, ok, err)
	}
	if s, ok, err := axql.StatementAt(spacedDoubleSemi, spFirst+1); err != nil || ok {
		t.Fatalf("spaced ;; second empty semi unexpectedly ran %+v (ok=%v err=%v)", s, ok, err)
	}
	if s, ok, err := axql.StatementAt(spacedDoubleSemi, spFirst+2); err != nil || !ok || s.Text != "SELECT name FROM hosts" {
		t.Fatalf("spaced ;; immediate next S = %+v, ok=%v, err=%v", s, ok, err)
	}

	// 3-byte and 4-byte Unicode mid-rune byte cursors clamp safely without splitting UTF-8.
	uni := "SELECT 'café界𠮷𐍈;ok' FROM sessions"
	for _, needle := range []string{"界", "𠮷", "𐍈"} {
		base := strings.Index(uni, needle)
		for delta := 1; delta < len(needle); delta++ {
			su, oku, erru := axql.StatementAt(uni, base+delta)
			if erru != nil || !oku || su.Text != uni {
				t.Fatalf("unicode %q +%d StatementAt = %+v, ok=%v, err=%v", needle, delta, su, oku, erru)
			}
		}
	}
	// Stray 4-byte Unicode outside quotes is preserved as statement content so Parse reports exact span.
	bad4 := "SELECT 𠮷 FROM sessions"
	badStmts, badErr := axql.SplitStatements(bad4)
	if badErr != nil || len(badStmts) != 1 || badStmts[0].Text != bad4 {
		t.Fatalf("4-byte stray rune SplitStatements = %+v, %v", badStmts, badErr)
	}
}

func TestCompleteMultiStatementSuggestionContextAndFullBufferOffsets(t *testing.T) {
	// 1. Second statement after newline suggests all statements with full-buffer Replace span.
	buf1 := "SELECT id FROM sessions;\n"
	r1 := axql.Complete(buf1, len(buf1))
	if len(r1.Candidates) != 5 || r1.Candidates[0].Label != "CREATE" || r1.Candidates[1].Label != "DELETE" || r1.Candidates[2].Label != "SELECT" || r1.Candidates[3].Label != "UPDATE" || r1.Candidates[4].Label != "WITH" {
		t.Fatalf("after ';\\n' completions = %+v, want CREATE/DELETE/SELECT/UPDATE/WITH", r1.Candidates)
	}
	if r1.Replace.Start != len(buf1) || r1.Replace.End != len(buf1) {
		t.Fatalf("after ';\\n' replace = %+v, want [%d,%d)", r1.Replace, len(buf1), len(buf1))
	}

	// 2. Immediately touching ';' with no space/newline stays quiet (no empty filler trigger).
	bufQuiet := "SELECT id FROM sessions;"
	rQuiet := axql.Complete(bufQuiet, len(bufQuiet))
	if len(rQuiet.Candidates) != 0 {
		t.Fatalf("touching ';' completions = %+v, want 0", rQuiet.Candidates)
	}

	// 3. Second statement targeting locations resolves locations fields (not sessions from stmt 1!).
	buf2 := "SELECT id FROM sessions;\nSELECT pane_ FROM locations"
	cur2 := strings.Index(buf2, "pane_") + len("pane_")
	r2 := axql.Complete(buf2, cur2)
	if len(r2.Candidates) == 0 || r2.Candidates[0].Label != "pane_count" {
		t.Fatalf("second statement locations completion = %+v, want pane_count", r2.Candidates)
	}
	applied := buf2[:r2.Replace.Start] + r2.Candidates[0].InsertText + buf2[r2.Replace.End:]
	want := "SELECT id FROM sessions;\nSELECT pane_count FROM locations"
	if applied != want {
		t.Fatalf("multi-statement replace corrupted buffer:\ngot:  %q\nwant: %q", applied, want)
	}

	// 4. First statement targeting hosts still resolves hosts fields even when sessions follows.
	buf3 := "SELECT first_ FROM hosts; SELECT id FROM sessions"
	cur3 := strings.Index(buf3, "first_") + len("first_")
	r3 := axql.Complete(buf3, cur3)
	if len(r3.Candidates) == 0 || r3.Candidates[0].Label != "first_seen" {
		t.Fatalf("first statement hosts completion = %+v, want first_seen", r3.Candidates)
	}
	applied3 := buf3[:r3.Replace.Start] + r3.Candidates[0].InsertText + buf3[r3.Replace.End:]
	if applied3 != "SELECT first_seen FROM hosts; SELECT id FROM sessions" {
		t.Fatalf("first statement replace got %q", applied3)
	}

	// 5. CREATE LOCATION followed by UPDATE sessions SET location completes cleanly.
	buf4 := "CREATE LOCATION 'axql_test';\nUPDATE sessions SET loc"
	r4 := axql.Complete(buf4, len(buf4))
	if len(r4.Candidates) != 1 || r4.Candidates[0].Label != "location" {
		t.Fatalf("CREATE+UPDATE placement completion = %+v, want [location]", r4.Candidates)
	}
	applied4 := buf4[:r4.Replace.Start] + r4.Candidates[0].InsertText + buf4[r4.Replace.End:]
	if applied4 != "CREATE LOCATION 'axql_test';\nUPDATE sessions SET location" {
		t.Fatalf("CREATE+UPDATE placement replace got %q", applied4)
	}
}
