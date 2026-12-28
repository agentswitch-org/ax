package axql_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
)

func TestAXQLPresetsLocalPanesIsolatedFromPublicCatalog(t *testing.T) {
	// Public schema, entity names, completion, and default Parse must never expose panes.
	if _, ok := axql.Schema().Entity(axql.EntityPanes); ok {
		t.Fatal("public Schema() must not include picker-local panes entity")
	}
	if slices.Contains(axql.EntityNames(true), axql.EntityPanes) {
		t.Fatal("public EntityNames(true) must not include picker-local panes entity")
	}
	comp := axql.Complete("SELECT * FROM pan", len("SELECT * FROM pan"))
	for _, c := range comp.Candidates {
		if strings.EqualFold(c.Label, axql.EntityPanes) {
			t.Fatalf("public Complete() leaked panes entity: %+v", c)
		}
	}
	if _, err := axql.Parse("SELECT id, process FROM panes"); err == nil {
		t.Fatal("default Parse() unexpectedly accepted picker-local panes entity")
	}

	// Mutations against panes are rejected even when AllowLocalPanes is set.
	opts := axql.ParseOptions{AllowLocalPanes: true}
	if _, err := axql.ParseWithOptions("UPDATE panes SET title = 'x'", opts); err == nil {
		t.Fatal("UPDATE panes unexpectedly succeeded")
	}
	if _, err := axql.ParseReadOnlySelect("UPDATE sessions SET status = 'archived'", opts); err == nil {
		t.Fatal("ParseReadOnlySelect unexpectedly accepted UPDATE")
	}

	// Verify picker-local panes schema has no command-body / sensitive fields.
	paneSpec := axql.LocalPanesEntitySpec()
	if !paneSpec.ReadOnly || paneSpec.Name != axql.EntityPanes {
		t.Fatalf("unexpected panes spec: %+v", paneSpec)
	}
	for _, forbidden := range []string{"start", "cmd", "argv", "command", "screen", "pid", "tty", "raw_cmd"} {
		if _, ok := paneSpec.Field(forbidden); ok {
			t.Fatalf("panes schema must not expose field %q", forbidden)
		}
		if err := axql.ValidatePredicate(axql.EntityPanes, forbidden+" = 'x'", opts); err == nil {
			t.Fatalf("ValidatePredicate accepted forbidden field %q on panes", forbidden)
		}
	}

	// Opt-in SELECT against panes and JOIN with locations works via existing engine & snapshot.
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	locKey := axql.OpaqueLocationKey("", "tmux::1:$1:@1")
	snap, err := axql.NewSnapshot(axql.SnapshotInput{
		Now: now,
		Locations: []axql.Row{{
			axql.LocationFieldID:   locKey,
			axql.LocationFieldPath: "work / dev",
			axql.LocationFieldMux:  "tmux",
			axql.LocationFieldKind: axql.LocationKindConcrete,
			axql.LocationFieldLive: true,
		}},
		Panes: []axql.Row{
			{
				axql.PaneFieldID:               "proc-111111111111111111111111",
				axql.PaneFieldProcess:          "nvim",
				axql.PaneFieldShell:            false,
				axql.PaneFieldTitle:            "main.go",
				axql.PaneFieldDir:              "/repo",
				axql.PaneFieldMux:              "tmux",
				axql.PaneFieldLocation:         "work / dev",
				axql.PaneFieldLocationID:       locKey,
				axql.PaneFieldLive:             true,
				axql.PaneFieldUpdatedTimestamp: now,
			},
			{
				axql.PaneFieldID:               "proc-222222222222222222222222",
				axql.PaneFieldProcess:          "zsh",
				axql.PaneFieldShell:            true,
				axql.PaneFieldTitle:            "work / dev",
				axql.PaneFieldDir:              "/repo",
				axql.PaneFieldMux:              "tmux",
				axql.PaneFieldLocation:         "work / dev",
				axql.PaneFieldLocationID:       locKey,
				axql.PaneFieldLive:             true,
				axql.PaneFieldUpdatedTimestamp: now,
			},
		},
		PaneRefs: []any{"ref-nvim", "ref-zsh"},
	})
	if err != nil {
		t.Fatalf("NewSnapshot: %v", err)
	}
	if snap.Count(axql.EntitySessions) != 0 {
		t.Fatalf("panes leaked into sessions table: count=%d", snap.Count(axql.EntitySessions))
	}

	q, err := axql.ComposeSelect(axql.SelectComposition{
		Entity:     axql.EntityPanes,
		GroupExprs: []string{"mux", "process"},
		WhereGroups: []axql.PredicateGroup{
			{Label: "panes", Predicates: []string{"shell = false"}},
		},
	}, opts)
	if err != nil {
		t.Fatalf("ComposeSelect panes: %v", err)
	}
	res, err := axql.Run(context.Background(), snap, q, axql.RunOptions{})
	if err != nil {
		t.Fatalf("Run panes: %v", err)
	}
	if len(res.Rows) != 1 {
		t.Fatalf("got %d pane rows, want 1", len(res.Rows))
	}
	if res.Rows[0].SourceKey != "proc-111111111111111111111111" || res.Rows[0].SourceRef != "ref-nvim" || res.Rows[0].SessionKey != "" {
		t.Fatalf("unexpected pane row identity: %+v", res.Rows[0])
	}
	if got := res.Rows[0].Values[1:]; !slices.Equal(got, []any{"tmux", "nvim"}) {
		t.Fatalf("pane group values = %v, want [tmux nvim]", got)
	}
}

func TestAXQLPresetsRejectBypassMutationsAndAggregates(t *testing.T) {
	// Single read-only SELECT only: reject mutations, stacking, and NUL bytes.
	badSelects := []string{
		"",
		"   ",
		"UPDATE sessions SET status = 'archived' WHERE id = 's1'",
		"CREATE LOCATION 'foo'",
		"SELECT id FROM sessions; UPDATE sessions SET status = 'archived'",
		"SELECT id FROM sessions; SELECT id FROM hosts",
		"SELECT id FROM sessions\x00",
	}
	for _, sql := range badSelects {
		if _, err := axql.ParseReadOnlySelect(sql, axql.ParseOptions{}); err == nil {
			t.Errorf("ParseReadOnlySelect(%q) unexpectedly succeeded", sql)
		}
	}

	// Parser bypass / stacking / type errors in standalone filter predicates.
	badPreds := []string{
		"",
		"   ",
		"true) OR true",
		"live = true; UPDATE sessions SET archived = true",
		"live = true FROM sessions",
		"live = true ORDER BY id",
		"123",
		"'hello'",
		"live = 'yes'",
		"COUNT(*) > 0",
		"ROW_NUMBER() OVER () = 1",
		"unknown_col = true",
		"live = true\x00",
	}
	for _, expr := range badPreds {
		if err := axql.ValidatePredicate(axql.EntitySessions, expr, axql.ParseOptions{}); err == nil {
			t.Errorf("ValidatePredicate(%q) unexpectedly succeeded", expr)
		}
	}

	// Group expressions must be scalar projections, never aggregates, windows, durations, or stacked fragments.
	badGroups := []string{
		"",
		"COUNT(*)",
		"MAX(updated_timestamp)",
		"ROW_NUMBER() OVER (ORDER BY id)",
		"DAYS(1)",
		"harness, dir",
		"harness FROM sessions",
		"harness; UPDATE sessions SET archived = true",
		"nonexistent_field",
	}
	for _, expr := range badGroups {
		if _, err := axql.ValidateGroupExpr(axql.EntitySessions, expr, axql.ParseOptions{}); err == nil {
			t.Errorf("ValidateGroupExpr(%q) unexpectedly succeeded", expr)
		}
	}
}

func TestAXQLPresetsComposeCommentSafetyAndAndOrSemantics(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	snap, err := axql.NewSnapshot(axql.SnapshotInput{
		Now: now,
		Sessions: []axql.Row{
			{axql.SessionFieldID: "s1", axql.SessionFieldStatus: "working", axql.SessionFieldHarness: "claude", axql.SessionFieldHost: nil, axql.SessionFieldDir: "/a", axql.SessionFieldLive: true, axql.SessionFieldArchived: false, axql.SessionFieldYolo: true, axql.SessionFieldUpdatedTimestamp: now.Add(-1 * time.Hour)},
			{axql.SessionFieldID: "s2", axql.SessionFieldStatus: "idle", axql.SessionFieldHarness: "codex", axql.SessionFieldHost: "peer1", axql.SessionFieldDir: "/b", axql.SessionFieldLive: true, axql.SessionFieldArchived: false, axql.SessionFieldYolo: false, axql.SessionFieldUpdatedTimestamp: now.Add(-2 * time.Hour)},
			{axql.SessionFieldID: "s3", axql.SessionFieldStatus: "idle", axql.SessionFieldHarness: "pi", axql.SessionFieldHost: nil, axql.SessionFieldDir: "/a", axql.SessionFieldLive: true, axql.SessionFieldArchived: false, axql.SessionFieldYolo: true, axql.SessionFieldUpdatedTimestamp: now.Add(-48 * time.Hour)},
		},
	})
	if err != nil {
		t.Fatalf("NewSnapshot: %v", err)
	}

	// Trailing line comment in one predicate must NOT swallow subsequent ANDed predicates.
	q, err := axql.ComposeSelect(axql.SelectComposition{
		Entity:     axql.EntitySessions,
		GroupExprs: []string{"COALESCE(host, 'local')", "dir"},
		WhereGroups: []axql.PredicateGroup{
			{Label: "state", Predicates: []string{"live = true -- comment that would break naive string concat"}},
			{Label: "harness", Predicates: []string{"harness = 'claude'", "harness = 'codex'"}},
			{Label: "recent", Predicates: []string{"updated_timestamp >= AGO('24h')"}},
		},
	}, axql.ParseOptions{})
	if err != nil {
		t.Fatalf("ComposeSelect: %v", err)
	}
	if q.Aggregated() {
		t.Fatal("composed group projections must not mark query Aggregated")
	}
	if !q.UsesClock() {
		t.Fatal("expected UsesClock() == true for AGO('24h')")
	}
	if q.RequiresTranscript() {
		t.Fatal("sessions composition must not require transcripts")
	}

	res, err := axql.Run(context.Background(), snap, q, axql.RunOptions{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(res.Rows) != 2 {
		t.Fatalf("got %d rows, want 2 (s1 and s2)", len(res.Rows))
	}
	if res.Rows[0].SessionKey != "s1" || !slices.Equal(res.Rows[0].Values[1:], []any{"local", "/a"}) {
		t.Fatalf("row 0 = %+v", res.Rows[0])
	}
	if res.Rows[1].SessionKey != "s2" || !slices.Equal(res.Rows[1].Values[1:], []any{"peer1", "/b"}) {
		t.Fatalf("row 1 = %+v", res.Rows[1])
	}
}

func TestAXQLPresetsRefineSelectJoinsAggregatesAndLimits(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	locA := axql.OpaqueLocationKey("", "tmux::1:$1:@1")
	locB := axql.OpaqueLocationKey("peer1", "tmux::1:$1:@2")
	snap, err := axql.NewSnapshot(axql.SnapshotInput{
		Now: now,
		Sessions: []axql.Row{
			{axql.SessionFieldID: "s1", axql.SessionFieldStatus: "working", axql.SessionFieldHarness: "claude", axql.SessionFieldHost: nil, axql.SessionFieldLive: true},
			{axql.SessionFieldID: "peer1/s2", axql.SessionFieldStatus: "idle", axql.SessionFieldHarness: "codex", axql.SessionFieldHost: "peer1", axql.SessionFieldLive: true},
		},
		Locations: []axql.Row{
			{axql.LocationFieldID: locA, axql.LocationFieldPath: "work / one", axql.LocationFieldHost: nil, axql.LocationFieldKind: axql.LocationKindConcrete, axql.LocationFieldLive: true},
			{axql.LocationFieldID: locB, axql.LocationFieldPath: "work / two", axql.LocationFieldHost: "peer1", axql.LocationFieldKind: axql.LocationKindConcrete, axql.LocationFieldLive: true},
		},
		SessionLocations: []axql.Row{
			{axql.SessionLocationFieldID: axql.OpaqueSessionLocationKey("s1", locA), axql.SessionLocationFieldSessionID: "s1", axql.SessionLocationFieldLocationID: locA, axql.SessionLocationFieldPreferred: true, axql.SessionLocationFieldRepresentative: true},
			{axql.SessionLocationFieldID: axql.OpaqueSessionLocationKey("peer1/s2", locB), axql.SessionLocationFieldSessionID: "peer1/s2", axql.SessionLocationFieldLocationID: locB, axql.SessionLocationFieldHost: "peer1", axql.SessionLocationFieldPreferred: true, axql.SessionLocationFieldRepresentative: true},
		},
	})
	if err != nil {
		t.Fatalf("NewSnapshot: %v", err)
	}

	// Refine a JOIN query with unqualified base-entity predicate (`host IS NULL`) and group expr (`harness`).
	joinSQL := "SELECT s.id, l.path FROM sessions s INNER JOIN session_locations sl ON s.id = sl.session_id INNER JOIN locations l ON sl.location_id = l.id"
	q, baseCols, err := axql.RefineSelect(
		joinSQL,
		[]axql.PredicateGroup{{Label: "host", Predicates: []string{"host IS NULL"}}},
		[]string{"harness"},
		axql.ParseOptions{},
	)
	if err != nil {
		t.Fatalf("RefineSelect join: %v", err)
	}
	if baseCols != 2 || len(q.Columns()) != 3 {
		t.Fatalf("baseCols=%d totalCols=%d, want 2 and 3", baseCols, len(q.Columns()))
	}
	res, err := axql.Run(context.Background(), snap, q, axql.RunOptions{})
	if err != nil {
		t.Fatalf("Run refined join: %v", err)
	}
	if len(res.Rows) != 1 || res.Rows[0].SessionKey != "s1" || res.Rows[0].Values[0] != "s1" || res.Rows[0].Values[1] != "work / one" || res.Rows[0].Values[2] != "claude" {
		t.Fatalf("unexpected refined join rows: %+v", res.Rows)
	}

	// Aggregated SELECT view rejects per-row group dimensions explicitly.
	aggSQL := "SELECT harness, COUNT(*) AS n FROM sessions GROUP BY harness"
	if _, _, err := axql.RefineSelect(aggSQL, nil, []string{"harness"}, axql.ParseOptions{}); err == nil {
		t.Fatal("expected explicit error applying per-row group dimensions to aggregated SELECT view")
	}

	// Operator precedence preservation: refining `WHERE a OR b` with `c` must evaluate as `(a OR b) AND c`,
	// never `a OR (b AND c)`.
	orBase := "SELECT id FROM sessions WHERE harness = 'claude' OR harness = 'codex'"
	precQ, _, err := axql.RefineSelect(
		orBase,
		[]axql.PredicateGroup{{Label: "host", Predicates: []string{"host = 'peer1'"}}},
		nil,
		axql.ParseOptions{},
	)
	if err != nil {
		t.Fatalf("RefineSelect precedence: %v", err)
	}
	precRes, err := axql.Run(context.Background(), snap, precQ, axql.RunOptions{})
	if err != nil {
		t.Fatalf("Run precedence: %v", err)
	}
	if len(precRes.Rows) != 1 || precRes.Rows[0].SessionKey != "peer1/s2" {
		t.Fatalf("precedence broken: got %+v, want only peer1/s2", precRes.Rows)
	}

	// Cumulative MaxExprNodes limit is preserved under composition.
	tight := axql.DefaultLimits()
	tight.MaxExprNodes = 4
	_, err = axql.ComposeSelect(axql.SelectComposition{
		Entity: axql.EntitySessions,
		WhereGroups: []axql.PredicateGroup{
			{Predicates: []string{"live = true"}},
			{Predicates: []string{"archived = false"}},
			{Predicates: []string{"yolo = true"}},
		},
	}, axql.ParseOptions{Limits: tight})
	if err == nil {
		t.Fatal("expected MaxExprNodes limit error")
	}
	if aerr, ok := axql.AsError(err); !ok || len(aerr.Diagnostics) == 0 || aerr.Diagnostics[0].Kind != axql.DiagLimit {
		t.Fatalf("expected DiagLimit error, got %v", err)
	}

	// Base-qualified predicates and group expressions rewrite cleanly onto both
	// single-table aliased and joined aliased SELECT views.
	for _, tc := range []struct {
		name string
		sql  string
	}{
		{"single_aliased", "SELECT s.id FROM sessions AS s"},
		{"joined_aliased", "SELECT s.id, l.path FROM sessions AS s INNER JOIN session_locations sl ON s.id = sl.session_id INNER JOIN locations l ON sl.location_id = l.id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rq, _, err := axql.RefineSelect(
				tc.sql,
				[]axql.PredicateGroup{{Label: "q", Predicates: []string{"sessions.host IS NULL AND sessions.harness = 'claude'"}}},
				[]string{"sessions.harness"},
				axql.ParseOptions{},
			)
			if err != nil {
				t.Fatalf("RefineSelect(%s): %v", tc.name, err)
			}
			rres, err := axql.Run(context.Background(), snap, rq, axql.RunOptions{})
			if err != nil {
				t.Fatalf("Run(%s): %v", tc.name, err)
			}
			if len(rres.Rows) != 1 || rres.Rows[0].SessionKey != "s1" || rres.Rows[0].Values[len(rres.Rows[0].Values)-1] != "claude" {
				t.Fatalf("unexpected rows for %s: %+v", tc.name, rres.Rows)
			}
		})
	}

	// ComposeSelect rejects aggregates and window functions in OrderBy while
	// allowing scalar/duration OrderBy expressions.
	for _, badOrder := range []string{"COUNT(*)", "ROW_NUMBER() OVER (ORDER BY id)"} {
		if _, err := axql.ComposeSelect(axql.SelectComposition{
			Entity:  axql.EntitySessions,
			OrderBy: []axql.OrderExpr{{Expr: badOrder}},
		}, axql.ParseOptions{}); err == nil {
			t.Fatalf("ComposeSelect unexpectedly allowed OrderBy %q", badOrder)
		}
	}
	if _, err := axql.ComposeSelect(axql.SelectComposition{
		Entity:  axql.EntitySessions,
		OrderBy: []axql.OrderExpr{{Expr: "updated_timestamp - created_timestamp", Desc: true}},
	}, axql.ParseOptions{}); err != nil {
		t.Fatalf("ComposeSelect rejected valid duration OrderBy: %v", err)
	}

	// HasWindows reports window/QUALIFY queries accurately.
	winQ, err := axql.Parse("SELECT id FROM sessions QUALIFY ROW_NUMBER() OVER (PARTITION BY harness ORDER BY id) = 1")
	if err != nil || !winQ.HasWindows() {
		t.Fatalf("expected HasWindows=true, got %v (err=%v)", winQ != nil && winQ.HasWindows(), err)
	}
	plainQ, err := axql.Parse("SELECT id FROM sessions WHERE live = true")
	if err != nil || plainQ.HasWindows() {
		t.Fatalf("expected HasWindows=false, got %v (err=%v)", plainQ != nil && plainQ.HasWindows(), err)
	}
}
