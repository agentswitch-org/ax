package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/wire"
)

func newRemoteAXQLFixture(t *testing.T) (*Service, *Service, *axqlPlaceTestMux, *atomic.Pointer[config.PeerPolicyConfig]) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	workDir := t.TempDir()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	peerMux := &axqlPlaceTestMux{
		fakeMux: &fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    "tmux:peer-axql",
				Complete: true,
				Windows:  map[string]mux.LocationRecord{},
			},
		},
	}

	var peerPolicy atomic.Pointer[config.PeerPolicyConfig]
	peerPolicy.Store(&config.PeerPolicyConfig{})

	peerSvc := New(Options{
		LocalOnly: true,
		Mux:       peerMux,
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.NodeID = "peer-node-1"
			cfg.Mux = "tmux"
			cfg.AutoStores = new(false)
			cfg.PeerPolicy = *peerPolicy.Load()
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				{
					Details: session.Details{
						ID:      "peer-stop-1",
						Harness: "codex",
						Title:   "Stopped peer session",
						Dir:     workDir,
						Last:    now.Add(-2 * time.Hour),
						InTok:   420,
						OutTok:  99,
					},
					Format: "codex",
				},
			}
		},
	})

	localMux := &axqlPlaceTestMux{
		fakeMux: &fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    "tmux:local-axql",
				Complete: true,
				Windows:  map[string]mux.LocationRecord{},
			},
		},
	}

	gwSvc := New(Options{
		Mux: localMux,
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.NodeID = "gw-node-1"
			cfg.Mux = "tmux"
			cfg.AutoStores = new(false)
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				{
					Details: session.Details{
						ID:      "local-stop-1",
						Harness: "claude",
						Title:   "Local session",
						Dir:     workDir,
						Last:    now.Add(-1 * time.Hour),
					},
					Format: "claude",
				},
			}
		},
	})

	return gwSvc, peerSvc, peerMux, &peerPolicy
}

func TestRemoteAXQLNeutralAndDuplicateColumns(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	gw, peer, _, policy := newRemoteAXQLFixture(t)
	path := filepath.Join(t.TempDir(), "thread.jsonl")
	const history = `{"type":"user","timestamp":"2026-12-01T01:02:03Z","message":{"role":"user","content":"one"}}
{"type":"assistant","timestamp":"2026-12-01T01:02:04Z","message":{"role":"assistant","content":"two"}}
`
	if err := os.WriteFile(path, []byte(history), 0o600); err != nil {
		t.Fatal(err)
	}
	peer.indexFn = func(config.Config) []session.Session {
		return []session.Session{{Details: session.Details{ID: "saved", Harness: "claude"}, Format: "claude", File: path}}
	}
	report, err := peer.BuildLocalReport(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, disconnect := attachTestRelayPeer(t, gw, "box", "peer-node-1", *report.Capability, report, peerServiceRPCHandler(peer))
	defer disconnect()
	read, err := CapabilitiesFromScopes([]string{ScopeRead, ScopeTranscriptRead}, false)
	if err != nil {
		t.Fatal(err)
	}
	policy.Store(&config.PeerPolicyConfig{Scopes: read.Scopes()})
	req := AXQLRequest{Host: "box", PageSize: 1, Query: `SELECT seq AS v, content AS v, timestamp, CASE WHEN seq=1 THEN 42 ELSE 'second' END AS mixed FROM messages ORDER BY seq`}
	first, err := gw.AXQLWithCapabilities(t.Context(), req, read)
	if err != nil || !slices.Equal(first.Columns, []string{"v", "v", "timestamp", "mixed"}) ||
		!slices.Equal(first.ColumnTypes, []string{"int", "string", "timestamp", "unknown"}) ||
		!slices.Equal(first.SessionKeys, []string{"box/saved"}) || first.Rows[0][0] != int64(1) ||
		first.Rows[0][1] != "one" || first.Rows[0][2] != time.Date(2026, 12, 1, 1, 2, 3, 0, time.UTC) || first.Rows[0][3] != int64(42) || !first.HasMore {
		t.Fatalf("first page columns=%v types=%v rows=%v owners=%v err=%v", first.Columns, first.ColumnTypes, first.Rows, first.SessionKeys, err)
	}
	req.Cursor = first.NextCursor
	next, err := gw.AXQLWithCapabilities(t.Context(), req, read)
	if err != nil || next.HasMore || !slices.Equal(next.Columns, first.Columns) || !slices.Equal(next.ColumnTypes, first.ColumnTypes) ||
		!slices.Equal(next.SessionKeys, first.SessionKeys) || next.Rows[0][3] != "second" {
		t.Fatalf("next page columns=%v types=%v rows=%v owners=%v err=%v", next.Columns, next.ColumnTypes, next.Rows, next.SessionKeys, err)
	}
	for _, query := range []string{
		`WITH saved AS (SELECT session_id FROM messages) SELECT session_id AS id FROM saved`,
		`SELECT 'forged' AS id FROM messages WHERE seq=1 UNION ALL SELECT 'forged' FROM messages WHERE seq=2`,
	} {
		page, err := gw.AXQLWithCapabilities(t.Context(), AXQLRequest{Host: "box", Query: query}, read)
		if err != nil || page.Entity != "query" || len(page.SessionKeys) != 0 || len(page.Keys) != 2 || page.Keys[0] == page.Keys[1] {
			t.Fatalf("%s: entity=%q keys=%v owners=%v err=%v", query, page.Entity, page.Keys, page.SessionKeys, err)
		}
	}
}

func TestRemoteAXQLTranscriptSelection(t *testing.T) {
	gw, peer, _, policy := newRemoteAXQLFixture(t)
	path := filepath.Join(t.TempDir(), "thread.jsonl")
	const history = `{"type":"user","timestamp":"2026-12-01T01:02:03Z","message":{"role":"user","content":"one"}}
{"type":"assistant","timestamp":"2026-12-01T01:02:04Z","message":{"role":"assistant","content":"two"}}
`
	if err := os.WriteFile(path, []byte(history), 0o600); err != nil {
		t.Fatal(err)
	}
	peer.indexFn = func(config.Config) []session.Session {
		return []session.Session{{
			Details: session.Details{ID: "peer-stop-1", Harness: "claude", Dir: filepath.Dir(path)},
			File:    path, Format: "claude",
		}}
	}
	report, err := peer.BuildLocalReport(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, disconnect := attachTestRelayPeer(t, gw, "box", "peer-node-1", *report.Capability, report, peerServiceRPCHandler(peer))
	defer disconnect()
	read, err := CapabilitiesFromScopes([]string{ScopeRead, ScopeTranscriptRead}, false)
	if err != nil {
		t.Fatal(err)
	}
	policy.Store(&config.PeerPolicyConfig{Scopes: read.Scopes()})
	req := AXQLRequest{Host: "box", Query: "SELECT content FROM messages WHERE host = 'box' ORDER BY seq", PageSize: 1, ClientScope: "one"}
	if _, err := gw.AXQLWithCapabilities(t.Context(), req, ReadOnlyCapabilities()); !errors.Is(err, ErrAXQLReadOnly) {
		t.Fatalf("gateway should deny unscoped read: %v", err)
	}
	first, err := gw.AXQLWithCapabilities(t.Context(), req, read)
	if err != nil || !slices.Equal(first.SessionKeys, []string{"box/peer-stop-1"}) || len(first.Rows) != 1 || first.Rows[0][0] != "one" || first.NextCursor == "" {
		t.Fatalf("first page: %+v, %v", first, err)
	}
	req.Cursor = first.NextCursor
	req.ClientScope = "two"
	if _, err := gw.AXQLWithCapabilities(t.Context(), req, read); err == nil {
		t.Fatal("cursor survived a change of caller")
	}
	req.ClientScope = "one"
	second, err := gw.AXQLWithCapabilities(t.Context(), req, read)
	if err != nil || !slices.Equal(second.SessionKeys, first.SessionKeys) || len(second.Rows) != 1 || second.Rows[0][0] != "two" || second.Keys[0] == first.Keys[0] {
		t.Fatalf("second page: %+v, %v", second, err)
	}
	req.Cursor = ""
	// Large pages must continue from exactly the last delivered turn, even
	// when the requested row count fits but the encoded bytes do not.
	text := strings.Repeat("x", 96<<10)
	row := `{"type":"user","message":{"role":"user","content":"` + text + `"}}` + "\n"
	if err := os.WriteFile(path, bytes.Repeat([]byte(row), 100), 0o600); err != nil {
		t.Fatal(err)
	}
	large := AXQLRequest{Host: "box", Query: "SELECT seq, content FROM messages ORDER BY seq", PageSize: 100}
	seen := map[string]bool{}
	for len(seen) < 100 {
		page, err := gw.AXQLWithCapabilities(t.Context(), large, read)
		if err != nil || page.Total != 100 || len(page.Keys) == 0 || len(page.Keys) >= 100 {
			t.Fatalf("large result: rows=%d total=%d err=%v", len(page.Keys), page.Total, err)
		}
		for i, key := range page.Keys {
			if seen[key] || page.Rows[i][1] != text {
				t.Fatalf("duplicate or truncated message after %d rows", len(seen))
			}
			seen[key] = true
		}
		large.Cursor = page.NextCursor
		if (large.Cursor != "") != (len(seen) < 100) {
			t.Fatalf("bad continuation after %d rows", len(seen))
		}
	}
	if err := os.WriteFile(path, []byte(history), 0o600); err != nil {
		t.Fatal(err)
	}
	req.Query = "SELECT id, last_user_message FROM session_activity WHERE id = 'box/peer-stop-1'"
	last, err := gw.AXQLWithCapabilities(t.Context(), req, read)
	if err != nil || !slices.Equal(last.Keys, first.SessionKeys) || !slices.Equal(last.SessionKeys, first.SessionKeys) || len(last.Rows) != 1 || last.Rows[0][1] != "one" {
		t.Fatalf("last user: %+v, %v", last, err)
	}
	t.Run("sql_remote_join_and_agg", func(t *testing.T) {
		// Remote join across sessions and session_activity preserves qualified session_keys with opaque join keys.
		joinReq := req
		joinReq.Query = "SELECT s.id, a.last_user_message FROM sessions s JOIN session_activity a ON a.id = s.id WHERE s.id = 'box/peer-stop-1'"
		joined, err := gw.AXQLWithCapabilities(t.Context(), joinReq, read)
		if err != nil || len(joined.Rows) != 1 || joined.Rows[0][1] != "one" || !slices.Equal(joined.SessionKeys, first.SessionKeys) || !isOpaqueAXQLKey(joined.Keys[0], "row:", 32) {
			t.Fatalf("remote join session_activity: %+v, %v", joined, err)
		}
		// Remote aggregated transcript query with PageSize=1 paginates across both
		// groups, returning aggregated=true, distinct opaque grp: keys, omitted
		// session_keys, and float64 AVG values normalized over the wire.
		aggReq := req
		aggReq.Query = "SELECT role, COUNT(*) AS n, AVG(seq) AS avg_seq FROM messages GROUP BY role ORDER BY role"
		agg1, err := gw.AXQLWithCapabilities(t.Context(), aggReq, read)
		if err != nil || !agg1.Aggregated || len(agg1.SessionKeys) != 0 || agg1.Total != 2 ||
			len(agg1.Rows) != 1 || !agg1.HasMore || agg1.NextCursor == "" || !isOpaqueAXQLKey(agg1.Keys[0], "grp:", 32) {
			t.Fatalf("remote aggregated messages page 1: %+v, %v", agg1, err)
		}
		if agg1.ColumnTypes[2] != "float" || agg1.Rows[0][0] != "assistant" || agg1.Rows[0][1] != int64(1) {
			t.Fatalf("remote aggregated page 1 row/types = %#v types=%v", agg1.Rows[0], agg1.ColumnTypes)
		}
		if avg1, ok := agg1.Rows[0][2].(float64); !ok || avg1 != 2 {
			t.Fatalf("remote page 1 AVG column = %T (%v), want float64(2)", agg1.Rows[0][2], agg1.Rows[0][2])
		}

		aggReq.Cursor = agg1.NextCursor
		agg2, err := gw.AXQLWithCapabilities(t.Context(), aggReq, read)
		if err != nil || !agg2.Aggregated || len(agg2.SessionKeys) != 0 || agg2.Total != 2 ||
			len(agg2.Rows) != 1 || agg2.HasMore || agg2.NextCursor != "" ||
			!isOpaqueAXQLKey(agg2.Keys[0], "grp:", 32) || agg2.Keys[0] == agg1.Keys[0] {
			t.Fatalf("remote aggregated messages page 2: %+v, %v", agg2, err)
		}
		if agg2.ColumnTypes[2] != "float" || agg2.Rows[0][0] != "user" || agg2.Rows[0][1] != int64(1) {
			t.Fatalf("remote aggregated page 2 row/types = %#v types=%v", agg2.Rows[0], agg2.ColumnTypes)
		}
		if avg2, ok := agg2.Rows[0][2].(float64); !ok || avg2 != 1 {
			t.Fatalf("remote page 2 AVG column = %T (%v), want float64(1)", agg2.Rows[0][2], agg2.Rows[0][2])
		}
	})
	req.Query = "SELECT id, last_user_message FROM session_activity WHERE id = 'box/peer-stop-1'"
	policy.Store(&config.PeerPolicyConfig{Scopes: []string{ScopeRead}})
	if _, err := gw.AXQLWithCapabilities(t.Context(), req, read); !errors.Is(err, ErrAXQLReadOnly) {
		t.Fatalf("peer should deny downgraded read: %v", err)
	}

	disconnect()
	var calls atomic.Int32
	report.NodeID = "new-node"
	_, disconnectNew := attachTestRelayPeer(t, gw, "box", report.NodeID, *report.Capability, report, func(_ context.Context, method string, _ json.RawMessage) (any, error) {
		if method == peerlink.MethodAXQL {
			calls.Add(1)
		}
		return report, nil
	})
	defer disconnectNew()
	req.Query = "SELECT content FROM messages WHERE host = 'box' ORDER BY seq"
	req.Cursor = first.NextCursor
	if _, err := gw.AXQLWithCapabilities(t.Context(), req, read); !errors.Is(err, ErrAXQLStaleCursor) || calls.Load() != 0 {
		t.Fatalf("reassigned alias received continuation: calls=%d err=%v", calls.Load(), err)
	}
}

func TestRemoteAXQLUpdateCanonicalIDs(t *testing.T) {
	gw, peer, _, _ := newRemoteAXQLFixture(t)
	index := peer.indexFn
	peer.indexFn = func(cfg config.Config) []session.Session {
		rows := index(cfg)
		other := rows[0]
		other.ID = "peer-stop-2"
		other.Parent = rows[0].ID
		return append(rows, other)
	}
	report, err := peer.BuildLocalReport(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, disconnect := attachTestRelayPeer(t, gw, "box", "peer-node-1", *report.Capability, report, peerServiceRPCHandler(peer))
	defer disconnect()
	page, err := gw.AXQL(t.Context(), AXQLRequest{Host: "box", Query: "SELECT id FROM sessions ORDER BY id"}, false)
	if err != nil || len(page.Rows) != 2 || page.Rows[0][0] != "box/peer-stop-1" || page.Rows[1][0] != "box/peer-stop-2" {
		t.Fatalf("inventory: %+v, %v", page, err)
	}
	for _, predicate := range []string{"id='peer-stop-1'", "id='other/peer-stop-1'"} {
		result, err := gw.AXQL(t.Context(), AXQLRequest{Query: "UPDATE sessions SET group='x' ON 'box' WHERE " + predicate}, true)
		if err != nil || result.Total != 0 || result.RequiresConfirm || result.Applied != 0 {
			t.Fatalf("noncanonical target %s: %+v, %v", predicate, result, err)
		}
	}
	for _, tc := range []struct{ query, id, group string }{
		{"UPDATE sessions SET group='x' ON 'box' WHERE id='box/peer-stop-1'", "peer-stop-1", "x"},
		{"UPDATE sessions SET group='y' ON 'box' WHERE id <> 'box/peer-stop-1'", "peer-stop-2", "y"},
		{"UPDATE sessions SET group='z' ON 'box' WHERE host='box' AND parent_id='box/peer-stop-1'", "peer-stop-2", "z"},
	} {
		want := "box/" + tc.id
		prev, err := gw.AXQL(t.Context(), AXQLRequest{Query: tc.query}, true)
		if err != nil || !prev.RequiresConfirm || prev.Applied != 0 || prev.Confirm == "" || !slices.Equal(prev.Keys, []string{want}) || len(prev.Rows) != 1 || prev.Rows[0][0] != want || meta.Load(tc.id).Group == tc.group {
			t.Fatalf("%s preview: %+v, %v", tc.query, prev, err)
		}
		applied, err := gw.AXQL(t.Context(), AXQLRequest{Query: tc.query, Confirm: prev.Confirm}, true)
		if err != nil || applied.Applied != 1 || !slices.Equal(applied.Keys, []string{want}) || len(applied.Rows) != 1 || applied.Rows[0][0] != want || meta.Load(tc.id).Group != tc.group || meta.Load("peer-stop-1").Group != "x" {
			t.Fatalf("%s receipt: %+v, %v", tc.query, applied, err)
		}
	}
}

func TestRemoteAXQLRejectsIncompatibleSchemas(t *testing.T) {
	read, err := CapabilitiesFromScopes([]string{ScopeRead, ScopeTranscriptRead}, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                        string
		advertised, returned, calls int
	}{
		{"legacy capability", 0, 0, 0},
		{"legacy response after current report", wire.AXQLSchemaVersion, 0, 1},
		{"newer response", wire.AXQLSchemaVersion, wire.AXQLSchemaVersion + 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gw, peer, _, _ := newRemoteAXQLFixture(t)
			report, err := peer.BuildLocalReport(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			report.Capability.AXQLSchema = tc.advertised
			var calls atomic.Int32
			_, disconnect := attachTestRelayPeer(t, gw, "box", "peer-node-1", *report.Capability, report, func(_ context.Context, method string, _ json.RawMessage) (any, error) {
				if method != peerlink.MethodAXQL {
					return report, nil
				}
				calls.Add(1)
				// Legacy peers could return a valid qualified owner but a bare SQL value.
				return peerlink.AXQLRes{SchemaVersion: tc.returned, Response: &peerlink.AXQLResponse{
					Kind: "select", Entity: "messages", Columns: []string{"session_id"}, ColumnTypes: []string{"string"},
					Rows: [][]any{{"peer-stop-1"}}, Keys: []string{"msg:" + strings.Repeat("a", 32)}, SessionKeys: []string{"box/peer-stop-1"},
					PageSize: 1, Total: 1, SnapshotAt: time.Now().UTC(),
				}}, nil
			})
			defer disconnect()
			page, err := gw.AXQLWithCapabilities(t.Context(), AXQLRequest{Host: "box", Query: "SELECT session_id FROM messages", PageSize: 1}, read)
			if !errors.Is(err, ErrAXQLPeerUnavailable) || !strings.Contains(err.Error(), "schema") || len(page.Rows) != 0 || int(calls.Load()) != tc.calls {
				t.Fatalf("incompatible peer: %+v, %v (calls %d)", page, err, calls.Load())
			}
			if tc.advertised == 0 {
				_, err = gw.AXQL(t.Context(), AXQLRequest{Query: "UPDATE sessions SET group='x' ON 'box' WHERE id <> 'box/peer-stop-1'"}, true)
				if !errors.Is(err, ErrAXQLPeerUnavailable) || calls.Load() != 0 {
					t.Fatalf("legacy peer received UPDATE: %v", err)
				}
			}
		})
	}
}

func TestRemoteAXQLErrorIdentityAndSchema(t *testing.T) {
	const detail = "box failed to update the local box; box/box is unchanged"
	for _, version := range []int{0, wire.AXQLSchemaVersion, wire.AXQLSchemaVersion + 1} {
		t.Run(fmt.Sprintf("schema-%d", version), func(t *testing.T) {
			gw, peer, _, _ := newRemoteAXQLFixture(t)
			report, err := peer.BuildLocalReport(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			_, disconnect := attachTestRelayPeer(t, gw, "box", "peer-node-1", *report.Capability, report, func(_ context.Context, method string, _ json.RawMessage) (any, error) {
				if method != peerlink.MethodAXQL {
					return report, nil
				}
				return peerlink.AXQLRes{SchemaVersion: version, Error: &peerlink.AXQLErrPayload{
					Category: string(AXQLErrPartial), Message: detail, Applied: 1,
					Rejected: []string{"box"}, Failed: []string{"box", "box/other"},
				}}, nil
			})
			defer disconnect()
			_, err = gw.AXQL(t.Context(), AXQLRequest{Query: "UPDATE sessions SET group='x' ON 'box' WHERE id='box/box'"}, true)
			ae, ok := AsAXQLError(err)
			if version != wire.AXQLSchemaVersion {
				if !ok || !errors.Is(err, ErrAXQLPeerUnavailable) || !strings.Contains(err.Error(), "schema") || strings.Contains(err.Error(), detail) || ae.Applied != 0 || len(ae.Failed) != 0 {
					t.Fatalf("accepted incompatible peer error: %+v", err)
				}
				return
			}
			if !ok || !errors.Is(err, ErrAXQLPartial) || ae.Applied != 1 || !strings.HasSuffix(err.Error(), detail) ||
				!strings.Contains(err.Error(), `on "box"`) || !slices.Equal(ae.Rejected, []string{"box/box"}) || !slices.Equal(ae.Failed, []string{"box/box", "box/other"}) {
				t.Fatalf("remote partial error: %#v", ae)
			}
		})
	}
}

func TestRemoteAXQLRejectsMissingOrConflictingWriteScope(t *testing.T) {
	_, peer, _, _ := newRemoteAXQLFixture(t)
	const query = "UPDATE sessions SET group='x' WHERE id <> 'box/peer-stop-1'"
	for _, req := range []peerlink.AXQLReq{
		{Query: query},
		{Query: query, SchemaVersion: wire.AXQLSchemaVersion},
		{Query: query, SchemaVersion: wire.AXQLSchemaVersion, WriteHost: "box", TranscriptHost: "box", ExpectedNodeID: "peer-node-1", Scopes: []string{ScopeMetadataWrite, ScopeBatchWrite}, ScopeDigest: strings.Repeat("a", 64)},
	} {
		res, err := peer.LocalPeerAXQL(t.Context(), req)
		if err != nil || res.SchemaVersion != wire.AXQLSchemaVersion || res.Error == nil || res.Response != nil {
			t.Fatalf("unsafe peer scope: %+v, %v", res, err)
		}
	}
}

func TestRemoteAXQLRelayPreviewConfirmReplayNodeSwapAndPolicy(t *testing.T) {
	gwSvc, peerSvc, peerMux, peerPolicy := newRemoteAXQLFixture(t)

	rep, err := peerSvc.BuildLocalReport(t.Context())
	if err != nil {
		t.Fatalf("peer BuildLocalReport: %v", err)
	}
	var rpcCount atomic.Int32
	baseRPC := peerServiceRPCHandler(peerSvc)
	countingRPC := func(ctx context.Context, method string, payload json.RawMessage) (any, error) {
		if method == peerlink.MethodAXQL {
			rpcCount.Add(1)
		}
		return baseRPC(ctx, method, payload)
	}
	_, disconnectPeer := attachTestRelayPeer(t, gwSvc, "box", "peer-node-1", *rep.Capability, rep, countingRPC)

	// 1. Remote CREATE LOCATION via ON 'box': preview -> wrapped axqlr1 confirm -> apply -> replay blocked.
	const createQ = "CREATE LOCATION 'remote_ws' ON 'box'"
	prev, err := gwSvc.AXQL(t.Context(), AXQLRequest{Query: createQ}, true)
	if err != nil {
		t.Fatalf("remote CREATE preview: %v", err)
	}
	if !prev.RequiresConfirm || !strings.HasPrefix(prev.Confirm, "axqlr1.") || prev.Host != "box" || prev.Applied != 0 {
		t.Fatalf("unexpected remote CREATE preview: %+v", prev)
	}

	// Tampered token, query mismatch, host mismatch, and ClientScope mismatch fail BEFORE dialing peer.
	beforeCalls := rpcCount.Load()
	if _, err := gwSvc.AXQL(t.Context(), AXQLRequest{Query: createQ, Confirm: prev.Confirm + "x"}, true); !errors.Is(err, ErrAXQLStaleConfirm) {
		t.Fatalf("tampered token err = %v, want ErrAXQLStaleConfirm", err)
	}
	if _, err := gwSvc.AXQL(t.Context(), AXQLRequest{Query: "CREATE LOCATION 'other_ws' ON 'box'", Confirm: prev.Confirm}, true); !errors.Is(err, ErrAXQLStaleConfirm) {
		t.Fatalf("query mismatch err = %v, want ErrAXQLStaleConfirm", err)
	}
	if _, err := gwSvc.AXQL(t.Context(), AXQLRequest{Query: createQ, Confirm: prev.Confirm, ClientScope: "user:other"}, true); !errors.Is(err, ErrAXQLStaleConfirm) {
		t.Fatalf("client scope mismatch err = %v, want ErrAXQLStaleConfirm", err)
	}
	if rpcCount.Load() != beforeCalls {
		t.Fatalf("mismatched/tampered confirms dialed peer (%d -> %d)", beforeCalls, rpcCount.Load())
	}

	// Valid confirm applies on peer.
	applied, err := gwSvc.AXQL(t.Context(), AXQLRequest{Query: createQ, Confirm: prev.Confirm}, true)
	if err != nil {
		t.Fatalf("remote CREATE confirm: %v", err)
	}
	if applied.Applied != 1 || applied.Host != "box" || applied.Destination != "remote_ws" {
		t.Fatalf("unexpected remote CREATE receipt: %+v", applied)
	}
	if prev.DestinationInstance == "" || applied.DestinationInstance != prev.DestinationInstance {
		t.Fatalf("CREATE LOCATION DestinationInstance drifted between preview %q and receipt %q", prev.DestinationInstance, applied.DestinationInstance)
	}
	if !strings.Contains(prev.Preview, "box") || !strings.Contains(applied.Preview, "box") ||
		strings.Contains(prev.Preview, " local ") || strings.Contains(applied.Preview, " local ") {
		t.Fatalf("remote preview/receipt text did not reflect target host: prev=%q applied=%q", prev.Preview, applied.Preview)
	}
	if len(peerMux.createdCalls) != 1 {
		t.Fatalf("peer mux createdCalls = %v, want 1", peerMux.createdCalls)
	}

	// Replay is blocked by peer's single-use ledger.
	if _, err := gwSvc.AXQL(t.Context(), AXQLRequest{Query: createQ, Confirm: prev.Confirm}, true); !errors.Is(err, ErrAXQLStaleConfirm) {
		t.Fatalf("replay err = %v, want ErrAXQLStaleConfirm", err)
	}

	// 2. Remote metadata UPDATE via Host field (without SQL ON clause) updates peer metadata.
	const metaQ = "UPDATE sessions SET group = 'prod', labels = 'tier=1' WHERE id = 'box/peer-stop-1'"
	mPrev, err := gwSvc.AXQL(t.Context(), AXQLRequest{Query: metaQ, Host: "box", ClientScope: "user:alpha"}, true)
	if err != nil {
		t.Fatalf("remote metadata preview: %v", err)
	}
	if !mPrev.RequiresConfirm || mPrev.Host != "box" || !slices.Equal(mPrev.Keys, []string{"box/peer-stop-1"}) {
		t.Fatalf("unexpected metadata preview: %+v", mPrev)
	}
	mApp, err := gwSvc.AXQL(t.Context(), AXQLRequest{Query: metaQ, Host: "box", Confirm: mPrev.Confirm, ClientScope: "user:alpha"}, true)
	if err != nil {
		t.Fatalf("remote metadata confirm: %v", err)
	}
	if mApp.Applied != 1 || mApp.Host != "box" || !slices.Equal(mApp.Keys, []string{"box/peer-stop-1"}) {
		t.Fatalf("unexpected metadata apply: %+v", mApp)
	}
	savedMeta := meta.Load("peer-stop-1")
	if savedMeta.Group != "prod" || !slices.Equal(savedMeta.Labels, []string{"tier=1"}) {
		t.Fatalf("peer metadata not updated: %+v", savedMeta)
	}

	// 3. Remote SELECT via Host: "box" narrows to peer; default SELECT keeps multi-host federation.
	selBox, err := gwSvc.AXQL(t.Context(), AXQLRequest{Query: "SELECT id FROM sessions ORDER BY id", Host: "box"}, false)
	if err != nil {
		t.Fatalf("remote SELECT host=box: %v", err)
	}
	if selBox.Host != "box" || len(selBox.Rows) != 1 || selBox.Rows[0][0] != "box/peer-stop-1" || !slices.Equal(selBox.Keys, []string{"box/peer-stop-1"}) {
		t.Fatalf("remote SELECT mismatch: host=%q keys=%v", selBox.Host, selBox.Keys)
	}
	selAll, err := gwSvc.AXQL(t.Context(), AXQLRequest{Query: "SELECT id FROM sessions ORDER BY id"}, false)
	if err != nil {
		t.Fatalf("federated SELECT: %v", err)
	}
	if selAll.Host != "" || len(selAll.Keys) != 2 {
		t.Fatalf("federated SELECT broke: host=%q keys=%v", selAll.Host, selAll.Keys)
	}

	// 4. Conflicting target hosts rejected with ErrAXQLInvalid BEFORE peer I/O.
	beforeCalls = rpcCount.Load()
	for _, tc := range []AXQLRequest{
		{Query: "CREATE LOCATION 'x' ON 'box'", Host: "other"},
		{Query: "CREATE LOCATION 'x' ON 'local'", Host: "box"},
		{Query: "CREATE LOCATION 'x' ON 'box'", Peer: "other"},
		{Query: "SELECT id FROM sessions", Host: "box", Peer: "other"},
	} {
		if _, err := gwSvc.AXQL(t.Context(), tc, true); !errors.Is(err, ErrAXQLInvalid) {
			t.Fatalf("conflicting host %+v: err = %v, want ErrAXQLInvalid", tc, err)
		}
	}
	if rpcCount.Load() != beforeCalls {
		t.Fatalf("conflicting host checks dialed peer")
	}

	// 5. Explicit ON 'local' executes locally without dialing peer (both CREATE and UPDATE).
	beforeCalls = rpcCount.Load()
	locPrev, err := gwSvc.AXQL(t.Context(), AXQLRequest{Query: "CREATE LOCATION 'local_ws' ON 'local'"}, true)
	if err != nil || locPrev.Host != "" || !strings.HasPrefix(locPrev.Confirm, "axqlu1.") {
		t.Fatalf("ON 'local' preview = %+v, err = %v", locPrev, err)
	}
	updLocalPrev, err := gwSvc.AXQL(t.Context(), AXQLRequest{Query: "UPDATE sessions SET group = 'loc-only' ON 'local' WHERE harness = 'claude'"}, true)
	if err != nil || updLocalPrev.Host != "" || !updLocalPrev.RequiresConfirm || !slices.Equal(updLocalPrev.Keys, []string{"local-stop-1"}) {
		t.Fatalf("UPDATE ON 'local' preview = %+v, err = %v", updLocalPrev, err)
	}
	if rpcCount.Load() != beforeCalls {
		t.Fatalf("ON 'local' dialed peer")
	}

	// 6. Caller missing ScopeRemoteWrite is rejected BEFORE peer I/O.
	beforeCalls = rpcCount.Load()
	noRemote, _ := CapabilitiesFromScopes([]string{ScopeBatchWrite, ScopeLocationWrite, ScopeMetadataWrite, ScopeSessionLifecycle}, false)
	if _, err := gwSvc.AXQLWithCapabilities(t.Context(), AXQLRequest{Query: "CREATE LOCATION 'denied' ON 'box'"}, noRemote); !errors.Is(err, ErrAXQLReadOnly) {
		t.Fatalf("missing remote:write err = %v, want ErrAXQLReadOnly", err)
	}
	if rpcCount.Load() != beforeCalls {
		t.Fatalf("missing remote:write dialed peer")
	}

	// 7. Receiving peer [peer_policy] enforcement:
	// 7a. read_only = true blocks remote CREATE/UPDATE while LocalPeerAXQL SELECT still works.
	peerPolicy.Store(&config.PeerPolicyConfig{ReadOnly: true})
	if _, err := gwSvc.AXQL(t.Context(), AXQLRequest{Query: "CREATE LOCATION 'ro_blocked' ON 'box'"}, true); !errors.Is(err, ErrAXQLReadOnly) {
		t.Fatalf("peer read_only CREATE err = %v, want ErrAXQLReadOnly", err)
	} else if ae, ok := AsAXQLError(err); !ok || ae.HTTPStatus != http.StatusForbidden || ae.Category != AXQLErrReadOnly {
		t.Fatalf("peer read_only AXQLError mismatch: %+v", ae)
	}
	selectRes, err := peerSvc.LocalPeerAXQL(t.Context(), peerlink.AXQLReq{SchemaVersion: wire.AXQLSchemaVersion, Query: "SELECT id FROM sessions"})
	if err != nil || selectRes.Error != nil || selectRes.Response == nil || selectRes.Response.Total != 1 {
		t.Fatalf("peer read_only SELECT failed: %+v, %v", selectRes, err)
	}

	// 7b. Narrow scopes: metadata:write + batch:write allows metadata UPDATE, denies CREATE LOCATION.
	peerPolicy.Store(&config.PeerPolicyConfig{Scopes: []string{ScopeMetadataWrite, ScopeBatchWrite}})
	if _, err := gwSvc.AXQL(t.Context(), AXQLRequest{Query: "CREATE LOCATION 'narrow_blocked' ON 'box'"}, true); !errors.Is(err, ErrAXQLReadOnly) {
		t.Fatalf("narrow peer CREATE err = %v, want ErrAXQLReadOnly", err)
	}
	if _, err := gwSvc.AXQL(t.Context(), AXQLRequest{Query: "UPDATE sessions SET name = 'ok' ON 'box' WHERE id = 'box/peer-stop-1'"}, true); err != nil {
		t.Fatalf("narrow peer metadata UPDATE should succeed, got %v", err)
	}

	// 7c. allow_remote_locations = false denies CREATE LOCATION.
	peerPolicy.Store(&config.PeerPolicyConfig{AllowRemoteLocations: new(false)})
	if _, err := gwSvc.AXQL(t.Context(), AXQLRequest{Query: "CREATE LOCATION 'noloc_blocked' ON 'box'"}, true); !errors.Is(err, ErrAXQLReadOnly) {
		t.Fatalf("allow_remote_locations=false CREATE err = %v, want ErrAXQLReadOnly", err)
	}

	// 7d. Strict 1-hop: peer rejects nested ON 'third' inside LocalPeerAXQL.
	peerPolicy.Store(&config.PeerPolicyConfig{})
	nestedRes, err := peerSvc.LocalPeerAXQL(t.Context(), peerlink.AXQLReq{SchemaVersion: wire.AXQLSchemaVersion, Query: "CREATE LOCATION 'hop2' ON 'third'"})
	if err != nil || nestedRes.Error == nil || nestedRes.Error.Category != string(AXQLErrInvalid) {
		t.Fatalf("nested 2-hop query should be rejected: %+v, %v", nestedRes, err)
	}

	// 8. Peer NodeID swap between preview and confirm MUST fail closed with ErrAXQLStaleConfirm
	// and MUST NOT forward InnerConfirm to the replacement peer.
	swapPrev, err := gwSvc.AXQL(t.Context(), AXQLRequest{Query: "CREATE LOCATION 'swap_ws' ON 'box'"}, true)
	if err != nil || !swapPrev.RequiresConfirm {
		t.Fatalf("swap preview: %+v, %v", swapPrev, err)
	}
	disconnectPeer()
	var imposterCalls atomic.Int32
	imposterRep := rep
	imposterRep.NodeID = "imposter-node-2"
	attachTestRelayPeer(t, gwSvc, "box", "imposter-node-2", *rep.Capability, imposterRep, func(_ context.Context, method string, _ json.RawMessage) (any, error) {
		if method == peerlink.MethodAXQL {
			imposterCalls.Add(1)
		}
		return imposterRep, nil
	})
	if _, err := gwSvc.AXQL(t.Context(), AXQLRequest{Query: "CREATE LOCATION 'swap_ws' ON 'box'", Confirm: swapPrev.Confirm}, true); !errors.Is(err, ErrAXQLStaleConfirm) {
		t.Fatalf("node_id swap err = %v, want ErrAXQLStaleConfirm", err)
	}
	if imposterCalls.Load() != 0 {
		t.Fatalf("imposter peer received %d AXQL calls after node_id swap, want 0", imposterCalls.Load())
	}
}

func TestRemoteAXQLSSHServeAXQLNodeSwapAndErrorFidelity(t *testing.T) {
	gwSvc, peerSvc, _, peerPolicy := newRemoteAXQLFixture(t)

	var currentNodeID atomic.Value
	currentNodeID.Store("peer-node-1")

	gwWithSSH := New(Options{
		Mux: mux.New("none"),
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.NodeID = "gw-ssh-1"
			cfg.Mux = "none"
			cfg.Hosts = []config.Host{{Name: "sshbox", Transport: "ssh sshbox"}}
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session { return nil },
		FetchPeer: func(ctx context.Context, _ config.Host) (wire.Report, error) {
			rep, err := peerSvc.BuildLocalReport(ctx)
			if err != nil {
				return wire.Report{}, err
			}
			rep.NodeID = currentNodeID.Load().(string)
			return rep, nil
		},
	})
	_ = gwSvc

	var sshCalls atomic.Int32
	setRemoteHostExecStdinForTest(t, func(ctx context.Context, argv []string, data []byte) ([]byte, error) {
		sshCalls.Add(1)
		if !strings.Contains(argv[len(argv)-1], "'serve' '--axql'") {
			t.Errorf("unexpected ssh axql command: %q", argv)
		}
		var out bytes.Buffer
		if err := peerSvc.ServeAXQL(ctx, bytes.NewReader(data), &out); err != nil {
			return nil, err
		}
		return out.Bytes(), nil
	})
	defer gwWithSSH.peers.refreshes.Wait()

	// 1. SSH preview -> confirm -> apply -> replay blocked.
	const q = "UPDATE sessions SET status = 'archived' ON 'sshbox' WHERE id = 'sshbox/peer-stop-1'"
	prev, err := gwWithSSH.AXQL(t.Context(), AXQLRequest{Query: q}, true)
	if err != nil || !prev.RequiresConfirm || prev.Host != "sshbox" {
		t.Fatalf("SSH AXQL preview = %+v, err = %v", prev, err)
	}
	applied, err := gwWithSSH.AXQL(t.Context(), AXQLRequest{Query: q, Confirm: prev.Confirm}, true)
	if err != nil || applied.Applied != 1 || applied.Host != "sshbox" {
		t.Fatalf("SSH AXQL confirm = %+v, err = %v", applied, err)
	}
	if !meta.Load("peer-stop-1").Archived {
		t.Fatal("expected peer-stop-1 to be archived on peer")
	}
	if _, err := gwWithSSH.AXQL(t.Context(), AXQLRequest{Query: q, Confirm: prev.Confirm}, true); !errors.Is(err, ErrAXQLStaleConfirm) {
		t.Fatalf("SSH replay err = %v, want ErrAXQLStaleConfirm", err)
	}

	// 2. SSH NodeID change between preview and confirm fails closed BEFORE dialing ServeAXQL.
	const createQ = "CREATE LOCATION 'ssh_ws' ON 'sshbox'"
	cPrev, err := gwWithSSH.AXQL(t.Context(), AXQLRequest{Query: createQ}, true)
	if err != nil || !cPrev.RequiresConfirm {
		t.Fatalf("SSH create preview: %+v, %v", cPrev, err)
	}
	beforeCalls := sshCalls.Load()
	currentNodeID.Store("ssh-node-B")
	if _, err := gwWithSSH.AXQL(t.Context(), AXQLRequest{Query: createQ, Confirm: cPrev.Confirm}, true); !errors.Is(err, ErrAXQLStaleConfirm) {
		t.Fatalf("SSH node_id swap err = %v, want ErrAXQLStaleConfirm", err)
	}
	if sshCalls.Load() != beforeCalls {
		t.Fatalf("SSH ServeAXQL was invoked %d times after node_id swap, want 0", sshCalls.Load()-beforeCalls)
	}

	// 3. SSH structured AXQLError fidelity: peer_policy read_only preserves Category + HTTPStatus.
	currentNodeID.Store("peer-node-1")
	gwWithSSH.peers.mu.Lock()
	delete(gwWithSSH.peers.entries, "sshbox")
	gwWithSSH.peers.mu.Unlock()
	peerPolicy.Store(&config.PeerPolicyConfig{ReadOnly: true})
	_, err = gwWithSSH.AXQL(t.Context(), AXQLRequest{Query: createQ}, true)
	ae, ok := AsAXQLError(err)
	if !ok || !errors.Is(err, ErrAXQLReadOnly) || ae.Category != AXQLErrReadOnly || ae.HTTPStatus != http.StatusForbidden {
		t.Fatalf("SSH peer_policy error fidelity lost: %+v (err=%v)", ae, err)
	}

	// 4. Structured AXQLError round-trip helper preserves diagnostics, rejected, applied, failed.
	origErr := &AXQLError{
		Category:    AXQLErrPartial,
		HTTPStatus:  http.StatusConflict,
		Message:     "partial update",
		Diagnostics: []AXQLDiagnostic{{Kind: "semantic", Code: "ERR_X", Message: "detail", Start: 2, End: 5, Hint: "hint"}},
		Rejected:    []string{"s-live"},
		Applied:     2,
		Failed:      []string{"s-bad"},
		sentinel:    ErrAXQLPartial,
	}
	roundTrip := fromPeerLinkAXQLErr(toPeerLinkAXQLErr(origErr))
	rtAE, ok := AsAXQLError(roundTrip)
	if !ok || !errors.Is(roundTrip, ErrAXQLPartial) || rtAE.Applied != 2 ||
		!slices.Equal(rtAE.Rejected, []string{"s-live"}) ||
		!slices.Equal(rtAE.Failed, []string{"s-bad"}) ||
		len(rtAE.Diagnostics) != 1 || rtAE.Diagnostics[0].Code != "ERR_X" {
		t.Fatalf("AXQLError round-trip mismatch: %+v", rtAE)
	}
}

func TestRemoteAXQLExpectedNodeIDClampedBoundsAndErrorSanitization(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	workDir := t.TempDir()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

	peerMux := &axqlPlaceTestMux{
		fakeMux: &fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    "tmux:peer-bounds",
				Complete: true,
				Windows:  map[string]mux.LocationRecord{},
			},
		},
	}
	peerSvc := New(Options{
		LocalOnly: true,
		Mux:       peerMux,
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.NodeID = "peer-bounds-node"
			cfg.Mux = "tmux"
			cfg.AutoStores = new(false)
			// Peer has generous bounds (100/100/100).
			cfg.AXQL = config.AXQLConfig{MaxResultRows: 100, MaxUpdateRows: 100, MaxPlacementRows: 100}
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				{Details: session.Details{ID: "p-1", Harness: "codex", Dir: workDir, Last: now}, Format: "codex"},
				{Details: session.Details{ID: "p-2", Harness: "codex", Dir: workDir, Last: now}, Format: "codex"},
				{Details: session.Details{ID: "p-3", Harness: "codex", Dir: workDir, Last: now}, Format: "codex"},
				{Details: session.Details{ID: "obs-1", Harness: "pi", Dir: workDir, Last: now}, Format: "pi", ObservedOnly: true},
			}
		},
	})

	// 1. Receiving peer rejects mismatched ExpectedNodeID on BOTH LocalPeerAXQL (Relay) and ServeAXQL (SSH).
	mismatchRes, err := peerSvc.LocalPeerAXQL(t.Context(), peerlink.AXQLReq{
		SchemaVersion:  wire.AXQLSchemaVersion,
		Query:          "CREATE LOCATION 'x'",
		ExpectedNodeID: "wrong-node-id",
	})
	if err != nil || mismatchRes.Error == nil || mismatchRes.Error.Category != string(AXQLErrStaleConfirm) {
		t.Fatalf("LocalPeerAXQL mismatched ExpectedNodeID = %+v, err=%v; want axql_stale_confirm", mismatchRes, err)
	}
	var sshOut bytes.Buffer
	sshPayload, _ := json.Marshal(peerlink.AXQLReq{SchemaVersion: wire.AXQLSchemaVersion, Query: "CREATE LOCATION 'x'", ExpectedNodeID: "wrong-node-id"})
	if err := peerSvc.ServeAXQL(t.Context(), bytes.NewReader(sshPayload), &sshOut); err != nil {
		t.Fatalf("ServeAXQL transport err: %v", err)
	}
	var sshRes peerlink.AXQLRes
	if err := json.Unmarshal(sshOut.Bytes(), &sshRes); err != nil || sshRes.SchemaVersion != wire.AXQLSchemaVersion || sshRes.Error == nil || sshRes.Error.Category != string(AXQLErrStaleConfirm) {
		t.Fatalf("ServeAXQL mismatched ExpectedNodeID = %+v, err=%v; want axql_stale_confirm", sshRes, err)
	}

	// 2. Gateway with tighter AXQL bounds enforces min(gateway, peer) on peer AND rejects tightening between preview and confirm.
	var gwBounds atomic.Pointer[config.AXQLConfig]
	gwBounds.Store(&config.AXQLConfig{MaxResultRows: 50, MaxUpdateRows: 2, MaxPlacementRows: 1})

	gwSvc := New(Options{
		Mux: mux.New("none"),
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.NodeID = "gw-bounds-node"
			cfg.Mux = "none"
			cfg.AXQL = *gwBounds.Load()
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session { return nil },
	})

	rep, err := peerSvc.BuildLocalReport(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var rpcCalls atomic.Int32
	baseRPC := peerServiceRPCHandler(peerSvc)
	attachTestRelayPeer(t, gwSvc, "box", "peer-bounds-node", *rep.Capability, rep, func(ctx context.Context, method string, payload json.RawMessage) (any, error) {
		if method == peerlink.MethodAXQL {
			rpcCalls.Add(1)
		}
		return baseRPC(ctx, method, payload)
	})

	// 2a. Remote metadata UPDATE matching 3 sessions exceeds gateway MaxUpdateRows=2 (even though peer allows 100).
	if _, err := gwSvc.AXQL(t.Context(), AXQLRequest{
		Query: "UPDATE sessions SET group = 'too-many' ON 'box' WHERE harness = 'codex'",
	}, true); !errors.Is(err, ErrAXQLLimitExceeded) {
		t.Fatalf("gateway MaxUpdateRows clamp err = %v, want ErrAXQLLimitExceeded", err)
	}

	// 2b. Remote placement LIMIT 2 exceeds gateway MaxPlacementRows=1.
	if _, err := gwSvc.AXQL(t.Context(), AXQLRequest{
		Query: "UPDATE sessions SET location = 'work' ON 'box' ORDER BY id ASC LIMIT 2",
	}, true); !errors.Is(err, ErrAXQLLimitExceeded) {
		t.Fatalf("gateway MaxPlacementRows clamp err = %v, want ErrAXQLLimitExceeded", err)
	}

	// 2c. Preview within MaxUpdateRows=2 succeeds; tightening gateway MaxUpdateRows to 1 before confirm fails with ErrAXQLStaleConfirm BEFORE dialing peer!
	const twoQ = "UPDATE sessions SET group = 'ok2' ON 'box' WHERE id IN ('box/p-1', 'box/p-2')"
	prev, err := gwSvc.AXQL(t.Context(), AXQLRequest{Query: twoQ}, true)
	if err != nil || !prev.RequiresConfirm {
		t.Fatalf("two-row preview: %+v, err=%v", prev, err)
	}
	gwBounds.Store(&config.AXQLConfig{MaxResultRows: 50, MaxUpdateRows: 1, MaxPlacementRows: 1})
	callsBefore := rpcCalls.Load()
	if _, err := gwSvc.AXQL(t.Context(), AXQLRequest{Query: twoQ, Confirm: prev.Confirm}, true); !errors.Is(err, ErrAXQLStaleConfirm) {
		t.Fatalf("tightened gateway bounds confirm err = %v, want ErrAXQLStaleConfirm", err)
	}
	if rpcCalls.Load() != callsBefore {
		t.Fatalf("tightened gateway bounds dialed peer (%d -> %d)", callsBefore, rpcCalls.Load())
	}

	// 3. Remote session error qualifies Rejected keys with targetHost/.
	gwBounds.Store(&config.AXQLConfig{MaxResultRows: 50, MaxUpdateRows: 10, MaxPlacementRows: 10})
	_, err = gwSvc.AXQL(t.Context(), AXQLRequest{
		Query: "UPDATE sessions SET group = 'bad' ON 'box' WHERE id = 'box/obs-1'",
	}, true)
	ae, ok := AsAXQLError(err)
	if !ok || !errors.Is(err, ErrAXQLMutationRejected) || !slices.Equal(ae.Rejected, []string{"box/obs-1"}) || !strings.Contains(err.Error(), "box/obs-1") {
		t.Fatalf("remote rejected keys = %+v (err=%v), want [box/obs-1]", ae, err)
	}

	// 4. Relay peer with RemoteAXQL=false is rejected before calling MethodAXQL.
	noAXQLCap := *rep.Capability
	noAXQLCap.RemoteAXQL = false
	noAXQLRep := rep
	noAXQLRep.NodeID = "old-relay-node"
	noAXQLRep.Capability = &noAXQLCap
	var oldCalls atomic.Int32
	attachTestRelayPeer(t, gwSvc, "oldrelay", "old-relay-node", noAXQLCap, noAXQLRep, func(_ context.Context, method string, _ json.RawMessage) (any, error) {
		if method == peerlink.MethodAXQL {
			oldCalls.Add(1)
		}
		return noAXQLRep, nil
	})
	if _, err := gwSvc.AXQL(t.Context(), AXQLRequest{Query: "CREATE LOCATION 'nope' ON 'oldrelay'"}, true); !errors.Is(err, ErrAXQLPeerUnavailable) || oldCalls.Load() != 0 {
		t.Fatalf("RemoteAXQL=false relay err=%v calls=%d, want ErrAXQLPeerUnavailable/0", err, oldCalls.Load())
	}

	// 5. fromPeerLinkAXQLErr sanitizes HTTPStatus (never trusts peer status verbatim).
	spoofKnown := fromPeerLinkAXQLErr(&peerlink.AXQLErrPayload{Category: string(AXQLErrReadOnly), HTTPStatus: 200, Message: "denied"})
	if ae, ok := AsAXQLError(spoofKnown); !ok || ae.HTTPStatus != http.StatusForbidden {
		t.Fatalf("known category spoofed status = %+v, want 403", ae)
	}
	spoofUnknownLow := fromPeerLinkAXQLErr(&peerlink.AXQLErrPayload{Category: "future_err", HTTPStatus: 200, Message: "weird"})
	if ae, ok := AsAXQLError(spoofUnknownLow); !ok || ae.HTTPStatus != http.StatusInternalServerError {
		t.Fatalf("unknown category status 200 = %+v, want 500", ae)
	}
	spoofUnknownHigh := fromPeerLinkAXQLErr(&peerlink.AXQLErrPayload{Category: "future_err", HTTPStatus: 999, Message: "weird"})
	if ae, ok := AsAXQLError(spoofUnknownHigh); !ok || ae.HTTPStatus != http.StatusInternalServerError {
		t.Fatalf("unknown category status 999 = %+v, want 500", ae)
	}
	validUnknown := fromPeerLinkAXQLErr(&peerlink.AXQLErrPayload{Category: "future_err", HTTPStatus: http.StatusBadGateway, Message: "gw"})
	if ae, ok := AsAXQLError(validUnknown); !ok || ae.HTTPStatus != http.StatusBadGateway {
		t.Fatalf("unknown category valid 502 = %+v, want 502", ae)
	}

	// 6. mapRelayErr maps "peer_unavailable" back to ErrPeerUnavailable.
	mappedUnavail := mapRelayErr("axql", "box", &peerlink.RPCError{Code: "peer_unavailable", Message: "offline"})
	if !errors.Is(mappedUnavail, ErrPeerUnavailable) {
		t.Fatalf("mapRelayErr(peer_unavailable) = %v, want ErrPeerUnavailable", mappedUnavail)
	}
}

func TestRemoteAXQLInventoryToTranscriptLocationKeyParityAndHostIsolation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	// Deliberately use a composite mux instance ("tmux::" + secretSocket) and
	// identical Session/Location names across local, a peer aliased "tmux"
	// (matching the mux name), and a peer aliased "box".
	const (
		secretSocket = "mux-native-secret-sock-7741"
		rawInstance  = "tmux::" + secretSocket
		sharedSessID = "s-shared"
	)

	// Verify empty local Instance falls back to "mux" identically at the
	// local->peer boundary for both UnpackPeerLocation and peerLocationKeyFromLocal.
	emptyLocal := mux.Location{Instance: "", SessionID: "$1", Session: "work", WindowID: "@1", Window: "pref"}
	unpackedEmpty, _, ok := UnpackPeerLocation("tmux", wire.Location{
		Instance: emptyLocal.Instance, SessionID: emptyLocal.SessionID, Session: emptyLocal.Session,
		WindowID: emptyLocal.WindowID, Window: emptyLocal.Window,
	})
	if !ok || unpackedEmpty.Key() != peerLocationKeyFromLocal("tmux", emptyLocal.Key()) ||
		unpackedEmpty.Instance != "tmux::mux" {
		t.Fatalf("empty instance local->peer mismatch: unpacked=%+v keyFromLocal=%q", unpackedEmpty, peerLocationKeyFromLocal("tmux", emptyLocal.Key()))
	}

	parentWork := mux.Location{Instance: rawInstance, SessionID: "$1", Session: "work"}
	locPref := mux.Location{Instance: rawInstance, SessionID: "$1", Session: "work", WindowID: "@1", Window: "pref"}
	locAlt := mux.Location{Instance: rawInstance, SessionID: "$1", Session: "work", WindowID: "@2", Window: "alt"}

	runInfo := &broker.Info{
		ID:      sharedSessID,
		RunID:   "run-shared-1",
		Harness: "claude",
		PID:     os.Getpid(),
		Clients: []int{os.Getpid(), os.Getpid() + 1},
	}

	newCompositeNode := func(nodeID, userText, assistantText string, allowTranscriptPolicy bool) *Service {
		t.Helper()
		dir := t.TempDir()
		transcriptPath := filepath.Join(dir, sharedSessID+".jsonl")
		body := fmt.Sprintf(
			`{"type":"user","timestamp":"2026-12-01T10:00:00Z","message":{"role":"user","content":%q}}`+"\n"+
				`{"type":"assistant","timestamp":"2026-12-01T10:00:05Z","message":{"role":"assistant","content":%q}}`+"\n",
			userText, assistantText,
		)
		if err := os.WriteFile(transcriptPath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		prefPane := mux.Pane{
			ID: "tmux::%1", SessionID: sharedSessID, SessionVerified: true, Managed: true,
			PID: os.Getpid(), Agent: "claude", Cmd: "claude", Locator: "tmux:work:1.0", Location: locPref,
		}
		altPane := mux.Pane{
			ID: "tmux::%2", SessionID: sharedSessID, SessionVerified: true, Managed: true,
			PID: os.Getpid() + 1, Agent: "claude", Cmd: "claude", Locator: "tmux:work:2.0", Location: locAlt,
		}
		fm := &fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    "tmux:" + secretSocket,
				Complete: true,
				Origin:   locPref,
				Windows: map[string]mux.LocationRecord{
					parentWork.Key(): {Location: parentWork},
					locPref.Key():    {Location: locPref, WindowIndex: 1, Agents: []string{sharedSessID}},
					locAlt.Key():     {Location: locAlt, WindowIndex: 2, Agents: []string{sharedSessID}},
				},
				Panes:        []mux.Pane{prefPane, altPane},
				LiveSessions: map[string]mux.Pane{sharedSessID: prefPane},
			},
		}
		return New(Options{
			LocalOnly: allowTranscriptPolicy,
			Mux:       fm,
			LoadConfig: func() (config.Config, error) {
				cfg := config.Default()
				cfg.NodeID = nodeID
				cfg.Mux = "all"
				cfg.AutoStores = new(false)
				if allowTranscriptPolicy {
					cfg.PeerPolicy = config.PeerPolicyConfig{Scopes: []string{ScopeRead, ScopeTranscriptRead}}
				}
				return cfg, nil
			},
			IndexSessions: func(config.Config) []session.Session {
				return []session.Session{{
					Details:      session.Details{ID: sharedSessID, Name: "shared-work", Harness: "claude", Dir: dir},
					File:         transcriptPath,
					Format:       "claude",
					Managed:      true,
					ManagedRun:   runInfo,
					ManagedRunID: runInfo.RunID,
				}}
			},
		})
	}

	gw := newCompositeNode("gw-parity-node", "hello local", "reply local", false)
	peerTmux := newCompositeNode("peer-tmux-node", "hello from tmux peer", "reply from tmux peer", true)
	peerBox := newCompositeNode("peer-box-node", "hello from box peer", "reply from box peer", true)

	for _, p := range []struct {
		alias  string
		nodeID string
		svc    *Service
	}{
		{"tmux", "peer-tmux-node", peerTmux},
		{"box", "peer-box-node", peerBox},
	} {
		rep, err := p.svc.BuildLocalReport(t.Context())
		if err != nil {
			t.Fatalf("BuildLocalReport(%s): %v", p.alias, err)
		}
		_, disconnect := attachTestRelayPeer(t, gw, p.alias, p.nodeID, *rep.Capability, rep, peerServiceRPCHandler(p.svc))
		defer disconnect()
	}

	assertNoNativeExposure := func(t *testing.T, label string, resp AXQLResponse) {
		t.Helper()
		raw, err := json.Marshal(resp)
		if err != nil {
			t.Fatalf("%s marshal: %v", label, err)
		}
		s := string(raw)
		for _, forbidden := range []string{secretSocket, "tmux::", `\u0000`, "\x00", locPref.Key(), locAlt.Key(), parentWork.Key()} {
			if strings.Contains(s, forbidden) {
				t.Fatalf("%s exposed native key fragment %q in %s", label, forbidden, s)
			}
		}
	}

	type hostInvKeys struct {
		sessKey    string
		sessLocKey string
		prefLocKey string
		parentKey  string
		prefKey    string
		altKey     string
		instance   string
		prefSloc   string
		altSloc    string
	}

	// 1. Capture inventory keys from gw.Snapshot + gateway non-transcript AXQL.
	snap, err := gw.Snapshot(t.Context(), ListOptions{IncludeArchived: true})
	if err != nil {
		t.Fatalf("gw.Snapshot: %v", err)
	}
	snapLocAXQL := make(map[string]string)
	for _, lv := range snap.Locations {
		snapLocAXQL[lv.Host+"|"+lv.DisplayPath] = lv.AXQLKey
	}

	invByHost := make(map[string]*hostInvKeys, 3)
	getInv := func(host string) *hostInvKeys {
		k := invByHost[host]
		if k == nil {
			k = &hostInvKeys{}
			invByHost[host] = k
		}
		return k
	}

	sessRes, err := gw.AXQL(t.Context(), AXQLRequest{
		Query: "SELECT host, id, location_id, preferred_location_id FROM sessions ORDER BY id",
	}, false)
	if err != nil || sessRes.Total != 3 {
		t.Fatalf("gateway sessions inventory = %+v err=%v", sessRes, err)
	}
	assertNoNativeExposure(t, "gw sessions", sessRes)
	for _, r := range sessRes.Rows {
		h, _ := r[0].(string)
		inv := getInv(h)
		inv.sessKey, _ = r[1].(string)
		inv.sessLocKey, _ = r[2].(string)
		inv.prefLocKey, _ = r[3].(string)
		if inv.sessLocKey == "" || inv.prefLocKey == "" || inv.sessLocKey != inv.prefLocKey {
			t.Fatalf("gateway session(%q) location/preferred mismatch: %#v", h, r)
		}
	}

	locRes, err := gw.AXQL(t.Context(), AXQLRequest{
		Query: "SELECT host, path, kind, id, parent_location_id, instance FROM locations ORDER BY host, path",
	}, false)
	if err != nil || locRes.Total != 9 {
		t.Fatalf("gateway locations inventory = %+v err=%v", locRes, err)
	}
	assertNoNativeExposure(t, "gw locations", locRes)
	for _, r := range locRes.Rows {
		h, _ := r[0].(string)
		path, _ := r[1].(string)
		kind, _ := r[2].(string)
		key, _ := r[3].(string)
		pkey, _ := r[4].(string)
		inst, _ := r[5].(string)
		if snapLocAXQL[h+"|"+path] != key {
			t.Fatalf("Snapshot LocationView.AXQLKey(%q, %q) = %q != AXQL locations.id %q", h, path, snapLocAXQL[h+"|"+path], key)
		}
		inv := getInv(h)
		switch path {
		case "work":
			if kind != axql.LocationKindParent || pkey != "" {
				t.Fatalf("unexpected parent row(%q): %#v", h, r)
			}
			inv.parentKey = key
			inv.instance = inst
		case "work / pref":
			if kind != axql.LocationKindConcrete || pkey == "" {
				t.Fatalf("unexpected pref row(%q): %#v", h, r)
			}
			inv.prefKey = key
		case "work / alt":
			if kind != axql.LocationKindConcrete || pkey == "" {
				t.Fatalf("unexpected alt row(%q): %#v", h, r)
			}
			inv.altKey = key
		}
	}

	slocRes, err := gw.AXQL(t.Context(), AXQLRequest{
		Query: "SELECT host, id, location_id, preferred, representative FROM session_locations ORDER BY session_id, location_id",
	}, false)
	if err != nil || slocRes.Total != 6 {
		t.Fatalf("gateway session_locations inventory = %+v err=%v", slocRes, err)
	}
	assertNoNativeExposure(t, "gw session_locations", slocRes)
	for _, r := range slocRes.Rows {
		h, _ := r[0].(string)
		k, _ := r[1].(string)
		lk, _ := r[2].(string)
		pref, _ := r[3].(bool)
		inv := getInv(h)
		if pref {
			inv.prefSloc = k
			if lk != inv.prefKey {
				t.Fatalf("gw session_locations(%q) preferred location_id=%q != %q", h, lk, inv.prefKey)
			}
		} else {
			inv.altSloc = k
			if lk != inv.altKey {
				t.Fatalf("gw session_locations(%q) alt location_id=%q != %q", h, lk, inv.altKey)
			}
		}
	}

	occRes, err := gw.AXQL(t.Context(), AXQLRequest{
		Query: "SELECT host, path, id FROM location_occupancy ORDER BY host, path",
	}, false)
	if err != nil || occRes.Total != 9 {
		t.Fatalf("gateway location_occupancy inventory = %+v err=%v", occRes, err)
	}
	assertNoNativeExposure(t, "gw location_occupancy", occRes)
	for _, r := range occRes.Rows {
		h, _ := r[0].(string)
		path, _ := r[1].(string)
		k, _ := r[2].(string)
		if k != snapLocAXQL[h+"|"+path] {
			t.Fatalf("gw location_occupancy(%q, %q) = %#v, want %q", h, path, r, snapLocAXQL[h+"|"+path])
		}
	}

	// 2. Assert strict host isolation across local "", peer "tmux", and peer "box"
	// despite identical composite raw instances and identical Location/Session names.
	localInv, tmuxInv, boxInv := invByHost[""], invByHost["tmux"], invByHost["box"]
	assertAllDistinct := func(label, a, b, c string) {
		t.Helper()
		if a == "" || b == "" || c == "" || a == b || a == c || b == c {
			t.Fatalf("%s not distinct across local/tmux/box: local=%q tmux=%q box=%q", label, a, b, c)
		}
	}
	assertAllDistinct("parentKey", localInv.parentKey, tmuxInv.parentKey, boxInv.parentKey)
	assertAllDistinct("prefKey", localInv.prefKey, tmuxInv.prefKey, boxInv.prefKey)
	assertAllDistinct("altKey", localInv.altKey, tmuxInv.altKey, boxInv.altKey)
	assertAllDistinct("instance", localInv.instance, tmuxInv.instance, boxInv.instance)
	assertAllDistinct("prefSloc", localInv.prefSloc, tmuxInv.prefSloc, boxInv.prefSloc)
	assertAllDistinct("altSloc", localInv.altSloc, tmuxInv.altSloc, boxInv.altSloc)

	// 3. Copy gateway inventory keys directly into host-scoped peer transcript JOIN queries!
	trRead, err := CapabilitiesFromScopes([]string{ScopeRead, ScopeTranscriptRead}, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		host      string
		inv       *hostInvKeys
		otherInv  *hostInvKeys
		wantUser  string
		wantReply string
	}{
		{"tmux", tmuxInv, boxInv, "hello from tmux peer", "reply from tmux peer"},
		{"box", boxInv, tmuxInv, "hello from box peer", "reply from box peer"},
	} {
		// 3a. 5-table relational join filtering on copied sessions.location_id,
		// preferred_location_id, locations.id, parent_location_id, instance, and occupancy.
		q5 := fmt.Sprintf(
			"SELECT s.id, s.location_id, s.preferred_location_id, l.id, l.parent_location_id, l.instance, p.name, o.id, a.last_user_message "+
				"FROM sessions s "+
				"JOIN session_activity a ON a.id = s.id "+
				"JOIN locations l ON l.id = s.location_id "+
				"JOIN locations p ON p.id = l.parent_location_id "+
				"JOIN location_occupancy o ON o.id = l.id "+
				"WHERE s.location_id = '%s' AND s.preferred_location_id = '%s' "+
				"AND l.id = '%s' AND l.parent_location_id = '%s' AND l.instance = '%s' "+
				"AND p.id = '%s' AND o.id = '%s'",
			tc.inv.sessLocKey, tc.inv.prefLocKey,
			tc.inv.prefKey, tc.inv.parentKey, tc.inv.instance,
			tc.inv.parentKey, tc.inv.prefKey,
		)
		res5, err := gw.AXQLWithCapabilities(t.Context(), AXQLRequest{Host: tc.host, Query: q5}, trRead)
		if err != nil || res5.Total != 1 || len(res5.Rows) != 1 || !slices.Equal(res5.SessionKeys, []string{tc.host + "/" + sharedSessID}) {
			t.Fatalf("peer(%s) 5-table inventory-key transcript join = %+v err=%v", tc.host, res5, err)
		}
		assertNoNativeExposure(t, "peer "+tc.host+" 5-table join", res5)
		if res5.Rows[0][0] != tc.inv.sessKey || res5.Rows[0][6] != "work" || res5.Rows[0][8] != tc.wantUser {
			t.Fatalf("peer(%s) 5-table join row = %#v", tc.host, res5.Rows[0])
		}

		// 3b. session_locations JOIN messages using copied inventory keys for BOTH preferred and alt attachments.
		for _, slCheck := range []struct {
			name    string
			slKey   string
			locKey  string
			wantPre bool
			wantRep bool
		}{
			{"preferred", tc.inv.prefSloc, tc.inv.prefKey, true, true},
			{"secondary", tc.inv.altSloc, tc.inv.altKey, false, false},
		} {
			qSL := fmt.Sprintf(
				"SELECT sl.id, sl.location_id, sl.preferred, sl.representative, m.content "+
					"FROM session_locations sl "+
					"JOIN messages m ON m.session_id = sl.session_id "+
					"WHERE sl.id = '%s' AND sl.location_id = '%s' AND m.role = 'user'",
				slCheck.slKey, slCheck.locKey,
			)
			resSL, err := gw.AXQLWithCapabilities(t.Context(), AXQLRequest{Host: tc.host, Query: qSL}, trRead)
			if err != nil || resSL.Total != 1 || len(resSL.Rows) != 1 || !slices.Equal(resSL.SessionKeys, []string{tc.host + "/" + sharedSessID}) {
				t.Fatalf("peer(%s) %s session_locations+messages join = %+v err=%v", tc.host, slCheck.name, resSL, err)
			}
			assertNoNativeExposure(t, "peer "+tc.host+" sloc "+slCheck.name, resSL)
			if resSL.Rows[0][0] != slCheck.slKey || resSL.Rows[0][1] != slCheck.locKey ||
				resSL.Rows[0][2] != slCheck.wantPre || resSL.Rows[0][3] != slCheck.wantRep ||
				resSL.Rows[0][4] != tc.wantUser {
				t.Fatalf("peer(%s) %s session_locations row = %#v", tc.host, slCheck.name, resSL.Rows[0])
			}
		}

		// 3c. sessions JOIN messages WITHOUT locations in Sources (plan.needLocationViews() == false).
		qSM := fmt.Sprintf(
			"SELECT s.id, s.location_id, s.preferred_location_id, m.content "+
				"FROM sessions s JOIN messages m ON m.session_id = s.id "+
				"WHERE s.location_id = '%s' AND s.preferred_location_id = '%s' AND m.role = 'assistant'",
			tc.inv.sessLocKey, tc.inv.prefLocKey,
		)
		resSM, err := gw.AXQLWithCapabilities(t.Context(), AXQLRequest{Host: tc.host, Query: qSM}, trRead)
		if err != nil || resSM.Total != 1 || len(resSM.Rows) != 1 || resSM.Rows[0][3] != tc.wantReply {
			t.Fatalf("peer(%s) sessions+messages without locations table = %+v err=%v", tc.host, resSM, err)
		}
		assertNoNativeExposure(t, "peer "+tc.host+" sessions+messages", resSM)

		// 3d. Cross-host isolation: another host's or local's inventory keys match 0 rows on tc.host.
		for _, foreign := range []struct {
			name string
			inv  *hostInvKeys
		}{
			{"other_peer", tc.otherInv},
			{"local", localInv},
		} {
			qCross := fmt.Sprintf(
				"SELECT s.id, m.content FROM sessions s JOIN messages m ON m.session_id = s.id "+
					"WHERE s.location_id = '%s' OR s.preferred_location_id = '%s'",
				foreign.inv.sessLocKey, foreign.inv.prefLocKey,
			)
			resCross, err := gw.AXQLWithCapabilities(t.Context(), AXQLRequest{Host: tc.host, Query: qCross}, trRead)
			if err != nil || resCross.Total != 0 {
				t.Fatalf("peer(%s) matched %s inventory key: %+v err=%v", tc.host, foreign.name, resCross, err)
			}
		}
	}
}
