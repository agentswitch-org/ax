package axql_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
)

func TestUpdatePurePreviewPlan(t *testing.T) {
	now := fixedNow()
	sessions := []axql.Row{
		{

			axql.SessionFieldID:               "live-old",
			axql.SessionFieldDescription:      "Old but still live",
			axql.SessionFieldLocation:         "work / main",
			axql.SessionFieldStatus:           "live",
			axql.SessionFieldLive:             true,
			axql.SessionFieldHarness:          "codex",
			axql.SessionFieldUpdatedTimestamp: now.Add(-5 * 24 * time.Hour),
		},
		{

			axql.SessionFieldID:               "devbox/dormant-old",
			axql.SessionFieldDescription:      "Dormant remote",
			axql.SessionFieldLocation:         nil,
			axql.SessionFieldStatus:           "dormant",
			axql.SessionFieldLive:             false,
			axql.SessionFieldHarness:          "codex",
			axql.SessionFieldUpdatedTimestamp: now.Add(-4 * 24 * time.Hour),
		},
		{

			axql.SessionFieldID:               "fresh-dormant",
			axql.SessionFieldDescription:      "Recent",
			axql.SessionFieldStatus:           "dormant",
			axql.SessionFieldLive:             false,
			axql.SessionFieldHarness:          "codex",
			axql.SessionFieldUpdatedTimestamp: now.Add(-1 * time.Hour),
		},
	}
	refs := []any{"svc-live-old", "svc-dormant-old", "svc-fresh"}

	snap, err := axql.NewSnapshot(axql.SnapshotInput{
		Now:         now,
		Sessions:    sessions,
		SessionRefs: refs,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Engine produces a pure preview plan including live sessions; service layer rejects non-eligible mutations.
	q, err := axql.Parse(`UPDATE sessions SET status = 'archived' WHERE harness = 'codex' AND updated_timestamp < CURRENT_DATETIME()-3`)
	if err != nil {
		t.Fatalf("Parse UPDATE failed: %v", err)
	}
	if q.Kind() != axql.StmtUpdate || q.Entity() != axql.EntitySessions {
		t.Fatalf("unexpected query metadata: %q %q", q.Kind(), q.Entity())
	}
	if assigns := q.Assignments(); len(assigns) != 1 || assigns[0].Field != "status" || assigns[0].Value != "archived" {
		t.Fatalf("unexpected assignments: %+v", assigns)
	}

	res, err := snap.Run(context.Background(), q, axql.RunOptions{})
	if err != nil {
		t.Fatalf("Run UPDATE failed: %v", err)
	}
	if res.Kind != axql.StmtUpdate || res.Update == nil {
		t.Fatalf("expected UpdatePreview, got %+v", res)
	}
	if res.Stats.Strategy != "index" || res.Stats.IndexField != "harness" {
		t.Fatalf("expected UPDATE to use harness equality index, got %+v", res.Stats)
	}
	if len(res.Update.Targets) != 2 {
		t.Fatalf("expected 2 targets (including live row for service validation), got %d: %+v", len(res.Update.Targets), res.Update.Targets)
	}

	t0 := res.Update.Targets[0]
	if t0.SourceIndex != 0 || t0.SessionID != "live-old" || t0.CurrentStatus != "live" || t0.DesiredStatus != "archived" || t0.SourceRef != "svc-live-old" {
		t.Fatalf("unexpected target[0]: %+v", t0)
	}
	t1 := res.Update.Targets[1]
	if t1.SourceIndex != 1 || t1.SourceKey != "devbox/dormant-old" || t1.CurrentStatus != "dormant" || t1.DesiredStatus != "archived" || t1.SourceRef != "svc-dormant-old" {
		t.Fatalf("unexpected target[1]: %+v", t1)
	}

	// Verify pure execution: Snapshot is completely unmutated!
	check, err := axql.Eval(context.Background(), snap, `SELECT status FROM sessions WHERE id = 'devbox/dormant-old'`, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if check.Rows[0].Values[0] != "dormant" {
		t.Fatalf("UPDATE mutated snapshot row: got %v", check.Rows[0].Values[0])
	}

	// Also verify SET status = 'closed' with table alias.
	resClosed, err := axql.Eval(context.Background(), snap, `UPDATE sessions s SET status = 'closed' WHERE s.id = 'devbox/dormant-old'`, axql.RunOptions{})
	if err != nil {
		t.Fatalf("UPDATE closed failed: %v", err)
	}
	if len(resClosed.Update.Targets) != 1 || resClosed.Update.Targets[0].DesiredStatus != axql.StatusClosed {
		t.Fatalf("unexpected closed preview: %+v", resClosed.Update)
	}
}

func TestUpdateNoHiddenPartialLimit(t *testing.T) {
	now := fixedNow()
	const count = 2500
	rows := make([]axql.Row, count)
	for i := range count {
		rows[i] = axql.Row{
			axql.SessionFieldID:     fmt.Sprintf("s-%04d", i),
			axql.SessionFieldStatus: "dormant",
		}
	}
	snap, err := axql.NewSnapshot(axql.SnapshotInput{Now: now, Sessions: rows})
	if err != nil {
		t.Fatal(err)
	}

	q, err := axql.Parse(`UPDATE sessions SET status = 'archived' WHERE status = 'dormant'`)
	if err != nil {
		t.Fatal(err)
	}

	// Running with PageLimit or PageOffset on UPDATE must be rejected loudly (no silent partial update).
	if _, err := snap.Run(context.Background(), q, axql.RunOptions{PageLimit: 10}); err == nil {
		t.Fatalf("expected error when PageLimit is set on UPDATE")
	} else if axqlErr, ok := axql.AsError(err); !ok || axqlErr.Diagnostics[0].Code != "ERR_UPDATE_NO_LIMIT" {
		t.Fatalf("expected ERR_UPDATE_NO_LIMIT, got %v", err)
	}

	// Full preview returns ALL 2500 targets with no hidden cap.
	res, err := snap.Run(context.Background(), q, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Update.Targets) != count || res.TotalMatched != count {
		t.Fatalf("got %d targets (total=%d), want %d", len(res.Update.Targets), res.TotalMatched, count)
	}
}

func TestUpdateValidationRejections(t *testing.T) {
	cases := []struct {
		name     string
		query    string
		wantKind axql.DiagnosticKind
		wantCode string
	}{
		{"missing_where", `UPDATE sessions SET status = 'archived'`, axql.DiagSemantic, "ERR_UPDATE_NO_WHERE"},
		{"readonly_locations", `UPDATE locations SET live = false WHERE id = 'k'`, axql.DiagSemantic, "ERR_READONLY_ENTITY"},
		{"non_updatable_field", `UPDATE sessions SET description = 'x' WHERE id = 's1'`, axql.DiagSemantic, "ERR_FIELD_NOT_UPDATABLE"},
		{"invalid_status_live", `UPDATE sessions SET status = 'live' WHERE id = 's1'`, axql.DiagSemantic, "ERR_INVALID_SET_VALUE"},
		{"invalid_status_case", `UPDATE sessions SET status = 'ARCHIVED' WHERE id = 's1'`, axql.DiagSemantic, "ERR_INVALID_SET_VALUE"},
		{"invalid_status_null", `UPDATE sessions SET status = NULL WHERE id = 's1'`, axql.DiagSemantic, "ERR_INVALID_SET_VALUE"},
		{"invalid_status_type", `UPDATE sessions SET status = 1 WHERE id = 's1'`, axql.DiagType, "ERR_SET_TYPE_MISMATCH"},
		{"non_const_set", `UPDATE sessions SET status = harness WHERE id = 's1'`, axql.DiagSemantic, "ERR_SET_MUST_BE_CONST"},
		{"duplicate_assignment", `UPDATE sessions SET status = 'archived', status = 'closed' WHERE id = 's1'`, axql.DiagSemantic, "ERR_DUPLICATE_ASSIGNMENT"},
		{"update_with_limit", `UPDATE sessions SET status = 'archived' WHERE id = 's1' LIMIT 1`, axql.DiagSemantic, "ERR_UPDATE_NO_LIMIT"},
		{"update_with_offset", `UPDATE sessions SET status = 'archived' WHERE id = 's1' OFFSET 1`, axql.DiagSemantic, "ERR_UPDATE_NO_LIMIT"},
		{"update_with_order", `UPDATE sessions SET status = 'archived' WHERE id = 's1' ORDER BY id`, axql.DiagSemantic, "ERR_UPDATE_NO_LIMIT"},
		{"where_not_bool", `UPDATE sessions SET status = 'archived' WHERE id`, axql.DiagType, "ERR_WHERE_NOT_BOOL"},
		{"location_unbounded", `UPDATE sessions SET location = 'axql_test'`, axql.DiagSemantic, "ERR_UPDATE_UNBOUNDED"},
		{"location_unbounded_order_only", `UPDATE sessions SET location = 'axql_test' ORDER BY created_timestamp ASC`, axql.DiagSemantic, "ERR_UPDATE_UNBOUNDED"},
		{"location_limit_without_order", `UPDATE sessions SET location = 'axql_test' WHERE harness = 'pi' LIMIT 5`, axql.DiagSemantic, "ERR_UPDATE_LIMIT_REQUIRES_ORDER"},
		{"location_with_offset", `UPDATE sessions SET location = 'axql_test' ORDER BY created_timestamp ASC LIMIT 5 OFFSET 1`, axql.DiagSemantic, "ERR_UPDATE_NO_LIMIT"},
		{"location_mixed_with_status", `UPDATE sessions SET status = 'archived', location = 'axql_test' WHERE id = 's1'`, axql.DiagSemantic, "ERR_UPDATE_MIXED_ASSIGNMENTS"},
		{"location_mixed_with_metadata", `UPDATE sessions SET name = 'x', location = 'axql_test' WHERE id = 's1'`, axql.DiagSemantic, "ERR_UPDATE_MIXED_ASSIGNMENTS"},
		{"status_mixed_with_archived", `UPDATE sessions SET status = 'archived', archived = false WHERE id = 's1'`, axql.DiagSemantic, "ERR_CONFLICTING_ASSIGNMENTS"},
		{"status_mixed_with_name", `UPDATE sessions SET status = 'archived', name = 'x' WHERE id = 's1'`, axql.DiagSemantic, "ERR_UPDATE_MIXED_ASSIGNMENTS"},
		{"metadata_missing_where", `UPDATE sessions SET name = 'x'`, axql.DiagSemantic, "ERR_UPDATE_NO_WHERE"},
		{"metadata_with_limit", `UPDATE sessions SET name = 'x' WHERE id = 's1' LIMIT 1`, axql.DiagSemantic, "ERR_UPDATE_NO_LIMIT"},
		{"metadata_with_order", `UPDATE sessions SET group = 'g' WHERE id = 's1' ORDER BY id`, axql.DiagSemantic, "ERR_UPDATE_NO_LIMIT"},
		{"metadata_with_offset", `UPDATE sessions SET labels = 'a=1' WHERE id = 's1' OFFSET 1`, axql.DiagSemantic, "ERR_UPDATE_NO_LIMIT"},
		{"name_non_string", `UPDATE sessions SET name = 42 WHERE id = 's1'`, axql.DiagType, "ERR_SET_TYPE_MISMATCH"},
		{"name_non_const", `UPDATE sessions SET name = harness WHERE id = 's1'`, axql.DiagSemantic, "ERR_SET_MUST_BE_CONST"},
		{"name_control_char", "UPDATE sessions SET name = E'bad\\nname' WHERE id = 's1'", axql.DiagSemantic, "ERR_INVALID_SET_VALUE"},
		{"name_too_long", fmt.Sprintf("UPDATE sessions SET name = '%s' WHERE id = 's1'", string(makeLongRunes(257))), axql.DiagLimit, "ERR_INVALID_SET_VALUE"},
		{"group_control_char", "UPDATE sessions SET group = E'bad\\tgroup' WHERE id = 's1'", axql.DiagSemantic, "ERR_INVALID_SET_VALUE"},
		{"group_too_long", fmt.Sprintf("UPDATE sessions SET group = '%s' WHERE id = 's1'", string(makeLongRunes(257))), axql.DiagLimit, "ERR_INVALID_SET_VALUE"},
		{"archived_null", `UPDATE sessions SET archived = NULL WHERE id = 's1'`, axql.DiagSemantic, "ERR_INVALID_SET_VALUE"},
		{"archived_string", `UPDATE sessions SET archived = 'true' WHERE id = 's1'`, axql.DiagType, "ERR_SET_TYPE_MISMATCH"},
		{"archived_non_const", `UPDATE sessions SET archived = live WHERE id = 's1'`, axql.DiagSemantic, "ERR_SET_MUST_BE_CONST"},
		{"labels_non_string", `UPDATE sessions SET labels = true WHERE id = 's1'`, axql.DiagType, "ERR_SET_TYPE_MISMATCH"},
		{"labels_control_char", "UPDATE sessions SET labels = E'env=dev\\nprod' WHERE id = 's1'", axql.DiagSemantic, "ERR_INVALID_SET_VALUE"},
		{"labels_leading_dash", `UPDATE sessions SET labels = '-drop' WHERE id = 's1'`, axql.DiagSemantic, "ERR_INVALID_SET_VALUE"},
		{"labels_empty_key", `UPDATE sessions SET labels = '=val' WHERE id = 's1'`, axql.DiagSemantic, "ERR_INVALID_SET_VALUE"},
		{"labels_empty_value", `UPDATE sessions SET labels = 'id=' WHERE id = 's1'`, axql.DiagSemantic, "ERR_INVALID_SET_VALUE"},
		{"labels_bad_punctuation", `UPDATE sessions SET labels = 'env=dev;drop' WHERE id = 's1'`, axql.DiagSemantic, "ERR_INVALID_SET_VALUE"},
		{"location_null", `UPDATE sessions SET location = NULL WHERE id = 's1'`, axql.DiagSemantic, "ERR_INVALID_SET_VALUE"},
		{"location_empty", `UPDATE sessions SET location = '' WHERE id = 's1'`, axql.DiagSemantic, "ERR_INVALID_LOCATION_NAME"},
		{"location_whitespace_only", `UPDATE sessions SET location = '   ' WHERE id = 's1'`, axql.DiagSemantic, "ERR_INVALID_LOCATION_NAME"},
		{"location_leading_space", `UPDATE sessions SET location = ' axql_test' WHERE id = 's1'`, axql.DiagSemantic, "ERR_INVALID_LOCATION_NAME"},
		{"location_control_char", "UPDATE sessions SET location = E'axql\\ntest' WHERE id = 's1'", axql.DiagSemantic, "ERR_INVALID_LOCATION_NAME"},
		{"location_non_string", `UPDATE sessions SET location = 42 WHERE id = 's1'`, axql.DiagType, "ERR_SET_TYPE_MISMATCH"},
		{"location_non_const", `UPDATE sessions SET location = id WHERE id = 's1'`, axql.DiagSemantic, "ERR_SET_MUST_BE_CONST"},
		{"removed_target_in_select", `SELECT target FROM sessions`, axql.DiagSchema, "ERR_UNKNOWN_FIELD"},
		{"create_bad_target", `CREATE SESSION 'axql_test'`, axql.DiagSyntax, "ERR_EXPECTED_CREATE_TARGET"},
		{"create_plural_target", `CREATE LOCATIONS 'axql_test'`, axql.DiagSyntax, "ERR_EXPECTED_CREATE_TARGET"},
		{"create_missing_name", `CREATE LOCATION`, axql.DiagSyntax, "ERR_EXPECTED_LOCATION_NAME"},
		{"create_unquoted_ident", `CREATE LOCATION axql_test`, axql.DiagSemantic, "ERR_CREATE_NAME_MUST_BE_CONST"},
		{"create_null_name", `CREATE LOCATION NULL`, axql.DiagSemantic, "ERR_INVALID_LOCATION_NAME"},
		{"create_int_name", `CREATE LOCATION 123`, axql.DiagType, "ERR_TYPE_MISMATCH"},
		{"create_empty_name", `CREATE LOCATION ''`, axql.DiagSemantic, "ERR_INVALID_LOCATION_NAME"},
		{"create_trimmed_mismatch", `CREATE LOCATION ' axql_test '`, axql.DiagSemantic, "ERR_INVALID_LOCATION_NAME"},
		{"create_trailing_tokens", `CREATE LOCATION 'axql_test' EXTRA`, axql.DiagSyntax, "ERR_TRAILING_TOKENS"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := axql.Parse(tc.query)
			if err == nil {
				t.Fatalf("expected error for %q, got nil", tc.query)
			}
			axqlErr, ok := axql.AsError(err)
			if !ok || len(axqlErr.Diagnostics) == 0 {
				t.Fatalf("expected *axql.Error, got %v", err)
			}
			d := axqlErr.Diagnostics[0]
			if d.Kind != tc.wantKind || d.Code != tc.wantCode {
				t.Fatalf("got (%s, %s: %s), want (%s, %s)", d.Kind, d.Code, d.Message, tc.wantKind, tc.wantCode)
			}
		})
	}
}

func TestCreateLocationPreviewAndLocationAliasSafety(t *testing.T) {
	now := fixedNow()
	snap, err := axql.NewSnapshot(axql.SnapshotInput{
		Now: now,
		Sessions: []axql.Row{
			{axql.SessionFieldID: "s1", axql.SessionFieldStatus: "stopped"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	q, err := axql.Parse(`CREATE LOCATION 'axql_test';`)
	if err != nil {
		t.Fatalf("Parse CREATE LOCATION failed: %v", err)
	}
	if q.Kind() != axql.StmtCreate || q.Entity() != axql.EntityLocations {
		t.Fatalf("unexpected query metadata: kind=%q entity=%q", q.Kind(), q.Entity())
	}
	if name, ok := q.CreateLocationName(); !ok || name != "axql_test" {
		t.Fatalf("CreateLocationName = (%q, %v), want ('axql_test', true)", name, ok)
	}
	if _, err := snap.Run(context.Background(), q, axql.RunOptions{PageLimit: 1}); err == nil {
		t.Fatal("expected PageLimit to be rejected on CREATE LOCATION")
	}
	res, err := snap.Run(context.Background(), q, axql.RunOptions{})
	if err != nil {
		t.Fatalf("Run CREATE LOCATION failed: %v", err)
	}
	if res.Kind != axql.StmtCreate || res.Create == nil || res.Create.Entity != axql.EntityLocations || res.Create.Name != "axql_test" {
		t.Fatalf("unexpected CreatePreview: %+v", res)
	}

	// LOCATION remains contextual so existing aliases named location still parse cleanly.
	sel, err := axql.Eval(context.Background(), snap, `SELECT id AS location FROM sessions`, axql.RunOptions{})
	if err != nil || len(sel.Columns) != 1 || sel.Columns[0].Name != "location" {
		t.Fatalf("SELECT id AS location failed: err=%v cols=%+v", err, sel.Columns)
	}
}

func TestUpdateLocationOrderNullsLastDeterministicTiesAndOptionalWhere(t *testing.T) {
	now := fixedNow()
	t1 := now.Add(-10 * 24 * time.Hour)
	t2 := now.Add(-8 * 24 * time.Hour)
	t3 := now.Add(-6 * 24 * time.Hour)

	sessions := []axql.Row{
		{

			axql.SessionFieldID:               "null-ts",
			axql.SessionFieldStatus:           "archived",
			axql.SessionFieldHarness:          "pi",
			axql.SessionFieldArchived:         true,
			axql.SessionFieldCreatedTimestamp: nil,
		},
		{

			axql.SessionFieldID:               "tie-b",
			axql.SessionFieldStatus:           "archived",
			axql.SessionFieldHarness:          "pi",
			axql.SessionFieldArchived:         true,
			axql.SessionFieldCreatedTimestamp: t1,
		},
		{

			axql.SessionFieldID:               "tie-a",
			axql.SessionFieldStatus:           "archived",
			axql.SessionFieldHarness:          "pi",
			axql.SessionFieldArchived:         true,
			axql.SessionFieldCreatedTimestamp: t1,
		},
		{

			axql.SessionFieldID:               "mid-codex",
			axql.SessionFieldStatus:           "stopped",
			axql.SessionFieldHarness:          "codex",
			axql.SessionFieldCreatedTimestamp: t2,
		},
		{

			axql.SessionFieldID:               "newer-pi",
			axql.SessionFieldStatus:           "archived",
			axql.SessionFieldHarness:          "pi",
			axql.SessionFieldArchived:         true,
			axql.SessionFieldCreatedTimestamp: t3,
		},
		{

			axql.SessionFieldID:               "null-ts-2",
			axql.SessionFieldStatus:           "stopped",
			axql.SessionFieldHarness:          "pi",
			axql.SessionFieldCreatedTimestamp: nil,
		},
	}

	snap, err := axql.NewSnapshot(axql.SnapshotInput{Now: now, Sessions: sessions})
	if err != nil {
		t.Fatal(err)
	}

	// Default placement query: no WHERE, ORDER BY created_timestamp ASC (NULLS LAST default), deterministic PK tie-break, LIMIT 5.
	q, err := axql.Parse(`UPDATE sessions SET location = 'axql_test' ORDER BY created_timestamp ASC LIMIT 5;`)
	if err != nil {
		t.Fatalf("Parse placement UPDATE failed: %v", err)
	}
	if lim, ok := q.Limit(); !ok || lim != 5 {
		t.Fatalf("Limit() = (%d, %v), want (5, true)", lim, ok)
	}
	res, err := snap.Run(context.Background(), q, axql.RunOptions{})
	if err != nil {
		t.Fatalf("Run placement UPDATE failed: %v", err)
	}
	if res.Update == nil || len(res.Update.Targets) != 5 || res.TotalMatched != 5 {
		t.Fatalf("unexpected placement preview count: total=%d update=%+v", res.TotalMatched, res.Update)
	}
	wantIDs := []string{"tie-a", "tie-b", "mid-codex", "newer-pi", "null-ts"}
	for i, want := range wantIDs {
		got := res.Update.Targets[i]
		if got.SessionID != want || got.DesiredLocation != "axql_test" || got.DesiredStatus != "" {
			t.Fatalf("target[%d] = %+v, want id=%s loc='axql_test'", i, got, want)
		}
	}

	// Optional WHERE + ORDER BY + LIMIT.
	resWhere, err := axql.Eval(context.Background(), snap, `UPDATE sessions SET location = 'axql_test' WHERE harness = 'pi' ORDER BY created_timestamp ASC LIMIT 2`, axql.RunOptions{})
	if err != nil {
		t.Fatalf("WHERE+ORDER+LIMIT failed: %v", err)
	}
	if len(resWhere.Update.Targets) != 2 || resWhere.Update.Targets[0].SessionID != "tie-a" || resWhere.Update.Targets[1].SessionID != "tie-b" {
		t.Fatalf("unexpected filtered ordered targets: %+v", resWhere.Update.Targets)
	}

	// Explicit NULLS FIRST overrides default NULLS LAST.
	resNullFirst, err := axql.Eval(context.Background(), snap, `UPDATE sessions SET location = 'axql_test' ORDER BY created_timestamp ASC NULLS FIRST LIMIT 2`, axql.RunOptions{})
	if err != nil {
		t.Fatalf("NULLS FIRST failed: %v", err)
	}
	if len(resNullFirst.Update.Targets) != 2 || resNullFirst.Update.Targets[0].SessionID != "null-ts" || resNullFirst.Update.Targets[1].SessionID != "null-ts-2" {
		t.Fatalf("unexpected NULLS FIRST targets: %+v", resNullFirst.Update.Targets)
	}

	// WHERE without LIMIT/ORDER BY is allowed for bounded placement selection.
	resWhereOnly, err := axql.Eval(context.Background(), snap, `UPDATE sessions SET location = 'axql_test' WHERE id = 'mid-codex'`, axql.RunOptions{})
	if err != nil {
		t.Fatalf("WHERE-only placement failed: %v", err)
	}
	if len(resWhereOnly.Update.Targets) != 1 || resWhereOnly.Update.Targets[0].SessionID != "mid-codex" {
		t.Fatalf("unexpected WHERE-only targets: %+v", resWhereOnly.Update.Targets)
	}
}

func TestParseLocationSpecAndQualifiedStatements(t *testing.T) {
	muxOwner, name, qualified, err := axql.ParseLocationSpec("axql_test")
	if err != nil || qualified || muxOwner != "" || name != "axql_test" {
		t.Fatalf("bare spec = (%q, %q, %v, %v), want ('', 'axql_test', false, nil)", muxOwner, name, qualified, err)
	}

	muxOwner, name, qualified, err = axql.ParseLocationSpec("tmux::axql_test")
	if err != nil || !qualified || muxOwner != "tmux" || name != "axql_test" {
		t.Fatalf("qualified spec = (%q, %q, %v, %v), want ('tmux', 'axql_test', true, nil)", muxOwner, name, qualified, err)
	}

	// Backend-qualified specs parse cleanly in both CREATE LOCATION and UPDATE SET location.
	qCreate, err := axql.Parse(`CREATE LOCATION 'tmux::axql_test';`)
	if err != nil {
		t.Fatalf("Parse qualified CREATE failed: %v", err)
	}
	if got, ok := qCreate.CreateLocationName(); !ok || got != "tmux::axql_test" {
		t.Fatalf("CreateLocationName = (%q, %v), want ('tmux::axql_test', true)", got, ok)
	}
	qUpdate, err := axql.Parse(`UPDATE sessions SET location = 'tmux::axql_test' ORDER BY created_timestamp ASC LIMIT 5;`)
	if err != nil {
		t.Fatalf("Parse qualified UPDATE failed: %v", err)
	}
	if assigns := qUpdate.Assignments(); len(assigns) != 1 || assigns[0].Value != "tmux::axql_test" {
		t.Fatalf("unexpected qualified UPDATE assignments: %+v", assigns)
	}

	invalidSpecs := []string{
		"",
		"   ",
		" leading",
		"trailing ",
		"::axql_test",
		"tmux::",
		"tmux::a::b",
		"TMUX::axql_test",
		"bad mux::axql_test",
		"tmux:: leading",
		"tmux::axql\ntest",
	}
	for _, spec := range invalidSpecs {
		if _, _, _, err := axql.ParseLocationSpec(spec); err == nil {
			t.Fatalf("expected ParseLocationSpec(%q) to fail", spec)
		}
	}
}

func makeLongRunes(n int) []rune {
	out := make([]rune, n)
	for i := range out {
		out[i] = 'a'
	}
	return out
}

func TestUpdateMetadataAssignmentsAndNormalization(t *testing.T) {
	// Schema marks name, group, labels, archived as updatable.
	sessions, ok := axql.Schema().Entity(axql.EntitySessions)
	if !ok {
		t.Fatal("sessions entity missing")
	}
	for _, fname := range []string{axql.SessionFieldStatus, axql.SessionFieldName, axql.SessionFieldGroup, axql.SessionFieldLabels, axql.SessionFieldArchived} {
		f, found := sessions.Field(fname)
		if !found || !f.Updatable {
			t.Fatalf("expected sessions.%s to be updatable: found=%v field=%+v", fname, found, f)
		}
	}

	// Combined metadata update with label normalization (comma + space, dedup, sorted).
	q, err := axql.Parse(`UPDATE sessions SET name = 'API Audit', group = 'wave1', labels = 'team=ops, pinned, env=prod, team=ops, ax.parent=root-1', archived = TRUE WHERE id = 's1'`)
	if err != nil {
		t.Fatalf("Parse metadata UPDATE failed: %v", err)
	}
	assigns := q.Assignments()
	if len(assigns) != 4 {
		t.Fatalf("expected 4 assignments, got %+v", assigns)
	}
	want := []axql.Assignment{
		{Field: "name", Value: "API Audit"},
		{Field: "group", Value: "wave1"},
		{Field: "labels", Value: "ax.parent=root-1 env=prod pinned team=ops"},
		{Field: "archived", Value: true},
	}
	for i := range want {
		if assigns[i] != want[i] {
			t.Fatalf("assignment[%d] = %+v, want %+v", i, assigns[i], want[i])
		}
	}

	// NULL clears name, group, labels to "" and archived = FALSE parses as false.
	qNull, err := axql.Parse(`UPDATE sessions SET name = NULL, group = NULL, labels = NULL, archived = FALSE WHERE id = 's1'`)
	if err != nil {
		t.Fatalf("Parse NULL metadata UPDATE failed: %v", err)
	}
	wantNull := []axql.Assignment{
		{Field: "name", Value: ""},
		{Field: "group", Value: ""},
		{Field: "labels", Value: ""},
		{Field: "archived", Value: false},
	}
	for i, a := range qNull.Assignments() {
		if a != wantNull[i] {
			t.Fatalf("null assignment[%d] = %+v, want %+v", i, a, wantNull[i])
		}
	}

	// Empty / whitespace labels clear to "".
	qEmptyLabels, err := axql.Parse(`UPDATE sessions SET labels = '  ,  ' WHERE id = 's1'`)
	if err != nil {
		t.Fatalf("Parse empty labels failed: %v", err)
	}
	if a := qEmptyLabels.Assignments(); len(a) != 1 || a[0].Value != "" {
		t.Fatalf("empty labels assignment = %+v, want ''", a)
	}

	// Exactly 256 runes accepted for name/group.
	maxName := string(makeLongRunes(256))
	if _, err := axql.Parse(fmt.Sprintf("UPDATE sessions SET name = '%s', group = '%s' WHERE id = 's1'", maxName, maxName)); err != nil {
		t.Fatalf("256-rune name/group rejected: %v", err)
	}

	// Conflicting values for the same label key are rejected.
	if _, err := axql.Parse(`UPDATE sessions SET labels = 'env=dev env=prod' WHERE id = 's1'`); err == nil {
		t.Fatalf("expected conflicting duplicate label key to fail")
	}
}
