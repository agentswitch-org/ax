package service

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/config"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/wire"
)

const (
	axqlRemoteConfirmVersion = 1
	axqlRemoteConfirmPrefix  = "axqlr1."
	axqlRemoteConfirmDomain  = "ax-axql-remote-confirm-v1:"
	axqlRemoteCursorDomain   = "ax-axql-remote-cursor-v1:"
	axqlRemoteCursorPrefix   = "axqlp1."
	maxRemoteAXQLOutputBytes = 4 << 20
)

// Verify the continuation here, before sending private search text to
// whichever machine currently owns the alias. The peer checks its own cursor.
type axqlRemoteCursor struct {
	Host      string `json:"h"`
	NodeID    string `json:"n"`
	QueryHash string `json:"q"`
	Schema    string `json:"d"`
	Cursor    string `json:"c"`
	ExpiresNS int64  `json:"x"`
	MaxRows   int    `json:"m"`
	Total     int    `json:"t"`
	Snapshot  int64  `json:"s"`
	Received  int    `json:"r"`
}

type axqlRemoteConfirmPayload struct {
	Version          int    `json:"v"`
	Host             string `json:"h"`
	NodeID           string `json:"nid"`
	QueryHash        string `json:"q"`
	ClientScope      string `json:"cs,omitempty"`
	MaxResultRows    int    `json:"mr,omitempty"`
	MaxUpdateRows    int    `json:"mu,omitempty"`
	MaxPlacementRows int    `json:"mp,omitempty"`
	InnerConfirm     string `json:"ic"`
	ExpiresAtNano    int64  `json:"x"`
}

func axqlClientScopeDigest(scope string) string {
	if scope == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("ax-axql-remote-cs-v1:\x00" + scope))
	return hex.EncodeToString(sum[:])
}

func encodeAXQLRemoteConfirm(p axqlRemoteConfirmPayload) (string, error) {
	return signAXQLToken(axqlRemoteConfirmDomain, axqlRemoteConfirmPrefix, p)
}

func decodeAXQLRemoteConfirm(token string) (axqlRemoteConfirmPayload, error) {
	var p axqlRemoteConfirmPayload
	if err := verifyAXQLToken(token, axqlRemoteConfirmDomain, axqlRemoteConfirmPrefix, &p); err != nil {
		return axqlRemoteConfirmPayload{}, newAXQLError(AXQLErrStaleConfirm, ErrAXQLStaleConfirm, "invalid or stale remote axql confirmation token", nil, nil, err)
	}
	if p.Version != axqlRemoteConfirmVersion || p.Host == "" || p.NodeID == "" || p.QueryHash == "" || p.InnerConfirm == "" || p.ExpiresAtNano <= 0 {
		return axqlRemoteConfirmPayload{}, newAXQLError(AXQLErrStaleConfirm, ErrAXQLStaleConfirm, "invalid or stale remote axql confirmation token", nil, nil, nil)
	}
	return p, nil
}

func remoteAXQLActionScope(q *axql.Query) (scope, opDesc string) {
	if q.Kind() == axql.StmtCreate {
		return ScopeLocationWrite, "CREATE LOCATION"
	}
	assigns := q.Assignments()
	if q.Entity() == axql.EntitySessions && len(assigns) == 1 && assigns[0].Field == axql.SessionFieldLocation {
		return ScopeSessionLifecycle, "UPDATE sessions SET location"
	}
	return ScopeMetadataWrite, "UPDATE"
}

func (s *Service) executeRemoteAXQL(ctx context.Context, req AXQLRequest, q *axql.Query, caps Capabilities, targetHost string) (AXQLResponse, error) {
	if req.LocalOnly || s.localOnly {
		return AXQLResponse{}, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, fmt.Sprintf("cannot run remote AXQL on host %q in local-only mode", targetHost), nil, nil, nil)
	}
	// Authorize before resolving a peer. Only a deliberate single-host
	// selection can send a transcript query off this machine.
	reading := q.Kind() == axql.StmtSelect
	if reading {
		if !caps.Has(ScopeRead) || !caps.Has(ScopeTranscriptRead) {
			return AXQLResponse{}, newAXQLError(AXQLErrReadOnly, ErrAXQLReadOnly, "message history requires transcript:read", nil, nil, nil)
		}
		if req.Confirm != "" || req.PageSize < 0 || req.PageSize > MaxAXQLPageSize || !ValidAXQLToken(req.Cursor) {
			return AXQLResponse{}, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, "invalid paging or confirmation options for transcript query", nil, nil, nil)
		}
	} else {
		if strings.TrimSpace(req.Cursor) != "" {
			return AXQLResponse{}, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, "paging cursor is not valid for remote CREATE/UPDATE statements", nil, nil, nil)
		}
		if req.PageSize != 0 {
			return AXQLResponse{}, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, "page_size is not supported for remote CREATE/UPDATE statements", nil, nil, nil)
		}
		actionScope, opDesc := remoteAXQLActionScope(q)
		if !caps.Has(ScopeRemoteWrite) {
			return AXQLResponse{}, newAXQLError(AXQLErrReadOnly, ErrAXQLReadOnly, fmt.Sprintf("remote %s on %q requires %s scope", opDesc, targetHost, ScopeRemoteWrite), nil, nil, nil)
		}
		if err := requireAXQLCapability(caps, actionScope, opDesc); err != nil {
			return AXQLResponse{}, err
		}
	}

	now := axqlNow()
	queryHash := axqlQueryHash(req)
	clientScopeHash := axqlClientScopeDigest(req.ClientScope)
	confirmRaw := strings.TrimSpace(req.Confirm)
	var paging axqlRemoteCursor
	if req.Cursor != "" && reading {
		if err := verifyAXQLToken(req.Cursor, axqlRemoteCursorDomain, axqlRemoteCursorPrefix, &paging); err != nil ||
			paging.QueryHash != queryHash || paging.Host != targetHost || paging.ExpiresNS <= now.UnixNano() {
			return AXQLResponse{}, newAXQLError(AXQLErrStaleCursor, ErrAXQLStaleCursor, "invalid or stale remote cursor; restart from page 1", nil, nil, err)
		}
	}

	var (
		env          axqlRemoteConfirmPayload
		innerConfirm string
	)
	if confirmRaw != "" {
		var err error
		env, err = decodeAXQLRemoteConfirm(confirmRaw)
		if err != nil {
			return AXQLResponse{}, err
		}
		if subtle.ConstantTimeCompare([]byte(env.Host), []byte(targetHost)) != 1 ||
			subtle.ConstantTimeCompare([]byte(env.QueryHash), []byte(queryHash)) != 1 ||
			subtle.ConstantTimeCompare([]byte(env.ClientScope), []byte(clientScopeHash)) != 1 {
			return AXQLResponse{}, newAXQLError(
				AXQLErrStaleConfirm,
				ErrAXQLStaleConfirm,
				"remote confirmation token does not match query, host, or caller scope; re-run preview",
				nil, nil, nil,
			)
		}
		if now.UnixNano() >= env.ExpiresAtNano {
			return AXQLResponse{}, expiredAXQLConfirmation()
		}
		innerConfirm = env.InnerConfirm
	}

	cfg, err := s.loadCfg()
	if err != nil {
		return AXQLResponse{}, err
	}
	gwAXQL := clampAXQLConfig(cfg.AXQL, req.boundsOverride)
	gwMaxResult := gwAXQL.EffectiveMaxResultRows()
	gwMaxUpdate := gwAXQL.EffectiveMaxUpdateRows()
	gwMaxPlace := gwAXQL.EffectiveMaxPlacementRows()
	if reading {
		if lim, hasLim := q.Limit(); hasLim && lim > gwMaxResult {
			return AXQLResponse{}, newAXQLError(
				AXQLErrLimitExceeded,
				ErrAXQLLimitExceeded,
				fmt.Sprintf("LIMIT %d exceeds maximum of %d", lim, gwMaxResult),
				nil, nil, nil,
			)
		}
		if req.Cursor != "" && paging.MaxRows != gwMaxResult {
			return AXQLResponse{}, newAXQLError(AXQLErrStaleCursor, ErrAXQLStaleCursor, "query bounds changed; restart from page 1", nil, nil, nil)
		}
	}
	if confirmRaw != "" {
		if env.MaxResultRows != gwMaxResult || env.MaxUpdateRows != gwMaxUpdate || env.MaxPlacementRows != gwMaxPlace {
			return AXQLResponse{}, newAXQLError(
				AXQLErrStaleConfirm,
				ErrAXQLStaleConfirm,
				"AXQL row limits changed since preview; re-run preview to confirm",
				nil, nil, nil,
			)
		}
	}
	cfg.Hosts = hostreg.Merge(cfg.Hosts)
	if !s.hasPeerHost(cfg, targetHost) {
		return AXQLResponse{}, newAXQLError(
			AXQLErrPeerUnavailable,
			ErrAXQLPeerUnavailable,
			fmt.Sprintf("target host %q is not configured", targetHost),
			nil, []string{targetHost}, nil,
		)
	}

	// Continuations require a fresh identity check, not a cached SSH report.
	target, err := s.resolveRemotePeerTarget(ctx, cfg, targetHost, true, confirmRaw != "" || reading)
	if err != nil {
		if errors.Is(err, errPeerUnavailable) {
			return AXQLResponse{}, newAXQLError(AXQLErrPeerUnavailable, ErrAXQLPeerUnavailable, err.Error(), nil, []string{targetHost}, err)
		}
		return AXQLResponse{}, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, err.Error(), nil, []string{targetHost}, err)
	}

	if confirmRaw != "" {
		if subtle.ConstantTimeCompare([]byte(target.nodeID), []byte(env.NodeID)) != 1 {
			return AXQLResponse{}, newAXQLError(
				AXQLErrStaleConfirm,
				ErrAXQLStaleConfirm,
				fmt.Sprintf("peer %q node identity changed since preview; re-run preview to confirm", targetHost),
				nil, nil, nil,
			)
		}
	}

	if reading && req.Cursor != "" && target.nodeID != paging.NodeID {
		return AXQLResponse{}, newAXQLError(AXQLErrStaleCursor, ErrAXQLStaleCursor, "peer identity changed; restart from page 1", nil, nil, nil)
	}

	if target.cap == nil || !target.cap.RemoteAXQL || target.cap.AXQLSchema != wire.AXQLSchemaVersion {
		return AXQLResponse{}, newAXQLError(
			AXQLErrPeerUnavailable,
			ErrAXQLPeerUnavailable,
			fmt.Sprintf("peer %q does not support the required remote AXQL schema (upgrade ax on %s)", targetHost, targetHost),
			nil, []string{targetHost}, nil,
		)
	}

	forwardedQuery := q.WithoutTargetHost()
	wireReq := peerlink.AXQLReq{
		SchemaVersion:    wire.AXQLSchemaVersion,
		Query:            forwardedQuery,
		Confirm:          innerConfirm,
		Scopes:           caps.Without(ScopeTranscriptRead).Scopes(),
		ExpectedNodeID:   target.nodeID,
		MaxResultRows:    gwMaxResult,
		MaxUpdateRows:    gwMaxUpdate,
		MaxPlacementRows: gwMaxPlace,
	}

	timeout := peerActionTimeout
	if reading {
		wireReq.Scopes = []string{ScopeRead, ScopeTranscriptRead}
		wireReq.TranscriptHost = targetHost
		wireReq.ScopeDigest = queryHash
		wireReq.Cursor, wireReq.PageSize = paging.Cursor, req.PageSize
		timeout = time.Minute // first use may need to index the peer's history
	} else if q.Kind() == axql.StmtUpdate {
		wireReq.WriteHost = targetHost
		wireReq.ScopeDigest = queryHash
	}

	var wireRes peerlink.AXQLRes
	if target.route.relay {
		rp, err := s.requireExpectedRelayConn(targetHost, target.route.conn)
		if err != nil {
			return AXQLResponse{}, newAXQLError(AXQLErrPeerUnavailable, ErrAXQLPeerUnavailable, err.Error(), nil, []string{targetHost}, err)
		}
		rctx, cancel := context.WithTimeout(ctx, timeout)
		callErr := rp.conn.Call(rctx, peerlink.MethodAXQL, wireReq, &wireRes)
		cancel()
		if callErr != nil {
			if isUnknownRPCMethod(callErr) {
				return AXQLResponse{}, newAXQLError(
					AXQLErrPeerUnavailable,
					ErrAXQLPeerUnavailable,
					fmt.Sprintf("peer %q does not support the required remote AXQL schema (upgrade ax on %s)", targetHost, targetHost),
					nil, []string{targetHost}, callErr,
				)
			}
			mapped := mapRelayErr("execute remote AXQL", targetHost, callErr)
			if errors.Is(mapped, ErrForbidden) {
				return AXQLResponse{}, newAXQLError(AXQLErrReadOnly, ErrAXQLReadOnly, mapped.Error(), nil, nil, mapped)
			}
			return AXQLResponse{}, newAXQLError(AXQLErrPeerUnavailable, ErrAXQLPeerUnavailable, mapped.Error(), nil, []string{targetHost}, mapped)
		}
	} else {
		raw, sshErr := runSSHPeerJSON(ctx, target.host, timeout, "execute remote AXQL", wireReq, maxRemoteAXQLOutputBytes, "serve", "--axql")
		if sshErr != nil {
			if errors.Is(sshErr, ErrForbidden) {
				return AXQLResponse{}, newAXQLError(AXQLErrReadOnly, ErrAXQLReadOnly, sshErr.Error(), nil, nil, sshErr)
			}
			return AXQLResponse{}, newAXQLError(AXQLErrPeerUnavailable, ErrAXQLPeerUnavailable, sshErr.Error(), nil, []string{targetHost}, sshErr)
		}
		if decErr := json.Unmarshal(raw, &wireRes); decErr != nil {
			return AXQLResponse{}, newAXQLError(
				AXQLErrPeerUnavailable,
				ErrAXQLPeerUnavailable,
				fmt.Sprintf("remote AXQL on %q returned invalid response: %v", targetHost, decErr),
				nil, []string{targetHost}, decErr,
			)
		}
	}

	if wireRes.SchemaVersion != wire.AXQLSchemaVersion {
		return AXQLResponse{}, newAXQLError(AXQLErrPeerUnavailable, ErrAXQLPeerUnavailable, fmt.Sprintf("peer %q returned an incompatible AXQL schema", targetHost), nil, []string{targetHost}, nil)
	}
	if wireRes.Error != nil {
		if wireRes.Error.Applied > 0 {
			s.invalidatePeer(cfg, targetHost)
			s.NotifyRefresh()
		}
		mappedErr := fromPeerLinkAXQLErr(wireRes.Error)
		// Only structured targets are IDs. Keep peer prose and diagnostics intact.
		prefix := fmt.Sprintf("remote AXQL on %q", targetHost)
		if q.Entity() == axql.EntitySessions {
			qualifyRemoteAXQLSessionKeys(targetHost, mappedErr.Failed)
			qualifyRemoteAXQLSessionKeys(targetHost, mappedErr.Rejected)
			if len(mappedErr.Rejected) == 1 {
				prefix += " (rejected: " + mappedErr.Rejected[0] + ")"
			}
		}
		mappedErr.Message = prefix + ": " + mappedErr.Error()
		return AXQLResponse{}, mappedErr
	}
	if wireRes.Response == nil {
		return AXQLResponse{}, newAXQLError(
			AXQLErrPeerUnavailable,
			ErrAXQLPeerUnavailable,
			fmt.Sprintf("remote AXQL on %q returned empty response", targetHost),
			nil, []string{targetHost}, nil,
		)
	}

	resp := fromPeerLinkAXQLResponse(wireRes.Response)
	resp.Host = targetHost
	if reading {
		resp.Aggregated = q.Aggregated()
		schema := transcriptPageSchema(resp)
		if req.Cursor == "" {
			paging = axqlRemoteCursor{
				Host: targetHost, NodeID: target.nodeID, QueryHash: queryHash, ExpiresNS: now.Add(AXQLCursorTTL).UnixNano(),
				MaxRows: gwMaxResult, Total: resp.Total, Snapshot: resp.SnapshotAt.UnixNano(), Schema: schema,
			}
		}
		paging.Received += len(resp.Rows)
		if !validTranscriptPage(resp, q.Entity(), targetHost, q.Aggregated()) || resp.Total > gwMaxResult ||
			paging.Schema != schema || resp.Total != paging.Total || resp.SnapshotAt.IsZero() || resp.SnapshotAt.UnixNano() != paging.Snapshot ||
			paging.Received > paging.Total || resp.HasMore != (paging.Received < paging.Total) ||
			(req.PageSize > 0 && resp.PageSize != req.PageSize) {
			return AXQLResponse{}, newAXQLError(AXQLErrPeerUnavailable, ErrAXQLPeerUnavailable, "peer returned an invalid transcript page", nil, []string{targetHost}, nil)
		}
		if resp.HasMore {
			paging.Cursor = resp.NextCursor
			resp.NextCursor, err = signAXQLToken(axqlRemoteCursorDomain, axqlRemoteCursorPrefix, paging)
			if err != nil {
				return AXQLResponse{}, err
			}
			if !ValidAXQLToken(resp.NextCursor) {
				return AXQLResponse{}, newAXQLError(AXQLErrPeerUnavailable, ErrAXQLPeerUnavailable, "peer returned an oversized cursor", nil, []string{targetHost}, nil)
			}
		}
		return resp, nil
	}
	if q.Kind() == axql.StmtUpdate {
		// UPDATE previews and receipts put the Session ID in column zero.
		// Only expose a row if it identifies the same target as its owner.
		if resp.Entity != axql.EntitySessions || len(resp.Rows) != len(resp.Keys) || len(resp.Columns) == 0 || resp.Columns[0] != axql.SessionFieldID {
			return AXQLResponse{}, newAXQLError(AXQLErrPeerUnavailable, ErrAXQLPeerUnavailable, "invalid peer UPDATE result", nil, []string{targetHost}, nil)
		}
		for i, key := range resp.Keys {
			if len(resp.Rows[i]) == 0 || resp.Rows[i][0] != key || localKey(key) != nil || axdir.ValidateSessionID(key) != nil {
				return AXQLResponse{}, newAXQLError(AXQLErrPeerUnavailable, ErrAXQLPeerUnavailable, "invalid peer UPDATE target", nil, []string{targetHost}, nil)
			}
			resp.Keys[i] = axql.SessionReference(targetHost, key)
			resp.Rows[i][0] = resp.Keys[i]
		}
	}
	if resp.Preview != "" {
		resp.Preview = qualifyRemoteAXQLPreview(targetHost, resp.Preview)
	}

	if confirmRaw == "" {
		if resp.RequiresConfirm && strings.TrimSpace(resp.Confirm) != "" {
			maxExp := now.Add(AXQLConfirmTTL)
			var exp time.Time
			switch {
			case !resp.ExpiresAt.IsZero() && !resp.SnapshotAt.IsZero():
				// Derive TTL from peer-local timestamps so cross-host clock skew
				// never falsely rejects a fresh preview.
				ttl := resp.ExpiresAt.Sub(resp.SnapshotAt)
				if ttl <= 0 {
					return AXQLResponse{}, newAXQLError(AXQLErrStaleConfirm, ErrAXQLStaleConfirm, "peer returned an expired confirmation token; re-run preview", nil, nil, nil)
				}
				if ttl > AXQLConfirmTTL {
					ttl = AXQLConfirmTTL
				}
				exp = now.Add(ttl)
			case !resp.ExpiresAt.IsZero():
				exp = resp.ExpiresAt
				if exp.After(maxExp) {
					exp = maxExp
				}
				if !exp.After(now) {
					return AXQLResponse{}, newAXQLError(AXQLErrStaleConfirm, ErrAXQLStaleConfirm, "peer returned an expired confirmation token; re-run preview", nil, nil, nil)
				}
			default:
				exp = maxExp
			}
			wrapped, err := encodeAXQLRemoteConfirm(axqlRemoteConfirmPayload{
				Version:          axqlRemoteConfirmVersion,
				Host:             targetHost,
				NodeID:           target.nodeID,
				QueryHash:        queryHash,
				ClientScope:      clientScopeHash,
				MaxResultRows:    gwMaxResult,
				MaxUpdateRows:    gwMaxUpdate,
				MaxPlacementRows: gwMaxPlace,
				InnerConfirm:     strings.TrimSpace(resp.Confirm),
				ExpiresAtNano:    exp.UnixNano(),
			})
			if err != nil {
				return AXQLResponse{}, err
			}
			resp.Confirm = wrapped
			resp.ExpiresAt = exp
		}
	} else if resp.Applied > 0 {
		s.invalidatePeer(cfg, targetHost)
		s.NotifyRefresh()
	}

	return resp, nil
}

// Keep room for column metadata, the cursor and the RPC envelope. Short
// pages still advance by the number of rows actually delivered.
func limitTranscriptPage(host string, rows []axql.ResultRow, more bool) ([]axql.ResultRow, bool, error) {
	if host == "" {
		return rows, more, nil
	}
	remaining := maxRemoteAXQLOutputBytes - 256<<10
	for i, row := range rows {
		b, err := json.Marshal(row.Values)
		if err != nil {
			return nil, false, err
		}
		remaining -= len(b) + 6*(max(len(row.SourceKey), 36)+len(row.SessionKey)) + 8
		if remaining < 0 {
			if i == 0 {
				return nil, false, newAXQLError(AXQLErrLimitExceeded, ErrAXQLLimitExceeded, "a transcript row exceeds the peer response limit; select fewer fields", nil, nil, nil)
			}
			return rows[:i], true, nil
		}
	}
	return rows, more, nil
}

// The first page fixes column names and types even when an expression
// returns different SQLite storage classes on later pages.
func transcriptPageSchema(page AXQLResponse) string {
	h := sha256.New()
	writeHashStr(h, page.Entity)
	writeHashU64(h, uint64(len(page.Columns)))
	for _, col := range page.Columns {
		writeHashStr(h, col)
	}
	for _, typ := range page.ColumnTypes {
		writeHashStr(h, typ)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Never allow a remote result to route a picker visit locally or to another
// peer, fabricate session ownership for aggregated/non-session queries, or
// return duplicate/non-opaque keys.
func validTranscriptPage(page AXQLResponse, entity, host string, aggregated bool) bool {
	if page.Kind != "select" || page.Entity != entity || page.RequiresConfirm || page.Applied != 0 ||
		page.Confirm != "" || page.Preview != "" || len(page.Rows) != len(page.Keys) ||
		page.PageSize < 1 || page.PageSize > MaxAXQLPageSize || len(page.Rows) > page.PageSize ||
		page.Total < len(page.Rows) || len(page.Columns) == 0 || len(page.Columns) != len(page.ColumnTypes) ||
		page.HasMore != (page.NextCursor != "") || !ValidAXQLToken(page.NextCursor) ||
		(page.HasMore && len(page.Rows) == 0) {
		return false
	}
	expectSessionOwner := !aggregated && axql.HasSessionOwner(entity)
	if expectSessionOwner {
		if len(page.SessionKeys) != len(page.Rows) {
			return false
		}
	} else if len(page.SessionKeys) != 0 {
		return false
	}
	seenKeys := make(map[string]bool, len(page.Keys))
	for i, key := range page.Keys {
		if len(page.Rows[i]) != len(page.Columns) || key == "" || !ValidAXQLToken(key) || seenKeys[key] {
			return false
		}
		for _, cell := range page.Rows[i] {
			switch v := cell.(type) {
			case nil, bool, string, int64, time.Time, time.Duration:
			case float64:
				if math.IsInf(v, 0) || math.IsNaN(v) {
					return false
				}
			default:
				return false
			}
		}
		seenKeys[key] = true
		if aggregated {
			if !isOpaqueAXQLKey(key, "grp:", 32) {
				return false
			}
			continue
		}
		if expectSessionOwner {
			skey := page.SessionKeys[i]
			id, ok := strings.CutPrefix(skey, host+"/")
			if !ok || axdir.ValidateSessionID(id) != nil || localKey(id) != nil {
				return false
			}
			switch entity {
			case axql.EntitySessions, axql.EntitySessionActivity:
				if key != skey && !isOpaqueAXQLKey(key, "row:", 32) {
					return false
				}
			case axql.EntityMessages:
				if !isOpaqueAXQLKey(key, "msg:", 32) && !isOpaqueAXQLKey(key, "row:", 32) {
					return false
				}
			case axql.EntitySessionLocations:
				if !isOpaqueAXQLKey(key, "sloc:", 32) && !isOpaqueAXQLKey(key, "row:", 32) {
					return false
				}
			}
		} else {
			switch entity {
			case "query":
				if !isOpaqueAXQLKey(key, "row:", 32) {
					return false
				}
			case axql.EntityLocations, axql.EntityLocationOccupancy:
				if !isOpaqueAXQLKey(key, "loc:", 32) && !isOpaqueAXQLKey(key, "row:", 32) {
					return false
				}
			case axql.EntityHosts, axql.EntityHostSummary:
				if !isOpaqueAXQLKey(key, "host:", 32) && !isOpaqueAXQLKey(key, "row:", 32) {
					return false
				}
			default:
				return false
			}
		}
	}
	return true
}

// LocalPeerAXQL handles a single inbound 1-hop AXQL request from a Relay or
// SSH peer, enforcing [peer_policy] intersected with caller scopes and strict
// local-only execution.
func (s *Service) LocalPeerAXQL(ctx context.Context, req peerlink.AXQLReq) (peerlink.AXQLRes, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return peerlink.AXQLRes{}, err
	}
	cfg, err := s.loadCfg()
	if err != nil {
		return peerAXQLFailure(err), nil
	}
	if expectedNodeID := strings.TrimSpace(req.ExpectedNodeID); expectedNodeID != "" {
		localNodeID := strings.TrimSpace(axdir.LoadOrCreateNodeID(cfg.NodeID))
		if subtle.ConstantTimeCompare([]byte(localNodeID), []byte(expectedNodeID)) != 1 {
			return peerAXQLFailure(newAXQLError(
				AXQLErrStaleConfirm,
				ErrAXQLStaleConfirm,
				"peer node identity mismatch; re-run preview",
				nil, nil, nil,
			)), nil
		}
	}
	if req.SchemaVersion != wire.AXQLSchemaVersion {
		return peerAXQLFailure(newAXQLError(AXQLErrPeerUnavailable, ErrAXQLPeerUnavailable, "incompatible remote AXQL schema", nil, nil, nil)), nil
	}
	if req.MaxResultRows < 0 || req.MaxUpdateRows < 0 || req.MaxPlacementRows < 0 {
		return peerAXQLFailure(newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, "invalid remote AXQL bounds", nil, nil, nil)), nil
	}
	peerCaps, err := cfg.PeerPolicy.EffectiveCapabilities()
	if err != nil {
		return peerAXQLFailure(newAXQLError(AXQLErrReadOnly, ErrAXQLReadOnly, fmt.Sprintf("invalid peer_policy: %v", err), nil, nil, err)), nil
	}
	effectiveCaps := peerCaps
	if len(req.Scopes) > 0 {
		if _, err := ParseScopes(req.Scopes); err != nil {
			return peerAXQLFailure(newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, fmt.Sprintf("invalid caller scopes: %v", err), nil, nil, err)), nil
		}
		callerCaps, err := CapabilitiesFromScopes(req.Scopes, false)
		if err != nil {
			return peerAXQLFailure(newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, fmt.Sprintf("invalid caller scopes: %v", err), nil, nil, err)), nil
		}
		effectiveCaps = peerCaps.Intersect(callerCaps)
	}
	// Strict 1-hop: a peer receiver never forwards to another peer.
	effectiveCaps = effectiveCaps.Without(ScopeRemoteWrite)
	// An inbound history request can never mutate data. Write aliases only
	// affect SQL projection, never routing, history access or local ownership.
	scope := ""
	if req.TranscriptHost == "" {
		effectiveCaps = effectiveCaps.Without(ScopeTranscriptRead)
		if req.WriteHost != "" {
			if !peerlink.ValidPeerName(req.WriteHost) || strings.EqualFold(req.WriteHost, "local") ||
				len(req.Scopes) == 0 || strings.TrimSpace(req.ExpectedNodeID) == "" || len(req.ScopeDigest) != sha256.Size*2 {
				return peerAXQLFailure(newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, "invalid UPDATE scope", nil, nil, nil)), nil
			}
			scope = "peer-update:" + req.WriteHost + ":" + req.ScopeDigest
		}
	} else {
		if req.WriteHost != "" || !peerlink.ValidPeerName(req.TranscriptHost) || strings.EqualFold(req.TranscriptHost, "local") ||
			len(req.Scopes) == 0 || req.ExpectedNodeID == "" || len(req.ScopeDigest) != sha256.Size*2 {
			return peerAXQLFailure(newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, "invalid transcript query scope", nil, nil, nil)), nil
		}
		readCaps, err := CapabilitiesFromScopes([]string{ScopeRead, ScopeTranscriptRead}, false)
		if err != nil {
			return peerlink.AXQLRes{}, err
		}
		effectiveCaps = effectiveCaps.Intersect(readCaps)
		scope = "peer-transcript:" + req.TranscriptHost + ":" + req.ScopeDigest
	}

	var boundsOverride *config.AXQLConfig
	if req.MaxResultRows > 0 || req.MaxUpdateRows > 0 || req.MaxPlacementRows > 0 {
		boundsOverride = &config.AXQLConfig{
			MaxResultRows:    req.MaxResultRows,
			MaxUpdateRows:    req.MaxUpdateRows,
			MaxPlacementRows: req.MaxPlacementRows,
		}
	}

	resp, err := s.AXQLWithCapabilities(ctx, AXQLRequest{
		Query:          req.Query,
		Host:           "",
		transcriptHost: req.TranscriptHost,
		writeHost:      req.WriteHost,
		fromPeer:       true,
		ClientScope:    scope,
		Confirm:        req.Confirm,
		PageSize:       req.PageSize,
		Cursor:         req.Cursor,
		LocalOnly:      true,
		Peer:           "",
		OwnerHistory:   false,
		AllowCallerMux: false,
		boundsOverride: boundsOverride,
	}, effectiveCaps)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return peerlink.AXQLRes{}, err
		}
		return peerAXQLFailure(err), nil
	}
	return peerlink.AXQLRes{SchemaVersion: wire.AXQLSchemaVersion, Response: toPeerLinkAXQLResponse(resp)}, nil
}

// ServeAXQL handles exactly one 1-hop AXQL request over SSH stdin/stdout.
func (s *Service) ServeAXQL(ctx context.Context, in io.Reader, out io.Writer) error {
	var req peerlink.AXQLReq
	if err := decodeStrictJSON(in, 1<<20, &req); err != nil {
		return err
	}
	res, err := s.LocalPeerAXQL(ctx, req)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(res)
}

func peerAXQLFailure(err error) peerlink.AXQLRes {
	return peerlink.AXQLRes{SchemaVersion: wire.AXQLSchemaVersion, Error: toPeerLinkAXQLErr(err)}
}

func toPeerLinkAXQLErr(err error) *peerlink.AXQLErrPayload {
	if err == nil {
		return nil
	}
	if ae, ok := AsAXQLError(err); ok {
		diags := make([]peerlink.AXQLDiagnostic, len(ae.Diagnostics))
		for i, d := range ae.Diagnostics {
			diags[i] = peerlink.AXQLDiagnostic{
				Kind:    d.Kind,
				Code:    d.Code,
				Message: d.Message,
				Start:   d.Start,
				End:     d.End,
				Hint:    d.Hint,
			}
		}
		st := ae.HTTPStatus
		if st == 0 {
			st = axqlCategoryHTTPStatus(ae.Category)
		}
		return &peerlink.AXQLErrPayload{
			Category:    string(ae.Category),
			HTTPStatus:  st,
			Message:     ae.Error(),
			Diagnostics: diags,
			Rejected:    ae.Rejected,
			Applied:     ae.Applied,
			Failed:      ae.Failed,
		}
	}
	if code, st, msg, ok := ClassifyAXQLErr(err); ok {
		return &peerlink.AXQLErrPayload{
			Category:   code,
			HTTPStatus: st,
			Message:    msg,
		}
	}
	if errors.Is(err, ErrForbidden) {
		return &peerlink.AXQLErrPayload{
			Category:   string(AXQLErrReadOnly),
			HTTPStatus: http.StatusForbidden,
			Message:    err.Error(),
		}
	}
	if errors.Is(err, ErrInvalidInput) {
		return &peerlink.AXQLErrPayload{
			Category:   string(AXQLErrInvalid),
			HTTPStatus: http.StatusBadRequest,
			Message:    err.Error(),
		}
	}
	return &peerlink.AXQLErrPayload{
		Category:   "internal",
		HTTPStatus: http.StatusInternalServerError,
		Message:    err.Error(),
	}
}

func axqlSentinelForCategory(cat AXQLErrorCategory) error {
	switch cat {
	case AXQLErrInvalid:
		return ErrAXQLInvalid
	case AXQLErrLimitExceeded:
		return ErrAXQLLimitExceeded
	case AXQLErrReadOnly:
		return ErrAXQLReadOnly
	case AXQLErrStaleCursor:
		return ErrAXQLStaleCursor
	case AXQLErrStaleConfirm:
		return ErrAXQLStaleConfirm
	case AXQLErrMutationRejected:
		return ErrAXQLMutationRejected
	case AXQLErrPartial:
		return ErrAXQLPartial
	case AXQLErrPeerUnavailable:
		return ErrAXQLPeerUnavailable
	default:
		return nil
	}
}

func qualifyRemoteAXQLSessionKeys(host string, keys []string) {
	for i, k := range keys {
		if k != "<unknown>" && !strings.Contains(k, "/") {
			keys[i] = axql.SessionReference(host, k)
		}
	}
}

func qualifyRemoteAXQLPreview(host, preview string) string {
	if host == "" || preview == "" {
		return preview
	}
	out := strings.ReplaceAll(preview, " local ", " remote ("+host+") ")
	if !strings.Contains(out, host) {
		out = "[host=" + host + "] " + out
	}
	return out
}

func fromPeerLinkAXQLErr(p *peerlink.AXQLErrPayload) *AXQLError {
	if p == nil {
		return nil
	}
	cat := AXQLErrorCategory(p.Category)
	sentinel := axqlSentinelForCategory(cat)
	var st int
	if sentinel != nil {
		st = axqlCategoryHTTPStatus(cat)
	} else if p.HTTPStatus >= 400 && p.HTTPStatus <= 599 {
		st = p.HTTPStatus
	} else {
		st = http.StatusInternalServerError
	}
	diags := make([]AXQLDiagnostic, len(p.Diagnostics))
	for i, d := range p.Diagnostics {
		diags[i] = AXQLDiagnostic{
			Kind:    d.Kind,
			Code:    d.Code,
			Message: d.Message,
			Start:   d.Start,
			End:     d.End,
			Hint:    d.Hint,
		}
	}
	return &AXQLError{
		Category:    cat,
		HTTPStatus:  st,
		Message:     p.Message,
		Diagnostics: diags,
		Rejected:    p.Rejected,
		Applied:     p.Applied,
		Failed:      p.Failed,
		sentinel:    sentinel,
	}
}

func toPeerLinkAXQLResponse(r AXQLResponse) *peerlink.AXQLResponse {
	return &peerlink.AXQLResponse{
		Kind:                r.Kind,
		Entity:              r.Entity,
		Host:                r.Host,
		Columns:             r.Columns,
		ColumnTypes:         r.ColumnTypes,
		Rows:                r.Rows,
		Keys:                r.Keys,
		SessionKeys:         r.SessionKeys,
		NextCursor:          r.NextCursor,
		Total:               r.Total,
		PageSize:            r.PageSize,
		HasMore:             r.HasMore,
		Preview:             r.Preview,
		Confirm:             r.Confirm,
		RequiresConfirm:     r.RequiresConfirm,
		Action:              r.Action,
		RequestedStatus:     r.RequestedStatus,
		Destination:         r.Destination,
		DestinationMux:      r.DestinationMux,
		DestinationInstance: r.DestinationInstance,
		DestinationParentID: r.DestinationParentID,
		Applied:             r.Applied,
		Unchanged:           r.Unchanged,
		AlreadyArchived:     r.AlreadyArchived,
		AlreadyPlaced:       r.AlreadyPlaced,
		WillResume:          r.WillResume,
		WillUnarchive:       r.WillUnarchive,
		WillMove:            r.WillMove,
		WillPrefer:          r.WillPrefer,
		ReadOnly:            r.ReadOnly,
		SnapshotAt:          r.SnapshotAt,
		ExpiresAt:           r.ExpiresAt,
	}
}

func fromPeerLinkAXQLResponse(r *peerlink.AXQLResponse) AXQLResponse {
	if r == nil {
		return AXQLResponse{}
	}
	rows := normalizeWireAXQLRows(r.Rows, r.ColumnTypes)
	return AXQLResponse{
		Kind:                r.Kind,
		Entity:              r.Entity,
		Host:                r.Host,
		Columns:             r.Columns,
		ColumnTypes:         r.ColumnTypes,
		Rows:                rows,
		Keys:                r.Keys,
		SessionKeys:         r.SessionKeys,
		NextCursor:          r.NextCursor,
		Total:               r.Total,
		PageSize:            r.PageSize,
		HasMore:             r.HasMore,
		Preview:             r.Preview,
		Confirm:             r.Confirm,
		RequiresConfirm:     r.RequiresConfirm,
		Action:              r.Action,
		RequestedStatus:     r.RequestedStatus,
		Destination:         r.Destination,
		DestinationMux:      r.DestinationMux,
		DestinationInstance: r.DestinationInstance,
		DestinationParentID: r.DestinationParentID,
		Applied:             r.Applied,
		Unchanged:           r.Unchanged,
		AlreadyArchived:     r.AlreadyArchived,
		AlreadyPlaced:       r.AlreadyPlaced,
		WillResume:          r.WillResume,
		WillUnarchive:       r.WillUnarchive,
		WillMove:            r.WillMove,
		WillPrefer:          r.WillPrefer,
		ReadOnly:            r.ReadOnly,
		SnapshotAt:          r.SnapshotAt,
		ExpiresAt:           r.ExpiresAt,
	}
}

func normalizeWireAXQLRows(rows [][]any, colTypes []string) [][]any {
	if rows == nil {
		return nil
	}
	out := make([][]any, len(rows))
	for i, row := range rows {
		cp := make([]any, len(row))
		for j, cell := range row {
			if cell == nil {
				continue
			}
			colType := ""
			if j < len(colTypes) {
				colType = colTypes[j]
			}
			switch colType {
			case string(axql.TypeInt):
				switch v := cell.(type) {
				case json.Number:
					if n, err := v.Int64(); err == nil {
						cp[j] = n
					} else {
						cp[j] = v
					}
				case float64:
					if !math.IsNaN(v) && !math.IsInf(v, 0) && math.Trunc(v) == v {
						cp[j] = int64(v)
					} else {
						cp[j] = v
					}
				default:
					cp[j] = cell
				}
			case string(axql.TypeFloat):
				switch v := cell.(type) {
				case json.Number:
					if f, err := v.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
						cp[j] = f
					} else {
						cp[j] = v
					}
				case float64:
					cp[j] = v
				case int64:
					cp[j] = float64(v)
				default:
					cp[j] = cell
				}
			case string(axql.TypeTimestamp):
				if s, ok := cell.(string); ok {
					if ts, err := time.Parse(time.RFC3339Nano, s); err == nil {
						cp[j] = ts.UTC()
						continue
					}
				}
				cp[j] = cell
			default:
				if num, ok := cell.(json.Number); ok {
					if n, err := num.Int64(); err == nil {
						cp[j] = n
						continue
					}
					if f, err := num.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
						cp[j] = f
						continue
					}
				}
				cp[j] = cell
			}
		}
		out[i] = cp
	}
	return out
}
