package service

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

const (
	axqlDeleteAction    = "delete"
	axqlDeleteSessions  = "delete_sessions"
	axqlDeleteLocations = "delete_locations"
)

func rejectAXQLDelete(key, reason string) error {
	var keys []string
	if key != "" && safeAXQLKey(key) {
		keys = []string{key}
	}
	return newAXQLError(AXQLErrMutationRejected, ErrAXQLMutationRejected, "cannot delete local AX records: "+reason, nil, keys, nil)
}

type axqlDeletePlan struct {
	response  AXQLResponse
	sessions  session.Deletions
	locations map[string]mux.LocationRecord // native keys, one history file per batch
	scope     string
}

func (s *Service) executeAXQLDelete(ctx context.Context, req AXQLRequest, q *axql.Query, caps Capabilities) (AXQLResponse, error) {
	action, scope := axqlDeleteSessions, ScopeMetadataWrite
	if q.Entity() == axql.EntityLocations {
		action, scope = axqlDeleteLocations, ScopeLocationWrite
	}
	if err := requireAXQLCapability(caps, scope, "DELETE FROM "+q.Entity()); err != nil {
		return AXQLResponse{}, err
	}
	if req.Cursor != "" || req.PageSize != 0 {
		return AXQLResponse{}, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, "DELETE cannot be paged", nil, nil, nil)
	}
	now := axqlNow()
	queryHash := axqlQueryHash(req)
	req.LocalOnly = true // Never warm a peer, even from the picker's All scope.
	var confirm *axqlConfirmation
	if req.Confirm != "" {
		tok, err := decodeAndCheckAXQLConfirm(req.Confirm, queryHash, now)
		if err != nil {
			return AXQLResponse{}, err
		}
		confirm = &axqlConfirmation{action: action, token: tok}
		defer confirm.release()
	}
	snap, err := s.captureAXQLSnapshot(ctx, req, q.Entity(), now, true, confirm)
	if err != nil {
		return AXQLResponse{}, err
	}
	if confirm != nil {
		now = confirm.now
	}
	res, err := axql.Run(ctx, snap.axqlSnap, q, axql.RunOptions{Now: now})
	if err != nil {
		return AXQLResponse{}, wrapEngineAXQLError(err)
	}
	targets := res.Update.Targets
	if maxRows := snap.cfg.AXQL.EffectiveMaxUpdateRows(); len(targets) > maxRows {
		return AXQLResponse{}, newAXQLError(AXQLErrLimitExceeded, ErrAXQLLimitExceeded, fmt.Sprintf("DELETE exceeds the maximum of %d records; narrow WHERE", maxRows), nil, nil, nil)
	}
	slices.SortFunc(targets, func(a, b axql.UpdateTarget) int { return strings.Compare(a.SourceKey, b.SourceKey) })
	keys := make([]string, len(targets))
	for i, t := range targets {
		if t.SourceKey == "" || i > 0 && t.SourceKey == keys[i-1] {
			return AXQLResponse{}, rejectAXQLDelete(t.SourceKey, "ambiguous identity")
		}
		keys[i] = t.SourceKey
	}
	if confirm != nil && (snap.scopeHash != confirm.token.ScopeHash || !slices.Equal(keys, confirm.record.TargetIDs)) {
		return AXQLResponse{}, staleAXQLPlan()
	}
	plan := axqlDeletePlan{response: AXQLResponse{
		Kind: string(axql.StmtDelete), Entity: q.Entity(), Action: axqlDeleteAction,
		Total: len(keys), Keys: keys, Rows: make([][]any, len(keys)), SnapshotAt: now,
		Columns: []string{"id", "status", "action", "description"}, ColumnTypes: []string{"string", "string", "string", "string"},
	}}
	h := sha256.New()
	writeHashStr(h, action)
	writeHashStr(h, queryHash)
	writeHashStr(h, snap.scopeHash)
	writeHashU64(h, snap.serviceRev)
	writeHashU64(h, snap.axqlEpoch)
	if snap.inv != nil {
		writeHashStr(h, snap.inv.ScopeSignature())
	}
	enc := json.NewEncoder(h)
	if action == axqlDeleteSessions {
		err = plan.selectSessions(ctx, snap, targets, confirm, enc)
	} else {
		err = plan.selectLocations(snap, keys, enc)
	}
	if err != nil {
		return AXQLResponse{}, err
	}
	if err := enc.Encode(plan.response.Rows); err != nil {
		return AXQLResponse{}, err
	}
	planHash := hex.EncodeToString(h.Sum(nil))
	resp := plan.response
	if confirm == nil {
		resp.Preview = fmt.Sprintf("DELETE: remove %d local %s records from AX only. Native history and connected viewers are unchanged.", len(keys), q.Entity())
		if len(keys) > 0 {
			resp.RequiresConfirm = true
			resp.Confirm, resp.ExpiresAt, err = mintAXQLConfirmRecord(axqlConfirmRecord{
				Action: action, QueryHash: queryHash, ScopeHash: snap.scopeHash, PlanHash: planHash, TargetIDs: keys,
			}, now)
		}
		return resp, err
	}
	if confirm.token.PlanHash != planHash {
		return AXQLResponse{}, staleAXQLPlan()
	}
	commit := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if axqlNow().UnixNano() >= confirm.token.ExpiresAtNano {
			return expiredAXQLConfirmation()
		}
		return consumeAXQLConfirmLocked(confirm.record)
	}
	if action == axqlDeleteSessions {
		if err = commit(); err == nil {
			err = plan.sessions.Save()
		}
	} else {
		err = plan.removeLocations(snap, confirm.record.Nonce, commit)
	}
	if err != nil {
		return AXQLResponse{}, err
	}
	bumpAXQLEpochLocked()
	s.invalidateSnapshots(true)
	resp.Applied = resp.Total
	for _, row := range resp.Rows {
		row[2] = "deleted"
	}
	return resp, nil
}

func (p *axqlDeletePlan) selectSessions(ctx context.Context, snap *axqlCapturedSnapshot, targets []axql.UpdateTarget, confirm *axqlConfirmation, enc *json.Encoder) error {
	if snap.invErr != nil || !snap.muxActive && mux.EffectiveMuxName(snap.cfg) != "none" ||
		snap.muxActive && (snap.inv == nil || snap.inv.Scope == "" || !snap.inv.Complete) {
		return rejectAXQLDelete("", "cannot verify stopped Sessions without complete Client inventory")
	}
	var err error
	p.sessions, err = session.LoadDeletions()
	if err != nil {
		return rejectAXQLDelete("", "cannot read deleted Session records")
	}
	if confirm != nil {
		for _, id := range confirm.record.TargetIDs {
			release, err := live.ClaimPermissionRestart(id)
			if err != nil {
				return rejectAXQLClaim(id, err)
			}
			confirm.unlocks = append(confirm.unlocks, release)
		}
	}
	entries := live.Snapshot()
	for i, target := range targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		rec := snap.sessions[target.SourceIndex]
		id := rec.id
		if target.SourceKey != id || target.SessionID != id || rec.sess.ID != id || rec.sess.Harness == "" || !rec.localHistory || !safeAXQLKey(id) {
			return rejectAXQLDelete(id, "unverified local Session identity")
		}
		if reason := rejectAXQLUpdateTarget(rec, snap, entries, confirm != nil); reason != "" {
			return rejectAXQLDelete(id, reason)
		}
		if snap.inv != nil && snap.inv.UnverifiedSessionError(id, rec.sess.Harness, snap.cfg.Harnesses) != nil {
			return rejectAXQLDelete(id, "unverified Session owner")
		}
		m, guard, err := meta.ReadRevision(id, confirm != nil)
		if err != nil {
			return rejectAXQLDelete(id, "cannot verify Session metadata")
		}
		if guard != nil {
			confirm.unlocks = append(confirm.unlocks, func() { guard.Close() })
		}
		generation, err := session.DeletionGeneration(rec.sess)
		if err != nil {
			return rejectAXQLDelete(id, err.Error())
		}
		if p.sessions[id] == generation {
			return staleAXQLPlan()
		}
		if err := enc.Encode([]any{id, generation, m, rec.sess.Details, rec.updatedAt.UTC()}); err != nil {
			return err
		}
		p.sessions[id] = generation
		p.response.Rows[i] = []any{id, rec.status, axqlDeleteAction, cmp.Or(rec.sess.Name, rec.sess.Title, rec.sess.Harness)}
	}
	if snap.muxActive && len(targets) > 0 {
		// Display reconciliation may discard unresolved panes or strip a tag.
		// Such evidence cannot authorize control, but must still veto DELETE.
		fresh, err := freshDeleteInventory(snap)
		if err != nil {
			return err
		}
		for _, pane := range fresh.Panes {
			if pane.Dead {
				continue
			}
			for _, id := range []string{pane.SessionID, pane.Tag} {
				if _, selected := slices.BinarySearch(p.response.Keys, id); selected {
					return rejectAXQLDelete(id, "A live Client pane still references this Session")
				}
			}
		}
		for _, t := range targets {
			if _, live := fresh.LiveSessions[t.SessionID]; live || fresh.UnverifiedSessionError(t.SessionID, snap.sessions[t.SourceIndex].sess.Harness, snap.cfg.Harnesses) != nil {
				return rejectAXQLDelete(t.SessionID, "live or unverified Session owner")
			}
		}
	}
	return nil
}

func freshDeleteInventory(snap *axqlCapturedSnapshot) (mux.Inventory, error) {
	inspector, ok := snap.mux.(mux.Inspector)
	if !ok || !snap.mux.Active() {
		return mux.Inventory{}, rejectAXQLDelete("", "cannot inspect local Client")
	}
	fresh, err := mux.InventoryWith(inspector, snap.cfg, nil)
	if err != nil || !fresh.Complete || fresh.ScopeSignature() != snap.inv.ScopeSignature() {
		return mux.Inventory{}, rejectAXQLDelete("", "local Client changed or inventory is incomplete")
	}
	return fresh, nil
}

// A missing window alone does not establish closure if another projection
// still reports an owner, a pane, or the calling terminal at that address.
func checkClosedLocations(inv *mux.Inventory, keys []string) error {
	check := func(raw string) error {
		key := AXQLLocationKey("", raw)
		if _, selected := slices.BinarySearch(keys, key); selected {
			return rejectAXQLDelete(key, "Location is live or still has a pane")
		}
		return nil
	}
	if err := check(inv.Origin.Key()); err != nil {
		return err
	}
	for key := range inv.Windows {
		if err := check(key); err != nil {
			return err
		}
	}
	for _, panes := range [][]mux.Pane{inv.Panes, inv.DeadPanes} {
		for _, pane := range panes {
			if err := check(pane.Location.Key()); err != nil {
				return err
			}
		}
	}
	for _, pane := range inv.LiveSessions {
		if err := check(pane.Location.Key()); err != nil {
			return err
		}
	}
	return nil
}

func (p *axqlDeletePlan) selectLocations(snap *axqlCapturedSnapshot, keys []string, enc *json.Encoder) error {
	inv := snap.inv
	if !snap.muxActive || inv == nil || inv.Scope == "" || !inv.Complete {
		return rejectAXQLDelete("", "complete local Client inventory required")
	}
	if err := checkClosedLocations(inv, keys); err != nil {
		return err
	}
	members := inv.MemberScopes()
	selected := make(map[string]int, len(keys))
	for i, key := range keys {
		selected[key] = i
	}
	p.locations = make(map[string]mux.LocationRecord, len(keys))
	for rawKey, rec := range snap.locations {
		key := AXQLLocationKey("", rawKey)
		i, ok := selected[key]
		if !ok {
			continue
		}
		if rawKey != rec.Key() || rec.Instance == "" || !rec.IsTarget() ||
			len(rec.Agents)+len(rec.Latest)+len(rec.Panes)+len(rec.RestoredPanes)+len(rec.AgentEndpoints)+len(rec.UnpinnedPanes) > 0 {
			return rejectAXQLDelete(key, "only unused closed concrete Locations are eligible")
		}
		scope := inv.Scope
		if strings.HasPrefix(scope, "composite:") {
			owner, native, wrapped := mux.UnwrapLocation(rec.Location)
			scope = members[owner]
			if !wrapped || scope == "" || !native.IsTarget() {
				return rejectAXQLDelete(key, "unverified Location owner")
			}
			rec.Location = native
		}
		if p.scope != "" && p.scope != scope {
			return rejectAXQLDelete(key, "select Locations from one local Client per DELETE")
		}
		p.scope = scope
		p.locations[rec.Key()] = rec
		p.response.Rows[i] = []any{key, "closed", axqlDeleteAction, rec.DisplayPath()}
	}
	if len(p.locations) != len(keys) {
		return rejectAXQLDelete("", "each Location must have a unique closed history record")
	}
	return enc.Encode(p.locations)
}

// A single native history lock and atomic rename cover the whole batch. The
// recovery file contains just the removed entries, never a stale full history.
func (p *axqlDeletePlan) removeLocations(snap *axqlCapturedSnapshot, nonce string, commit func() error) error {
	fresh, err := freshDeleteInventory(snap)
	if err != nil {
		return err
	}
	if err := checkClosedLocations(&fresh, p.response.Keys); err != nil {
		return err
	}
	var applyErr error
	_, err = mux.EditLocationHistory(p.scope, func(records map[string]mux.LocationRecord) bool {
		for key, expected := range p.locations {
			if !reflect.DeepEqual(records[key], expected) {
				applyErr = staleAXQLPlan()
				return false
			}
		}
		if applyErr = commit(); applyErr != nil {
			return false
		}
		file := axdir.StatePath("locations", "deleted", fmt.Sprintf("%x", sha256.Sum256([]byte(p.scope))), nonce+".json")
		if applyErr = axdir.WriteJSON(file, p.locations); applyErr != nil {
			return false
		}
		for key := range p.locations {
			delete(records, key)
		}
		return true
	})
	if err != nil {
		return err
	}
	return applyErr
}
