package axql_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
)

func fixedNow() time.Time {
	return time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
}

func syntheticSnapshot(t *testing.T) *axql.Snapshot {
	t.Helper()
	now := fixedNow()
	est := time.FixedZone("EST", -5*3600)

	sessions := []axql.Row{
		{

			axql.SessionFieldID:               "sess-old-1",
			axql.SessionFieldDescription:      "Legacy migration cleanup",
			axql.SessionFieldLocation:         "work / shell",
			axql.SessionFieldStatus:           "dormant",
			axql.SessionFieldHarness:          "claude",
			axql.SessionFieldHost:             "",
			axql.SessionFieldLive:             false,
			axql.SessionFieldArchived:         false,
			axql.SessionFieldGroup:            "alpha",
			axql.SessionFieldLabels:           "project=ax team=core",
			axql.SessionFieldProject:          "ax",
			axql.SessionFieldInTokens:         int64(1200),
			axql.SessionFieldOutTokens:        int64(450),
			axql.SessionFieldUpdatedTimestamp: now.Add(-5 * 24 * time.Hour),
			axql.SessionFieldCreatedTimestamp: now.Add(-10 * 24 * time.Hour),
		},
		{

			axql.SessionFieldID:               "sess-boundary",
			axql.SessionFieldDescription:      "Exact 3-day boundary",
			axql.SessionFieldLocation:         "work / build",
			axql.SessionFieldStatus:           "idle",
			axql.SessionFieldHarness:          "codex",
			axql.SessionFieldHost:             "",
			axql.SessionFieldLive:             false,
			axql.SessionFieldArchived:         false,
			axql.SessionFieldInTokens:         int64(500),
			axql.SessionFieldOutTokens:        int64(200),
			axql.SessionFieldUpdatedTimestamp: now.Add(-3 * 24 * time.Hour),
			axql.SessionFieldCreatedTimestamp: now.Add(-4 * 24 * time.Hour),
		},
		{

			axql.SessionFieldID:               "devbox/sess-just-older",
			axql.SessionFieldDescription:      "It's 100% ready (café)",
			axql.SessionFieldLocation:         nil,
			axql.SessionFieldStatus:           "concluded",
			axql.SessionFieldHarness:          "codex",
			axql.SessionFieldHost:             "devbox",
			axql.SessionFieldLive:             false,
			axql.SessionFieldArchived:         true,
			axql.SessionFieldInTokens:         int64(2500),
			axql.SessionFieldOutTokens:        int64(900),
			axql.SessionFieldUpdatedTimestamp: now.Add(-3*24*time.Hour - time.Nanosecond).In(est),
			axql.SessionFieldCreatedTimestamp: now.Add(-5 * 24 * time.Hour),
		},
		{

			axql.SessionFieldID:               "sess-fresh",
			axql.SessionFieldDescription:      "Active refactor",
			axql.SessionFieldLocation:         "main / api",
			axql.SessionFieldStatus:           "working",
			axql.SessionFieldHarness:          "pi",
			axql.SessionFieldHost:             "",
			axql.SessionFieldLive:             true,
			axql.SessionFieldArchived:         false,
			axql.SessionFieldUnread:           true,
			axql.SessionFieldInTokens:         int64(100),
			axql.SessionFieldOutTokens:        int64(50),
			axql.SessionFieldUpdatedTimestamp: now.Add(-2 * time.Hour),
			axql.SessionFieldCreatedTimestamp: now.Add(-3 * time.Hour),
		},
		{

			axql.SessionFieldID:               "sess-zero-time",
			axql.SessionFieldDescription:      "Unknown timestamp row",
			axql.SessionFieldLocation:         nil,
			axql.SessionFieldStatus:           "dormant",
			axql.SessionFieldHarness:          "grok",
			axql.SessionFieldLive:             false,
			axql.SessionFieldArchived:         false,
			axql.SessionFieldUpdatedTimestamp: time.Time{}, // must normalize to NULL
		},
	}

	locations := []axql.Row{
		{
			axql.LocationFieldID:               "tmux\x00$1\x00@1",
			axql.LocationFieldParentLocationID: "tmux\x00$1",
			axql.LocationFieldMux:              "tmux",
			axql.LocationFieldName:             "api",
			axql.LocationFieldPath:             "main / api",
			axql.LocationFieldLive:             true,
			axql.LocationFieldKind:             axql.LocationKindConcrete,
			axql.LocationFieldPaneCount:        int64(2),
			axql.LocationFieldSessionCount:     int64(1),
			axql.LocationFieldUpdatedTimestamp: now.Add(-10 * time.Minute),
		},
		{
			axql.LocationFieldID:               "tmux\x00$2\x00@9",
			axql.LocationFieldParentLocationID: "tmux\x00$2",
			axql.LocationFieldMux:              "tmux",
			axql.LocationFieldName:             "old-tab",
			axql.LocationFieldPath:             "archive / old-tab",
			axql.LocationFieldLive:             false,
			axql.LocationFieldKind:             axql.LocationKindConcrete,
			axql.LocationFieldPaneCount:        int64(0),
			axql.LocationFieldSessionCount:     int64(0),
			axql.LocationFieldUpdatedTimestamp: now.Add(-7 * 24 * time.Hour),
		},
	}

	refs := []any{"ref-0", "ref-1", "ref-2", "ref-3", "ref-4"}
	locRefs := []any{"loc-ref-0", "loc-ref-1"}

	snap, err := axql.NewSnapshot(axql.SnapshotInput{
		Now:          now.In(est), // non-UTC input must pin to UTC
		Sessions:     sessions,
		Locations:    locations,
		SessionRefs:  refs,
		LocationRefs: locRefs,
	})
	if err != nil {
		t.Fatalf("NewSnapshot failed: %v", err)
	}
	return snap
}

func TestExactRequiredQueryAndPinnedUTCClock(t *testing.T) {
	snap := syntheticSnapshot(t)
	if snap.Now().Location() != time.UTC {
		t.Fatalf("expected UTC pinned clock, got %v", snap.Now().Location())
	}

	const queryStr = `SELECT id, description, location, updated_timestamp FROM sessions WHERE updated_timestamp < CURRENT_DATETIME()-3`
	q, err := axql.Parse(queryStr)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if q.Kind() != axql.StmtSelect || q.Entity() != axql.EntitySessions {
		t.Fatalf("unexpected query metadata: kind=%q entity=%q", q.Kind(), q.Entity())
	}

	res, err := axql.Run(context.Background(), snap, q, axql.RunOptions{})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	if res.Now != fixedNow() || res.Now.Location() != time.UTC {
		t.Fatalf("expected pinned UTC now %v, got %v (%v)", fixedNow(), res.Now, res.Now.Location())
	}

	wantCols := []string{"id", "description", "location", "updated_timestamp"}
	if len(res.Columns) != len(wantCols) {
		t.Fatalf("got %d columns, want %d", len(res.Columns), len(wantCols))
	}
	for i, name := range wantCols {
		if res.Columns[i].Name != name {
			t.Fatalf("col[%d]=%q, want %q", i, res.Columns[i].Name, name)
		}
	}

	// Only sess-old-1 (-5d) and sess-just-older (-3d - 1ns) match.
	// sess-boundary (-3d exact), sess-fresh (-2h), and sess-zero-time (NULL) must NOT match.
	if len(res.Rows) != 2 {
		t.Fatalf("got %d rows, want 2: %+v", len(res.Rows), res.Rows)
	}
	if res.Rows[0].Values[0] != "sess-old-1" || res.Rows[0].SourceIndex != 0 || res.Rows[0].SourceRef != "ref-0" {
		t.Fatalf("unexpected row 0: %+v", res.Rows[0])
	}
	if res.Rows[1].Values[0] != "devbox/sess-just-older" || res.Rows[1].SourceIndex != 2 || res.Rows[1].SourceKey != "devbox/sess-just-older" || res.Rows[1].SourceRef != "ref-2" {
		t.Fatalf("unexpected row 1: %+v", res.Rows[1])
	}
	if res.Rows[1].Values[2] != nil {
		t.Fatalf("expected nil target on row 1, got %#v", res.Rows[1].Values[2])
	}
	ts1, ok := res.Rows[1].Values[3].(time.Time)
	if !ok || ts1.Location() != time.UTC {
		t.Fatalf("expected UTC time.Time for updated_timestamp, got %#v", res.Rows[1].Values[3])
	}

	// Verify <= includes the exact -3d boundary row.
	resLe, err := axql.Eval(context.Background(), snap, `SELECT id FROM sessions WHERE updated_timestamp <= CURRENT_DATETIME()-3`, axql.RunOptions{})
	if err != nil {
		t.Fatalf("Eval <= failed: %v", err)
	}
	if len(resLe.Rows) != 3 {
		t.Fatalf("expected 3 rows with <=, got %d", len(resLe.Rows))
	}

	// Verify RunOptions.Now overrides clock once for that single Run.
	resLater, err := axql.Run(context.Background(), snap, q, axql.RunOptions{Now: fixedNow().Add(4 * 24 * time.Hour)})
	if err != nil {
		t.Fatalf("Run with overridden Now failed: %v", err)
	}
	if len(resLater.Rows) != 4 {
		t.Fatalf("expected 4 rows when clock advances 4 days (excluding NULL timestamp), got %d", len(resLater.Rows))
	}
}

func TestSchemaImmutabilityAndLocationsRead(t *testing.T) {
	s1 := axql.Schema()
	sessSpec, ok := s1.Entity(axql.EntitySessions)
	if !ok || sessSpec.ReadOnly {
		t.Fatalf("expected writable sessions schema, got %+v (ok=%v)", sessSpec, ok)
	}
	locSpec, ok := s1.Entity(axql.EntityLocations)
	if !ok || locSpec.ReadOnly {
		t.Fatalf("expected deletable locations schema, got %+v (ok=%v)", locSpec, ok)
	}
	// Mutating returned Schema copy must not affect subsequent calls.
	s1.Entities[0].Name = "mutated"
	s1.Entities[0].Fields[0].Name = "broken"
	s2 := axql.Schema()
	if s2.Entities[0].Name != axql.EntitySessions || s2.Entities[0].Fields[0].Name != axql.SessionFieldID {
		t.Fatalf("Schema() did not return a defensive copy")
	}

	snap := syntheticSnapshot(t)
	res, err := axql.Eval(context.Background(), snap, `SELECT l.id, l.path, l.pane_count FROM locations AS l WHERE l.live AND l.kind = 'concrete'`, axql.RunOptions{})
	if err != nil {
		t.Fatalf("locations query failed: %v", err)
	}
	if len(res.Rows) != 1 || res.Rows[0].Values[1] != "main / api" || res.Rows[0].Values[2] != int64(2) || res.Rows[0].SourceRef != "loc-ref-0" {
		t.Fatalf("unexpected locations result: %+v", res.Rows)
	}

	// SELECT * expands all columns for locations cleanly.
	starRes, err := axql.Eval(context.Background(), snap, `SELECT * FROM locations ORDER BY id ASC`, axql.RunOptions{})
	if err != nil {
		t.Fatalf("SELECT * FROM locations failed: %v", err)
	}
	if len(starRes.Columns) != len(locSpec.Fields) || len(starRes.Rows) != 2 {
		t.Fatalf("unexpected SELECT * result: cols=%d rows=%d", len(starRes.Columns), len(starRes.Rows))
	}
}

func TestSnapshotValidationAndIsolation(t *testing.T) {
	rawRow := axql.Row{
		axql.SessionFieldID:       "s1",
		axql.SessionFieldInTokens: int64(10),
	}
	snap, err := axql.NewSnapshot(axql.SnapshotInput{Sessions: []axql.Row{rawRow}})
	if err != nil {
		t.Fatalf("NewSnapshot failed: %v", err)
	}
	// Mutate caller map after NewSnapshot.
	rawRow[axql.SessionFieldID] = "mutated"
	rowCopy, ok := snap.Row(axql.EntitySessions, 0)
	if !ok || rowCopy[axql.SessionFieldID] != "s1" {
		t.Fatalf("snapshot was mutated by caller map edit: %+v", rowCopy)
	}

	// Wrong Go type (int instead of int64) must fail strictly.
	_, err = axql.NewSnapshot(axql.SnapshotInput{
		Sessions: []axql.Row{{axql.SessionFieldID: "s1", axql.SessionFieldInTokens: 42}},
	})
	axqlErr, ok := axql.AsError(err)
	if !ok || len(axqlErr.Diagnostics) == 0 || axqlErr.Diagnostics[0].Code != "ERR_SNAPSHOT_ROW_TYPE" {
		t.Fatalf("expected ERR_SNAPSHOT_ROW_TYPE, got %v", err)
	}

	// Mismatched refs slice length must fail.
	_, err = axql.NewSnapshot(axql.SnapshotInput{
		Sessions:    []axql.Row{{axql.SessionFieldID: "s1"}},
		SessionRefs: []any{"a", "b"},
	})
	axqlErr, ok = axql.AsError(err)
	if !ok || axqlErr.Diagnostics[0].Code != "ERR_SNAPSHOT_REFS_MISMATCH" {
		t.Fatalf("expected ERR_SNAPSHOT_REFS_MISMATCH, got %v", err)
	}
}

func TestAliasesBooleansNullsLikeAndFunctions(t *testing.T) {
	snap := syntheticSnapshot(t)

	// Column aliases, table alias, implicit alias, ORDER BY alias, quoted identifier.
	res, err := axql.Eval(context.Background(), snap, `
		SELECT s.id AS sid, s.description desc_text, s."group" AS grp
		FROM sessions s
		WHERE (s.harness = 'codex' OR s.harness = 'claude') AND NOT s.archived
		ORDER BY sid DESC
	`, axql.RunOptions{})
	if err != nil {
		t.Fatalf("alias/bool query failed: %v", err)
	}
	if len(res.Columns) != 3 || res.Columns[0].Name != "sid" || res.Columns[1].Name != "desc_text" || res.Columns[2].Name != "grp" {
		t.Fatalf("unexpected aliased columns: %+v", res.Columns)
	}
	if len(res.Rows) != 2 || res.Rows[0].Values[0] != "sess-old-1" || res.Rows[1].Values[0] != "sess-boundary" {
		t.Fatalf("unexpected rows: %+v", res.Rows)
	}

	// Strings, SQL '' escaping, E'...' escaping, LIKE with ESCAPE '\', Unicode _ wildcard, bare ILIKE.
	likeRes, err := axql.Eval(context.Background(), snap, `
		SELECT id
		FROM sessions
		WHERE description LIKE 'It''s 100\% ready (caf_)' ESCAPE '\'
		  AND description ILIKE %READY%
	`, axql.RunOptions{})
	if err != nil {
		t.Fatalf("LIKE/escaping query failed: %v", err)
	}
	if len(likeRes.Rows) != 1 || likeRes.Rows[0].Values[0] != "devbox/sess-just-older" {
		t.Fatalf("unexpected LIKE match: %+v", likeRes.Rows)
	}

	// Escape string E'...' literal with newline/tab/quote/backslash.
	escRes, err := axql.Eval(context.Background(), snap, `SELECT E'a\'b\\c\nd' AS lit FROM sessions LIMIT 1`, axql.RunOptions{})
	if err != nil {
		t.Fatalf("escape string query failed: %v", err)
	}
	if escRes.Rows[0].Values[0] != "a'b\\c\nd" {
		t.Fatalf("unexpected E'...' result: %q", escRes.Rows[0].Values[0])
	}

	// SQL 3-valued NULL logic:
	// - NULL = NULL is UNKNOWN (0 rows)
	// - target IS NULL matches sess-just-older and sess-zero-time
	// - (target = 'nope' OR target IS NULL) matches those 2
	// - (target = 'work / shell' AND updated_timestamp < NULL) matches 0
	// - (NOT (target = 'work / shell')) excludes NULL target rows!
	// - harness NOT IN ('pi', NULL) matches 0 (SQL 3-valued NOT IN with NULL!)
	cases := []struct {
		query string
		want  int
	}{
		{`SELECT id FROM sessions WHERE location = NULL`, 0},
		{`SELECT id FROM sessions WHERE location != NULL`, 0},
		{`SELECT id FROM sessions WHERE location IS NULL`, 2},
		{`SELECT id FROM sessions WHERE location IS NOT NULL`, 3},
		{`SELECT id FROM sessions WHERE NOT (location = 'work / shell')`, 2}, // excludes nil locations!
		{`SELECT id FROM sessions WHERE location = 'work / shell' OR location IS NULL`, 3},
		{`SELECT id FROM sessions WHERE (location = NULL) OR harness = 'pi'`, 1},
		{`SELECT id FROM sessions WHERE (location = NULL) AND harness = 'pi'`, 0},
		{`SELECT id FROM sessions WHERE harness IN ('pi', NULL)`, 1},
		{`SELECT id FROM sessions WHERE harness NOT IN ('pi', NULL)`, 0},
		{`SELECT id FROM sessions WHERE harness NOT IN ('pi', 'grok')`, 3},
		{`SELECT id FROM sessions WHERE in_tokens BETWEEN 500 AND 2500`, 3},
		{`SELECT id FROM sessions WHERE in_tokens NOT BETWEEN 500 AND 2500`, 1}, // NULL in_tokens excluded
		{`SELECT id FROM sessions WHERE archived IS TRUE`, 1},
		{`SELECT id FROM sessions WHERE archived IS NOT TRUE`, 4},
		{`SELECT id FROM sessions WHERE unread IS FALSE`, 0}, // unread is nil on other rows!
		{`SELECT id FROM sessions WHERE unread IS NOT TRUE`, 4},
	}
	for _, tc := range cases {
		r, err := axql.Eval(context.Background(), snap, tc.query, axql.RunOptions{})
		if err != nil {
			t.Fatalf("query %q failed: %v", tc.query, err)
		}
		if len(r.Rows) != tc.want {
			t.Fatalf("query %q: got %d rows, want %d", tc.query, len(r.Rows), tc.want)
		}
	}

	// Date functions, relative durations, timestamp subtraction, and scalar string helpers.
	fnRes, err := axql.Eval(context.Background(), snap, `
		SELECT
			LOWER(harness) AS h_low,
			UPPER(harness) AS h_up,
			TRIM('  hi  ') AS trimmed,
			LENGTH(description) AS desc_len,
			COALESCE(location, 'detached') AS eff_location,
			DATE(updated_timestamp) AS upd_day
		FROM sessions
		WHERE updated_timestamp >= AGO('6d')
		  AND updated_timestamp <= DATE_SUB(CURRENT_DATETIME(), 2, 'hour')
		  AND updated_timestamp - created_timestamp >= HOURS(1)
		  AND CONTAINS(description, 'refactor')
		  AND STARTS_WITH(description, 'Active')
		  AND ENDS_WITH(description, 'refactor')
	`, axql.RunOptions{})
	if err != nil {
		t.Fatalf("function query failed: %v", err)
	}
	if len(fnRes.Rows) != 1 {
		t.Fatalf("expected 1 row from function query, got %d", len(fnRes.Rows))
	}
	row := fnRes.Rows[0]
	if row.Values[0] != "pi" || row.Values[1] != "PI" || row.Values[2] != "hi" || row.Values[3] != int64(15) || row.Values[4] != "main / api" {
		t.Fatalf("unexpected function outputs: %+v", row.Values)
	}
	wantDay := "2026-12-26"
	if row.Values[5] != wantDay || fnRes.Columns[5].Type != axql.TypeString {
		t.Fatalf("expected DATE=%v, got %v", wantDay, row.Values[5])
	}

	// TIMESTAMP(), CURRENT_DATE(), DURATION(), WEEKS(), DAYS(), MINUTES(), SECONDS(), DATE_ADD().
	dateRes, err := axql.Eval(context.Background(), snap, `
		SELECT id FROM sessions
		WHERE updated_timestamp < TIMESTAMP('2026-12-23T12:00:00Z')
		  AND updated_timestamp > DATE_ADD(CURRENT_DATE(), -6)
		  AND updated_timestamp < NOW() - DURATION('2d23h59m59s')
		  AND updated_timestamp > NOW() - WEEKS(1) + DAYS(1) - MINUTES(10) - SECONDS(5)
	`, axql.RunOptions{})
	if err != nil {
		t.Fatalf("date/duration query failed: %v", err)
	}
	if len(dateRes.Rows) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(dateRes.Rows))
	}
}

func TestDeterministicTotalOrderAndStableSnapshotPaging(t *testing.T) {
	now := fixedNow()
	// Build two snapshots with identical rows in opposite order and tie keys!
	rowsA := []axql.Row{
		{axql.SessionFieldID: "host-b/s-2", axql.SessionFieldHarness: "codex", axql.SessionFieldDescription: "d1", axql.SessionFieldUpdatedTimestamp: now},
		{axql.SessionFieldID: "host-a/s-2", axql.SessionFieldHarness: "codex", axql.SessionFieldDescription: "d2", axql.SessionFieldUpdatedTimestamp: now},
		{axql.SessionFieldID: "s-1", axql.SessionFieldHarness: "codex", axql.SessionFieldDescription: "d3", axql.SessionFieldUpdatedTimestamp: now},
		{axql.SessionFieldID: "s-3", axql.SessionFieldHarness: "claude", axql.SessionFieldDescription: "d4", axql.SessionFieldUpdatedTimestamp: nil},
		{axql.SessionFieldID: "s-4", axql.SessionFieldHarness: "claude", axql.SessionFieldDescription: "d5", axql.SessionFieldUpdatedTimestamp: now.Add(-time.Hour)},
	}
	rowsB := slices.Clone(rowsA)
	slices.Reverse(rowsB)

	snapA, err := axql.NewSnapshot(axql.SnapshotInput{Now: now, Sessions: rowsA})
	if err != nil {
		t.Fatal(err)
	}
	snapB, err := axql.NewSnapshot(axql.SnapshotInput{Now: now, Sessions: rowsB})
	if err != nil {
		t.Fatal(err)
	}

	// Note: id is NOT projected, yet deterministic total order and SourceKey/SourceIndex still hold!
	q, err := axql.Parse(`SELECT description FROM sessions ORDER BY harness ASC, updated_timestamp DESC`)
	if err != nil {
		t.Fatal(err)
	}
	resA, err := snapA.Run(context.Background(), q, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	resB, err := snapB.Run(context.Background(), q, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}

	wantKeys := []string{"s-4", "s-3", "host-a/s-2", "host-b/s-2", "s-1"}
	for i, want := range wantKeys {
		if resA.Rows[i].SourceKey != want || resB.Rows[i].SourceKey != want {
			t.Fatalf("row[%d] mismatch: A=%q B=%q want=%q", i, resA.Rows[i].SourceKey, resB.Rows[i].SourceKey, want)
		}
	}
	// Verify NULLS FIRST overrides default NULLS LAST.
	resNF, err := axql.Eval(context.Background(), snapA, `SELECT id FROM sessions WHERE harness = 'claude' ORDER BY updated_timestamp DESC NULLS FIRST`, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if resNF.Rows[0].Values[0] != "s-3" || resNF.Rows[1].Values[0] != "s-4" {
		t.Fatalf("NULLS FIRST failed: %+v", resNF.Rows)
	}

	// Stable snapshot paging via RunOptions covers all rows disjointly.
	var pagedKeys []string
	for offset := 0; ; offset += 2 {
		page, err := snapA.Run(context.Background(), q, axql.RunOptions{PageLimit: 2, PageOffset: offset})
		if err != nil {
			t.Fatal(err)
		}
		if page.TotalMatched != 5 || page.Offset != offset {
			t.Fatalf("unexpected page metadata: total=%d offset=%d", page.TotalMatched, page.Offset)
		}
		for _, r := range page.Rows {
			pagedKeys = append(pagedKeys, r.SourceKey)
		}
		if !page.HasMore {
			break
		}
	}
	if !slices.Equal(pagedKeys, wantKeys) {
		t.Fatalf("RunOptions paging mismatch: got %v, want %v", pagedKeys, wantKeys)
	}

	// SQL LIMIT / OFFSET paging with HasMore.
	sqlP1, err := axql.Eval(context.Background(), snapA, `SELECT id FROM sessions ORDER BY harness ASC, updated_timestamp DESC LIMIT 2 OFFSET 0`, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(sqlP1.Rows) != 2 || sqlP1.TotalMatched != 5 || !sqlP1.HasMore {
		t.Fatalf("unexpected SQL page 1: rows=%d total=%d hasMore=%v", len(sqlP1.Rows), sqlP1.TotalMatched, sqlP1.HasMore)
	}
	sqlP3, err := axql.Eval(context.Background(), snapA, `SELECT id FROM sessions ORDER BY harness ASC, updated_timestamp DESC LIMIT 2 OFFSET 4`, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(sqlP3.Rows) != 1 || sqlP3.HasMore {
		t.Fatalf("unexpected SQL last page: rows=%d hasMore=%v", len(sqlP3.Rows), sqlP3.HasMore)
	}
}

func TestLazyEqualityIndexesNoScanAndConcurrency(t *testing.T) {
	now := fixedNow()
	const n = 2000
	rows := make([]axql.Row, n)
	for i := range n {
		harness := "claude"
		if i%20 == 0 {
			harness = "codex"
		} else if i%50 == 1 {
			harness = "pi"
		}
		var loc any = fmt.Sprintf("space / tab-%d", i%10)
		if i%100 == 0 {
			loc = nil
		}
		rows[i] = axql.Row{

			axql.SessionFieldID:               fmt.Sprintf("sess-%04d", i),
			axql.SessionFieldHarness:          harness,
			axql.SessionFieldLocation:         loc,
			axql.SessionFieldArchived:         i%7 == 0,
			axql.SessionFieldStatus:           "dormant",
			axql.SessionFieldUpdatedTimestamp: now.Add(-time.Duration(i) * time.Hour),
		}
	}

	snap, err := axql.NewSnapshot(axql.SnapshotInput{Now: now, Sessions: rows})
	if err != nil {
		t.Fatal(err)
	}

	// Query 1: equality on harness + residual timestamp filter -> lazily builds harness index, inspects only 100 codex rows!
	q1, err := axql.Parse(`SELECT id FROM sessions WHERE harness = 'codex' AND updated_timestamp < CURRENT_DATETIME()-3`)
	if err != nil {
		t.Fatal(err)
	}
	if plan := q1.Plan(); plan.Strategy != "index" || plan.IndexField != "harness" || !plan.ResidualFilter {
		t.Fatalf("unexpected plan: %+v", plan)
	}
	r1, err := snap.Run(context.Background(), q1, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if r1.Stats.Strategy != "index" || r1.Stats.IndexField != "harness" || !r1.Stats.IndexBuilt || r1.Stats.RowsExamined != 100 {
		t.Fatalf("expected lazy index build examining 100 rows, got %+v", r1.Stats)
	}

	// Query 2: reuses already-built harness index -> IndexBuilt == false!
	q2, err := axql.Parse(`SELECT id FROM sessions WHERE harness = 'pi'`)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := snap.Run(context.Background(), q2, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if r2.Stats.Strategy != "index" || r2.Stats.IndexBuilt || r2.Stats.RowsExamined != 40 || len(r2.Rows) != 40 {
		t.Fatalf("expected reused index examining 40 rows, got %+v (len=%d)", r2.Stats, len(r2.Rows))
	}

	// Query 3: primary key id beats harness in selectivity -> examines exactly 1 row!
	q3, err := axql.Parse(`SELECT id FROM sessions WHERE harness = 'codex' AND id = 'sess-0040'`)
	if err != nil {
		t.Fatal(err)
	}
	if q3.Plan().IndexField != "id" {
		t.Fatalf("expected id index to win selectivity, got %+v", q3.Plan())
	}
	r3, err := snap.Run(context.Background(), q3, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if r3.Stats.RowsExamined != 1 || len(r3.Rows) != 1 || r3.Rows[0].Values[0] != "sess-0040" {
		t.Fatalf("expected 1 examined row via id index, got %+v", r3.Stats)
	}

	// Query 4: IN, same-field OR, IS NULL, and boolean field index lookups.
	for _, tc := range []struct {
		query     string
		wantField string
		wantExam  int
	}{
		{`SELECT id FROM sessions WHERE harness IN ('codex', 'pi')`, "harness", 140},
		{`SELECT id FROM sessions WHERE harness = 'codex' OR harness = 'pi'`, "harness", 140},
		{`SELECT id FROM sessions WHERE location IS NULL`, "location", 20},
		{`SELECT id FROM sessions WHERE archived`, "archived", 286},
		{`SELECT id FROM sessions WHERE id = NULL`, "id", 0},
	} {
		r, err := axql.Eval(context.Background(), snap, tc.query, axql.RunOptions{})
		if err != nil {
			t.Fatalf("%q failed: %v", tc.query, err)
		}
		if r.Stats.Strategy != "index" || r.Stats.IndexField != tc.wantField || r.Stats.RowsExamined != tc.wantExam {
			t.Fatalf("%q: got stats %+v, want field=%s examined=%d", tc.query, r.Stats, tc.wantField, tc.wantExam)
		}
	}

	// Non-indexable range query falls back cleanly to scan.
	rScan, err := axql.Eval(context.Background(), snap, `SELECT id FROM sessions WHERE updated_timestamp < CURRENT_DATETIME()-3`, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rScan.Stats.Strategy != "scan" || rScan.Stats.RowsExamined != n {
		t.Fatalf("expected full scan of %d rows, got %+v", n, rScan.Stats)
	}

	// Concurrent execution against shared Snapshot (verified under -race).
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for iter := range 25 {
				q := q2
				if (worker+iter)%2 == 0 {
					q = q1
				}
				if _, err := snap.Run(context.Background(), q, axql.RunOptions{}); err != nil {
					t.Errorf("concurrent Run failed: %v", err)
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestCancellableExecution(t *testing.T) {
	snap := syntheticSnapshot(t)
	q, err := axql.Parse(`SELECT id FROM sessions WHERE harness = 'codex'`)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err = snap.Run(ctx, q, axql.RunOptions{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	axqlErr, ok := axql.AsError(err)
	if !ok || axqlErr.Diagnostics[0].Kind != axql.DiagRuntime || axqlErr.Diagnostics[0].Code != "ERR_CANCELED" {
		t.Fatalf("expected structured DiagRuntime ERR_CANCELED, got %v", err)
	}
}

// SQLite owns SELECT coercions and join semantics. Validate the returned
// cardinality and the absence of identity on every collapsed result.
func TestSQLiteCoercionSemantics(t *testing.T) {
	snap, err := axql.NewSnapshot(axql.SnapshotInput{Sessions: []axql.Row{{"id": "a", "harness": "pi", "in_tokens": int64(10), "archived": true, "live": false, "location_id": "l", "host": "local", "updated_timestamp": fixedNow()}}, Locations: []axql.Row{{"id": "l", "host": "local"}}, Hosts: []axql.Row{{"id": "h", "name": "local"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		query string
		want  int
	}{
		{"SELECT id AS sid FROM sessions WHERE sid = 'a'", 1},
		{"SELECT id AS a, harness AS a FROM sessions ORDER BY a", 1},
		{"SELECT id FROM sessions WHERE updated_timestamp < '2026-12-20'", 0},
		{"SELECT id FROM sessions WHERE in_tokens = '10'", 1},
		{"SELECT id FROM sessions WHERE live < archived", 1},
		{"SELECT id FROM sessions WHERE id", 0},
	} {
		r, err := axql.Eval(t.Context(), snap, tc.query, axql.RunOptions{})
		if err != nil || len(r.Rows) != tc.want {
			t.Errorf("%s: %+v, %v; want %d rows", tc.query, r, err, tc.want)
			continue
		}
		for _, row := range r.Rows {
			if r.Aggregated && (row.SourceIndex != -1 || row.SessionKey != "" || row.SourceRef != nil) {
				t.Errorf("%s: aggregate retained identity: %+v", tc.query, row)
			}
		}
	}
}

func TestStrictTypingBoundsAndMalformedInputs(t *testing.T) {
	cases := []struct {
		name     string
		query    string
		opts     axql.ParseOptions
		wantKind axql.DiagnosticKind
		wantCode string
	}{
		{"empty", "   ", axql.ParseOptions{}, axql.DiagSyntax, "ERR_EMPTY_QUERY"},
		{"invalid_stmt", "DROP TABLE sessions", axql.ParseOptions{}, axql.DiagSyntax, "ERR_EXPECTED_STATEMENT"},
		{"multi_stmt", "SELECT id FROM sessions; SELECT id FROM sessions", axql.ParseOptions{}, axql.DiagSyntax, "ERR_TRAILING_TOKENS"},
		{"unterminated_string", "SELECT id FROM sessions WHERE id = 'abc", axql.ParseOptions{}, axql.DiagSyntax, "ERR_UNTERMINATED_STRING"},
		{"unterminated_comment", "SELECT /* open", axql.ParseOptions{}, axql.DiagSyntax, "ERR_UNTERMINATED_COMMENT"},
		{"invalid_escape", "SELECT E'\\q' FROM sessions", axql.ParseOptions{}, axql.DiagSyntax, "ERR_INVALID_ESCAPE"},
		{"nul_byte", "SELECT id FROM sessions\x00", axql.ParseOptions{}, axql.DiagSyntax, "ERR_NUL_BYTE"},
		{"invalid_utf8", "SELECT id FROM sessions WHERE id = '\xff'", axql.ParseOptions{}, axql.DiagSyntax, "ERR_INVALID_UTF8"},
		{"timestamp_sub_float", "SELECT id FROM sessions WHERE updated_timestamp < CURRENT_DATETIME()-1.5", axql.ParseOptions{}, axql.DiagType, "ERR_TYPE_MISMATCH"},
		{"unknown_entity", "SELECT id FROM panes", axql.ParseOptions{}, axql.DiagSchema, "ERR_UNKNOWN_ENTITY"},
		{"unknown_field", "SELECT bogus FROM sessions", axql.ParseOptions{}, axql.DiagSchema, "ERR_UNKNOWN_FIELD"},
		{"unknown_qualifier", "SELECT x.id FROM sessions s", axql.ParseOptions{}, axql.DiagSchema, "ERR_UNKNOWN_QUALIFIER"},
		{"aliased_entity_qualifier", "SELECT sessions.id FROM sessions s", axql.ParseOptions{}, axql.DiagSchema, "ERR_UNKNOWN_QUALIFIER"},
		{"unknown_func", "SELECT FOOBAR(id) FROM sessions", axql.ParseOptions{}, axql.DiagSchema, "ERR_UNKNOWN_FUNCTION"},
		{"project_duration", "SELECT DAYS(3) FROM sessions", axql.ParseOptions{}, axql.DiagType, "ERR_UNPROJECTABLE_TYPE"},
		{"bad_timestamp_lit", "SELECT id FROM sessions WHERE updated_timestamp < TIMESTAMP('not-a-date')", axql.ParseOptions{}, axql.DiagType, "ERR_INVALID_TIMESTAMP"},
		{"bad_duration_lit", "SELECT id FROM sessions WHERE updated_timestamp < AGO('5q')", axql.ParseOptions{}, axql.DiagType, "ERR_INVALID_DURATION"},
		{"bad_escape_len", "SELECT id FROM sessions WHERE description LIKE '%a%' ESCAPE '!!'", axql.ParseOptions{}, axql.DiagSemantic, "ERR_INVALID_ESCAPE"},
		{"dangling_like_escape", `SELECT id FROM sessions WHERE description LIKE 'abc\' ESCAPE '\'`, axql.ParseOptions{}, axql.DiagSyntax, "ERR_TRAILING_ESCAPE"},
		{"negative_limit", "SELECT id FROM sessions LIMIT -1", axql.ParseOptions{}, axql.DiagSemantic, "ERR_NEGATIVE_LIMIT"},
		{"query_too_long", "SELECT id FROM sessions WHERE id = '" + strings.Repeat("a", 200) + "'", axql.ParseOptions{Limits: axql.Limits{MaxQueryBytes: 128}}, axql.DiagLimit, "ERR_QUERY_TOO_LONG"},
		{"too_many_tokens", "SELECT id FROM sessions WHERE id IN ('a','b','c','d','e')", axql.ParseOptions{Limits: axql.Limits{MaxTokens: 10}}, axql.DiagLimit, "ERR_TOO_MANY_TOKENS"},
		{"max_depth", "SELECT id FROM sessions WHERE " + strings.Repeat("(", 20) + "live" + strings.Repeat(")", 20), axql.ParseOptions{Limits: axql.Limits{MaxASTDepth: 10}}, axql.DiagLimit, "ERR_MAX_DEPTH"},
		{"max_in_list", "SELECT id FROM sessions WHERE id IN ('a','b','c','d')", axql.ParseOptions{Limits: axql.Limits{MaxInList: 3}}, axql.DiagLimit, "ERR_IN_LIST_TOO_LARGE"},
		{"max_like_wildcards", "SELECT id FROM sessions WHERE description LIKE %a%b%c%d%", axql.ParseOptions{Limits: axql.Limits{MaxLikeWildcards: 3}}, axql.DiagLimit, "ERR_TOO_MANY_WILDCARDS"},
		{"max_limit", "SELECT id FROM sessions LIMIT 50", axql.ParseOptions{Limits: axql.Limits{MaxLimit: 10}}, axql.DiagLimit, "ERR_LIMIT_EXCEEDED"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := axql.ParseWithOptions(tc.query, tc.opts)
			if err == nil {
				t.Fatalf("expected error for %q, got nil", tc.query)
			}
			axqlErr, ok := axql.AsError(err)
			if !ok || len(axqlErr.Diagnostics) == 0 {
				t.Fatalf("expected *axql.Error, got %T: %v", err, err)
			}
			d := axqlErr.Diagnostics[0]
			if d.Kind != tc.wantKind || d.Code != tc.wantCode {
				t.Fatalf("got (%s, %s: %s), want (%s, %s)", d.Kind, d.Code, d.Message, tc.wantKind, tc.wantCode)
			}
			if d.Span.Start < 0 || d.Span.End < d.Span.Start || d.Span.End > len(tc.query) {
				t.Fatalf("invalid diagnostic span %+v for query len %d", d.Span, len(tc.query))
			}
		})
	}
}

func TestLikeNonBacktrackingPerformance(t *testing.T) {
	// Pathological pattern that blows up naive recursive wildcard matchers.
	snap, err := axql.NewSnapshot(axql.SnapshotInput{
		Now: fixedNow(),
		Sessions: []axql.Row{
			{
				axql.SessionFieldID:          "s1",
				axql.SessionFieldDescription: strings.Repeat("a", 4000) + "c",
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := axql.Eval(context.Background(), snap, `SELECT id FROM sessions WHERE description LIKE %a%a%a%a%a%a%a%a%b`, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 0 {
		t.Fatalf("expected 0 matches, got %d", len(res.Rows))
	}
}

func TestEdgeCasesOverflowNilGuardsAndJSON(t *testing.T) {
	snap := syntheticSnapshot(t)

	// LIMIT 0 and out-of-range OFFSET.
	rZero, err := axql.Eval(context.Background(), snap, `SELECT id FROM sessions LIMIT 0`, axql.RunOptions{})
	if err != nil || len(rZero.Rows) != 0 || rZero.TotalMatched != 5 || !rZero.HasMore {
		t.Fatalf("unexpected LIMIT 0 result: res=%+v err=%v", rZero, err)
	}
	rOff, err := axql.Eval(context.Background(), snap, `SELECT id FROM sessions OFFSET 100`, axql.RunOptions{})
	if err != nil || len(rOff.Rows) != 0 || rOff.TotalMatched != 5 || rOff.HasMore {
		t.Fatalf("unexpected large OFFSET result: res=%+v err=%v", rOff, err)
	}

	// Runtime integer and duration overflow produce structured DiagRuntime errors.
	for _, tc := range []struct {
		query string
		code  string
	}{
		{`SELECT 9223372036854775807 + 1 FROM sessions LIMIT 1`, "ERR_INT_OVERFLOW"},
		{`SELECT -(-9223372036854775808) FROM sessions LIMIT 1`, "ERR_INT_OVERFLOW"},
		{`SELECT id FROM sessions WHERE updated_timestamp < CURRENT_DATETIME() - 1000000`, "ERR_DURATION_OVERFLOW"},
	} {
		_, err := axql.Eval(context.Background(), snap, tc.query, axql.RunOptions{})
		axqlErr, ok := axql.AsError(err)
		if !ok || axqlErr.Diagnostics[0].Kind != axql.DiagRuntime || axqlErr.Diagnostics[0].Code != tc.code {
			t.Fatalf("%q: expected DiagRuntime %s, got %v", tc.query, tc.code, err)
		}
	}

	// Nil guards and Snapshot accessors.
	q, err := axql.Parse(`SELECT id FROM sessions LIMIT 2 OFFSET 1`)
	if err != nil {
		t.Fatal(err)
	}
	if lim, ok := q.Limit(); !ok || lim != 2 {
		t.Fatalf("expected Limit()=(2, true), got (%d, %v)", lim, ok)
	}
	if off, ok := q.Offset(); !ok || off != 1 {
		t.Fatalf("expected Offset()=(1, true), got (%d, %v)", off, ok)
	}
	if q.Source() == "" {
		t.Fatalf("expected non-empty Source()")
	}
	// nil ctx defaults cleanly to Background; nil snap / nil query return structured errors.
	if _, err := axql.Run(nil, snap, q, axql.RunOptions{}); err != nil { //nolint:staticcheck
		t.Fatalf("Run with nil ctx failed: %v", err)
	}
	if _, err := axql.Run(context.Background(), nil, q, axql.RunOptions{}); err == nil {
		t.Fatalf("expected error for nil snapshot")
	}
	if _, err := axql.Run(context.Background(), snap, nil, axql.RunOptions{}); err == nil {
		t.Fatalf("expected error for nil query")
	}
	if snap.Count("sessions") != 5 || snap.Count("locations") != 2 || snap.Count("unknown") != 0 {
		t.Fatalf("unexpected Snapshot.Count values")
	}
	if _, ok := snap.Row("sessions", -1); ok {
		t.Fatalf("expected out-of-bounds Row(-1) to fail")
	}
	if ref, ok := snap.Ref("sessions", 0); !ok || ref != "ref-0" {
		t.Fatalf("unexpected Ref(0): %v, %v", ref, ok)
	}

	// Verify all public response types marshal cleanly to JSON for HTTP/CLI clients.
	selRes, err := axql.Eval(context.Background(), snap, `SELECT id, description, location, updated_timestamp FROM sessions WHERE updated_timestamp < CURRENT_DATETIME()-3`, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	updRes, err := axql.Eval(context.Background(), snap, `UPDATE sessions SET status = 'archived' WHERE updated_timestamp < CURRENT_DATETIME()-3`, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, parseErr := axql.Parse(`SELECT bogus FROM sessions`)
	axqlErr, _ := axql.AsError(parseErr)
	compRes := axql.Complete(`SELECT up FROM sessions`, len(`SELECT up`))

	for name, payload := range map[string]any{
		"schema":   axql.Schema(),
		"select":   selRes,
		"update":   updRes,
		"error":    axqlErr,
		"complete": compRes,
		"plan":     q.Plan(),
	} {
		if _, err := json.Marshal(payload); err != nil {
			t.Fatalf("json.Marshal(%s) failed: %v", name, err)
		}
	}
}
