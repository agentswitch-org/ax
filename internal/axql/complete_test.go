package axql_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
)

func candidateLabels(res axql.CompletionResult) []string {
	out := make([]string, len(res.Candidates))
	for i, c := range res.Candidates {
		out[i] = c.Label
	}
	return out
}

func applyCompletion(input string, res axql.CompletionResult, label string) (string, bool) {
	for _, c := range res.Candidates {
		if c.Label == label {
			return input[:res.Replace.Start] + c.InsertText + input[res.Replace.End:], true
		}
	}
	return "", false
}

func TestCompleteSchemaDrivenContexts(t *testing.T) {
	// 1. Start of statement.
	r := axql.Complete("", 0)
	if r.Context != "statement" || !slices.Equal(candidateLabels(r), []string{"CREATE", "DELETE", "SELECT", "UPDATE", "WITH"}) {
		t.Fatalf("start completion mismatch: %+v", r)
	}

	with := axql.Complete("WIT", 3)
	if got, ok := applyCompletion("WIT", with, "WITH"); !ok || got != "WITH" {
		t.Fatalf("WITH completion: %+v", with)
	}
	// 1b. CREATE LOCATION completion.
	rCreate := axql.Complete("CREATE ", len("CREATE "))
	if rCreate.Context != "create_target" || !slices.Equal(candidateLabels(rCreate), []string{"LOCATION"}) {
		t.Fatalf("CREATE completion mismatch: %+v", rCreate)
	}
	rCreateDone := axql.Complete("CREATE LOCATION 'axql_test' ", len("CREATE LOCATION 'axql_test' "))
	if rCreateDone.Context != "clause" || !slices.Equal(candidateLabels(rCreateDone), []string{"ON"}) {
		t.Fatalf("CREATE LOCATION trailing completion mismatch: %+v", rCreateDone)
	}
	rCreateOnDone := axql.Complete("CREATE LOCATION 'axql_test' ON 'box' ", len("CREATE LOCATION 'axql_test' ON 'box' "))
	if rCreateOnDone.Context != "statement_end" || len(rCreateOnDone.Candidates) != 0 {
		t.Fatalf("CREATE LOCATION ON trailing completion mismatch: %+v", rCreateOnDone)
	}

	// 2. Prefix replacement range at SELECT list using FROM entity discovered later in query.
	qLoc := "SELECT pa FROM locations"
	r = axql.Complete(qLoc, len("SELECT pa"))
	if r.Replace != (axql.Span{Start: 7, End: 9}) {
		t.Fatalf("unexpected replace span: %+v", r.Replace)
	}
	applied, ok := applyCompletion(qLoc, r, "pane_count")
	if !ok || applied != "SELECT pane_count FROM locations" {
		t.Fatalf("applied=%q (ok=%v), labels=%v", applied, ok, candidateLabels(r))
	}

	// 3. Qualified field completion via table alias.
	qAlias := "SELECT s.upd FROM sessions AS s"
	r = axql.Complete(qAlias, len("SELECT s.upd"))
	if r.Context != "qualified_field" || r.Replace != (axql.Span{Start: 9, End: 12}) {
		t.Fatalf("unexpected qualified completion: ctx=%q span=%+v", r.Context, r.Replace)
	}
	applied, ok = applyCompletion(qAlias, r, "updated_timestamp")
	if !ok || applied != "SELECT s.updated_timestamp FROM sessions AS s" {
		t.Fatalf("unexpected alias field completion: %q", applied)
	}

	// 4. FROM suggests both sessions and locations; UPDATE suggests only writable sessions.
	rFrom := axql.Complete("SELECT id FROM ", len("SELECT id FROM "))
	if !slices.Contains(candidateLabels(rFrom), "sessions") || !slices.Contains(candidateLabels(rFrom), "locations") {
		t.Fatalf("FROM should suggest sessions and locations, got %v", candidateLabels(rFrom))
	}

	rUpd := axql.Complete("UPDATE ", len("UPDATE "))
	if !slices.Equal(candidateLabels(rUpd), []string{"sessions"}) {
		t.Fatalf("UPDATE should only suggest writable sessions, got %v", candidateLabels(rUpd))
	}

	// 5. UPDATE SET field suggests all updatable fields, and SET status/archived suggest allowed values.
	rSetField := axql.Complete("UPDATE sessions SET ", len("UPDATE sessions SET "))
	if !slices.Equal(candidateLabels(rSetField), []string{"archived", "group", "labels", "location", "name", "status"}) {
		t.Fatalf("SET should suggest all updatable fields, got %v", candidateLabels(rSetField))
	}

	rArchVal := axql.Complete("UPDATE sessions SET archived = ", len("UPDATE sessions SET archived = "))
	if !slices.Equal(candidateLabels(rArchVal), []string{"FALSE", "TRUE"}) {
		t.Fatalf("SET archived = should suggest FALSE and TRUE, got %v", candidateLabels(rArchVal))
	}
	rArchPrefix := axql.Complete("UPDATE sessions SET archived = tr", len("UPDATE sessions SET archived = tr"))
	if !slices.Equal(candidateLabels(rArchPrefix), []string{"TRUE"}) {
		t.Fatalf("SET archived = tr should suggest TRUE, got %v", candidateLabels(rArchPrefix))
	}
	rArchQuoted := axql.Complete("UPDATE sessions SET archived = '", len("UPDATE sessions SET archived = '"))
	if len(rArchQuoted.Candidates) != 0 {
		t.Fatalf("SET archived = ' should not suggest unquoted bools inside string, got %v", candidateLabels(rArchQuoted))
	}

	// Multi-assignment metadata completions exclude already-assigned fields, location, and status.
	rMulti1 := axql.Complete("UPDATE sessions SET group = 'x', ", len("UPDATE sessions SET group = 'x', "))
	if !slices.Equal(candidateLabels(rMulti1), []string{"archived", "labels", "name"}) {
		t.Fatalf("multi-assignment after group should suggest [archived labels name], got %v", candidateLabels(rMulti1))
	}
	rMulti2 := axql.Complete("UPDATE sessions SET group = 'x', name = NULL, ", len("UPDATE sessions SET group = 'x', name = NULL, "))
	if !slices.Equal(candidateLabels(rMulti2), []string{"archived", "labels"}) {
		t.Fatalf("multi-assignment after group+name should suggest [archived labels], got %v", candidateLabels(rMulti2))
	}
	rMultiStatus := axql.Complete("UPDATE sessions SET status = 'archived', ", len("UPDATE sessions SET status = 'archived', "))
	if len(rMultiStatus.Candidates) != 0 {
		t.Fatalf("status assignment should not suggest additional fields, got %v", candidateLabels(rMultiStatus))
	}
	for _, field := range []string{"location", "name"} {
		sql := "UPDATE sessions SET " + field + " = "
		values := candidateLabels(axql.Complete(sql, len(sql)))
		if slices.Contains(values, "NULL") != (field == "name") {
			t.Fatalf("only metadata can be cleared: %s suggestions %v", sql, values)
		}
	}
	rMultiLoc := axql.Complete("UPDATE sessions SET location = 'work', ", len("UPDATE sessions SET location = 'work', "))
	if len(rMultiLoc.Candidates) != 0 {
		t.Fatalf("location assignment should not suggest additional fields, got %v", candidateLabels(rMultiLoc))
	}
	rMetaWhere := axql.Complete("UPDATE sessions SET group = 'x' WHERE harness = 'pi' ", len("UPDATE sessions SET group = 'x' WHERE harness = 'pi' "))
	if slices.Contains(candidateLabels(rMetaWhere), "ORDER BY") || slices.Contains(candidateLabels(rMetaWhere), "LIMIT") {
		t.Fatalf("metadata UPDATE WHERE must not suggest ORDER BY or LIMIT, got %v", candidateLabels(rMetaWhere))
	}

	rSetVal := axql.Complete("UPDATE sessions SET status = 'ar", len("UPDATE sessions SET status = 'ar"))
	applied, ok = applyCompletion("UPDATE sessions SET status = 'ar", rSetVal, "'archived'")
	if !ok || applied != "UPDATE sessions SET status = 'archived'" {
		t.Fatalf("SET status value completion failed: applied=%q labels=%v span=%+v", applied, candidateLabels(rSetVal), rSetVal.Replace)
	}

	// Editing inside a closed quote replaces the full literal cleanly without duplicate quotes.
	qClosedQuote := "UPDATE sessions SET status = 'cl' WHERE id = '1'"
	rClosedQuote := axql.Complete(qClosedQuote, len("UPDATE sessions SET status = 'cl"))
	applied, ok = applyCompletion(qClosedQuote, rClosedQuote, "'closed'")
	if !ok || applied != "UPDATE sessions SET status = 'closed' WHERE id = '1'" {
		t.Fatalf("closed-quote completion failed: applied=%q span=%+v", applied, rClosedQuote.Replace)
	}

	// After SET status value, UPDATE suggests ON and WHERE (and NOT LIMIT/OFFSET/ORDER BY).
	rAfterSet := axql.Complete("UPDATE sessions SET status = 'archived' ", len("UPDATE sessions SET status = 'archived' "))
	if !slices.Equal(candidateLabels(rAfterSet), []string{"ON", "WHERE"}) {
		t.Fatalf("expected ON and WHERE after UPDATE SET status value, got %v", candidateLabels(rAfterSet))
	}
	rAfterSetOn := axql.Complete("UPDATE sessions SET status = 'archived' ON 'box' ", len("UPDATE sessions SET status = 'archived' ON 'box' "))
	if !slices.Equal(candidateLabels(rAfterSetOn), []string{"WHERE"}) {
		t.Fatalf("expected only WHERE after UPDATE SET status ON host, got %v", candidateLabels(rAfterSetOn))
	}
	rStatusWhere := axql.Complete("UPDATE sessions SET status = 'archived' WHERE harness = 'pi' ", len("UPDATE sessions SET status = 'archived' WHERE harness = 'pi' "))
	if slices.Contains(candidateLabels(rStatusWhere), "ORDER BY") || slices.Contains(candidateLabels(rStatusWhere), "LIMIT") {
		t.Fatalf("SET status WHERE must not suggest ORDER BY or LIMIT, got %v", candidateLabels(rStatusWhere))
	}

	// After SET location value, UPDATE suggests ON, ORDER BY, and WHERE (not bare LIMIT or OFFSET).
	rAfterLoc := axql.Complete("UPDATE sessions SET location = 'axql_test' ", len("UPDATE sessions SET location = 'axql_test' "))
	if !slices.Equal(candidateLabels(rAfterLoc), []string{"ON", "ORDER BY", "WHERE"}) {
		t.Fatalf("expected ON, ORDER BY, and WHERE after UPDATE SET location value, got %v", candidateLabels(rAfterLoc))
	}
	rAfterLocOn := axql.Complete("UPDATE sessions SET location = 'axql_test' ON 'box' ", len("UPDATE sessions SET location = 'axql_test' ON 'box' "))
	if !slices.Equal(candidateLabels(rAfterLocOn), []string{"ORDER BY", "WHERE"}) {
		t.Fatalf("expected ORDER BY and WHERE after UPDATE SET location ON host, got %v", candidateLabels(rAfterLocOn))
	}
	rLocWhere := axql.Complete("UPDATE sessions SET location = 'axql_test' WHERE harness = 'pi' ", len("UPDATE sessions SET location = 'axql_test' WHERE harness = 'pi' "))
	if !slices.Contains(candidateLabels(rLocWhere), "ORDER BY") {
		t.Fatalf("expected ORDER BY after SET location WHERE expr, got %v", candidateLabels(rLocWhere))
	}
	rLocOrder := axql.Complete("UPDATE sessions SET location = 'axql_test' ORDER BY created_timestamp ASC ", len("UPDATE sessions SET location = 'axql_test' ORDER BY created_timestamp ASC "))
	locOrderLabels := candidateLabels(rLocOrder)
	if !slices.Contains(locOrderLabels, "LIMIT") || !slices.Contains(locOrderLabels, "NULLS LAST") || slices.Contains(locOrderLabels, "OFFSET") {
		t.Fatalf("unexpected completions after UPDATE ORDER BY ASC: %v", locOrderLabels)
	}
	rLocLimit := axql.Complete("UPDATE sessions SET location = 'axql_test' ORDER BY created_timestamp ASC LIMIT 5 ", len("UPDATE sessions SET location = 'axql_test' ORDER BY created_timestamp ASC LIMIT 5 "))
	if slices.Contains(candidateLabels(rLocLimit), "OFFSET") {
		t.Fatalf("UPDATE LIMIT must not suggest OFFSET, got %v", candidateLabels(rLocLimit))
	}

	// 6. WHERE expression suggests functions and identifiers with exact replacement range.
	qFn := "SELECT id FROM sessions WHERE updated_timestamp < CUR"
	rFn := axql.Complete(qFn, len(qFn))
	applied, ok = applyCompletion(qFn, rFn, "CURRENT_DATETIME")
	if !ok || applied != "SELECT id FROM sessions WHERE updated_timestamp < CURRENT_DATETIME()" {
		t.Fatalf("function completion failed: applied=%q labels=%v", applied, candidateLabels(rFn))
	}

	// 7. Operators after field in WHERE, and NULL/TRUE/FALSE after IS.
	rOp := axql.Complete("SELECT id FROM sessions WHERE harness ", len("SELECT id FROM sessions WHERE harness "))
	labels := candidateLabels(rOp)
	for _, want := range []string{"=", "LIKE", "ILIKE", "IN", "IS NULL", "AND", "OR", "ORDER BY", "LIMIT"} {
		if !slices.Contains(labels, want) {
			t.Fatalf("expected %q in WHERE operator completions, got %v", want, labels)
		}
	}

	rIs := axql.Complete("SELECT id FROM sessions WHERE location IS ", len("SELECT id FROM sessions WHERE location IS "))
	if !slices.Contains(candidateLabels(rIs), "NULL") || !slices.Contains(candidateLabels(rIs), "NOT NULL") {
		t.Fatalf("expected NULL/NOT NULL after IS, got %v", candidateLabels(rIs))
	}

	// 8. ORDER BY includes SELECT aliases and directions.
	qOrder := "SELECT id AS session_ref FROM sessions ORDER BY sess"
	rOrder := axql.Complete(qOrder, len(qOrder))
	if !slices.Contains(candidateLabels(rOrder), "session_ref") {
		t.Fatalf("ORDER BY should suggest SELECT alias session_ref, got %v", candidateLabels(rOrder))
	}

	rAfterDesc := axql.Complete("SELECT id FROM sessions ORDER BY updated_timestamp DESC ", len("SELECT id FROM sessions ORDER BY updated_timestamp DESC "))
	if slices.Contains(candidateLabels(rAfterDesc), "ASC") || !slices.Contains(candidateLabels(rAfterDesc), "NULLS LAST") {
		t.Fatalf("unexpected candidates after DESC: %v", candidateLabels(rAfterDesc))
	}

	// 9. Mid-UTF8 cursor clamping & oversized input safety.
	utf8Query := "SELECT id FROM sessions WHERE description = 'café' AND har"
	midRune := strings.Index(utf8Query, "é") + 1
	rUTF8 := axql.Complete(utf8Query, midRune)
	if rUTF8.Replace.Start != midRune-1 || rUTF8.Replace.End != midRune-1 {
		t.Fatalf("expected UTF-8 boundary alignment to %d, got %+v", midRune-1, rUTF8.Replace)
	}
	rBig := axql.Complete(strings.Repeat("a", 20000), 100)
	if rBig.Context != "limit" || len(rBig.Candidates) != 0 {
		t.Fatalf("oversized input completion should fail closed: %+v", rBig)
	}
}

func TestCompleteAliasEligibilityMatchesTypeChecker(t *testing.T) {
	// 1. GROUP BY excludes aggregate, scalar-wrapped aggregate, window, duration,
	// ambiguous duplicate, and source-field-colliding aliases; keeps valid non-agg aliases.
	qGroup := `SELECT harness AS agent_kind,
		LOWER(harness) norm_agent,
		COUNT(*) AS total_rows,
		COUNT(*) + 1 AS total_plus_one,
		COALESCE(AVG(in_tokens), 0) AS avg_tokens,
		MAX_BY(id, updated_timestamp) AS latest_key,
		ROW_NUMBER() OVER (PARTITION BY harness ORDER BY id) AS row_rank,
		ROW_NUMBER() OVER (ORDER BY id) + 1 AS row_rank_plus_one,
		HOURS(1) AS dur_span,
		status AS dup_alias,
		harness AS DUP_ALIAS
		FROM sessions GROUP BY `
	rGroup := axql.Complete(qGroup, len(qGroup))
	groupLabels := candidateLabels(rGroup)
	for _, want := range []string{"agent_kind", "norm_agent"} {
		if !slices.Contains(groupLabels, want) {
			t.Errorf("GROUP BY missing eligible alias %q; got %v", want, groupLabels)
		}
	}
	for _, forbid := range []string{
		"total_rows", "total_plus_one", "avg_tokens", "latest_key",
		"row_rank", "row_rank_plus_one", "dur_span", "dup_alias", "DUP_ALIAS",
	} {
		if slices.Contains(groupLabels, forbid) {
			t.Errorf("GROUP BY offered unexecutable alias %q; got %v", forbid, groupLabels)
		}
	}

	// 2. HAVING allows non-window plain & aggregate aliases, excludes window & ambiguous aliases.
	qHaving := `SELECT harness AS agent_kind,
		COUNT(*) AS total_rows,
		ROW_NUMBER() OVER (ORDER BY COUNT(*)) AS row_rank,
		status AS dup_alias,
		harness AS dup_alias
		FROM sessions GROUP BY agent_kind HAVING `
	rHaving := axql.Complete(qHaving, len(qHaving))
	havingLabels := candidateLabels(rHaving)
	for _, want := range []string{"agent_kind", "total_rows"} {
		if !slices.Contains(havingLabels, want) {
			t.Errorf("HAVING missing eligible alias %q; got %v", want, havingLabels)
		}
	}
	for _, forbid := range []string{"row_rank", "dup_alias"} {
		if slices.Contains(havingLabels, forbid) {
			t.Errorf("HAVING offered unexecutable alias %q; got %v", forbid, havingLabels)
		}
	}

	// 3. QUALIFY and ORDER BY allow unambiguous plain, aggregate, and window aliases, excluding ambiguous ones.
	for _, suffix := range []string{"QUALIFY ", "ORDER BY "} {
		q := `SELECT harness AS agent_kind,
			COUNT(*) AS total_rows,
			ROW_NUMBER() OVER (ORDER BY COUNT(*)) AS row_rank,
			status AS dup_alias,
			harness AS dup_alias
			FROM sessions GROUP BY agent_kind ` + suffix
		labels := candidateLabels(axql.Complete(q, len(q)))
		for _, want := range []string{"agent_kind", "total_rows", "row_rank"} {
			if !slices.Contains(labels, want) {
				t.Errorf("%smissing eligible alias %q; got %v", suffix, want, labels)
			}
		}
		if slices.Contains(labels, "dup_alias") {
			t.Errorf("%soffered ambiguous alias dup_alias; got %v", suffix, labels)
		}
	}

	// 4. Multi-source JOIN: alias colliding with ambiguous field ("id") is excluded in GROUP BY
	// (type checker raises ERR_AMBIGUOUS_FIELD before alias fallback) while qualified s.id/l.id
	// are offered; in ORDER BY the unambiguous SELECT alias wins and IS offered.
	qJoinGroup := "SELECT s.id AS id, COUNT(*) AS n FROM sessions s JOIN locations l ON s.location_id = l.id GROUP BY "
	jgLabels := candidateLabels(axql.Complete(qJoinGroup, len(qJoinGroup)))
	if slices.Contains(jgLabels, "id") {
		t.Errorf("GROUP BY offered bare ambiguous field-colliding alias 'id'; got %v", jgLabels)
	}
	if !slices.Contains(jgLabels, "s.id") || !slices.Contains(jgLabels, "l.id") {
		t.Errorf("GROUP BY missing qualified s.id/l.id; got %v", jgLabels)
	}
	qJoinOrder := "SELECT s.id AS id, COUNT(*) AS n FROM sessions s JOIN locations l ON s.location_id = l.id GROUP BY s.id ORDER BY "
	joLabels := candidateLabels(axql.Complete(qJoinOrder, len(qJoinOrder)))
	if !slices.Contains(joLabels, "id") || !slices.Contains(joLabels, "n") {
		t.Errorf("ORDER BY missing SELECT aliases id/n; got %v", joLabels)
	}

	// 5. Incomplete / no-FROM and mid-edit broken-expr queries still filter aggregate & window aliases in GROUP BY.
	qNoFrom := "SELECT harness AS agent_kind, COUNT(*) AS n, ROW_NUMBER() OVER (ORDER BY id) AS rn GROUP BY "
	nfLabels := candidateLabels(axql.Complete(qNoFrom, len(qNoFrom)))
	if !slices.Contains(nfLabels, "agent_kind") || slices.Contains(nfLabels, "n") || slices.Contains(nfLabels, "rn") {
		t.Errorf("no-FROM GROUP BY alias filtering mismatch: %v", nfLabels)
	}
	qBrokenExpr := "SELECT harness AS agent_kind, COUNT( + ) AS bad_agg, ROW_NUMBER() OVER ( + ) AS bad_win FROM sessions GROUP BY "
	beLabels := candidateLabels(axql.Complete(qBrokenExpr, len(qBrokenExpr)))
	if !slices.Contains(beLabels, "agent_kind") || slices.Contains(beLabels, "bad_agg") || slices.Contains(beLabels, "bad_win") {
		t.Errorf("broken-expr GROUP BY alias filtering mismatch: %v", beLabels)
	}
}

func TestCompletePreservesSQLQuotingAndExecutesSuggestedQueries(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	snap, err := axql.NewSnapshot(axql.SnapshotInput{
		Now: now,
		Sessions: []axql.Row{
			{

				axql.SessionFieldID:         "s1",
				axql.SessionFieldHarness:    "claude",
				axql.SessionFieldStatus:     "live",
				axql.SessionFieldInTokens:   int64(300),
				axql.SessionFieldLocationID: "loc:1",
				axql.SessionFieldLive:       true,
			},
			{

				axql.SessionFieldID:         "s2",
				axql.SessionFieldHarness:    "claude",
				axql.SessionFieldStatus:     "dormant",
				axql.SessionFieldInTokens:   int64(100),
				axql.SessionFieldLocationID: "loc:1",
				axql.SessionFieldLive:       false,
			},
			{

				axql.SessionFieldID:       "s3",
				axql.SessionFieldHarness:  "codex",
				axql.SessionFieldStatus:   "dormant",
				axql.SessionFieldInTokens: int64(200),
				axql.SessionFieldLive:     false,
			},
		},
		Locations: []axql.Row{
			{
				axql.LocationFieldID:   "loc:1",
				axql.LocationFieldPath: "work / api",
				axql.LocationFieldKind: "concrete",
				axql.LocationFieldLive: true,
			},
		},
	})
	if err != nil {
		t.Fatalf("NewSnapshot: %v", err)
	}

	mustParseAndRun := func(sql string, wantRows int) *axql.Result {
		t.Helper()
		q, err := axql.Parse(sql)
		if err != nil {
			t.Fatalf("suggested query failed Parse(%q): %v", sql, err)
		}
		res, err := axql.Run(context.Background(), snap, q, axql.RunOptions{Now: now})
		if err != nil {
			t.Fatalf("suggested query failed Run(%q): %v", sql, err)
		}
		if len(res.Rows) != wantRows {
			t.Fatalf("Run(%q) rows = %d, want %d", sql, len(res.Rows), wantRows)
		}
		return res
	}

	// 1. Whitespace, reserved keyword, and embedded double-quote aliases across GROUP BY -> HAVING -> ORDER BY.
	baseAgg := `SELECT harness AS "agent type", COUNT(*) AS "order", SUM(in_tokens) AS "total ""tokens""" FROM sessions `
	rGB := axql.Complete(baseAgg+"GROUP BY ", len(baseAgg+"GROUP BY "))
	gbLabels := candidateLabels(rGB)
	if !slices.Contains(gbLabels, `"agent type"`) {
		t.Fatalf("GROUP BY missing quoted alias \"agent type\": %v", gbLabels)
	}
	if slices.Contains(gbLabels, `"order"`) || slices.Contains(gbLabels, `"total ""tokens"""`) {
		t.Fatalf("GROUP BY leaked aggregate quoted alias: %v", gbLabels)
	}
	withGB, ok := applyCompletion(baseAgg+"GROUP BY ", rGB, `"agent type"`)
	if !ok {
		t.Fatalf("failed to apply \"agent type\"")
	}

	// Quoted prefix ("ag), unquoted prefix (ag), and editing inside closed quotes ("ag") all produce valid SQL.
	for _, tc := range []struct {
		query  string
		cursor int
		want   string
	}{
		{baseAgg + `GROUP BY "ag`, len(baseAgg + `GROUP BY "ag`), withGB},
		{baseAgg + `GROUP BY ag`, len(baseAgg + `GROUP BY ag`), withGB},
		{baseAgg + `GROUP BY "ag"`, len(baseAgg + `GROUP BY "ag`), withGB},
	} {
		r := axql.Complete(tc.query, tc.cursor)
		got, ok := applyCompletion(tc.query, r, `"agent type"`)
		if !ok || got != tc.want {
			t.Errorf("prefix completion(%q, %d) = %q (ok=%v), want %q (labels=%v)", tc.query, tc.cursor, got, ok, tc.want, candidateLabels(r))
		}
	}

	// HAVING completes reserved-keyword alias "order" (both empty prefix and quoted prefix "or).
	rHav := axql.Complete(withGB+` HAVING "or`, len(withGB+` HAVING "or`))
	withHav, ok := applyCompletion(withGB+` HAVING "or`, rHav, `"order"`)
	if !ok {
		t.Fatalf("HAVING missing \"order\" for quoted prefix: %v", candidateLabels(rHav))
	}
	withHav += " >= 1"

	// ORDER BY completes embedded-quote alias "total ""tokens""" (including prefix with escaped quote "total "").
	rOrd := axql.Complete(withHav+` ORDER BY "total ""`, len(withHav+` ORDER BY "total ""`))
	fullAggSQL, ok := applyCompletion(withHav+` ORDER BY "total ""`, rOrd, `"total ""tokens"""`)
	if !ok {
		t.Fatalf("ORDER BY missing embedded-quote alias: %v", candidateLabels(rOrd))
	}
	fullAggSQL += " DESC"
	aggRes := mustParseAndRun(fullAggSQL, 2)
	if aggRes.Rows[0].Values[0] != "claude" || aggRes.Rows[0].Values[1] != int64(2) || aggRes.Rows[0].Values[2] != int64(400) {
		t.Fatalf("unexpected aggregate row[0]: %+v", aggRes.Rows[0].Values)
	}

	// 2. Quoted reserved-keyword GROUP BY alias ("select") executes cleanly.
	qKw := `SELECT harness AS "select", COUNT(*) AS n FROM sessions GROUP BY "sel`
	rKw := axql.Complete(qKw, len(qKw))
	kwSQL, ok := applyCompletion(qKw, rKw, `"select"`)
	if !ok {
		t.Fatalf("GROUP BY missing quoted keyword alias \"select\": %v", candidateLabels(rKw))
	}
	mustParseAndRun(kwSQL, 2)

	// 3. Quoted window alias is excluded from GROUP BY & HAVING, offered & executable in QUALIFY and ORDER BY.
	qWin := `SELECT id, ROW_NUMBER() OVER (PARTITION BY harness ORDER BY id) AS "row ""num""" FROM sessions `
	if slices.Contains(candidateLabels(axql.Complete(qWin+"GROUP BY ", len(qWin+"GROUP BY "))), `"row ""num"""`) {
		t.Fatal(`GROUP BY leaked window alias "row ""num"""`)
	}
	if slices.Contains(candidateLabels(axql.Complete(qWin+"HAVING ", len(qWin+"HAVING "))), `"row ""num"""`) {
		t.Fatal(`HAVING leaked window alias "row ""num"""`)
	}
	rQual := axql.Complete(qWin+`QUALIFY "row `, len(qWin+`QUALIFY "row `))
	qualSQL, ok := applyCompletion(qWin+`QUALIFY "row `, rQual, `"row ""num"""`)
	if !ok {
		t.Fatalf("QUALIFY missing window alias: %v", candidateLabels(rQual))
	}
	qualSQL += " = 1 ORDER BY "
	rWinOrd := axql.Complete(qualSQL, len(qualSQL))
	qualSQL, ok = applyCompletion(qualSQL, rWinOrd, `"row ""num"""`)
	if !ok {
		t.Fatalf("ORDER BY missing window alias: %v", candidateLabels(rWinOrd))
	}
	mustParseAndRun(qualSQL, 2)

	// 4. Quoted table aliases (whitespace, embedded quotes, reserved keyword) preserve quoting in JOIN completions.
	for _, tc := range []struct {
		aliasSQL  string
		wantQual  string
		quotePref string
		unqPref   string
	}{
		{`"display area"`, `"display area".id`, `"dis`, `display`},
		{`"loc ""1"""`, `"loc ""1""".id`, `"loc ""`, `loc`},
		{`"select"`, `"select".id`, `"sel`, `select`},
	} {
		qJoin := `SELECT s.id, ` + tc.aliasSQL + `.path FROM sessions AS s JOIN locations AS ` + tc.aliasSQL + ` ON s.location_id = `
		rJoin := axql.Complete(qJoin, len(qJoin))
		joinSQL, ok := applyCompletion(qJoin, rJoin, tc.wantQual)
		if !ok {
			t.Fatalf("JOIN ON missing %q; got %v", tc.wantQual, candidateLabels(rJoin))
		}
		res := mustParseAndRun(joinSQL, 2)
		if res.Rows[0].Values[1] != "work / api" {
			t.Fatalf("unexpected join row[0] for %s: %+v", tc.aliasSQL, res.Rows[0].Values)
		}

		// Quoted prefix and unquoted prefix both insert properly quoted qualified field.
		for _, pref := range []string{tc.quotePref, tc.unqPref} {
			qp := qJoin + pref
			rp := axql.Complete(qp, len(qp))
			got, ok := applyCompletion(qp, rp, tc.wantQual)
			if !ok || got != joinSQL {
				t.Errorf("JOIN ON prefix %q -> %q (ok=%v), want %q (labels=%v)", pref, got, ok, joinSQL, candidateLabels(rp))
			}
		}

		// Dot-qualified field access after quoted table alias.
		qDot := `SELECT ` + tc.aliasSQL + `.i FROM locations AS ` + tc.aliasSQL
		rDot := axql.Complete(qDot, len(`SELECT `+tc.aliasSQL+`.i`))
		dotSQL, ok := applyCompletion(qDot, rDot, "id")
		if !ok {
			t.Fatalf("dot completion after %s failed: %v", tc.aliasSQL, candidateLabels(rDot))
		}
		mustParseAndRun(dotSQL, 1)
	}
}
