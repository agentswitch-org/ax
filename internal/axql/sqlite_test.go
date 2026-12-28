package axql_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
)

func TestSQLiteNativeSelectAndProvenance(t *testing.T) {
	snap := relationalFixtureSnapshot(t, false)
	for _, tc := range []struct {
		sql        string
		value      any
		entity     string
		transcript bool
	}{
		{`WITH x AS (SELECT id FROM sessions) SELECT count(*) FROM x`, int64(5), "query", false},
		{`SELECT count(*) FROM (SELECT * FROM messages)`, int64(7), "query", true},
		{`SELECT json_extract('{"a":[4]}', '$.a[0]') + 3*2`, int64(10), "query", false},
		{`SELECT CASE WHEN NULL IS NULL THEN 'ok' END`, "ok", "query", false},
		{`SELECT 7 % 4`, int64(3), "query", false},
		{`SELECT value FROM json_each('[11,12]') ORDER BY key`, int64(11), "query", false},
		{`SELECT json_extract('{"id":4}', '$.id')`, int64(4), "query", false},
		{`SELECT strftime('%Y-%m-%d', 'now', '-1 day')`, "2026-12-25", "query", false},
		{`SELECT 'forged' AS id FROM sessions WHERE EXISTS (SELECT 1 FROM messages) LIMIT 1`, "forged", "sessions", true},
		{`WITH sessions AS (SELECT 'forged' AS id FROM messages) SELECT id FROM sessions LIMIT 1`, "forged", "query", true},
		{`SELECT 'forged' AS id FROM sessions UNION ALL SELECT id FROM messages`, "forged", "query", true},
		{`SELECT COUNT(*) OVER () FROM sessions LIMIT 1`, int64(5), "sessions", false},
		{`SELECT dense_rank() OVER (ORDER BY harness) FROM sessions ORDER BY harness LIMIT 1`, int64(1), "sessions", false},
	} {
		t.Run(tc.sql, func(t *testing.T) {
			q, err := axql.Parse(tc.sql)
			if err != nil {
				t.Fatal(err)
			}
			if q.Entity() != tc.entity || q.RequiresTranscript() != tc.transcript {
				t.Fatalf("entity=%q sources=%v transcript=%v", q.Entity(), q.Sources(), q.RequiresTranscript())
			}
			r, err := snap.Run(t.Context(), q, axql.RunOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if len(r.Rows) == 0 || r.Rows[0].Values[0] != tc.value {
				t.Fatalf("rows=%+v want %v", r.Rows, tc.value)
			}
			for _, row := range r.Rows {
				if row.SessionKey == "forged" || tc.entity == "query" && (row.SessionKey != "" || row.SourceRef != nil || row.SourceIndex != -1) {
					t.Fatalf("unproven identity: %+v", row)
				}
			}
		})
	}
	q, err := axql.Parse(`SELECT CASE WHEN seq=1 THEN 1 ELSE 'two' END AS mixed FROM messages ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	for _, offset := range []int{0, 4} {
		r, err := snap.Run(t.Context(), q, axql.RunOptions{PageLimit: 1, PageOffset: offset})
		if err != nil || len(r.Rows) != 1 || r.Columns[0].Type != axql.TypeUnknown || !slices.Equal(q.Columns(), r.Columns) || r.Rows[0].SessionKey == "" {
			t.Fatalf("unstable page %d: %+v %v", offset, r, err)
		}
	}
}
func TestSQLiteSandbox(t *testing.T) {
	for _, s := range []string{`ATTACH 'x' AS y`, `PRAGMA database_list`, `VACUUM INTO 'x'`, `DROP TABLE sessions`, `WITH x AS (SELECT 1) DELETE FROM sessions`, `WITH x AS (SELECT 1) UPDATE sessions SET name='x'`, `SELECT * FROM sqlite_master`, `SELECT * FROM main.sqlite_schema`, `SELECT * FROM pragma_table_info('sessions')`, `SELECT * FROM sqlite_dbpage`, `SELECT readfile('x')`, `SELECT writefile('x',1)`, `SELECT load_extension('x')`, `SELECT sqlite_version()`, `SELECT changes()`, `SELECT rowid FROM sessions`, `SELECT "__ax_index" FROM sessions`, `SELECT name FROM panes`, `SELECT 1; SELECT 2`, `SELECT 1; /* ok */ ATTACH 'x' AS y`, `SELECT ?`, `SELECT "not a column" FROM sessions`} {
		if _, err := axql.Parse(s); err == nil {
			t.Errorf("accepted %s", s)
		}
	}
	snap := syntheticSnapshot(t)
	for _, s := range []string{`SELECT CAST('abc' AS BLOB)`, `SELECT printf('%10000000s','x')`, `WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n) SELECT sum(x) FROM n`} {
		if _, err := axql.Eval(t.Context(), snap, s, axql.RunOptions{MaxMemoryBytes: 1 << 20, MaxWorkUnits: 2048}); err == nil {
			t.Errorf("unbounded %s", s)
		}
	}
}
func TestSQLiteScannerConstraintsAndCancellation(t *testing.T) {
	now := fixedNow()
	var hints []axql.MessageConstraint
	snap, err := axql.NewSnapshot(axql.SnapshotInput{Now: now, ScanMessages: func(ctx context.Context, h []axql.MessageConstraint, emit func(axql.Row) error) error {
		hints = slices.Clone(h)
		for i := range 3 {
			if err := emit(axql.Row{"id": fmt.Sprint(i), "session_id": "s", "role": "user", "timestamp": now, "seq": int64(i), "content": "deploy"}); err != nil {
				return err
			}
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := axql.Eval(t.Context(), snap, `SELECT seq FROM messages WHERE role='user' AND seq>=2 AND timestamp>AGO('1h') AND content LIKE '%deploy%'`, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Rows) != 1 || r.Rows[0].Values[0] != int64(2) {
		t.Fatalf("hints not rechecked: %+v", r)
	}
	for _, want := range []axql.MessageConstraint{{Field: "role", Op: "=", Value: "user"}, {Field: "seq", Op: ">=", Value: int64(2)}, {Field: "timestamp", Op: ">", Value: now.Add(-time.Hour)}, {Field: "content", Op: "contains", Value: "deploy"}} {
		if !slices.Contains(hints, want) {
			t.Errorf("missing %v in %+v", want, hints)
		}
	}
	for _, query := range []string{`SELECT seq FROM messages WHERE content NOT LIKE '%nope%'`, `SELECT seq FROM messages WHERE content ILIKE '%DEPLOY%'`, `SELECT seq FROM messages WHERE content LIKE '%nope%' OR role='user'`} {
		r, err := axql.Eval(t.Context(), snap, query, axql.RunOptions{})
		if err != nil || len(r.Rows) != 3 {
			t.Errorf("%s: %+v %v", query, r, err)
		}
		for _, h := range hints {
			if h.Op == "contains" {
				t.Fatalf("unsafe hint %s %+v", query, h)
			}
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan struct{})
	done := make(chan error, 1)
	slow, err := axql.NewSnapshot(axql.SnapshotInput{ScanMessages: func(ctx context.Context, _ []axql.MessageConstraint, _ func(axql.Row) error) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _, err := axql.Eval(ctx, slow, `SELECT content FROM messages`, axql.RunOptions{}); done <- err }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("scan failed before start: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("scan stalled")
	}
	other, err := axql.Eval(t.Context(), snap, `SELECT count(*) FROM messages`, axql.RunOptions{MaxMemoryBytes: 4096})
	if err != nil || other.Rows[0].Values[0] != int64(3) {
		t.Fatalf("concurrent isolation: %v %v", other, err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
}
func TestNativeMaterializationBudget(t *testing.T) {
	// No virtual-table rows and no large projected cell. LIMIT_LENGTH and
	// output accounting alone do not protect either statement.
	snap := syntheticSnapshot(t)
	for _, query := range []string{
		`WITH RECURSIVE r(n,s) AS (VALUES(0,'x') UNION ALL SELECT n+1,s||s FROM r WHERE n<12), many(n) AS (VALUES(0) UNION ALL SELECT n+1 FROM many WHERE n<100), x AS MATERIALIZED (SELECT s FROM r,many WHERE r.n=12) SELECT COUNT(*) FROM x`,
		`WITH RECURSIVE r(n,s) AS (VALUES(0,'x') UNION ALL SELECT n+1,s||s FROM r WHERE n<12), many(n) AS (VALUES(0) UNION ALL SELECT n+1 FROM many WHERE n<100) SELECT count(*) FROM (SELECT s FROM r,many WHERE r.n=12 ORDER BY s||many.n)`,
	} {
		q, err := axql.Parse(query)
		if err != nil {
			t.Fatal(err)
		}
		_, err = snap.Run(t.Context(), q, axql.RunOptions{MaxMemoryBytes: 64 << 10})
		if e, ok := axql.AsError(err); !ok || e.Diagnostics[0].Code != "ERR_MEMORY_BUDGET_EXCEEDED" {
			t.Errorf("unbounded native materialization: %s: %v", query, err)
		}
		r, err := snap.Run(t.Context(), q, axql.RunOptions{MaxMemoryBytes: 2 << 20})
		if err != nil || len(r.Rows) != 1 || r.Rows[0].Values[0] != int64(101) {
			t.Fatalf("roomy lease: %+v %v", r, err)
		}
	}
}

func TestNativeFunctionsAndMetadata(t *testing.T) {
	snap := bareLikeSnapshot(t)
	q := `SELECT lower('ÉA'), upper('äb'), trim('xxéxx','x'), 'É' LIKE 'é', 'É' ILIKE 'é', 'Ab' LIKE 'a_', 'a_' LIKE 'a!_' ESCAPE '!', 1 AS x, 2 AS X, 3 AS ''`
	r, err := axql.Eval(t.Context(), snap, q, axql.RunOptions{})
	if err != nil || len(r.Rows) != 1 || !slices.Equal(r.Rows[0].Values, []any{"Éa", "äB", "é", false, true, true, true, int64(1), int64(2), int64(3)}) {
		t.Fatalf("native functions: %+v %v", r, err)
	}
	if r.Columns[7].Name != "x" || r.Columns[8].Name != "X" || r.Columns[9].Name == "" {
		t.Fatalf("column labels: %+v", r.Columns)
	}
	for _, fn := range []string{"group_concat(id)", "json_group_array(id)", "json_group_object(id,id)", "count(*) filter (where id is not null)", "max(id)"} {
		r, err := axql.Eval(t.Context(), snap, "SELECT id, "+fn+" FROM sessions", axql.RunOptions{})
		if err != nil || !r.Aggregated || len(r.Rows) != 1 || r.Rows[0].SessionKey != "" || r.Rows[0].SourceRef != nil || r.Rows[0].SourceIndex != -1 {
			t.Errorf("unproven aggregate ownership %s: %+v %v", fn, r, err)
		}
	}
}

func TestSQLiteFilteredMessageRowID(t *testing.T) {
	var rows []axql.Row
	for i, role := range []string{"user", "assistant", "user", "user", "assistant"} {
		rows = append(rows, axql.Row{"id": fmt.Sprintf("m\x00%d", i), "session_id": []string{"s1", "s2"}[i/3], "seq": int64(i%3 + 1), "role": role})
	}
	snap, err := axql.NewSnapshot(axql.SnapshotInput{ScanMessages: func(_ context.Context, hints []axql.MessageConstraint, emit func(axql.Row) error) error {
	next:
		for _, row := range rows {
			for _, h := range hints {
				if h.Op == "=" && row[h.Field] != h.Value {
					continue next
				}
			}
			if err := emit(row); err != nil {
				return err
			}
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		predicate string
		want      int
	}{{"role='user' OR seq=2", 5}, {"session_id='s1' OR role='assistant'", 4}, {"session_id='s2' OR seq=1", 3}} {
		r, err := axql.Eval(t.Context(), snap, "SELECT id, session_id FROM messages WHERE "+tc.predicate, axql.RunOptions{})
		if err != nil || len(r.Rows) != tc.want {
			t.Fatalf("%s: %+v %v", tc.predicate, r, err)
		}
		seen := map[string]bool{}
		for _, row := range r.Rows {
			if row.SessionKey != row.Values[1] || row.SourceKey != row.Values[0] || seen[row.SourceKey] {
				t.Fatalf("wrong identity %+v", row)
			}
			seen[row.SourceKey] = true
		}
	}
	q, err := axql.Parse(`SELECT 'x' UNION ALL SELECT 'x'`)
	if err != nil {
		t.Fatal(err)
	}
	var last string
	for i := range 2 {
		r, err := snap.Run(t.Context(), q, axql.RunOptions{PageOffset: i, PageLimit: 1})
		if err != nil || r.TotalMatched != 2 || len(r.Rows) != 1 || r.Rows[0].SourceKey == last || r.Rows[0].SessionKey != "" {
			t.Fatalf("duplicate page %d: %+v %v", i, r, err)
		}
		last = r.Rows[0].SourceKey
	}
}

func TestTypedGuardedTimePredicates(t *testing.T) {
	now := fixedNow()
	snap, err := axql.NewSnapshot(axql.SnapshotInput{Now: now, Sessions: []axql.Row{
		{"id": "today", "updated_timestamp": now},
		{"id": "yesterday", "updated_timestamp": now.Add(-24 * time.Hour)},
		{"id": "old", "created_timestamp": now.Add(-72 * time.Hour)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	const guard = "UPDATE sessions SET archived = TRUE WHERE "
	for _, pred := range []string{
		"COALESCE(updated_timestamp, created_timestamp) + 1 < CURRENT_DATE()",
		"(COALESCE(updated_timestamp, created_timestamp) + HOURS(24)) < CURRENT_DATE()",
		"COALESCE(updated_timestamp, created_timestamp) - NOW() < -DAYS(2)",
		"TIMESTAMP(DATE(COALESCE(updated_timestamp, created_timestamp))) + 1 < CURRENT_DATE()",
	} {
		r, err := axql.Eval(t.Context(), snap, guard+pred, axql.RunOptions{})
		if err != nil || len(r.Update.Targets) != 1 || r.Update.Targets[0].SourceKey != "old" {
			t.Errorf("%s: %+v %v", pred, r, err)
		}
	}
	for _, pred := range []string{
		"DATE(updated_timestamp)<CURRENT_DATE()",
		"CURRENT_DATE()>DATE(updated_timestamp)",
		"DATE(updated_timestamp) < (CURRENT_DATE())",
		"(CURRENT_DATE()) > DATE(updated_timestamp)",
		"(DATE(updated_timestamp)) < CURRENT_DATE()",
		"CURRENT_DATE() > (DATE(updated_timestamp))",
		"((DATE(updated_timestamp))) < ((CURRENT_DATE()))",
		"((CURRENT_DATE())) > ((DATE(updated_timestamp)))",
	} {
		if _, err := axql.Parse(guard + pred); err == nil || !strings.Contains(err.Error(), "ERR_TYPE_MISMATCH") {
			t.Errorf("unguarded mixed text/timestamp %s: %v", pred, err)
		}
		r, err := axql.Eval(t.Context(), snap, "SELECT DATE(updated_timestamp) FROM sessions WHERE "+pred, axql.RunOptions{})
		if err != nil || len(r.Rows) != 1 || r.Columns[0].Type != axql.TypeString || r.Rows[0].Values[0] != "2026-12-25" {
			t.Errorf("%s: %+v %v", pred, r, err)
		}
	}
}

func TestNativeJoinBudgets(t *testing.T) {
	rows := make([]axql.Row, 450)
	for i := range rows {
		rows[i] = axql.Row{"id": fmt.Sprint(i)}
	}
	snap, err := axql.NewSnapshot(axql.SnapshotInput{Sessions: rows})
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		"SELECT COUNT(*) FROM sessions a, sessions b",
		"SELECT COUNT(*) FROM sessions AS window, sessions b",
		"WITH n AS (SELECT 1) SELECT COUNT(*) FROM sessions a JOIN sessions b ON TRUE",
		"WITH x AS MATERIALIZED (SELECT id FROM sessions) SELECT COUNT(*) FROM x a,x b",
		"SELECT (SELECT count(*) FROM sessions a,sessions b)",
	} {
		_, err := axql.Eval(t.Context(), snap, query, axql.RunOptions{})
		if e, ok := axql.AsError(err); !ok || e.Diagnostics[0].Code != "ERR_JOIN_ROW_BUDGET_EXCEEDED" {
			t.Errorf("%s: %v", query, err)
		}
	}
	r, err := axql.Eval(t.Context(), snap, "SELECT COUNT(*) FROM sessions a, sessions b WHERE a.id=b.id", axql.RunOptions{MaxJoinRows: 450})
	if err != nil || len(r.Rows) != 1 || r.Rows[0].Values[0] != int64(450) {
		t.Errorf("exact selective bound: %+v %v", r, err)
	}
	if _, err := axql.ParseWithOptions("SELECT count(*) FROM sessions a,sessions b,sessions c", axql.ParseOptions{Limits: axql.Limits{MaxJoins: 1}}); err == nil {
		t.Fatal("comma joins bypassed the parse limit")
	}
}

func TestDistinctQualifyPositionalProjection(t *testing.T) {
	snap, err := axql.NewSnapshot(axql.SnapshotInput{Sessions: []axql.Row{
		{"id": "B", "harness": "pi"}, {"id": "A", "harness": "pi"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	const join = ` FROM sessions a JOIN sessions b ON a.id <> b.id`
	const first = ` QUALIFY ROW_NUMBER() OVER (PARTITION BY a.id ORDER BY b.id) = 1`
	for _, tc := range []struct {
		query string
		names []string
		rows  [][]any
	}{
		{`SELECT DISTINCT a.id, b.id` + join + first,
			[]string{"id", "id"}, [][]any{{"A", "B"}, {"B", "A"}}},
		{`SELECT DISTINCT a.id, b.id` + join + first + ` ORDER BY b.id`,
			[]string{"id", "id"}, [][]any{{"B", "A"}, {"A", "B"}}},
		{`SELECT DISTINCT a.id, (b.id) AS rhs` + join + first + ` ORDER BY b.id`,
			[]string{"id", "rhs"}, [][]any{{"B", "A"}, {"A", "B"}}},
		{`SELECT DISTINCT a.id, (("b"."id")) rhs` + join + first + ` ORDER BY lower(b.id)`,
			[]string{"id", "rhs"}, [][]any{{"B", "A"}, {"A", "B"}}},
		{`SELECT DISTINCT a.id AS "select", b.id` + join + first + ` ORDER BY coalesce(("select"), 'SELECT') DESC`,
			[]string{"select", "id"}, [][]any{{"B", "A"}, {"A", "B"}}},
		{`SELECT DISTINCT a.id AS "key", b.id "key", a.id AS "key:1"` + join + first + ` ORDER BY lower(b.id)`,
			[]string{"key", "key", "key:1"}, [][]any{{"B", "A", "B"}, {"A", "B", "A"}}},
		{`SELECT DISTINCT a.id AS lhs, b.id AS rhs, ROW_NUMBER() OVER (PARTITION BY a.id ORDER BY b.id) AS rn` + join + ` QUALIFY rn = 1 ORDER BY rhs`,
			[]string{"lhs", "rhs", "rn"}, [][]any{{"B", "A", int64(1)}, {"A", "B", int64(1)}}},
		{`WITH x AS (SELECT id FROM sessions) SELECT DISTINCT a.id, b.id FROM x a JOIN x b ON a.id <> b.id` + first + ` ORDER BY 2`,
			[]string{"id", "id"}, [][]any{{"B", "A"}, {"A", "B"}}},
		{`SELECT DISTINCT harness FROM sessions QUALIFY ROW_NUMBER() OVER (ORDER BY id)`,
			[]string{"harness"}, [][]any{{"pi"}}},
	} {
		t.Run(tc.query, func(t *testing.T) {
			q, err := axql.Parse(tc.query)
			if err != nil {
				t.Fatal(err)
			}
			r, err := snap.Run(t.Context(), q, axql.RunOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(q.Columns(), r.Columns) || len(r.Columns) != len(tc.names) || r.TotalMatched != len(tc.rows) || len(r.Rows) != len(tc.rows) {
				t.Fatalf("projection or DISTINCT cardinality: %+v", r)
			}
			for i, name := range tc.names {
				if r.Columns[i].Name != name {
					t.Fatalf("column %d = %q, want %q", i, r.Columns[i].Name, name)
				}
			}
			for i, row := range r.Rows {
				if !slices.Equal(row.Values, tc.rows[i]) || row.SessionKey != "" || row.SourceIndex != -1 {
					t.Fatalf("row %d = %+v, want %v without source identity", i, row, tc.rows[i])
				}
			}
		})
	}
	if _, err := axql.Parse(`SELECT DISTINCT a.id, b.id` + join + first + ` ORDER BY 3`); err == nil {
		t.Fatal("ORDER BY addressed the hidden QUALIFY predicate")
	}
	for _, query := range []string{
		`SELECT DISTINCT a.id` + join + first + ` ORDER BY b.id`,
		`SELECT DISTINCT a.id, b.id` + join + first + ` ORDER BY missing.id`,
		`SELECT DISTINCT a.id, upper(b.id) AS rhs` + join + first + ` ORDER BY lower(b.id)`,
		`SELECT DISTINCT a.id, b.id` + join + first + ` ORDER BY b.`,
	} {
		if _, err := axql.Parse(query); err == nil {
			t.Errorf("unresolved qualified ORDER BY was rebound: %s", query)
		}
	}
}

func TestDistinctQualifyRejectsNestedOrderScopes(t *testing.T) {
	const query = `SELECT DISTINCT a.id FROM sessions a QUALIFY ROW_NUMBER() OVER (ORDER BY a.id) > 0 ORDER BY `
	for _, order := range []string{
		`(SELECT a.id FROM sessions a WHERE a.id = 'A') DESC, a.id ASC`,
		`a.id, coalesce((SELECT a.id FROM sessions a LIMIT 1), a.id)`,
	} {
		if _, err := axql.Parse(query + order); err == nil || !strings.Contains(err.Error(), "subqueries in ORDER BY") {
			t.Errorf("expected nested ORDER BY rejection for %s, got %v", order, err)
		}
	}
}

func TestContextualAliasesAndNamedWindows(t *testing.T) {
	snap, err := axql.NewSnapshot(axql.SnapshotInput{Sessions: []axql.Row{
		{"id": "a"}, {"id": "b"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, alias := range []string{"AS window", "window", `AS "right"`, `AS "full"`} {
		query := "SELECT count(*) FROM sessions " + alias + ", sessions b"
		r, err := axql.Eval(t.Context(), snap, query, axql.RunOptions{MaxJoinRows: 4})
		if err != nil || len(r.Rows) != 1 || r.Rows[0].Values[0] != int64(4) {
			t.Errorf("%s: %+v %v", query, r, err)
		}
		_, err = axql.Eval(t.Context(), snap, query, axql.RunOptions{MaxJoinRows: 3})
		if e, ok := axql.AsError(err); !ok || e.Diagnostics[0].Code != "ERR_JOIN_ROW_BUDGET_EXCEEDED" {
			t.Errorf("unbounded %s: %v", query, err)
		}
	}
	// A comma between named windows is not a second join. The guard belongs
	// before WINDOW, not inside a window definition or after the clause.
	const query = `SELECT window.id, row_number() OVER up, row_number() OVER down
		FROM sessions AS window JOIN sessions b ON window.id=b.id
		WINDOW up AS (ORDER BY b.id), down AS (ORDER BY window.id DESC)
		ORDER BY window.id`
	q, err := axql.ParseWithOptions(query, axql.ParseOptions{Limits: axql.Limits{MaxJoins: 1}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := snap.Run(t.Context(), q, axql.RunOptions{MaxJoinRows: 2})
	if err != nil || len(r.Rows) != 2 || !slices.Equal(r.Rows[0].Values, []any{"a", int64(1), int64(2)}) || !slices.Equal(r.Rows[1].Values, []any{"b", int64(2), int64(1)}) {
		t.Fatalf("named windows: %+v %v", r, err)
	}
}

func TestRightAndFullJoinsHaveNoNavigableRoot(t *testing.T) {
	snap, err := axql.NewSnapshot(axql.SnapshotInput{
		Sessions:    []axql.Row{{"id": "s1", "location_id": "a"}, {"id": "s2", "location_id": "missing"}},
		SessionRefs: []any{"first", "second"},
		Locations:   []axql.Row{{"id": "a"}, {"id": "b"}}, LocationRefs: []any{"matched", "unmatched"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, join := range []string{"RIGHT JOIN", "RIGHT OUTER JOIN", "FULL JOIN", "FULL OUTER JOIN"} {
		r, err := axql.Eval(t.Context(), snap, "SELECT COUNT(*) FROM sessions "+join+" locations ON TRUE", axql.RunOptions{MaxJoinRows: 4})
		if err != nil || len(r.Rows) != 1 || r.Rows[0].Values[0] != int64(4) {
			t.Fatalf("%s on true: %+v %v", join, r, err)
		}
		// Both aggregates and DISTINCT hide fan-out. Neither can bypass the
		// input budget, and the guard itself must not change DISTINCT.
		for _, projection := range []string{"COUNT(*)", "DISTINCT 1"} {
			statement := "SELECT " + projection + " FROM sessions " + join + " locations ON TRUE"
			_, err = axql.Eval(t.Context(), snap, statement, axql.RunOptions{MaxJoinRows: 3})
			if e, ok := axql.AsError(err); !ok || e.Diagnostics[0].Code != "ERR_JOIN_ROW_BUDGET_EXCEEDED" {
				t.Errorf("unbounded %s: %v", statement, err)
			}
		}
		grouped := "SELECT DISTINCT 1 FROM sessions " + join + " locations ON sessions.location_id=locations.id GROUP BY sessions.id IS NULL"
		r, err = axql.Eval(t.Context(), snap, grouped, axql.RunOptions{})
		if err != nil || len(r.Rows) != 1 || !slices.Equal(r.Rows[0].Values, []any{int64(1)}) {
			t.Errorf("grouped %s: %+v %v", join, r, err)
		}
		query := "SELECT sessions.id AS sid, locations.id AS lid FROM sessions " + join + " locations ON sessions.location_id=locations.id ORDER BY lid, sid"
		want := [][]any{{"s1", "a"}, {nil, "b"}}
		if strings.HasPrefix(join, "FULL") {
			want = append(want, []any{"s2", nil})
		}
		r, err = axql.Eval(t.Context(), snap, query, axql.RunOptions{MaxJoinRows: len(want)})
		if err != nil || r.Entity != "query" || len(r.Rows) != len(want) {
			t.Fatalf("%s: %+v %v", query, r, err)
		}
		for i, row := range r.Rows {
			if !slices.Equal(row.Values, want[i]) || row.SessionKey != "" || row.SourceRef != nil || row.SourceIndex != -1 {
				t.Errorf("%s row %d: %+v", join, i, row)
			}
		}
		_, err = axql.Eval(t.Context(), snap, query, axql.RunOptions{MaxJoinRows: len(want) - 1})
		if e, ok := axql.AsError(err); !ok || e.Diagnostics[0].Code != "ERR_JOIN_ROW_BUDGET_EXCEEDED" {
			t.Errorf("unbounded %s: %v", join, err)
		}
	}
}

func TestOrdinalGroupIdentityAcrossPages(t *testing.T) {
	snap := relationalFixtureSnapshot(t, false)
	for _, query := range []string{"SELECT harness, COUNT(*) FROM sessions GROUP BY 1", "SELECT upper(harness) AS typ, COUNT(*) FROM sessions GROUP BY 1", "SELECT upper(harness) typ, COUNT(*) FROM sessions GROUP BY typ", "SELECT upper(harness), COUNT(*) FROM sessions GROUP BY upper(harness)", "SELECT 'constant' AS harness, COUNT(*) FROM sessions GROUP BY harness"} {
		q, err := axql.Parse(query)
		if err != nil {
			t.Fatal(err)
		}
		seen := map[string]bool{}
		for i := range 3 {
			r, err := snap.Run(t.Context(), q, axql.RunOptions{PageLimit: 1, PageOffset: i})
			if err != nil || len(r.Rows) != 1 || r.TotalMatched != 3 || r.Rows[0].SourceKey == "" || seen[r.Rows[0].SourceKey] {
				t.Fatalf("%s page %d: %+v %v", query, i, r, err)
			}
			seen[r.Rows[0].SourceKey] = true
		}
	}
}

func TestLegacyLikeRisk(t *testing.T) {
	for _, s := range []string{`LIKE '%roomba%'`, `NOT ILIKE 'a_b'`, `LIKE /* comment */ E'abc%'`, `LIKE name`} {
		if !axql.LegacyLikeRisk(s) {
			t.Errorf("missed %s", s)
		}
	}
	for _, s := range []string{`LIKE %term%`, `LIKE 'text'`, `LIKE 'a!_b' ESCAPE '!'`, `-- LIKE 'a_b'`, `SELECT 'like ''%x%'''`, strings.Repeat(" ", 5)} {
		if axql.LegacyLikeRisk(s) {
			t.Errorf("false positive %s", s)
		}
	}
}
