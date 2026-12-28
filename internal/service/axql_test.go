package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/agentswitch-org/ax/internal/wire"
)

func withFixedAXQLClock(t *testing.T, start time.Time) *time.Time {
	t.Helper()
	cur := start.UTC()
	prev := axqlNowFunc
	axqlNowFunc = func() time.Time { return cur }
	t.Cleanup(func() { axqlNowFunc = prev })
	return &cur
}

type failingInventoryMux struct {
	*fakeMux
	invErr error
}

func (f *failingInventoryMux) Inventory() (mux.Inventory, error) {
	return mux.Inventory{}, f.invErr
}

func TestAXQLContractAndSupportMetadata(t *testing.T) {
	// Verify snake_case JSON wire contract for AXQLRequest.
	rawReq := `{"query":"SELECT id FROM sessions","page_size":25,"cursor":"c1","confirm":"u1"}`
	var req AXQLRequest
	if err := json.Unmarshal([]byte(rawReq), &req); err != nil {
		t.Fatalf("unmarshal AXQLRequest: %v", err)
	}
	if req.Query != "SELECT id FROM sessions" || req.PageSize != 25 || req.Cursor != "c1" || req.Confirm != "u1" {
		t.Fatalf("unexpected AXQLRequest: %+v", req)
	}

	// Verify snake_case JSON wire contract for AXQLResponse (including optional aggregated).
	resp := AXQLResponse{
		Kind:            "select",
		Entity:          "sessions",
		Aggregated:      true,
		Columns:         []string{"id", "status"},
		Rows:            [][]any{{"s1", "stopped"}},
		Keys:            []string{"grp:0123456789abcdef0123456789abcdef"},
		NextCursor:      "next-tok",
		Total:           2,
		Preview:         "preview text",
		Confirm:         "confirm-tok",
		RequiresConfirm: true,
		Action:          "archive",
		RequestedStatus: "closed",
		Applied:         1,
	}
	rawResp, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal AXQLResponse: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(rawResp, &obj); err != nil {
		t.Fatalf("unmarshal AXQLResponse map: %v", err)
	}
	for _, field := range []string{"columns", "rows", "keys", "entity", "aggregated", "next_cursor", "total", "preview", "applied", "confirm", "requires_confirm", "action", "requested_status"} {
		if _, ok := obj[field]; !ok {
			t.Fatalf("missing expected snake_case JSON field %q in %s", field, string(rawResp))
		}
	}
	if obj["aggregated"] != true {
		t.Fatalf("expected aggregated=true in %s", string(rawResp))
	}
	nonAggJSON, err := json.Marshal(AXQLResponse{Kind: "select", Entity: "sessions", Columns: []string{"id"}, Rows: [][]any{{"s1"}}})
	if err != nil {
		t.Fatalf("marshal non-aggregated AXQLResponse: %v", err)
	}
	if strings.Contains(string(nonAggJSON), `"aggregated"`) {
		t.Fatalf("non-aggregated response should omit aggregated field: %s", string(nonAggJSON))
	}

	// Verify support metadata distinguishes read-only vs writable surfaces.
	ro := AXQLSupportInfo(false)
	if !ro.Enabled || !ro.ReadOnly || ro.AllowWrite || len(ro.WritableEntities) != 0 || len(ro.AllowedUpdateStatuses) != 0 {
		t.Fatalf("read-only support metadata should advertise no writes: %+v", ro)
	}
	rw := AXQLSupportInfo(true)
	if !rw.Enabled || rw.ReadOnly || !rw.AllowWrite || !slices.Equal(rw.WritableEntities, []string{"sessions", "locations"}) || !slices.Equal(rw.AllowedUpdateStatuses, []string{"archived", "closed"}) {
		t.Fatalf("writable support metadata mismatch: %+v", rw)
	}

	// Verify AXQLParseLimits aligns parser LIMIT bound with MaxAXQLResultRows.
	lims := AXQLParseLimits()
	if lims.MaxLimit != MaxAXQLResultRows {
		t.Fatalf("AXQLParseLimits().MaxLimit = %d, want %d", lims.MaxLimit, MaxAXQLResultRows)
	}
	if lims.MaxQueryBytes != axql.DefaultLimits().MaxQueryBytes {
		t.Fatalf("AXQLParseLimits().MaxQueryBytes = %d, want %d", lims.MaxQueryBytes, axql.DefaultLimits().MaxQueryBytes)
	}

	// Verify typed error classification, JSON shape, and HTTP status mapping.
	errCases := []struct {
		err        error
		wantCode   string
		wantStatus int
	}{
		{ErrAXQLInvalid, string(AXQLErrInvalid), http.StatusBadRequest},
		{ErrAXQLLimitExceeded, string(AXQLErrLimitExceeded), http.StatusBadRequest},
		{ErrAXQLReadOnly, string(AXQLErrReadOnly), http.StatusForbidden},
		{ErrAXQLStaleCursor, string(AXQLErrStaleCursor), http.StatusConflict},
		{ErrAXQLStaleConfirm, string(AXQLErrStaleConfirm), http.StatusConflict},
		{ErrAXQLMutationRejected, string(AXQLErrMutationRejected), http.StatusConflict},
		{ErrAXQLPartial, string(AXQLErrPartial), http.StatusConflict},
		{ErrAXQLPeerUnavailable, string(AXQLErrPeerUnavailable), http.StatusServiceUnavailable},
	}
	for _, tc := range errCases {
		code, status, _, ok := ClassifyAXQLErr(tc.err)
		if !ok || code != tc.wantCode || status != tc.wantStatus {
			t.Fatalf("ClassifyAXQLErr(%v) = (%q, %d, %v), want (%q, %d, true)", tc.err, code, status, ok, tc.wantCode, tc.wantStatus)
		}
	}

	partialJSON, err := json.Marshal(&AXQLError{
		Category:   AXQLErrPartial,
		HTTPStatus: http.StatusConflict,
		Message:    "archived 1 of 2 session(s); 1 failed (s2)",
		Applied:    1,
		Failed:     []string{"s2"},
	})
	if err != nil {
		t.Fatalf("marshal partial AXQLError: %v", err)
	}
	var partialMap map[string]any
	if err := json.Unmarshal(partialJSON, &partialMap); err != nil {
		t.Fatalf("unmarshal partial AXQLError: %v", err)
	}
	if partialMap["code"] != string(AXQLErrPartial) || partialMap["applied"] != float64(1) {
		t.Fatalf("unexpected partial AXQLError JSON: %s", string(partialJSON))
	}
	failedList, ok := partialMap["failed"].([]any)
	if !ok || len(failedList) != 1 || failedList[0] != "s2" {
		t.Fatalf("unexpected partial AXQLError failed field: %s", string(partialJSON))
	}
}

func TestAXQLValidateBeforeScanAndBounds(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var cfgLoads, indexScans atomic.Int32
	svc := New(Options{
		LoadConfig: func() (config.Config, error) {
			cfgLoads.Add(1)
			return config.Config{Mux: "none"}, nil
		},
		IndexSessions: func(config.Config) []session.Session {
			indexScans.Add(1)
			return nil
		},
	})

	preScanCases := []struct {
		name           string
		req            AXQLRequest
		allowWrite     bool
		wantErr        error
		wantStatus     int
		allowCfgLookup bool
	}{
		{"empty_query", AXQLRequest{Query: "   "}, true, ErrAXQLInvalid, http.StatusBadRequest, false},
		{"nul_byte", AXQLRequest{Query: "SELECT id\x00 FROM sessions"}, true, ErrAXQLInvalid, http.StatusBadRequest, false},
		{"syntax_error", AXQLRequest{Query: "SELECT FROM"}, true, ErrAXQLInvalid, http.StatusBadRequest, false},
		{"unknown_entity", AXQLRequest{Query: "SELECT id FROM panes"}, true, ErrAXQLInvalid, http.StatusBadRequest, false},
		{"unknown_field", AXQLRequest{Query: "SELECT bogus FROM sessions"}, true, ErrAXQLInvalid, http.StatusBadRequest, false},
		{"type_mismatch_update", AXQLRequest{Query: "UPDATE sessions SET status = 'archived' WHERE live = 'yes'"}, true, ErrAXQLInvalid, http.StatusBadRequest, false},
		{"type_mismatch_select", AXQLRequest{Query: "SELECT DAYS(1.5) FROM sessions"}, true, ErrAXQLInvalid, http.StatusBadRequest, false},
		{"query_limit_exceeded", AXQLRequest{Query: fmt.Sprintf("SELECT id FROM sessions LIMIT %d", MaxAXQLResultRows+1)}, true, ErrAXQLLimitExceeded, http.StatusBadRequest, true},
		{"query_hard_limit_exceeded", AXQLRequest{Query: fmt.Sprintf("SELECT id FROM sessions LIMIT %d", config.MaxAllowedAXQLResultRows+1)}, true, ErrAXQLLimitExceeded, http.StatusBadRequest, false},
		{"negative_page_size", AXQLRequest{Query: "SELECT id FROM sessions", PageSize: -1}, true, ErrAXQLInvalid, http.StatusBadRequest, false},
		{"excessive_page_size", AXQLRequest{Query: "SELECT id FROM sessions", PageSize: MaxAXQLPageSize + 1}, true, ErrAXQLLimitExceeded, http.StatusBadRequest, false},
		{"confirm_on_select", AXQLRequest{Query: "SELECT id FROM sessions", Confirm: "axqlu1.abc.def"}, true, ErrAXQLInvalid, http.StatusBadRequest, false},
		{"cursor_on_update", AXQLRequest{Query: "UPDATE sessions SET status = 'archived' WHERE id = 's1'", Cursor: "axqlc1.abc.def"}, true, ErrAXQLInvalid, http.StatusBadRequest, false},
		{"page_size_on_update", AXQLRequest{Query: "UPDATE sessions SET status = 'archived' WHERE id = 's1'", PageSize: 10}, true, ErrAXQLInvalid, http.StatusBadRequest, false},
		{"readonly_update", AXQLRequest{Query: "UPDATE sessions SET status = 'archived' WHERE id = 's1'"}, false, ErrAXQLReadOnly, http.StatusForbidden, false},
		{"readonly_locations_update", AXQLRequest{Query: "UPDATE locations SET live = false WHERE id = 'k'"}, true, ErrAXQLInvalid, http.StatusBadRequest, false},
		{"non_updatable_field", AXQLRequest{Query: "UPDATE sessions SET title = 'hijack' WHERE id = 's1'"}, true, ErrAXQLInvalid, http.StatusBadRequest, false},
		{"update_missing_where", AXQLRequest{Query: "UPDATE sessions SET status = 'archived'"}, true, ErrAXQLInvalid, http.StatusBadRequest, false},
		{"bad_cursor", AXQLRequest{Query: "SELECT id FROM sessions", Cursor: "not-a-valid-cursor"}, true, ErrAXQLStaleCursor, http.StatusConflict, false},
		{"bad_confirm", AXQLRequest{Query: "UPDATE sessions SET status = 'archived' WHERE id = 's1'", Confirm: "not-a-valid-confirm"}, true, ErrAXQLStaleConfirm, http.StatusConflict, false},
	}

	for _, tc := range preScanCases {
		t.Run(tc.name, func(t *testing.T) {
			cfgLoads.Store(0)
			indexScans.Store(0)
			_, err := svc.AXQL(context.Background(), tc.req, tc.allowWrite)
			if err == nil {
				t.Fatalf("expected error %v, got nil", tc.wantErr)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("got error %v, want errors.Is(_, %v)", err, tc.wantErr)
			}
			_, status, _, ok := ClassifyAXQLErr(err)
			if !ok || status != tc.wantStatus {
				t.Fatalf("ClassifyAXQLErr(%v) status=%d ok=%v, want %d", err, status, ok, tc.wantStatus)
			}
			if got := indexScans.Load(); got != 0 {
				t.Fatalf("validation scanned sessions %d time(s); must validate before scan", got)
			}
			if !tc.allowCfgLookup && cfgLoads.Load() != 0 {
				t.Fatalf("validation loaded config %d time(s); must validate before config load", cfgLoads.Load())
			}
		})
	}

	// SELECT follows SQLite affinity, not the stricter mutation grammar.
	res, err := svc.AXQL(t.Context(), AXQLRequest{Query: "SELECT 1 = 'yes' AS mismatch"}, false)
	if err != nil || res.Total != 1 || res.Rows[0][0] != int64(0) {
		t.Fatalf("native SQLite comparison: %+v err=%v", res.Rows, err)
	}

	// Bounded result with no silent truncation: exceeding MaxAXQLResultRows fails loudly.
	const overflowCount = MaxAXQLResultRows + 1
	bigRows := make([]session.Session, overflowCount)
	for i := range overflowCount {
		bigRows[i] = session.Session{
			Details: session.Details{
				ID:      fmt.Sprintf("sess-%05d", i),
				Harness: "claude",
			},
		}
	}
	bigSvc := New(Options{
		LoadConfig:    func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
		IndexSessions: func(config.Config) []session.Session { return bigRows },
	})
	if _, err := bigSvc.AXQL(context.Background(), AXQLRequest{Query: "SELECT id FROM sessions"}, false); !errors.Is(err, ErrAXQLLimitExceeded) {
		t.Fatalf("expected ErrAXQLLimitExceeded for unbounded %d-row result, got %v", overflowCount, err)
	}
	// Explicit LIMIT within bounds succeeds with exact count.
	bounded, err := bigSvc.AXQL(context.Background(), AXQLRequest{Query: "SELECT id FROM sessions ORDER BY id LIMIT 10"}, false)
	if err != nil || bounded.Total != 10 || len(bounded.Rows) != 10 || bounded.HasMore {
		t.Fatalf("bounded LIMIT query failed: resp=%+v err=%v", bounded, err)
	}

	// UPDATE matching more than MaxAXQLUpdateRows fails loudly (no silent truncation).
	if _, err := bigSvc.AXQL(context.Background(), AXQLRequest{Query: "UPDATE sessions SET status = 'archived' WHERE harness = 'claude'"}, true); !errors.Is(err, ErrAXQLLimitExceeded) {
		t.Fatalf("expected ErrAXQLLimitExceeded for oversized UPDATE, got %v", err)
	}
}

func TestAXQLSessionsSnapshotSemanticsAndPickerParity(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	workDir := t.TempDir()
	// Picker activity expires relative to wall time, independently of AXQL's clock.
	base := time.Now().UTC().Truncate(time.Second)
	withFixedAXQLClock(t, base)

	fullUUID := "019cc000-0000-7000-8000-000000000001"
	archivedID := "019cc000-0000-7000-8000-000000000002"
	clocklessID := "019cc000-0000-7000-8000-000000000003"

	loc := mux.Location{Instance: "tmux-inst", SessionID: "$1", Session: "work", WindowID: "@1", Window: "agent"}
	shellLoc := mux.Location{Instance: "tmux-inst", SessionID: "$1", Session: "work", WindowID: "@2", Window: "zsh"}

	sessions := []session.Session{
		{
			Details: session.Details{
				ID:      fullUUID,
				Harness: "claude",
				Name:    "Custom Name",
				Title:   "Original transcript title",
				Dir:     workDir,
				Model:   "claude-sonnet-4",
				Labels:  []string{"project=alpha", "env=dev"},
				Last:    base.Add(-2 * time.Hour),
				InTok:   1200,
				OutTok:  400,
			},
			Format:     "claude",
			TurnState:  "working",
			TurnAt:     base.Add(-2 * time.Minute), // newer than Last -> picker Updated uses TurnAt!
			LastOpened: base.Add(-1 * time.Minute), // newer than TurnAt, must NOT affect Updated!
			Created:    base.Add(-5 * time.Hour),
		},
		{
			Details: session.Details{
				ID:         archivedID,
				Harness:    "codex",
				Title:      "Fallback title description",
				Archived:   true,
				ArchivedAt: base.Add(-30 * time.Minute),
				Last:       base.Add(-3 * time.Hour),
			},
			Format: "codex",
		},
		{
			// Clockless, unnamed, untitled session: nullable fields must be NULL (never LastOpened).
			Details: session.Details{
				ID:      clocklessID,
				Harness: "pi",
			},
			Format:     "pi",
			LastOpened: base.Add(-5 * time.Minute),
		},
	}

	fm := &fakeMux{
		active: true,
		inv: mux.Inventory{
			Scope:    "tmux:axql-parity",
			Complete: true,
			Origin:   loc,
			Windows: map[string]mux.LocationRecord{
				loc.Key():      {Location: loc, Agents: []string{fullUUID}},
				shellLoc.Key(): {Location: shellLoc},
			},
			Panes: []mux.Pane{
				{ID: "%1", SessionID: fullUUID, Locator: "work:1.0", Location: loc, Cmd: "claude", Agent: "claude", SessionVerified: true},
				{ID: "%2", Locator: "work:2.0", Location: shellLoc, Cmd: "zsh"}, // non-agent pane!
			},
			LiveSessions: map[string]mux.Pane{
				fullUUID: {ID: "%1", SessionID: fullUUID, Locator: "work:1.0", Location: loc, Cmd: "claude", Agent: "claude", SessionVerified: true},
			},
		},
	}

	svc := New(Options{
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.Mux = "tmux"
			return cfg, nil
		},
		Mux:           fm,
		IndexSessions: func(config.Config) []session.Session { return slices.Clone(sessions) },
	})

	// Project without id/key to prove Keys stays aligned independent of projection.
	res, err := svc.AXQL(context.Background(), AXQLRequest{
		Query: `SELECT harness, description, title, name, status, archived, project, updated_timestamp, host FROM sessions ORDER BY id`,
	}, false)
	if err != nil {
		t.Fatalf("AXQL SELECT sessions: %v", err)
	}
	if res.Entity != "sessions" || res.Total != 3 || len(res.Rows) != 3 {
		t.Fatalf("unexpected sessions result (must include archived and exclude non-agent zsh pane): %+v", res)
	}
	wantKeys := []string{fullUUID, archivedID, clocklessID}
	if !slices.Equal(res.Keys, wantKeys) {
		t.Fatalf("Keys = %v, want preserved full IDs %v", res.Keys, wantKeys)
	}
	if !slices.Equal(res.SessionKeys, wantKeys) {
		t.Fatalf("SessionKeys = %v, want %v", res.SessionKeys, wantKeys)
	}

	// Row 0: fullUUID -> description uses Name, title stays distinct, Updated matches picker ActivityTime (TurnAt, not LastOpened).
	r0 := res.Rows[0]
	if r0[0] != "claude" || r0[1] != "Custom Name" || r0[2] != "Original transcript title" || r0[3] != "Custom Name" || r0[4] != "working" || r0[5] != false || r0[6] != "alpha" || r0[8] != nil {
		t.Fatalf("unexpected row 0: %#v", r0)
	}
	wantUpdated := view.ActivityTime(sessions[0], view.RowMeta{})
	gotUpdated, ok := r0[7].(time.Time)
	if !ok || !gotUpdated.Equal(wantUpdated) {
		t.Fatalf("updated_timestamp = %v, want picker ActivityTime %v", r0[7], wantUpdated)
	}

	// Row 1: archivedID -> included in Sessions, description falls back to title, name is NULL, status is 'archived'.
	r1 := res.Rows[1]
	if r1[1] != "Fallback title description" || r1[2] != "Fallback title description" || r1[3] != nil || r1[4] != "archived" || r1[5] != true {
		t.Fatalf("unexpected archived row 1: %#v", r1)
	}

	// Row 2: clocklessID -> description, title, name, updated_timestamp, host are all NULL.
	r2 := res.Rows[2]
	if r2[1] != nil || r2[2] != nil || r2[3] != nil || r2[4] != "stopped" || r2[7] != nil || r2[8] != nil {
		t.Fatalf("expected NULLs for clockless unnamed session, got %#v", r2)
	}

	snap, err := svc.Snapshot(t.Context(), ListOptions{IncludeArchived: true, ExcludeNonAgent: true})
	if err != nil || len(snap.Sessions) != len(res.Keys) {
		t.Fatalf("inventory and AXQL disagree: %+v %v", snap.Sessions, err)
	}
	for i, key := range res.Keys {
		j := slices.IndexFunc(snap.Sessions, func(s SessionView) bool { return s.Key == key })
		if j < 0 || snap.Sessions[j].Archived != res.Rows[i][5] {
			t.Fatalf("inventory lost Session or archive state for %s", key)
		}
	}
	if _, err := os.Stat(axdir.StatePath("first-seen")); !os.IsNotExist(err) {
		t.Fatalf("read-only projection recorded picker observations: %v", err)
	}

	// Confirm SQL IS NULL filtering works on nullable fields.
	nullRes, err := svc.AXQL(context.Background(), AXQLRequest{
		Query: `SELECT id FROM sessions WHERE updated_timestamp IS NULL AND description IS NULL AND host IS NULL`,
	}, false)
	if err != nil || len(nullRes.Rows) != 1 || nullRes.Rows[0][0] != clocklessID {
		t.Fatalf("IS NULL query failed: resp=%+v err=%v", nullRes, err)
	}
}

func TestAXQLLocationsReadOnlyIncludingEmptyAndOpaqueKeys(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	withFixedAXQLClock(t, base)

	secretSocket := "/private/tmp/secret-tmux-socket-501/default"
	activeLoc := mux.Location{Instance: secretSocket, SessionID: "$1", Session: "work", WindowID: "@1", Window: "agent"}
	emptyTarget := mux.Location{Instance: secretSocket, SessionID: "$1", Session: "work", WindowID: "@2", Window: "empty-tab"}
	shellTarget := mux.Location{Instance: secretSocket, SessionID: "$1", Session: "work", WindowID: "@3", Window: "shell-tab"}
	emptyParent := mux.Location{Instance: secretSocket, SessionID: "$2", Session: "scratch-space"}
	closedLoc := mux.Location{Instance: secretSocket, SessionID: "$9", Session: "legacy", WindowID: "@9", Window: "old-tab"}

	scope := "tmux:axql-locations"
	// Seed one closed historical location in this isolated temp state dir.
	if _, err := mux.EditLocationHistory(scope, func(records map[string]mux.LocationRecord) bool {
		records[closedLoc.Key()] = mux.LocationRecord{
			Location: closedLoc,
			LastSeen: base.Add(-4 * time.Hour),
			Agents:   []string{"stopped-old"},
		}
		return true
	}); err != nil {
		t.Fatalf("seed location history: %v", err)
	}

	fm := &fakeMux{
		active: true,
		inv: mux.Inventory{
			Scope:    scope,
			Complete: true,
			Origin:   activeLoc,
			Windows: map[string]mux.LocationRecord{
				activeLoc.Key():   {Location: activeLoc, WindowIndex: 1, LastSeen: base, Agents: []string{"s-live"}},
				emptyTarget.Key(): {Location: emptyTarget, WindowIndex: 2, LastSeen: base},
				shellTarget.Key(): {Location: shellTarget, WindowIndex: 3, LastSeen: base},
				emptyParent.Key(): {Location: emptyParent, LastSeen: base},
			},
			Panes: []mux.Pane{
				{ID: "%1", SessionID: "s-live", Locator: "work:1.0", Location: activeLoc, Cmd: "claude", Agent: "claude", SessionVerified: true},
				{ID: "%3", Locator: "work:3.0", Location: shellTarget, Cmd: "zsh"},
			},
			LiveSessions: map[string]mux.Pane{
				"s-live": {ID: "%1", SessionID: "s-live", Locator: "work:1.0", Location: activeLoc, Cmd: "claude", Agent: "claude", SessionVerified: true},
			},
		},
	}
	svc := New(Options{
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.Mux = "tmux"
			return cfg, nil
		},
		Mux: fm,
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: "s-live", Harness: "claude"}}}
		},
	})

	// Project WITHOUT key/instance to verify Keys are opaque and never leak socket paths or NUL bytes.
	res, err := svc.AXQL(context.Background(), AXQLRequest{
		Query: `SELECT name, live, kind, shell_only, session_count, pane_count FROM locations ORDER BY name`,
	}, false)
	if err != nil {
		t.Fatalf("AXQL SELECT locations: %v", err)
	}
	if res.Entity != "locations" || res.Total != 5 || len(res.Rows) != 5 || len(res.Keys) != 5 || len(res.SessionKeys) != 0 {
		t.Fatalf("expected 5 locations with no session_keys (active, empty concrete, shell concrete, empty parent, closed), got total=%d rows=%d keys=%d session_keys=%v", res.Total, len(res.Rows), len(res.Keys), res.SessionKeys)
	}

	rawJSON, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawJSON), secretSocket) || strings.Contains(string(rawJSON), `\u0000`) {
		t.Fatalf("opaque location response leaked raw socket path or NUL byte: %s", string(rawJSON))
	}

	byName := make(map[string]int, len(res.Rows))
	for i, row := range res.Rows {
		name, _ := row[0].(string)
		byName[name] = i
		k := res.Keys[i]
		if !strings.HasPrefix(k, "loc:") || len(k) != len("loc:")+32 || strings.ContainsAny(k, "\x00/") {
			t.Fatalf("location key %q is not opaque loc:<32-hex>", k)
		}
	}

	// Verify empty concrete, shell-only concrete, empty parent, and closed location rows.
	if row := res.Rows[byName["empty-tab"]]; row[1] != true || row[2] != "concrete" || row[3] != false || row[4] != int64(0) || row[5] != int64(0) {
		t.Fatalf("unexpected empty-tab row: %#v", row)
	}
	if row := res.Rows[byName["shell-tab"]]; row[1] != true || row[2] != "concrete" || row[3] != true || row[4] != int64(0) || row[5] != int64(1) {
		t.Fatalf("unexpected shell-tab row: %#v", row)
	}
	if row := res.Rows[byName["scratch-space"]]; row[1] != true || row[2] != "parent" || row[4] != int64(0) {
		t.Fatalf("unexpected empty parent row: %#v", row)
	}
	if row := res.Rows[byName["old-tab"]]; row[1] != false || row[2] != "concrete" || row[4] != int64(1) || row[5] != nil {
		t.Fatalf("unexpected closed location row: %#v", row)
	}

	inventory, err := svc.Locations(t.Context())
	if err != nil || len(inventory.Locations) != len(res.Keys) {
		t.Fatalf("inventory: %+v %v", inventory, err)
	}
	for _, loc := range inventory.Locations {
		i, ok := byName[loc.DisplayName]
		if !ok || loc.AXQLKey != res.Keys[i] || loc.Live != res.Rows[i][1] || loc.ShellOnly != res.Rows[i][3] || loc.Key != locationFromView(loc).Key() {
			t.Fatalf("inventory and query disagree on %q: %+v", loc.DisplayName, loc)
		}
	}
	closed, err := svc.AXQL(t.Context(), AXQLRequest{Query: "SELECT updated_timestamp FROM locations WHERE NOT live"}, false)
	if err != nil || len(closed.Rows) != 1 || closed.Rows[0][0] != base.Add(-4*time.Hour) || closed.Keys[0] != res.Keys[byName["old-tab"]] {
		t.Fatalf("closed Location lost retained identity or timestamp: %+v %v", closed, err)
	}

	// Verify sessions.location_id matches the opaque Location key.
	wantActiveKey := AXQLLocationKey("", activeLoc.Key())
	if res.Keys[byName["agent"]] != wantActiveKey {
		t.Fatalf("active location key = %q, want %q", res.Keys[byName["agent"]], wantActiveKey)
	}
	sessRes, err := svc.AXQL(context.Background(), AXQLRequest{
		Query: fmt.Sprintf(`SELECT id, location_id FROM sessions WHERE location_id = '%s'`, wantActiveKey),
	}, false)
	if err != nil || len(sessRes.Rows) != 1 || sessRes.Rows[0][0] != "s-live" {
		t.Fatalf("join by opaque location_id failed: resp=%+v err=%v", sessRes, err)
	}

	// SELECT * and SELECT instance FROM locations must NEVER leak local mux socket paths.
	wantInst := AXQLLocationInstance("", secretSocket)
	if !strings.HasPrefix(wantInst, "inst:") || len(wantInst) != len("inst:")+24 || strings.Contains(wantInst, secretSocket) {
		t.Fatalf("unexpected opaque instance format: %q", wantInst)
	}
	starRes, err := svc.AXQL(context.Background(), AXQLRequest{Query: `SELECT * FROM locations ORDER BY name`}, false)
	if err != nil || len(starRes.Rows) != 5 {
		t.Fatalf("SELECT * FROM locations failed: resp=%+v err=%v", starRes, err)
	}
	starJSON, err := json.Marshal(starRes)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(starJSON), secretSocket) || strings.Contains(string(starJSON), `\u0000`) {
		t.Fatalf("SELECT * FROM locations leaked raw socket path or NUL byte: %s", string(starJSON))
	}
	instRes, err := svc.AXQL(context.Background(), AXQLRequest{Query: `SELECT instance FROM locations ORDER BY name`}, false)
	if err != nil || len(instRes.Rows) != 5 {
		t.Fatalf("SELECT instance FROM locations failed: resp=%+v err=%v", instRes, err)
	}
	for i, row := range instRes.Rows {
		if row[0] != wantInst {
			t.Fatalf("locations row %d instance = %#v, want deterministic opaque %q", i, row[0], wantInst)
		}
	}
}

func TestInventoryAXQLLocationCorrelation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	const socket = "/private/tmp/fixture/sensitive.sock"
	// Same Session, parent and window IDs on all three hosts. The peer also
	// has a second viewer which must not override its preferred Target.
	loc := mux.Location{Instance: socket, SessionID: "$1", Session: "work", WindowID: "@1", Window: "main"}
	second := loc
	second.WindowID, second.Window = "@2", "other"
	pane := mux.Pane{ID: "%1", SessionID: "shared", SessionVerified: true, Agent: "claude", Cmd: "claude", Locator: "work:1.0", Location: loc}
	fm := &fakeMux{active: true, inv: mux.Inventory{
		Scope: "tmux:projection", Complete: true, Origin: loc, Panes: []mux.Pane{pane},
		Windows:      map[string]mux.LocationRecord{loc.Key(): {Location: loc, Agents: []string{pane.SessionID}}},
		LiveSessions: map[string]mux.Pane{pane.SessionID: pane},
	}}
	cfg := config.Config{NodeID: "here", Mux: "tmux", Hosts: []config.Host{{Name: "east", Transport: "ssh east"}, {Name: "west", Transport: "ssh west"}}}
	svc := New(Options{
		Mux:        fm,
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: pane.SessionID, Harness: pane.Agent}}}
		},
		FetchPeer: func(_ context.Context, host config.Host) (wire.Report, error) {
			rep := wire.Report{SchemaVersion: wire.SchemaVersion, NodeID: host.Name, Hostname: host.Name,
				Sessions: []wire.Session{{
					Details: session.Details{ID: pane.SessionID, Harness: pane.Agent},
					Runtime: state.Runtime{State: state.Live, ManagedRunID: "generation"}, Managed: true,
					LocationKeys: []string{loc.Key(), second.Key()}, PreferredLocationKey: loc.Key(),
				}},
			}
			for _, l := range []mux.Location{loc, second} {
				rep.Locations = append(rep.Locations, wire.Location{Mux: "tmux", Instance: l.Instance, SessionID: l.SessionID, Session: l.Session,
					WindowID: l.WindowID, Window: l.Window, Agents: []string{pane.SessionID}})
			}
			return rep, nil
		},
	})
	ctx := t.Context()
	query := func(q string) AXQLResponse {
		t.Helper()
		got, err := svc.AXQL(ctx, AXQLRequest{Query: q}, false)
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(got)
		if err != nil || strings.Contains(string(data), socket) || strings.Contains(string(data), `\u0000`) {
			t.Fatalf("query disclosed a native address: %s %v", data, err)
		}
		return got
	}
	locations := query("SELECT id, host, path, instance, session_count FROM locations")
	sessions := query("SELECT id, location_id, preferred_location_id, location, managed, display_phase FROM sessions")
	snap, err := svc.Snapshot(ctx, ListOptions{})
	if err != nil || len(snap.Locations) != 5 || len(locations.Keys) != 5 || len(locations.SessionKeys) != 0 ||
		len(snap.Sessions) != 3 || len(sessions.Keys) != 3 || !slices.Equal(sessions.SessionKeys, sessions.Keys) {
		t.Fatalf("inventory: %+v locations=%v sessions=%v session_keys=%v err=%v", snap, locations.Keys, sessions.Keys, sessions.SessionKeys, err)
	}

	byNative := make(map[string]string)
	for _, lv := range snap.Locations {
		i := slices.Index(locations.Keys, lv.AXQLKey)
		if i < 0 || lv.AXQLKey == "" || locations.Rows[i][0] != lv.AXQLKey || locations.Rows[i][2] != lv.DisplayPath ||
			locations.Rows[i][4] != int64(1) || lv.Key != locationFromView(lv).Key() {
			t.Fatalf("Location did not correlate: %+v rows=%v", lv, locations.Rows)
		}
		if slices.Index(locations.Keys[i+1:], lv.AXQLKey) >= 0 || byNative[lv.Key] != "" {
			t.Fatalf("duplicate Location identity for %q", lv.Key)
		}
		byNative[lv.Key] = lv.AXQLKey
	}
	for _, sv := range snap.Sessions {
		i := slices.Index(sessions.Keys, sv.Key)
		if i < 0 || sessions.Rows[i][1] != byNative[sv.LocationKey] || sessions.Rows[i][3] != sv.LocationPath ||
			sessions.Rows[i][4] != sv.Managed || sessions.Rows[i][5] != sv.DisplayPhase {
			t.Fatalf("Session did not correlate: %+v rows=%v", sv, sessions.Rows)
		}
		if sv.Host == "" {
			if sv.LocationKey != loc.Key() || sv.PaneID != pane.ID || sessions.Rows[i][2] != nil {
				t.Fatalf("peer displaced local owner: %+v", sv)
			}
		} else if want := sv.Host + "::" + loc.Key(); sv.LocationKey != want || sv.PreferredLocationKey != want || sessions.Rows[i][2] != byNative[want] || sv.PaneID != "" {
			t.Fatalf("wrong peer viewer: %+v", sv)
		}
	}

	native := "east::" + second.Key()
	filtered, err := svc.Snapshot(ctx, ListOptions{LocationKey: native})
	if err != nil || len(filtered.Sessions) != 1 || filtered.Sessions[0].Key != "east/shared" || filtered.Sessions[0].LocationKey != native ||
		filtered.Sessions[0].PreferredLocationKey != "east::"+loc.Key() {
		t.Fatalf("filtered peer changed preference: %+v %v", filtered.Sessions, err)
	}
	if opaque, err := svc.Snapshot(ctx, ListOptions{LocationKey: byNative[native]}); err != nil || len(opaque.Sessions) != 0 {
		t.Fatalf("opaque key became a native selector: %+v %v", opaque.Sessions, err)
	}

	// Test the JSON contract, not just the Go fields: an event's Location
	// keys must be usable by the same client as both inventory endpoints.
	list, err := svc.Locations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	initial := diffSnapshots(nil, &snap)
	previous := snap
	previous.Locations = nil
	delta := diffSnapshots(&previous, &snap)
	if len(initial) != 1 || len(delta) != 1 || delta[0].Type != EventLocationUpdated {
		t.Fatalf("unexpected inventory events: %v %v", initial, delta)
	}
	for _, payload := range []any{snap, list, initial[0].Snapshot, delta[0].Snapshot} {
		data, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		var wireView struct {
			Locations []struct {
				Key     string `json:"key"`
				AXQLKey string `json:"axql_key"`
			} `json:"locations"`
		}
		if err := json.Unmarshal(data, &wireView); err != nil || len(wireView.Locations) != len(byNative) {
			t.Fatalf("missing wire Locations: %v", err)
		}
		for _, l := range wireView.Locations {
			if l.AXQLKey == "" || l.AXQLKey != byNative[l.Key] {
				t.Fatalf("wire Location changed identity: %+v", l)
			}
		}
	}
}

func TestAXQLHostScopingAndPeerAccess(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	localNodeID := "node-local-test"

	var fetchCalls atomic.Int32
	cfgFn := func() (config.Config, error) {
		return config.Config{
			NodeID: localNodeID,
			Mux:    "none",
			Hosts: []config.Host{
				{Name: "worker-a", Transport: "ssh worker-a"},
				{Name: "self-alias", Transport: "ssh self-alias"},
			},
		}, nil
	}
	indexFn := func(config.Config) []session.Session {
		return []session.Session{
			{Details: session.Details{ID: "local-1", Harness: "claude", Title: "Local task"}},
		}
	}
	fetchFn := func(_ context.Context, h config.Host) (wire.Report, error) {
		fetchCalls.Add(1)
		if h.Name == "self-alias" {
			return wire.Report{
				SchemaVersion: wire.SchemaVersion,
				NodeID:        localNodeID, // must be suppressed as "self"
				Hostname:      "self-alias",
				Sessions:      []wire.Session{{Details: session.Details{ID: "dup-self", Harness: "claude"}}},
			}, nil
		}
		return wire.Report{
			SchemaVersion: wire.SchemaVersion,
			NodeID:        "node-worker-a",
			Hostname:      "worker-a",
			ActiveMuxes:   []string{"tmux"},
			Sessions: []wire.Session{
				{Details: session.Details{ID: "rem-1", Harness: "codex", Title: "Peer task"}},
				// Multi-hop forwarded session must be dropped.
				{Details: session.Details{ID: "worker-b/hop-1", Harness: "claude"}},
			},
			Locations: []wire.Location{
				{
					Instance:    "tmux:default",
					SessionID:   "$1",
					Session:     "work",
					WindowID:    "@1",
					Window:      "empty-peer",
					DisplayName: "empty-peer",
					DisplayPath: "work / empty-peer",
				},
			},
		}, nil
	}

	// Cold first AXQL call warms authorized SSH peers synchronously with NO prior Snapshot polling.
	fedSvc := New(Options{LoadConfig: cfgFn, IndexSessions: indexFn, FetchPeer: fetchFn})
	fedRes, err := fedSvc.AXQL(context.Background(), AXQLRequest{
		Query:    `SELECT id, host FROM sessions ORDER BY id`,
		PageSize: 1,
	}, false)
	if err != nil {
		t.Fatalf("cold federated AXQL: %v", err)
	}
	if fedRes.Total != 2 || !fedRes.HasMore || fedRes.NextCursor == "" {
		t.Fatalf("expected 2 authorized sessions (local + worker-a) on cold first call, got %+v", fedRes)
	}
	if got := fetchCalls.Load(); got != 2 {
		t.Fatalf("cold first AXQL made %d peer fetch calls, want 2 (one per configured host)", got)
	}

	// In-process page 2 reuses cached snapshot and warm peers without re-dialing.
	fedPage2, err := fedSvc.AXQL(context.Background(), AXQLRequest{
		Query:  `SELECT id, host FROM sessions ORDER BY id`,
		Cursor: fedRes.NextCursor,
	}, false)
	if err != nil {
		t.Fatalf("federated page 2: %v", err)
	}
	if got := fetchCalls.Load(); got != 2 {
		t.Fatalf("in-process page 2 re-dialed peers: fetchCalls=%d, want 2", got)
	}
	allKeys := append(slices.Clone(fedRes.Keys), fedPage2.Keys...)
	if !slices.Equal(allKeys, []string{"local-1", "worker-a/rem-1"}) {
		t.Fatalf("federated keys = %v, want [local-1 worker-a/rem-1]", allKeys)
	}

	// Cross-process page 2 on a fresh cold Service warms peers (including self-alias suppression)
	// before comparing scopeHash and succeeds with exact page 2.
	fedSvc2 := New(Options{LoadConfig: cfgFn, IndexSessions: indexFn, FetchPeer: fetchFn})
	crossPage2, err := fedSvc2.AXQL(context.Background(), AXQLRequest{
		Query:  `SELECT id, host FROM sessions ORDER BY id`,
		Cursor: fedRes.NextCursor,
	}, false)
	if err != nil || !slices.Equal(crossPage2.Keys, []string{"worker-a/rem-1"}) {
		t.Fatalf("cross-process federated page 2 failed: resp=%+v err=%v", crossPage2, err)
	}

	// Peer empty location is visible to federated service without re-dialing warm cache.
	beforeLocCalls := fetchCalls.Load()
	locRes, err := fedSvc.AXQL(context.Background(), AXQLRequest{
		Query: `SELECT name, host, remote, session_count FROM locations`,
	}, false)
	if err != nil || len(locRes.Rows) != 1 || locRes.Rows[0][0] != "empty-peer" || locRes.Rows[0][1] != "worker-a" || locRes.Rows[0][2] != true || locRes.Rows[0][3] != int64(0) {
		t.Fatalf("unexpected peer locations: resp=%+v err=%v", locRes, err)
	}
	if fetchCalls.Load() != beforeLocCalls {
		t.Fatalf("locations query re-dialed already-warm peers")
	}

	// LocalOnly service sees ONLY local sessions, zero peer locations, and makes ZERO network fetches.
	var localFetchCalls atomic.Int32
	localSvc := New(Options{
		LoadConfig:    cfgFn,
		IndexSessions: indexFn,
		FetchPeer: func(ctx context.Context, h config.Host) (wire.Report, error) {
			localFetchCalls.Add(1)
			return fetchFn(ctx, h)
		},
		LocalOnly: true,
	})
	localRes, err := localSvc.AXQL(context.Background(), AXQLRequest{
		Query: `SELECT id, host FROM sessions ORDER BY id`,
	}, false)
	if err != nil || localRes.Total != 1 || !slices.Equal(localRes.Keys, []string{"local-1"}) {
		t.Fatalf("localOnly service leaked peers: resp=%+v err=%v", localRes, err)
	}
	if localFetchCalls.Load() != 0 {
		t.Fatalf("localOnly service dialed peer %d times, want 0", localFetchCalls.Load())
	}
	// Cursor from federated service MUST NOT authorize or work on LocalOnly service.
	if _, err := localSvc.AXQL(context.Background(), AXQLRequest{
		Query:  `SELECT id, host FROM sessions ORDER BY id`,
		Cursor: fedRes.NextCursor,
	}, false); !errors.Is(err, ErrAXQLStaleCursor) {
		t.Fatalf("expected ErrAXQLStaleCursor across host scopes, got %v", err)
	}
	if localFetchCalls.Load() != 0 {
		t.Fatalf("localOnly cursor rejection dialed peer %d times, want 0", localFetchCalls.Load())
	}
}

func TestAXQLPeerWarmingPolicyCoalescingAndBackoff(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	localNodeID := "node-local-warm"
	indexFn := func(config.Config) []session.Session {
		return []session.Session{{Details: session.Details{ID: "local-1", Harness: "claude"}}}
	}

	// 1. Concurrent cold AXQL calls coalesce SSH warming to a single fetch per peer.
	t.Run("coalesce_concurrent_cold_warm", func(t *testing.T) {
		var calls atomic.Int32
		started := make(chan struct{})
		release := make(chan struct{})
		svc := New(Options{
			LoadConfig: func() (config.Config, error) {
				return config.Config{
					NodeID: localNodeID,
					Mux:    "none",
					Hosts:  []config.Host{{Name: "peer-1", Transport: "ssh peer-1"}},
				}, nil
			},
			IndexSessions: indexFn,
			FetchPeer: func(ctx context.Context, h config.Host) (wire.Report, error) {
				if calls.Add(1) == 1 {
					close(started)
				}
				select {
				case <-release:
				case <-ctx.Done():
					return wire.Report{}, ctx.Err()
				}
				return wire.Report{
					SchemaVersion: wire.SchemaVersion,
					NodeID:        "node-peer-1",
					Hostname:      h.Name,
					Sessions:      []wire.Session{{Details: session.Details{ID: "p1", Harness: "codex"}}},
				}, nil
			},
		})

		errs := make(chan error, 3)
		totals := make(chan int, 3)
		var wg sync.WaitGroup
		wg.Go(func() {
			r, err := svc.AXQL(context.Background(), AXQLRequest{Query: `SELECT id FROM sessions ORDER BY id`}, false)
			errs <- err
			totals <- r.Total
		})
		<-started
		for range 2 {
			wg.Go(func() {
				r, err := svc.AXQL(context.Background(), AXQLRequest{Query: `SELECT id FROM sessions ORDER BY id`}, false)
				errs <- err
				totals <- r.Total
			})
		}
		time.Sleep(25 * time.Millisecond)
		close(release)
		wg.Wait()
		close(errs)
		close(totals)

		for err := range errs {
			if err != nil {
				t.Fatalf("coalesced AXQL failed: %v", err)
			}
		}
		for total := range totals {
			if total != 2 {
				t.Fatalf("coalesced AXQL total=%d, want 2", total)
			}
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("concurrent cold AXQL calls made %d peer fetches, want 1", got)
		}
	})

	// 2. Offline peers are omitted by default; an explicit selection never falls back.
	t.Run("offline_peer_omitted_and_respects_backoff", func(t *testing.T) {
		var calls atomic.Int32
		cfgFn := func() (config.Config, error) {
			return config.Config{
				NodeID: localNodeID,
				Mux:    "none",
				Hosts:  []config.Host{{Name: "offline-box", Transport: "ssh offline-box"}},
			}, nil
		}
		fetchErr := func(context.Context, config.Host) (wire.Report, error) {
			calls.Add(1)
			return wire.Report{}, errors.New("connection refused")
		}
		svc := New(Options{LoadConfig: cfgFn, IndexSessions: indexFn, FetchPeer: fetchErr})
		first, err := svc.AXQL(context.Background(), AXQLRequest{Query: `SELECT id FROM sessions`}, false)
		if err != nil || !slices.Equal(first.Keys, []string{"local-1"}) {
			t.Fatalf("offline default: keys=%v err=%v", first.Keys, err)
		}
		_, err = svc.AXQL(context.Background(), AXQLRequest{Query: `SELECT id FROM sessions`, Peer: "offline-box"}, false)
		if !errors.Is(err, ErrAXQLPeerUnavailable) {
			t.Fatalf("expected ErrAXQLPeerUnavailable for offline peer, got %v", err)
		}
		ae, ok := AsAXQLError(err)
		if !ok || ae.Category != AXQLErrPeerUnavailable || ae.HTTPStatus != http.StatusServiceUnavailable || !slices.Equal(ae.Rejected, []string{"offline-box"}) {
			t.Fatalf("unexpected peer unavailable AXQLError: %#v", ae)
		}
		if calls.Load() != 1 {
			t.Fatalf("expected 1 fetch attempt, got %d", calls.Load())
		}
		// Immediate retry must not hammer the offline peer inside backoff.
		if retry, err := svc.AXQL(context.Background(), AXQLRequest{Query: `SELECT id FROM sessions`}, false); err != nil || !slices.Equal(retry.Keys, first.Keys) {
			t.Fatalf("retry during backoff: keys=%v err=%v", retry.Keys, err)
		}
		if calls.Load() != 1 {
			t.Fatalf("retry during backoff re-dialed offline peer: calls=%d, want 1", calls.Load())
		}

		// LocalOnly succeeds with local rows and zero peer fetches even when offline peer is configured.
		var localCalls atomic.Int32
		localSvc := New(Options{
			LoadConfig:    cfgFn,
			IndexSessions: indexFn,
			FetchPeer: func(ctx context.Context, h config.Host) (wire.Report, error) {
				localCalls.Add(1)
				return fetchErr(ctx, h)
			},
			LocalOnly: true,
		})
		res, err := localSvc.AXQL(context.Background(), AXQLRequest{Query: `SELECT id FROM sessions`}, false)
		if err != nil || res.Total != 1 || localCalls.Load() != 0 {
			t.Fatalf("LocalOnly with offline peer: resp=%+v err=%v calls=%d", res, err, localCalls.Load())
		}
	})

	// 3. Caller ctx cancellation aborts promptly and does NOT poison peer backoff.
	t.Run("ctx_cancel_does_not_poison_backoff", func(t *testing.T) {
		var calls atomic.Int32
		svc := New(Options{
			LoadConfig: func() (config.Config, error) {
				return config.Config{
					NodeID: localNodeID,
					Mux:    "none",
					Hosts:  []config.Host{{Name: "slow-box", Transport: "ssh slow-box"}},
				}, nil
			},
			IndexSessions: indexFn,
			FetchPeer: func(ctx context.Context, h config.Host) (wire.Report, error) {
				n := calls.Add(1)
				if n == 1 {
					<-ctx.Done()
					return wire.Report{}, ctx.Err()
				}
				return wire.Report{
					SchemaVersion: wire.SchemaVersion,
					NodeID:        "node-slow-box",
					Hostname:      h.Name,
					Sessions:      []wire.Session{{Details: session.Details{ID: "rem-ok", Harness: "claude"}}},
				}, nil
			},
		})

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		if _, err := svc.AXQL(ctx, AXQLRequest{Query: `SELECT id FROM sessions`}, false); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded on timed-out warm, got %v", err)
		}
		// Immediately follow with a healthy ctx: peer must NOT be stuck in backoff.
		res, err := svc.AXQL(context.Background(), AXQLRequest{Query: `SELECT id FROM sessions ORDER BY id`}, false)
		if err != nil || !slices.Equal(res.Keys, []string{"local-1", "slow-box/rem-ok"}) {
			t.Fatalf("follow-up AXQL after canceled warm failed (backoff poisoned?): resp=%+v err=%v", res, err)
		}
	})
}

func TestAXQLStablePagingAcrossProcessesAndStaleErrors(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := withFixedAXQLClock(t, t0)

	var mu sync.Mutex
	curSessions := []session.Session{
		{Details: session.Details{ID: "s1", Harness: "claude", Last: t0.Add(-5 * time.Hour)}},
		{Details: session.Details{ID: "s2", Harness: "claude", Last: t0.Add(-4 * time.Hour)}},
		{Details: session.Details{ID: "s3", Harness: "claude", Last: t0.Add(-3 * time.Hour)}},
		{Details: session.Details{ID: "s4", Harness: "claude", Last: t0.Add(-2 * time.Hour)}},
		{Details: session.Details{ID: "s5", Harness: "claude", Last: t0.Add(-61 * time.Minute)}},
		// Borderline session: at t0 it is 59m45s old (NOT < AGO('1h')), but at t0+30s it would be 60m15s old!
		{Details: session.Details{ID: "s6-borderline", Harness: "claude", Last: t0.Add(-59*time.Minute - 45*time.Second)}},
	}

	makeService := func() *Service {
		return New(Options{
			LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
			IndexSessions: func(config.Config) []session.Session {
				mu.Lock()
				defer mu.Unlock()
				return slices.Clone(curSessions)
			},
		})
	}

	query := `SELECT id FROM sessions WHERE updated_timestamp < AGO('1h') ORDER BY id`

	// Process 1: page 1 at t0.
	svc1 := makeService()
	p1, err := svc1.AXQL(context.Background(), AXQLRequest{Query: query, PageSize: 2}, false)
	if err != nil {
		t.Fatalf("page 1: %v", err)
	}
	if p1.Total != 5 || len(p1.Rows) != 2 || !p1.HasMore || p1.NextCursor == "" || !p1.SnapshotAt.Equal(t0) {
		t.Fatalf("unexpected page 1: %+v", p1)
	}

	// Advance wall clock 30 seconds: borderline s6 would match AGO('1h') if clock were not pinned!
	*clock = t0.Add(30 * time.Second)

	// Process 2 (fresh Service instance simulating a second CLI process): page 2.
	svc2 := makeService()
	p2, err := svc2.AXQL(context.Background(), AXQLRequest{Query: query, Cursor: p1.NextCursor}, false)
	if err != nil {
		t.Fatalf("page 2 in separate service: %v", err)
	}
	if p2.Total != 5 || len(p2.Rows) != 2 || !p2.HasMore || p2.NextCursor == "" || !p2.SnapshotAt.Equal(t0) {
		t.Fatalf("unexpected page 2: %+v", p2)
	}

	// Process 3: page 3 completes the exact 5-row set with no duplicates/skips.
	svc3 := makeService()
	p3, err := svc3.AXQL(context.Background(), AXQLRequest{Query: query, Cursor: p2.NextCursor}, false)
	if err != nil {
		t.Fatalf("page 3: %v", err)
	}
	if p3.Total != 5 || len(p3.Rows) != 1 || p3.HasMore || p3.NextCursor != "" {
		t.Fatalf("unexpected page 3: %+v", p3)
	}
	var got []string
	got = append(got, p1.Keys...)
	got = append(got, p2.Keys...)
	got = append(got, p3.Keys...)
	if !slices.Equal(got, []string{"s1", "s2", "s3", "s4", "s5"}) {
		t.Fatalf("paged keys = %v, want [s1 s2 s3 s4 s5]", got)
	}

	// Stale error 1: query changed.
	if _, err := svc2.AXQL(context.Background(), AXQLRequest{
		Query:  `SELECT id, harness FROM sessions WHERE updated_timestamp < AGO('1h') ORDER BY id`,
		Cursor: p1.NextCursor,
	}, false); !errors.Is(err, ErrAXQLStaleCursor) {
		t.Fatalf("expected ErrAXQLStaleCursor for mismatched query, got %v", err)
	}

	// Stale error 2: reject every other final character, including those
	// differing only in unused base64url bits, regardless of the issued cursor.
	wantStale := func(cursor string) {
		t.Helper()
		if _, err := svc2.AXQL(t.Context(), AXQLRequest{Query: query, Cursor: cursor}, false); !errors.Is(err, ErrAXQLStaleCursor) {
			t.Fatalf("expected ErrAXQLStaleCursor for changed cursor, got %v", err)
		}
	}
	cursor := p1.NextCursor
	last := len(cursor) - 1
	for _, ch := range "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_" {
		if byte(ch) != cursor[last] {
			wantStale(cursor[:last] + string(ch))
		}
	}
	wantStale(cursor + "=")
	wantStale(cursor[:last] + "\r\n" + cursor[last:])
	wantStale(" " + cursor)
	wantStale(cursor + "\n")
	wantStale(" ")

	// Unrelated volatile churn on non-matching / non-projected fields MUST NOT falsely invalidate cross-process paging.
	mu.Lock()
	curSessions[5].InTok += 9999
	curSessions[5].OutTok += 4321
	curSessions[5].TurnAt = t0.Add(-5 * time.Second)
	curSessions[0].Title = "non-projected title edit"
	mu.Unlock()
	churnPage2, err := makeService().AXQL(context.Background(), AXQLRequest{Query: query, Cursor: p1.NextCursor}, false)
	if err != nil || !slices.Equal(churnPage2.Keys, []string{"s3", "s4"}) {
		t.Fatalf("unrelated live/non-projected churn broke cross-process paging: resp=%+v err=%v", churnPage2, err)
	}

	// Stale error 3: query-visible result set changed between pages in a separate process (row leaves WHERE filter).
	mu.Lock()
	origLast := curSessions[0].Last
	curSessions[0].Last = t0.Add(-10 * time.Minute)
	mu.Unlock()
	if _, err := makeService().AXQL(context.Background(), AXQLRequest{Query: query, Cursor: p1.NextCursor}, false); !errors.Is(err, ErrAXQLStaleCursor) {
		t.Fatalf("expected ErrAXQLStaleCursor after query-visible row membership change, got %v", err)
	}
	mu.Lock()
	curSessions[0].Last = origLast
	curSessions[0].Title = ""
	mu.Unlock()

	// Stale error 3b: projected column value changed between pages in a separate process.
	titleQuery := `SELECT id, title FROM sessions WHERE updated_timestamp < AGO('1h') ORDER BY id`
	tp1, err := svc1.AXQL(context.Background(), AXQLRequest{Query: titleQuery, PageSize: 2}, false)
	if err != nil {
		t.Fatalf("titleQuery page 1: %v", err)
	}
	mu.Lock()
	curSessions[0].Title = "visible title mutated"
	mu.Unlock()
	if _, err := makeService().AXQL(context.Background(), AXQLRequest{Query: titleQuery, Cursor: tp1.NextCursor}, false); !errors.Is(err, ErrAXQLStaleCursor) {
		t.Fatalf("expected ErrAXQLStaleCursor after query-visible column mutation, got %v", err)
	}
	mu.Lock()
	curSessions[0].Title = ""
	mu.Unlock()

	// Stale error 4: cursor TTL expired.
	*clock = t0.Add(AXQLCursorTTL + time.Second)
	if _, err := svc2.AXQL(context.Background(), AXQLRequest{Query: query, Cursor: p1.NextCursor}, false); !errors.Is(err, ErrAXQLStaleCursor) {
		t.Fatalf("expected ErrAXQLStaleCursor after TTL expiry, got %v", err)
	}

	// Verify LIMIT + OFFSET combined with stable cursor paging (no off-by-one).
	*clock = t0
	limQuery := `SELECT id FROM sessions ORDER BY id LIMIT 4 OFFSET 1`
	lp1, err := svc1.AXQL(context.Background(), AXQLRequest{Query: limQuery, PageSize: 2}, false)
	if err != nil || lp1.Total != 4 || !lp1.HasMore || !slices.Equal(lp1.Keys, []string{"s2", "s3"}) {
		t.Fatalf("LIMIT+OFFSET page 1 failed: resp=%+v err=%v", lp1, err)
	}
	lp2, err := svc2.AXQL(context.Background(), AXQLRequest{Query: limQuery, Cursor: lp1.NextCursor}, false)
	if err != nil || lp2.Total != 4 || lp2.HasMore || lp2.NextCursor != "" || !slices.Equal(lp2.Keys, []string{"s4", "s5"}) {
		t.Fatalf("LIMIT+OFFSET page 2 failed: resp=%+v err=%v", lp2, err)
	}
}

func writeSyntheticClaudeTranscript(t *testing.T, dir, id, title string, ts time.Time) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, id+".jsonl")
	line := fmt.Sprintf(`{"type":"user","cwd":%q,"message":{"role":"user","content":%q},"timestamp":%q}`+"\n", dir, title, ts.UTC().Format(time.RFC3339))
	if err := os.WriteFile(p, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAXQLUpdateRealSyntheticArchiveAndClose(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t0 := time.Date(2026, 12, 26, 14, 0, 0, 0, time.UTC)
	withFixedAXQLClock(t, t0)

	storeDir := t.TempDir()
	id1 := "11111111-1111-4111-8111-111111111111"
	id2 := "22222222-2222-4222-8222-222222222222"
	id3 := "33333333-3333-4333-8333-333333333333"
	file1 := writeSyntheticClaudeTranscript(t, storeDir, id1, "Old task one", t0.Add(-10*24*time.Hour))
	file2 := writeSyntheticClaudeTranscript(t, storeDir, id2, "Old task two", t0.Add(-8*24*time.Hour))
	file3 := writeSyntheticClaudeTranscript(t, storeDir, id3, "Recent task three", t0.Add(-1*time.Hour))

	// Pre-archive id2 via real meta store to verify accurate already_archived accounting.
	if err := meta.SetArchived(id2, true, ""); err != nil {
		t.Fatal(err)
	}

	fm := &fakeMux{active: true, inv: mux.Inventory{Scope: "tmux:axql-update-real", Complete: true}}
	cfgFn := func() (config.Config, error) {
		return config.Config{
			Mux: "tmux",
			Harnesses: []config.Harness{
				{
					Name:   "claude",
					Format: "claude",
					Glob:   config.StringList{filepath.Join(storeDir, "*.jsonl")},
					IDRe:   `(?P<id>[0-9a-f-]{36})\.jsonl$`,
				},
			},
		}, nil
	}

	// Use the real Session index and on-disk metadata for preview and confirmation.
	svc1 := New(Options{LoadConfig: cfgFn, Mux: fm})
	queryArchive := `UPDATE sessions SET status = 'archived' WHERE harness = 'claude' AND updated_timestamp < AGO('5d')`

	// Step 1: Preview is non-destructive and accounts for id1 (to archive) + id2 (already archived).
	prev, err := svc1.AXQL(context.Background(), AXQLRequest{Query: queryArchive}, true)
	if err != nil {
		t.Fatalf("UPDATE preview failed: %v", err)
	}
	if prev.Kind != "update" || prev.Entity != "sessions" || prev.Applied != 0 || !prev.RequiresConfirm || prev.Confirm == "" {
		t.Fatalf("unexpected preview: %+v", prev)
	}
	if prev.Total != 2 || prev.AlreadyArchived != 1 || prev.Action != "archive" || prev.RequestedStatus != "archived" {
		t.Fatalf("unexpected preview counts/action: %+v", prev)
	}
	if meta.Load(id1).Archived {
		t.Fatal("preview mutated metadata on disk")
	}

	// Step 2: Confirm on a separate Service instance (separate CLI process).
	svc2 := New(Options{LoadConfig: cfgFn, Mux: fm})
	applied, err := svc2.AXQL(context.Background(), AXQLRequest{Query: queryArchive, Confirm: prev.Confirm}, true)
	if err != nil {
		t.Fatalf("UPDATE confirm failed: %v", err)
	}
	if applied.Applied != 1 || applied.AlreadyArchived != 1 || applied.Total != 2 || applied.RequiresConfirm || applied.Confirm != "" {
		t.Fatalf("unexpected applied response: %+v", applied)
	}
	if !meta.Load(id1).Archived || !meta.Load(id2).Archived || meta.Load(id3).Archived {
		t.Fatalf("unexpected archive state: id1=%v id2=%v id3=%v", meta.Load(id1).Archived, meta.Load(id2).Archived, meta.Load(id3).Archived)
	}

	// Verify real SELECT reflects archived status, transcripts untouched, no mux pane closed.
	sel, err := svc2.AXQL(context.Background(), AXQLRequest{
		Query: fmt.Sprintf(`SELECT id, status, archived FROM sessions WHERE id = '%s'`, id1),
	}, false)
	if err != nil || len(sel.Rows) != 1 || sel.Rows[0][1] != "archived" || sel.Rows[0][2] != true {
		t.Fatalf("post-archive SELECT mismatch: resp=%+v err=%v", sel, err)
	}
	for _, f := range []string{file1, file2, file3} {
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("transcript %s must never be deleted: %v", f, err)
		}
	}
	if len(fm.closed) != 0 {
		t.Fatalf("AXQL UPDATE must never close mux panes: closed=%v", fm.closed)
	}

	// Re-previewing now finds all matched sessions already archived -> no-op, no confirm needed.
	noop, err := svc2.AXQL(context.Background(), AXQLRequest{Query: queryArchive}, true)
	if err != nil || noop.RequiresConfirm || noop.Confirm != "" || noop.Applied != 0 || noop.AlreadyArchived != 2 {
		t.Fatalf("expected no-op preview when already archived: resp=%+v err=%v", noop, err)
	}

	// Step 3: Closing stopped session (status = 'closed') archives ONLY and reports accurately.
	queryClose := fmt.Sprintf(`UPDATE sessions SET status = 'closed' WHERE id = '%s'`, id3)
	closePrev, err := svc2.AXQL(context.Background(), AXQLRequest{Query: queryClose}, true)
	if err != nil {
		t.Fatalf("close preview: %v", err)
	}
	if closePrev.Action != "archive" || closePrev.RequestedStatus != "closed" || !strings.Contains(strings.ToLower(closePrev.Preview), "archive only") {
		t.Fatalf("close preview must report archive-only accurately: %+v", closePrev)
	}
	closeRes, err := svc2.AXQL(context.Background(), AXQLRequest{Query: queryClose, Confirm: closePrev.Confirm}, true)
	if err != nil {
		t.Fatalf("close confirm: %v", err)
	}
	if closeRes.Applied != 1 || closeRes.Action != "archive" || closeRes.RequestedStatus != "closed" || !meta.Load(id3).Archived {
		t.Fatalf("unexpected close apply result: resp=%+v archived=%v", closeRes, meta.Load(id3).Archived)
	}
	if _, err := os.Stat(file3); err != nil || len(fm.closed) != 0 {
		t.Fatalf("close must only archive stopped sessions: statErr=%v closed=%v", err, fm.closed)
	}
}

func TestAXQLUpdateReadOnlyBlocked(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	id := "44444444-4444-4444-8444-444444444444"
	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: id, Harness: "claude"}}}
		},
	})
	q := fmt.Sprintf(`UPDATE sessions SET status = 'archived' WHERE id = '%s'`, id)

	// Read-only cannot even preview/mint a confirm token.
	if _, err := svc.AXQL(context.Background(), AXQLRequest{Query: q}, false); !errors.Is(err, ErrAXQLReadOnly) {
		t.Fatalf("expected ErrAXQLReadOnly on read-only preview, got %v", err)
	}

	// Even with a valid confirm token minted by a writable caller, read-only MUST reject apply.
	prev, err := svc.AXQL(context.Background(), AXQLRequest{Query: q}, true)
	if err != nil || !prev.RequiresConfirm || prev.Confirm == "" {
		t.Fatalf("writable preview failed: resp=%+v err=%v", prev, err)
	}
	if _, err := svc.AXQL(context.Background(), AXQLRequest{Query: q, Confirm: prev.Confirm}, false); !errors.Is(err, ErrAXQLReadOnly) {
		t.Fatalf("expected ErrAXQLReadOnly on read-only confirm, got %v", err)
	}
	if meta.Load(id).Archived {
		t.Fatal("read-only confirm mutated metadata")
	}

	// Token was not consumed by the rejected read-only call, so writable caller can still apply it.
	applied, err := svc.AXQL(context.Background(), AXQLRequest{Query: q, Confirm: prev.Confirm}, true)
	if err != nil || applied.Applied != 1 || !meta.Load(id).Archived {
		t.Fatalf("expected writable confirm to succeed: resp=%+v err=%v", applied, err)
	}
}

func TestAXQLUpdateStalePreviewAndReplayBlocked(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t0 := time.Date(2026, 12, 26, 15, 0, 0, 0, time.UTC)
	clock := withFixedAXQLClock(t, t0)

	id1 := "55555555-5555-4555-8555-555555555551"
	id2 := "55555555-5555-4555-8555-555555555552"
	var mu sync.Mutex
	curSessions := []session.Session{
		{Details: session.Details{ID: id1, Harness: "claude", Title: "one"}},
	}
	fm := &fakeMux{active: true, inv: mux.Inventory{Scope: "tmux:axql-stale", Complete: true}}
	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return config.Config{Mux: "tmux"}, nil },
		Mux:        fm,
		IndexSessions: func(config.Config) []session.Session {
			mu.Lock()
			defer mu.Unlock()
			rows := slices.Clone(curSessions)
			session.ApplyMetadata(rows)
			return rows
		},
	})
	query := `UPDATE sessions SET status = 'archived' WHERE harness = 'claude'`

	// 1. Metadata changed between preview and confirm -> stale.
	p1, err := svc.AXQL(context.Background(), AXQLRequest{Query: query}, true)
	if err != nil {
		t.Fatalf("preview 1: %v", err)
	}
	if err := meta.Update(id1, func(m *meta.Meta) { m.Name = "renamed concurrently" }); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AXQL(context.Background(), AXQLRequest{Query: query, Confirm: p1.Confirm}, true); !errors.Is(err, ErrAXQLStaleConfirm) {
		t.Fatalf("expected ErrAXQLStaleConfirm after metadata rename, got %v", err)
	}
	if meta.Load(id1).Archived {
		t.Fatal("stale confirm archived session after rename")
	}

	// 2. New matching session added between preview and confirm -> stale.
	p2, err := svc.AXQL(context.Background(), AXQLRequest{Query: query}, true)
	if err != nil {
		t.Fatalf("preview 2: %v", err)
	}
	mu.Lock()
	curSessions = append(curSessions, session.Session{Details: session.Details{ID: id2, Harness: "claude", Title: "two"}})
	mu.Unlock()
	if _, err := svc.AXQL(context.Background(), AXQLRequest{Query: query, Confirm: p2.Confirm}, true); !errors.Is(err, ErrAXQLStaleConfirm) {
		t.Fatalf("expected ErrAXQLStaleConfirm after new matching row, got %v", err)
	}
	if meta.Load(id1).Archived || meta.Load(id2).Archived {
		t.Fatal("stale confirm archived sessions after row set changed")
	}

	// 3. Service snapshotRevision bumped between preview and confirm -> stale.
	p3, err := svc.AXQL(context.Background(), AXQLRequest{Query: query}, true)
	if err != nil {
		t.Fatalf("preview 3: %v", err)
	}
	svc.snapshotRevision.Add(1)
	if _, err := svc.AXQL(context.Background(), AXQLRequest{Query: query, Confirm: p3.Confirm}, true); !errors.Is(err, ErrAXQLStaleConfirm) {
		t.Fatalf("expected ErrAXQLStaleConfirm after revision bump, got %v", err)
	}

	// 4. Session becomes live between preview and confirm -> fails closed with ErrAXQLMutationRejected.
	p4, err := svc.AXQL(context.Background(), AXQLRequest{Query: query}, true)
	if err != nil {
		t.Fatalf("preview 4: %v", err)
	}
	loc := mux.Location{Instance: "1", SessionID: "$1", WindowID: "@1"}
	fm.mu.Lock()
	fm.inv.Windows = map[string]mux.LocationRecord{loc.Key(): {Location: loc}}
	fm.inv.Panes = []mux.Pane{{ID: "%1", SessionID: id1, Location: loc, Cmd: "claude", Agent: "claude", SessionVerified: true}}
	fm.inv.LiveSessions = map[string]mux.Pane{id1: fm.inv.Panes[0]}
	fm.mu.Unlock()
	if _, err := svc.AXQL(context.Background(), AXQLRequest{Query: query, Confirm: p4.Confirm}, true); !errors.Is(err, ErrAXQLMutationRejected) {
		t.Fatalf("expected ErrAXQLMutationRejected when session became live, got %v", err)
	}
	if meta.Load(id1).Archived || meta.Load(id2).Archived {
		t.Fatal("archived session after it became live")
	}
	fm.mu.Lock()
	fm.inv.Windows, fm.inv.Panes, fm.inv.LiveSessions = nil, nil, nil
	fm.mu.Unlock()

	// 5. Expired confirm token -> stale.
	p5, err := svc.AXQL(context.Background(), AXQLRequest{Query: query}, true)
	if err != nil {
		t.Fatalf("preview 5: %v", err)
	}
	*clock = t0.Add(AXQLConfirmTTL + time.Second)
	if _, err := svc.AXQL(context.Background(), AXQLRequest{Query: query, Confirm: p5.Confirm}, true); !errors.Is(err, ErrAXQLStaleConfirm) {
		t.Fatalf("expected ErrAXQLStaleConfirm after TTL expiry, got %v", err)
	}
	*clock = t0

	// 6. Query mismatch with valid token -> stale.
	p6, err := svc.AXQL(context.Background(), AXQLRequest{Query: query}, true)
	if err != nil {
		t.Fatalf("preview 6: %v", err)
	}
	if _, err := svc.AXQL(context.Background(), AXQLRequest{
		Query:   `UPDATE sessions SET status = 'closed' WHERE harness = 'claude'`,
		Confirm: p6.Confirm,
	}, true); !errors.Is(err, ErrAXQLStaleConfirm) {
		t.Fatalf("expected ErrAXQLStaleConfirm for different query, got %v", err)
	}

	// 7. Apply once legitimately, then verify replay fails closed even after external unarchive!
	res, err := svc.AXQL(context.Background(), AXQLRequest{Query: query, Confirm: p6.Confirm}, true)
	if err != nil || res.Applied != 2 {
		t.Fatalf("legitimate apply failed: resp=%+v err=%v", res, err)
	}
	// Replay immediately -> rejected.
	if _, err := svc.AXQL(context.Background(), AXQLRequest{Query: query, Confirm: p6.Confirm}, true); !errors.Is(err, ErrAXQLStaleConfirm) {
		t.Fatalf("expected ErrAXQLStaleConfirm on immediate replay, got %v", err)
	}
	// Unarchive both externally and attempt replay again -> STILL rejected (single-use nonce).
	if err := meta.SetArchived(id1, false, ""); err != nil {
		t.Fatal(err)
	}
	if err := meta.SetArchived(id2, false, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AXQL(context.Background(), AXQLRequest{Query: query, Confirm: p6.Confirm}, true); !errors.Is(err, ErrAXQLStaleConfirm) {
		t.Fatalf("expected ErrAXQLStaleConfirm on replay after unarchive, got %v", err)
	}
	if meta.Load(id1).Archived || meta.Load(id2).Archived {
		t.Fatal("replayed confirm re-archived sessions")
	}

	// 8. Concurrent confirmation race: only one caller wins; the other gets ErrAXQLStaleConfirm.
	p7, err := svc.AXQL(context.Background(), AXQLRequest{Query: query}, true)
	if err != nil || !p7.RequiresConfirm {
		t.Fatalf("preview 7: resp=%+v err=%v", p7, err)
	}
	var (
		wg          sync.WaitGroup
		raceApplied atomic.Int32
		raceStale   atomic.Int32
		raceOther   atomic.Int32
	)
	startCh := make(chan struct{})
	for range 2 {
		wg.Go(func() {
			<-startCh
			r, rErr := svc.AXQL(context.Background(), AXQLRequest{Query: query, Confirm: p7.Confirm}, true)
			switch {
			case rErr == nil && r.Applied == 2:
				raceApplied.Add(1)
			case errors.Is(rErr, ErrAXQLStaleConfirm):
				raceStale.Add(1)
			default:
				raceOther.Add(1)
			}
		})
	}
	close(startCh)
	wg.Wait()
	if raceApplied.Load() != 1 || raceStale.Load() != 1 || raceOther.Load() != 0 {
		t.Fatalf("concurrent confirm race: applied=%d stale=%d other=%d, want 1/1/0", raceApplied.Load(), raceStale.Load(), raceOther.Load())
	}
}

func TestAXQLUpdateFailClosedIneligibleTargets(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	stoppedID := "66666666-6666-4666-8666-666666666601"
	liveID := "66666666-6666-4666-8666-666666666602"
	ambigID := "66666666-6666-4666-8666-666666666603"
	dupID := "66666666-6666-4666-8666-666666666604"
	observedID := "66666666-6666-4666-8666-666666666605"
	managedID := "66666666-6666-4666-8666-666666666606"
	heartbeatID := "66666666-6666-4666-8666-666666666607"
	orphanNativeID := "pane-0123456789abcdef01234567"
	badID := "../escape"

	// Register a real live direct launch entry for heartbeatID tied to our own live PID.
	if err := live.StartDirect(heartbeatID, os.Getpid(), "claude"); err != nil {
		t.Fatalf("register live process: %v", err)
	}
	t.Cleanup(func() { live.Remove(heartbeatID) })

	loc := mux.Location{Instance: "1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "live"}
	nativeLoc := mux.Location{Instance: "1", SessionID: "$1", Session: "work", WindowID: "@9", Window: "agy"}
	fm := &fakeMux{
		active: true,
		inv: mux.Inventory{
			Scope:    "tmux:axql-ineligible",
			Complete: true,
			Windows: map[string]mux.LocationRecord{
				loc.Key():       {Location: loc},
				nativeLoc.Key(): {Location: nativeLoc},
			},
			Panes: []mux.Pane{
				{ID: "%1", SessionID: liveID, Location: loc, Cmd: "claude", Agent: "claude", SessionVerified: true},
				{ID: "%9", Window: "@9", Locator: "work:9.0", Location: nativeLoc, Cmd: "agy", Cwd: t.TempDir()},
			},
			LiveSessions: map[string]mux.Pane{
				liveID: {ID: "%1", SessionID: liveID, Location: loc, Cmd: "claude", Agent: "claude", SessionVerified: true},
			},
		},
	}

	svc := New(Options{
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.Mux = "tmux"
			cfg.Hosts = []config.Host{{Name: "peer-a", Transport: "ssh peer-a"}}
			return cfg, nil
		},
		Mux: fm,
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				{Details: session.Details{ID: stoppedID, Harness: "claude"}},
				{Details: session.Details{ID: liveID, Harness: "claude"}},
				{Details: session.Details{ID: ambigID, Harness: "claude"}, AmbiguousHistory: true},
				{Details: session.Details{ID: dupID, Harness: "claude", Title: "copy1"}},
				{Details: session.Details{ID: dupID, Harness: "claude", Title: "copy2"}},
				{Details: session.Details{ID: observedID, Harness: "omp"}, ObservedOnly: true},
				{Details: session.Details{ID: managedID, Harness: "claude"}, Managed: true, ManagedRunID: "run-xyz"},
				{Details: session.Details{ID: heartbeatID, Harness: "claude"}},
				{Details: session.Details{ID: orphanNativeID, Harness: "claude"}},
				{Details: session.Details{ID: badID, Harness: "claude"}},
			}
		},
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			return wire.Report{
				SchemaVersion: wire.SchemaVersion,
				NodeID:        "node-peer-a",
				Hostname:      "peer-a",
				Sessions: []wire.Session{
					{Details: session.Details{ID: "rem-stopped", Harness: "codex"}},
				},
			}, nil
		},
	})

	// Discover the real synthesized native pane ID for the unlinked agy pane (warms peer-a synchronously).
	nativeSel, err := svc.AXQL(context.Background(), AXQLRequest{
		Query: `SELECT id FROM sessions WHERE harness = 'agy'`,
	}, false)
	if err != nil || len(nativeSel.Rows) != 1 {
		t.Fatalf("expected one discovered native agy pane session, got resp=%+v err=%v", nativeSel, err)
	}
	liveNativeID, _ := nativeSel.Rows[0][0].(string)
	if !strings.HasPrefix(liveNativeID, "pane-") {
		t.Fatalf("expected pane- native ID, got %q", liveNativeID)
	}

	rejectQueries := []struct {
		name  string
		query string
	}{
		{"live_mux_session", fmt.Sprintf(`UPDATE sessions SET status = 'archived' WHERE id = '%s'`, liveID)},
		{"mixed_live_and_stopped_atomic", fmt.Sprintf(`UPDATE sessions SET status = 'archived' WHERE id IN ('%s', '%s')`, stoppedID, liveID)},
		{"live_heartbeat_session", fmt.Sprintf(`UPDATE sessions SET status = 'archived' WHERE id = '%s'`, heartbeatID)},
		{"remote_stopped_peer", `UPDATE sessions SET status = 'archived' WHERE host = 'peer-a'`},
		{"live_native_pane_session", fmt.Sprintf(`UPDATE sessions SET status = 'archived' WHERE id = '%s'`, liveNativeID)},
		{"orphan_native_id_session", fmt.Sprintf(`UPDATE sessions SET status = 'archived' WHERE id = '%s'`, orphanNativeID)},
		{"invalid_local_id_session", fmt.Sprintf(`UPDATE sessions SET status = 'archived' WHERE id = '%s'`, badID)},
		{"observed_only_session", fmt.Sprintf(`UPDATE sessions SET status = 'archived' WHERE id = '%s'`, observedID)},
		{"ambiguous_history", fmt.Sprintf(`UPDATE sessions SET status = 'archived' WHERE id = '%s'`, ambigID)},
		{"duplicate_local_id", fmt.Sprintf(`UPDATE sessions SET status = 'archived' WHERE id = '%s'`, dupID)},
		{"managed_owner_session", fmt.Sprintf(`UPDATE sessions SET status = 'archived' WHERE id = '%s'`, managedID)},
	}

	for _, tc := range rejectQueries {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.AXQL(context.Background(), AXQLRequest{Query: tc.query}, true)
			if !errors.Is(err, ErrAXQLMutationRejected) {
				t.Fatalf("expected ErrAXQLMutationRejected for %s, got %v", tc.name, err)
			}
			ae, ok := AsAXQLError(err)
			if !ok || ae.Category != AXQLErrMutationRejected || ae.HTTPStatus != http.StatusConflict || len(ae.Rejected) == 0 {
				t.Fatalf("expected structured AXQLError with rejected keys, got %#v", ae)
			}
		})
	}
	if meta.Load(stoppedID).Archived || len(fm.closed) != 0 {
		t.Fatalf("failed-closed tests must not archive stoppedID or close panes: archived=%v closed=%v", meta.Load(stoppedID).Archived, fm.closed)
	}

	// Active mux with failing inventory MUST fail closed (cannot verify stopped state).
	brokenMux := &failingInventoryMux{
		fakeMux: &fakeMux{active: true},
		invErr:  errors.New("mux inventory unreachable"),
	}
	brokenSvc := New(Options{
		LoadConfig: func() (config.Config, error) { return config.Config{Mux: "tmux"}, nil },
		Mux:        brokenMux,
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: stoppedID, Harness: "claude"}}}
		},
	})
	if _, err := brokenSvc.AXQL(context.Background(), AXQLRequest{
		Query: fmt.Sprintf(`UPDATE sessions SET status = 'archived' WHERE id = '%s'`, stoppedID),
	}, true); !errors.Is(err, ErrAXQLMutationRejected) {
		t.Fatalf("expected fail-closed ErrAXQLMutationRejected when active mux inventory fails, got %v", err)
	}
}

func TestAXQLSnapshotCacheBoundsEntityIsolationAndSingleUpdateScan(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	t0 := time.Date(2026, 12, 26, 16, 0, 0, 0, time.UTC)
	withFixedAXQLClock(t, t0)

	loc := mux.Location{Instance: "inst-iso", SessionID: "$1", Session: "work", WindowID: "@1", Window: "tab"}
	fm := &fakeMux{
		active: true,
		inv: mux.Inventory{
			Scope:    "tmux:axql-entity-iso",
			Complete: true,
			Windows:  map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
		},
	}

	var indexCalls atomic.Int32
	rows := []session.Session{
		{Details: session.Details{ID: "77777777-7777-4777-8777-777777777701", Harness: "claude", Title: "row-1"}},
		{Details: session.Details{ID: "77777777-7777-4777-8777-777777777702", Harness: "claude", Title: "row-2"}},
		{Details: session.Details{ID: "77777777-7777-4777-8777-777777777703", Harness: "claude", Title: "row-3"}},
		{Details: session.Details{ID: "77777777-7777-4777-8777-777777777704", Harness: "claude", Title: "row-4"}},
		{Details: session.Details{ID: "77777777-7777-4777-8777-777777777705", Harness: "claude", Title: "row-5"}},
	}

	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return config.Config{Mux: "tmux"}, nil },
		Mux:        fm,
		IndexSessions: func(config.Config) []session.Session {
			indexCalls.Add(1)
			out := slices.Clone(rows)
			session.ApplyMetadata(out)
			return out
		},
	})

	// 1. In-process 3-page SELECT reuses pinned immutable snapshot (1 scan total) and does not touch location history.
	query := `SELECT id, title FROM sessions ORDER BY id`
	p1, err := svc.AXQL(context.Background(), AXQLRequest{Query: query, PageSize: 2}, false)
	if err != nil || !p1.HasMore || p1.NextCursor == "" {
		t.Fatalf("page 1 failed: resp=%+v err=%v", p1, err)
	}
	// Mutate caller's returned row slice to prove cached snapshot cannot be corrupted across requests.
	p1.Rows[0][1] = "caller-mutated"

	p2, err := svc.AXQL(context.Background(), AXQLRequest{Query: query, Cursor: p1.NextCursor}, false)
	if err != nil || !p2.HasMore || p2.NextCursor == "" {
		t.Fatalf("page 2 failed: resp=%+v err=%v", p2, err)
	}
	p3, err := svc.AXQL(context.Background(), AXQLRequest{Query: query, Cursor: p2.NextCursor}, false)
	if err != nil || p3.HasMore || p3.NextCursor != "" {
		t.Fatalf("page 3 failed: resp=%+v err=%v", p3, err)
	}
	if got := indexCalls.Load(); got != 1 {
		t.Fatalf("in-process 3-page SELECT scanned catalog %d times, want 1", got)
	}
	// Re-verify cached snapshot still holds pristine row-1 value if page 1 cursor is reused from offset 0?
	// Check cached snapshot directly via axqlCache: no mutable SessionRefs attached.
	svc.axqlCache.mu.Lock()
	if len(svc.axqlCache.entries) != 1 {
		svc.axqlCache.mu.Unlock()
		t.Fatalf("expected 1 cached snapshot entry, got %d", len(svc.axqlCache.entries))
	}
	for _, entry := range svc.axqlCache.entries {
		if ref, ok := entry.snap.Ref(axql.EntitySessions, 0); !ok || ref != nil {
			svc.axqlCache.mu.Unlock()
			t.Fatalf("cached SELECT snapshot must hold zero mutable refs, got ref=%#v ok=%v", ref, ok)
		}
		if row0, ok := entry.snap.Row(axql.EntitySessions, 0); !ok || row0["title"] != "row-1" {
			svc.axqlCache.mu.Unlock()
			t.Fatalf("caller mutation leaked into cached snapshot: row0=%#v", row0)
		}
	}
	svc.axqlCache.mu.Unlock()

	// SELECT FROM sessions must NEVER write location history files.
	locFiles, _ := filepath.Glob(filepath.Join(stateDir, "ax", "locations*"))
	if len(locFiles) != 0 {
		t.Fatalf("SELECT FROM sessions touched location history files: %v", locFiles)
	}

	// 2. Confirmed UPDATE apply performs a SINGLE authoritative revalidation scan under lock (not 2).
	updQuery := fmt.Sprintf(`UPDATE sessions SET status = 'archived' WHERE id = '%s'`, rows[0].ID)
	prev, err := svc.AXQL(context.Background(), AXQLRequest{Query: updQuery}, true)
	if err != nil || !prev.RequiresConfirm {
		t.Fatalf("update preview failed: resp=%+v err=%v", prev, err)
	}
	indexCalls.Store(0)
	applied, err := svc.AXQL(context.Background(), AXQLRequest{Query: updQuery, Confirm: prev.Confirm}, true)
	if err != nil || applied.Applied != 1 {
		t.Fatalf("update confirm failed: resp=%+v err=%v", applied, err)
	}
	if got := indexCalls.Load(); got != 1 {
		t.Fatalf("confirmed UPDATE apply scanned catalog %d times, want 1", got)
	}

	// Because UPDATE bumped revision/epoch, previous SELECT cursor must be invalidated immediately.
	if _, err := svc.AXQL(context.Background(), AXQLRequest{Query: query, Cursor: p1.NextCursor}, false); !errors.Is(err, ErrAXQLStaleCursor) {
		t.Fatalf("expected ErrAXQLStaleCursor after UPDATE bumped revision/epoch, got %v", err)
	}

	// 3. Direct bounds test for axqlSnapshotCache: entry cap, byte cap, and oversized-single rejection.
	var cache axqlSnapshotCache
	snap, err := axql.NewSnapshot(axql.SnapshotInput{Now: t0})
	if err != nil {
		t.Fatal(err)
	}
	for i := range axqlSnapCacheMaxEntries + 4 {
		cache.put(&axqlCachedSnap{
			id:          fmt.Sprintf("%032x", i+1),
			entity:      axql.EntitySessions,
			scopeHash:   "sc",
			serviceRev:  1,
			axqlEpoch:   1,
			pinnedNow:   t0,
			expiresAt:   t0.Add(AXQLCursorTTL),
			snap:        snap,
			approxBytes: 2 << 20, // 2 MiB each -> max 4 fit under 8 MiB cap
		}, t0)
	}
	if len(cache.entries) > axqlSnapCacheMaxEntries || cache.totalBytes > axqlSnapCacheMaxBytes {
		t.Fatalf("snapshot cache exceeded bounds: entries=%d totalBytes=%d", len(cache.entries), cache.totalBytes)
	}
	// Oversized single entry (> axqlSnapCacheMaxSingle) must be rejected without evicting existing entries.
	beforeLen := len(cache.entries)
	cache.put(&axqlCachedSnap{
		id:          "ffffffffffffffffffffffffffffffff",
		entity:      axql.EntitySessions,
		scopeHash:   "sc",
		serviceRev:  1,
		axqlEpoch:   1,
		pinnedNow:   t0,
		expiresAt:   t0.Add(AXQLCursorTTL),
		snap:        snap,
		approxBytes: axqlSnapCacheMaxSingle + 1,
	}, t0)
	if len(cache.entries) != beforeLen || cache.has("ffffffffffffffffffffffffffffffff") {
		t.Fatalf("oversized single snapshot was unexpectedly cached")
	}
}

func TestAXQLUpdateHeadlessActiveWriterGuards(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	t0 := time.Date(2026, 12, 26, 17, 0, 0, 0, time.UTC)
	withFixedAXQLClock(t, t0)

	// Set up an isolated Codex store with a real rollout transcript and mux = "none" (headless).
	codexRoot := t.TempDir()
	codexID := "88888888-8888-4888-8888-888888888801"
	claimID := "88888888-8888-4888-8888-888888888802"
	permID := "88888888-8888-4888-8888-888888888803"

	rolloutDir := filepath.Join(codexRoot, "sessions", "2026", "12", "26")
	if err := os.MkdirAll(rolloutDir, 0o700); err != nil {
		t.Fatal(err)
	}
	rolloutFile := filepath.Join(rolloutDir, "rollout-2026-12-26T00-00-00-"+codexID+".jsonl")
	if err := os.WriteFile(rolloutFile, []byte(`{"timestamp":"2026-12-26T10:00:00Z","type":"session_meta","payload":{"id":"`+codexID+`","cwd":"`+codexRoot+`"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfgFn := func() (config.Config, error) {
		return config.Config{
			Mux: "none",
			Harnesses: []config.Harness{
				{
					Name:   "codex",
					Format: "codex",
					Glob:   config.StringList{filepath.Join(codexRoot, "sessions", "*", "*", "*", "rollout-*.jsonl")},
					IDRe:   `([0-9a-f-]{36})\.jsonl$`,
				},
			},
		}, nil
	}
	svc := New(Options{
		LoadConfig: cfgFn,
		IndexSessions: func(config.Config) []session.Session {
			rows := []session.Session{
				{Details: session.Details{ID: codexID, Harness: "codex"}, File: rolloutFile, Format: "codex"},
				{Details: session.Details{ID: claimID, Harness: "claude"}, Format: "claude"},
				{Details: session.Details{ID: permID, Harness: "claude"}, Format: "claude"},
			}
			session.ApplyMetadata(rows)
			return rows
		},
	})

	// 1. Headless Codex writer lock held -> preview fails closed with ErrAXQLMutationRejected.
	lockDir := filepath.Join(codexRoot, "thread-writer-locks")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(lockDir, codexID+".lock")
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := axdir.Lock(lockFile, false); err != nil {
		lockFile.Close()
		t.Fatalf("acquire synthetic codex writer lock: %v", err)
	}

	codexQuery := fmt.Sprintf(`UPDATE sessions SET status = 'archived' WHERE id = '%s'`, codexID)
	if _, err := svc.AXQL(context.Background(), AXQLRequest{Query: codexQuery}, true); !errors.Is(err, ErrAXQLMutationRejected) {
		lockFile.Close()
		t.Fatalf("expected ErrAXQLMutationRejected when headless Codex writer lock is held, got %v", err)
	}
	if meta.Load(codexID).Archived {
		lockFile.Close()
		t.Fatal("archived session while headless Codex writer lock was held")
	}

	// Release lock -> preview succeeds; re-acquire lock BEFORE confirm -> confirm fails closed!
	lockFile.Close()
	prev, err := svc.AXQL(context.Background(), AXQLRequest{Query: codexQuery}, true)
	if err != nil || !prev.RequiresConfirm || prev.Confirm == "" {
		t.Fatalf("codex preview after releasing lock failed: resp=%+v err=%v", prev, err)
	}
	// Verify non-destructive preview did NOT create a stray claims/<id> file.
	if _, statErr := os.Stat(filepath.Join(axdir.StatePath("claims"), codexID)); !os.IsNotExist(statErr) {
		t.Fatalf("non-destructive preview created claims file: err=%v", statErr)
	}

	lockFile2, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := axdir.Lock(lockFile2, false); err != nil {
		lockFile2.Close()
		t.Fatalf("re-acquire synthetic codex writer lock: %v", err)
	}
	if _, err := svc.AXQL(context.Background(), AXQLRequest{Query: codexQuery, Confirm: prev.Confirm}, true); !errors.Is(err, ErrAXQLMutationRejected) {
		lockFile2.Close()
		t.Fatalf("expected ErrAXQLMutationRejected when headless Codex writer started before confirm, got %v", err)
	}
	if meta.Load(codexID).Archived {
		lockFile2.Close()
		t.Fatal("archived session after headless Codex writer lock became busy")
	}
	lockFile2.Close()

	// After writer releases lock, fresh preview + confirm archives cleanly.
	prev2, err := svc.AXQL(context.Background(), AXQLRequest{Query: codexQuery}, true)
	if err != nil || !prev2.RequiresConfirm {
		t.Fatalf("codex preview 2 failed: resp=%+v err=%v", prev2, err)
	}
	applied, err := svc.AXQL(context.Background(), AXQLRequest{Query: codexQuery, Confirm: prev2.Confirm}, true)
	if err != nil || applied.Applied != 1 || !meta.Load(codexID).Archived {
		t.Fatalf("codex archive after writer exit failed: resp=%+v err=%v archived=%v", applied, err, meta.Load(codexID).Archived)
	}

	// 2. Active live.Claim held -> fails closed; releasing allows archive.
	releaseClaim, err := live.Claim(claimID)
	if err != nil {
		t.Fatalf("live.Claim: %v", err)
	}
	claimQuery := fmt.Sprintf(`UPDATE sessions SET status = 'archived' WHERE id = '%s'`, claimID)
	if _, err := svc.AXQL(context.Background(), AXQLRequest{Query: claimQuery}, true); !errors.Is(err, ErrAXQLMutationRejected) {
		releaseClaim()
		t.Fatalf("expected ErrAXQLMutationRejected when live.Claim is held, got %v", err)
	}
	releaseClaim()
	cPrev, err := svc.AXQL(context.Background(), AXQLRequest{Query: claimQuery}, true)
	if err != nil || !cPrev.RequiresConfirm {
		t.Fatalf("claim preview after release failed: resp=%+v err=%v", cPrev, err)
	}
	if res, err := svc.AXQL(context.Background(), AXQLRequest{Query: claimQuery, Confirm: cPrev.Confirm}, true); err != nil || res.Applied != 1 || !meta.Load(claimID).Archived {
		t.Fatalf("claim archive after release failed: resp=%+v err=%v", res, err)
	}

	// 3. Active permission restart lock held -> fails closed; releasing allows archive.
	releasePerm, err := live.ClaimPermissionRestart(permID)
	if err != nil {
		t.Fatalf("live.ClaimPermissionRestart: %v", err)
	}
	permQuery := fmt.Sprintf(`UPDATE sessions SET status = 'archived' WHERE id = '%s'`, permID)
	if _, err := svc.AXQL(context.Background(), AXQLRequest{Query: permQuery}, true); !errors.Is(err, ErrAXQLMutationRejected) {
		releasePerm()
		t.Fatalf("expected ErrAXQLMutationRejected when permission restart is pending, got %v", err)
	}
	releasePerm()
	pPrev, err := svc.AXQL(context.Background(), AXQLRequest{Query: permQuery}, true)
	if err != nil || !pPrev.RequiresConfirm {
		t.Fatalf("perm preview after release failed: resp=%+v err=%v", pPrev, err)
	}
	if res, err := svc.AXQL(context.Background(), AXQLRequest{Query: permQuery, Confirm: pPrev.Confirm}, true); err != nil || res.Applied != 1 || !meta.Load(permID).Archived {
		t.Fatalf("perm archive after release failed: resp=%+v err=%v", res, err)
	}
}

func TestAXQLUpdatePartialArchiveError(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	t0 := time.Date(2026, 12, 26, 18, 0, 0, 0, time.UTC)
	withFixedAXQLClock(t, t0)

	id1 := "99999999-9999-4999-8999-999999999901"
	id2 := "99999999-9999-4999-8999-999999999902"

	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
		IndexSessions: func(config.Config) []session.Session {
			rows := []session.Session{
				{Details: session.Details{ID: id1, Harness: "claude", Title: "writable"}},
				{Details: session.Details{ID: id2, Harness: "claude", Title: "blocked-meta"}},
			}
			session.ApplyMetadata(rows)
			return rows
		},
	})

	query := `UPDATE sessions SET status = 'archived' WHERE harness = 'claude'`
	prev, err := svc.AXQL(context.Background(), AXQLRequest{Query: query}, true)
	if err != nil || !prev.RequiresConfirm || prev.Confirm == "" {
		t.Fatalf("partial archive preview failed: resp=%+v err=%v", prev, err)
	}

	// Block writing id2's real metadata file portably by creating a directory at its JSON target path.
	if err := os.MkdirAll(filepath.Join(axdir.State("meta"), id2+".json"), 0o700); err != nil {
		t.Fatal(err)
	}

	_, err = svc.AXQL(context.Background(), AXQLRequest{Query: query, Confirm: prev.Confirm}, true)
	if !errors.Is(err, ErrAXQLPartial) {
		t.Fatalf("expected ErrAXQLPartial on partial archive failure, got %v", err)
	}
	ae, ok := AsAXQLError(err)
	if !ok {
		t.Fatalf("expected typed *AXQLError, got %T: %v", err, err)
	}
	if ae.Category != AXQLErrPartial || ae.HTTPStatus != http.StatusConflict {
		t.Fatalf("unexpected category/status: cat=%q status=%d", ae.Category, ae.HTTPStatus)
	}
	if ae.Applied != 1 || !slices.Equal(ae.Failed, []string{id2}) {
		t.Fatalf("unexpected partial details: applied=%d failed=%v", ae.Applied, ae.Failed)
	}
	if strings.Contains(ae.Message, stateDir) {
		t.Fatalf("partial AXQLError message leaked filesystem path: %q", ae.Message)
	}
	code, status, _, classified := ClassifyAXQLErr(err)
	if !classified || code != string(AXQLErrPartial) || status != http.StatusConflict {
		t.Fatalf("ClassifyAXQLErr(partial) = (%q, %d, %v), want (%q, 409, true)", code, status, classified, AXQLErrPartial)
	}
	if !meta.Load(id1).Archived {
		t.Fatal("expected id1 to be archived before id2 failed")
	}

	// Confirm token was consumed before mutating: replay MUST fail closed with ErrAXQLStaleConfirm.
	if _, err := svc.AXQL(context.Background(), AXQLRequest{Query: query, Confirm: prev.Confirm}, true); !errors.Is(err, ErrAXQLStaleConfirm) {
		t.Fatalf("expected ErrAXQLStaleConfirm on replay after partial failure, got %v", err)
	}
}
