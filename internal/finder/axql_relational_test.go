package finder

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestAXQLRelationalSessionBearingOpenAndApplyUsesSessionKeysOnly(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "remote-bravo", Harness: "codex", Dir: "/src/b", Last: now.Add(-time.Minute)}, Host: "peer1"},
		{Details: session.Details{ID: "s3", Name: "decoy-charlie", Harness: "pi", Dir: "/src/c", Last: now.Add(-2 * time.Minute)}},
	}

	cases := []struct {
		name        string
		sql         string
		entity      string
		cols        []string
		rows        [][]any
		keys        []string
		sessionKeys []string
		wantSummary string
		wantHost    string
	}{
		{
			name:        "sessions_joined_with_locations",
			sql:         "SELECT s.name, l.path, sl.preferred FROM sessions s JOIN session_locations sl ON s.id = sl.session_id JOIN locations l ON sl.location_id = l.id",
			entity:      axql.EntitySessions,
			cols:        []string{"name", "path", "preferred"},
			rows:        [][]any{{"alpha", "work / dev", true}, {"alpha", "work / review", false}, {"remote-bravo", "ops / run", true}},
			keys:        []string{"s3", "s3|loc:2", "s1|loc:3"}, // deliberately collides with wrong Session IDs
			sessionKeys: []string{"s1", "s1", "peer1/s2"},
			wantSummary: "sessions (joined)",
		},
		{
			name:        "session_activity_view",
			sql:         "SELECT id, last_user_message FROM session_activity ORDER BY last_user_timestamp DESC",
			entity:      axql.EntitySessionActivity,
			cols:        []string{"id", "last_user_message"},
			rows:        [][]any{{"peer1/s2", "ship it"}, {"s1", "check logs"}},
			keys:        []string{"s3", "s3-other"},
			sessionKeys: []string{"peer1/s2", "s1"},
			wantSummary: "session_activity",
			wantHost:    "Host: local",
		},
		{
			name:        "session_locations_table",
			sql:         "SELECT session_id, location_id, preferred, representative FROM session_locations",
			entity:      axql.EntitySessionLocations,
			cols:        []string{"session_id", "location_id", "preferred", "representative"},
			rows:        [][]any{{"s1", "loc:1", true, true}, {"s1", "loc:2", false, false}, {"s2", "loc:3", true, true}},
			keys:        []string{"s3", "sl:2", "sl:3"},
			sessionKeys: []string{"s1", "s1", "peer1/s2"},
			wantSummary: "session_locations",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newIsolatedMessagePicker(t, sessions, func(_ context.Context, req service.AXQLRequest, allowWrite bool) (service.AXQLResponse, error) {
				if allowWrite {
					t.Fatalf("%s unexpectedly requested allowWrite=true", tc.name)
				}
				return service.AXQLResponse{
					Kind:        string(axql.StmtSelect),
					Entity:      tc.entity,
					Columns:     tc.cols,
					Rows:        tc.rows,
					Keys:        tc.keys,
					SessionKeys: tc.sessionKeys,
					Total:       len(tc.rows),
					PageSize:    25,
				}, nil
			})

			// 1. Run, inspect projected headers + controls, and press Enter on row 0: must open SessionKeys[0], never Keys[0].
			p.axqlLastQuery = tc.sql
			opened, frame := runAXQLTrigger(t, p, func() bool { return p.dispatch(keys.Query) }, ev{t: evShiftEnter}, ev{t: evEnter})
			if !opened || len(p.choice.Picked) != 1 || session.Key(p.choice.Picked[0]) != tc.sessionKeys[0] {
				t.Fatalf("%s Enter opened %+v, want %q\n%s", tc.name, p.choice.Picked, tc.sessionKeys[0], frame)
			}
			for _, want := range []string{tc.wantSummary, "open (Enter)", "apply (a)", tc.cols[0]} {
				if !strings.Contains(frame, want) {
					t.Fatalf("%s frame missing %q:\n%s", tc.name, want, frame)
				}
			}
			if tc.wantHost != "" && !strings.Contains(frame, tc.wantHost) {
				t.Fatalf("%s frame missing %q:\n%s", tc.name, tc.wantHost, frame)
			}

			// 2. Apply ('a') deduplicates SessionKeys and never admits decoy s3 from Keys.
			p.dismissAXQLResults()
			p.choice = Choice{}
			opened, _ = runAXQLTrigger(t, p, func() bool { return p.dispatch(keys.Query) }, ev{t: evShiftEnter}, ev{t: evRune, r: 'a'})
			if opened || !p.axqlFilter.active {
				t.Fatalf("%s apply failed: opened=%v active=%v", tc.name, opened, p.axqlFilter.active)
			}
			if slices.Contains(p.axqlFilter.keyOrder, "s3") || len(p.axqlFilter.keyOrder) != 2 {
				t.Fatalf("%s deduplicated SessionKeys = %v, want 2 unique owners without s3", tc.name, p.axqlFilter.keyOrder)
			}
			p.clearAXQLFilter()
		})
	}
}

func TestAXQLDistinctGridHasNoSessionOwner(t *testing.T) {
	p := newAXQLFixture(t, []session.Session{
		{Details: session.Details{ID: "s1", Harness: "codex"}},
		{Details: session.Details{ID: "s2", Harness: "codex"}},
		{Details: session.Details{ID: "s3", Harness: "claude"}},
	}, nil).picker
	openInlineAXQL(p, "select distinct harness\nfrom sessions;")
	driveAXQLEvs(t, p, ev{t: evShiftEnter})
	res, ok := p.axql.currentResp()
	if !ok || !res.Aggregated || len(res.SessionKeys) != 0 || len(res.Rows) != 2 || res.Rows[0][0] != "claude" || res.Rows[1][0] != "codex" {
		t.Fatalf("distinct result: %+v, %s", res, p.axql.errText)
	}
	if p.handle(ev{t: evEnter}) || len(p.choice.Picked) > 0 {
		t.Fatal("opened a Session from a collapsed row")
	}
}

func TestAXQLRelationalAggregatesAndNonOwningDisableOpenAndApply(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now}},
	}

	cases := []struct {
		name        string
		sql         string
		resp        service.AXQLResponse
		wantInFrame []string
	}{
		{
			name: "grouped_sessions_with_float_avg",
			sql:  "SELECT harness, COUNT(*) AS n, AVG(context_pct) AS avg_ctx FROM sessions GROUP BY harness",
			resp: service.AXQLResponse{
				Kind:        string(axql.StmtSelect),
				Entity:      axql.EntitySessions,
				Aggregated:  true,
				Columns:     []string{"harness", "n", "avg_ctx"},
				ColumnTypes: []string{"string", "int", "float"},
				Rows:        [][]any{{"claude", int64(2), float64(42.5)}, {"codex", int64(1), nil}},
				Keys:        []string{"grp:claude", "grp:codex"},
				Total:       2,
			},
			wantInFrame: []string{"sessions (grouped)", "avg_ctx", "42.5", "NULL"},
		},
		{
			name: "aggregated_with_forged_session_keys_still_disabled",
			sql:  "SELECT harness, COUNT(*) FROM sessions GROUP BY harness",
			resp: service.AXQLResponse{
				Kind:        string(axql.StmtSelect),
				Entity:      axql.EntitySessions,
				Aggregated:  true,
				Columns:     []string{"harness", "count"},
				Rows:        [][]any{{"claude", int64(1)}},
				Keys:        []string{"grp:claude"},
				SessionKeys: []string{"s1"}, // forged by a buggy/malicious server
				Total:       1,
			},
			wantInFrame: []string{"sessions (grouped)"},
		},
		{
			name: "grouped_messages_disabled",
			sql:  "SELECT role, COUNT(*) FROM messages GROUP BY role",
			resp: service.AXQLResponse{
				Kind:       string(axql.StmtSelect),
				Entity:     axql.EntityMessages,
				Aggregated: true,
				Columns:    []string{"role", "count"},
				Rows:       [][]any{{"user", int64(5)}},
				Keys:       []string{"grp:user"},
				Total:      1,
			},
			wantInFrame: []string{"messages (grouped)", "Host: local"},
		},
		{
			name: "location_occupancy_view_non_owning",
			sql:  "SELECT path, kind, session_count, shell_only FROM location_occupancy WHERE kind = 'concrete'",
			resp: service.AXQLResponse{
				Kind:    string(axql.StmtSelect),
				Entity:  axql.EntityLocationOccupancy,
				Columns: []string{"path", "kind", "session_count", "shell_only"},
				Rows:    [][]any{{"work / dev", "concrete", int64(2), false}},
				Keys:    []string{"loc:1"},
				Total:   1,
			},
			wantInFrame: []string{"location_occupancy", "work / dev", "concrete"},
		},
		{
			name: "host_summary_view_non_owning_even_with_forged_session_keys",
			sql:  "SELECT name, status, session_count, live_session_count, location_count FROM host_summary",
			resp: service.AXQLResponse{
				Kind:        string(axql.StmtSelect),
				Entity:      axql.EntityHostSummary,
				Columns:     []string{"name", "status", "session_count", "live_session_count", "location_count"},
				Rows:        [][]any{{"local", "local", int64(2), int64(1), int64(3)}},
				Keys:        []string{"host:local"},
				SessionKeys: []string{"s1"}, // forged
				Total:       1,
			},
			wantInFrame: []string{"host_summary", "local"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newIsolatedMessagePicker(t, sessions, func(_ context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
				return tc.resp, nil
			})
			openInlineAXQL(p, tc.sql)
			p.runAXQLQuery()
			if p.axql.focused || !p.axqlResultsActive() || p.axql.errText != "" {
				t.Fatalf("%s runAXQLQuery failed: focused=%v active=%v err=%q", tc.name, p.axql.focused, p.axqlResultsActive(), p.axql.errText)
			}
			plain := view.StripANSI(strings.Join(p.frameLines(), "\n"))
			for _, want := range tc.wantInFrame {
				if !strings.Contains(plain, want) {
					t.Fatalf("%s frame missing %q:\n%s", tc.name, want, plain)
				}
			}
			if strings.Contains(plain, "open (Enter)") || strings.Contains(plain, "apply (a)") {
				t.Fatalf("%s unexpectedly advertised open/apply controls:\n%s", tc.name, plain)
			}
			if p.handle(ev{t: evEnter}) || p.dispatchAXQLControl('O') || len(p.choice.Picked) != 0 {
				t.Fatalf("%s unexpectedly allowed opening a Session", tc.name)
			}
			if p.handle(ev{t: evRune, r: 'a'}) || p.dispatchAXQLControl('a') || p.axqlFilter.active {
				t.Fatalf("%s unexpectedly allowed applying picker filter", tc.name)
			}
			if _, err := collectAllAXQLSessionKeys(context.Background(), p.AXQL, service.AXQLRequest{Query: tc.sql}); err == nil {
				t.Fatalf("%s collectAllAXQLSessionKeys unexpectedly succeeded", tc.name)
			}
		})
	}
}

func TestAXQLRelationalMalformedRowsAndStrictPaging(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now}},
	}

	// 1. Malformed SessionKeys on sessions hides footer controls and blocks Enter/'a' without using Keys.
	for _, tc := range []struct {
		name string
		resp service.AXQLResponse
	}{
		{
			name: "missing_session_keys",
			resp: service.AXQLResponse{Kind: string(axql.StmtSelect), Entity: axql.EntitySessions, Columns: []string{"id"}, Rows: [][]any{{"s1"}}, Keys: []string{"s1"}, Total: 1},
		},
		{
			name: "whitespace_session_key",
			resp: service.AXQLResponse{Kind: string(axql.StmtSelect), Entity: axql.EntitySessionLocations, Columns: []string{"session_id"}, Rows: [][]any{{"s1"}}, Keys: []string{"sl:1"}, SessionKeys: []string{" s1 "}, Total: 1},
		},
		{
			name: "partial_empty_session_key",
			resp: service.AXQLResponse{Kind: string(axql.StmtSelect), Entity: axql.EntitySessionActivity, Columns: []string{"id"}, Rows: [][]any{{"s1"}, {"s2"}}, Keys: []string{"s1", "s2"}, SessionKeys: []string{"s1", ""}, Total: 2},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newIsolatedMessagePicker(t, sessions, func(_ context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
				return tc.resp, nil
			})
			openInlineAXQL(p, "SELECT * FROM "+tc.resp.Entity)
			p.runAXQLQuery()
			plain := view.StripANSI(strings.Join(p.frameLines(), "\n"))
			if strings.Contains(plain, "open (Enter)") || strings.Contains(plain, "apply (a)") {
				t.Fatalf("%s advertised controls for malformed page:\n%s", tc.name, plain)
			}
			if p.openSelectedAXQLSession() || len(p.choice.Picked) != 0 || p.axql.errText == "" {
				t.Fatalf("%s openSelectedAXQLSession did not refuse cleanly: choice=%+v err=%q", tc.name, p.choice.Picked, p.axql.errText)
			}
			if p.applyAXQLFilterFromResults() || p.axqlFilter.active {
				t.Fatalf("%s applyAXQLFilterFromResults did not refuse cleanly", tc.name)
			}
		})
	}

	// 2. Strict nextPage rejects aggregated drift, duplicate keys, repeated cursor, and forged session_keys.
	pageDriftCases := []struct {
		name  string
		page2 service.AXQLResponse
	}{
		{
			name:  "aggregated_flip",
			page2: service.AXQLResponse{Kind: string(axql.StmtSelect), Entity: axql.EntitySessions, Aggregated: true, Columns: []string{"id"}, Rows: [][]any{{"s2"}}, Keys: []string{"k2"}, Total: 2},
		},
		{
			name:  "duplicate_row_key",
			page2: service.AXQLResponse{Kind: string(axql.StmtSelect), Entity: axql.EntitySessions, Columns: []string{"id"}, Rows: [][]any{{"s2"}}, Keys: []string{"k1"}, SessionKeys: []string{"s2"}, Total: 2},
		},
		{
			name:  "repeated_cursor",
			page2: service.AXQLResponse{Kind: string(axql.StmtSelect), Entity: axql.EntitySessions, Columns: []string{"id"}, Rows: [][]any{{"s2"}}, Keys: []string{"k2"}, SessionKeys: []string{"s2"}, Total: 3, HasMore: true, NextCursor: "p2"},
		},
		{
			name:  "columns_changed",
			page2: service.AXQLResponse{Kind: string(axql.StmtSelect), Entity: axql.EntitySessions, Columns: []string{"name"}, Rows: [][]any{{"bravo"}}, Keys: []string{"k2"}, SessionKeys: []string{"s2"}, Total: 2},
		},
	}
	for _, tc := range pageDriftCases {
		t.Run("nextPage_"+tc.name, func(t *testing.T) {
			p := newIsolatedMessagePicker(t, sessions, func(_ context.Context, req service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
				if req.Cursor == "" {
					total := 2
					if tc.name == "repeated_cursor" {
						total = 3
					}
					return service.AXQLResponse{
						Kind: string(axql.StmtSelect), Entity: axql.EntitySessions, Columns: []string{"id"},
						Rows: [][]any{{"s1"}}, Keys: []string{"k1"}, SessionKeys: []string{"s1"},
						Total: total, PageSize: 1, HasMore: true, NextCursor: "p2",
					}, nil
				}
				return tc.page2, nil
			})
			openInlineAXQL(p, "SELECT id FROM sessions")
			p.runAXQLQuery()
			p.nextAXQLPage()
			rs := p.axql.activeResult()
			if rs == nil || len(rs.pages) != 1 || rs.pageIdx != 0 || p.axql.errText == "" {
				t.Fatalf("%s nextAXQLPage accepted invalid page 2: rs=%+v err=%q", tc.name, rs, p.axql.errText)
			}
		})
	}
}

func TestAXQLRelationalCompletionAndTranscriptClassification(t *testing.T) {
	// Completion surfaces new tables/views and renamed columns without legacy target/is_target/last_* on sessions.
	ed := newAXQLEditor("SELECT * FROM ")
	var entities []string
	for _, c := range ed.comp.Candidates {
		entities = append(entities, c.Label)
	}
	for _, want := range []string{
		axql.EntityHosts, axql.EntityLocations, axql.EntitySessions, axql.EntityMessages,
		axql.EntitySessionLocations, axql.EntitySessionActivity, axql.EntityLocationOccupancy, axql.EntityHostSummary,
	} {
		if !slices.Contains(entities, want) {
			t.Fatalf("FROM completion missing entity %q: %v", want, entities)
		}
	}

	edLoc := newAXQLEditor("SELECT pa")
	_ = edLoc.setText("SELECT  FROM locations")
	edLoc.cursor = len("SELECT ")
	edLoc.recomputeCompletions()
	var locFields []string
	for _, c := range edLoc.comp.Candidates {
		locFields = append(locFields, c.Label)
	}
	for _, want := range []string{axql.LocationFieldPath, axql.LocationFieldKind} {
		if !slices.Contains(locFields, want) {
			t.Fatalf("locations field completion missing %q: %v", want, locFields)
		}
	}
	for _, removed := range []string{"target", "is_target"} {
		if slices.Contains(locFields, removed) {
			t.Fatalf("locations field completion still suggests removed field %q: %v", removed, locFields)
		}
	}

	// Transcript classification spans messages, session_activity, and JOINs touching either.
	for _, tc := range []struct {
		sql  string
		want bool
	}{
		{"SELECT id, location FROM sessions", false},
		{"SELECT id, path, kind FROM locations", false},
		{"SELECT session_id, location_id FROM session_locations", false},
		{"SELECT id, session_count FROM location_occupancy", false},
		{"SELECT id, session_count FROM host_summary", false},
		{"SELECT s.id, l.path FROM sessions s JOIN session_locations sl ON s.id = sl.session_id JOIN locations l ON sl.location_id = l.id", false},
		{"SELECT role, content FROM messages", true},
		{"SELECT id, last_user_message FROM session_activity", true},
		{"SELECT s.id, sa.last_user_message FROM sessions s LEFT JOIN session_activity sa ON s.id = sa.id", true},
		{"SELECT s.id, m.content FROM sessions s JOIN messages m ON s.id = m.session_id", true},
	} {
		if got := axqlStatementRequiresTranscript(tc.sql); got != tc.want {
			t.Errorf("axqlStatementRequiresTranscript(%q) = %v, want %v", tc.sql, got, tc.want)
		}
	}
}

func TestAXQLRelationalPlacementConfirmVocabulary(t *testing.T) {
	sessions := []session.Session{{Details: session.Details{ID: "p1", Name: "one", Harness: "claude"}}}
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker
	var prompts []string
	p.confirmFn = func(msg string) bool {
		prompts = append(prompts, msg)
		return false
	}
	p.AXQL = func(_ context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		return service.AXQLResponse{
			Kind:            string(axql.StmtUpdate),
			Entity:          axql.EntitySessions,
			Action:          "place",
			Columns:         []string{"id", "action", "destination"},
			Rows:            [][]any{{"p1", "prefer", "work / dev"}},
			Keys:            []string{"p1"},
			Total:           1,
			Destination:     "work / dev",
			WillPrefer:      1,
			RequiresConfirm: true,
			Confirm:         "tok-pref-1",
			Preview:         `Preview: prefer Location "work / dev" for 1 session.`,
		}, nil
	}
	openInlineAXQL(p, "UPDATE sessions SET location = 'work / dev' WHERE id = 'p1'")
	p.runAXQLQuery()
	p.confirmAXQLUpdate()
	if len(prompts) != 1 || !strings.Contains(prompts[0], "1 prefer location") || strings.Contains(prompts[0], "prefer_target") {
		t.Fatalf("placement confirm prompt used legacy target wording: %v", prompts)
	}
}

func TestAXQLMetadataUpdatePreviewConfirmPartialAndAppliedNeverClaimArchive(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "m1", Name: "one", Harness: "codex", Group: "legacy", Dir: "/src/1", Last: now}},
		{Details: session.Details{ID: "m2", Name: "two", Harness: "codex", Group: "old", Dir: "/src/2", Last: now.Add(-time.Minute)}},
		{Details: session.Details{ID: "m3", Name: "three", Harness: "codex", Group: "backend", Dir: "/src/3", Last: now.Add(-2 * time.Minute)}},
	}

	// 1. Full preview -> confirm -> applied flow against real service.Service.
	fx := newAXQLFixture(t, sessions, nil)
	if err := meta.Save("m3", meta.Meta{Group: "backend"}); err != nil {
		t.Fatal(err)
	}
	p := fx.picker
	var prompts []string
	p.confirmFn = func(msg string) bool {
		prompts = append(prompts, msg)
		return true
	}

	const metaSQL = "UPDATE sessions SET group = 'backend' WHERE harness = 'codex'"
	openInlineAXQL(p, metaSQL)
	p.runAXQLQuery()
	rs := p.axql.activeResult()
	if p.axql.focused || rs == nil || !rs.isUpdate || rs.pendingToken == "" || p.axql.errText != "" {
		t.Fatalf("metadata preview failed: focused=%v rs=%+v err=%q", p.axql.focused, rs, p.axql.errText)
	}
	prevResp, _ := p.axql.currentResp()
	prevSummary := p.axqlResultsSummaryLine(rs, prevResp)
	if prevSummary != "UPDATE sessions · 2 to update (1 unchanged)" || strings.Contains(strings.ToLower(prevSummary), "archive") {
		t.Fatalf("metadata preview summary = %q", prevSummary)
	}
	previewPlain := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	if !strings.Contains(previewPlain, "UPDATE sessions · 2 to update (1 unchanged)") {
		t.Fatalf("metadata preview frame missing summary:\n%s", previewPlain)
	}
	if strings.Contains(previewPlain, "to archive") || strings.Contains(previewPlain, "already archived") {
		t.Fatalf("metadata preview claimed archive:\n%s", previewPlain)
	}

	p.confirmAXQLUpdate()
	if len(prompts) != 1 {
		t.Fatalf("expected 1 confirm prompt, got %v", prompts)
	}
	if !strings.Contains(prompts[0], "Confirm AXQL UPDATE: update metadata on 2 sessions (1 unchanged)?") {
		t.Fatalf("metadata confirm prompt wrong: %q", prompts[0])
	}
	if strings.Contains(strings.ToLower(prompts[0]), "archive") || strings.Contains(strings.ToLower(prompts[0]), "stopped") {
		t.Fatalf("metadata confirm prompt claimed archive or stopped: %q", prompts[0])
	}
	if !rs.appliedDone || !p.axql.mutated || p.axql.notice != "Applied: 2 sessions updated (1 unchanged)" {
		t.Fatalf("metadata applied state unexpected: done=%v mutated=%v notice=%q err=%q", rs.appliedDone, p.axql.mutated, p.axql.notice, p.axql.errText)
	}
	if strings.Contains(strings.ToLower(p.axql.notice), "archive") {
		t.Fatalf("metadata applied notice claimed archive: %q", p.axql.notice)
	}
	appResp, _ := p.axql.currentResp()
	appSummary := p.axqlResultsSummaryLine(rs, appResp)
	if appSummary != "UPDATE sessions · updated=2 · unchanged=1 · total=3" || strings.Contains(strings.ToLower(appSummary), "archive") {
		t.Fatalf("metadata applied summary = %q", appSummary)
	}
	appliedPlain := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	if !strings.Contains(appliedPlain, "UPDATE sessions · updated=2 · unchanged=1 · total=3") {
		t.Fatalf("metadata applied frame missing summary:\n%s", appliedPlain)
	}
	if strings.Contains(appliedPlain, "to archive") || strings.Contains(appliedPlain, "sessions archived") {
		t.Fatalf("metadata applied frame claimed archive:\n%s", appliedPlain)
	}
	if meta.Load("m1").Group != "backend" || meta.Load("m2").Group != "backend" {
		t.Fatalf("metadata update did not persist: m1=%+v m2=%+v", meta.Load("m1"), meta.Load("m2"))
	}

	// 2. No-op metadata preview reports 0 pending changes without mentioning archive.
	p.AXQL = func(_ context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		return service.AXQLResponse{
			Kind:      string(axql.StmtUpdate),
			Entity:    axql.EntitySessions,
			Action:    "metadata",
			Columns:   []string{"id", "action"},
			Rows:      [][]any{{"m1", "unchanged"}, {"m2", "unchanged"}},
			Keys:      []string{"m1", "m2"},
			Total:     2,
			Unchanged: 2,
			Preview:   "Preview: no changes needed; all 2 matching local session(s) already have the requested metadata.",
		}, nil
	}
	openInlineAXQL(p, metaSQL)
	p.runAXQLQuery()
	noopPlain := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	if !strings.Contains(noopPlain, "UPDATE sessions · 2 matched · 0 pending changes") || strings.Contains(strings.ToLower(noopPlain), "archive") {
		t.Fatalf("no-op metadata preview wrong:\n%s", noopPlain)
	}

	// 3. Multi-statement queued metadata preview + partial error never claims archive.
	fxPartial := newAXQLFixture(t, sessions, nil)
	pPartial := fxPartial.picker
	var partialPrompts []string
	pPartial.confirmFn = func(msg string) bool {
		partialPrompts = append(partialPrompts, msg)
		return true
	}
	pPartial.AXQL = func(_ context.Context, req service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		if req.Confirm != "" {
			return service.AXQLResponse{}, &service.AXQLError{
				Category: service.AXQLErrPartial,
				Message:  "updated metadata on 1 of 2 session(s); 1 failed (m2)",
				Applied:  1,
				Failed:   []string{"m2"},
			}
		}
		return service.AXQLResponse{
			Kind:            string(axql.StmtUpdate),
			Entity:          axql.EntitySessions,
			Action:          "metadata",
			Columns:         []string{"id", "action"},
			Rows:            [][]any{{"m1", "update"}, {"m2", "update"}, {"m3", "unchanged"}},
			Keys:            []string{"m1", "m2", "m3"},
			Total:           3,
			Unchanged:       1,
			RequiresConfirm: true,
			Confirm:         "tok-meta-partial",
			Preview:         "Preview: update metadata (group) on 2 local session(s) (1 unchanged).",
		}, nil
	}
	const script = metaSQL + ";\nSELECT id FROM sessions;"
	openInlineAXQL(pPartial, script)
	pPartial.axql.ed.enterVisual()
	pPartial.axql.ed.visualAnchor = 0
	pPartial.axql.ed.cursor = len(script) - 1
	pPartial.axql.ed.visualSelected = true
	pPartial.runAXQLQuery()

	queuedPlain := view.StripANSI(strings.Join(pPartial.frameLines(), "\n"))
	if !strings.Contains(queuedPlain, "Result 1/2 · UPDATE sessions · 2 to update (1 queued)") || strings.Contains(strings.ToLower(queuedPlain), "archive") {
		t.Fatalf("queued metadata preview wrong:\n%s", queuedPlain)
	}

	pPartial.confirmAXQLUpdate()
	if len(partialPrompts) != 1 || !strings.Contains(partialPrompts[0], "Confirm AXQL UPDATE (1/2): update metadata on 2 sessions (1 unchanged)?") {
		t.Fatalf("queued metadata confirm prompt wrong: %v", partialPrompts)
	}
	if !pPartial.axql.mutated || pPartial.axql.hasQueuedStatements() {
		t.Fatalf("partial metadata state wrong: mutated=%v queued=%v", pPartial.axql.mutated, pPartial.axql.hasQueuedStatements())
	}
	if !strings.Contains(pPartial.axql.notice, "Partial UPDATE: 1 session updated before error — remaining queued statements stopped") || strings.Contains(strings.ToLower(pPartial.axql.notice), "archive") {
		t.Fatalf("partial metadata notice wrong: %q", pPartial.axql.notice)
	}
	partialPlain := view.StripANSI(strings.Join(pPartial.frameLines(), "\n"))
	if !strings.Contains(partialPlain, "UPDATE sessions · partial: applied=1 · failed=1 · refresh (r)") || strings.Contains(strings.ToLower(partialPlain), "archive") {
		t.Fatalf("partial metadata frame wrong:\n%s", partialPlain)
	}
}

func TestAXQLModalObeysActiveMaxResultRowsConfig(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
	}

	// 1. Raised [axql].max_result_rows = 12000: pre-parser, transcript timeout classification,
	// applyFilterToPicker, and collectAllAXQLSessionKeysFor all honor 12000 (not hardcoded 5000 / 20 pages).
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker
	p.Config.AXQL = config.AXQLConfig{MaxResultRows: 12000}

	if !p.axqlStatementRequiresTranscript("SELECT content FROM messages LIMIT 6000") {
		t.Fatal("axqlStatementRequiresTranscript ignored configured max_result_rows=12000 for LIMIT 6000")
	}

	var gotDeadlines []time.Duration
	var sawLimitQuery string
	p.AXQL = func(ctx context.Context, req service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		if dl, ok := ctx.Deadline(); ok {
			gotDeadlines = append(gotDeadlines, time.Until(dl))
		}
		sawLimitQuery = req.Query
		entity := axql.EntitySessions
		if strings.Contains(req.Query, "FROM messages") {
			entity = axql.EntityMessages
		}
		return service.AXQLResponse{
			Kind:        string(axql.StmtSelect),
			Entity:      entity,
			Columns:     []string{"id"},
			Rows:        [][]any{{"s1"}},
			Keys:        []string{"row:1"},
			SessionKeys: []string{"s1"},
			Total:       1,
		}, nil
	}

	// LIMIT 6000 passes local pre-parse under max_result_rows=12000 and reaches p.AXQL.
	openInlineAXQL(p, "SELECT id FROM sessions LIMIT 6000")
	p.runAXQLQuery()
	if p.axql.errText != "" || sawLimitQuery != "SELECT id FROM sessions LIMIT 6000" {
		t.Fatalf("LIMIT 6000 under max_result_rows=12000 failed locally: err=%q query=%q", p.axql.errText, sawLimitQuery)
	}

	// Transcript query with LIMIT 6000 gets the 60s transcript timeout budget (not 15s fallback).
	gotDeadlines = nil
	openInlineAXQL(p, "SELECT content FROM messages LIMIT 6000")
	p.runAXQLQuery()
	if p.axql.errText != "" || len(gotDeadlines) != 1 || gotDeadlines[0] < 50*time.Second {
		t.Fatalf("transcript LIMIT 6000 timeout under max_result_rows=12000: err=%q deadlines=%v", p.axql.errText, gotDeadlines)
	}

	// LIMIT 12001 exceeds active 12000 cap and reports 12000 (not 5000).
	openInlineAXQL(p, "SELECT id FROM sessions LIMIT 12001")
	p.runAXQLQuery()
	if !strings.Contains(p.axql.errText, "12000") || strings.Contains(p.axql.errText, "5000") {
		t.Fatalf("LIMIT 12001 error did not reflect active 12000 cap: %q", p.axql.errText)
	}

	// applyFilterToPicker collects 6000 rows across 240 pages of 25 (exceeding old 5000-row / 201-page cap).
	const raisedTotal = 6000
	const smallPage = 25
	p.axqlPageSize = smallPage
	p.AXQL = func(_ context.Context, req service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		offset := 0
		if req.Cursor != "" {
			var err error
			offset, err = strconv.Atoi(req.Cursor)
			if err != nil {
				return service.AXQLResponse{}, err
			}
		}
		ps := req.PageSize
		if ps <= 0 {
			ps = smallPage
		}
		end := min(offset+ps, raisedTotal)
		n := end - offset
		rows := make([][]any, n)
		keys := make([]string, n)
		owners := make([]string, n)
		for i := range n {
			idx := offset + i
			rows[i] = []any{"s1"}
			keys[i] = fmt.Sprintf("row:%d", idx)
			owners[i] = "s1"
		}
		resp := service.AXQLResponse{
			Kind:        string(axql.StmtSelect),
			Entity:      axql.EntitySessions,
			Columns:     []string{"id"},
			Rows:        rows,
			Keys:        keys,
			SessionKeys: owners,
			Total:       raisedTotal,
			PageSize:    ps,
		}
		if end < raisedTotal {
			resp.HasMore = true
			resp.NextCursor = strconv.Itoa(end)
		}
		return resp, nil
	}
	openInlineAXQL(p, "SELECT id FROM sessions LIMIT 6000")
	p.runAXQLQuery()
	if !p.applyAXQLFilterFromResults() || !p.axqlFilter.active || !slices.Equal(p.axqlFilter.keyOrder, []string{"s1"}) {
		t.Fatalf("applyAXQLFilterFromResults failed under max_result_rows=12000: active=%v err=%q keys=%v", p.axqlFilter.active, p.axql.errText, p.axqlFilter.keyOrder)
	}
	p.clearAXQLFilter()

	// collectAllAXQLSessionKeysFor scales past 20 pages when max_result_rows=12000 (21 pages * 500 = 10500 rows).
	const bigRefreshTotal = 10500
	collected, err := collectAllAXQLSessionKeysFor(context.Background(), p.Config, func(_ context.Context, req service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		offset := 0
		if req.Cursor != "" {
			var convErr error
			offset, convErr = strconv.Atoi(req.Cursor)
			if convErr != nil {
				return service.AXQLResponse{}, convErr
			}
		}
		end := min(offset+req.PageSize, bigRefreshTotal)
		n := end - offset
		rows := make([][]any, n)
		keys := make([]string, n)
		owners := make([]string, n)
		for i := range n {
			rows[i] = []any{"s1"}
			keys[i] = fmt.Sprintf("r:%d", offset+i)
			owners[i] = "s1"
		}
		resp := service.AXQLResponse{
			Kind:        string(axql.StmtSelect),
			Entity:      axql.EntitySessions,
			Columns:     []string{"id"},
			Rows:        rows,
			Keys:        keys,
			SessionKeys: owners,
			Total:       bigRefreshTotal,
			PageSize:    req.PageSize,
		}
		if end < bigRefreshTotal {
			resp.HasMore = true
			resp.NextCursor = strconv.Itoa(end)
		}
		return resp, nil
	}, service.AXQLRequest{Query: "SELECT id FROM sessions LIMIT 11000"})
	if err != nil || !slices.Equal(collected, []string{"s1"}) {
		t.Fatalf("collectAllAXQLSessionKeysFor(max_result_rows=12000) = (%v, %v)", collected, err)
	}

	// 2. Lowered [axql].max_result_rows = 150: enforces 150 consistently in pre-parse, applyAXQLFilterFromResults, and refresh collector.
	pLow := newAXQLFixture(t, sessions, nil).picker
	pLow.Config.AXQL = config.AXQLConfig{MaxResultRows: 150}
	openInlineAXQL(pLow, "SELECT id FROM sessions LIMIT 200")
	pLow.runAXQLQuery()
	if !strings.Contains(pLow.axql.errText, "150") {
		t.Fatalf("LIMIT 200 under max_result_rows=150 did not reject with active cap: %q", pLow.axql.errText)
	}

	overCapResp := func(_ context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		return service.AXQLResponse{
			Kind:        string(axql.StmtSelect),
			Entity:      axql.EntitySessions,
			Columns:     []string{"id"},
			Rows:        [][]any{{"s1"}},
			Keys:        []string{"row:1"},
			SessionKeys: []string{"s1"},
			Total:       200,
			PageSize:    1,
			HasMore:     true,
			NextCursor:  "p2",
		}, nil
	}
	pLow.AXQL = overCapResp
	openInlineAXQL(pLow, "SELECT id FROM sessions")
	pLow.runAXQLQuery()
	if pLow.applyAXQLFilterFromResults() || pLow.axqlFilter.active || !strings.Contains(pLow.axql.errText, "150") {
		t.Fatalf("applyAXQLFilterFromResults did not enforce lowered max_result_rows=150: active=%v err=%q", pLow.axqlFilter.active, pLow.axql.errText)
	}
	if _, err := collectAllAXQLSessionKeysFor(context.Background(), pLow.Config, overCapResp, service.AXQLRequest{Query: "SELECT id FROM sessions"}); err == nil || !strings.Contains(err.Error(), "150") {
		t.Fatalf("collectAllAXQLSessionKeysFor did not enforce lowered max_result_rows=150: err=%v", err)
	}
}
