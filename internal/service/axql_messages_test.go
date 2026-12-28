package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/messageorigin"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/wire"
)

func TestAXQLTranscriptSchemaAndSupportFiltering(t *testing.T) {
	cfg := config.Config{}
	mustCaps := func(scopes ...string) Capabilities {
		c, err := CapabilitiesFromScopes(scopes, false)
		if err != nil {
			t.Fatalf("CapabilitiesFromScopes(%v): %v", scopes, err)
		}
		return c
	}

	removedSessionTranscriptFields := []string{
		"last_user_message",
		"last_user_timestamp",
		"last_assistant_message",
		"last_assistant_timestamp",
		"last_user_origin",
		"last_sender_session_id",
		"last_user_sender_session_id",
	}

	// Callers lacking transcript:read must not see messages or session_activity.
	for name, caps := range map[string]Capabilities{
		"zero":       {},
		"read_only":  ReadOnlyCapabilities(),
		"meta_batch": mustCaps(ScopeBatchWrite, ScopeMetadataWrite),
		"loc_batch":  mustCaps(ScopeBatchWrite, ScopeLocationWrite),
		"life_batch": mustCaps(ScopeBatchWrite, ScopeSessionLifecycle),
	} {
		t.Run("denied_"+name, func(t *testing.T) {
			schema := AXQLSchemaInfoFor(cfg, caps)
			for _, trEnt := range []string{axql.EntityMessages, axql.EntitySessionActivity} {
				if _, ok := schema.Entity(trEnt); ok {
					t.Fatalf("%s: schema leaked %s entity", name, trEnt)
				}
				if slices.Contains(schema.Support.Entities, trEnt) || slices.Contains(schema.Support.ReadOnlyEntities, trEnt) {
					t.Fatalf("%s: support leaked %s entity: %+v", name, trEnt, schema.Support)
				}
			}
			sess, ok := schema.Entity(axql.EntitySessions)
			if !ok {
				t.Fatalf("%s: missing sessions entity", name)
			}
			for _, removed := range removedSessionTranscriptFields {
				if _, found := sess.Field(removed); found {
					t.Errorf("%s: sessions schema leaked removed transcript field %q", name, removed)
				}
			}
		})
	}

	// Non-write transcript:read exposes messages and session_activity while staying strictly read-only.
	trOnly := mustCaps(ScopeRead, ScopeTranscriptRead)
	trSchema := AXQLSchemaInfoFor(cfg, trOnly)
	if !trSchema.ReadOnly || trSchema.AllowWrite || !trSchema.Support.ReadOnly || trSchema.Support.AllowWrite {
		t.Fatalf("transcript:read-only schema implied write: %+v", trSchema.Support)
	}
	if len(trSchema.Support.WritableEntities) != 0 || len(trSchema.Support.WritableActions) != 0 {
		t.Fatalf("transcript:read-only leaked write actions: %+v", trSchema.Support)
	}
	msgEnt, ok := trSchema.Entity(axql.EntityMessages)
	if !ok || !msgEnt.ReadOnly || len(msgEnt.Fields) != 10 {
		t.Fatalf("transcript:read schema messages entity = (%+v, %v)", msgEnt, ok)
	}
	actEnt, ok := trSchema.Entity(axql.EntitySessionActivity)
	if !ok || !actEnt.ReadOnly || len(actEnt.Fields) != 10 {
		t.Fatalf("transcript:read schema session_activity entity = (%+v, %v)", actEnt, ok)
	}
	for _, trEnt := range []string{axql.EntityMessages, axql.EntitySessionActivity} {
		if !slices.Contains(trSchema.Support.Entities, trEnt) || !slices.Contains(trSchema.Support.ReadOnlyEntities, trEnt) {
			t.Fatalf("transcript:read support missing %s: %+v", trEnt, trSchema.Support)
		}
	}
	sessEnt, _ := trSchema.Entity(axql.EntitySessions)
	if !sessEnt.ReadOnly {
		t.Fatal("sessions should remain read-only for transcript:read-only caller")
	}
	for _, removed := range removedSessionTranscriptFields {
		if _, found := sessEnt.Field(removed); found {
			t.Errorf("sessions should not expose removed transcript field %q", removed)
		}
	}
	for _, wantField := range []string{
		"id",
		"name",
		"host",
		"harness",
		"last_user_message",
		"last_user_timestamp",
		"last_user_origin",
		"last_user_sender_session_id",
		"last_assistant_message",
		"last_assistant_timestamp",
	} {
		f, found := actEnt.Field(wantField)
		if !found || f.Updatable {
			t.Errorf("session_activity.%s = (%+v, %v), want read-only field", wantField, f, found)
		}
	}

	// AllCapabilities includes messages and session_activity as read-only alongside writable sessions.
	allSchema := AXQLSchemaInfoFor(cfg, AllCapabilities())
	for _, trEnt := range []string{axql.EntityMessages, axql.EntitySessionActivity} {
		if !slices.Contains(allSchema.Support.Entities, trEnt) ||
			!slices.Contains(allSchema.Support.ReadOnlyEntities, trEnt) ||
			slices.Contains(allSchema.Support.WritableEntities, trEnt) {
			t.Fatalf("AllCapabilities support mismatch for %s: %+v", trEnt, allSchema.Support)
		}
	}
}

func TestAXQLTranscriptPreScanAuthorizationAndOwnerRead(t *testing.T) {
	stateDir := t.TempDir()
	cacheDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv("XDG_CACHE_HOME", cacheDir)

	var cfgCalls, indexCalls, peerCalls atomic.Int32
	transcriptPath := filepath.Join(t.TempDir(), "s1.jsonl")
	const claudeJSONL = `{"type":"user","timestamp":"2026-12-01T10:00:00Z","message":{"role":"user","content":"secret prompt"}}
{"type":"assistant","timestamp":"2026-12-01T10:00:05Z","message":{"role":"assistant","content":"secret reply"}}
`
	if err := os.WriteFile(transcriptPath, []byte(claudeJSONL), 0o600); err != nil {
		t.Fatal(err)
	}

	svc := New(Options{
		LoadConfig: func() (config.Config, error) {
			cfgCalls.Add(1)
			return config.Config{
				Mux:   "none",
				Hosts: []config.Host{{Name: "box", Transport: "ssh box"}},
			}, nil
		},
		Mux: mux.New("none"),
		IndexSessions: func(config.Config) []session.Session {
			indexCalls.Add(1)
			return []session.Session{{
				Details: session.Details{ID: "s1", Harness: "claude", Dir: filepath.Dir(transcriptPath)},
				File:    transcriptPath,
				Format:  "claude",
			}}
		},
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			peerCalls.Add(1)
			return wire.Report{}, errors.New("must not be dialed")
		},
	})

	metaBatch, err := CapabilitiesFromScopes([]string{ScopeBatchWrite, ScopeMetadataWrite}, false)
	if err != nil {
		t.Fatal(err)
	}
	trOnly, err := CapabilitiesFromScopes([]string{ScopeRead, ScopeTranscriptRead}, false)
	if err != nil {
		t.Fatal(err)
	}

	deniedQueries := []string{
		"SELECT * FROM messages",
		"SELECT id FROM messages",
		"SELECT 1 FROM messages",
		"SELECT * FROM session_activity",
		"SELECT id, last_user_message FROM session_activity",
		"SELECT id FROM session_activity WHERE last_user_message LIKE %secret%",
		"SELECT id FROM session_activity WHERE FALSE AND last_assistant_timestamp IS NOT NULL",
		"SELECT id FROM session_activity ORDER BY last_user_timestamp DESC",
		"SELECT last_user_origin AS orig FROM session_activity ORDER BY orig",
		"SELECT id FROM session_activity WHERE last_user_sender_session_id IS NOT NULL",
	}

	assertDeniedPreScan := func(t *testing.T, queries []string) {
		t.Helper()
		for _, caps := range []struct {
			name string
			caps Capabilities
		}{
			{"zero", Capabilities{}},
			{"read_only", ReadOnlyCapabilities()},
			{"meta_batch_no_transcript", metaBatch},
		} {
			for _, q := range queries {
				for _, req := range []AXQLRequest{
					{Query: q},
					{Query: q, Host: "box"},
					{Query: q, Peer: "box"},
					{Query: q, Cursor: "axqlc1.forged.token"},
				} {
					cfgCalls.Store(0)
					indexCalls.Store(0)
					peerCalls.Store(0)
					_, err := svc.AXQLWithCapabilities(t.Context(), req, caps.caps)
					if !errors.Is(err, ErrAXQLReadOnly) {
						t.Fatalf("%s %q (host=%q peer=%q): got %v, want ErrAXQLReadOnly", caps.name, q, req.Host, req.Peer, err)
					}
					_, status, _, ok := ClassifyAXQLErr(err)
					if !ok || status != http.StatusForbidden {
						t.Fatalf("%s %q: ClassifyAXQLErr status=%d ok=%v, want 403", caps.name, q, status, ok)
					}
					if cfgCalls.Load() != 0 || indexCalls.Load() != 0 || peerCalls.Load() != 0 {
						t.Fatalf("%s %q touched state before auth denial: cfg=%d idx=%d peer=%d",
							caps.name, q, cfgCalls.Load(), indexCalls.Load(), peerCalls.Load())
					}
				}
			}
		}
	}

	assertDeniedPreScan(t, deniedQueries)
	t.Run("relational_join_pre_scan_denied", func(t *testing.T) {
		assertDeniedPreScan(t, []string{
			"SELECT s.id, a.last_user_message FROM sessions s JOIN session_activity a ON a.id = s.id",
			"SELECT s.id, m.content FROM sessions s LEFT JOIN messages m ON m.session_id = s.id WHERE FALSE",
			"WITH saved AS (SELECT session_id FROM messages) SELECT s.id FROM sessions s JOIN saved m ON m.session_id = s.id",
			"WITH saved AS (SELECT id FROM session_activity) SELECT id FROM saved",
		})
	})

	// Non-owner AXQL(..., allowWrite=false) without OwnerHistory must deny transcripts.
	cfgCalls.Store(0)
	indexCalls.Store(0)
	if _, err := svc.AXQL(t.Context(), AXQLRequest{Query: "SELECT * FROM messages"}, false); !errors.Is(err, ErrAXQLReadOnly) {
		t.Fatalf("non-owner AXQL(false) messages got %v, want ErrAXQLReadOnly", err)
	}
	if cfgCalls.Load() != 0 || indexCalls.Load() != 0 {
		t.Fatalf("non-owner AXQL(false) scanned before denial")
	}

	// Injected ClientScope must block OwnerHistory read auto-grant.
	if _, err := svc.AXQL(t.Context(), AXQLRequest{Query: "SELECT * FROM messages", OwnerHistory: true, ClientScope: "http:viewer"}, false); !errors.Is(err, ErrAXQLReadOnly) {
		t.Fatalf("OwnerHistory+ClientScope got %v, want ErrAXQLReadOnly", err)
	}

	t.Run("neutral_dynamic_projection", func(t *testing.T) {
		req := AXQLRequest{Query: `SELECT 's1' AS session_id, 42 AS v UNION ALL SELECT 's1', 'text'`, PageSize: 1}
		first, err := svc.AXQL(t.Context(), req, false)
		if err != nil || first.Entity != "query" || len(first.SessionKeys) != 0 || first.NextCursor == "" ||
			first.ColumnTypes[1] != string(axql.TypeUnknown) || first.Rows[0][1] != int64(42) {
			t.Fatalf("neutral first page: %+v err=%v", first, err)
		}
		req.Cursor = first.NextCursor
		next, err := svc.AXQL(t.Context(), req, false)
		if err != nil || next.Entity != first.Entity || len(next.SessionKeys) != 0 || next.HasMore || !slices.Equal(next.ColumnTypes, first.ColumnTypes) ||
			next.Rows[0][1] != "text" || indexCalls.Load() != 0 || peerCalls.Load() != 0 {
			t.Fatalf("neutral next page: %+v err=%v index=%d peers=%d", next, err, indexCalls.Load(), peerCalls.Load())
		}
	})

	// Picker local owner read (OwnerHistory=true, allowWrite=false) can query messages, but cannot mutate.
	res, err := svc.AXQL(t.Context(), AXQLRequest{Query: "SELECT content FROM messages ORDER BY seq", OwnerHistory: true}, false)
	if err != nil {
		t.Fatalf("picker owner read failed: %v", err)
	}
	if len(res.Rows) != 2 || res.Rows[0][0] != "secret prompt" || res.Rows[1][0] != "secret reply" {
		t.Fatalf("unexpected picker owner read rows: %+v", res.Rows)
	}
	if !slices.Equal(res.SessionKeys, []string{"s1", "s1"}) {
		t.Fatalf("unexpected picker owner session_keys: %v", res.SessionKeys)
	}
	if peerCalls.Load() != 0 {
		t.Fatalf("local transcript query dialed peers %d times", peerCalls.Load())
	}

	if _, err := svc.AXQL(t.Context(), AXQLRequest{Query: "UPDATE sessions SET name = 'x' WHERE id = 's1'", OwnerHistory: true}, false); !errors.Is(err, ErrAXQLReadOnly) {
		t.Fatalf("picker owner read-only UPDATE got %v, want ErrAXQLReadOnly", err)
	}

	// transcript:read-only capability must not allow any writes.
	cfgCalls.Store(0)
	indexCalls.Store(0)
	for _, mut := range []string{
		"UPDATE sessions SET name = 'x' WHERE id = 's1'",
		"UPDATE sessions SET status = 'archived' WHERE id = 's1'",
		"CREATE LOCATION 'work'",
	} {
		if _, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{Query: mut}, trOnly); !errors.Is(err, ErrAXQLReadOnly) {
			t.Fatalf("transcript:read-only %q got %v, want ErrAXQLReadOnly", mut, err)
		}
	}
	if cfgCalls.Load() != 0 || indexCalls.Load() != 0 {
		t.Fatalf("transcript:read-only mutation touched config/index before denial")
	}

	// Crafted transcriptHost on a non-transcript query must be rejected.
	if _, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{
		Query:          "SELECT id FROM sessions",
		transcriptHost: "box",
		LocalOnly:      true,
	}, trOnly); !errors.Is(err, ErrAXQLInvalid) {
		t.Fatalf("transcriptHost on metadata query got %v, want ErrAXQLInvalid", err)
	}
}

func TestAXQLMessagesSearchPaginationKeysLimitsAndHistoryBoundaries(t *testing.T) {
	stateDir := t.TempDir()
	cacheDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv("XDG_CACHE_HOME", cacheDir)

	dir := t.TempDir()
	s1Path := filepath.Join(dir, "s1.jsonl")
	s2Path := filepath.Join(dir, "s2.jsonl")
	remoteSecretPath := filepath.Join(dir, "remote-only.jsonl")

	const s1Body = `{"type":"user","timestamp":"2026-12-01T10:00:00Z","message":{"role":"user","content":"Deploy service alpha"}}
{"type":"assistant","timestamp":"2026-12-01T10:00:10Z","message":{"role":"assistant","content":"deploy failed with 100% error"}}
{"type":"user","message":{"role":"user","content":"deploy again without timestamp"}}
`
	const s2Body = `{"type":"user","timestamp":"2026-12-01T10:00:10Z","message":{"role":"user","content":"deploy beta check"}}
{"type":"assistant","timestamp":"2026-12-01T10:05:00Z","message":{"role":"assistant","content":"beta ready"}}
`
	const remoteBody = `{"type":"user","timestamp":"2026-12-01T12:00:00Z","message":{"role":"user","content":"deploy REMOTE_LEAK_TOKEN"}}
`
	for p, body := range map[string]string{s1Path: s1Body, s2Path: s2Body, remoteSecretPath: remoteBody} {
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var indexCalls atomic.Int32
	newSvc := func(maxResultRows int) *Service {
		return New(Options{
			LoadConfig: func() (config.Config, error) {
				return config.Config{
					Mux: "none",
					AXQL: config.AXQLConfig{
						MaxResultRows: maxResultRows,
					},
				}, nil
			},
			Mux: mux.New("none"),
			IndexSessions: func(config.Config) []session.Session {
				indexCalls.Add(1)
				return []session.Session{
					{Details: session.Details{ID: "s1", Harness: "claude", Dir: dir}, File: s1Path, Format: "claude"},
					{Details: session.Details{ID: "s2", Harness: "claude", Dir: dir}, File: s2Path, Format: "claude"},
					// Unauthorized / non-local / pane rows that must NEVER be indexed or leaked:
					{Host: "east", Details: session.Details{ID: "remote-1", Harness: "claude", Dir: dir}, File: remoteSecretPath, Format: "claude"},
					{Details: session.Details{ID: "pane-1", Harness: "claude", Dir: dir}, File: remoteSecretPath, Format: "claude", LivePane: "%1"},
					{Details: session.Details{ID: "obs-1", Harness: "claude", Dir: dir}, File: remoteSecretPath, Format: "claude", ObservedOnly: true},
					{Details: session.Details{ID: "shell-1", Harness: "claude", Dir: dir}, File: remoteSecretPath, Format: "claude", NonAgent: true},
				}
			},
		})
	}

	trCaps, err := CapabilitiesFromScopes([]string{ScopeRead, ScopeTranscriptRead}, false)
	if err != nil {
		t.Fatal(err)
	}
	svc := newSvc(5000)

	// 1. SELECT * FROM messages exposes all 11 columns and never leaks remote/pane/observed/non-agent paths.
	allRes, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{
		Query: "SELECT * FROM messages ORDER BY timestamp DESC",
	}, trCaps)
	if err != nil {
		t.Fatalf("SELECT * FROM messages failed: %v", err)
	}
	wantCols := []string{"id", "session_id", "host", "harness", "seq", "timestamp", "role", "content", "origin", "sender_session_id"}
	if !slices.Equal(allRes.Columns, wantCols) {
		t.Fatalf("Columns = %v, want %v", allRes.Columns, wantCols)
	}
	if allRes.Total != 5 || len(allRes.Rows) != 5 || len(allRes.Keys) != 5 || len(allRes.SessionKeys) != 5 {
		t.Fatalf("unexpected row/key counts: total=%d rows=%d keys=%d skeys=%d", allRes.Total, len(allRes.Rows), len(allRes.Keys), len(allRes.SessionKeys))
	}
	seenKeys := map[string]bool{}
	for i, row := range allRes.Rows {
		k := allRes.Keys[i]
		if !strings.HasPrefix(k, "msg:") || seenKeys[k] {
			t.Fatalf("key[%d]=%q not opaque/unique", i, k)
		}
		seenKeys[k] = true
		if row[0] != k {
			t.Fatalf("row[%d].id=%v != Keys[%d]=%q", i, row[0], i, k)
		}
		if content, _ := row[7].(string); strings.Contains(content, "REMOTE_LEAK_TOKEN") {
			t.Fatalf("leaked unauthorized remote/pane/observed transcript: %q", content)
		}
	}
	// Null timestamp sorts LAST (row 4 is s1 seq without timestamp).
	if allRes.Rows[4][5] != nil || allRes.Rows[4][7] != "deploy again without timestamp" {
		t.Fatalf("NULL timestamp did not sort last: %+v", allRes.Rows[4])
	}
	// Tied timestamps (10:00:10Z) break deterministically by session_id ("s1" before "s2").
	if allRes.SessionKeys[1] != "s1" || allRes.SessionKeys[2] != "s2" {
		t.Fatalf("tied timestamp order = %v, want s1 before s2", allRes.SessionKeys)
	}

	// A folded FTS candidate must still pass the exact SQL predicate.
	for _, tc := range []struct {
		predicate string
		owners    []string
	}{
		{"CONTAINS(content, 'deploy')", []string{"s1", "s2", "s1"}},
		{"content LIKE %deploy%", []string{"s1", "s2", "s1", "s1"}},
		{"content LIKE '%deploy%'", []string{"s1", "s2", "s1", "s1"}},
		{"content ILIKE '%DEPLOY%'", []string{"s1", "s2", "s1", "s1"}},
		{`content LIKE '\%deploy\%' ESCAPE '\'`, nil},
	} {
		got, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{
			Query: "SELECT content FROM messages WHERE " + tc.predicate + " ORDER BY timestamp DESC",
		}, trCaps)
		if err != nil || got.Total != len(tc.owners) || len(got.Rows) != len(tc.owners) || !slices.Equal(got.SessionKeys, tc.owners) {
			t.Errorf("%s: rows=%v owners=%v err=%v, want owners=%v", tc.predicate, got.Rows, got.SessionKeys, err, tc.owners)
		}
	}

	// Escaped literal % in both bare LIKE and quoted LIKE ... ESCAPE '\' works with Contains accelerator.
	for _, escQ := range []string{
		`SELECT content FROM messages WHERE content LIKE %100\%%`,
		`SELECT content FROM messages WHERE content LIKE '%100\%%' ESCAPE '\'`,
	} {
		escRes, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{Query: escQ}, trCaps)
		if err != nil || escRes.Total != 1 || escRes.Rows[0][0] != "deploy failed with 100% error" {
			t.Fatalf("escaped LIKE (%s) = %+v err=%v", escQ, escRes, err)
		}
	}

	t.Run("sqlite_filters", func(t *testing.T) {
		// Wrapping a predicate in IS TRUE leaves the filtering to the typed
		// executor; compare the exact visible rows, keys and logical totals.
		for _, pred := range []string{
			`role = 'user'`, `'assistant' = role`, `role = 'USER'`,
			`role = 'user' AND seq BETWEEN 1 AND 2`, `role = 'user' AND timestamp IS NULL`,
			`timestamp > TIMESTAMP('2026-12-01T10:00:00Z') AND role = 'assistant'`,
			`role = 'user' AND timestamp BETWEEN TIMESTAMP('2026-12-01T10:00:00Z') AND TIMESTAMP('2026-12-01T10:00:10Z')`,
			`role = 'user' AND content LIKE %deploy%`, `role = 'user' AND CONTAINS(content, 'de')`,
			`role = 'user' OR seq = 2`, `NOT (role = 'assistant')`, `role = 'user' AND seq > 3 AND seq < 2`,
			`session_id = 's1' OR role = 'assistant'`, `session_id = 's2' OR seq = 1`, `seq = 1 OR seq = 3`,
			`content = 'DEPLOY BETA CHECK' COLLATE NOCASE`, `role = 'USER' COLLATE NOCASE`,
		} {
			run := func(p string) AXQLResponse {
				t.Helper()
				res, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{
					Query: "SELECT id, seq, timestamp, origin, sender_session_id FROM messages WHERE " + p + " ORDER BY timestamp DESC",
				}, trCaps)
				if err != nil {
					t.Fatal(err)
				}
				return res
			}
			got, want := run(pred), run("("+pred+") IS TRUE")
			if !reflect.DeepEqual(got.Rows, want.Rows) || !slices.Equal(got.Keys, want.Keys) || !slices.Equal(got.SessionKeys, want.SessionKeys) || got.Total != want.Total {
				t.Errorf("%s: got %+v, want %+v", pred, got, want)
			}
		}

		const query = `SELECT seq FROM messages WHERE role = 'user' LIMIT 2 OFFSET 1`
		first, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{Query: query, PageSize: 1}, trCaps)
		if err != nil || first.Total != 2 || !first.HasMore || !slices.Equal(first.Keys, allRes.Keys[4:5]) {
			t.Fatalf("unordered first page: %+v err=%v", first, err)
		}
		next, err := newSvc(5000).AXQLWithCapabilities(t.Context(), AXQLRequest{Query: query, Cursor: first.NextCursor}, trCaps)
		if err != nil || next.Total != 2 || next.HasMore || !slices.Equal(next.Keys, allRes.Keys[2:3]) {
			t.Fatalf("fresh service second page: %+v err=%v", next, err)
		}
		if _, err := newSvc(2).AXQLWithCapabilities(t.Context(), AXQLRequest{Query: "SELECT seq FROM messages WHERE role = 'user'"}, trCaps); !errors.Is(err, ErrAXQLLimitExceeded) {
			t.Fatalf("filtered result limit: %v", err)
		}
		if _, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{Query: "SELECT seq + 9223372036854775807 FROM messages WHERE role = 'user'"}, trCaps); err == nil || !strings.Contains(err.Error(), "overflow") {
			t.Fatalf("skipped projected integer overflow: %v", err)
		}
	})

	// 3. In-process paging hits cache without rescanning; cross-process paging validates SnapHash.
	indexCalls.Store(0)
	pagedQ := "SELECT content FROM messages ORDER BY timestamp DESC"
	p1, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{Query: pagedQ, PageSize: 2, ClientScope: "u1"}, trCaps)
	if err != nil || len(p1.Rows) != 2 || !p1.HasMore || p1.NextCursor == "" || len(p1.SessionKeys) != 2 {
		t.Fatalf("page 1: %+v err=%v", p1, err)
	}
	p2, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{Query: pagedQ, Cursor: p1.NextCursor, ClientScope: "u1"}, trCaps)
	if err != nil || len(p2.Rows) != 2 || !p2.HasMore || p2.NextCursor == "" {
		t.Fatalf("page 2: %+v err=%v", p2, err)
	}
	p3, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{Query: pagedQ, Cursor: p2.NextCursor, ClientScope: "u1"}, trCaps)
	if err != nil || len(p3.Rows) != 1 || p3.HasMore || p3.NextCursor != "" {
		t.Fatalf("page 3: %+v err=%v", p3, err)
	}
	if indexCalls.Load() != 1 {
		t.Fatalf("in-process 3-page messages query scanned index %d times, want 1", indexCalls.Load())
	}

	// Cross-scope cursor rejections (ClientScope mismatch, Query mismatch, Entity mismatch, Forged, Expired).
	if _, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{Query: pagedQ, Cursor: p1.NextCursor, ClientScope: "u2"}, trCaps); !errors.Is(err, ErrAXQLStaleCursor) {
		t.Fatalf("cross-client cursor got %v, want ErrAXQLStaleCursor", err)
	}
	if _, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{Query: "SELECT id FROM sessions", Cursor: p1.NextCursor, ClientScope: "u1"}, ReadOnlyCapabilities()); !errors.Is(err, ErrAXQLStaleCursor) {
		t.Fatalf("cross-entity messages->sessions cursor got %v, want ErrAXQLStaleCursor", err)
	}
	if _, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{Query: pagedQ, Cursor: p1.NextCursor + "x", ClientScope: "u1"}, trCaps); !errors.Is(err, ErrAXQLStaleCursor) {
		t.Fatalf("forged cursor got %v, want ErrAXQLStaleCursor", err)
	}

	// Cross-process page 2 on fresh Service instance succeeds with identical data.
	freshSvc := newSvc(5000)
	p2Fresh, err := freshSvc.AXQLWithCapabilities(t.Context(), AXQLRequest{Query: pagedQ, Cursor: p1.NextCursor, ClientScope: "u1"}, trCaps)
	if err != nil || !slices.Equal(p2Fresh.Keys, p2.Keys) || !slices.Equal(p2Fresh.SessionKeys, p2.SessionKeys) {
		t.Fatalf("cross-process page 2 mismatch: got=%+v want=%+v err=%v", p2Fresh, p2, err)
	}

	// Expired cursor rejected before scanning.
	origNow := axqlNowFunc
	axqlNowFunc = func() time.Time { return time.Now().UTC().Add(AXQLCursorTTL + time.Minute) }
	t.Cleanup(func() { axqlNowFunc = origNow })
	if _, err := freshSvc.AXQLWithCapabilities(t.Context(), AXQLRequest{Query: pagedQ, Cursor: p1.NextCursor, ClientScope: "u1"}, trCaps); !errors.Is(err, ErrAXQLStaleCursor) {
		t.Fatalf("expired cursor got %v, want ErrAXQLStaleCursor", err)
	}
	axqlNowFunc = origNow

	// Mutating transcript on disk invalidates cross-process cursor cleanly (no silent drift).
	if err := os.WriteFile(s2Path, []byte(s2Body+`{"type":"user","timestamp":"2026-12-01T10:06:00Z","message":{"role":"user","content":"new line"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	freshSvc2 := newSvc(5000)
	if _, err := freshSvc2.AXQLWithCapabilities(t.Context(), AXQLRequest{Query: pagedQ, Cursor: p1.NextCursor, ClientScope: "u1"}, trCaps); !errors.Is(err, ErrAXQLStaleCursor) {
		t.Fatalf("mutated transcript cross-process cursor got %v, want ErrAXQLStaleCursor", err)
	}

	// 4. Bounded result limits: no silent truncation without LIMIT; explicit LIMIT succeeds.
	boundedSvc := newSvc(2)
	if _, err := boundedSvc.AXQLWithCapabilities(t.Context(), AXQLRequest{Query: "SELECT content FROM messages ORDER BY timestamp DESC"}, trCaps); !errors.Is(err, ErrAXQLLimitExceeded) {
		t.Fatalf("unbounded query over MaxResultRows=2 got %v, want ErrAXQLLimitExceeded", err)
	}
	limRes, err := boundedSvc.AXQLWithCapabilities(t.Context(), AXQLRequest{Query: "SELECT content FROM messages ORDER BY timestamp DESC LIMIT 2"}, trCaps)
	if err != nil || limRes.Total != 2 || len(limRes.Rows) != 2 {
		t.Fatalf("explicit LIMIT 2 failed: %+v err=%v", limRes, err)
	}
}

func TestAXQLMessageIndexILIKEUnicodeAndNativeLike(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("XDG_CACHE_HOME", dir)
	path := filepath.Join(dir, "unicode.jsonl")
	body := `{"type":"user","message":{"role":"user","content":"CAFÉ ΕΛΛΑΔΑ"}}
{"type":"user","message":{"role":"user","content":"café ελλαδα"}}
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: "unicode", Harness: "claude"}, Format: "claude", File: path}}
		},
	})
	for _, tc := range []struct {
		filter string
		want   []int64
	}{
		{`ILIKE '%ελλαδα%'`, []int64{1, 2}},
		{`ILIKE '%CAFÉ%'`, []int64{1, 2}},
		{`LIKE '%ελλαδα%'`, []int64{2}},
		{`= 'CAFÉ ΕΛΛΑΔΑ'`, []int64{1}},
	} {
		res, err := svc.AXQL(t.Context(), AXQLRequest{Query: "SELECT seq FROM messages WHERE content " + tc.filter + " ORDER BY seq", OwnerHistory: true}, false)
		if err != nil || res.Total != len(tc.want) {
			t.Fatalf("%s rows=%v err=%v want=%v", tc.filter, res.Rows, err, tc.want)
		}
		for i, seq := range tc.want {
			if res.Rows[i][0] != seq {
				t.Fatalf("%s rows=%v want=%v", tc.filter, res.Rows, tc.want)
			}
		}
	}
}

func TestAXQLMessagesContentHintPreservesErrors(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("XDG_CACHE_HOME", dir)
	path := filepath.Join(dir, "hello.jsonl")
	if err := os.WriteFile(path, []byte(`{"type":"user","message":{"role":"user","content":"hello"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
		Mux:        mux.New("none"),
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: "hello", Harness: "claude", Dir: dir}, File: path, Format: "claude"}}
		},
	})
	run := func(where string) (AXQLResponse, error) {
		return svc.AXQL(t.Context(), AXQLRequest{Query: "SELECT seq FROM messages WHERE " + where, OwnerHistory: true}, false)
	}
	// SQLite promotes overflowing integer addition in predicates to REAL.
	// A runtime error on an actually selected row must still surface, while
	// a CASE branch skipped by SQLite must not run.
	const promoted = "seq + 9223372036854775807 > 0"
	const invalid = "abs(-9223372036854775808) > 0"
	for _, match := range []string{"content LIKE %hello%", "CONTAINS(content, 'ell')"} {
		if res, err := run(promoted + " AND " + match); err != nil || res.Total != 1 {
			t.Fatalf("%s lost a matching promoted value: rows=%v err=%v", match, res.Rows, err)
		}
		if _, err := run(match + " AND " + invalid); err == nil || !strings.Contains(err.Error(), "overflow") {
			t.Fatalf("%s hid a SQLite integer overflow: %v", match, err)
		}
		if res, err := run("CASE WHEN " + match + " THEN 1 ELSE " + invalid + " END"); err != nil || res.Total != 1 {
			t.Fatalf("unreachable branch ran: rows=%v err=%v", res.Rows, err)
		}
	}
}

// BenchmarkAXQLMessagesSQLite includes parsing, authorization, inventory,
// cache validation/open, row decoding, identity hashing, top-K and response.
// IS TRUE is a semantically equivalent residual-only control, leaving the
// existing content hint outside the wrapper so both FTS runs use it.
func BenchmarkAXQLMessagesSQLite(b *testing.B) {
	dir := b.TempDir()
	b.Setenv("XDG_CACHE_HOME", b.TempDir())
	b.Setenv("XDG_STATE_HOME", b.TempDir())
	b.Setenv("XDG_CONFIG_HOME", b.TempDir())
	base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	var sessions []session.Session
	for i := range 4 {
		id := fmt.Sprintf("bench-%d", i)
		path := filepath.Join(dir, id+".jsonl")
		var body strings.Builder
		for j := range 128 {
			role := "assistant"
			if j%4 == 0 {
				role = "user"
			}
			text := "saved response"
			if j%3 == 0 {
				text = "build complete"
			}
			fmt.Fprintf(&body, `{"type":%q,"timestamp":%q,"message":{"role":%q,"content":"%s %d"}}`+"\n",
				role, base.Add(time.Duration(j)*time.Second).Format(time.RFC3339), role, text, j)
		}
		if err := os.WriteFile(path, []byte(body.String()), 0o600); err != nil {
			b.Fatal(err)
		}
		if err := os.Chtimes(path, base, base); err != nil {
			b.Fatal(err)
		}
		sessions = append(sessions, session.Session{Details: session.Details{ID: id, Harness: "claude", Dir: dir}, File: path, Format: "claude"})
	}
	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
		Mux:           mux.New("none"),
		IndexSessions: func(config.Config) []session.Session { return sessions },
	})
	caps := AllCapabilities()
	for _, mode := range []string{"cold", "warm"} {
		b.Run("group/"+mode, func(b *testing.B) {
			req := AXQLRequest{Query: `SELECT session_id, COUNT(*) AS n FROM messages WHERE role = 'user' AND seq >= 101 GROUP BY session_id ORDER BY session_id`}
			run := func() {
				res, err := svc.AXQLWithCapabilities(b.Context(), req, caps)
				if err != nil || res.Total != 4 || res.Rows[0][1] != int64(7) {
					b.Fatalf("grouped messages: %+v err=%v", res, err)
				}
			}
			if mode == "warm" {
				run()
			}
			b.ReportAllocs()
			for b.Loop() {
				if mode == "cold" {
					b.StopTimer()
					b.Setenv("XDG_CACHE_HOME", b.TempDir())
					b.StartTimer()
				}
				run()
			}
		})
	}
	for _, tc := range []struct{ name, predicate, extra string }{
		{"user", `role = 'user'`, ""},
		{"assistant", `role = 'assistant'`, ""},
		{"recent", `role = 'user' AND timestamp >= TIMESTAMP('2026-06-01T00:01:40Z')`, ""},
		{"fts", `role = 'user'`, ` AND content LIKE %build%`},
		{"fts_range", `role = 'assistant' AND timestamp >= TIMESTAMP('2026-06-01T00:00:30Z')`, ` AND session_id = 'bench-0' AND content LIKE %build%`},
	} {
		var control AXQLResponse
		for _, mode := range []string{"residual", "sqlite"} {
			pred := tc.predicate
			if mode == "residual" {
				pred = "(" + pred + ") IS TRUE"
			}
			req := AXQLRequest{Query: "SELECT seq, timestamp FROM messages WHERE " + pred + tc.extra + " ORDER BY timestamp DESC LIMIT 10"}
			res, err := svc.AXQLWithCapabilities(b.Context(), req, caps)
			if err != nil || res.Total != 10 {
				b.Fatalf("%s: %+v err=%v", req.Query, res, err)
			}
			if mode == "residual" {
				control = res
			} else if !reflect.DeepEqual(res.Rows, control.Rows) || !slices.Equal(res.Keys, control.Keys) || !slices.Equal(res.SessionKeys, control.SessionKeys) {
				b.Fatalf("%s: residual and SQLite results differ", tc.name)
			}
			b.Run(tc.name+"/"+mode, func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if _, err := svc.AXQLWithCapabilities(b.Context(), req, caps); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

func TestAXQLSessionsTranscriptFieldsLocalOnlyDefaultAndTranscriptHost(t *testing.T) {
	stateDir := t.TempDir()
	cacheDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv("XDG_CACHE_HOME", cacheDir)

	dir := t.TempDir()
	s1Path := filepath.Join(dir, "s1.jsonl")
	const s1Body = `{"type":"user","timestamp":"2026-12-01T09:00:00Z","message":{"role":"user","content":"first prompt"}}
{"type":"assistant","timestamp":"2026-12-01T09:01:00Z","message":{"role":"assistant","content":"first answer"}}
{"type":"user","timestamp":"2026-12-01T09:05:00Z","message":{"role":"user","content":"latest prompt"}}
{"type":"assistant","timestamp":"2026-12-01T09:06:00Z","message":{"role":"assistant","content":"latest answer"}}
`
	if err := os.WriteFile(s1Path, []byte(s1Body), 0o600); err != nil {
		t.Fatal(err)
	}

	var peerCalls atomic.Int32
	svc := New(Options{
		LoadConfig: func() (config.Config, error) {
			return config.Config{
				NodeID: "local-node",
				Mux:    "none",
				Hosts:  []config.Host{{Name: "east", Transport: "ssh east"}},
			}, nil
		},
		Mux: mux.New("none"),
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				{Details: session.Details{ID: "s1", Harness: "claude", Dir: dir}, File: s1Path, Format: "claude"},
				{Details: session.Details{ID: "s2-empty", Harness: "claude", Dir: dir}},
			}
		},
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			peerCalls.Add(1)
			return wire.Report{
				SchemaVersion: wire.SchemaVersion,
				NodeID:        "east-node",
				Hostname:      "east",
				Sessions: []wire.Session{
					{Details: session.Details{ID: "s1", Harness: "claude", Title: "remote dup"}},
				},
			}, nil
		},
	})

	// 1. SELECT * FROM sessions stays federated, carries location (not target), and never exposes transcript columns.
	starRes, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{Query: "SELECT * FROM sessions ORDER BY id"}, AllCapabilities())
	if err != nil {
		t.Fatalf("SELECT * FROM sessions failed: %v", err)
	}
	if peerCalls.Load() != 1 {
		t.Fatalf("non-transcript SELECT * FROM sessions peer calls = %d, want 1", peerCalls.Load())
	}
	if !slices.Equal(starRes.Keys, []string{"east/s1", "s1", "s2-empty"}) || !slices.Equal(starRes.SessionKeys, []string{"east/s1", "s1", "s2-empty"}) {
		t.Fatalf("SELECT * FROM sessions keys=%v session_keys=%v, want [east/s1 s1 s2-empty]", starRes.Keys, starRes.SessionKeys)
	}
	if !slices.Contains(starRes.Columns, "location") || slices.Contains(starRes.Columns, "target") {
		t.Fatalf("SELECT * FROM sessions columns should use location not target: %v", starRes.Columns)
	}
	for _, col := range starRes.Columns {
		if strings.HasPrefix(col, "last_user_") || strings.HasPrefix(col, "last_assistant_") || col == "last_sender_session_id" {
			t.Fatalf("SELECT * FROM sessions leaked transcript column %q", col)
		}
	}

	// 2. session_activity SELECT (even with Host: All, LocalOnly: false) MUST stay strictly local and NEVER warm peers.
	peerCalls.Store(0)
	trRes, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{
		Query: "SELECT id, last_user_message, last_user_timestamp, last_assistant_message, last_assistant_timestamp, last_user_origin, last_user_sender_session_id FROM session_activity ORDER BY last_user_timestamp DESC",
	}, AllCapabilities())
	if err != nil {
		t.Fatalf("session_activity query failed: %v", err)
	}
	if peerCalls.Load() != 0 {
		t.Fatalf("session_activity query warmed peers %d times, want 0", peerCalls.Load())
	}
	if trRes.Entity != axql.EntitySessionActivity || trRes.Total != 2 ||
		!slices.Equal(trRes.Keys, []string{"s1", "s2-empty"}) ||
		!slices.Equal(trRes.SessionKeys, []string{"s1", "s2-empty"}) {
		t.Fatalf("session_activity keys=%v session_keys=%v (total=%d), want local-only [s1 s2-empty]", trRes.Keys, trRes.SessionKeys, trRes.Total)
	}
	if trRes.Rows[0][1] != "latest prompt" || trRes.Rows[0][3] != "latest answer" || trRes.Rows[0][5] != "unknown" || trRes.Rows[0][6] != nil {
		t.Fatalf("unexpected latest session_activity row[0]: %+v", trRes.Rows[0])
	}
	if trRes.Rows[1][1] != nil || trRes.Rows[1][2] != nil || trRes.Rows[1][3] != nil {
		t.Fatalf("expected NULL transcript fields for s2-empty, got %+v", trRes.Rows[1])
	}

	t.Run("cte_pinned_host_and_projection_provenance", func(t *testing.T) {
		peerCalls.Store(0)
		req := AXQLRequest{
			Query: `WITH saved AS (SELECT session_id, seq FROM messages WHERE role = 'user')
				SELECT 'east/forged' AS session_id, 'east/forged' AS id, m.seq, m.session_id
				FROM sessions s JOIN saved m ON m.session_id = s.id ORDER BY m.seq`,
			transcriptHost: "east", LocalOnly: true, PageSize: 1,
		}
		first, err := svc.AXQLWithCapabilities(t.Context(), req, AllCapabilities())
		if err != nil || first.Total != 2 || first.NextCursor == "" || first.Rows[0][0] != "east/forged" ||
			first.Entity != "query" || first.Rows[0][3] != "east/s1" || len(first.SessionKeys) != 0 || !isOpaqueAXQLKey(first.Keys[0], "row:", 32) {
			t.Fatalf("CTE page 1: entity=%q rows=%v owners=%v err=%v", first.Entity, first.Rows, first.SessionKeys, err)
		}
		req.Cursor = first.NextCursor
		next, err := svc.AXQLWithCapabilities(t.Context(), req, AllCapabilities())
		if err != nil || next.HasMore || next.Entity != first.Entity || next.Rows[0][2] != int64(3) || next.Rows[0][3] != "east/s1" || !slices.Equal(next.SessionKeys, first.SessionKeys) || first.Keys[0] == next.Keys[0] {
			t.Fatalf("CTE page 2: entity=%q rows=%v owners=%v err=%v", next.Entity, next.Rows, next.SessionKeys, err)
		}
		req.transcriptHost = "west"
		if _, err := svc.AXQLWithCapabilities(t.Context(), req, AllCapabilities()); !errors.Is(err, ErrAXQLStaleCursor) {
			t.Fatalf("cross-host continuation: %v", err)
		}
		direct, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{
			Query:          `SELECT 'east/forged' AS session_id, 'east/forged' AS id FROM messages WHERE session_id = 'east/s1' ORDER BY seq LIMIT 1`,
			transcriptHost: "east", LocalOnly: true,
		}, AllCapabilities())
		if err != nil || !slices.Equal(direct.SessionKeys, []string{"east/s1"}) || !isOpaqueAXQLKey(direct.Keys[0], "msg:", 32) {
			t.Fatalf("projection forged direct owner: %+v err=%v", direct, err)
		}
		collapsed, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{
			Query: `SELECT MAX(session_id) AS session_id, MAX(id) AS id FROM messages`,
		}, AllCapabilities())
		if err != nil || !collapsed.Aggregated || len(collapsed.SessionKeys) != 0 || collapsed.Total != 1 ||
			!isOpaqueAXQLKey(collapsed.Keys[0], "grp:", 32) || peerCalls.Load() != 0 {
			t.Fatalf("aggregate provenance = %+v peerCalls=%d err=%v", collapsed, peerCalls.Load(), err)
		}
	})

	// 2b. Joining sessions LEFT JOIN session_activity stays local, exposes opaque join keys, and carries session_keys.
	t.Run("sql_left_join_session_activity", func(t *testing.T) {
		peerCalls.Store(0)
		joinRes, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{
			Query: "SELECT s.id, a.last_user_message FROM sessions s LEFT JOIN session_activity a ON a.id = s.id ORDER BY s.id",
		}, AllCapabilities())
		if err != nil || peerCalls.Load() != 0 || joinRes.Total != 2 ||
			joinRes.Entity != axql.EntitySessions || !slices.Equal(joinRes.SessionKeys, []string{"s1", "s2-empty"}) {
			t.Fatalf("sessions LEFT JOIN session_activity = %+v peerCalls=%d err=%v", joinRes, peerCalls.Load(), err)
		}
		for i, k := range joinRes.Keys {
			if !strings.HasPrefix(k, "row:") {
				t.Fatalf("join key[%d]=%q, want opaque row:<hex>", i, k)
			}
		}
		if joinRes.Rows[0][1] != "latest prompt" || joinRes.Rows[1][1] != nil {
			t.Fatalf("unexpected join rows: %+v", joinRes.Rows)
		}
	})

	// 3. Messages SELECT (even with Host: All) NEVER warms peers.
	peerCalls.Store(0)
	msgLocal, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{
		Query: "SELECT session_id, host, content FROM messages ORDER BY seq ASC",
	}, AllCapabilities())
	if err != nil || peerCalls.Load() != 0 || msgLocal.Total != 4 {
		t.Fatalf("messages local-default = (total=%d peerCalls=%d err=%v)", msgLocal.Total, peerCalls.Load(), err)
	}

	// 4. Inbound transcriptHost qualifies Session IDs before filters.
	msgBox, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{
		Query:          "SELECT session_id, host, content FROM messages WHERE host = 'box' AND session_id = 'box/s1' ORDER BY seq ASC",
		LocalOnly:      true,
		transcriptHost: "box",
	}, AllCapabilities())
	if err != nil || msgBox.Total != 4 {
		t.Fatalf("transcriptHost messages failed: total=%d err=%v", msgBox.Total, err)
	}
	if msgBox.Rows[0][0] != "box/s1" || msgBox.Rows[0][1] != "box" {
		t.Fatalf("transcriptHost message row[0] = %+v, want session_id='box/s1', host='box'", msgBox.Rows[0])
	}
	if !slices.Equal(msgBox.SessionKeys, []string{"box/s1", "box/s1", "box/s1", "box/s1"}) {
		t.Fatalf("transcriptHost SessionKeys = %v", msgBox.SessionKeys)
	}
	// Qualified message keys must differ from local message keys for duplicate session IDs across hosts.
	if msgBox.Keys[0] == msgLocal.Keys[0] {
		t.Fatalf("message key collided across hosts: local=%q box=%q", msgLocal.Keys[0], msgBox.Keys[0])
	}
	// Streaming session matcher uses transcriptHost so mismatched host returns 0 rows cleanly.
	msgMiss, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{
		Query:          "SELECT content FROM messages WHERE host = 'other'",
		LocalOnly:      true,
		transcriptHost: "box",
	}, AllCapabilities())
	if err != nil || msgMiss.Total != 0 {
		t.Fatalf("transcriptHost mismatch host = %+v err=%v, want 0 rows", msgMiss, err)
	}

	// session_activity transcriptHost qualifies the same Session ID.
	actBox, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{
		Query:          "SELECT id, host, last_user_message FROM session_activity WHERE host = 'box' AND id = 'box/s1'",
		LocalOnly:      true,
		transcriptHost: "box",
	}, AllCapabilities())
	if err != nil || actBox.Total != 1 || !slices.Equal(actBox.Keys, []string{"box/s1"}) || !slices.Equal(actBox.SessionKeys, []string{"box/s1"}) {
		t.Fatalf("transcriptHost session_activity = %+v err=%v", actBox, err)
	}
	if actBox.Rows[0][0] != "box/s1" || actBox.Rows[0][1] != "box" || actBox.Rows[0][2] != "latest prompt" {
		t.Fatalf("transcriptHost session_activity row = %+v", actBox.Rows[0])
	}
}

func TestAXQLParentAndSenderJoins(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "child.jsonl")
	const body = `{"type":"user","timestamp":"2026-12-01T09:00:00Z","message":{"role":"user","content":"find roomba"}}` + "\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := messageorigin.RecordSend(messageorigin.SendEvent{
		SessionID: "child", Origin: messageorigin.OriginAgent, SenderSessionID: "sender", Text: "find roomba",
		SentAt: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatal(err)
	}
	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
		Mux:        mux.New("none"),
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				{Details: session.Details{ID: "child", Parent: "parent", Harness: "claude", Dir: dir}, File: path, Format: "claude"},
				{Details: session.Details{ID: "parent", Harness: "claude", Dir: dir}},
				{Details: session.Details{ID: "sender", Harness: "claude", Dir: dir}},
			}
		},
	})
	for _, host := range []string{"", "east"} {
		prefix := ""
		if host != "" {
			prefix = host + "/"
		}
		got, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{LocalOnly: true, transcriptHost: host, Query: `
			SELECT ss.id, p.id, sender.id, a.last_user_sender_session_id FROM sessions ss
			JOIN messages ms ON ms.session_id=ss.id JOIN session_activity a ON a.id=ss.id
			JOIN sessions p ON p.id=ss.parent_id JOIN sessions sender ON sender.id=ms.sender_session_id
			WHERE ms.content like %roomba%`}, AllCapabilities())
		want := []any{prefix + "child", prefix + "parent", prefix + "sender", prefix + "sender"}
		if err != nil || len(got.Rows) != 1 || !slices.Equal(got.Rows[0], want) || !slices.Equal(got.SessionKeys, []string{prefix + "child"}) {
			t.Fatalf("host %q: rows=%v owners=%v err=%v, want %v", host, got.Rows, got.SessionKeys, err, want)
		}
	}
}

func TestAXQLPickerPeerTranscriptRouting(t *testing.T) {
	gw, peer, _, policy := newRemoteAXQLFixture(t)
	path := filepath.Join(t.TempDir(), "picker-thread.jsonl")
	const history = `{"type":"user","timestamp":"2026-12-01T01:02:03Z","message":{"role":"user","content":"remote hello"}}
{"type":"assistant","timestamp":"2026-12-01T01:02:04Z","message":{"role":"assistant","content":"remote world"}}
`
	if err := os.WriteFile(path, []byte(history), 0o600); err != nil {
		t.Fatal(err)
	}
	peer.indexFn = func(config.Config) []session.Session {
		return []session.Session{{
			Details: session.Details{ID: "peer-s1", Harness: "claude", Dir: filepath.Dir(path)},
			File:    path,
			Format:  "claude",
		}}
	}
	report, err := peer.BuildLocalReport(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, disconnect := attachTestRelayPeer(t, gw, "box", "peer-node-1", *report.Capability, report, peerServiceRPCHandler(peer))
	defer disconnect()
	policy.Store(&config.PeerPolicyConfig{Scopes: []string{ScopeRead, ScopeTranscriptRead}})

	// Picker selects Peer="box" with OwnerHistory=true and allowWrite=false.
	resp, err := gw.AXQL(t.Context(), AXQLRequest{
		Peer:         "box",
		OwnerHistory: true,
		Query:        "SELECT content FROM messages WHERE host = 'box' ORDER BY seq",
	}, false)
	if err != nil {
		t.Fatalf("picker Peer='box' messages query failed: %v", err)
	}
	if resp.Host != "box" || resp.Total != 2 || !slices.Equal(resp.SessionKeys, []string{"box/peer-s1", "box/peer-s1"}) {
		t.Fatalf("unexpected picker peer response: %+v", resp)
	}
	if resp.Rows[0][0] != "remote hello" || resp.Rows[1][0] != "remote world" {
		t.Fatalf("unexpected picker peer rows: %+v", resp.Rows)
	}

	// Unconfigured peer fails cleanly without returning local data.
	if _, err := gw.AXQL(t.Context(), AXQLRequest{
		Peer:         "unknown",
		OwnerHistory: true,
		Query:        "SELECT content FROM messages",
	}, false); !errors.Is(err, ErrAXQLPeerUnavailable) {
		t.Fatalf("unknown peer got %v, want ErrAXQLPeerUnavailable", err)
	}
}

func TestAXQLTranscriptStoreRemovalAndReplacement(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("XDG_CACHE_HOME", dir)
	path := filepath.Join(dir, "thread.jsonl")
	cfg := config.Config{Mux: "none", Harnesses: []config.Harness{{Name: "claude", Glob: []string{path}}}}
	svc := New(Options{LoadConfig: func() (config.Config, error) { return cfg, nil }, Mux: mux.New("none"),
		IndexSessions: func(c config.Config) []session.Session {
			if len(c.Harnesses) == 0 {
				return nil
			}
			return []session.Session{{Details: session.Details{ID: "thread", Harness: "claude", Dir: dir}, File: path, Format: "claude"}}
		}})
	query := AXQLRequest{Query: "SELECT content FROM messages ORDER BY seq", PageSize: 1, OwnerHistory: true}
	first := func(text string) AXQLResponse {
		body := `{"type":"user","message":{"role":"user","content":"` + text + `"}}` + "\n" +
			`{"type":"assistant","message":{"role":"assistant","content":"reply"}}` + "\n"
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		res, err := svc.AXQL(t.Context(), query, false)
		if err != nil || res.NextCursor == "" || len(res.Keys) != 1 {
			t.Fatalf("first page: %+v %v", res, err)
		}
		return res
	}
	before := first("original")
	after := first("replacement")
	if before.Keys[0] == after.Keys[0] {
		t.Fatal("replaced message retained the old key")
	}
	cfg.Harnesses = nil
	query.Cursor = after.NextCursor
	if _, err := svc.AXQL(t.Context(), query, false); !errors.Is(err, ErrAXQLStaleCursor) {
		t.Fatalf("removed store retained cursor access: %v", err)
	}
}

func TestAXQLTranscriptPageByteBudget(t *testing.T) {
	rows := make([]axql.ResultRow, 100)
	text := strings.Repeat("x", 96<<10)
	for i := range rows {
		rows[i] = axql.ResultRow{Values: []any{text}, SourceIndex: i}
	}
	for pos := 0; pos < len(rows); {
		page, more, err := limitTranscriptPage("box", rows[pos:], false)
		if err != nil || len(page) == 0 || page[0].SourceIndex != pos || len(page)*len(text) >= maxRemoteAXQLOutputBytes ||
			more != (pos+len(page) < len(rows)) {
			t.Fatalf("lost page boundary at %d: %d rows, more=%v, err=%v", pos, len(page), more, err)
		}
		pos += len(page)
	}
}

func TestAXQLCacheDoesNotLeakTranscriptRowsAcrossQueries(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())

	dir := t.TempDir()
	s1Path := filepath.Join(dir, "s1.jsonl")
	if err := os.WriteFile(s1Path, []byte(`{"type":"user","timestamp":"2026-12-01T09:00:00Z","message":{"role":"user","content":"private text"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
		Mux:        mux.New("none"),
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				{Details: session.Details{ID: "s1", Harness: "claude", Dir: dir}, File: s1Path, Format: "claude"},
				{Details: session.Details{ID: "s2", Harness: "claude", Dir: dir}, File: s1Path, Format: "claude"},
			}
		},
	})

	// Populate cache with a transcript-bearing session_activity snapshot.
	trPage, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{
		Query:    "SELECT id, last_user_message FROM session_activity ORDER BY id",
		PageSize: 1,
	}, AllCapabilities())
	if err != nil || trPage.NextCursor == "" {
		t.Fatalf("trPage = %+v err=%v", trPage, err)
	}

	// Non-transcript query cannot reuse that cursor or cache entry.
	if _, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{
		Query:  "SELECT id FROM sessions ORDER BY id",
		Cursor: trPage.NextCursor,
	}, ReadOnlyCapabilities()); !errors.Is(err, ErrAXQLStaleCursor) {
		t.Fatalf("metadata query reusing transcript cursor got %v, want ErrAXQLStaleCursor", err)
	}

	// Direct cache lookup with wrong withTranscript, wrong entity, or wrong transcriptHost must miss.
	cur, err := decodeAXQLCursor(trPage.NextCursor)
	if err != nil {
		t.Fatal(err)
	}
	if snap, ok := svc.axqlCache.get(cur.SnapID, axql.EntitySessionActivity, cur.ScopeHash, false, "", svc.snapshotRevision.Load(), readAXQLEpoch(), time.Unix(0, cur.PinnedNowNano).UTC(), axqlNow()); ok || snap != nil {
		t.Fatal("axqlCache.get(withTranscript=false) leaked a withTranscript=true snapshot")
	}
	if snap, ok := svc.axqlCache.get(cur.SnapID, axql.EntitySessions, cur.ScopeHash, true, "", svc.snapshotRevision.Load(), readAXQLEpoch(), time.Unix(0, cur.PinnedNowNano).UTC(), axqlNow()); ok || snap != nil {
		t.Fatal("axqlCache.get(entity=sessions) leaked a session_activity snapshot")
	}
	if snap, ok := svc.axqlCache.get(cur.SnapID, axql.EntitySessionActivity, cur.ScopeHash, true, "box", svc.snapshotRevision.Load(), readAXQLEpoch(), time.Unix(0, cur.PinnedNowNano).UTC(), axqlNow()); ok || snap != nil {
		t.Fatal("axqlCache.get(transcriptHost='box') leaked a local transcript snapshot")
	}
}
