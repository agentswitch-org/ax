package axql_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
)

func relationalFixtureSnapshot(t *testing.T, reverse bool) *axql.Snapshot {
	t.Helper()
	now := fixedNow()

	hosts := []axql.Row{
		{
			axql.HostFieldID:         "host:local",
			axql.HostFieldName:       "local",
			axql.HostFieldStatus:     "local",
			axql.HostFieldConfigured: true,
		},
		{
			axql.HostFieldID:         "host:box",
			axql.HostFieldName:       "box",
			axql.HostFieldStatus:     "online",
			axql.HostFieldConfigured: true,
			axql.HostFieldFirstSeen:  now.Add(-24 * time.Hour),
			axql.HostFieldLastSeen:   now.Add(-time.Minute),
		},
		{
			axql.HostFieldID:         "host:idle",
			axql.HostFieldName:       "idle",
			axql.HostFieldStatus:     "disconnected",
			axql.HostFieldConfigured: true,
		},
	}

	locations := []axql.Row{
		{
			axql.LocationFieldID:           "loc:parent-work",
			axql.LocationFieldMux:          "tmux",
			axql.LocationFieldName:         "work",
			axql.LocationFieldPath:         "work",
			axql.LocationFieldKind:         axql.LocationKindParent,
			axql.LocationFieldLive:         true,
			axql.LocationFieldSessionCount: int64(2),
		},
		{
			axql.LocationFieldID:               "loc:work-api",
			axql.LocationFieldParentLocationID: "loc:parent-work",
			axql.LocationFieldMux:              "tmux",
			axql.LocationFieldName:             "api",
			axql.LocationFieldPath:             "work / api",
			axql.LocationFieldKind:             axql.LocationKindConcrete,
			axql.LocationFieldLive:             true,
			axql.LocationFieldPaneCount:        int64(2),
			axql.LocationFieldSessionCount:     int64(2),
			axql.LocationFieldShellOnly:        false,
		},
		{
			axql.LocationFieldID:               "loc:work-web",
			axql.LocationFieldParentLocationID: "loc:parent-work",
			axql.LocationFieldMux:              "tmux",
			axql.LocationFieldName:             "web",
			axql.LocationFieldPath:             "work / web",
			axql.LocationFieldKind:             axql.LocationKindConcrete,
			axql.LocationFieldLive:             true,
			axql.LocationFieldPaneCount:        int64(1),
			axql.LocationFieldSessionCount:     int64(1),
			axql.LocationFieldShellOnly:        false,
		},
		{
			axql.LocationFieldID:           "loc:box-build",
			axql.LocationFieldMux:          "tmux",
			axql.LocationFieldHost:         "box",
			axql.LocationFieldRemote:       true,
			axql.LocationFieldName:         "build",
			axql.LocationFieldPath:         "ops / build",
			axql.LocationFieldKind:         axql.LocationKindConcrete,
			axql.LocationFieldLive:         false,
			axql.LocationFieldPaneCount:    int64(1),
			axql.LocationFieldSessionCount: int64(1),
			axql.LocationFieldShellOnly:    false,
		},
		{
			axql.LocationFieldID:           "loc:shell-only",
			axql.LocationFieldMux:          "tmux",
			axql.LocationFieldName:         "bash",
			axql.LocationFieldPath:         "work / bash",
			axql.LocationFieldKind:         axql.LocationKindConcrete,
			axql.LocationFieldLive:         true,
			axql.LocationFieldPaneCount:    int64(1),
			axql.LocationFieldSessionCount: int64(0),
			axql.LocationFieldShellOnly:    true,
		},
	}

	sessions := []axql.Row{
		{

			axql.SessionFieldID:               "s1",
			axql.SessionFieldName:             "coordinator",
			axql.SessionFieldDescription:      "coordinator",
			axql.SessionFieldStatus:           "live",
			axql.SessionFieldHarness:          "codex",
			axql.SessionFieldHost:             nil, // local NULL host
			axql.SessionFieldGroup:            "wave1",
			axql.SessionFieldLocation:         "work / api",
			axql.SessionFieldLocationID:       "loc:work-api",
			axql.SessionFieldLive:             true,
			axql.SessionFieldInTokens:         int64(1000),
			axql.SessionFieldUpdatedTimestamp: now.Add(-10 * time.Minute),
		},
		{

			axql.SessionFieldID:               "s2",
			axql.SessionFieldName:             "worker-a",
			axql.SessionFieldDescription:      "worker-a",
			axql.SessionFieldStatus:           "live",
			axql.SessionFieldHarness:          "claude",
			axql.SessionFieldHost:             nil,
			axql.SessionFieldGroup:            "wave1",
			axql.SessionFieldParentID:         "s1",
			axql.SessionFieldSubagent:         true,
			axql.SessionFieldLocation:         "work / api",
			axql.SessionFieldLocationID:       "loc:work-api",
			axql.SessionFieldLive:             true,
			axql.SessionFieldInTokens:         int64(2500),
			axql.SessionFieldUpdatedTimestamp: now.Add(-5 * time.Minute),
		},
		{

			axql.SessionFieldID:               "s3",
			axql.SessionFieldName:             "detached-local",
			axql.SessionFieldDescription:      "detached-local",
			axql.SessionFieldStatus:           "dormant",
			axql.SessionFieldHarness:          "codex",
			axql.SessionFieldHost:             nil,
			axql.SessionFieldGroup:            "wave2",
			axql.SessionFieldLocation:         nil,
			axql.SessionFieldLocationID:       nil,
			axql.SessionFieldLive:             false,
			axql.SessionFieldDetached:         true,
			axql.SessionFieldInTokens:         nil,
			axql.SessionFieldUpdatedTimestamp: now.Add(-5 * time.Minute), // ties with s2!
		},
		{

			axql.SessionFieldID:               "box/s1",
			axql.SessionFieldName:             "remote-parent",
			axql.SessionFieldDescription:      "remote-parent",
			axql.SessionFieldStatus:           "live",
			axql.SessionFieldHarness:          "pi",
			axql.SessionFieldHost:             "box",
			axql.SessionFieldGroup:            "wave1",
			axql.SessionFieldLocation:         "ops / build",
			axql.SessionFieldLocationID:       "loc:box-build",
			axql.SessionFieldLive:             true,
			axql.SessionFieldInTokens:         int64(400),
			axql.SessionFieldUpdatedTimestamp: now.Add(-20 * time.Minute),
		},
		{

			axql.SessionFieldID:               "box/s4",
			axql.SessionFieldName:             "remote-child",
			axql.SessionFieldDescription:      "remote-child",
			axql.SessionFieldStatus:           "idle",
			axql.SessionFieldHarness:          "pi",
			axql.SessionFieldHost:             "box",
			axql.SessionFieldGroup:            nil,
			axql.SessionFieldParentID:         "box/s1",
			axql.SessionFieldSubagent:         true,
			axql.SessionFieldLocation:         nil,
			axql.SessionFieldLocationID:       nil,
			axql.SessionFieldLive:             false,
			axql.SessionFieldInTokens:         int64(600),
			axql.SessionFieldUpdatedTimestamp: nil,
		},
	}

	// s1 has TWO live attachments (loc:work-api preferred+rep, loc:work-web secondary).
	// s2 has ONE live attachment (loc:work-api).
	// s3 and box/s4 are detached (zero rows).
	// box/s1 has ONE live attachment (loc:box-build).
	sessionLocations := []axql.Row{
		{
			axql.SessionLocationFieldID:        "sl:s1:api",
			axql.SessionLocationFieldSessionID: "s1",

			axql.SessionLocationFieldLocationID:     "loc:work-api",
			axql.SessionLocationFieldHost:           nil,
			axql.SessionLocationFieldPreferred:      true,
			axql.SessionLocationFieldRepresentative: true,
		},
		{
			axql.SessionLocationFieldID:        "sl:s1:web",
			axql.SessionLocationFieldSessionID: "s1",

			axql.SessionLocationFieldLocationID:     "loc:work-web",
			axql.SessionLocationFieldHost:           nil,
			axql.SessionLocationFieldPreferred:      false,
			axql.SessionLocationFieldRepresentative: false,
		},
		{
			axql.SessionLocationFieldID:        "sl:s2:api",
			axql.SessionLocationFieldSessionID: "s2",

			axql.SessionLocationFieldLocationID:     "loc:work-api",
			axql.SessionLocationFieldHost:           nil,
			axql.SessionLocationFieldPreferred:      true,
			axql.SessionLocationFieldRepresentative: true,
		},
		{
			axql.SessionLocationFieldID:        "sl:box-s1:build",
			axql.SessionLocationFieldSessionID: "box/s1",

			axql.SessionLocationFieldLocationID:     "loc:box-build",
			axql.SessionLocationFieldHost:           "box",
			axql.SessionLocationFieldPreferred:      true,
			axql.SessionLocationFieldRepresentative: true,
		},
	}

	messages := []axql.Row{
		{
			axql.MessageFieldID: "msg:s1:1",

			axql.MessageFieldSessionID: "s1",
			axql.MessageFieldHarness:   "codex",
			axql.MessageFieldSeq:       int64(1),
			axql.MessageFieldTimestamp: now.Add(-30 * time.Minute),
			axql.MessageFieldRole:      "user",
			axql.MessageFieldContent:   "start refactor",
			axql.MessageFieldOrigin:    "user",
		},
		{
			axql.MessageFieldID: "msg:s1:2",

			axql.MessageFieldSessionID: "s1",
			axql.MessageFieldHarness:   "codex",
			axql.MessageFieldSeq:       int64(2),
			axql.MessageFieldTimestamp: now.Add(-10 * time.Minute),
			axql.MessageFieldRole:      "assistant",
			axql.MessageFieldContent:   "step 1 done",
			axql.MessageFieldOrigin:    "assistant",
		},
		{
			axql.MessageFieldID: "msg:s1:3",

			axql.MessageFieldSessionID: "s1",
			axql.MessageFieldHarness:   "codex",
			axql.MessageFieldSeq:       int64(3),
			axql.MessageFieldTimestamp: now.Add(-10 * time.Minute), // same timestamp as seq 2!
			axql.MessageFieldRole:      "assistant",
			axql.MessageFieldContent:   "step 2 done",
			axql.MessageFieldOrigin:    "assistant",
		},
		{
			axql.MessageFieldID: "msg:s1:4",

			axql.MessageFieldSessionID: "s1",
			axql.MessageFieldHarness:   "codex",
			axql.MessageFieldSeq:       int64(4),
			axql.MessageFieldTimestamp: nil, // NULL timestamp sorts LAST under DESC NULLS LAST
			axql.MessageFieldRole:      "assistant",
			axql.MessageFieldContent:   "undated note",
			axql.MessageFieldOrigin:    "assistant",
		},
		{
			axql.MessageFieldID: "msg:s2:1",

			axql.MessageFieldSessionID:       "s2",
			axql.MessageFieldHarness:         "claude",
			axql.MessageFieldSeq:             int64(1),
			axql.MessageFieldTimestamp:       now.Add(-8 * time.Minute),
			axql.MessageFieldRole:            "user",
			axql.MessageFieldContent:         "run worker",
			axql.MessageFieldOrigin:          "agent",
			axql.MessageFieldSenderSessionID: "s1",
		},
		{
			axql.MessageFieldID: "msg:s2:2",

			axql.MessageFieldSessionID: "s2",
			axql.MessageFieldHarness:   "claude",
			axql.MessageFieldSeq:       int64(2),
			axql.MessageFieldTimestamp: now.Add(-5 * time.Minute),
			axql.MessageFieldRole:      "assistant",
			axql.MessageFieldContent:   "worker ok",
			axql.MessageFieldOrigin:    "assistant",
		},
		{
			axql.MessageFieldID: "msg:box-s1:1",

			axql.MessageFieldSessionID: "box/s1",
			axql.MessageFieldHost:      "box",
			axql.MessageFieldHarness:   "pi",
			axql.MessageFieldSeq:       int64(1),
			axql.MessageFieldTimestamp: now.Add(-20 * time.Minute),
			axql.MessageFieldRole:      "user",
			axql.MessageFieldContent:   "build box",
			axql.MessageFieldOrigin:    "user",
		},
	}

	sessionActivity := []axql.Row{
		{
			axql.SessionActivityFieldID:                     "s1",
			axql.SessionActivityFieldName:                   "coordinator",
			axql.SessionActivityFieldHarness:                "codex",
			axql.SessionActivityFieldLastUserMessage:        "start refactor",
			axql.SessionActivityFieldLastUserTimestamp:      now.Add(-30 * time.Minute),
			axql.SessionActivityFieldLastUserOrigin:         "user",
			axql.SessionActivityFieldLastAssistantMessage:   "step 2 done",
			axql.SessionActivityFieldLastAssistantTimestamp: now.Add(-10 * time.Minute),
		},
		{
			axql.SessionActivityFieldID:                      "s2",
			axql.SessionActivityFieldName:                    "worker-a",
			axql.SessionActivityFieldHarness:                 "claude",
			axql.SessionActivityFieldLastUserMessage:         "run worker",
			axql.SessionActivityFieldLastUserTimestamp:       now.Add(-8 * time.Minute),
			axql.SessionActivityFieldLastUserOrigin:          "agent",
			axql.SessionActivityFieldLastUserSenderSessionID: "s1",
			axql.SessionActivityFieldLastAssistantMessage:    "worker ok",
			axql.SessionActivityFieldLastAssistantTimestamp:  now.Add(-5 * time.Minute),
		},
		{
			axql.SessionActivityFieldID:                "box/s1",
			axql.SessionActivityFieldName:              "remote-parent",
			axql.SessionActivityFieldHost:              "box",
			axql.SessionActivityFieldHarness:           "pi",
			axql.SessionActivityFieldLastUserMessage:   "build box",
			axql.SessionActivityFieldLastUserTimestamp: now.Add(-20 * time.Minute),
			axql.SessionActivityFieldLastUserOrigin:    "user",
		},
	}

	locationOccupancy := []axql.Row{
		{
			axql.LocationOccupancyFieldID:           "loc:work-api",
			axql.LocationOccupancyFieldMux:          "tmux",
			axql.LocationOccupancyFieldPath:         "work / api",
			axql.LocationOccupancyFieldKind:         axql.LocationKindConcrete,
			axql.LocationOccupancyFieldLive:         true,
			axql.LocationOccupancyFieldSessionCount: int64(2),
			axql.LocationOccupancyFieldPaneCount:    int64(2),
			axql.LocationOccupancyFieldShellOnly:    false,
		},
		{
			axql.LocationOccupancyFieldID:           "loc:work-web",
			axql.LocationOccupancyFieldMux:          "tmux",
			axql.LocationOccupancyFieldPath:         "work / web",
			axql.LocationOccupancyFieldKind:         axql.LocationKindConcrete,
			axql.LocationOccupancyFieldLive:         true,
			axql.LocationOccupancyFieldSessionCount: int64(1),
			axql.LocationOccupancyFieldPaneCount:    int64(1),
			axql.LocationOccupancyFieldShellOnly:    false,
		},
		{
			axql.LocationOccupancyFieldID:           "loc:shell-only",
			axql.LocationOccupancyFieldMux:          "tmux",
			axql.LocationOccupancyFieldPath:         "work / bash",
			axql.LocationOccupancyFieldKind:         axql.LocationKindConcrete,
			axql.LocationOccupancyFieldLive:         true,
			axql.LocationOccupancyFieldSessionCount: int64(0),
			axql.LocationOccupancyFieldPaneCount:    int64(1),
			axql.LocationOccupancyFieldShellOnly:    true,
		},
	}

	hostSummary := []axql.Row{
		{
			axql.HostSummaryFieldID:               "host:local",
			axql.HostSummaryFieldName:             "local",
			axql.HostSummaryFieldStatus:           "local",
			axql.HostSummaryFieldSessionCount:     int64(3),
			axql.HostSummaryFieldLiveSessionCount: int64(2),
			axql.HostSummaryFieldLocationCount:    int64(4),
		},
		{
			axql.HostSummaryFieldID:               "host:box",
			axql.HostSummaryFieldName:             "box",
			axql.HostSummaryFieldStatus:           "online",
			axql.HostSummaryFieldSessionCount:     int64(2),
			axql.HostSummaryFieldLiveSessionCount: int64(1),
			axql.HostSummaryFieldLocationCount:    int64(1),
		},
	}

	if reverse {
		slices.Reverse(hosts)
		slices.Reverse(locations)
		slices.Reverse(sessions)
		slices.Reverse(sessionLocations)
		slices.Reverse(messages)
		slices.Reverse(sessionActivity)
		slices.Reverse(locationOccupancy)
		slices.Reverse(hostSummary)
	}

	snap, err := axql.NewSnapshot(axql.SnapshotInput{
		Now:               now,
		Hosts:             hosts,
		Locations:         locations,
		Sessions:          sessions,
		Messages:          messages,
		SessionLocations:  sessionLocations,
		SessionActivity:   sessionActivity,
		LocationOccupancy: locationOccupancy,
		HostSummary:       hostSummary,
	})
	if err != nil {
		t.Fatalf("NewSnapshot failed: %v", err)
	}
	return snap
}

func TestAXQLCanonicalMessageJoin(t *testing.T) {
	snap, err := axql.NewSnapshot(axql.SnapshotInput{
		Sessions: []axql.Row{{"id": "same"}, {"id": "east/same", "host": "east"}, {"id": "west/same", "host": "west"}},
		Messages: []axql.Row{
			{"id": "m1", "session_id": "same", "content": "roomba"},
			{"id": "m2", "session_id": "east/same", "content": "a Roomba"},
			{"id": "m3", "session_id": "east/same", "content": "roomba again"},
			{"id": "m4", "session_id": "west/same", "content": "something else"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	const joined = `SELECT ss.id FROM sessions ss JOIN messages ms ON ms.session_id=ss.id WHERE ms.content like %roomba%`
	rows, err := axql.Eval(t.Context(), snap, joined+" ORDER BY ss.id", axql.RunOptions{})
	if err != nil || len(rows.Rows) != 3 {
		t.Fatalf("join: %+v %v", rows, err)
	}
	for i, id := range []string{"east/same", "east/same", "same"} {
		if rows.Rows[i].Values[0] != id || rows.Rows[i].SessionKey != id {
			t.Fatalf("row %d: %+v, want owner %q", i, rows.Rows[i], id)
		}
	}
	grouped, err := axql.Eval(t.Context(), snap, "WITH hits AS ("+joined+") SELECT id, COUNT(*) FROM hits GROUP BY id ORDER BY id", axql.RunOptions{})
	if err != nil || len(grouped.Rows) != 2 {
		t.Fatalf("grouped join: %+v %v", grouped, err)
	}
	for i, want := range [][]any{{"east/same", int64(2)}, {"same", int64(1)}} {
		if row := grouped.Rows[i]; !slices.Equal(row.Values, want) || row.SessionKey != "" {
			t.Fatalf("group %d: %+v, want %v without an owner", i, row, want)
		}
	}
}

func TestSchemaAllTablesAndBuiltInViews(t *testing.T) {
	cat := axql.Schema()

	wantEntities := []struct {
		name     string
		readOnly bool
		view     bool
		pk       []string
	}{
		{axql.EntitySessions, false, false, []string{axql.SessionFieldID}},
		{axql.EntityLocations, false, false, []string{axql.LocationFieldID}},
		{axql.EntityHosts, true, false, []string{axql.HostFieldID}},
		{axql.EntityMessages, true, false, []string{axql.MessageFieldID}},
		{axql.EntitySessionLocations, true, false, []string{axql.SessionLocationFieldID}},
		{axql.EntitySessionActivity, true, true, []string{axql.SessionActivityFieldID}},
		{axql.EntityLocationOccupancy, true, true, []string{axql.LocationOccupancyFieldID}},
		{axql.EntityHostSummary, true, true, []string{axql.HostSummaryFieldID}},
	}
	if len(cat.Entities) != len(wantEntities) {
		t.Fatalf("entity count = %d, want %d", len(cat.Entities), len(wantEntities))
	}
	for i, want := range wantEntities {
		got := cat.Entities[i]
		for _, field := range got.Fields {
			if field.Name == "key" || strings.HasSuffix(field.Name, "_key") || field.Name == "native_id" {
				t.Errorf("redundant identity %s.%s", got.Name, field.Name)
			}
		}
		if got.Name != want.name || got.ReadOnly != want.readOnly || got.View != want.view || !slices.Equal(got.PrimaryKey, want.pk) {
			t.Errorf("entity[%d] = (%s, ro=%v, view=%v, pk=%v), want (%s, ro=%v, view=%v, pk=%v)",
				i, got.Name, got.ReadOnly, got.View, got.PrimaryKey, want.name, want.readOnly, want.view, want.pk)
		}
	}

	// Verify clean renames and removals.
	sess, _ := cat.Entity(axql.EntitySessions)
	if f, ok := sess.Field(axql.SessionFieldLocation); !ok || f.Type != axql.TypeString || !f.Updatable {
		t.Fatalf("sessions.location missing or wrong spec: ok=%v %+v", ok, f)
	}
	if _, ok := sess.Field("target"); ok {
		t.Fatal("sessions.target must be removed")
	}

	loc, _ := cat.Entity(axql.EntityLocations)
	if f, ok := loc.Field(axql.LocationFieldPath); !ok || f.Type != axql.TypeString {
		t.Fatalf("locations.path missing or wrong spec: ok=%v %+v", ok, f)
	}
	if f, ok := loc.Field(axql.LocationFieldKind); !ok || f.Type != axql.TypeString {
		t.Fatalf("locations.kind missing or wrong spec: ok=%v %+v", ok, f)
	}
	for _, old := range []string{"target", "is_target"} {
		if _, ok := loc.Field(old); ok {
			t.Fatalf("locations.%s must be removed", old)
		}
	}

	// Verify exact field sets for session_locations, location_occupancy, host_summary.
	sl, _ := cat.Entity(axql.EntitySessionLocations)
	wantSL := []string{"id", "session_id", "location_id", "host", "preferred", "representative"}
	if got := fieldNames(sl); !slices.Equal(got, wantSL) {
		t.Fatalf("session_locations fields = %v, want %v", got, wantSL)
	}

	lo, _ := cat.Entity(axql.EntityLocationOccupancy)
	wantLO := []string{"id", "host", "mux", "path", "kind", "live", "session_count", "pane_count", "shell_only"}
	if got := fieldNames(lo); !slices.Equal(got, wantLO) {
		t.Fatalf("location_occupancy fields = %v, want %v", got, wantLO)
	}

	hs, _ := cat.Entity(axql.EntityHostSummary)
	wantHS := []string{"id", "name", "status", "session_count", "live_session_count", "location_count"}
	if got := fieldNames(hs); !slices.Equal(got, wantHS) {
		t.Fatalf("host_summary fields = %v, want %v", got, wantHS)
	}

	// Verify aggregate and window functions are exposed in Schema().Functions.
	fnByName := make(map[string]axql.FunctionSpec, len(cat.Functions))
	for _, fn := range cat.Functions {
		fnByName[fn.Name] = fn
	}
	for _, name := range []string{"COUNT", "MIN", "MAX", "SUM", "AVG", "MIN_BY", "MAX_BY"} {
		fn, ok := fnByName[name]
		if !ok || fn.Kind != "aggregate" {
			t.Fatalf("missing or misclassified aggregate function %s: %+v", name, fn)
		}
	}
	if fnByName["AVG"].ReturnType != axql.TypeFloat {
		t.Fatalf("AVG ReturnType = %q, want float", fnByName["AVG"].ReturnType)
	}
	if rn, ok := fnByName["ROW_NUMBER"]; !ok || rn.Kind != "window" || rn.ReturnType != axql.TypeInt {
		t.Fatalf("ROW_NUMBER spec invalid: ok=%v %+v", ok, rn)
	}
}

func fieldNames(e axql.EntitySpec) []string {
	out := make([]string, len(e.Fields))
	for i, f := range e.Fields {
		out[i] = f.Name
	}
	return out
}

func TestQueryMetadataSourcesAggregatedTranscript(t *testing.T) {
	if (*axql.Query)(nil).Sources() != nil || (*axql.Query)(nil).Aggregated() {
		t.Fatal("nil Query metadata methods must return zero values")
	}

	cases := []struct {
		name        string
		query       string
		wantEntity  string
		wantSources []string
		wantAgg     bool
		wantTrans   bool
	}{
		{
			name:        "simple_messages",
			query:       "SELECT session_id, content FROM messages WHERE role = 'user' ORDER BY timestamp DESC LIMIT 10",
			wantEntity:  axql.EntityMessages,
			wantSources: []string{axql.EntityMessages},
			wantAgg:     false,
			wantTrans:   true,
		},
		{
			name:        "messages_grouped_not_streamable",
			query:       "SELECT session_id, COUNT(*) FROM messages GROUP BY session_id",
			wantEntity:  axql.EntityMessages,
			wantSources: []string{axql.EntityMessages},
			wantAgg:     true,
			wantTrans:   true,
		},
		{
			name:        "messages_qualify_window_not_streamable",
			query:       "SELECT session_id, content FROM messages QUALIFY ROW_NUMBER() OVER (PARTITION BY session_id ORDER BY timestamp DESC NULLS LAST, seq DESC) = 1",
			wantEntity:  axql.EntityMessages,
			wantSources: []string{axql.EntityMessages},
			wantAgg:     false,
			wantTrans:   true,
		},
		{
			name:        "messages_window_projection_not_streamable",
			query:       "SELECT session_id, ROW_NUMBER() OVER (PARTITION BY session_id ORDER BY seq DESC) AS rn FROM messages",
			wantEntity:  axql.EntityMessages,
			wantSources: []string{axql.EntityMessages},
			wantAgg:     false,
			wantTrans:   true,
		},
		{
			name:        "messages_join_sessions_not_streamable",
			query:       "SELECT m.content, s.name FROM messages m JOIN sessions s ON s.id = m.session_id",
			wantEntity:  axql.EntityMessages,
			wantSources: []string{axql.EntityMessages, axql.EntitySessions},
			wantAgg:     false,
			wantTrans:   true,
		},
		{
			name:        "sessions_join_session_activity_requires_transcript",
			query:       "SELECT s.id, a.last_user_message FROM sessions s LEFT JOIN session_activity a ON a.id = s.id",
			wantEntity:  axql.EntitySessions,
			wantSources: []string{axql.EntitySessions, axql.EntitySessionActivity},
			wantAgg:     false,
			wantTrans:   true,
		},
		{
			name:        "sessions_self_join_dedups_sources",
			query:       "SELECT c.id, p.id FROM sessions c JOIN sessions p ON c.parent_id = p.id JOIN locations l ON l.id = c.location_id",
			wantEntity:  axql.EntitySessions,
			wantSources: []string{axql.EntitySessions, axql.EntityLocations},
			wantAgg:     false,
			wantTrans:   false,
		},
		{
			name:        "ungrouped_count_aggregated",
			query:       "SELECT COUNT(*) FROM sessions",
			wantEntity:  axql.EntitySessions,
			wantSources: []string{axql.EntitySessions},
			wantAgg:     true,
			wantTrans:   false,
		},
		{
			name:        "update_metadata",
			query:       "UPDATE sessions SET group = 'x' WHERE id = 's1'",
			wantEntity:  axql.EntitySessions,
			wantSources: []string{axql.EntitySessions},
			wantAgg:     false,
			wantTrans:   false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q, err := axql.Parse(tc.query)
			if err != nil {
				t.Fatalf("Parse failed: %v", err)
			}
			if q.Entity() != tc.wantEntity {
				t.Errorf("Entity() = %q, want %q", q.Entity(), tc.wantEntity)
			}
			if !slices.Equal(q.Sources(), tc.wantSources) {
				t.Errorf("Sources() = %v, want %v", q.Sources(), tc.wantSources)
			}
			if q.Aggregated() != tc.wantAgg {
				t.Errorf("Aggregated() = %v, want %v", q.Aggregated(), tc.wantAgg)
			}
			if q.RequiresTranscript() != tc.wantTrans {
				t.Errorf("RequiresTranscript() = %v, want %v", q.RequiresTranscript(), tc.wantTrans)
			}
		})
	}
}

func TestJoinsInnerLeftMultiAndSelfJoins(t *testing.T) {
	snap := relationalFixtureSnapshot(t, false)
	snapRev := relationalFixtureSnapshot(t, true)

	// 1. Multi-join: sessions -> session_locations -> locations (INNER JOIN) with slot-0 WHERE pushdown.
	qMulti, err := axql.Parse(`
		SELECT s.id, l.path, sl.preferred
		FROM sessions s
		INNER JOIN session_locations sl ON sl.session_id = s.id
		JOIN locations l ON l.id = sl.location_id
		WHERE s.live IS TRUE
		ORDER BY s.id ASC, l.path ASC
	`)
	if err != nil {
		t.Fatalf("Parse multi-join failed: %v", err)
	}
	if qMulti.Plan().Strategy != "sqlite_join" {
		t.Fatalf("expected sqlite_join strategy, got %+v", qMulti.Plan())
	}
	resMulti, err := snap.Run(context.Background(), qMulti, axql.RunOptions{})
	if err != nil {
		t.Fatalf("Run multi-join failed: %v", err)
	}
	resMultiRev, err := snapRev.Run(context.Background(), qMulti, axql.RunOptions{})
	if err != nil {
		t.Fatalf("Run multi-join rev failed: %v", err)
	}
	if resMulti.Stats.Strategy != "sqlite_join" {
		t.Fatalf("expected sqlite_join runtime strategy, got %+v", resMulti.Stats)
	}
	// s1 attached to work/api (pref) and work/web; s2 attached to work/api; box/s1 attached to ops/build.
	wantMulti := [][]any{
		{"box/s1", "ops / build", true},
		{"s1", "work / api", true},
		{"s1", "work / web", false},
		{"s2", "work / api", true},
	}
	if len(resMulti.Rows) != len(wantMulti) || len(resMultiRev.Rows) != len(wantMulti) {
		t.Fatalf("multi-join row count = %d/%d, want %d", len(resMulti.Rows), len(resMultiRev.Rows), len(wantMulti))
	}
	seenKeys := make(map[string]bool)
	for i, want := range wantMulti {
		got := resMulti.Rows[i]
		gotRev := resMultiRev.Rows[i]
		if !slices.Equal(got.Values, want) || !slices.Equal(gotRev.Values, want) {
			t.Fatalf("multi-join row[%d] = %v / %v, want %v", i, got.Values, gotRev.Values, want)
		}
		if !strings.HasPrefix(got.SourceKey, "join:") || got.SourceKey != gotRev.SourceKey {
			t.Fatalf("multi-join row[%d] SourceKey = %q vs rev %q", i, got.SourceKey, gotRev.SourceKey)
		}
		if seenKeys[got.SourceKey] {
			t.Fatalf("duplicate join SourceKey %q", got.SourceKey)
		}
		seenKeys[got.SourceKey] = true
		// Left source is sessions -> SessionKey must carry originating left session id!
		if got.SessionKey != want[0].(string) {
			t.Fatalf("multi-join row[%d] SessionKey = %q, want %q", i, got.SessionKey, want[0])
		}
	}

	// 2. LEFT OUTER JOIN with ON residual predicate vs WHERE predicate.
	// ON l.live = TRUE keeps box/s1 (whose location is live=false) with NULL l.path!
	resLeftOn, err := axql.Eval(context.Background(), snap, `
		SELECT s.id, l.path
		FROM sessions s
		LEFT OUTER JOIN locations l ON l.id = s.location_id AND l.live = TRUE
		ORDER BY s.id ASC
	`, axql.RunOptions{})
	if err != nil {
		t.Fatalf("LEFT JOIN ON residual failed: %v", err)
	}
	wantLeftOn := [][]any{
		{"box/s1", nil},      // location exists but l.live=false failed ON -> NULL-padded!
		{"box/s4", nil},      // NULL location_id -> NULL-padded!
		{"s1", "work / api"}, // live location matched
		{"s2", "work / api"}, // live location matched
		{"s3", nil},          // detached -> NULL-padded!
	}
	if len(resLeftOn.Rows) != len(wantLeftOn) {
		t.Fatalf("LEFT JOIN ON residual got %d rows, want %d", len(resLeftOn.Rows), len(wantLeftOn))
	}
	for i, want := range wantLeftOn {
		if !slices.Equal(resLeftOn.Rows[i].Values, want) {
			t.Fatalf("LEFT JOIN ON row[%d] = %v, want %v", i, resLeftOn.Rows[i].Values, want)
		}
	}

	// WHERE l.id IS NULL after LEFT JOIN finds detached sessions (s3, box/s4).
	resDetached, err := axql.Eval(context.Background(), snap, `
		SELECT s.id
		FROM sessions s
		LEFT JOIN session_locations sl ON sl.session_id = s.id
		WHERE sl.id IS NULL
		ORDER BY s.id ASC
	`, axql.RunOptions{})
	if err != nil {
		t.Fatalf("LEFT JOIN WHERE IS NULL failed: %v", err)
	}
	wantDetached := []string{"box/s4", "s3"}
	if len(resDetached.Rows) != len(wantDetached) {
		t.Fatalf("detached count = %d, want %d", len(resDetached.Rows), len(wantDetached))
	}
	for i, w := range wantDetached {
		if resDetached.Rows[i].Values[0] != w || resDetached.Rows[i].SessionKey != w {
			t.Fatalf("detached[%d] = %+v, want %q", i, resDetached.Rows[i], w)
		}
	}

	// 3. Canonical parent IDs preserve remote host isolation without another host predicate:
	// s2 (local, parent_id='s1') joins local s1 ONLY; box/s4 (parent_id='box/s1') joins box/s1 ONLY!
	resSelf, err := axql.Eval(context.Background(), snap, `
		SELECT child.id AS child_id, parent.id AS parent_id
		FROM sessions child
		JOIN sessions parent
		  ON child.parent_id = parent.id
		ORDER BY child.id ASC
	`, axql.RunOptions{})
	if err != nil {
		t.Fatalf("self-join failed: %v", err)
	}
	wantSelf := [][]any{
		{"box/s4", "box/s1"},
		{"s2", "s1"},
	}
	if len(resSelf.Rows) != len(wantSelf) {
		t.Fatalf("self-join rows = %d, want %d", len(resSelf.Rows), len(wantSelf))
	}
	for i, want := range wantSelf {
		if !slices.Equal(resSelf.Rows[i].Values, want) {
			t.Fatalf("self-join[%d] = %v, want %v", i, resSelf.Rows[i].Values, want)
		}
		if resSelf.Rows[i].SessionKey != want[0].(string) {
			t.Fatalf("self-join[%d] SessionKey = %q, want left child key %q", i, resSelf.Rows[i].SessionKey, want[0])
		}
	}

	// 4. NULL join keys never match (s3.group='wave2', box/s4.group=NULL vs s1.group='wave1').
	resNullJoin, err := axql.Eval(context.Background(), snap, `
		SELECT a.id, b.id
		FROM sessions a
		JOIN sessions b ON a.group = b.group AND a.id != b.id
		ORDER BY a.id ASC, b.id ASC
	`, axql.RunOptions{})
	if err != nil {
		t.Fatalf("null-id self-join failed: %v", err)
	}
	// Only wave1 members (box/s1, s1, s2) match each other (3*2 = 6 ordered pairs); NULL group never matches!
	if len(resNullJoin.Rows) != 6 {
		t.Fatalf("expected 6 wave1 pairs, got %d", len(resNullJoin.Rows))
	}
	pairKeys := make(map[string]bool)
	for _, r := range resNullJoin.Rows {
		if r.Values[0] == "box/s4" || r.Values[1] == "box/s4" {
			t.Fatalf("NULL group key must never match: %+v", r.Values)
		}
		if pairKeys[r.SourceKey] {
			t.Fatalf("symmetric self-join pairs must have distinct SourceKeys: %q", r.SourceKey)
		}
		pairKeys[r.SourceKey] = true
	}

	// 5. Built-in view joins: host_summary LEFT JOIN location_occupancy using COALESCE expression id.
	resViewJoin, err := axql.Eval(context.Background(), snap, `
		SELECT h.name, h.live_session_count, l.path, l.session_count
		FROM host_summary h
		LEFT JOIN location_occupancy l ON COALESCE(l.host, 'local') = h.name
		ORDER BY h.name ASC, l.path ASC
	`, axql.RunOptions{})
	if err != nil {
		t.Fatalf("view join failed: %v", err)
	}
	if len(resViewJoin.Rows) != 4 {
		t.Fatalf("expected 4 rows (box NULL + 3 local locations), got %d", len(resViewJoin.Rows))
	}
	for i, r := range resViewJoin.Rows {
		if r.SessionKey != "" {
			t.Fatalf("host_summary left join row[%d] must have empty SessionKey, got %q", i, r.SessionKey)
		}
	}
}

func TestSourceKeyAndSessionKeyOwnershipMatrix(t *testing.T) {
	snap := relationalFixtureSnapshot(t, false)

	// Non-aggregated left sources WITH SessionKey ownership.
	for _, tc := range []struct {
		query   string
		wantSKs []string
	}{
		{"SELECT id FROM sessions ORDER BY id ASC", []string{"box/s1", "box/s4", "s1", "s2", "s3"}},
		{"SELECT id FROM messages WHERE session_id = 'box/s1'", []string{"box/s1"}},
		{"SELECT id FROM session_activity ORDER BY id ASC", []string{"box/s1", "s1", "s2"}},
		{"SELECT id FROM session_locations ORDER BY id ASC", []string{"box/s1", "s1", "s1", "s2"}},
		{"SELECT a.name, l.path FROM session_activity a LEFT JOIN sessions s ON s.id = a.id LEFT JOIN locations l ON l.id = s.location_id ORDER BY a.id ASC", []string{"box/s1", "s1", "s2"}},
	} {
		res, err := axql.Eval(context.Background(), snap, tc.query, axql.RunOptions{})
		if err != nil {
			t.Fatalf("%q failed: %v", tc.query, err)
		}
		if res.Aggregated {
			t.Fatalf("%q: Aggregated=true, want false", tc.query)
		}
		got := make([]string, len(res.Rows))
		for i, r := range res.Rows {
			got[i] = r.SessionKey
			if r.SourceKey == "" {
				t.Fatalf("%q row[%d] missing SourceKey", tc.query, i)
			}
		}
		if !slices.Equal(got, tc.wantSKs) {
			t.Fatalf("%q SessionKeys = %v, want %v", tc.query, got, tc.wantSKs)
		}
	}

	// Non-aggregated left sources WITHOUT SessionKey ownership (even when joined to sessions!).
	for _, query := range []string{
		"SELECT id FROM locations",
		"SELECT name FROM hosts",
		"SELECT id FROM location_occupancy",
		"SELECT name FROM host_summary",
		"SELECT l.path, s.id FROM locations l JOIN sessions s ON s.location_id = l.id",
		"SELECT h.name, s.id FROM hosts h JOIN sessions s ON COALESCE(s.host, 'local') = h.name",
	} {
		res, err := axql.Eval(context.Background(), snap, query, axql.RunOptions{})
		if err != nil {
			t.Fatalf("%q failed: %v", query, err)
		}
		if len(res.Rows) == 0 {
			t.Fatalf("%q returned 0 rows", query)
		}
		for i, r := range res.Rows {
			if r.SessionKey != "" {
				t.Fatalf("%q row[%d] leaked SessionKey=%q", query, i, r.SessionKey)
			}
			if r.SourceKey == "" {
				t.Fatalf("%q row[%d] missing SourceKey", query, i)
			}
		}
	}

	// Aggregated queries: NEVER emit speculative SessionKey (even when GROUP BY id / session_id!).
	for _, query := range []string{
		"SELECT COUNT(*) FROM sessions",
		"SELECT id, COUNT(*) FROM sessions GROUP BY id",
		"SELECT session_id, COUNT(*) FROM messages GROUP BY session_id",
		"SELECT session_id, COUNT(*) FROM session_locations GROUP BY session_id",
	} {
		res, err := axql.Eval(context.Background(), snap, query, axql.RunOptions{})
		if err != nil {
			t.Fatalf("%q failed: %v", query, err)
		}
		if !res.Aggregated {
			t.Fatalf("%q: Aggregated=false, want true", query)
		}
		seen := make(map[string]bool)
		for i, r := range res.Rows {
			if r.SessionKey != "" {
				t.Fatalf("%q row[%d] emitted speculative SessionKey=%q", query, i, r.SessionKey)
			}
			if r.SourceIndex != -1 {
				t.Fatalf("%q row[%d] SourceIndex=%d, want -1", query, i, r.SourceIndex)
			}
			if !strings.HasPrefix(r.SourceKey, "grp:") || seen[r.SourceKey] {
				t.Fatalf("%q row[%d] invalid/duplicate group SourceKey=%q", query, i, r.SourceKey)
			}
			seen[r.SourceKey] = true
		}
	}

	// Synthetic join with duplicate/empty keys still produces unique SourceKeys.
	dupSnap, err := axql.NewSnapshot(axql.SnapshotInput{
		Now: fixedNow(),
		Sessions: []axql.Row{
			{axql.SessionFieldID: "dup", axql.SessionFieldHarness: "codex"},
			{axql.SessionFieldID: "dup", axql.SessionFieldHarness: "codex"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	resDup, err := axql.Eval(context.Background(), dupSnap, "SELECT a.id, b.id FROM sessions a JOIN sessions b ON a.harness = b.harness", axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(resDup.Rows) != 4 {
		t.Fatalf("expected 4 rows, got %d", len(resDup.Rows))
	}
	dupSeen := make(map[string]bool)
	for _, r := range resDup.Rows {
		if dupSeen[r.SourceKey] {
			t.Fatalf("duplicate SourceKey %q on duplicate-id synthetic join", r.SourceKey)
		}
		dupSeen[r.SourceKey] = true
	}
}

func TestDistinctProjectedRows(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		snap := relationalFixtureSnapshot(t, reverse)
		for _, tc := range []struct {
			sql   string
			opts  axql.RunOptions
			want  []any
			total int
		}{
			{"select distinct harness\nfrom sessions;", axql.RunOptions{}, []any{"claude", "codex", "pi"}, 3},
			{"SELECT DISTINCT host FROM sessions ORDER BY host NULLS FIRST", axql.RunOptions{}, []any{nil, "box"}, 2},
			{"SELECT DISTINCT UPPER(harness) AS h, host FROM sessions ORDER BY h DESC LIMIT 2 OFFSET 1", axql.RunOptions{PageLimit: 1, PageOffset: 1}, []any{"CLAUDE"}, 3},
			{"SELECT DISTINCT COUNT(*) AS n FROM sessions GROUP BY harness ORDER BY n", axql.RunOptions{}, []any{int64(1), int64(2)}, 2},
			{"SELECT DISTINCT harness FROM sessions QUALIFY ROW_NUMBER() OVER (PARTITION BY harness ORDER BY id) > 1", axql.RunOptions{}, []any{"codex", "pi"}, 2},
			{"SELECT DISTINCT a.harness FROM sessions a JOIN sessions b ON a.harness = b.harness", axql.RunOptions{}, []any{"claude", "codex", "pi"}, 3},
		} {
			q, err := axql.Parse(tc.sql)
			if err != nil {
				t.Fatal(tc.sql, err)
			}
			r, err := snap.Run(t.Context(), q, tc.opts)
			if err != nil {
				t.Fatal(tc.sql, err)
			}
			if !q.Aggregated() || !r.Aggregated || len(r.Rows) != len(tc.want) || r.TotalMatched != tc.total {
				t.Fatalf("%s: %+v", tc.sql, r)
			}
			for i, row := range r.Rows {
				if row.Values[0] != tc.want[i] || row.SourceIndex != -1 || row.SourceRef != nil || row.SessionKey != "" || !strings.HasPrefix(row.SourceKey, "grp:") {
					t.Fatalf("%s row %d: %+v", tc.sql, i, row)
				}
			}
		}
		if _, err := axql.Eval(t.Context(), snap, "SELECT DISTINCT harness FROM sessions", axql.RunOptions{MaxGroups: 2}); err == nil {
			t.Fatal("ignored group budget")
		}
	}
	r, err := axql.Eval(t.Context(), relationalFixtureSnapshot(t, false), "SELECT DISTINCT harness FROM sessions ORDER BY id", axql.RunOptions{})
	if err != nil || !r.Aggregated || len(r.Rows) != 3 {
		t.Fatalf("SQLite DISTINCT order: %v %v", r, err)
	}
	if !slices.Contains(candidateLabels(axql.Complete("SELECT DIS", 10)), "DISTINCT") {
		t.Fatal("missing DISTINCT completion")
	}
}

func TestGroupByAggregatesNullsEmptyAndOverflow(t *testing.T) {
	snap := relationalFixtureSnapshot(t, false)
	snapRev := relationalFixtureSnapshot(t, true)

	// 1. GROUP BY sessions.group (unquoted contextual GROUP keyword!), COUNT(*), COUNT(expr), COUNT(DISTINCT), SUM, AVG, MIN, MAX, MIN_BY, MAX_BY.
	qAgg, err := axql.Parse(`
		SELECT group,
		       COUNT(*) AS total,
		       COUNT(in_tokens) AS non_null_tok,
		       COUNT(DISTINCT harness) AS harnesses,
		       SUM(in_tokens) AS sum_tok,
		       AVG(in_tokens) AS avg_tok,
		       MIN(in_tokens) AS min_tok,
		       MAX(in_tokens) AS max_tok,
		       MIN_BY(id, in_tokens) AS smallest_sess,
		       MAX_BY(id, in_tokens) AS largest_sess
		FROM sessions
		GROUP BY group
		ORDER BY total DESC
	`)
	if err != nil {
		t.Fatalf("Parse GROUP BY sessions.group failed: %v", err)
	}
	if qAgg.Columns()[5].Type != axql.TypeFloat {
		t.Fatalf("AVG column type = %q, want float", qAgg.Columns()[5].Type)
	}
	resA, err := snap.Run(context.Background(), qAgg, axql.RunOptions{})
	if err != nil {
		t.Fatalf("Run GROUP BY failed: %v", err)
	}
	resB, err := snapRev.Run(context.Background(), qAgg, axql.RunOptions{})
	if err != nil {
		t.Fatalf("Run GROUP BY rev failed: %v", err)
	}
	// Groups:
	// - "wave1": s1(1000,codex), s2(2500,claude), box/s1(400,pi) -> total=3, non_null=3, distinct=3, sum=3900, avg=1300.0, min=400, max=2500, min_by=box/s1, max_by=s2
	// - "wave2": s3(nil,codex) -> total=1, non_null=0, distinct=1, sum=nil, avg=nil, min=nil, max=nil, min_by=nil, max_by=nil
	// - nil:     box/s4(600,pi) -> total=1, non_null=1, distinct=1, sum=600, avg=600.0, min=600, max=600, min_by=box/s4, max_by=box/s4
	// Tie between wave2 and nil on total=1 broken by group ASC NULLS LAST -> wave2 before nil!
	wantRows := [][]any{
		{"wave1", int64(3), int64(3), int64(3), int64(3900), float64(1300), int64(400), int64(2500), "box/s1", "s2"},
		{"wave2", int64(1), int64(0), int64(1), nil, nil, nil, nil, nil, nil},
		{nil, int64(1), int64(1), int64(1), int64(600), float64(600), int64(600), int64(600), "box/s4", "box/s4"},
	}
	if len(resA.Rows) != len(wantRows) || len(resB.Rows) != len(wantRows) {
		t.Fatalf("group row count = %d/%d, want %d", len(resA.Rows), len(resB.Rows), len(wantRows))
	}
	for i, want := range wantRows {
		if !slices.Equal(resA.Rows[i].Values, want) || !slices.Equal(resB.Rows[i].Values, want) {
			t.Fatalf("group[%d] = %v / %v, want %v", i, resA.Rows[i].Values, resB.Rows[i].Values, want)
		}
		if resA.Rows[i].SourceKey != resB.Rows[i].SourceKey {
			t.Fatalf("group[%d] SourceKey unstable across permutation: %q vs %q", i, resA.Rows[i].SourceKey, resB.Rows[i].SourceKey)
		}
	}

	// 2. AVG fractional float result, comparison with int, and COALESCE(AVG, 0) widening to float64.
	resAvg, err := axql.Eval(context.Background(), snap, `
		SELECT COALESCE(host, 'local') AS h,
		       AVG(in_tokens) AS avg_in,
		       COALESCE(AVG(in_tokens), 0) AS safe_avg
		FROM sessions
		GROUP BY h
		HAVING AVG(in_tokens) > 400
		ORDER BY h ASC
	`, axql.RunOptions{})
	if err != nil {
		t.Fatalf("AVG + GROUP BY alias + HAVING failed: %v", err)
	}
	// box: (400+600)/2 = 500.0; local: (1000+2500)/2 = 1750.0 (s3 nil ignored).
	if len(resAvg.Rows) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(resAvg.Rows))
	}
	if resAvg.Rows[0].Values[0] != "box" || resAvg.Rows[0].Values[1] != float64(500) || resAvg.Rows[0].Values[2] != float64(500) {
		t.Fatalf("unexpected box avg row: %+v", resAvg.Rows[0].Values)
	}
	if resAvg.Rows[1].Values[0] != "local" || resAvg.Rows[1].Values[1] != float64(1750) {
		t.Fatalf("unexpected local avg row: %+v", resAvg.Rows[1].Values)
	}
	// Fractional AVG check: (1000 + 2500 + 400 + 600) = 4500 / 4 = 1125; add a 3-row subset: (1000 + 2500 + 400) / 3 = 1300;
	// (400 + 600 + 2500) / 3 = 1166.6666...
	resFrac, err := axql.Eval(context.Background(), snap, `SELECT AVG(in_tokens) FROM sessions WHERE id != 's1'`, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	gotFrac, ok := resFrac.Rows[0].Values[0].(float64)
	if !ok || math.Abs(gotFrac-3500.0/3.0) > 1e-9 {
		t.Fatalf("fractional AVG = %#v, want %v", resFrac.Rows[0].Values[0], 3500.0/3.0)
	}

	// 3. MIN_BY and MAX_BY deterministic tie-breaking across reversed input orders AND winning NULL value!
	qTie, err := axql.Parse(`
		SELECT session_id,
		       MIN_BY(content, timestamp) AS earliest,
		       MAX_BY(content, timestamp) AS latest
		FROM messages
		WHERE session_id = 's1'
		GROUP BY session_id
	`)
	if err != nil {
		t.Fatal(err)
	}
	resTieA, err := snap.Run(context.Background(), qTie, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	resTieB, err := snapRev.Run(context.Background(), qTie, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// For s1: seq 1 (-30m) is earliest; seq 2 (-10m) and seq 3 (-10m) tie on max timestamp -> higher seq (seq 3 "step 2 done") wins MAX_BY! seq 4 (NULL ts) ignored!
	if resTieA.Rows[0].Values[1] != "start refactor" || resTieA.Rows[0].Values[2] != "step 2 done" {
		t.Fatalf("MIN_BY/MAX_BY tie result = %+v", resTieA.Rows[0].Values)
	}
	if !slices.Equal(resTieA.Rows[0].Values, resTieB.Rows[0].Values) {
		t.Fatalf("MIN_BY/MAX_BY not permutation-invariant: %v vs %v", resTieA.Rows[0].Values, resTieB.Rows[0].Values)
	}

	// Winning row with NULL value preserves NULL (not shadowed by non-winning non-NULL row).
	// s3 has updated_timestamp = -5m (ties with s2), id='s3' > id='s2', so MAX_BY(location, updated_timestamp) picks s3 whose location is NULL!
	resNullWin, err := axql.Eval(context.Background(), snap, `
		SELECT MAX_BY(location, updated_timestamp), MIN_BY(id, updated_timestamp)
		FROM sessions
		WHERE host IS NULL
	`, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if resNullWin.Rows[0].Values[0] != nil || resNullWin.Rows[0].Values[1] != "s1" {
		t.Fatalf("expected winning NULL location and s1 earliest, got %+v", resNullWin.Rows[0].Values)
	}

	// 4. Empty table aggregate semantics:
	// Ungrouped -> 1 row with 0 counts and NULLs (COALESCE(AVG, 0) -> float64(0)).
	resEmptyUngrouped, err := axql.Eval(context.Background(), snap, `
		SELECT COUNT(*), COUNT(in_tokens), COUNT(DISTINCT harness), SUM(in_tokens), AVG(in_tokens), MIN(in_tokens), MAX(in_tokens), MIN_BY(id, in_tokens), MAX_BY(id, in_tokens), COALESCE(AVG(in_tokens), 0)
		FROM sessions
		WHERE FALSE
	`, axql.RunOptions{})
	if err != nil {
		t.Fatalf("empty ungrouped aggregate failed: %v", err)
	}
	wantEmpty := []any{int64(0), int64(0), int64(0), nil, nil, nil, nil, nil, nil, float64(0)}
	if len(resEmptyUngrouped.Rows) != 1 || resEmptyUngrouped.TotalMatched != 1 || !slices.Equal(resEmptyUngrouped.Rows[0].Values, wantEmpty) {
		t.Fatalf("empty ungrouped = total=%d rows=%+v, want %v", resEmptyUngrouped.TotalMatched, resEmptyUngrouped.Rows, wantEmpty)
	}

	// Ungrouped aggregate filtered out by HAVING -> 0 rows.
	resEmptyHaving, err := axql.Eval(context.Background(), snap, `SELECT COUNT(*) FROM sessions WHERE FALSE HAVING COUNT(*) > 0`, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(resEmptyHaving.Rows) != 0 || resEmptyHaving.TotalMatched != 0 {
		t.Fatalf("empty ungrouped with false HAVING = %d, want 0", len(resEmptyHaving.Rows))
	}

	// Grouped query on empty input -> 0 rows.
	resEmptyGrouped, err := axql.Eval(context.Background(), snap, `SELECT host, COUNT(*) FROM sessions WHERE FALSE GROUP BY host`, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(resEmptyGrouped.Rows) != 0 || resEmptyGrouped.TotalMatched != 0 {
		t.Fatalf("empty grouped = %d, want 0", len(resEmptyGrouped.Rows))
	}

	// 5. SUM int64 overflow vs AVG large int64 precision without false overflow!
	bigSnap, err := axql.NewSnapshot(axql.SnapshotInput{
		Now: fixedNow(),
		Sessions: []axql.Row{
			{axql.SessionFieldID: "b1", axql.SessionFieldInTokens: int64(math.MaxInt64)},
			{axql.SessionFieldID: "b2", axql.SessionFieldInTokens: int64(math.MaxInt64)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := axql.Eval(context.Background(), bigSnap, `SELECT SUM(in_tokens) FROM sessions`, axql.RunOptions{}); err == nil {
		t.Fatal("expected SUM int64 overflow error")
	} else if aerr, ok := axql.AsError(err); !ok || aerr.Diagnostics[0].Kind != axql.DiagRuntime || aerr.Diagnostics[0].Code != "ERR_INT_OVERFLOW" {
		t.Fatalf("expected DiagRuntime ERR_INT_OVERFLOW, got %v", err)
	}
	resBigAvg, err := axql.Eval(context.Background(), bigSnap, `SELECT AVG(in_tokens) FROM sessions`, axql.RunOptions{})
	if err != nil {
		t.Fatalf("AVG of large int64s must not falsely overflow: %v", err)
	}
	if got := resBigAvg.Rows[0].Values[0].(float64); got != float64(math.MaxInt64) {
		t.Fatalf("AVG(MaxInt64, MaxInt64) = %v, want %v", got, float64(math.MaxInt64))
	}
}

func TestRowNumberWindowAndQualify(t *testing.T) {
	snap := relationalFixtureSnapshot(t, false)
	snapRev := relationalFixtureSnapshot(t, true)

	// 1. Latest message per session using QUALIFY with SELECT alias.
	qAlias, err := axql.Parse(`
		SELECT session_id, seq, content,
		       ROW_NUMBER() OVER (PARTITION BY session_id ORDER BY timestamp DESC NULLS LAST, seq DESC) AS rn
		FROM messages
		QUALIFY rn = 1
		ORDER BY session_id ASC
	`)
	if err != nil {
		t.Fatalf("Parse QUALIFY alias failed: %v", err)
	}
	resAliasA, err := snap.Run(context.Background(), qAlias, axql.RunOptions{})
	if err != nil {
		t.Fatalf("Run QUALIFY alias failed: %v", err)
	}
	resAliasB, err := snapRev.Run(context.Background(), qAlias, axql.RunOptions{})
	if err != nil {
		t.Fatalf("Run QUALIFY alias rev failed: %v", err)
	}
	wantLatest := [][]any{
		{"box/s1", int64(1), "build box", int64(1)},
		{"s1", int64(3), "step 2 done", int64(1)}, // beats seq 2 (same ts) and seq 4 (NULL ts)
		{"s2", int64(2), "worker ok", int64(1)},
	}
	if len(resAliasA.Rows) != len(wantLatest) || len(resAliasB.Rows) != len(wantLatest) {
		t.Fatalf("QUALIFY alias row count = %d/%d, want %d", len(resAliasA.Rows), len(resAliasB.Rows), len(wantLatest))
	}
	for i, want := range wantLatest {
		if !slices.Equal(resAliasA.Rows[i].Values, want) || !slices.Equal(resAliasB.Rows[i].Values, want) {
			t.Fatalf("QUALIFY alias[%d] = %v / %v, want %v", i, resAliasA.Rows[i].Values, resAliasB.Rows[i].Values, want)
		}
		if resAliasA.Rows[i].SessionKey != want[0].(string) {
			t.Fatalf("QUALIFY alias[%d] SessionKey = %q, want %q", i, resAliasA.Rows[i].SessionKey, want[0])
		}
	}

	// 2. Inline window in QUALIFY (without projecting rn).
	resInline, err := axql.Eval(context.Background(), snap, `
		SELECT session_id, seq, content
		FROM messages
		QUALIFY ROW_NUMBER() OVER (PARTITION BY session_id ORDER BY timestamp DESC NULLS LAST, seq DESC) = 1
		ORDER BY session_id ASC
	`, axql.RunOptions{})
	if err != nil {
		t.Fatalf("QUALIFY inline window failed: %v", err)
	}
	if len(resInline.Rows) != 3 || resInline.Rows[1].Values[1] != int64(3) || resInline.Rows[1].SourceKey != "msg:s1:3" || resInline.Rows[1].SessionKey != "s1" {
		t.Fatalf("unexpected inline QUALIFY result: %+v", resInline.Rows)
	}

	// 3. Verify NULLS FIRST inside OVER (ORDER BY ...) puts undated seq 4 first!
	resNullFirst, err := axql.Eval(context.Background(), snap, `
		SELECT seq, content
		FROM messages
		WHERE session_id = 's1'
		QUALIFY ROW_NUMBER() OVER (PARTITION BY session_id ORDER BY timestamp DESC NULLS FIRST, seq DESC) = 1
	`, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(resNullFirst.Rows) != 1 || resNullFirst.Rows[0].Values[0] != int64(4) {
		t.Fatalf("NULLS FIRST window expected seq 4, got %+v", resNullFirst.Rows)
	}

	// 4. NULL partition id groups NULL hosts into one partition + JOIN + QUALIFY.
	resJoinWin, err := axql.Eval(context.Background(), snap, `
		SELECT s.id, s.host, l.path,
		       ROW_NUMBER() OVER (PARTITION BY s.host ORDER BY s.updated_timestamp DESC NULLS LAST, s.id ASC) AS rn
		FROM sessions s
		LEFT JOIN locations l ON l.id = s.location_id
		QUALIFY rn = 1
		ORDER BY s.host ASC NULLS LAST
	`, axql.RunOptions{})
	if err != nil {
		t.Fatalf("JOIN + window + QUALIFY failed: %v", err)
	}
	// host='box': box/s1 (-20m) beats box/s4 (NULL ts).
	// host=NULL: s2 (-5m, id='s2') beats s3 (-5m, id='s3') and s1 (-10m).
	wantJoinWin := [][]any{
		{"box/s1", "box", "ops / build", int64(1)},
		{"s2", nil, "work / api", int64(1)},
	}
	if len(resJoinWin.Rows) != len(wantJoinWin) {
		t.Fatalf("JOIN + QUALIFY row count = %d, want %d", len(resJoinWin.Rows), len(wantJoinWin))
	}
	for i, want := range wantJoinWin {
		if !slices.Equal(resJoinWin.Rows[i].Values, want) {
			t.Fatalf("JOIN + QUALIFY[%d] = %v, want %v", i, resJoinWin.Rows[i].Values, want)
		}
		if resJoinWin.Rows[i].SessionKey != want[0].(string) {
			t.Fatalf("JOIN + QUALIFY[%d] SessionKey = %q, want %q", i, resJoinWin.Rows[i].SessionKey, want[0])
		}
	}

	// 5. Window over GROUP BY result with QUALIFY referencing alias.
	resGrpWin, err := axql.Eval(context.Background(), snap, `
		SELECT harness, COUNT(*) AS cnt,
		       ROW_NUMBER() OVER (ORDER BY COUNT(*) DESC, harness ASC) AS rk
		FROM sessions
		GROUP BY harness
		QUALIFY rk <= 2
		ORDER BY rk ASC
	`, axql.RunOptions{})
	if err != nil {
		t.Fatalf("GROUP BY + window + QUALIFY failed: %v", err)
	}
	// codex: 2, pi: 2, claude: 1 -> top 2 by (cnt DESC, harness ASC) are codex(2, rk=1) and pi(2, rk=2).
	wantGrpWin := [][]any{
		{"codex", int64(2), int64(1)},
		{"pi", int64(2), int64(2)},
	}
	if !resGrpWin.Aggregated || len(resGrpWin.Rows) != 2 {
		t.Fatalf("GROUP BY + QUALIFY unexpected metadata/len: agg=%v rows=%+v", resGrpWin.Aggregated, resGrpWin.Rows)
	}
	for i, want := range wantGrpWin {
		if !slices.Equal(resGrpWin.Rows[i].Values, want) || resGrpWin.Rows[i].SessionKey != "" {
			t.Fatalf("GROUP BY + QUALIFY[%d] = %+v, want %v", i, resGrpWin.Rows[i], want)
		}
	}
}

func TestRelationalPaginationAndTieBreaks(t *testing.T) {
	snap := relationalFixtureSnapshot(t, false)

	queries := []string{
		`SELECT s.id, l.path FROM sessions s LEFT JOIN session_locations sl ON sl.session_id = s.id LEFT JOIN locations l ON l.id = sl.location_id ORDER BY s.harness ASC`,
		`SELECT harness, COUNT(*) AS n FROM sessions GROUP BY harness ORDER BY n DESC`,
		`SELECT session_id, seq, ROW_NUMBER() OVER (PARTITION BY session_id ORDER BY timestamp DESC NULLS LAST, seq DESC) AS rn FROM messages QUALIFY rn <= 2 ORDER BY rn ASC`,
	}

	for _, raw := range queries {
		q, err := axql.Parse(raw)
		if err != nil {
			t.Fatalf("Parse(%q) failed: %v", raw, err)
		}
		full, err := snap.Run(context.Background(), q, axql.RunOptions{})
		if err != nil {
			t.Fatalf("Run full(%q) failed: %v", raw, err)
		}
		if len(full.Rows) < 3 {
			t.Fatalf("%q produced too few rows (%d) to test multi-page paging", raw, len(full.Rows))
		}

		// Page via RunOptions{PageLimit: 2, PageOffset: ...}.
		var collected []axql.ResultRow
		for off := 0; ; off += 2 {
			page, err := snap.Run(context.Background(), q, axql.RunOptions{PageLimit: 2, PageOffset: off})
			if err != nil {
				t.Fatalf("Run page(%q, off=%d) failed: %v", raw, off, err)
			}
			if page.TotalMatched != full.TotalMatched || page.Offset != off {
				t.Fatalf("%q page off=%d meta mismatch: total=%d/%d offset=%d", raw, off, page.TotalMatched, full.TotalMatched, page.Offset)
			}
			collected = append(collected, page.Rows...)
			if !page.HasMore {
				break
			}
		}
		if len(collected) != len(full.Rows) {
			t.Fatalf("%q paged len=%d != full len=%d", raw, len(collected), len(full.Rows))
		}
		for i := range full.Rows {
			if !slices.Equal(collected[i].Values, full.Rows[i].Values) ||
				collected[i].SourceKey != full.Rows[i].SourceKey ||
				collected[i].SessionKey != full.Rows[i].SessionKey {
				t.Fatalf("%q paged row[%d] mismatch:\ngot  %+v\nwant %+v", raw, i, collected[i], full.Rows[i])
			}
		}

		// Verify SQL LIMIT 2 OFFSET 1 matches slice [1:3] of full result.
		sqlPage, err := axql.Eval(context.Background(), snap, raw+" LIMIT 2 OFFSET 1", axql.RunOptions{})
		if err != nil {
			t.Fatalf("SQL LIMIT/OFFSET(%q) failed: %v", raw, err)
		}
		if len(sqlPage.Rows) != 2 || sqlPage.TotalMatched != full.TotalMatched || sqlPage.Offset != 1 {
			t.Fatalf("SQL page mismatch: len=%d total=%d offset=%d", len(sqlPage.Rows), sqlPage.TotalMatched, sqlPage.Offset)
		}
		for i := range 2 {
			if sqlPage.Rows[i].SourceKey != full.Rows[i+1].SourceKey {
				t.Fatalf("SQL page row[%d] SourceKey=%q, want %q", i, sqlPage.Rows[i].SourceKey, full.Rows[i+1].SourceKey)
			}
		}
	}
}

// SQLite owns SELECT coercions and join semantics. Validate the returned
// cardinality and the absence of identity on every collapsed result.
func TestSQLiteRelationalSemantics(t *testing.T) {
	snap, err := axql.NewSnapshot(axql.SnapshotInput{Sessions: []axql.Row{{"id": "a", "harness": "pi", "in_tokens": int64(10), "archived": true, "live": false, "location_id": "l", "host": "local", "updated_timestamp": fixedNow()}}, Locations: []axql.Row{{"id": "l", "host": "local"}}, Hosts: []axql.Row{{"id": "h", "name": "local"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		query string
		want  int
	}{
		{`SELECT a.id, b.id FROM sessions a JOIN sessions b ON TRUE`, 1},
		{`SELECT a.id, b.id FROM sessions a JOIN sessions b ON a.in_tokens < b.in_tokens`, 0},
		{`SELECT a.id, b.id FROM sessions a JOIN sessions b ON a.id = b.id OR a.harness = b.harness`, 1},
		{`SELECT s.id FROM sessions s JOIN locations l`, 1},
		{`SELECT s.id FROM sessions s JOIN locations l ON s.id`, 0},
		{`SELECT s.id FROM sessions s, locations l`, 1},
		{`SELECT s.id FROM sessions s RIGHT JOIN locations l ON l.id = s.location_id`, 1},
		{`SELECT s.id FROM sessions s FULL JOIN locations l ON l.id = s.location_id`, 1},
		{`SELECT s.id FROM sessions s CROSS JOIN locations l`, 1},
		{`SELECT s.id FROM sessions s JOIN locations l ON h.name = l.host JOIN hosts h ON h.name = s.host`, 1},
		{`SELECT id, COUNT(*) FROM sessions GROUP BY harness`, 1},
		{`SELECT id, COUNT(*) FROM sessions`, 1},
		{`SELECT * FROM sessions GROUP BY harness`, 1},
		{`SELECT *, COUNT(*) FROM sessions`, 1},
		{`SELECT host, COUNT(*) FROM sessions GROUP BY host HAVING COUNT(*)`, 1},
		{`SELECT SUM(harness) FROM sessions`, 1},
		{`SELECT AVG(harness) FROM sessions`, 1},
		{`SELECT MIN(live) FROM sessions`, 1},
		{`SELECT MAX_BY(id, live) FROM sessions`, 1},
		{`SELECT COUNT(*) OVER (PARTITION BY harness) FROM sessions`, 1},
		{`SELECT id FROM sessions QUALIFY ROW_NUMBER() OVER (ORDER BY id)`, 1},
		{`SELECT id FROM sessions WHERE 1.5 = '1.5'`, 0},
		{`SELECT id FROM sessions WHERE 1.5 = TRUE`, 0},
		{`SELECT id FROM sessions WHERE 1.5`, 1},
		{`SELECT COALESCE(1.5, 'x') FROM sessions`, 1},
		{`SELECT COALESCE(1.5, NOW()) FROM sessions`, 1},
		{`SELECT .5 FROM sessions`, 1},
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

func TestBudgetsCancellationAndDiagnostics(t *testing.T) {
	// Build a moderate snapshot for runtime budget testing.
	now := fixedNow()
	const n = 40
	sessRows := make([]axql.Row, n)
	for i := range n {
		sessRows[i] = axql.Row{

			axql.SessionFieldID:       fmt.Sprintf("s-%02d", i),
			axql.SessionFieldHarness:  "codex", // all share harness -> 40*40 = 1600 self-join pairs!
			axql.SessionFieldInTokens: int64(i),
		}
	}
	snap, err := axql.NewSnapshot(axql.SnapshotInput{Now: now, Sessions: sessRows})
	if err != nil {
		t.Fatal(err)
	}

	assertDiag := func(t *testing.T, err error, wantKind axql.DiagnosticKind, wantCode string) {
		t.Helper()
		if err == nil {
			t.Fatalf("expected error (%s, %s), got nil", wantKind, wantCode)
		}
		aerr, ok := axql.AsError(err)
		if !ok || len(aerr.Diagnostics) == 0 {
			t.Fatalf("expected *axql.Error, got %T: %v", err, err)
		}
		d := aerr.Diagnostics[0]
		if d.Kind != wantKind || d.Code != wantCode {
			t.Fatalf("got (%s, %s: %s), want (%s, %s)", d.Kind, d.Code, d.Message, wantKind, wantCode)
		}
	}

	// Runtime budgets.
	t.Run("max_join_rows", func(t *testing.T) {
		_, err := axql.Eval(context.Background(), snap, `SELECT a.id, b.id FROM sessions a JOIN sessions b ON a.harness = b.harness`, axql.RunOptions{MaxJoinRows: 100})
		assertDiag(t, err, axql.DiagLimit, "ERR_JOIN_ROW_BUDGET_EXCEEDED")
	})
	t.Run("max_groups", func(t *testing.T) {
		_, err := axql.Eval(context.Background(), snap, `SELECT id, COUNT(*) FROM sessions GROUP BY id`, axql.RunOptions{MaxGroups: 10})
		assertDiag(t, err, axql.DiagLimit, "ERR_GROUP_BUDGET_EXCEEDED")
	})
	t.Run("max_work_units", func(t *testing.T) {
		_, err := axql.Eval(context.Background(), snap, `SELECT a.id, b.id FROM sessions a JOIN sessions b ON a.harness = b.harness`, axql.RunOptions{MaxWorkUnits: 50})
		assertDiag(t, err, axql.DiagLimit, "ERR_WORK_BUDGET_EXCEEDED")
	})
	t.Run("max_memory_bytes", func(t *testing.T) {
		_, err := axql.Eval(context.Background(), snap, `SELECT a.id, b.id FROM sessions a JOIN sessions b ON a.harness = b.harness`, axql.RunOptions{MaxMemoryBytes: 512})
		assertDiag(t, err, axql.DiagLimit, "ERR_MEMORY_BUDGET_EXCEEDED")
	})
	t.Run("max_result_rows", func(t *testing.T) {
		_, err := axql.Eval(context.Background(), snap, `SELECT id, COUNT(*) FROM sessions GROUP BY id`, axql.RunOptions{MaxResultRows: 5})
		assertDiag(t, err, axql.DiagLimit, "ERR_MAX_RESULT_ROWS")
	})
	t.Run("negative_budget", func(t *testing.T) {
		_, err := axql.Eval(context.Background(), snap, `SELECT id FROM sessions`, axql.RunOptions{MaxGroups: -1})
		assertDiag(t, err, axql.DiagSemantic, "ERR_INVALID_LIMIT")
	})
	t.Run("canceled_context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := axql.Eval(ctx, snap, `SELECT a.id, COUNT(*) FROM sessions a JOIN sessions b ON a.harness = b.harness GROUP BY a.id`, axql.RunOptions{})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		assertDiag(t, err, axql.DiagRuntime, "ERR_CANCELED")
	})

	// Parse/type/semantic diagnostics for relational constructs.
	diagCases := []struct {
		name     string
		query    string
		opts     axql.ParseOptions
		wantKind axql.DiagnosticKind
		wantCode string
	}{
		{"self_join_no_alias", `SELECT id FROM sessions JOIN sessions ON sessions.id = sessions.id`, axql.ParseOptions{}, axql.DiagSchema, "ERR_AMBIGUOUS_FIELD"},
		{"duplicate_alias", `SELECT a.id FROM sessions a JOIN locations a ON a.id = a.location_id`, axql.ParseOptions{}, axql.DiagSchema, "ERR_AMBIGUOUS_FIELD"},
		{"ambiguous_field", `SELECT host FROM sessions s JOIN locations l ON l.id = s.location_id`, axql.ParseOptions{}, axql.DiagSchema, "ERR_AMBIGUOUS_FIELD"},
		{"agg_in_where", `SELECT id FROM sessions WHERE COUNT(*) > 1`, axql.ParseOptions{}, axql.DiagSyntax, "ERR_SQLITE"},
		{"agg_in_on", `SELECT s.id FROM sessions s JOIN locations l ON l.id = s.location_id AND COUNT(*) > 0`, axql.ParseOptions{}, axql.DiagSyntax, "ERR_SQLITE"},
		{"agg_in_group_by", `SELECT COUNT(*) FROM sessions GROUP BY COUNT(*)`, axql.ParseOptions{}, axql.DiagSyntax, "ERR_SQLITE"},
		{"agg_alias_in_group_by", `SELECT COUNT(*) AS c FROM sessions GROUP BY c`, axql.ParseOptions{}, axql.DiagSyntax, "ERR_SQLITE"},
		{"nested_agg", `SELECT SUM(COUNT(*)) FROM sessions`, axql.ParseOptions{}, axql.DiagSyntax, "ERR_SQLITE"},
		{"agg_in_update", `UPDATE sessions SET name = 'x' WHERE COUNT(*) > 0`, axql.ParseOptions{}, axql.DiagSemantic, "ERR_AGGREGATE_IN_MUTATION"},
		{"having_without_group", `SELECT id FROM sessions HAVING id = 's1'`, axql.ParseOptions{}, axql.DiagSyntax, "ERR_SQLITE"},
		{"row_number_no_over", `SELECT ROW_NUMBER() FROM sessions`, axql.ParseOptions{}, axql.DiagSyntax, "ERR_SQLITE"},
		{"row_number_with_arg", `SELECT ROW_NUMBER(id) OVER (ORDER BY id) FROM sessions`, axql.ParseOptions{}, axql.DiagSyntax, "ERR_SQLITE"},
		{"window_in_where", `SELECT id FROM sessions WHERE ROW_NUMBER() OVER (ORDER BY id) = 1`, axql.ParseOptions{}, axql.DiagSyntax, "ERR_SQLITE"},
		{"window_in_on", `SELECT s.id FROM sessions s JOIN locations l ON l.id = s.location_id AND ROW_NUMBER() OVER (ORDER BY s.id) = 1`, axql.ParseOptions{}, axql.DiagSyntax, "ERR_SQLITE"},
		{"window_in_group_by", `SELECT id FROM sessions GROUP BY ROW_NUMBER() OVER (ORDER BY id)`, axql.ParseOptions{}, axql.DiagSyntax, "ERR_SQLITE"},
		{"window_in_having", `SELECT host, COUNT(*) FROM sessions GROUP BY host HAVING ROW_NUMBER() OVER (ORDER BY host) = 1`, axql.ParseOptions{}, axql.DiagSyntax, "ERR_SQLITE"},
		{"window_alias_in_having", `SELECT host, COUNT(*), ROW_NUMBER() OVER (ORDER BY host) AS rn FROM sessions GROUP BY host HAVING rn = 1`, axql.ParseOptions{}, axql.DiagSyntax, "ERR_SQLITE"},
		{"window_in_agg", `SELECT SUM(ROW_NUMBER() OVER (ORDER BY id)) FROM sessions`, axql.ParseOptions{}, axql.DiagSyntax, "ERR_SQLITE"},
		{"nested_window", `SELECT ROW_NUMBER() OVER (ORDER BY ROW_NUMBER() OVER (ORDER BY id)) FROM sessions`, axql.ParseOptions{}, axql.DiagSyntax, "ERR_SQLITE"},
		{"max_joins_limit", `SELECT a.id FROM sessions a JOIN sessions b ON a.id = b.id JOIN sessions c ON b.id = c.id`, axql.ParseOptions{Limits: axql.Limits{MaxJoins: 1}}, axql.DiagLimit, "ERR_TOO_MANY_JOINS"},
		{"max_group_by_limit", `SELECT id, harness FROM sessions GROUP BY id, harness`, axql.ParseOptions{Limits: axql.Limits{MaxGroupBy: 1}}, axql.DiagLimit, "ERR_TOO_MANY_GROUP_BY"},
		{"max_agg_limit", `SELECT COUNT(*), MIN(in_tokens) FROM sessions`, axql.ParseOptions{Limits: axql.Limits{MaxAggregates: 1}}, axql.DiagLimit, "ERR_TOO_MANY_AGGREGATES"},
		{"max_win_limit", `SELECT ROW_NUMBER() OVER (ORDER BY id), ROW_NUMBER() OVER (ORDER BY id) FROM sessions`, axql.ParseOptions{Limits: axql.Limits{MaxWindows: 1}}, axql.DiagLimit, "ERR_TOO_MANY_WINDOWS"},
	}

	for _, tc := range diagCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := axql.ParseWithOptions(tc.query, tc.opts)
			assertDiag(t, err, tc.wantKind, tc.wantCode)
		})
	}
}

func TestRelationalCompletion(t *testing.T) {
	// 1. After FROM <entity> suggest JOIN, LEFT JOIN, GROUP BY, QUALIFY, etc.
	rAfterFrom := axql.Complete("SELECT id FROM sessions ", len("SELECT id FROM sessions "))
	for _, want := range []string{"JOIN", "INNER JOIN", "LEFT JOIN", "WHERE", "GROUP BY", "QUALIFY", "ORDER BY"} {
		if !slices.Contains(candidateLabels(rAfterFrom), want) {
			t.Fatalf("after FROM missing %q: %v", want, candidateLabels(rAfterFrom))
		}
	}

	// 2. JOIN entity list includes all 8 core tables and read-only views.
	rJoinEnt := axql.Complete("SELECT s.id FROM sessions s LEFT JOIN ", len("SELECT s.id FROM sessions s LEFT JOIN "))
	for _, want := range []string{"sessions", "locations", "hosts", "messages", "session_locations", "session_activity", "location_occupancy", "host_summary"} {
		if !slices.Contains(candidateLabels(rJoinEnt), want) {
			t.Fatalf("JOIN entity completion missing %q: %v", want, candidateLabels(rJoinEnt))
		}
	}

	// 3. Qualified completion on joined alias resolves joined table fields and Entity.
	qJoinQual := "SELECT a.last_ FROM sessions s LEFT JOIN session_activity a ON a.id = s.id"
	rJoinQual := axql.Complete(qJoinQual, len("SELECT a.last_"))
	if rJoinQual.Entity != axql.EntitySessionActivity {
		t.Fatalf("joined alias completion Entity = %q, want %q", rJoinQual.Entity, axql.EntitySessionActivity)
	}
	if !slices.Contains(candidateLabels(rJoinQual), "last_user_sender_session_id") {
		t.Fatalf("joined session_activity completion missing last_user_sender_session_id: %v", candidateLabels(rJoinQual))
	}

	// 4. After JOIN <entity> <alias> suggests ON (not AS).
	rAfterJoin := axql.Complete("SELECT s.id FROM sessions s JOIN locations l ", len("SELECT s.id FROM sessions s JOIN locations l "))
	if !slices.Equal(candidateLabels(rAfterJoin), []string{"ON"}) {
		t.Fatalf("after aliased JOIN expected [ON], got %v", candidateLabels(rAfterJoin))
	}

	// 5. SELECT suggests aggregates and ROW_NUMBER; WHERE does not.
	rSelFn := axql.Complete("SELECT ROW_", len("SELECT ROW_"))
	if !slices.Contains(candidateLabels(rSelFn), "ROW_NUMBER") {
		t.Fatalf("SELECT completion missing ROW_NUMBER: %v", candidateLabels(rSelFn))
	}
	rWhereFn := axql.Complete("SELECT id FROM sessions WHERE COU", len("SELECT id FROM sessions WHERE COU"))
	if slices.Contains(candidateLabels(rWhereFn), "COUNT") {
		t.Fatalf("WHERE completion must not suggest COUNT: %v", candidateLabels(rWhereFn))
	}

	// 6. OVER (...) suggests PARTITION BY and ORDER BY.
	rOver := axql.Complete("SELECT ROW_NUMBER() OVER (", len("SELECT ROW_NUMBER() OVER ("))
	if !slices.Contains(candidateLabels(rOver), "PARTITION BY") || !slices.Contains(candidateLabels(rOver), "ORDER BY") {
		t.Fatalf("OVER ( completion mismatch: %v", candidateLabels(rOver))
	}

	// 7. QUALIFY suggests SELECT window aliases and ROW_NUMBER.
	qQual := "SELECT session_id, ROW_NUMBER() OVER (PARTITION BY session_id ORDER BY seq DESC) AS rn FROM messages QUALIFY "
	rQual := axql.Complete(qQual, len(qQual))
	if !slices.Contains(candidateLabels(rQual), "rn") || !slices.Contains(candidateLabels(rQual), "ROW_NUMBER") {
		t.Fatalf("QUALIFY completion missing rn/ROW_NUMBER: %v", candidateLabels(rQual))
	}
}

func TestRelationalConcurrentExecutionRaceFree(t *testing.T) {
	snap := relationalFixtureSnapshot(t, false)
	queries := []string{
		`SELECT s.id, l.path FROM sessions s LEFT JOIN locations l ON l.id = s.location_id ORDER BY s.id ASC`,
		`SELECT group, COUNT(*), AVG(in_tokens), MAX_BY(id, in_tokens) FROM sessions GROUP BY group ORDER BY group ASC`,
		`SELECT session_id, content FROM messages QUALIFY ROW_NUMBER() OVER (PARTITION BY session_id ORDER BY timestamp DESC NULLS LAST, seq DESC) = 1`,
		`SELECT h.name, l.path FROM host_summary h LEFT JOIN location_occupancy l ON COALESCE(l.host, 'local') = h.name ORDER BY h.name ASC`,
	}
	compiled := make([]*axql.Query, len(queries))
	for i, raw := range queries {
		q, err := axql.Parse(raw)
		if err != nil {
			t.Fatalf("Parse(%q) failed: %v", raw, err)
		}
		compiled[i] = q
	}

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for iter := range 20 {
				q := compiled[(id+iter)%len(compiled)]
				if _, err := snap.Run(context.Background(), q, axql.RunOptions{}); err != nil {
					t.Errorf("concurrent relational Run failed: %v", err)
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestRelationalAdditionalEdgeCases(t *testing.T) {
	snap := relationalFixtureSnapshot(t, false)

	// 1. Empty right table in INNER JOIN vs LEFT JOIN.
	emptyRightSnap, err := axql.NewSnapshot(axql.SnapshotInput{
		Now: fixedNow(),
		Sessions: []axql.Row{
			{axql.SessionFieldID: "s1", axql.SessionFieldLocationID: "loc:1"},
		},
		Locations: nil,
	})
	if err != nil {
		t.Fatal(err)
	}
	resInnerEmpty, err := axql.Eval(context.Background(), emptyRightSnap, `SELECT s.id, l.path FROM sessions s INNER JOIN locations l ON l.id = s.location_id`, axql.RunOptions{})
	if err != nil || len(resInnerEmpty.Rows) != 0 {
		t.Fatalf("INNER JOIN with empty right = len=%d err=%v", len(resInnerEmpty.Rows), err)
	}
	resLeftEmpty, err := axql.Eval(context.Background(), emptyRightSnap, `SELECT s.id, l.path FROM sessions s LEFT JOIN locations l ON l.id = s.location_id`, axql.RunOptions{})
	if err != nil || len(resLeftEmpty.Rows) != 1 || resLeftEmpty.Rows[0].Values[0] != "s1" || resLeftEmpty.Rows[0].Values[1] != nil || resLeftEmpty.Rows[0].SessionKey != "s1" {
		t.Fatalf("LEFT JOIN with empty right unexpected: rows=%+v err=%v", resLeftEmpty.Rows, err)
	}

	// 2. TypeFloat arithmetic, unary negation, IN, BETWEEN, and ORDER BY.
	resFloatOps, err := axql.Eval(context.Background(), snap, `
		SELECT COALESCE(host, 'local') AS h,
		       AVG(in_tokens) AS avg_tok,
		       -AVG(in_tokens) AS neg_avg,
		       AVG(in_tokens) + 1 AS avg_plus
		FROM sessions
		GROUP BY h
		HAVING AVG(in_tokens) BETWEEN 400 AND 2000 AND AVG(in_tokens) IN (500, 1750)
		ORDER BY AVG(in_tokens) DESC NULLS LAST
	`, axql.RunOptions{})
	if err != nil {
		t.Fatalf("float ops query failed: %v", err)
	}
	if len(resFloatOps.Rows) != 2 ||
		resFloatOps.Rows[0].Values[0] != "local" ||
		resFloatOps.Rows[0].Values[2] != float64(-1750) ||
		resFloatOps.Rows[0].Values[3] != float64(1751) ||
		resFloatOps.Rows[1].Values[0] != "box" ||
		resFloatOps.Rows[1].Values[2] != float64(-500) {
		t.Fatalf("unexpected float ops rows: %+v", resFloatOps.Rows)
	}

	// 3. Timestamp join and DATE(...) GROUP BY.
	resTSJoin, err := axql.Eval(context.Background(), snap, `
		SELECT s.id, m.id
		FROM sessions s
		JOIN messages m ON m.timestamp = s.updated_timestamp AND m.session_id = s.id
		ORDER BY s.id ASC, m.id ASC
	`, axql.RunOptions{})
	if err != nil {
		t.Fatalf("timestamp join failed: %v", err)
	}
	// s1 (-10m) matches msg:s1:2 and msg:s1:3; s2 (-5m) matches msg:s2:2; box/s1 (-20m) matches msg:box-s1:1.
	if len(resTSJoin.Rows) != 4 {
		t.Fatalf("timestamp join got %d rows, want 4: %+v", len(resTSJoin.Rows), resTSJoin.Rows)
	}

	resDateGroup, err := axql.Eval(context.Background(), snap, `
		SELECT DATE(updated_timestamp) AS day, COUNT(*) AS cnt
		FROM sessions
		GROUP BY DATE(updated_timestamp)
		ORDER BY day ASC NULLS LAST
	`, axql.RunOptions{})
	if err != nil {
		t.Fatalf("DATE GROUP BY failed: %v", err)
	}
	// 4 sessions on 2026-12-26, 1 session (box/s4) with NULL timestamp.
	if len(resDateGroup.Rows) != 2 || resDateGroup.Rows[0].Values[1] != int64(4) || resDateGroup.Rows[1].Values[0] != nil || resDateGroup.Rows[1].Values[1] != int64(1) {
		t.Fatalf("unexpected DATE GROUP BY rows: %+v", resDateGroup.Rows)
	}

	// 4. Empty input to window + QUALIFY and QUALIFY filtering all rows.
	resWinEmpty, err := axql.Eval(context.Background(), snap, `
		SELECT session_id, content
		FROM messages
		WHERE FALSE
		QUALIFY ROW_NUMBER() OVER (PARTITION BY session_id ORDER BY seq DESC) = 1
	`, axql.RunOptions{})
	if err != nil || len(resWinEmpty.Rows) != 0 || resWinEmpty.TotalMatched != 0 {
		t.Fatalf("empty window+QUALIFY unexpected: res=%+v err=%v", resWinEmpty, err)
	}

	resQualNone, err := axql.Eval(context.Background(), snap, `
		SELECT session_id, ROW_NUMBER() OVER (PARTITION BY session_id ORDER BY seq DESC) AS rn
		FROM messages
		QUALIFY rn > 99
	`, axql.RunOptions{})
	if err != nil || len(resQualNone.Rows) != 0 || resQualNone.TotalMatched != 0 {
		t.Fatalf("QUALIFY matching none unexpected: res=%+v err=%v", resQualNone, err)
	}

	// 5. Ungrouped column inside QUALIFY on grouped query must be rejected.
	if _, err := axql.Parse(`SELECT session_id, COUNT(*) AS n FROM messages GROUP BY session_id QUALIFY ROW_NUMBER() OVER (ORDER BY n DESC) = 1 AND role = 'user'`); err == nil {
		t.Fatal("expected ERR_UNGROUPED_COLUMN for ungrouped column in QUALIFY")
	} else if aerr, ok := axql.AsError(err); !ok || aerr.Diagnostics[0].Code != "ERR_UNKNOWN_FIELD" {
		t.Fatalf("expected unknown alias inside SQLite window, got %v", err)
	}

	// 6. MinInt64 overflow check for SUM vs exact AVG fallback.
	minSnap, err := axql.NewSnapshot(axql.SnapshotInput{
		Now: fixedNow(),
		Sessions: []axql.Row{
			{axql.SessionFieldID: "m1", axql.SessionFieldInTokens: int64(math.MinInt64)},
			{axql.SessionFieldID: "m2", axql.SessionFieldInTokens: int64(math.MinInt64)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := axql.Eval(context.Background(), minSnap, `SELECT SUM(in_tokens) FROM sessions`, axql.RunOptions{}); err == nil {
		t.Fatal("expected MinInt64 SUM overflow error")
	}
	resMinAvg, err := axql.Eval(context.Background(), minSnap, `SELECT AVG(in_tokens) FROM sessions`, axql.RunOptions{})
	if err != nil || resMinAvg.Rows[0].Values[0] != float64(math.MinInt64) {
		t.Fatalf("MinInt64 AVG failed: res=%+v err=%v", resMinAvg, err)
	}
}

func TestDecimalLiteralsAvgNumericCoalescingAndRejections(t *testing.T) {
	snap := relationalFixtureSnapshot(t, false)

	// 1. Compare HAVING AVG(seq) > 1.5 with >= 1.5.
	// Fixture messages seq averages: s1 -> 2.5, s2 -> 1.5, box/s1 -> 1.0.
	resGt, err := axql.Eval(context.Background(), snap, `
		SELECT session_id, AVG(seq) AS avg_seq
		FROM messages
		GROUP BY session_id
		HAVING AVG(seq) > 1.5
		ORDER BY avg_seq DESC
	`, axql.RunOptions{})
	if err != nil {
		t.Fatalf("HAVING AVG(seq) > 1.5 failed: %v", err)
	}
	if len(resGt.Rows) != 1 || resGt.Rows[0].Values[0] != "s1" || resGt.Rows[0].Values[1] != float64(2.5) {
		t.Fatalf("HAVING AVG(seq) > 1.5 = %+v, want [(s1, 2.5)]", resGt.Rows)
	}

	resGte, err := axql.Eval(context.Background(), snap, `
		SELECT session_id, AVG(seq) AS avg_seq
		FROM messages
		GROUP BY session_id
		HAVING avg_seq >= 1.5
		ORDER BY avg_seq DESC
	`, axql.RunOptions{})
	if err != nil {
		t.Fatalf("HAVING avg_seq >= 1.5 failed: %v", err)
	}
	if len(resGte.Rows) != 2 ||
		resGte.Rows[0].Values[0] != "s1" || resGte.Rows[0].Values[1] != float64(2.5) ||
		resGte.Rows[1].Values[0] != "s2" || resGte.Rows[1].Values[1] != float64(1.5) {
		t.Fatalf("HAVING avg_seq >= 1.5 = %+v, want [(s1, 2.5), (s2, 1.5)]", resGte.Rows)
	}

	// 2. Numeric literals, unary signs, -0.0 normalization, arithmetic, comparisons, IN, BETWEEN, and COALESCE widening.
	resExpr, err := axql.Eval(context.Background(), snap, `
		SELECT
			0.5 + 1.25 AS sum_ff,
			2 + 0.5 AS sum_if,
			2.5 - 1 AS sub_fi,
			-1.5 AS neg_f,
			-0.0 AS neg_zero,
			COALESCE(in_tokens, 0.5) AS coal_int_float,
			COALESCE(NULL, 1.5) AS coal_null_float,
			9007199254740993 = 9007199254740992.0 AS exact_neq,
			9007199254740993 > 9007199254740992.0 AS exact_gt
		FROM sessions
		WHERE id IN ('s1', 's3')
		ORDER BY id ASC
	`, axql.RunOptions{})
	if err != nil {
		t.Fatalf("decimal scalar expressions failed: %v", err)
	}
	if len(resExpr.Rows) != 2 {
		t.Fatalf("got %d rows, want 2", len(resExpr.Rows))
	}
	// s1 has in_tokens=1000 (widened to float64(1000)); s3 has in_tokens=nil (coalesced to 0.5).
	r0 := resExpr.Rows[0].Values
	r1 := resExpr.Rows[1].Values
	if r0[0] != float64(1.75) || r0[1] != float64(2.5) || r0[2] != float64(1.5) || r0[3] != float64(-1.5) ||
		r0[4] != float64(0) || math.Signbit(r0[4].(float64)) ||
		r0[5] != float64(1000) || r0[6] != float64(1.5) ||
		r0[7] != false || r0[8] != true {
		t.Fatalf("unexpected decimal scalar row 0: %#v", r0)
	}
	if r1[5] != float64(0.5) {
		t.Fatalf("expected COALESCE(nil, 0.5) = 0.5, got %#v", r1[5])
	}
	if resExpr.Columns[5].Type != axql.TypeFloat || resExpr.Columns[6].Type != axql.TypeFloat {
		t.Fatalf("expected TypeFloat columns for coalesced float expressions, got %+v", resExpr.Columns)
	}

	// 3. Indexed integer column compared with decimal literals (must NOT miss via raw int64 eqIndex lookup or truncate!).
	for _, tc := range []struct {
		query string
		want  int
	}{
		{`SELECT id FROM messages WHERE seq = 2.0`, 2},               // msg:s1:2, msg:s2:2
		{`SELECT id FROM messages WHERE seq = 1.5`, 0},               // no implicit truncation to 1!
		{`SELECT id FROM messages WHERE seq > 1.5`, 4},               // seq 2,3,4 on s1 + seq 2 on s2
		{`SELECT id FROM messages WHERE seq IN (1, 2.0, 2.5)`, 5},    // seq 1 (3 rows) + seq 2 (2 rows)
		{`SELECT id FROM messages WHERE seq = 1 OR seq = 2.0`, 5},    // OR branch with float
		{`SELECT id FROM messages WHERE seq BETWEEN 1.5 AND 3.5`, 3}, // seq 2,3 on s1 + seq 2 on s2
	} {
		r, err := axql.Eval(context.Background(), snap, tc.query, axql.RunOptions{})
		if err != nil {
			t.Fatalf("%q failed: %v", tc.query, err)
		}
		if len(r.Rows) != tc.want {
			t.Fatalf("%q: got %d rows, want %d", tc.query, len(r.Rows), tc.want)
		}
	}

	// The callback source must preserve decimal comparison against seq.
	scan := scanFixture(t, []axql.Row{{"id": "m1", "session_id": "s", "seq": int64(1)}, {"id": "m2", "session_id": "s", "seq": int64(2)}, {"id": "m3", "session_id": "s", "seq": int64(3)}})
	stRes, err := axql.Eval(t.Context(), scan, "SELECT id, seq FROM messages WHERE seq > 1.5 ORDER BY seq ASC", axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(stRes.Rows) != 2 || stRes.Rows[0].Values[1] != int64(2) || stRes.Rows[1].Values[1] != int64(3) {
		t.Fatalf("ScanMessages seq > 1.5 mismatch: %+v", stRes.Rows)
	}

	// 4. Cross-type int = float equi-join (must match 1000 == 1000.0 and NEVER match 1000 == 1000.5 or (1<<53)+1 == float64(1<<53)).
	resCrossJoin, err := axql.Eval(context.Background(), snap, `
		SELECT a.id, b.id
		FROM sessions a
		JOIN sessions b ON a.in_tokens = b.in_tokens + 0.0
		WHERE a.id = 's1'
	`, axql.RunOptions{})
	if err != nil {
		t.Fatalf("mixed int/float equi-join failed: %v", err)
	}
	if len(resCrossJoin.Rows) != 1 || resCrossJoin.Rows[0].Values[0] != "s1" || resCrossJoin.Rows[0].Values[1] != "s1" {
		t.Fatalf("mixed int/float equi-join = %+v, want [(s1, s1)]", resCrossJoin.Rows)
	}
	resCrossMiss, err := axql.Eval(context.Background(), snap, `
		SELECT a.id, b.id
		FROM sessions a
		JOIN sessions b ON a.in_tokens = b.in_tokens + 0.5
	`, axql.RunOptions{})
	if err != nil || len(resCrossMiss.Rows) != 0 {
		t.Fatalf("fractional offset equi-join must match 0 rows, got len=%d err=%v", len(resCrossMiss.Rows), err)
	}

	// 5. Large finite float64 AVG succeeds via big.Float fallback while SUM overflows cleanly.
	hugeDec := "1" + strings.Repeat("0", 308) + ".0" // 1e308 (finite float64)
	resHugeAvg, err := axql.Eval(context.Background(), snap, fmt.Sprintf(`SELECT AVG(%s) FROM sessions WHERE id IN ('s1', 's2')`, hugeDec), axql.RunOptions{})
	if err != nil {
		t.Fatalf("AVG of two 1e308 literals failed: %v", err)
	}
	if got := resHugeAvg.Rows[0].Values[0].(float64); math.Abs(got-1e308)/1e308 > 1e-12 {
		t.Fatalf("AVG(1e308, 1e308) = %g, want 1e308", got)
	}
	if _, err := axql.Eval(context.Background(), snap, fmt.Sprintf(`SELECT SUM(%s) FROM sessions WHERE id IN ('s1', 's2')`, hugeDec), axql.RunOptions{}); err == nil {
		t.Fatal("expected SUM(1e308, 1e308) float overflow error")
	} else if aerr, ok := axql.AsError(err); !ok || aerr.Diagnostics[0].Kind != axql.DiagRuntime || aerr.Diagnostics[0].Code != "ERR_FLOAT_OVERFLOW" {
		t.Fatalf("expected DiagRuntime ERR_FLOAT_OVERFLOW, got %v", err)
	}

	// 6. Strict semantic/type/syntax rejections: no implicit truncation for dates/durations/LIMIT/OFFSET, no dialect expansion.
	overflowDec := "1" + strings.Repeat("0", 400) + ".0"
	underflowDec := "0." + strings.Repeat("0", 400) + "1"
	rejectCases := []struct {
		name     string
		query    string
		wantKind axql.DiagnosticKind
		wantCode string
	}{
		// Dates and durations MUST reject float semantically (no implicit truncation).
		{"now_sub_float", `SELECT id FROM sessions WHERE updated_timestamp < NOW() - 1.5`, axql.DiagType, "ERR_TYPE_MISMATCH"},
		{"current_dt_sub_float", `SELECT id FROM sessions WHERE updated_timestamp < CURRENT_DATETIME() - 1.5`, axql.DiagType, "ERR_TYPE_MISMATCH"},
		{"ts_add_float", `SELECT updated_timestamp + 0.5 FROM sessions`, axql.DiagType, "ERR_TYPE_MISMATCH"},
		{"ago_float", `SELECT id FROM sessions WHERE updated_timestamp < AGO(1.5)`, axql.DiagType, "ERR_TYPE_MISMATCH"},
		{"date_add_float", `SELECT DATE_ADD(NOW(), 1.5) FROM sessions`, axql.DiagType, "ERR_TYPE_MISMATCH"},
		{"date_sub_float_unit", `SELECT DATE_SUB(NOW(), 1.5, 'hour') FROM sessions`, axql.DiagType, "ERR_TYPE_MISMATCH"},
		{"days_float", `SELECT id FROM sessions WHERE updated_timestamp < NOW() - DAYS(1.5)`, axql.DiagType, "ERR_TYPE_MISMATCH"},
		{"hours_float", `SELECT id FROM sessions WHERE updated_timestamp < NOW() - HOURS(0.5)`, axql.DiagType, "ERR_TYPE_MISMATCH"},
		{"minutes_float", `SELECT id FROM sessions WHERE updated_timestamp < NOW() - MINUTES(2.5)`, axql.DiagType, "ERR_TYPE_MISMATCH"},
		{"seconds_float", `SELECT id FROM sessions WHERE updated_timestamp < NOW() - SECONDS(0.1)`, axql.DiagType, "ERR_TYPE_MISMATCH"},
		{"weeks_float", `SELECT id FROM sessions WHERE updated_timestamp < NOW() - WEEKS(0.5)`, axql.DiagType, "ERR_TYPE_MISMATCH"},
		{"duration_add_float", `SELECT id FROM sessions WHERE updated_timestamp < NOW() - (HOURS(1) + 0.5)`, axql.DiagType, "ERR_TYPE_MISMATCH"},
		// LIMIT / OFFSET MUST reject decimals (no implicit truncation).
		{"limit_float", `SELECT id FROM sessions LIMIT 1.5`, axql.DiagType, "ERR_INVALID_LIMIT"},
		{"limit_float_whole", `SELECT id FROM sessions LIMIT 1.0`, axql.DiagType, "ERR_INVALID_LIMIT"},
		{"offset_float", `SELECT id FROM sessions OFFSET 2.5`, axql.DiagType, "ERR_INVALID_OFFSET"},
		{"limit_neg_float", `SELECT id FROM sessions LIMIT -1.5`, axql.DiagSemantic, "ERR_NEGATIVE_LIMIT"},
		{"update_limit_float", `UPDATE sessions SET location = 'work' ORDER BY created_timestamp ASC LIMIT 1.5`, axql.DiagType, "ERR_INVALID_LIMIT"},
		// Strict typing against non-numeric types.
		{"update_set_float", `UPDATE sessions SET name = 1.5 WHERE id = 's1'`, axql.DiagType, "ERR_SET_TYPE_MISMATCH"},
		{"create_location_float", `CREATE LOCATION 1.5`, axql.DiagType, "ERR_TYPE_MISMATCH"},
		// Invalid numeric forms (no scientific notation, leading/trailing dot, double dot, underscores, hex, overflow/underflow).
		{"sci_notation_int", `SELECT 1e5 FROM sessions`, axql.DiagSyntax, "ERR_INVALID_NUMBER"},
		{"sci_notation_float", `SELECT 1.5e2 FROM sessions`, axql.DiagSyntax, "ERR_INVALID_NUMBER"},
		{"sci_notation_neg", `SELECT 1.5E-2 FROM sessions`, axql.DiagSyntax, "ERR_INVALID_NUMBER"},
		{"trailing_dot", `SELECT 1. FROM sessions`, axql.DiagSyntax, "ERR_INVALID_NUMBER"},
		{"double_dot", `SELECT 1.2.3 FROM sessions`, axql.DiagSyntax, "ERR_INVALID_NUMBER"},
		{"underscore_num", `SELECT 1_000.5 FROM sessions`, axql.DiagSyntax, "ERR_INVALID_NUMBER"},
		{"hex_num", `SELECT 0x10 FROM sessions`, axql.DiagSyntax, "ERR_INVALID_NUMBER"},
		{"suffix_letter", `SELECT 1.5f FROM sessions`, axql.DiagSyntax, "ERR_INVALID_NUMBER"},
		{"float_overflow_literal", fmt.Sprintf(`SELECT %s FROM sessions`, overflowDec), axql.DiagLimit, "ERR_FLOAT_OVERFLOW"},
		{"float_underflow_literal", fmt.Sprintf(`SELECT %s FROM sessions`, underflowDec), axql.DiagLimit, "ERR_FLOAT_OVERFLOW"},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := axql.Parse(tc.query)
			if err == nil {
				t.Fatalf("Parse(%q) succeeded, want (%s, %s)", tc.query, tc.wantKind, tc.wantCode)
			}
			aerr, ok := axql.AsError(err)
			if !ok || len(aerr.Diagnostics) == 0 {
				t.Fatalf("expected *axql.Error, got %T: %v", err, err)
			}
			d := aerr.Diagnostics[0]
			if d.Kind != tc.wantKind || d.Code != tc.wantCode {
				t.Fatalf("%q: got (%s, %s: %s), want (%s, %s)", tc.query, d.Kind, d.Code, d.Message, tc.wantKind, tc.wantCode)
			}
		})
	}
}

type cancelAfterChecksCtx struct {
	context.Context
	checks atomic.Int64
	limit  int64 // returns context.Canceled once checks > limit
}

func (c *cancelAfterChecksCtx) Err() error {
	if c.checks.Add(1) > c.limit {
		return context.Canceled
	}
	return nil
}

func TestGroupBySortBudgetingAndNoRedundantSort(t *testing.T) {
	now := fixedNow()
	const n = 64
	rowsA := make([]axql.Row, n)
	for i := range n {
		rowsA[i] = axql.Row{

			axql.SessionFieldID:      fmt.Sprintf("s-%02d", i),
			axql.SessionFieldHarness: "codex",
		}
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

	// 1. Unordered GROUP BY remains deterministic across reversed snapshots.
	qUnordered, err := axql.Parse(`SELECT id, COUNT(*) FROM sessions GROUP BY id`)
	if err != nil {
		t.Fatal(err)
	}
	resA, err := snapA.Run(context.Background(), qUnordered, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	resB, err := snapB.Run(context.Background(), qUnordered, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(resA.Rows) != n || len(resB.Rows) != n {
		t.Fatalf("expected %d groups, got %d/%d", n, len(resA.Rows), len(resB.Rows))
	}
	for i := range n {
		wantID := fmt.Sprintf("s-%02d", i)
		if resA.Rows[i].Values[0] != wantID || resB.Rows[i].Values[0] != wantID {
			t.Fatalf("unordered group[%d] = %v / %v, want %q", i, resA.Rows[i].Values[0], resB.Rows[i].Values[0], wantID)
		}
	}

	// 2. Implicit GROUP BY sort work is charged against MaxWorkUnits.
	// Pre-sort work: 64 scan + 64 group + 64 finalize = 192; implicit sort adds 64*7 = 448.
	if _, err := snapA.Run(context.Background(), qUnordered, axql.RunOptions{MaxWorkUnits: 250}); err == nil {
		t.Fatal("expected unordered GROUP BY implicit sort to exceed MaxWorkUnits=250")
	} else if aerr, ok := axql.AsError(err); !ok || aerr.Diagnostics[0].Kind != axql.DiagLimit || aerr.Diagnostics[0].Code != "ERR_WORK_BUDGET_EXCEEDED" {
		t.Fatalf("expected DiagLimit ERR_WORK_BUDGET_EXCEEDED, got %v", err)
	}

	// Filtering groups down to 1 in HAVING avoids implicit sort work completely.
	resFiltered, err := axql.Eval(context.Background(), snapA, `SELECT id, COUNT(*) FROM sessions GROUP BY id HAVING id = 's-00'`, axql.RunOptions{MaxWorkUnits: 300})
	if err != nil {
		t.Fatalf("HAVING-filtered single group should not pay implicit sort cost: %v", err)
	}
	if len(resFiltered.Rows) != 1 || resFiltered.Rows[0].Values[0] != "s-00" {
		t.Fatalf("unexpected HAVING-filtered row: %+v", resFiltered.Rows)
	}

	// 3. Explicit ORDER BY does NOT pay for a redundant pre-sort inside executeGroupBy.
	// One sort total work: 64 scan + 64 group + 64 finalize + 64 order eval + 448 sort + 64 proj = 768.
	// Two sorts would require 768 + 448 = 1216 > 850.
	qOrdered, err := axql.Parse(`SELECT id, COUNT(*) AS n FROM sessions GROUP BY id ORDER BY n DESC`)
	if err != nil {
		t.Fatal(err)
	}
	ordA, err := snapA.Run(context.Background(), qOrdered, axql.RunOptions{MaxWorkUnits: 850})
	if err != nil {
		t.Fatalf("explicit ORDER BY GROUP BY should fit single-sort work budget: %v", err)
	}
	ordB, err := snapB.Run(context.Background(), qOrdered, axql.RunOptions{MaxWorkUnits: 850})
	if err != nil {
		t.Fatalf("explicit ORDER BY GROUP BY (reversed) failed: %v", err)
	}
	for i := range n {
		wantID := fmt.Sprintf("s-%02d", i)
		if ordA.Rows[i].Values[0] != wantID || ordB.Rows[i].Values[0] != wantID {
			t.Fatalf("ordered group tie-break[%d] = %v / %v, want %q", i, ordA.Rows[i].Values[0], ordB.Rows[i].Values[0], wantID)
		}
	}
}

func TestJoinSourceKeysNoFullTableScanAndDuplicateStability(t *testing.T) {
	now := fixedNow()

	// 1. Large snapshot with unique keys: indexed join on empty page (LIMIT 0) and 1-row page
	// must NOT allocate or scan full tables during projection.
	const bigN = 2000
	bigSess := make([]axql.Row, bigN)
	bigLoc := make([]axql.Row, bigN)
	for i := range bigN {
		id := fmt.Sprintf("s-%04d", i)
		lk := fmt.Sprintf("loc-%04d", i)
		bigSess[i] = axql.Row{

			axql.SessionFieldID:         id,
			axql.SessionFieldLocationID: lk,
		}
		bigLoc[i] = axql.Row{
			axql.LocationFieldID:   lk,
			axql.LocationFieldPath: "work / " + id,
			axql.LocationFieldKind: axql.LocationKindConcrete,
		}
	}
	bigSnap, err := axql.NewSnapshot(axql.SnapshotInput{Now: now, Sessions: bigSess, Locations: bigLoc})
	if err != nil {
		t.Fatal(err)
	}
	// Tight memory budget (1024 bytes): would fail if projection allocated a 2000-entry duplicate map.
	resOne, err := axql.Eval(context.Background(), bigSnap, `
		SELECT s.id, l.path
		FROM sessions s
		JOIN locations l ON l.id = s.location_id
		WHERE s.id = 's-0042'
	`, axql.RunOptions{MaxMemoryBytes: 1024})
	if err != nil {
		t.Fatalf("indexed 1-row join failed under tight projection memory budget: %v", err)
	}
	if len(resOne.Rows) != 1 || resOne.Rows[0].Values[0] != "s-0042" || !strings.HasPrefix(resOne.Rows[0].SourceKey, "join:") {
		t.Fatalf("unexpected 1-row join result: %+v", resOne.Rows)
	}
	// Empty left side avoids right-side join work and projection completely.
	resZero, err := axql.Eval(context.Background(), bigSnap, `
		SELECT s.id, l.path
		FROM sessions s
		JOIN locations l ON l.id = s.location_id
		WHERE s.id = 'missing'
	`, axql.RunOptions{MaxWorkUnits: 16, MaxMemoryBytes: 256})
	if err != nil || len(resZero.Rows) != 0 {
		t.Fatalf("empty-left join should avoid right-side scan/projection: rows=%d err=%v", len(resZero.Rows), err)
	}
	// LIMIT 0 empty page succeeds with tight memory.
	resLimZero, err := axql.Eval(context.Background(), bigSnap, `
		SELECT s.id, l.path
		FROM sessions s
		JOIN locations l ON l.id = s.location_id
		WHERE s.id = 's-0042'
		LIMIT 0
	`, axql.RunOptions{MaxMemoryBytes: 1024})
	if err != nil || len(resLimZero.Rows) != 0 || resLimZero.TotalMatched != 1 {
		t.Fatalf("LIMIT 0 join unexpected: res=%+v err=%v", resLimZero, err)
	}

	// 2. Mixed table containing unique keys, duplicate keys, AND empty keys:
	// - Unique keys keep stable join SourceKeys across reordered snapshots.
	// - Duplicate and empty keys still get distinct join SourceKeys.
	mixedA := []axql.Row{
		{axql.SessionFieldID: "u1", axql.SessionFieldHarness: "unique"},
		{axql.SessionFieldID: "u2", axql.SessionFieldHarness: "unique"},
		{axql.SessionFieldID: "dup", axql.SessionFieldHarness: "dupgrp"},
		{axql.SessionFieldID: "dup", axql.SessionFieldHarness: "dupgrp"},
		{axql.SessionFieldID: "", axql.SessionFieldHarness: "emptygrp"},
		{axql.SessionFieldID: "", axql.SessionFieldHarness: "emptygrp"},
	}
	mixedB := slices.Clone(mixedA)
	slices.Reverse(mixedB)

	snapMixedA, err := axql.NewSnapshot(axql.SnapshotInput{Now: now, Sessions: mixedA})
	if err != nil {
		t.Fatal(err)
	}
	snapMixedB, err := axql.NewSnapshot(axql.SnapshotInput{Now: now, Sessions: mixedB})
	if err != nil {
		t.Fatal(err)
	}

	qUnique, err := axql.Parse(`SELECT a.id, b.id FROM sessions a JOIN sessions b ON a.harness = b.harness WHERE a.harness = 'unique' ORDER BY a.id ASC, b.id ASC`)
	if err != nil {
		t.Fatal(err)
	}
	uResA, err := snapMixedA.Run(context.Background(), qUnique, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	uResB, err := snapMixedB.Run(context.Background(), qUnique, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(uResA.Rows) != 4 || len(uResB.Rows) != 4 {
		t.Fatalf("expected 4 unique pairs, got %d/%d", len(uResA.Rows), len(uResB.Rows))
	}
	for i := range 4 {
		if uResA.Rows[i].SourceKey != uResB.Rows[i].SourceKey {
			t.Fatalf("unique join row[%d] SourceKey drifted across row reorder despite duplicate rows in table: %q vs %q", i, uResA.Rows[i].SourceKey, uResB.Rows[i].SourceKey)
		}
	}

	for _, grp := range []string{"dupgrp", "emptygrp"} {
		res, err := axql.Eval(context.Background(), snapMixedA, fmt.Sprintf(`SELECT a.id, b.id FROM sessions a JOIN sessions b ON a.harness = b.harness WHERE a.harness = '%s'`, grp), axql.RunOptions{})
		if err != nil {
			t.Fatalf("self-join %s failed: %v", grp, err)
		}
		if len(res.Rows) != 4 {
			t.Fatalf("self-join %s rows = %d, want 4", grp, len(res.Rows))
		}
		seen := make(map[string]bool, 4)
		for _, r := range res.Rows {
			if !strings.HasPrefix(r.SourceKey, "join:") || seen[r.SourceKey] {
				t.Fatalf("self-join %s produced non-unique SourceKey %q", grp, r.SourceKey)
			}
			seen[r.SourceKey] = true
		}
	}
}

func TestChargeBeforeAllocationAndPostSortCancellation(t *testing.T) {
	now := fixedNow()
	const n = 100
	rows := make([]axql.Row, n)
	for i := range n {
		rows[i] = axql.Row{

			axql.SessionFieldID:       fmt.Sprintf("s-%03d", i),
			axql.SessionFieldHarness:  "codex",
			axql.SessionFieldInTokens: int64(n - i),
		}
	}
	snap, err := axql.NewSnapshot(axql.SnapshotInput{Now: now, Sessions: rows})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Memory budgets fail cleanly BEFORE substantial allocations at each stage.
	memCases := []struct {
		name     string
		query    string
		maxBytes int
	}{
		{"scan_base", `SELECT id, ROW_NUMBER() OVER (ORDER BY id) FROM sessions`, 200},                    // < 100*4=400
		{"active_idx", `SELECT id, ROW_NUMBER() OVER (ORDER BY id) FROM sessions`, 600},                   // >= 400, < 400+800
		{"window_winvals", `SELECT id, ROW_NUMBER() OVER (ORDER BY id) FROM sessions`, 2000},              // >= 1200, < 1200+4000
		{"window_all_part", `SELECT id, ROW_NUMBER() OVER (ORDER BY id) FROM sessions`, 5500},             // >= 5200, < 5200+800
		{"window_sort_buf", `SELECT id, ROW_NUMBER() OVER (ORDER BY id) FROM sessions`, 7000},             // >= 6000, < 6000+3200
		{"order_sort_buf", `SELECT id, COUNT(*) AS c FROM sessions GROUP BY id ORDER BY c DESC`, 18000},   // passes group (~17200), fails before sort items/keyBuf (+3200)
		{"projection_outrows", `SELECT id, harness, ROW_NUMBER() OVER (ORDER BY id) FROM sessions`, 9600}, // passes window (~9200), fails before outRows (+9600)
	}
	for _, tc := range memCases {
		t.Run("mem_"+tc.name, func(t *testing.T) {
			_, err := axql.Eval(context.Background(), snap, tc.query, axql.RunOptions{MaxMemoryBytes: tc.maxBytes})
			if err == nil {
				t.Fatalf("expected ERR_MEMORY_BUDGET_EXCEEDED for %s (maxBytes=%d)", tc.name, tc.maxBytes)
			}
			aerr, ok := axql.AsError(err)
			if !ok || aerr.Diagnostics[0].Kind != axql.DiagLimit || aerr.Diagnostics[0].Code != "ERR_MEMORY_BUDGET_EXCEEDED" {
				t.Fatalf("got %v, want DiagLimit ERR_MEMORY_BUDGET_EXCEEDED", err)
			}
		})
	}

	// 2. Cancellation checked after sort even when final result page is empty (LIMIT 0 / QUALIFY 0 rows).
	cancelQueries := []struct {
		name  string
		query string
	}{
		{"single_table_order_limit0", `SELECT id FROM sessions ORDER BY id ASC LIMIT 0`},
		{"group_by_implicit_limit0", `SELECT id, COUNT(*) FROM sessions GROUP BY id LIMIT 0`},
		{"group_by_ordered_limit0", `SELECT id, COUNT(*) AS c FROM sessions GROUP BY id ORDER BY c DESC LIMIT 0`},
		{"window_qualify_empty", `SELECT id, ROW_NUMBER() OVER (ORDER BY id) AS rn FROM sessions QUALIFY rn > 9999`},
	}
	for _, tc := range cancelQueries {
		t.Run("cancel_"+tc.name, func(t *testing.T) {
			q, err := axql.Parse(tc.query)
			if err != nil {
				t.Fatal(err)
			}
			probeCtx := &cancelAfterChecksCtx{Context: context.Background(), limit: math.MaxInt64}
			res, err := snap.Run(probeCtx, q, axql.RunOptions{})
			if err != nil {
				t.Fatalf("un-canceled run failed: %v", err)
			}
			if len(res.Rows) != 0 {
				t.Fatalf("expected empty result for %s, got %d rows", tc.name, len(res.Rows))
			}
			totalChecks := probeCtx.checks.Load()
			if totalChecks < 2 {
				t.Fatalf("expected >= 2 cancellation checks (including post-sort/final guard) for %s, got %d", tc.name, totalChecks)
			}

			// Cancel on the very last Err() check (after sort, before returning empty Result).
			cancelCtx := &cancelAfterChecksCtx{Context: context.Background(), limit: totalChecks - 1}
			_, err = snap.Run(cancelCtx, q, axql.RunOptions{})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("%s: expected context.Canceled on final post-sort check (limit=%d), got %v", tc.name, totalChecks-1, err)
			}
			aerr, ok := axql.AsError(err)
			if !ok || aerr.Diagnostics[0].Kind != axql.DiagRuntime || aerr.Diagnostics[0].Code != "ERR_CANCELED" {
				t.Fatalf("%s: expected DiagRuntime ERR_CANCELED, got %v", tc.name, err)
			}
		})
	}
}

func TestIntegerAvgOrderIndependenceAndMixedNumericPrecision(t *testing.T) {
	now := fixedNow()

	// Positive multiset summing to (1<<53)+3 = 9007199254740995 (count=3):
	// - Order A: [MaxInt64, 1, c] overflows int64 on step 1 -> uses bigSum.
	// - Order B: [c, 1, MaxInt64] stays within int64 -> bigSum is nil, intSum = (1<<53)+3 > 2^53.
	// Both MUST round once via exact rational division to 3002399751580331.5 (not 3002399751580332.0).
	posTargetSum := int64(1<<53) + 3
	posC := posTargetSum - math.MaxInt64 - 1 // -9214364837600034813
	posWant := 3002399751580331.5

	// Negative mirror summing to -((1<<53)+3) = -9007199254740995 (count=3):
	// - Order A: [MinInt64, -1, c] underflows int64 on step 1 -> uses bigSum.
	// - Order B: [c, -1, MinInt64] stays within int64 -> bigSum is nil, intSum = -((1<<53)+3) < -2^53.
	negTargetSum := -(int64(1<<53) + 3)
	negC := negTargetSum - math.MinInt64 + 1 // 9214364837600034814
	negWant := -3002399751580331.5

	runAvg := func(vals []int64) float64 {
		t.Helper()
		rows := make([]axql.Row, len(vals))
		for i, v := range vals {
			rows[i] = axql.Row{

				axql.SessionFieldID:       fmt.Sprintf("s-%d", i),
				axql.SessionFieldInTokens: v,
			}
		}
		snap, err := axql.NewSnapshot(axql.SnapshotInput{Now: now, Sessions: rows})
		if err != nil {
			t.Fatal(err)
		}
		res, err := axql.Eval(context.Background(), snap, `SELECT AVG(in_tokens) FROM sessions`, axql.RunOptions{})
		if err != nil {
			t.Fatalf("AVG(%v) failed: %v", vals, err)
		}
		return res.Rows[0].Values[0].(float64)
	}

	for _, tc := range []struct {
		name  string
		order [][]int64
		want  float64
	}{
		{
			name: "positive_above_2_53",
			order: [][]int64{
				{math.MaxInt64, 1, posC}, // intermediate overflow -> bigSum
				{posC, 1, math.MaxInt64}, // no overflow -> intSum > 2^53
				{1, posC, math.MaxInt64},
				{math.MaxInt64, posC, 1},
			},
			want: posWant,
		},
		{
			name: "negative_below_neg_2_53",
			order: [][]int64{
				{math.MinInt64, -1, negC}, // intermediate underflow -> bigSum
				{negC, -1, math.MinInt64}, // no overflow -> intSum < -2^53
				{-1, negC, math.MinInt64},
				{math.MinInt64, negC, -1},
			},
			want: negWant,
		},
		{
			name: "exact_2_53_boundary",
			order: [][]int64{
				{int64(1 << 53), 0, 0},
				{0, int64(1 << 53), 0},
			},
			want: float64(int64(1<<53)) / 3.0,
		},
		{
			name: "overflow_canceling_back_inside_exact_range",
			order: [][]int64{
				{math.MaxInt64, 1, -math.MaxInt64}, // intermediate overflow -> bigSum = 1
				{-math.MaxInt64, 1, math.MaxInt64}, // no overflow -> intSum = 1
			},
			want: 1.0 / 3.0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var firstBits uint64
			for i, perm := range tc.order {
				got := runAvg(perm)
				bits := math.Float64bits(got)
				if got != tc.want {
					t.Fatalf("perm[%d] %v: AVG = %.17g (bits=%x), want %.17g (bits=%x)", i, perm, got, bits, tc.want, math.Float64bits(tc.want))
				}
				if i == 0 {
					firstBits = bits
				} else if bits != firstBits {
					t.Fatalf("perm[%d] %v: bit mismatch %x != %x", i, perm, bits, firstBits)
				}
			}
		})
	}

	// Verify mixed int64/float64 comparison precision around 2^53 ± 1, MaxInt64, and MinInt64
	// across WHERE (=, >, <, IN, BETWEEN) and mixed equi-JOIN ON.
	precRows := []axql.Row{
		{axql.SessionFieldID: "exact_2_53", axql.SessionFieldInTokens: int64(1 << 53)},
		{axql.SessionFieldID: "plus1_2_53", axql.SessionFieldInTokens: int64(1<<53) + 1},
		{axql.SessionFieldID: "max_i64", axql.SessionFieldInTokens: int64(math.MaxInt64)},
		{axql.SessionFieldID: "min_i64", axql.SessionFieldInTokens: int64(math.MinInt64)},
	}
	precSnap, err := axql.NewSnapshot(axql.SnapshotInput{Now: now, Sessions: precRows})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		query   string
		wantIDs []string
	}{
		{`SELECT id FROM sessions WHERE in_tokens = 9007199254740992.0`, []string{"exact_2_53"}},
		{`SELECT id FROM sessions WHERE in_tokens > 9007199254740992.0 ORDER BY id ASC`, []string{"max_i64", "plus1_2_53"}},
		{`SELECT id FROM sessions WHERE in_tokens IN (9007199254740992.0, -9223372036854775808.0) ORDER BY id ASC`, []string{"exact_2_53", "min_i64"}},
		{`SELECT id FROM sessions WHERE in_tokens BETWEEN 9007199254740992.0 AND 9223372036854775808.0 ORDER BY id ASC`, []string{"exact_2_53", "max_i64", "plus1_2_53"}},
		{`SELECT id FROM sessions WHERE in_tokens = 9223372036854775808.0`, nil},
		// Mixed int = float equi-join: (1<<53)+1 must NOT falsely match float64(1<<53) (which rounds to 1<<53)!
		{`SELECT a.id FROM sessions a JOIN sessions b ON a.in_tokens = b.in_tokens + 0.0 WHERE b.id = 'exact_2_53'`, []string{"exact_2_53"}},
		// MaxInt64 + 0.0 rounds to 2^63 (9223372036854775808.0), which is strictly > MaxInt64 -> 0 join matches!
		{`SELECT a.id FROM sessions a JOIN sessions b ON a.in_tokens = b.in_tokens + 0.0 WHERE b.id = 'max_i64'`, nil},
		// MinInt64 + 0.0 is exact -2^63 -> matches min_i64!
		{`SELECT a.id FROM sessions a JOIN sessions b ON a.in_tokens = b.in_tokens + 0.0 WHERE b.id = 'min_i64'`, []string{"min_i64"}},
	} {
		res, err := axql.Eval(context.Background(), precSnap, tc.query, axql.RunOptions{})
		if err != nil {
			t.Fatalf("%q failed: %v", tc.query, err)
		}
		var got []string
		for _, r := range res.Rows {
			got = append(got, r.Values[0].(string))
		}
		if !slices.Equal(got, tc.wantIDs) {
			t.Fatalf("%q: got %v, want %v", tc.query, got, tc.wantIDs)
		}
	}

	// Same mixed int64/float64 precision checks on indexed messages.seq across
	// WHERE (=, IN, OR), MessageStream, and indexed-right JOIN ON.
	msgRows := []axql.Row{
		{axql.MessageFieldID: "m_exact", axql.MessageFieldSessionID: "s1", axql.MessageFieldSeq: int64(1 << 53), axql.MessageFieldRole: "user", axql.MessageFieldContent: "a", axql.MessageFieldOrigin: "human"},
		{axql.MessageFieldID: "m_plus1", axql.MessageFieldSessionID: "s1", axql.MessageFieldSeq: int64(1<<53) + 1, axql.MessageFieldRole: "user", axql.MessageFieldContent: "b", axql.MessageFieldOrigin: "human"},
		{axql.MessageFieldID: "m_max", axql.MessageFieldSessionID: "s1", axql.MessageFieldSeq: int64(math.MaxInt64), axql.MessageFieldRole: "user", axql.MessageFieldContent: "c", axql.MessageFieldOrigin: "human"},
		{axql.MessageFieldID: "m_min", axql.MessageFieldSessionID: "s1", axql.MessageFieldSeq: int64(math.MinInt64), axql.MessageFieldRole: "user", axql.MessageFieldContent: "d", axql.MessageFieldOrigin: "human"},
	}
	msgSnap, err := axql.NewSnapshot(axql.SnapshotInput{Now: now, Messages: msgRows})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		query    string
		wantKeys []string
	}{
		{`SELECT id FROM messages WHERE seq = 9007199254740992.0`, []string{"m_exact"}},
		{`SELECT id FROM messages WHERE seq IN (9007199254740992.0, -9223372036854775808.0) ORDER BY id ASC`, []string{"m_exact", "m_min"}},
		{`SELECT id FROM messages WHERE seq = 9007199254740992.0 OR seq = 9223372036854775808.0`, []string{"m_exact"}},
		{`SELECT b.id FROM messages a JOIN messages b ON a.seq + 0.0 = b.seq WHERE a.id = 'm_exact'`, []string{"m_exact"}},
		{`SELECT b.id FROM messages a JOIN messages b ON a.seq + 0.0 = b.seq WHERE a.id = 'm_max'`, nil},
		{`SELECT b.id FROM messages a JOIN messages b ON a.seq + 0.0 = b.seq WHERE a.id = 'm_min'`, []string{"m_min"}},
	} {
		res, err := axql.Eval(context.Background(), msgSnap, tc.query, axql.RunOptions{})
		if err != nil {
			t.Fatalf("%q failed: %v", tc.query, err)
		}
		var got []string
		for _, r := range res.Rows {
			got = append(got, r.Values[0].(string))
		}
		if !slices.Equal(got, tc.wantKeys) {
			t.Fatalf("%q: got %v, want %v", tc.query, got, tc.wantKeys)
		}
	}

	qStream, err := axql.Parse(`SELECT id FROM messages WHERE seq = 9007199254740992.0`)
	if err != nil {
		t.Fatal(err)
	}
	sRes, err := scanFixture(t, msgRows).Run(t.Context(), qStream, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(sRes.Rows) != 1 || sRes.Rows[0].Values[0] != "m_exact" {
		t.Fatalf("MessageStream boundary match got %+v, want [m_exact]", sRes.Rows)
	}
}

func TestComputedStringMemoryBudget(t *testing.T) {
	now := fixedNow()
	bigUpper := strings.Repeat("A", 64<<10) // 64 KiB uppercase
	bigPadded := strings.Repeat(" ", 64<<10) + "A"

	// 1. Exact repro: 128-message self-join with one 64 KiB uppercase message under 1 MiB budget.
	const fanout = 128
	selfMsgs := make([]axql.Row, fanout)
	for i := range fanout {
		content := "small"
		if i == 0 {
			content = bigUpper
		}
		selfMsgs[i] = axql.Row{
			axql.MessageFieldID: fmt.Sprintf("m-%03d", i+1),

			axql.MessageFieldSessionID: "s1",
			axql.MessageFieldSeq:       int64(i + 1),
			axql.MessageFieldRole:      "user",
			axql.MessageFieldContent:   content,
			axql.MessageFieldOrigin:    "human",
		}
	}
	selfSnap, err := axql.NewSnapshot(axql.SnapshotInput{Now: now, Messages: selfMsgs})
	if err != nil {
		t.Fatal(err)
	}

	assertMemExceeded := func(t *testing.T, snap *axql.Snapshot, query string, maxBytes int) {
		t.Helper()
		_, err := axql.Eval(context.Background(), snap, query, axql.RunOptions{MaxMemoryBytes: maxBytes})
		if err == nil {
			t.Fatalf("expected ERR_MEMORY_BUDGET_EXCEEDED for %q (maxBytes=%d)", query, maxBytes)
		}
		aerr, ok := axql.AsError(err)
		if !ok || aerr.Diagnostics[0].Kind != axql.DiagLimit || aerr.Diagnostics[0].Code != "ERR_MEMORY_BUDGET_EXCEEDED" {
			t.Fatalf("query %q: got %v, want DiagLimit ERR_MEMORY_BUDGET_EXCEEDED", query, err)
		}
	}

	const oneMiB = 1 << 20
	// Verify Codex repro #1 fails early (~15 rows = ~1 MiB), not after allocating 128 copies (~8 MiB).
	t.Run("join_order_by_lower_limit1_stops_early", func(t *testing.T) {
		q, err := axql.Parse(`SELECT b.seq FROM messages a
			JOIN messages b ON a.session_id = b.session_id
			WHERE a.seq = 1
			ORDER BY LOWER(a.content) LIMIT 1`)
		if err != nil {
			t.Fatal(err)
		}
		probe := &cancelAfterChecksCtx{Context: context.Background(), limit: math.MaxInt64}
		_, err = selfSnap.Run(probe, q, axql.RunOptions{MaxMemoryBytes: oneMiB})
		if err == nil {
			t.Fatal("expected ERR_MEMORY_BUDGET_EXCEEDED")
		}
		aerr, ok := axql.AsError(err)
		if !ok || aerr.Diagnostics[0].Kind != axql.DiagLimit || aerr.Diagnostics[0].Code != "ERR_MEMORY_BUDGET_EXCEEDED" {
			t.Fatalf("got %v, want DiagLimit ERR_MEMORY_BUDGET_EXCEEDED", err)
		}
		if checks := probe.checks.Load(); checks > 25 {
			t.Fatalf("expected early stop near 1 MiB (~16 checks), got %d checks", checks)
		}
	})

	for _, tc := range []struct {
		name  string
		query string
	}{
		{
			name: "join_order_by_lower_limit1",
			query: `SELECT b.seq FROM messages a
				JOIN messages b ON a.session_id = b.session_id
				WHERE a.seq = 1
				ORDER BY LOWER(a.content) LIMIT 1`,
		},
		{
			name: "join_order_by_coalesce_upper",
			query: `SELECT b.seq FROM messages a
				JOIN messages b ON a.session_id = b.session_id
				WHERE a.seq = 1
				ORDER BY COALESCE(NULL, UPPER(a.content)) LIMIT 1`,
		},
		{
			name: "join_window_order_by_lower",
			query: `SELECT b.seq, ROW_NUMBER() OVER (ORDER BY LOWER(a.content)) AS rn
				FROM messages a
				JOIN messages b ON a.session_id = b.session_id
				WHERE a.seq = 1
				LIMIT 1`,
		},
		{
			name: "join_project_lower_all_rows",
			query: `SELECT LOWER(a.content) FROM messages a
				JOIN messages b ON a.session_id = b.session_id
				WHERE a.seq = 1`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertMemExceeded(t, selfSnap, tc.query, oneMiB)
		})
	}

	// TRIM(LOWER(...)) pins the 64 KiB backing buffer allocated by LOWER even though
	// the trimmed string length is 1 byte; sorting 128 copies must exceed 1 MiB.
	paddedMsgs := slices.Clone(selfMsgs)
	paddedMsgs[0] = axql.Row{
		axql.MessageFieldID: "m-001",

		axql.MessageFieldSessionID: "s1",
		axql.MessageFieldSeq:       int64(1),
		axql.MessageFieldRole:      "user",
		axql.MessageFieldContent:   bigPadded,
		axql.MessageFieldOrigin:    "human",
	}
	paddedSnap, err := axql.NewSnapshot(axql.SnapshotInput{Now: now, Messages: paddedMsgs})
	if err != nil {
		t.Fatal(err)
	}
	t.Run("trim_of_lower_retains_backing", func(t *testing.T) {
		assertMemExceeded(t, paddedSnap, `SELECT b.seq FROM messages a
			JOIN messages b ON a.session_id = b.session_id
			WHERE a.seq = 1
			ORDER BY TRIM(LOWER(a.content)) LIMIT 1`, oneMiB)
	})

	// Bounded retention cases that SHOULD succeed under 1 MiB:
	// - Projecting only 2 rows with LIMIT 2 (128 KiB retained)
	// - Ephemeral WHERE LOWER(a.content) = 'nope' (not retained across rows)
	// - Single-group MIN(LOWER(a.content)) (1 string retained)
	// - Single-partition PARTITION BY LOWER(a.content) (1 distinct partition key retained)
	for _, tc := range []struct {
		name     string
		query    string
		wantRows int
	}{
		{
			name: "project_limit_2_within_budget",
			query: `SELECT LOWER(a.content) FROM messages a
				JOIN messages b ON a.session_id = b.session_id
				WHERE a.seq = 1
				LIMIT 2`,
			wantRows: 2,
		},
		{
			name: "ephemeral_where_lower_within_budget",
			query: `SELECT b.seq FROM messages a
				JOIN messages b ON a.session_id = b.session_id
				WHERE a.seq = 1 AND LOWER(a.content) = 'nope'`,
			wantRows: 0,
		},
		{
			name: "single_group_min_lower_within_budget",
			query: `SELECT MIN(LOWER(a.content)) FROM messages a
				JOIN messages b ON a.session_id = b.session_id
				WHERE a.seq = 1`,
			wantRows: 1,
		},
		{
			name: "single_partition_lower_within_budget",
			query: `SELECT b.seq, ROW_NUMBER() OVER (PARTITION BY LOWER(a.content) ORDER BY b.seq) AS rn
				FROM messages a
				JOIN messages b ON a.session_id = b.session_id
				WHERE a.seq = 1
				LIMIT 2`,
			wantRows: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := axql.Eval(context.Background(), selfSnap, tc.query, axql.RunOptions{MaxMemoryBytes: oneMiB})
			if err != nil {
				t.Fatalf("query %q unexpectedly failed under 1 MiB budget: %v", tc.query, err)
			}
			if len(res.Rows) != tc.wantRows {
				t.Fatalf("query %q rows = %d, want %d", tc.query, len(res.Rows), tc.wantRows)
			}
		})
	}

	// 2. Distinct 64 KiB computed strings across grouping, aggregates, window partitions,
	// hash join build keys, and simple single-table sort/projection.
	const distinctN = 24
	distinctMsgs := make([]axql.Row, distinctN)
	for i := range distinctN {
		distinctMsgs[i] = axql.Row{
			axql.MessageFieldID: fmt.Sprintf("d-%03d", i+1),

			axql.MessageFieldSessionID: fmt.Sprintf("s-%03d", i+1),
			axql.MessageFieldSeq:       int64(i + 1),
			axql.MessageFieldRole:      "user",
			axql.MessageFieldContent:   fmt.Sprintf("%03d-%s", i, bigUpper),
			axql.MessageFieldOrigin:    "human",
		}
	}
	distinctSnap, err := axql.NewSnapshot(axql.SnapshotInput{Now: now, Messages: distinctMsgs})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		query string
	}{
		{"group_by_single_lower", `SELECT LOWER(content), COUNT(*) FROM messages GROUP BY LOWER(content)`},
		{"group_by_multi_lower", `SELECT LOWER(content), seq, COUNT(*) FROM messages GROUP BY LOWER(content), seq`},
		{"count_distinct_lower", `SELECT COUNT(DISTINCT LOWER(content)) FROM messages`},
		{"min_lower_per_group", `SELECT session_id, MIN(LOWER(content)) FROM messages GROUP BY session_id`},
		{"max_upper_per_group", `SELECT session_id, MAX(UPPER(content)) FROM messages GROUP BY session_id`},
		{"min_by_lower_val_per_group", `SELECT session_id, MIN_BY(LOWER(content), seq) FROM messages GROUP BY session_id`},
		{"max_by_lower_ord_per_group", `SELECT session_id, MAX_BY(seq, LOWER(content)) FROM messages GROUP BY session_id`},
		{"window_partition_by_distinct_lower", `SELECT id, ROW_NUMBER() OVER (PARTITION BY LOWER(content) ORDER BY seq) AS rn FROM messages`},
		{"hash_join_build_lower", `SELECT a.seq FROM messages a JOIN messages b ON LOWER(a.content) = LOWER(b.content)`},
		{"single_table_order_by_lower", `SELECT seq FROM messages ORDER BY LOWER(content) LIMIT 1`},
		{"single_table_project_lower", `SELECT LOWER(content) FROM messages`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertMemExceeded(t, distinctSnap, tc.query, oneMiB)
		})
	}
}

func TestTimelyCancellationExpensiveLowRowCountAndBeforePublish(t *testing.T) {
	now := fixedNow()
	bigUpper := strings.Repeat("A", 64<<10)

	const fanout = 128
	msgs := make([]axql.Row, fanout)
	for i := range fanout {
		content := "small"
		if i == 0 {
			content = bigUpper
		}
		msgs[i] = axql.Row{
			axql.MessageFieldID: fmt.Sprintf("m-%03d", i+1),

			axql.MessageFieldSessionID: "s1",
			axql.MessageFieldSeq:       int64(i + 1),
			axql.MessageFieldRole:      "user",
			axql.MessageFieldContent:   content,
			axql.MessageFieldOrigin:    "human",
		}
	}
	snap, err := axql.NewSnapshot(axql.SnapshotInput{Now: now, Messages: msgs})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Low row count (128 < 1024 work-poll interval) with expensive 64 KiB string ops:
	// must poll ctx on every large expression (not wait for 1,024 work units) AND check
	// ctx before publishing results.
	queries := []struct {
		name      string
		query     string
		minChecks int64
	}{
		{
			name: "join_project_lower",
			query: `SELECT LOWER(a.content) FROM messages a
				JOIN messages b ON a.session_id = b.session_id
				WHERE a.seq = 1`,
			minChecks: fanout,
		},
		{
			name: "join_order_upper",
			query: `SELECT b.seq FROM messages a
				JOIN messages b ON a.session_id = b.session_id
				WHERE a.seq = 1
				ORDER BY UPPER(a.content) LIMIT 1`,
			minChecks: fanout,
		},
		{
			name: "join_slot0_ilike_polls_inside_match",
			query: `SELECT b.seq FROM messages a
				JOIN messages b ON a.session_id = b.session_id
				WHERE a.seq = 1 AND a.content ILIKE %zzzz%`,
			minChecks: 16,
		},
		{
			name: "join_post_where_ilike",
			query: `SELECT b.seq FROM messages a
				JOIN messages b ON a.session_id = b.session_id
				WHERE a.seq = 1 AND (a.content ILIKE %zzzz% OR b.seq < 0)`,
			minChecks: fanout,
		},
		{
			name:      "single_table_project_lower",
			query:     `SELECT LOWER(content) FROM messages WHERE seq = 1`,
			minChecks: 2,
		},
	}
	for _, tc := range queries {
		t.Run(tc.name, func(t *testing.T) {
			q, err := axql.Parse(tc.query)
			if err != nil {
				t.Fatal(err)
			}
			// Warm any lazy snapshot index once so probe and cancel runs follow the exact same path.
			if _, err := snap.Run(context.Background(), q, axql.RunOptions{}); err != nil {
				t.Fatalf("warmup run failed: %v", err)
			}
			probe := &cancelAfterChecksCtx{Context: context.Background(), limit: math.MaxInt64}
			if _, err := snap.Run(probe, q, axql.RunOptions{}); err != nil {
				t.Fatalf("un-canceled run failed: %v", err)
			}
			totalChecks := probe.checks.Load()
			if totalChecks < tc.minChecks {
				t.Fatalf("%s: expected >= %d ctx polls, got %d", tc.name, tc.minChecks, totalChecks)
			}

			// Mid-execution cancellation stops promptly (well before scanning all 128 rows).
			if totalChecks > 10 {
				midCtx := &cancelAfterChecksCtx{Context: context.Background(), limit: 5}
				_, err = snap.Run(midCtx, q, axql.RunOptions{})
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("%s: expected context.Canceled at mid-run limit=5, got %v", tc.name, err)
				}
				aerr, ok := axql.AsError(err)
				if !ok || aerr.Diagnostics[0].Kind != axql.DiagRuntime || aerr.Diagnostics[0].Code != "ERR_CANCELED" {
					t.Fatalf("%s: expected DiagRuntime ERR_CANCELED, got %v", tc.name, err)
				}
				if gotChecks := midCtx.checks.Load(); gotChecks > 10 {
					t.Fatalf("%s: canceled mid-run did not stop promptly (checks=%d)", tc.name, gotChecks)
				}
			}

			// Final pre-publish cancellation guard prevents returning a result after expiration.
			finalCtx := &cancelAfterChecksCtx{Context: context.Background(), limit: totalChecks - 1}
			_, err = snap.Run(finalCtx, q, axql.RunOptions{})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("%s: expected context.Canceled on pre-publish check (limit=%d), got %v", tc.name, totalChecks-1, err)
			}
		})
	}

	// 2. Real deadline check: a query must never return a successful Result after ctx expires.
	t.Run("never_succeeds_after_deadline", func(t *testing.T) {
		q, err := axql.Parse(`SELECT LOWER(a.content) FROM messages a
			JOIN messages b ON a.session_id = b.session_id
			WHERE a.seq = 1`)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Millisecond)
		defer cancel()
		_, err = snap.Run(ctx, q, axql.RunOptions{})
		if err == nil && ctx.Err() != nil {
			t.Fatalf("query returned success even though deadline expired (%v)", ctx.Err())
		}
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("unexpected non-deadline error: %v", err)
		}
	})

	t.Run("message_scan_expensive_cancel", func(t *testing.T) {
		pushed := 0
		src, err := axql.NewSnapshot(axql.SnapshotInput{ScanMessages: func(_ context.Context, _ []axql.MessageConstraint, emit func(axql.Row) error) error {
			for i := range 32 {
				pushed++
				if err := emit(axql.Row{"id": fmt.Sprint(i), "content": bigUpper}); err != nil {
					return err
				}
			}
			return nil
		}})
		if err != nil {
			t.Fatal(err)
		}
		ctx := &cancelAfterChecksCtx{Context: context.Background(), limit: 3}
		_, err = axql.Eval(ctx, src, "SELECT id FROM messages WHERE LOWER(content) = 'nope'", axql.RunOptions{})
		if !errors.Is(err, context.Canceled) || pushed > 5 {
			t.Fatalf("scan cancellation: pushed=%d err=%v", pushed, err)
		}
	})
}

func TestImplicitJoinedOrderDeterministicBeforePaginationAndBudget(t *testing.T) {
	now := fixedNow()

	// 1. Exact repro: self-join on unique keys with LIMIT 1 must not depend on input order.
	base := []axql.Row{
		{axql.SessionFieldID: "z", axql.SessionFieldHarness: "codex"},
		{axql.SessionFieldID: "a", axql.SessionFieldHarness: "codex"},
		{axql.SessionFieldID: "b", axql.SessionFieldHarness: "codex"},
	}
	rev := slices.Clone(base)
	slices.Reverse(rev)
	mid := []axql.Row{base[2], base[0], base[1]}

	snaps := make([]*axql.Snapshot, 3)
	for i, rows := range [][]axql.Row{base, rev, mid} {
		s, err := axql.NewSnapshot(axql.SnapshotInput{Now: now, Sessions: rows})
		if err != nil {
			t.Fatal(err)
		}
		snaps[i] = s
	}

	for i, s := range snaps {
		res, err := axql.Eval(context.Background(), s, `SELECT a.id, b.id FROM sessions a JOIN sessions b ON a.id = b.id LIMIT 1`, axql.RunOptions{})
		if err != nil {
			t.Fatalf("snap[%d] self-join LIMIT 1 failed: %v", i, err)
		}
		if len(res.Rows) != 1 || res.Rows[0].Values[0] != "a" || res.Rows[0].Values[1] != "a" {
			t.Fatalf("snap[%d] self-join LIMIT 1 = %+v, want [a a]", i, res.Rows)
		}
	}

	// Many-to-many self-join: full order, SQL LIMIT/OFFSET, and RunOptions pagination
	// must all match across reordered inputs.
	wantPairs := []string{"a:a", "a:b", "a:z", "b:a", "b:b", "b:z", "z:a", "z:b", "z:z"}
	extractPairs := func(res *axql.Result) []string {
		out := make([]string, len(res.Rows))
		for i, r := range res.Rows {
			out[i] = fmt.Sprintf("%v:%v", r.Values[0], r.Values[1])
		}
		return out
	}
	for i, s := range snaps {
		full, err := axql.Eval(context.Background(), s, `SELECT a.id, b.id FROM sessions a JOIN sessions b ON a.harness = b.harness`, axql.RunOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got := extractPairs(full); !slices.Equal(got, wantPairs) {
			t.Fatalf("snap[%d] full unordered join = %v, want %v", i, got, wantPairs)
		}
		sqlPaged, err := axql.Eval(context.Background(), s, `SELECT a.id, b.id FROM sessions a JOIN sessions b ON a.harness = b.harness LIMIT 3 OFFSET 2`, axql.RunOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got := extractPairs(sqlPaged); !slices.Equal(got, wantPairs[2:5]) {
			t.Fatalf("snap[%d] LIMIT/OFFSET unordered join = %v, want %v", i, got, wantPairs[2:5])
		}
		optPaged, err := axql.Eval(context.Background(), s, `SELECT a.id, b.id FROM sessions a JOIN sessions b ON a.harness = b.harness`, axql.RunOptions{PageLimit: 2, PageOffset: 4})
		if err != nil {
			t.Fatal(err)
		}
		if got := extractPairs(optPaged); !slices.Equal(got, wantPairs[4:6]) {
			t.Fatalf("snap[%d] PageLimit/PageOffset unordered join = %v, want %v", i, got, wantPairs[4:6])
		}
	}

	// 2. Unordered LEFT JOIN with unmatched NULL-padded right rows and multiple right matches
	// stays identical across reversed left and right snapshots.
	leftA := []axql.Row{
		{axql.SessionFieldID: "z", axql.SessionFieldHarness: "codex"},
		{axql.SessionFieldID: "a", axql.SessionFieldHarness: "codex"},
		{axql.SessionFieldID: "b", axql.SessionFieldHarness: "codex"},
	}
	rightA := []axql.Row{
		{axql.SessionLocationFieldID: "sl-2", axql.SessionLocationFieldSessionID: "b", axql.SessionLocationFieldLocationID: "loc-2"},
		{axql.SessionLocationFieldID: "sl-1", axql.SessionLocationFieldSessionID: "b", axql.SessionLocationFieldLocationID: "loc-1"},
		{axql.SessionLocationFieldID: "sl-9", axql.SessionLocationFieldSessionID: "z", axql.SessionLocationFieldLocationID: "loc-9"},
	}
	leftB := slices.Clone(leftA)
	slices.Reverse(leftB)
	rightB := slices.Clone(rightA)
	slices.Reverse(rightB)

	lSnapA, err := axql.NewSnapshot(axql.SnapshotInput{Now: now, Sessions: leftA, SessionLocations: rightA})
	if err != nil {
		t.Fatal(err)
	}
	lSnapB, err := axql.NewSnapshot(axql.SnapshotInput{Now: now, Sessions: leftB, SessionLocations: rightB})
	if err != nil {
		t.Fatal(err)
	}
	leftQ := `SELECT s.id, sl.id FROM sessions s LEFT JOIN session_locations sl ON sl.session_id = s.id LIMIT 3`
	lResA, err := axql.Eval(context.Background(), lSnapA, leftQ, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	lResB, err := axql.Eval(context.Background(), lSnapB, leftQ, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	wantLeft := []string{"a:<nil>", "b:sl-1", "b:sl-2"}
	if gotA, gotB := extractPairs(lResA), extractPairs(lResB); !slices.Equal(gotA, wantLeft) || !slices.Equal(gotB, wantLeft) {
		t.Fatalf("LEFT JOIN unordered order drifted: A=%v B=%v want=%v", gotA, gotB, wantLeft)
	}

	// 3. Unordered JOIN + window QUALIFY + LIMIT 1 is also deterministic across reordered inputs.
	qualQ := `SELECT a.id, b.id, ROW_NUMBER() OVER (PARTITION BY a.harness ORDER BY a.id DESC) AS rn
		FROM sessions a JOIN sessions b ON a.id = b.id
		QUALIFY rn <= 2
		LIMIT 1`
	qRes0, err := axql.Eval(context.Background(), snaps[0], qualQ, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	qRes1, err := axql.Eval(context.Background(), snaps[1], qualQ, axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(qRes0.Rows) != 1 || len(qRes1.Rows) != 1 || qRes0.Rows[0].Values[0] != "b" || qRes1.Rows[0].Values[0] != "b" {
		t.Fatalf("QUALIFY unordered join LIMIT 1 drifted: A=%+v B=%+v, want b", qRes0.Rows, qRes1.Rows)
	}

	// 4. Implicit joined sort charges work budget and checks cancellation even with LIMIT 0.
	const n = 64
	budgetRows := make([]axql.Row, n)
	for i := range n {
		budgetRows[i] = axql.Row{

			axql.SessionFieldID:      fmt.Sprintf("s-%03d", n-i),
			axql.SessionFieldHarness: "codex",
		}
	}
	budgetSnap, err := axql.NewSnapshot(axql.SnapshotInput{Now: now, Sessions: budgetRows})
	if err != nil {
		t.Fatal(err)
	}
	// 64 rows joined 1:1 on id: scan (64) + join build/probe (192) + implicit sort (64*7=448) = ~704 units.
	// Budget 350 passes scan+join (256) and must fail inside sortImplicitJoinedTuples.
	_, err = axql.Eval(context.Background(), budgetSnap, `SELECT a.id, b.id FROM sessions a JOIN sessions b ON a.id = b.id LIMIT 1`, axql.RunOptions{MaxWorkUnits: 350})
	if err == nil {
		t.Fatal("expected unordered join implicit sort to exceed MaxWorkUnits=350")
	}
	aerr, ok := axql.AsError(err)
	if !ok || aerr.Diagnostics[0].Kind != axql.DiagLimit || aerr.Diagnostics[0].Code != "ERR_WORK_BUDGET_EXCEEDED" {
		t.Fatalf("got %v, want DiagLimit ERR_WORK_BUDGET_EXCEEDED", err)
	}

	// Post-sort cancellation check fires even when LIMIT 0 yields an empty page.
	qLim0, err := axql.Parse(`SELECT a.id, b.id FROM sessions a JOIN sessions b ON a.id = b.id LIMIT 0`)
	if err != nil {
		t.Fatal(err)
	}
	probe := &cancelAfterChecksCtx{Context: context.Background(), limit: math.MaxInt64}
	res0, err := budgetSnap.Run(probe, qLim0, axql.RunOptions{})
	if err != nil || len(res0.Rows) != 0 {
		t.Fatalf("LIMIT 0 unordered join unexpected: res=%+v err=%v", res0, err)
	}
	totalChecks := probe.checks.Load()
	if totalChecks < 3 {
		t.Fatalf("expected >= 3 ctx checks (entry, pre-sort, post-sort/publish), got %d", totalChecks)
	}
	cancelCtx := &cancelAfterChecksCtx{Context: context.Background(), limit: totalChecks - 1}
	_, err = budgetSnap.Run(cancelCtx, qLim0, axql.RunOptions{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on final post-sort check for unordered join LIMIT 0, got %v", err)
	}
}
