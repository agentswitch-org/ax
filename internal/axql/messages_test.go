package axql_test

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
)

func TestMessagesSchemaAndTranscriptFieldRegistry(t *testing.T) {
	s := axql.Schema()

	msgSpec, ok := s.Entity(axql.EntityMessages)
	if !ok {
		t.Fatal("messages entity missing from Schema()")
	}
	if !msgSpec.ReadOnly {
		t.Fatal("messages entity must be read-only")
	}
	if !slices.Equal(msgSpec.PrimaryKey, []string{axql.MessageFieldID}) {
		t.Fatalf("messages PrimaryKey = %v, want [id]", msgSpec.PrimaryKey)
	}

	type fieldExpect struct {
		name     string
		typ      axql.ValueType
		nullable bool
	}
	wantMsgFields := []fieldExpect{
		{axql.MessageFieldID, axql.TypeString, false},
		{axql.MessageFieldSessionID, axql.TypeString, false},
		{axql.MessageFieldHost, axql.TypeString, true},
		{axql.MessageFieldHarness, axql.TypeString, false},
		{axql.MessageFieldSeq, axql.TypeInt, false},
		{axql.MessageFieldTimestamp, axql.TypeTimestamp, true},
		{axql.MessageFieldRole, axql.TypeString, false},
		{axql.MessageFieldContent, axql.TypeString, false},
		{axql.MessageFieldOrigin, axql.TypeString, false},
		{axql.MessageFieldSenderSessionID, axql.TypeString, true},
	}
	if len(msgSpec.Fields) != len(wantMsgFields) {
		t.Fatalf("messages field count = %d, want %d", len(msgSpec.Fields), len(wantMsgFields))
	}
	for i, want := range wantMsgFields {
		got := msgSpec.Fields[i]
		if got.Name != want.name || got.Type != want.typ || got.Nullable != want.nullable || got.ExplicitOnly || got.Updatable {
			t.Errorf("messages field[%d] = %+v, want %+v (explicit_only=false, updatable=false)", i, got, want)
		}
		if !axql.IsTranscriptField(axql.EntityMessages, got.Name) {
			t.Errorf("IsTranscriptField(messages, %q) = false, want true", got.Name)
		}
		if !axql.IsTranscriptField("MESSAGES", got.Name) {
			t.Errorf("IsTranscriptField(MESSAGES, %q) = false, want true", got.Name)
		}
	}

	sessSpec, ok := s.Entity(axql.EntitySessions)
	if !ok {
		t.Fatal("sessions entity missing")
	}
	for _, removed := range []string{
		"target",
		"last_user_message",
		"last_user_timestamp",
		"last_assistant_message",
		"last_assistant_timestamp",
		"last_user_origin",
		"last_sender_session_id",
	} {
		if _, found := sessSpec.Field(removed); found {
			t.Errorf("sessions must not expose removed field %q", removed)
		}
	}

	actSpec, ok := s.Entity(axql.EntitySessionActivity)
	if !ok || !actSpec.ReadOnly || !actSpec.View {
		t.Fatalf("session_activity read-only view missing or invalid: ok=%v spec=%+v", ok, actSpec)
	}
	wantActFields := []fieldExpect{
		{axql.SessionActivityFieldID, axql.TypeString, false},
		{axql.SessionActivityFieldName, axql.TypeString, true},
		{axql.SessionActivityFieldHost, axql.TypeString, true},
		{axql.SessionActivityFieldHarness, axql.TypeString, true},
		{axql.SessionActivityFieldLastUserMessage, axql.TypeString, true},
		{axql.SessionActivityFieldLastUserTimestamp, axql.TypeTimestamp, true},
		{axql.SessionActivityFieldLastUserOrigin, axql.TypeString, true},
		{axql.SessionActivityFieldLastUserSenderSessionID, axql.TypeString, true},
		{axql.SessionActivityFieldLastAssistantMessage, axql.TypeString, true},
		{axql.SessionActivityFieldLastAssistantTimestamp, axql.TypeTimestamp, true},
	}
	if len(actSpec.Fields) != len(wantActFields) {
		t.Fatalf("session_activity field count = %d, want %d", len(actSpec.Fields), len(wantActFields))
	}
	for i, want := range wantActFields {
		got := actSpec.Fields[i]
		if got.Name != want.name || got.Type != want.typ || got.Nullable != want.nullable || got.ExplicitOnly || got.Updatable {
			t.Errorf("session_activity field[%d] = %+v, want %+v", i, got, want)
		}
		if !axql.IsTranscriptField(axql.EntitySessionActivity, got.Name) {
			t.Errorf("IsTranscriptField(session_activity, %q) = false, want true", got.Name)
		}
	}

	// Non-transcript and unknown checks.
	for _, pair := range [][2]string{
		{axql.EntitySessions, axql.SessionFieldID},
		{axql.EntitySessions, axql.SessionFieldTitle},
		{axql.EntitySessions, axql.SessionFieldUpdatedTimestamp},
		{axql.EntityLocations, axql.LocationFieldID},
		{axql.EntityHosts, axql.HostFieldName},
		{axql.EntitySessionLocations, axql.SessionLocationFieldSessionID},
		{axql.EntityLocationOccupancy, axql.LocationOccupancyFieldID},
		{axql.EntityHostSummary, axql.HostSummaryFieldID},
		{axql.EntityMessages, "nonexistent"},
		{"unknown", "content"},
	} {
		if axql.IsTranscriptField(pair[0], pair[1]) {
			t.Errorf("IsTranscriptField(%q, %q) = true, want false", pair[0], pair[1])
		}
	}
}

func TestSelectStarIncludesAllCoreAndViewFields(t *testing.T) {
	sessSpec, _ := axql.Schema().Entity(axql.EntitySessions)
	msgSpec, _ := axql.Schema().Entity(axql.EntityMessages)
	actSpec, _ := axql.Schema().Entity(axql.EntitySessionActivity)

	for _, query := range []string{"SELECT * FROM sessions", "SELECT s.* FROM sessions AS s"} {
		q, err := axql.Parse(query)
		if err != nil {
			t.Fatalf("Parse(%q) failed: %v", query, err)
		}
		if q.RequiresTranscript() {
			t.Fatalf("%q: RequiresTranscript() = true, want false", query)
		}
		cols := q.Columns()
		if len(cols) != len(sessSpec.Fields) {
			t.Fatalf("%q: expanded %d columns, want %d", query, len(cols), len(sessSpec.Fields))
		}
		for i, c := range cols {
			if c.Name != sessSpec.Fields[i].Name {
				t.Fatalf("%q: col[%d]=%q, want %q", query, i, c.Name, sessSpec.Fields[i].Name)
			}
		}
	}

	// SELECT * FROM session_activity includes all 12 fields and requires transcript.
	qAct, err := axql.Parse("SELECT * FROM session_activity")
	if err != nil {
		t.Fatalf("Parse session_activity failed: %v", err)
	}
	if !qAct.RequiresTranscript() {
		t.Fatal("session_activity must require transcript authorization")
	}
	if len(qAct.Columns()) != len(actSpec.Fields) {
		t.Fatalf("session_activity col count = %d, want %d", len(qAct.Columns()), len(actSpec.Fields))
	}

	// SELECT * FROM messages includes all 11 fields, requires transcript, and is stream-eligible.
	for _, query := range []string{"SELECT * FROM messages", "SELECT m.* FROM messages AS m"} {
		q, err := axql.Parse(query)
		if err != nil {
			t.Fatalf("Parse(%q) failed: %v", query, err)
		}
		if !q.RequiresTranscript() {
			t.Fatalf("%q must require transcript authorization", query)
		}
		cols := q.Columns()
		if len(cols) != len(msgSpec.Fields) {
			t.Fatalf("%q: expanded %d columns, want %d", query, len(cols), len(msgSpec.Fields))
		}
		for i, c := range cols {
			if c.Name != msgSpec.Fields[i].Name {
				t.Fatalf("%q: col[%d]=%q, want %q", query, i, c.Name, msgSpec.Fields[i].Name)
			}
		}
	}
}

func TestRequiresTranscriptMatrix(t *testing.T) {
	if (*axql.Query)(nil).RequiresTranscript() {
		t.Fatal("nil Query.RequiresTranscript() = true")
	}

	needTrue := []string{
		"SELECT * FROM messages",
		"SELECT id FROM messages",
		"SELECT 1 FROM messages",
		"SELECT 'ok' FROM messages LIMIT 1",
		"SELECT * FROM session_activity",
		"SELECT id, last_user_message FROM session_activity",
		"SELECT id FROM session_activity WHERE last_user_timestamp > AGO('7d')",
		"SELECT 1 FROM session_activity LIMIT 1",
	}
	for _, raw := range needTrue {
		q, err := axql.Parse(raw)
		if err != nil {
			t.Fatalf("Parse(%q) error: %v", raw, err)
		}
		if !q.RequiresTranscript() {
			t.Errorf("RequiresTranscript(%q) = false, want true", raw)
		}
	}

	needFalse := []string{
		"SELECT * FROM sessions",
		"SELECT s.* FROM sessions AS s WHERE s.live ORDER BY s.updated_timestamp DESC",
		"SELECT id AS last_user_message FROM sessions ORDER BY last_user_message",
		"SELECT id, title, updated_timestamp FROM sessions WHERE harness = 'codex'",
		"SELECT * FROM locations",
		"SELECT * FROM hosts",
		"SELECT * FROM session_locations",
		"SELECT * FROM location_occupancy",
		"SELECT * FROM host_summary",
		"UPDATE sessions SET name = 'renamed' WHERE id = 's1'",
		"CREATE LOCATION 'work'",
	}
	for _, raw := range needFalse {
		q, err := axql.Parse(raw)
		if err != nil {
			t.Fatalf("Parse(%q) error: %v", raw, err)
		}
		if q.RequiresTranscript() {
			t.Errorf("RequiresTranscript(%q) = true, want false", raw)
		}
	}
}

func TestReadOnlyViewsAndRemovedFieldsRejectedInUpdateAndCreate(t *testing.T) {
	badQueries := []struct {
		query    string
		wantCode string
	}{
		{"UPDATE messages SET content = 'x' WHERE id = 'm1'", "ERR_READONLY_ENTITY"},
		{"UPDATE session_activity SET name = 'x' WHERE id = 's1'", "ERR_READONLY_ENTITY"},
		{"UPDATE session_locations SET preferred = TRUE WHERE id = 'sl1'", "ERR_READONLY_ENTITY"},
		{"UPDATE location_occupancy SET live = FALSE WHERE id = 'l1'", "ERR_READONLY_ENTITY"},
		{"UPDATE host_summary SET status = 'online' WHERE id = 'h1'", "ERR_READONLY_ENTITY"},
		{"UPDATE sessions SET last_user_message = 'x' WHERE id = 's1'", "ERR_UNKNOWN_FIELD"},
		{"UPDATE sessions SET target = 'work' WHERE id = 's1'", "ERR_UNKNOWN_FIELD"},
		{"SELECT id, last_user_message FROM sessions", "ERR_UNKNOWN_FIELD"},
		{"SELECT target FROM sessions", "ERR_UNKNOWN_FIELD"},
		{"SELECT target FROM locations", "ERR_UNKNOWN_FIELD"},
		{"SELECT is_target FROM locations", "ERR_UNKNOWN_FIELD"},
		{"CREATE LOCATION last_user_message", "ERR_CREATE_NAME_MUST_BE_CONST"},
	}

	for _, tc := range badQueries {
		_, err := axql.Parse(tc.query)
		if err == nil {
			t.Errorf("Parse(%q) succeeded, want error %s", tc.query, tc.wantCode)
			continue
		}
		aerr, ok := axql.AsError(err)
		if !ok || len(aerr.Diagnostics) == 0 || aerr.Diagnostics[0].Code != tc.wantCode {
			t.Errorf("Parse(%q) error = %v, want code %s", tc.query, err, tc.wantCode)
		}
	}
}

func TestMessageContentContainsHint(t *testing.T) {
	good := []struct {
		query string
		want  string
	}{
		{"SELECT * FROM messages WHERE content LIKE %panic%", "panic"},
		{"SELECT * FROM messages WHERE content ILIKE %PANIC%", "panic"},
		{`SELECT * FROM messages WHERE role = 'assistant' AND content LIKE '%deploy failed%' ESCAPE '\'`, "deploy failed"},
		{`SELECT * FROM messages WHERE (harness = 'codex' AND content LIKE %foo%) AND content LIKE %longer\ needle%`, "longer needle"},
		{"SELECT * FROM messages WHERE content LIKE %ab_longer_z%", "longer"},
		{`SELECT * FROM messages WHERE content LIKE %100\%%`, "100%"},
		{`SELECT * FROM messages WHERE content LIKE '%100\%%' ESCAPE '\'`, "100%"},
		{`SELECT * FROM messages WHERE content LIKE %foo\_bar%`, "foo_bar"},
		{`SELECT * FROM messages WHERE content LIKE '%foo\_bar%' ESCAPE '\'`, "foo_bar"},
		{"SELECT * FROM messages WHERE content LIKE prefix%", "prefix"},
		{"SELECT * FROM messages WHERE content LIKE %suffix", "suffix"},
		{"SELECT * FROM messages WHERE content LIKE 'exact'", "exact"},
		{"SELECT * FROM messages WHERE content LIKE '%literal%'", "literal"},
		{"SELECT * FROM messages WHERE CONTAINS(content, 'needle')", "needle"},
		{"SELECT * FROM messages WHERE STARTS_WITH(content, 'hello')", "hello"},
		{"SELECT * FROM messages WHERE ENDS_WITH(content, 'world')", "world"},
		{"SELECT * FROM messages WHERE content = 'exact match'", "exact match"},
		{"SELECT * FROM messages WHERE 'exact match' = content", "exact match"},
	}
	for _, tc := range good {
		q, err := axql.Parse(tc.query)
		if err != nil {
			t.Fatalf("Parse(%q) error: %v", tc.query, err)
		}
		got, ok := q.MessageContentContainsHint()
		if !ok || got != tc.want {
			t.Errorf("MessageContentContainsHint(%q) = (%q, %v), want (%q, true)", tc.query, got, ok, tc.want)
		}
		var hints []axql.MessageConstraint
		snap, err := axql.NewSnapshot(axql.SnapshotInput{ScanMessages: func(_ context.Context, h []axql.MessageConstraint, _ func(axql.Row) error) error {
			hints = h
			return nil
		}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = snap.Run(t.Context(), q, axql.RunOptions{}); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(tc.query, " ILIKE ") {
			if len(hints) != 0 {
				t.Errorf("Unicode folding cannot imply an ASCII substring: %+v", hints)
			}
		} else if !slices.Contains(hints, axql.MessageConstraint{Field: "content", Op: "contains", Value: tc.want}) {
			t.Errorf("missing hint %q in %+v", tc.want, hints)
		}
	}

	none := []string{
		"SELECT * FROM messages",
		"SELECT * FROM messages WHERE content NOT LIKE %panic%",
		"SELECT * FROM messages WHERE NOT (content LIKE %panic%)",
		"SELECT * FROM messages WHERE content LIKE %a% OR content LIKE %b%",
		"SELECT * FROM messages WHERE content LIKE %a% OR role = 'user'",
		"SELECT * FROM messages WHERE content LIKE %%%",
		"SELECT * FROM messages WHERE content LIKE %_%",
		"SELECT * FROM messages WHERE content LIKE ''",
		"SELECT * FROM messages WHERE content LIKE role",
		"SELECT * FROM messages WHERE LOWER(content) LIKE %panic%",
		"SELECT * FROM messages WHERE role LIKE %user%",
		"SELECT * FROM messages WHERE content != 'foo'",
		"SELECT * FROM messages WHERE content LIKE NULL",
		"SELECT * FROM messages WHERE CONTAINS(content, '')",
		"SELECT * FROM messages WHERE NOT CONTAINS(content, 'foo')",
		"SELECT id, last_user_message FROM session_activity WHERE last_user_message LIKE %panic%",
	}
	for _, raw := range none {
		q, err := axql.Parse(raw)
		if err != nil {
			t.Fatalf("Parse(%q) error: %v", raw, err)
		}
		if got, ok := q.MessageContentContainsHint(); ok || got != "" {
			t.Errorf("MessageContentContainsHint(%q) = (%q, %v), want ('', false)", raw, got, ok)
		}
	}
}

func scanFixture(t *testing.T, rows []axql.Row) *axql.Snapshot {
	t.Helper()
	snap, err := axql.NewSnapshot(axql.SnapshotInput{Now: fixedNow(), ScanMessages: func(ctx context.Context, _ []axql.MessageConstraint, emit func(axql.Row) error) error {
		for _, r := range rows {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := emit(r); err != nil {
				return err
			}
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func syntheticMessageRows(now time.Time) []axql.Row {
	streamRows := []struct {
		Key, SessionID, Host, Harness, Role, Content, Origin, SenderSessionID string
		Seq                                                                   int64
		Timestamp                                                             time.Time
	}{
		// Duplicate session_id "dup-1" across local, east, and west + tied timestamps + NULL timestamps.
		{
			Key: "msg:local-dup-2", SessionID: "dup-1", Host: "", Harness: "codex",
			Seq: 2, Timestamp: now.Add(-10 * time.Minute), Role: "assistant", Content: "fixed panic in parser", Origin: "harness",
		},
		{
			Key: "msg:east-dup-1", SessionID: "east/dup-1", Host: "east", Harness: "claude",
			Seq: 1, Timestamp: now.Add(-10 * time.Minute), Role: "user", Content: "panic on startup", Origin: "agent", SenderSessionID: "east/coord-1",
		},
		{
			Key: "msg:local-dup-1", SessionID: "dup-1", Host: "", Harness: "codex",
			Seq: 1, Timestamp: now.Add(-10 * time.Minute), Role: "user", Content: "investigate panic", Origin: "user",
		},
		{
			Key: "msg:west-dup-1", SessionID: "west/dup-1", Host: "west", Harness: "pi",
			Seq: 1, Timestamp: time.Time{}, Role: "user", Content: "no timestamp panic", Origin: "user",
		},
		{
			Key: "msg:local-other-1", SessionID: "other-2", Host: "", Harness: "claude",
			Seq: 1, Timestamp: now.Add(-2 * time.Hour), Role: "user", Content: "hello world", Origin: "user",
		},
		{
			Key: "msg:local-other-2", SessionID: "other-2", Host: "", Harness: "claude",
			Seq: 2, Timestamp: time.Time{}, Role: "assistant", Content: "all green", Origin: "harness",
		},
		{
			Key: "msg:local-newest", SessionID: "newest-3", Host: "", Harness: "codex",
			Seq: 1, Timestamp: now.Add(-1 * time.Minute), Role: "user", Content: "PANIC uppercase", Origin: "relay", SenderSessionID: "east/s9",
		},
	}

	snapRows := make([]axql.Row, len(streamRows))
	for i, m := range streamRows {
		r := axql.Row{
			axql.MessageFieldID: m.Key,

			axql.MessageFieldSessionID: m.SessionID,
			axql.MessageFieldHarness:   m.Harness,
			axql.MessageFieldSeq:       m.Seq,
			axql.MessageFieldRole:      m.Role,
			axql.MessageFieldContent:   m.Content,
			axql.MessageFieldOrigin:    m.Origin,
		}
		if m.Host != "" {
			r[axql.MessageFieldHost] = m.Host
		}
		if !m.Timestamp.IsZero() {
			r[axql.MessageFieldTimestamp] = m.Timestamp
		}
		if m.SenderSessionID != "" {
			r[axql.MessageFieldSenderSessionID] = m.SenderSessionID
		}
		snapRows[i] = r
	}
	return snapRows
}

func TestMessagesSnapshotAndScanEquivalence(t *testing.T) {
	now := fixedNow()
	snapRows := syntheticMessageRows(now)
	scan := scanFixture(t, snapRows)

	snap, err := axql.NewSnapshot(axql.SnapshotInput{
		Now:      now,
		Messages: snapRows,
	})
	if err != nil {
		t.Fatalf("NewSnapshot failed: %v", err)
	}

	queries := []struct {
		query string
		opts  axql.RunOptions
	}{
		{"SELECT * FROM messages", axql.RunOptions{}},
		{"SELECT content FROM messages", axql.RunOptions{}},
		{"SELECT content FROM messages ORDER BY timestamp DESC", axql.RunOptions{}},
		{"SELECT content FROM messages ORDER BY timestamp ASC", axql.RunOptions{}},
		{"SELECT content FROM messages ORDER BY timestamp DESC NULLS FIRST", axql.RunOptions{}},
		{"SELECT content FROM messages WHERE content LIKE %panic% ORDER BY timestamp DESC", axql.RunOptions{}},
		{"SELECT content FROM messages WHERE content ILIKE %panic% ORDER BY timestamp DESC LIMIT 3 OFFSET 1", axql.RunOptions{}},
		{"SELECT role, content FROM messages WHERE session_id = 'dup-1' ORDER BY timestamp DESC, seq DESC", axql.RunOptions{}},
		{"SELECT id, session_id FROM messages WHERE host IS NULL ORDER BY seq ASC", axql.RunOptions{}},
		{"SELECT id, sender_session_id FROM messages WHERE sender_session_id IS NOT NULL ORDER BY id ASC", axql.RunOptions{}},
		{"SELECT content FROM messages LIMIT 3 OFFSET 2", axql.RunOptions{}},
		{"SELECT content FROM messages LIMIT 0", axql.RunOptions{}},
		{"SELECT content FROM messages LIMIT 2 OFFSET 10", axql.RunOptions{}},
		{"SELECT content FROM messages ORDER BY timestamp DESC LIMIT 4 OFFSET 1", axql.RunOptions{PageLimit: 2, PageOffset: 1}},
		{"SELECT content FROM messages ORDER BY timestamp DESC", axql.RunOptions{PageLimit: 3, PageOffset: 2}},
		{"SELECT LOWER(content) AS lc FROM messages WHERE role = 'user' ORDER BY lc ASC", axql.RunOptions{PageLimit: 2, PageOffset: 1}},
	}

	for _, tc := range queries {
		t.Run(tc.query, func(t *testing.T) {
			q, err := axql.Parse(tc.query)
			if err != nil {
				t.Fatalf("Parse failed: %v", err)
			}
			want, err := axql.Run(context.Background(), snap, q, tc.opts)
			if err != nil {
				t.Fatalf("Run failed: %v", err)
			}

			got, err := scan.Run(t.Context(), q, tc.opts)
			if err != nil {
				t.Fatalf("Finish failed: %v", err)
			}

			if !reflect.DeepEqual(got.Columns, want.Columns) {
				t.Fatalf("Columns mismatch:\ngot:  %+v\nwant: %+v", got.Columns, want.Columns)
			}
			if got.HasMore != want.HasMore || got.Offset != want.Offset {
				t.Fatalf("paging mismatch: got(hasMore=%v, off=%d) want(hasMore=%v, off=%d)",
					got.HasMore, got.Offset, want.HasMore, want.Offset)
			}
			if len(got.Rows) != len(want.Rows) {
				t.Fatalf("len(Rows) = %d, want %d", len(got.Rows), len(want.Rows))
			}
			for i := range want.Rows {
				if !reflect.DeepEqual(got.Rows[i].Values, want.Rows[i].Values) ||
					got.Rows[i].SourceKey != want.Rows[i].SourceKey ||
					got.Rows[i].SessionKey != want.Rows[i].SessionKey {
					t.Fatalf("row[%d] mismatch:\ngot:  %+v\nwant: %+v", i, got.Rows[i], want.Rows[i])
				}
				if got.Rows[i].SourceKey == "" || got.Rows[i].SessionKey == "" {
					t.Fatalf("row[%d] missing SourceKey or SessionKey independent of projection: %+v", i, got.Rows[i])
				}
			}
		})
	}
}

func TestMessagesNullsLastAndDeterministicTieBreaks(t *testing.T) {
	now := fixedNow()
	snapRows := syntheticMessageRows(now)
	snap, err := axql.NewSnapshot(axql.SnapshotInput{Now: now, Messages: snapRows})
	if err != nil {
		t.Fatal(err)
	}

	// ORDER BY timestamp DESC: newest first, tied -10m broken by (session_id, seq, id),
	// NULL timestamps last (also broken deterministically by session_id, seq, id).
	res, err := axql.Eval(context.Background(), snap, "SELECT content FROM messages ORDER BY timestamp DESC", axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	wantKeys := []string{
		"msg:local-newest",  // -1m
		"msg:local-dup-1",   // -10m, session_id="dup-1", seq=1
		"msg:local-dup-2",   // -10m, session_id="dup-1", seq=2
		"msg:east-dup-1",    // -10m, session_id="east/dup-1", seq=1
		"msg:local-other-1", // -2h
		"msg:local-other-2", // NULL, session_id="other-2"
		"msg:west-dup-1",    // NULL, session_id="west/dup-1"
	}
	wantSessionKeys := []string{
		"newest-3",
		"dup-1",
		"dup-1",
		"east/dup-1",
		"other-2",
		"other-2",
		"west/dup-1",
	}
	gotKeys := make([]string, len(res.Rows))
	gotSessionKeys := make([]string, len(res.Rows))
	for i, r := range res.Rows {
		gotKeys[i] = r.SourceKey
		gotSessionKeys[i] = r.SessionKey
	}
	if !slices.Equal(gotKeys, wantKeys) {
		t.Fatalf("ORDER BY timestamp DESC keys =\n%v\nwant:\n%v", gotKeys, wantKeys)
	}
	if !slices.Equal(gotSessionKeys, wantSessionKeys) {
		t.Fatalf("ORDER BY timestamp DESC session_keys =\n%v\nwant:\n%v", gotSessionKeys, wantSessionKeys)
	}
	// PlanInfo tie-breakers advertise exact deterministic fields.
	q, _ := axql.Parse("SELECT content FROM messages ORDER BY timestamp DESC")
	if !slices.Equal(q.Plan().TieBreakers, []string{"session_id", "seq", "id"}) {
		t.Fatalf("Plan().TieBreakers = %v, want [session_id seq id]", q.Plan().TieBreakers)
	}
}

func TestMessageProjectionOnlyEvaluatesRetainedTurns(t *testing.T) {
	for _, order := range []string{"DESC", "ASC"} {
		q, err := axql.Parse("SELECT TIMESTAMP(content) FROM messages ORDER BY seq " + order + " LIMIT 1")
		if err != nil {
			t.Fatal(err)
		}
		s := scanFixture(t, []axql.Row{{"id": "0", "session_id": "s", "seq": int64(1), "content": "private-data"}, {"id": "1", "session_id": "s", "seq": int64(2), "content": "2026-01-02"}})
		result, err := s.Run(t.Context(), q, axql.RunOptions{MaxResultRows: 2})
		if order == "DESC" {
			if err != nil || len(result.Rows) != 1 || result.Rows[0].SourceKey != "1" {
				t.Fatalf("discarded message affected projection: %v %v", result, err)
			}
		} else if err == nil || strings.Contains(err.Error(), "private-data") {
			t.Fatalf("invalid conversion must fail without including message text: %v", err)
		}
	}
}

func TestMessageScanBoundedTopKAndLimits(t *testing.T) {
	now := fixedNow()

	// 1. Bounded ordered top-K across 25,000 rows: exact top 10 at offset 5.
	qTop, err := axql.Parse("SELECT id, seq, timestamp FROM messages ORDER BY timestamp DESC LIMIT 10 OFFSET 5")
	if err != nil {
		t.Fatal(err)
	}
	const total = 25000
	snap, err := axql.NewSnapshot(axql.SnapshotInput{Now: now, ScanMessages: func(ctx context.Context, _ []axql.MessageConstraint, emit func(axql.Row) error) error {
		for i := range total {
			rank := (i*7919 + 17) % total
			if err := emit(axql.Row{"id": fmt.Sprintf("msg:%06d", rank), "session_id": fmt.Sprintf("s-%d", rank%100), "seq": int64(rank), "timestamp": now.Add(time.Duration(rank) * time.Second), "role": "user"}); err != nil {
				return err
			}
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := snap.Run(t.Context(), qTop, axql.RunOptions{MaxResultRows: 5000, MaxMemoryBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 10 || res.TotalMatched != total {
		t.Fatalf("top-K len=%d totalMatched=%d, want 10 and %d", len(res.Rows), res.TotalMatched, total)
	}
	for i := 0; i < 10; i++ {
		wantRank := total - 1 - (5 + i)
		wantKey := fmt.Sprintf("msg:%06d", wantRank)
		if res.Rows[i].SourceKey != wantKey || res.Rows[i].Values[1] != int64(wantRank) {
			t.Fatalf("row[%d] = (%q, %v), want (%q, %d)", i, res.Rows[i].SourceKey, res.Rows[i].Values[1], wantKey, wantRank)
		}
	}

	for _, query := range []string{"SELECT id FROM messages", "SELECT id FROM messages ORDER BY seq", "SELECT id FROM messages LIMIT 25"} {
		if _, err := axql.Eval(t.Context(), snap, query, axql.RunOptions{MaxResultRows: 10}); err == nil {
			t.Fatalf("ignored result budget: %s", query)
		}
	}
}

func TestSessionsExplicitTranscriptFieldsEval(t *testing.T) {
	now := fixedNow()
	tUser := now.Add(-5 * time.Minute)
	tAsst := now.Add(-2 * time.Minute)

	snap, err := axql.NewSnapshot(axql.SnapshotInput{
		Now: now,
		SessionActivity: []axql.Row{
			{
				axql.SessionActivityFieldID:                      "s1",
				axql.SessionActivityFieldName:                    "worker-1",
				axql.SessionActivityFieldHarness:                 "codex",
				axql.SessionActivityFieldLastUserMessage:         "run tests",
				axql.SessionActivityFieldLastUserTimestamp:       tUser,
				axql.SessionActivityFieldLastAssistantMessage:    "all passed",
				axql.SessionActivityFieldLastAssistantTimestamp:  tAsst,
				axql.SessionActivityFieldLastUserOrigin:          "agent",
				axql.SessionActivityFieldLastUserSenderSessionID: "coord-1",
			},
			{
				axql.SessionActivityFieldID:      "s2",
				axql.SessionActivityFieldHarness: "claude",
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := axql.Eval(context.Background(), snap,
		"SELECT id, last_user_message, last_user_timestamp, last_assistant_message, last_assistant_timestamp, last_user_origin, last_user_sender_session_id FROM session_activity ORDER BY last_user_timestamp DESC",
		axql.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 2 {
		t.Fatalf("got %d rows, want 2", len(res.Rows))
	}
	if res.Rows[0].Values[0] != "s1" ||
		res.Rows[0].SessionKey != "s1" ||
		res.Rows[0].Values[1] != "run tests" ||
		!res.Rows[0].Values[2].(time.Time).Equal(tUser) ||
		res.Rows[0].Values[3] != "all passed" ||
		!res.Rows[0].Values[4].(time.Time).Equal(tAsst) ||
		res.Rows[0].Values[5] != "agent" ||
		res.Rows[0].Values[6] != "coord-1" {
		t.Fatalf("unexpected row[0]: %+v", res.Rows[0])
	}
	// s2 has NULL transcript fields and sorts LAST.
	if res.Rows[1].Values[0] != "s2" || res.Rows[1].SessionKey != "s2" || res.Rows[1].Values[1] != nil || res.Rows[1].Values[2] != nil {
		t.Fatalf("unexpected row[1]: %+v", res.Rows[1])
	}
}

func TestMessagesAndTranscriptCompletion(t *testing.T) {
	// FROM suggests all core tables and read-only views; UPDATE suggests only sessions.
	rFrom := axql.Complete("SELECT * FROM ", len("SELECT * FROM "))
	for _, want := range []string{"messages", "session_locations", "session_activity", "location_occupancy", "host_summary"} {
		if !slices.Contains(candidateLabels(rFrom), want) {
			t.Fatalf("FROM completion missing %q: %v", want, candidateLabels(rFrom))
		}
	}
	rUpd := axql.Complete("UPDATE ", len("UPDATE "))
	if !slices.Equal(candidateLabels(rUpd), []string{"sessions"}) {
		t.Fatalf("UPDATE completion must only suggest writable sessions: %v", candidateLabels(rUpd))
	}

	// Qualified field completion on messages.
	rMsg := axql.Complete("SELECT m.sen FROM messages AS m", len("SELECT m.sen"))
	if !slices.Contains(candidateLabels(rMsg), "sender_session_id") {
		t.Fatalf("messages qualified completion missing sender_session_id: %v", candidateLabels(rMsg))
	}

	// SELECT on session_activity suggests latest transcript fields.
	rActSel := axql.Complete("SELECT last_ FROM session_activity", len("SELECT last_"))
	for _, want := range []string{"last_user_message", "last_assistant_message", "last_user_origin", "last_user_sender_session_id"} {
		if !slices.Contains(candidateLabels(rActSel), want) {
			t.Fatalf("SELECT session_activity completion missing %q: %v", want, candidateLabels(rActSel))
		}
	}

	// SELECT on sessions must NOT suggest removed transcript fields.
	rSessSel := axql.Complete("SELECT last_ FROM sessions", len("SELECT last_"))
	if slices.Contains(candidateLabels(rSessSel), "last_user_message") {
		t.Fatalf("SELECT sessions completion must not include removed last_user_message: %v", candidateLabels(rSessSel))
	}
}
