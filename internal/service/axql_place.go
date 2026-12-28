package service

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
)

const (
	axqlCreateAction = "create"
	axqlPlaceAction  = "place"

	placeKindResume           = "resume"
	placeKindResumeUnarchive  = "resume+unarchive"
	placeKindMove             = "move"
	placeKindMoveUnarchive    = "move+unarchive"
	placeKindPreferTarget     = "prefer_target"
	placeKindAlreadyPlaced    = "already_placed"
	placeKindAlreadyPreferred = "already_preferred"
)

type axqlLocalParent struct {
	muxName string
	loc     mux.Location
}

type axqlCreatePlan struct {
	cfg            config.Config
	mux            mux.Multiplexer
	inv            *mux.Inventory
	targetMux      string
	parent         mux.Location
	literalName    string
	targetScopeSig string
	instanceSeed   string
	scopeHash      string
	planHash       string
	snapshotAt     time.Time
}

type axqlPlacementItem struct {
	rec            axqlSessionRecord
	diskMeta       meta.Meta
	preferredRaw   string
	kind           string
	runID          string
	runPID         int
	pane           mux.Pane
	attachedTarget mux.Location
}

type axqlPlacePlan struct {
	snapData      *axqlCapturedSnapshot
	destMux       string
	destParent    mux.Location
	destScopeSig  string
	instanceSeed  string
	items         []axqlPlacementItem
	pins          []axqlPlacementPin
	pendingCount  int
	alreadyPlaced int
	willResume    int
	willUnarchive int
	willMove      int
	willPrefer    int
	planHash      string
	snapshotAt    time.Time
}

func isHTTPClientOrigin(ctx context.Context) bool {
	kind := broker.ClientOriginFrom(ctx).Kind
	return kind == "http" || kind == "web"
}

// sanitizeAXQLErrMsg removes raw local multiplexer socket/scope paths from
// error text so HTTP/CLI diagnostics never leak internal filesystem sockets.
func sanitizeAXQLErrMsg(err error, inv *mux.Inventory, extraInstances ...string) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	redact := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return
		}
		if _, after, ok := strings.Cut(raw, "::"); ok {
			raw = after
		}
		if _, after, ok := strings.Cut(raw, ":"); ok && filepath.IsAbs(after) {
			raw = after
		}
		if filepath.IsAbs(raw) {
			msg = strings.ReplaceAll(msg, raw, "<client-instance>")
		}
	}
	if inv != nil {
		redact(inv.Scope)
		for _, sc := range inv.MemberScopes() {
			redact(sc)
		}
	}
	for _, inst := range extraInstances {
		redact(inst)
	}
	return msg
}

func activeLocalMuxMembers(m mux.Multiplexer, cfg config.Config) []string {
	var out []string
	for _, name := range mux.ActiveMembers(m, cfg) {
		if name != "" && name != "none" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// verifiedOriginMux identifies the calling multiplexer ONLY from a live,
// verified pane and window observed in inv (never from unverified env vars).
func verifiedOriginMux(inv *mux.Inventory, backend string, active []string) string {
	if inv == nil || !inv.Origin.IsTarget() || inv.OriginPane == "" {
		return ""
	}
	owner := backend
	if backend == "composite" {
		locOwner, _, wrapped := mux.UnwrapLocation(inv.Origin)
		paneOwner, _, pWrapped := mux.UnwrapValue(inv.OriginPane)
		if !wrapped || !pWrapped || locOwner == "" || locOwner != paneOwner {
			return ""
		}
		owner = locOwner
	}
	if !slices.Contains(active, owner) {
		return ""
	}
	if rec, ok := inv.Windows[inv.Origin.Key()]; !ok || rec.Key() != inv.Origin.Key() {
		return ""
	}
	for _, p := range inv.Panes {
		if !p.Dead && p.ID == inv.OriginPane && p.Location.Key() == inv.Origin.Key() {
			return owner
		}
	}
	return ""
}

func liveLocalParents(inv *mux.Inventory, backend string) ([]axqlLocalParent, error) {
	if inv == nil {
		return nil, nil
	}
	byParent := make(map[string]axqlLocalParent)
	keys := make([]string, 0, len(inv.Windows))
	for k := range inv.Windows {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	for _, k := range keys {
		rec := inv.Windows[k]
		if rec.SessionID == "" {
			continue
		}
		muxName, _, wrapped := mux.UnwrapLocation(rec.Location)
		if !wrapped {
			if strings.HasPrefix(rec.Instance, "rex:") || strings.HasPrefix(rec.SessionID, "session:") {
				muxName = "rex"
			} else {
				muxName = backend
			}
		}
		pk := rec.ParentKey()
		parentLoc := mux.Location{Instance: rec.Instance, SessionID: rec.SessionID, Session: rec.Session}
		if existing, exists := byParent[pk]; exists {
			if existing.muxName != muxName || existing.loc.Session != parentLoc.Session {
				return nil, fmt.Errorf("inconsistent live parent Location metadata for %q; refresh before retrying", cmp.Or(parentLoc.Session, parentLoc.SessionID))
			}
			continue
		}
		byParent[pk] = axqlLocalParent{muxName: muxName, loc: parentLoc}
	}

	out := make([]axqlLocalParent, 0, len(byParent))
	for _, p := range byParent {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b axqlLocalParent) int {
		return cmp.Or(
			strings.Compare(a.muxName, b.muxName),
			strings.Compare(a.loc.Session, b.loc.Session),
			strings.Compare(a.loc.SessionID, b.loc.SessionID),
			strings.Compare(a.loc.Instance, b.loc.Instance),
		)
	})
	return out, nil
}

func memberScopeSignature(inv *mux.Inventory, backend, targetMux string) string {
	if inv == nil {
		return targetMux + ":"
	}
	if backend == "composite" {
		if members := inv.MemberScopes(); members != nil && members[targetMux] != "" {
			return "composite:" + targetMux + ":" + members[targetMux]
		}
		return "composite:" + targetMux + ":" + inv.ScopeSignature()
	}
	return cmp.Or(inv.ScopeSignature(), targetMux+":")
}

func memberRawInstance(inv *mux.Inventory, backend, targetMux string, parents []axqlLocalParent) string {
	for _, p := range parents {
		if p.muxName == targetMux && p.loc.Instance != "" {
			return p.loc.Instance
		}
	}
	return memberScopeSignature(inv, backend, targetMux)
}

func parentNounForMux(m mux.Multiplexer, cfg config.Config, targetMux string) string {
	return cmp.Or(strings.TrimSpace(mux.ControlsFor(m, cfg, targetMux).ParentName), "Location")
}

func decodeAndCheckAXQLConfirm(confirmRaw, queryHash string, now time.Time) (axqlConfirmPayload, error) {
	tok, err := decodeAXQLConfirm(confirmRaw)
	if err != nil {
		return axqlConfirmPayload{}, err
	}
	if subtle.ConstantTimeCompare([]byte(tok.QueryHash), []byte(queryHash)) != 1 {
		return axqlConfirmPayload{}, newAXQLError(
			AXQLErrStaleConfirm,
			ErrAXQLStaleConfirm,
			"confirmation token does not match query or host scope; re-run preview",
			nil, nil, nil,
		)
	}
	if now.UnixNano() >= tok.ExpiresAtNano {
		return axqlConfirmPayload{}, expiredAXQLConfirmation()
	}
	return tok, nil
}

func (s *Service) bumpAXQLWriteRevision() {
	s.snapshotRevision.Add(1)
	_ = axdir.WithLock(axqlConfirmLockPath(), func() error {
		bumpAXQLEpochLocked()
		return nil
	})
	s.invalidateSnapshots(false)
	s.NotifyRefresh()
}

func (s *Service) executeAXQLCreate(ctx context.Context, req AXQLRequest, q *axql.Query, caps Capabilities) (AXQLResponse, error) {
	if err := requireAXQLCapability(caps, ScopeLocationWrite, "CREATE LOCATION"); err != nil {
		return AXQLResponse{}, err
	}
	if strings.TrimSpace(req.Cursor) != "" {
		return AXQLResponse{}, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, "paging cursor is not valid for CREATE statements", nil, nil, nil)
	}
	if req.PageSize != 0 {
		return AXQLResponse{}, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, "page_size is not supported for CREATE statements", nil, nil, nil)
	}
	if req.Peer != "" {
		return AXQLResponse{}, newAXQLError(AXQLErrMutationRejected, ErrAXQLMutationRejected, "CREATE LOCATION only operates on the local host; choose Host: local", nil, []string{req.Peer}, nil)
	}

	rawSpec, ok := q.CreateLocationName()
	if !ok {
		return AXQLResponse{}, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, "invalid CREATE LOCATION statement", nil, nil, nil)
	}
	explicitMux, literalName, qualified, err := axql.ParseLocationSpec(rawSpec)
	if err != nil {
		return AXQLResponse{}, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, err.Error(), nil, nil, err)
	}

	now := axqlNow()
	queryHash := axqlQueryHash(req)
	confirmRaw := strings.TrimSpace(req.Confirm)
	if confirmRaw == "" {
		plan, err := s.planAXQLCreate(ctx, req, explicitMux, literalName, qualified, queryHash, now)
		if err != nil {
			return AXQLResponse{}, err
		}
		return buildAXQLCreatePreviewResponse(plan, queryHash, now)
	}

	tok, err := decodeAndCheckAXQLConfirm(confirmRaw, queryHash, now)
	if err != nil {
		return AXQLResponse{}, err
	}

	var plan *axqlCreatePlan
	err = axdir.WithLock(axqlConfirmLockPath(), func() error {
		rec, err := loadPendingAXQLConfirmLocked(tok, axqlNow())
		if err != nil {
			return err
		}
		if rec.Action != axqlCreateAction {
			return staleAXQLPlan()
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		recheckNow := axqlNow()
		if recheckNow.UnixNano() >= tok.ExpiresAtNano {
			return expiredAXQLConfirmation()
		}
		p, err := s.planAXQLCreate(ctx, req, explicitMux, literalName, qualified, queryHash, recheckNow)
		if err != nil {
			return err
		}
		if subtle.ConstantTimeCompare([]byte(p.scopeHash), []byte(tok.ScopeHash)) != 1 ||
			subtle.ConstantTimeCompare([]byte(p.planHash), []byte(tok.PlanHash)) != 1 ||
			p.targetMux != rec.DestinationMux ||
			p.parent.Instance != rec.DestinationInstance ||
			p.targetScopeSig != rec.DestinationScopeSig ||
			p.literalName != rec.DestinationName {
			return staleAXQLPlan()
		}
		if axqlNow().UnixNano() >= tok.ExpiresAtNano {
			return expiredAXQLConfirmation()
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := consumeAXQLConfirmLocked(rec); err != nil {
			return fmt.Errorf("record axql confirmation consumption: %w", err)
		}
		plan = p
		return nil
	})
	if err != nil {
		return AXQLResponse{}, err
	}

	rowKey := plan.targetMux + "::" + plan.literalName
	noun := parentNounForMux(plan.mux, plan.cfg, plan.targetMux)
	created, err := LocalLocations{Config: plan.cfg, Mux: plan.mux}.Create(plan.parent, plan.literalName)
	if err != nil {
		return AXQLResponse{}, newAXQLError(
			AXQLErrMutationRejected,
			ErrAXQLMutationRejected,
			fmt.Sprintf("failed to create local %s %q: %s", noun, plan.literalName, sanitizeAXQLErrMsg(err, plan.inv, plan.parent.Instance)),
			nil, []string{rowKey}, err,
		)
	}
	if created.SessionID == "" || created.Session != plan.literalName {
		return AXQLResponse{}, newAXQLError(
			AXQLErrMutationRejected,
			ErrAXQLMutationRejected,
			fmt.Sprintf("Client %q did not confirm created %s %q", plan.targetMux, noun, plan.literalName),
			nil, []string{rowKey}, nil,
		)
	}

	s.bumpAXQLWriteRevision()
	return buildAXQLCreateAppliedResponse(plan, created), nil
}

func (s *Service) planAXQLCreate(
	ctx context.Context,
	req AXQLRequest,
	explicitMux, literalName string,
	qualified bool,
	queryHash string,
	now time.Time,
) (*axqlCreatePlan, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return nil, err
	}
	cfg.AXQL = clampAXQLConfig(cfg.AXQL, req.boundsOverride)
	if m == nil || !m.Active() {
		return nil, newAXQLError(AXQLErrMutationRejected, ErrAXQLMutationRejected, "CREATE LOCATION requires an active local Client", nil, nil, ErrNoMux)
	}
	inspector, ok := m.(mux.Inspector)
	if !ok {
		return nil, newAXQLError(AXQLErrMutationRejected, ErrAXQLMutationRejected, "active local Client does not support inventory inspection", nil, nil, nil)
	}
	inv, err := mux.InventoryWith(inspector, cfg, nil)
	if err != nil {
		return nil, newAXQLError(AXQLErrMutationRejected, ErrAXQLMutationRejected, fmt.Sprintf("cannot inspect active local Client inventory: %s", sanitizeAXQLErrMsg(err, &inv)), nil, nil, err)
	}

	backend := mux.BackendName(m, cfg)
	active := activeLocalMuxMembers(m, cfg)
	if len(active) == 0 {
		return nil, newAXQLError(AXQLErrMutationRejected, ErrAXQLMutationRejected, "CREATE LOCATION requires an active local Client", nil, nil, ErrNoMux)
	}

	var targetMux string
	var parent mux.Location
	if qualified {
		if !slices.Contains(active, explicitMux) {
			return nil, newAXQLError(AXQLErrMutationRejected, ErrAXQLMutationRejected,
				fmt.Sprintf("Client %q is not active locally (active Clients: %s)", explicitMux, strings.Join(active, ", ")),
				nil, []string{explicitMux + "::" + literalName}, nil)
		}
		targetMux = explicitMux
		if backend == "composite" {
			parent = mux.Location{Instance: explicitMux + "::"}
		}
	} else if backend != "composite" {
		targetMux = backend
	} else if len(active) == 1 {
		targetMux = active[0]
		parent = mux.Location{Instance: targetMux + "::"}
	} else {
		if req.AllowCallerMux && req.ClientScope == "" && !isHTTPClientOrigin(ctx) {
			if originMux := verifiedOriginMux(&inv, backend, active); originMux != "" {
				targetMux = originMux
				parent = mux.Location{Instance: originMux + "::"}
			}
		}
		if targetMux == "" {
			return nil, newAXQLError(AXQLErrMutationRejected, ErrAXQLMutationRejected,
				fmt.Sprintf("multiple active local Clients (%s) and no clear caller; specify the Client type, e.g. CREATE LOCATION '%s::%s'",
					strings.Join(active, ", "), active[0], literalName),
				nil, []string{literalName}, nil)
		}
	}

	if backend == "composite" {
		if scopes := inv.MemberScopes(); len(scopes) > 0 && scopes[targetMux] == "" {
			return nil, newAXQLError(AXQLErrMutationRejected, ErrAXQLMutationRejected,
				fmt.Sprintf("Client %q inventory is unavailable; cannot verify duplicate names safely", targetMux),
				nil, []string{targetMux + "::" + literalName}, nil)
		}
	}
	parent, err = validateLocalDestination(cfg, m, parent)
	if err != nil {
		return nil, newAXQLError(AXQLErrMutationRejected, ErrAXQLMutationRejected, sanitizeAXQLErrMsg(err, &inv), nil, []string{literalName}, err)
	}
	if err := mux.CanCreateLocation(m, cfg, parent, literalName); err != nil {
		return nil, newAXQLError(AXQLErrMutationRejected, ErrAXQLMutationRejected,
			fmt.Sprintf("cannot create %q in %s: %s", literalName, targetMux, sanitizeAXQLErrMsg(err, &inv)),
			nil, []string{targetMux + "::" + literalName}, err)
	}

	parents, err := liveLocalParents(&inv, backend)
	if err != nil {
		return nil, newAXQLError(AXQLErrMutationRejected, ErrAXQLMutationRejected, err.Error(), nil, []string{literalName}, err)
	}
	noun := parentNounForMux(m, cfg, targetMux)
	for _, existing := range parents {
		if existing.muxName == targetMux && existing.loc.Session == literalName {
			return nil, newAXQLError(AXQLErrMutationRejected, ErrAXQLMutationRejected,
				fmt.Sprintf("live local %s %q already exists in %s (%s); refusing to create a duplicate", noun, literalName, targetMux, existing.loc.SessionID),
				nil, []string{targetMux + "::" + literalName}, nil)
		}
	}

	targetScopeSig := memberScopeSignature(&inv, backend, targetMux)
	instanceSeed := memberRawInstance(&inv, backend, targetMux, parents)
	scopeHash := computeAXQLScopeHash(s.localOnly || req.LocalOnly, cfg, s.axqlPeerHosts(cfg, req), nil)

	h := sha256.New()
	h.Write([]byte("ax-axql-create-location-plan-v1\x00"))
	writeHashStr(h, axql.EntityLocations)
	writeHashStr(h, axqlCreateAction)
	writeHashStr(h, queryHash)
	writeHashStr(h, scopeHash)
	writeHashStr(h, targetMux)
	writeHashStr(h, parent.Instance)
	writeHashStr(h, targetScopeSig)
	writeHashStr(h, literalName)

	return &axqlCreatePlan{
		cfg: cfg, mux: m, inv: &inv, targetMux: targetMux, parent: parent, literalName: literalName,
		targetScopeSig: targetScopeSig, instanceSeed: instanceSeed, scopeHash: scopeHash,
		planHash: hex.EncodeToString(h.Sum(nil)), snapshotAt: now,
	}, nil
}

func buildAXQLCreatePreviewResponse(plan *axqlCreatePlan, queryHash string, now time.Time) (AXQLResponse, error) {
	token, expiresAt, err := mintAXQLConfirmRecord(axqlConfirmRecord{
		Action: axqlCreateAction, QueryHash: queryHash, ScopeHash: plan.scopeHash, PlanHash: plan.planHash,
		DestinationMux: plan.targetMux, DestinationInstance: plan.parent.Instance,
		DestinationName: plan.literalName, DestinationScopeSig: plan.targetScopeSig,
	}, now)
	if err != nil {
		return AXQLResponse{}, err
	}
	opaqueInst := AXQLLocationInstance("", plan.instanceSeed)
	noun := parentNounForMux(plan.mux, plan.cfg, plan.targetMux)
	return AXQLResponse{
		Kind: string(axql.StmtCreate), Entity: axql.EntityLocations,
		Columns:     []string{"name", "action", "mux", "instance", "parent_id"},
		ColumnTypes: []string{string(axql.TypeString), string(axql.TypeString), string(axql.TypeString), string(axql.TypeString), string(axql.TypeString)},
		Rows:        [][]any{{plan.literalName, axqlCreateAction, plan.targetMux, opaqueInst, nil}},
		Keys:        []string{plan.targetMux + "::" + plan.literalName},
		Total:       1, Action: axqlCreateAction,
		Destination: plan.literalName, DestinationMux: plan.targetMux, DestinationInstance: opaqueInst,
		RequiresConfirm: true, Confirm: token, ExpiresAt: expiresAt, SnapshotAt: plan.snapshotAt,
		Preview: fmt.Sprintf("Preview: create live local %s %q (Client: %s). Re-run with confirm token to apply.", noun, plan.literalName, plan.targetMux),
	}, nil
}

func buildAXQLCreateAppliedResponse(plan *axqlCreatePlan, created mux.Location) AXQLResponse {
	opaqueInst := AXQLLocationInstance("", plan.instanceSeed)
	noun := parentNounForMux(plan.mux, plan.cfg, plan.targetMux)
	return AXQLResponse{
		Kind: string(axql.StmtCreate), Entity: axql.EntityLocations,
		Columns:     []string{"name", "action", "mux", "instance", "parent_id"},
		ColumnTypes: []string{string(axql.TypeString), string(axql.TypeString), string(axql.TypeString), string(axql.TypeString), string(axql.TypeString)},
		Rows:        [][]any{{created.Session, "created", plan.targetMux, opaqueInst, created.SessionID}},
		Keys:        []string{plan.targetMux + "::" + plan.literalName},
		Total:       1, Action: axqlCreateAction, Applied: 1,
		Destination: created.Session, DestinationMux: plan.targetMux, DestinationInstance: opaqueInst, DestinationParentID: created.SessionID,
		SnapshotAt: plan.snapshotAt,
		Preview:    fmt.Sprintf("Created live local %s %q (Client: %s, parent_id=%s).", noun, created.Session, plan.targetMux, created.SessionID),
	}
}

func (s *Service) executeAXQLPlace(ctx context.Context, req AXQLRequest, q *axql.Query, destSpec string) (AXQLResponse, error) {
	if req.Peer != "" {
		return AXQLResponse{}, newAXQLError(AXQLErrMutationRejected, ErrAXQLMutationRejected, "UPDATE sessions SET location only operates on local sessions; choose Host: local", nil, []string{req.Peer}, nil)
	}
	if lim, hasLim := q.Limit(); hasLim {
		if lim > config.MaxAllowedAXQLPlacementRows {
			return AXQLResponse{}, newAXQLError(AXQLErrLimitExceeded, ErrAXQLLimitExceeded, fmt.Sprintf("UPDATE sessions SET location LIMIT %d exceeds maximum of %d", lim, config.MaxAllowedAXQLPlacementRows), nil, nil, nil)
		}
		cfg, cfgErr := s.loadCfg()
		if cfgErr != nil {
			return AXQLResponse{}, cfgErr
		}
		cfg.AXQL = clampAXQLConfig(cfg.AXQL, req.boundsOverride)
		if maxPlace := cfg.AXQL.EffectiveMaxPlacementRows(); lim > maxPlace {
			return AXQLResponse{}, newAXQLError(AXQLErrLimitExceeded, ErrAXQLLimitExceeded, fmt.Sprintf("UPDATE sessions SET location LIMIT %d exceeds maximum of %d", lim, maxPlace), nil, nil, nil)
		}
	}
	explicitMux, literalName, qualified, err := axql.ParseLocationSpec(destSpec)
	if err != nil {
		return AXQLResponse{}, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, err.Error(), nil, nil, err)
	}

	now := axqlNow()
	queryHash := axqlQueryHash(req)
	confirmRaw := strings.TrimSpace(req.Confirm)
	if confirmRaw == "" {
		plan, err := s.planAXQLPlace(ctx, req, q, explicitMux, literalName, qualified, queryHash, now, nil)
		if err != nil {
			return AXQLResponse{}, err
		}
		return buildAXQLPlacePreviewResponse(plan, queryHash, now)
	}

	tok, err := decodeAndCheckAXQLConfirm(confirmRaw, queryHash, now)
	if err != nil {
		return AXQLResponse{}, err
	}

	// Reject replays and warm peers before taking confirm.lock so we never hold
	// local confirmation locks across peer network waits.
	if !req.LocalOnly && !s.localOnly {
		if err := axdir.WithLock(axqlConfirmLockPath(), func() error {
			rec, err := loadPendingAXQLConfirmLocked(tok, axqlNow())
			if err != nil {
				return err
			}
			if rec.Action != axqlPlaceAction {
				return staleAXQLPlan()
			}
			return nil
		}); err != nil {
			return AXQLResponse{}, err
		}
		if cfg, cfgErr := s.loadCfg(); cfgErr == nil {
			if err := s.warmAXQLPeers(ctx, s.axqlPeerHosts(cfg, req)); err != nil {
				return AXQLResponse{}, err
			}
		}
	}

	var plan *axqlPlacePlan
	err = axdir.WithLock(axqlConfirmLockPath(), func() error {
		rec, err := loadPendingAXQLConfirmLocked(tok, axqlNow())
		if err != nil {
			return err
		}
		if rec.Action != axqlPlaceAction {
			return staleAXQLPlan()
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		recheckNow := axqlNow()
		if recheckNow.UnixNano() >= tok.ExpiresAtNano {
			return expiredAXQLConfirmation()
		}
		p, err := s.planAXQLPlace(ctx, req, q, explicitMux, literalName, qualified, queryHash, recheckNow, rec.PeerNodes)
		if err != nil {
			return err
		}
		if subtle.ConstantTimeCompare([]byte(p.snapData.scopeHash), []byte(tok.ScopeHash)) != 1 ||
			subtle.ConstantTimeCompare([]byte(p.planHash), []byte(tok.PlanHash)) != 1 ||
			p.destMux != rec.DestinationMux ||
			p.destParent.Instance != rec.DestinationInstance ||
			p.destParent.SessionID != rec.DestinationParentID ||
			p.destParent.Session != rec.DestinationName ||
			p.destScopeSig != rec.DestinationScopeSig ||
			!slices.Equal(p.pins, rec.OrderedTargets) {
			return staleAXQLPlan()
		}
		if axqlNow().UnixNano() >= tok.ExpiresAtNano {
			return expiredAXQLConfirmation()
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := consumeAXQLConfirmLocked(rec); err != nil {
			return fmt.Errorf("record axql confirmation consumption: %w", err)
		}
		plan = p
		return nil
	})
	if err != nil {
		return AXQLResponse{}, err
	}

	placedTargets := make([]mux.Location, len(plan.items))
	applied := 0
	var (
		failedKeys    []string
		failedReasons []string
		firstErr      error
	)
	for i, item := range plan.items {
		if item.kind == placeKindAlreadyPlaced || item.kind == placeKindAlreadyPreferred {
			placedTargets[i] = cmp.Or(item.attachedTarget, item.pane.Location)
			continue
		}
		var (
			placed mux.Location
			perr   error
		)
		if perr = ctx.Err(); perr == nil {
			placed, perr = s.placeAXQLSession(ctx, plan.snapData.cfg, plan.snapData.mux, item, plan.snapData.allSessions, plan.destMux, plan.destParent)
		}
		if perr != nil {
			if safeAXQLKey(item.rec.id) {
				failedKeys = append(failedKeys, item.rec.id)
			}
			failedReasons = append(failedReasons, fmt.Sprintf("%s (%s)", item.rec.id, sanitizeAXQLErrMsg(perr, plan.snapData.inv, plan.destParent.Instance)))
			if firstErr == nil {
				firstErr = perr
			}
			continue
		}
		placedTargets[i] = placed
		applied++
	}

	if applied > 0 {
		s.bumpAXQLWriteRevision()
	}
	if len(failedKeys) > 0 {
		summary := strings.Join(failedReasons[:min(len(failedReasons), 5)], "; ")
		if len(failedReasons) > 5 {
			summary += fmt.Sprintf("; and %d more", len(failedReasons)-5)
		}
		return AXQLResponse{}, &AXQLError{
			Category:   AXQLErrPartial,
			HTTPStatus: http.StatusConflict,
			Message:    fmt.Sprintf("placed %d of %d session(s) in %q; %d failed (%s)", applied, plan.pendingCount, plan.destParent.Session, len(failedKeys), summary),
			Applied:    applied,
			Failed:     failedKeys,
			sentinel:   ErrAXQLPartial,
			cause:      firstErr,
		}
	}
	return buildAXQLPlaceAppliedResponse(plan, placedTargets, applied), nil
}

func (s *Service) planAXQLPlace(
	ctx context.Context,
	req AXQLRequest,
	q *axql.Query,
	explicitMux, literalName string,
	qualified bool,
	queryHash string,
	now time.Time,
	expectedPeerNodes map[string]string,
) (*axqlPlacePlan, error) {
	snapData, err := s.captureAXQLSnapshot(ctx, req, axql.EntitySessions, now, true, nil)
	if err != nil {
		return nil, err
	}
	if expectedPeerNodes != nil {
		for name, previous := range expectedPeerNodes {
			if current, online := snapData.peerNodes[name]; online && current != previous {
				return nil, newAXQLError(AXQLErrStaleConfirm, ErrAXQLStaleConfirm, "peer identity changed; re-run preview", nil, nil, nil)
			}
		}
		snapData.peerNodes = expectedPeerNodes
		snapData.scopeHash = computeAXQLScopeHash(s.localOnly || req.LocalOnly, snapData.cfg, s.axqlPeerHosts(snapData.cfg, req), expectedPeerNodes)
	}
	if snapData.mux == nil || !snapData.muxActive {
		return nil, newAXQLError(AXQLErrMutationRejected, ErrAXQLMutationRejected, "UPDATE sessions SET location requires an active local Client", nil, nil, ErrNoMux)
	}
	if snapData.inv == nil || snapData.invErr != nil {
		return nil, newAXQLError(AXQLErrMutationRejected, ErrAXQLMutationRejected,
			fmt.Sprintf("cannot verify destination Location or session state while Client inventory is unavailable: %s", sanitizeAXQLErrMsg(snapData.invErr, snapData.inv)),
			nil, nil, snapData.invErr)
	}

	backend := mux.BackendName(snapData.mux, snapData.cfg)
	destMux, destParent, destScopeSig, instanceSeed, err := resolveAXQLPlaceDestination(snapData.cfg, snapData.mux, snapData.inv, backend, explicitMux, literalName, qualified)
	if err != nil {
		return nil, err
	}

	res, err := axql.Run(ctx, snapData.axqlSnap, q, axql.RunOptions{Now: now})
	if err != nil {
		return nil, wrapEngineAXQLError(err)
	}
	if res.Update == nil {
		return nil, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, "axql update did not produce an update preview", nil, nil, nil)
	}
	targets := res.Update.Targets
	maxPlace := snapData.cfg.AXQL.EffectiveMaxPlacementRows()
	if len(targets) > maxPlace {
		return nil, newAXQLError(AXQLErrLimitExceeded, ErrAXQLLimitExceeded,
			fmt.Sprintf("UPDATE sessions SET location matched %d sessions, exceeding maximum of %d; narrow the WHERE clause or lower LIMIT", len(targets), maxPlace),
			nil, nil, nil)
	}

	liveEntries := live.Snapshot()
	items := make([]axqlPlacementItem, 0, len(targets))
	seenIdx := make(map[int]bool, len(targets))
	seenID := make(map[string]bool, len(targets))
	var rejectedKeys, rejectReasons []string
	addReject := func(key, reason string) {
		key = cmp.Or(key, "<unknown>")
		rejectedKeys = append(rejectedKeys, key)
		rejectReasons = append(rejectReasons, fmt.Sprintf("%s (%s)", key, reason))
	}

	for _, t := range targets {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if t.SourceIndex < 0 || t.SourceIndex >= len(snapData.sessions) {
			addReject(t.SourceKey, "unknown session identity")
			continue
		}
		if seenIdx[t.SourceIndex] {
			addReject(t.SourceKey, "duplicate target identity")
			continue
		}
		seenIdx[t.SourceIndex] = true

		rec := snapData.sessions[t.SourceIndex]
		if !rec.matchesUpdateTarget(t, req.writeHost) {
			addReject(t.SourceKey, "session identity mismatch")
			continue
		}
		if seenID[rec.id] {
			addReject(rec.key, "duplicate session ID in batch")
			continue
		}
		seenID[rec.id] = true

		item, reason := s.classifyAXQLPlacementTarget(ctx, rec, snapData, liveEntries, destMux, destParent)
		if reason != "" {
			addReject(rec.key, reason)
			continue
		}
		item.diskMeta = meta.Load(rec.id)
		item.preferredRaw, _ = meta.PreferredTarget(rec.id, "")
		items = append(items, item)
	}

	if len(rejectedKeys) > 0 {
		slices.Sort(rejectedKeys)
		slices.Sort(rejectReasons)
		summary := strings.Join(rejectReasons[:min(len(rejectReasons), 5)], "; ")
		if len(rejectReasons) > 5 {
			summary += fmt.Sprintf("; and %d more", len(rejectReasons)-5)
		}
		return nil, newAXQLError(AXQLErrMutationRejected, ErrAXQLMutationRejected,
			fmt.Sprintf("cannot place matched session(s) in %q: %s (no sessions were modified)", destParent.Session, summary),
			nil, rejectedKeys, nil)
	}

	pins := make([]axqlPlacementPin, len(items))
	var pending, already, willResume, willUnarchive, willMove, willPrefer int
	for i, item := range items {
		pins[i] = axqlPlacementPin{
			ID: item.rec.id, Kind: item.kind, RunID: item.runID, RunPID: item.runPID,
			PaneID: item.pane.ID, PanePID: item.pane.PID, PaneLocationKey: item.pane.Location.Key(),
			AttachedTargetKey: item.attachedTarget.Key(), Archived: item.rec.sess.Archived,
		}
		switch item.kind {
		case placeKindAlreadyPlaced, placeKindAlreadyPreferred:
			already++
		case placeKindResume:
			pending++
			willResume++
		case placeKindResumeUnarchive:
			pending++
			willResume++
			willUnarchive++
		case placeKindMove:
			pending++
			willMove++
		case placeKindMoveUnarchive:
			pending++
			willMove++
			willUnarchive++
		case placeKindPreferTarget:
			pending++
			willPrefer++
		}
	}

	return &axqlPlacePlan{
		snapData: snapData, destMux: destMux, destParent: destParent,
		destScopeSig: destScopeSig, instanceSeed: instanceSeed,
		items: items, pins: pins, pendingCount: pending, alreadyPlaced: already,
		willResume: willResume, willUnarchive: willUnarchive, willMove: willMove, willPrefer: willPrefer,
		planHash:   computeAXQLPlacePlanHash(queryHash, snapData, destMux, destParent, destScopeSig, items),
		snapshotAt: now,
	}, nil
}

func resolveAXQLPlaceDestination(
	cfg config.Config,
	m mux.Multiplexer,
	inv *mux.Inventory,
	backend, explicitMux, literalName string,
	qualified bool,
) (destMux string, destParent mux.Location, destScopeSig, instanceSeed string, err error) {
	parents, err := liveLocalParents(inv, backend)
	if err != nil {
		return "", mux.Location{}, "", "", newAXQLError(AXQLErrMutationRejected, ErrAXQLMutationRejected, err.Error(), nil, []string{literalName}, err)
	}
	if qualified {
		active := activeLocalMuxMembers(m, cfg)
		if !slices.Contains(active, explicitMux) {
			return "", mux.Location{}, "", "", newAXQLError(AXQLErrMutationRejected, ErrAXQLMutationRejected,
				fmt.Sprintf("Client %q is not active locally (active Clients: %s)", explicitMux, strings.Join(active, ", ")),
				nil, []string{explicitMux + "::" + literalName}, nil)
		}
	}

	var matches []axqlLocalParent
	for _, p := range parents {
		if p.loc.Session == literalName && (!qualified || p.muxName == explicitMux) {
			matches = append(matches, p)
		}
	}
	if len(matches) == 0 {
		msg := fmt.Sprintf("no live local parent Location named %q; create it first with CREATE LOCATION '%s'", literalName, literalName)
		rejKey := literalName
		if qualified {
			rejKey = explicitMux + "::" + literalName
			msg = fmt.Sprintf("no live local %s parent Location named %q; create it first with CREATE LOCATION '%s::%s'", explicitMux, literalName, explicitMux, literalName)
		}
		return "", mux.Location{}, "", "", newAXQLError(AXQLErrMutationRejected, ErrAXQLMutationRejected, msg, nil, []string{rejKey}, nil)
	}
	if len(matches) > 1 {
		var descs, muxes []string
		for _, match := range matches {
			descs = append(descs, fmt.Sprintf("%s (%s)", match.muxName, match.loc.SessionID))
			if !slices.Contains(muxes, match.muxName) {
				muxes = append(muxes, match.muxName)
			}
		}
		if !qualified && len(muxes) > 1 {
			return "", mux.Location{}, "", "", newAXQLError(AXQLErrMutationRejected, ErrAXQLMutationRejected,
				fmt.Sprintf("multiple live local parent Locations named %q (%s); specify the Client type, e.g. SET location = '%s::%s'",
					literalName, strings.Join(descs, ", "), muxes[0], literalName),
				nil, []string{literalName}, nil)
		}
		return "", mux.Location{}, "", "", newAXQLError(AXQLErrMutationRejected, ErrAXQLMutationRejected,
			fmt.Sprintf("multiple live local parent Locations named %q (%s); disambiguate duplicate names before placing via AXQL",
				literalName, strings.Join(descs, ", ")),
			nil, []string{literalName}, nil)
	}

	chosen := matches[0]
	validated, err := validateLocalDestination(cfg, m, chosen.loc)
	if err != nil {
		return "", mux.Location{}, "", "", newAXQLError(AXQLErrMutationRejected, ErrAXQLMutationRejected, sanitizeAXQLErrMsg(err, inv), nil, []string{literalName}, err)
	}
	if _, err := checkedLocation(inv, validated); err != nil {
		return "", mux.Location{}, "", "", newAXQLError(AXQLErrMutationRejected, ErrAXQLMutationRejected, sanitizeAXQLErrMsg(err, inv), nil, []string{literalName}, err)
	}
	sig := memberScopeSignature(inv, backend, chosen.muxName)
	return chosen.muxName, validated, sig, cmp.Or(validated.Instance, sig), nil
}

func (s *Service) classifyAXQLPlacementTarget(
	ctx context.Context,
	rec axqlSessionRecord,
	snapData *axqlCapturedSnapshot,
	liveEntries map[string]live.Entry,
	destMux string,
	destParent mux.Location,
) (axqlPlacementItem, string) {
	if reason := rejectAXQLLocalSavedBase(rec); reason != "" {
		return axqlPlacementItem{}, reason
	}

	inv, cfg := snapData.inv, snapData.cfg

	// Live managed sessions can only prefer an already-attached concrete Target in destParent.
	if rec.sess.Managed || rec.sess.ManagedRun != nil || rec.sess.ManagedRunID != "" || snapData.supervised[rec.id] {
		info, managed, err := selectedOwner(rec.sess)
		if err != nil || !managed || info.RunID == "" || info.PID <= 1 {
			return axqlPlacementItem{}, "managed session owner changed or unavailable"
		}
		var attached []mux.Location
		seenLoc := make(map[string]bool)
		for loc := range inv.ManagedMoveTargets(&info) {
			if !loc.IsTarget() || loc.Instance != destParent.Instance || loc.SessionID != destParent.SessionID || loc.ParentKey() != destParent.ParentKey() {
				continue
			}
			if k := loc.Key(); !seenLoc[k] {
				seenLoc[k] = true
				attached = append(attached, loc)
			}
		}
		if len(attached) == 0 {
			return axqlPlacementItem{}, fmt.Sprintf("managed session has no attached concrete Location in %q; run 'ax attach %s' there first (AXQL never moves managed clients)", destParent.Session, rec.id)
		}
		if len(attached) > 1 {
			paths := make([]string, len(attached))
			for i, l := range attached {
				paths[i] = l.DisplayPath()
			}
			slices.Sort(paths)
			return axqlPlacementItem{}, fmt.Sprintf("managed session has multiple attached concrete Locations in %q (%s); cannot choose preferred Location unambiguously", destParent.Session, strings.Join(paths, ", "))
		}
		kind := placeKindPreferTarget
		if rec.view.PreferredLocationKey == attached[0].Key() {
			kind = placeKindAlreadyPreferred
		}
		return axqlPlacementItem{rec: rec, kind: kind, runID: info.RunID, runPID: info.PID, attachedTarget: attached[0]}, ""
	}

	// Detect live unmanaged sessions from runtime projection, live registry, or mux panes.
	hasLive := rec.live || rec.runtime.State == state.Live || rec.view.State == state.Live
	if e, ok := liveEntries[rec.id]; ok && live.Running(e) {
		hasLive = true
	}
	if _, ok := inv.LiveSessions[rec.id]; ok {
		hasLive = true
	}
	if !hasLive {
		for _, p := range inv.Panes {
			if !p.Dead && (p.SessionID == rec.id || p.Tag == rec.id) {
				hasLive = true
				break
			}
		}
	}

	if hasLive {
		if live.LaunchPendingOrRunning(rec.id) {
			return axqlPlacementItem{}, "session has active launch"
		}
		if !axqlClaimAvailable("permission-restarts", rec.id) {
			return axqlPlacementItem{}, "pending or unverifiable permission restart"
		}
		if err := uniqueEditPane(inv, rec.key); err != nil {
			return axqlPlacementItem{}, sanitizeAXQLErrMsg(err, inv)
		}
		names := cfg.HarnessNames()
		pane, err := movablePane(cfg, rec.sess, names, inv, snapData.locators[rec.key])
		if err != nil {
			return axqlPlacementItem{}, sanitizeAXQLErrMsg(err, inv)
		}
		if pane.ID == "" {
			return axqlPlacementItem{}, "live session has no verified movable Client pane"
		}
		if pane.Managed || isManagedClient(pane) {
			return axqlPlacementItem{}, "managed client cannot be moved directly"
		}
		if !confirmedEditPane(cfg, rec.sess, pane, names) {
			return axqlPlacementItem{}, "live pane is not verified for moving"
		}
		if pane.Location.Instance != destParent.Instance {
			return axqlPlacementItem{}, fmt.Sprintf("cannot move live pane across Clients or instances into %s", destMux)
		}
		sameTargetPanes := 0
		for _, p := range inv.Panes {
			if !p.Dead && p.Location.Key() == pane.Location.Key() {
				sameTargetPanes++
			}
		}
		if pane.Location.IsTarget() && pane.Location.ParentKey() == destParent.ParentKey() && sameTargetPanes == 1 && !rec.sess.Archived {
			return axqlPlacementItem{rec: rec, kind: placeKindAlreadyPlaced, pane: pane}, ""
		}
		if err := mux.CanPlaceAgent(snapData.mux, cfg, destParent); err != nil {
			return axqlPlacementItem{}, sanitizeAXQLErrMsg(err, inv)
		}
		kind := placeKindMove
		if rec.sess.Archived {
			kind = placeKindMoveUnarchive
		}
		return axqlPlacementItem{rec: rec, kind: kind, pane: pane}, ""
	}

	// Stopped saved local session: preflight resume cleanly without launching anything.
	if err := mux.CanPlaceAgent(snapData.mux, cfg, destParent); err != nil {
		return axqlPlacementItem{}, sanitizeAXQLErrMsg(err, inv)
	}
	if reason := rejectAXQLStoppedWriter(rec, cfg, false); reason != "" {
		return axqlPlacementItem{}, reason
	}
	if err := inv.UnverifiedSessionError(rec.id, rec.sess.Harness, cfg.Harnesses); err != nil {
		return axqlPlacementItem{}, sanitizeAXQLErrMsg(err, inv)
	}
	h, ok := lookupHarness(cfg.Harnesses, rec.sess.Harness)
	if !ok {
		return axqlPlacementItem{}, fmt.Sprintf("unknown harness %q", rec.sess.Harness)
	}
	if err := checkResumeSource(h, rec.sess); err != nil {
		return axqlPlacementItem{}, sanitizeAXQLErrMsg(err, inv)
	}
	if rec.sess.Dir != "" && !config.DirExists(rec.sess.Dir) {
		return axqlPlacementItem{}, fmt.Sprintf("working directory does not exist: %s", rec.sess.Dir)
	}
	if err := checkResumeObservation(ctx, snapData.mux, inv, snapData.allSessions, rec.sess, s.ompViewFn); err != nil {
		return axqlPlacementItem{}, sanitizeAXQLErrMsg(err, inv)
	}
	if err := live.CheckIdle(rec.id); err != nil {
		return axqlPlacementItem{}, "session is live in another terminal"
	}
	if _, err := harness.PlanResume(cfg, h, rec.sess, harness.ResumePlanOptions{}); err != nil {
		return axqlPlacementItem{}, fmt.Sprintf("cannot plan resume: %s", sanitizeAXQLErrMsg(err, inv))
	}

	kind := placeKindResume
	if rec.sess.Archived {
		kind = placeKindResumeUnarchive
	}
	return axqlPlacementItem{rec: rec, kind: kind}, ""
}

func (s *Service) placeAXQLSession(
	ctx context.Context,
	cfg config.Config,
	m mux.Multiplexer,
	item axqlPlacementItem,
	allSessions []session.Session,
	destMux string,
	destParent mux.Location,
) (mux.Location, error) {
	row := item.rec.sess
	key := session.Key(row)
	unlock := s.lockSession(key)
	defer unlock()
	if err := ctx.Err(); err != nil {
		return mux.Location{}, err
	}

	if item.kind == placeKindPreferTarget {
		info, managed, err := selectedOwner(row)
		if err != nil || !managed || info.RunID != item.runID || info.PID != item.runPID {
			return mux.Location{}, ErrManagedChanged
		}
		inspector, ok := m.(mux.Inspector)
		if !ok {
			return mux.Location{}, errors.New("Client inventory unavailable")
		}
		inv, err := inspector.Inventory()
		if err != nil {
			return mux.Location{}, err
		}
		if _, err := checkedLocation(&inv, destParent); err != nil {
			return mux.Location{}, fmt.Errorf("destination Location %q changed: %w", destParent.Session, err)
		}
		if _, err := checkedLocation(&inv, item.attachedTarget); err != nil {
			return mux.Location{}, fmt.Errorf("attached Location changed: %w", err)
		}
		placed, err := mux.MoveManaged(ctx, m, cfg, info, "", item.attachedTarget)
		if err != nil {
			return mux.Location{}, err
		}
		if placed.Key() != item.attachedTarget.Key() {
			return mux.Location{}, errors.New("preferred Location changed during placement")
		}
		return placed, nil
	}

	// Hold cross-process resume lock across final precheck, native placement,
	// post-placement resurrection verification, and archive clear.
	var placed mux.Location
	err := WithResumeLock(row.ID, func() error {
		curMeta := meta.Load(row.ID)
		if curMeta.Archived != item.diskMeta.Archived || curMeta.ArchiveOwner != item.diskMeta.ArchiveOwner || !curMeta.ArchiveEdit.Equal(item.diskMeta.ArchiveEdit) {
			return errors.New("session metadata changed before placement")
		}

		names := cfg.HarnessNames()
		_, locators, inv, err := adopt.Discover(m, allSessions, names)
		if err != nil {
			return err
		}
		if inv == nil {
			return errors.New("Client inventory unavailable")
		}
		if _, err := checkedLocation(inv, destParent); err != nil {
			return fmt.Errorf("destination Location %q changed: %w", destParent.Session, err)
		}
		if _, _, err := selectedOwner(row); err != nil {
			return err
		}

		req := mux.AgentPlacement{
			Agent:   key,
			Harness: row.Harness,
			Title:   placementWindowTitle(row, mux.BackendName(m, cfg), false),
			Dir:     row.Dir,
		}

		var (
			res          resumeCommand
			confirmRoute bool
		)
		switch item.kind {
		case placeKindMove, placeKindMoveUnarchive:
			if err := uniqueEditPane(inv, key); err != nil {
				return err
			}
			pane, err := movablePane(cfg, row, names, inv, locators[key])
			if err != nil {
				return err
			}
			if pane.ID == "" || pane.ID != item.pane.ID || pane.PID != item.pane.PID || pane.Location.Instance != destParent.Instance {
				return errors.New("live source pane changed before move")
			}
			if pane.Managed || isManagedClient(pane) {
				return ErrManagedChanged
			}
			if !confirmedEditPane(cfg, row, pane, names) {
				return errors.New("live pane identity could not be verified before move")
			}
			req.Pane, req.NativePID, req.Endpoint, req.RequireEndpoint = pane.ID, pane.PID, pane.Endpoint, pane.Endpoint != ""
			req.VerifyScreen = codexPlacementVerifier(cfg, row, pane, key)

		case placeKindResume, placeKindResumeUnarchive:
			if row.File != "" {
				if st, statErr := os.Stat(row.File); statErr != nil || !st.Mode().IsRegular() {
					return fmt.Errorf("saved session history is no longer available")
				}
			}
			if row.Database != "" {
				if st, statErr := os.Stat(row.Database); statErr != nil || !st.Mode().IsRegular() {
					return fmt.Errorf("saved session database is no longer available")
				}
			}
			if live.LaunchPendingOrRunning(row.ID) {
				return fmt.Errorf("%w: session %q already has an active launch", ErrInvalidInput, key)
			}
			if err := live.CheckIdle(row.ID); err != nil {
				return fmt.Errorf("%w: session %q is live in another terminal", ErrInvalidInput, key)
			}
			if err := inv.UnverifiedSessionError(row.ID, row.Harness, cfg.Harnesses); err != nil {
				return err
			}
			pane, err := movablePane(cfg, row, names, inv, locators[key])
			if err != nil {
				return err
			}
			if pane.ID != "" || locators[key] != "" || s.wasRecentlyOpened(key) {
				return fmt.Errorf("%w: session %q became live before resume", ErrInvalidInput, key)
			}
			if err := checkResumeObservation(ctx, m, inv, allSessions, row, s.ompViewFn); err != nil {
				return err
			}
			h, ok := lookupHarness(cfg.Harnesses, row.Harness)
			if !ok {
				return fmt.Errorf("unknown harness %q", row.Harness)
			}
			if err := checkResumeSource(h, row); err != nil {
				return err
			}
			if err := harness.CheckAttachBusy(h, row); err != nil {
				return fmt.Errorf("%w: session %q has an active harness writer", ErrInvalidInput, key)
			}
			if row.Dir != "" && !config.DirExists(row.Dir) {
				return fmt.Errorf("directory does not exist: %s", row.Dir)
			}
			res, err = planResumeCommand(ctx, cfg, h, row, "", false, "", false)
			if err != nil {
				return err
			}
			req.Command, req.Dir, req.LaunchKey = res.command, res.dir, res.key
			req.VerifyScreen = codexPlacementVerifier(cfg, row, mux.Pane{}, key)
			confirmRoute = res.trackRoute && (routedMuxBackend(m, cfg, destParent.Instance) || slices.Contains([]string{"tmux", "tern", "rex"}, destMux))
			if res.key != "" {
				cancel, err := broker.ExpectLaunch(row.ID, res.key)
				if err != nil {
					return err
				}
				defer cancel()
			}

		default:
			return fmt.Errorf("unsupported placement kind %q", item.kind)
		}

		loc, placedPane, handled, err := placeWithPane(m, destParent, req)
		if err != nil {
			return err
		}
		if !handled {
			return errors.New("active Client does not support placing sessions")
		}
		if !loc.IsTarget() || loc.ParentKey() != destParent.ParentKey() || (destParent.Session != "" && loc.Session != destParent.Session) {
			return fmt.Errorf("Client did not confirm a concrete child Location in %q", destParent.Session)
		}

		// Postcheck actual harness resurrection, identity, and destination before
		// marking success or clearing archive state (Pi/OMP can exit immediately).
		if item.kind == placeKindResume || item.kind == placeKindResumeUnarchive {
			if confirmRoute {
				vp, _, err := waitForRoutedLaunchOwner(ctx, m, row.ID, placedPane, res.key, res.key != "")
				if err != nil {
					return err
				}
				if !vp.Location.IsTarget() || vp.Location.ParentKey() != destParent.ParentKey() || vp.Location.Key() != loc.Key() ||
					(destParent.Session != "" && vp.Location.Session != destParent.Session) {
					return fmt.Errorf("resumed Session %q was not verified inside %q", row.ID, destParent.Session)
				}
				loc = vp.Location
			} else if res.key != "" {
				if err := waitForManagedPlacedPane(ctx, m, destParent, loc, placedPane, row.ID, res.key); err != nil {
					return err
				}
			} else if err := verifyPlacedLiveTarget(m, destParent, loc, placedPane, row.ID, nil); err != nil {
				return err
			}
			s.markRecentlyOpened(key)
		} else if err := verifyPlacedLiveTarget(m, destParent, loc, cmp.Or(placedPane, item.pane.ID), row.ID, nil); err != nil {
			return err
		}

		if row.Archived {
			if err := meta.SetArchived(row.ID, false, row.ArchiveOwner); err != nil {
				return fmt.Errorf("placed in %s, but failed to unarchive metadata: %w", loc.DisplayPath(), err)
			}
		}
		placed = loc
		return nil
	})
	return placed, err
}

func waitForManagedPlacedPane(ctx context.Context, m mux.Multiplexer, destParent, placed mux.Location, paneID, sessionID, launchKey string) error {
	timedOut, err := pollUntil(ctx, 4*time.Second, 60*time.Millisecond, func(context.Context) (bool, error) {
		cur, ok := broker.Lookup(sessionID)
		if !ok {
			return false, nil
		}
		if cur.ID != sessionID || cur.LaunchID != sessionID || cur.RunID == "" || cur.PID <= 1 || cur.LaunchKey != launchKey || !cur.InitialLaunch {
			return false, ErrRunChanged
		}
		if len(cur.Clients) == 0 {
			return false, nil
		}
		if err := verifyPlacedLiveTarget(m, destParent, placed, paneID, sessionID, &cur); err != nil {
			return false, nil
		}
		// Recheck supervisor stability after verifying live inventory.
		after, ok := broker.Lookup(sessionID)
		if !ok || after.RunID != cur.RunID || after.PID != cur.PID || after.LaunchKey != launchKey || !after.InitialLaunch {
			return false, ErrRunChanged
		}
		return true, nil
	})
	if timedOut {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("managed Session %q did not confirm a live viewer in %s", sessionID, placed.DisplayPath())
	}
	return err
}

func verifyPlacedLiveTarget(m mux.Multiplexer, destParent, placed mux.Location, paneID, sessionID string, managed *broker.Info) error {
	inspector, ok := m.(mux.Inspector)
	if !ok {
		return nil
	}
	inv, err := inspector.Inventory()
	if err != nil {
		return err
	}
	if _, err := checkedLocation(&inv, destParent); err != nil {
		return fmt.Errorf("destination Location %q changed after placement", destParent.Session)
	}
	if _, err := checkedLocation(&inv, placed); err != nil {
		return fmt.Errorf("placed Location in %q is no longer live", destParent.Session)
	}
	if paneID != "" || managed != nil {
		found := false
		for _, p := range inv.Panes {
			if p.Dead || p.Location.Key() != placed.Key() {
				continue
			}
			if paneID != "" && stripCompositePrefix(p.ID) != stripCompositePrefix(paneID) {
				continue
			}
			if managed != nil && (!p.Managed || !slices.Contains(managed.Clients, p.PID) || (p.SessionID != "" && p.SessionID != sessionID)) {
				continue
			}
			found = true
			break
		}
		if !found {
			return fmt.Errorf("placed pane for %q did not stay live in %s", sessionID, placed.DisplayPath())
		}
	}
	return nil
}

func computeAXQLPlacePlanHash(
	queryHash string,
	snapData *axqlCapturedSnapshot,
	destMux string,
	destParent mux.Location,
	destScopeSig string,
	items []axqlPlacementItem,
) string {
	h := sha256.New()
	h.Write([]byte("ax-axql-place-plan-v1\x00"))
	writeHashStr(h, axql.EntitySessions)
	writeHashStr(h, axqlPlaceAction)
	writeHashStr(h, queryHash)
	writeHashStr(h, snapData.scopeHash)
	writeHashU64(h, snapData.serviceRev)
	writeHashU64(h, snapData.axqlEpoch)
	writeHashStr(h, destMux)
	writeHashStr(h, destParent.Instance)
	writeHashStr(h, destParent.SessionID)
	writeHashStr(h, destParent.Session)
	writeHashStr(h, destScopeSig)
	writeHashU64(h, uint64(len(items)))

	for _, item := range items {
		rec := item.rec
		writeHashStr(h, rec.key)
		writeHashStr(h, rec.id)
		writeHashStr(h, item.kind)
		writeHashStr(h, rec.sess.Harness)
		writeHashStr(h, rec.status)
		writeHashStr(h, rec.runtime.State)
		if rec.sess.Archived {
			h.Write([]byte{'A'})
		} else {
			h.Write([]byte{'U'})
		}
		writeHashU64(h, uint64(rec.sess.ArchivedAt.UTC().UnixNano()))
		writeHashStr(h, rec.sess.ArchiveOwner)
		writeHashU64(h, uint64(rec.sess.Created.UTC().UnixNano()))
		writeHashU64(h, uint64(rec.updatedAt.UTC().UnixNano()))
		writeHashStr(h, rec.sess.Dir)
		writeHashStr(h, rec.sess.File)
		writeHashStr(h, rec.sess.Database)
		writeHashStr(h, rec.sess.Name)
		writeHashStr(h, rec.sess.Title)
		writeHashStr(h, item.runID)
		writeHashU64(h, uint64(item.runPID))
		writeHashStr(h, item.pane.ID)
		writeHashU64(h, uint64(item.pane.PID))
		writeHashStr(h, item.pane.Cmd)
		writeHashStr(h, item.pane.Tag)
		writeHashStr(h, item.pane.Location.Key())
		writeHashStr(h, item.attachedTarget.Instance)
		writeHashStr(h, item.attachedTarget.SessionID)
		writeHashStr(h, item.attachedTarget.WindowID)
		writeHashStr(h, item.attachedTarget.Window)

		m := item.diskMeta
		if m.Archived {
			h.Write([]byte{'M'})
		} else {
			h.Write([]byte{'N'})
		}
		writeHashU64(h, uint64(m.ArchivedAt.UTC().UnixNano()))
		writeHashU64(h, uint64(m.ArchiveEdit.UTC().UnixNano()))
		writeHashU64(h, uint64(m.Updated.UTC().UnixNano()))
		writeHashStr(h, m.ArchiveOwner)
		writeHashStr(h, item.preferredRaw)
		writeHashStr(h, rec.view.PreferredLocationKey)
		writeHashStr(h, m.Name)
		writeHashStr(h, m.Group)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func placeActionLabel(kind string, applied bool) string {
	if !applied {
		return kind
	}
	switch kind {
	case placeKindResume:
		return "resumed"
	case placeKindResumeUnarchive:
		return "resumed+unarchived"
	case placeKindMove:
		return "moved"
	case placeKindMoveUnarchive:
		return "moved+unarchived"
	case placeKindPreferTarget:
		return "preferred_target"
	default:
		return kind
	}
}

func placePreviewTable(plan *axqlPlacePlan, placedTargets []mux.Location, applied bool) ([]string, []string, [][]any, []string) {
	cols := []string{"id", "status", "action", "harness", "description", "created_timestamp", "location", "destination"}
	colTypes := []string{
		string(axql.TypeString), string(axql.TypeString), string(axql.TypeString), string(axql.TypeString),
		string(axql.TypeString), string(axql.TypeTimestamp), string(axql.TypeString), string(axql.TypeString),
	}
	rows := make([][]any, len(plan.items))
	keys := make([]string, len(plan.items))
	for i, item := range plan.items {
		rec := item.rec
		st := rec.status
		if applied && (item.kind == placeKindResume || item.kind == placeKindResumeUnarchive || item.kind == placeKindMoveUnarchive) {
			st = "live"
		}
		var desc, harnessName, created, target any
		if d := strings.TrimSpace(cmp.Or(rec.sess.Name, rec.sess.Title)); d != "" {
			desc = d
		}
		if rec.sess.Harness != "" {
			harnessName = rec.sess.Harness
		}
		if !rec.sess.Created.IsZero() {
			created = rec.sess.Created.UTC()
		}
		if applied && i < len(placedTargets) && placedTargets[i].IsTarget() {
			target = placedTargets[i].DisplayPath()
		} else if item.attachedTarget.IsTarget() {
			target = item.attachedTarget.DisplayPath()
		} else if cur := cmp.Or(rec.meta.LocationPath, rec.view.LocationPath, rec.view.Locator); cur != "" {
			target = cur
		}
		destLabel := plan.destParent.Session
		if item.attachedTarget.IsTarget() {
			destLabel = item.attachedTarget.DisplayPath()
		}
		rows[i] = []any{rec.id, st, placeActionLabel(item.kind, applied), harnessName, desc, created, target, destLabel}
		keys[i] = rec.key
	}
	return cols, colTypes, rows, keys
}

func formatPlaceDetails(plan *axqlPlacePlan, applied bool) string {
	var parts []string
	if plan.willResume > 0 {
		if applied {
			parts = append(parts, fmt.Sprintf("%d resumed in individual child Locations", plan.willResume))
		} else {
			parts = append(parts, fmt.Sprintf("%d stopped will be resumed in individual child Locations", plan.willResume))
		}
	}
	if plan.willUnarchive > 0 {
		if applied {
			parts = append(parts, fmt.Sprintf("%d unarchived", plan.willUnarchive))
		} else {
			parts = append(parts, fmt.Sprintf("%d archived will be unarchived", plan.willUnarchive))
		}
	}
	if plan.willMove > 0 {
		if applied {
			parts = append(parts, fmt.Sprintf("%d live moved", plan.willMove))
		} else {
			parts = append(parts, fmt.Sprintf("%d live will be moved to individual child Locations", plan.willMove))
		}
	}
	if plan.willPrefer > 0 {
		if applied {
			parts = append(parts, fmt.Sprintf("%d managed preferred existing attached Locations", plan.willPrefer))
		} else {
			parts = append(parts, fmt.Sprintf("%d managed will prefer existing attached concrete Locations without moving clients", plan.willPrefer))
		}
	}
	if plan.alreadyPlaced > 0 {
		parts = append(parts, fmt.Sprintf("%d already placed", plan.alreadyPlaced))
	}
	return strings.Join(parts, "; ")
}

func buildAXQLPlacePreviewResponse(plan *axqlPlacePlan, queryHash string, now time.Time) (AXQLResponse, error) {
	cols, colTypes, rows, keys := placePreviewTable(plan, nil, false)
	opaqueInst := AXQLLocationInstance("", plan.instanceSeed)
	noun := parentNounForMux(plan.snapData.mux, plan.snapData.cfg, plan.destMux)
	resp := AXQLResponse{
		Kind: string(axql.StmtUpdate), Entity: axql.EntitySessions,
		Columns: cols, ColumnTypes: colTypes, Rows: rows, Total: len(plan.items),
		Action: axqlPlaceAction, Destination: plan.destParent.Session, DestinationMux: plan.destMux,
		DestinationInstance: opaqueInst, DestinationParentID: plan.destParent.SessionID,
		AlreadyPlaced: plan.alreadyPlaced, WillResume: plan.willResume, WillUnarchive: plan.willUnarchive,
		WillMove: plan.willMove, WillPrefer: plan.willPrefer, SnapshotAt: plan.snapshotAt,
	}
	if len(keys) > 0 {
		resp.Keys = keys
	}
	if plan.pendingCount == 0 {
		if len(plan.items) == 0 {
			resp.Preview = fmt.Sprintf("Preview: no matching sessions to place in %s %q.", noun, plan.destParent.Session)
		} else {
			resp.Preview = fmt.Sprintf("Preview: no changes needed; all %d matching local session(s) are already placed in %s %q.", plan.alreadyPlaced, noun, plan.destParent.Session)
		}
		return resp, nil
	}

	token, expiresAt, err := mintAXQLConfirmRecord(axqlConfirmRecord{
		Action: axqlPlaceAction, QueryHash: queryHash, ScopeHash: plan.snapData.scopeHash, PlanHash: plan.planHash,
		OrderedTargets: plan.pins, DestinationMux: plan.destMux, DestinationInstance: plan.destParent.Instance,
		DestinationParentID: plan.destParent.SessionID, DestinationName: plan.destParent.Session,
		DestinationScopeSig: plan.destScopeSig, PeerNodes: plan.snapData.peerNodes,
	}, now)
	if err != nil {
		return AXQLResponse{}, err
	}
	resp.RequiresConfirm = true
	resp.Confirm = token
	resp.ExpiresAt = expiresAt

	preserveNote := ""
	if plan.willResume > 0 {
		preserveNote = "; session IDs and history preserved; nothing launched on preview"
	}
	resp.Preview = fmt.Sprintf(
		"Preview: place %d local session(s) in %s %q (Client: %s, parent_id=%s; %s%s). Re-run with confirm token to apply.",
		plan.pendingCount, noun, plan.destParent.Session, plan.destMux, plan.destParent.SessionID, formatPlaceDetails(plan, false), preserveNote,
	)
	return resp, nil
}

func buildAXQLPlaceAppliedResponse(plan *axqlPlacePlan, placedTargets []mux.Location, applied int) AXQLResponse {
	cols, colTypes, rows, keys := placePreviewTable(plan, placedTargets, true)
	opaqueInst := AXQLLocationInstance("", plan.instanceSeed)
	noun := parentNounForMux(plan.snapData.mux, plan.snapData.cfg, plan.destMux)
	resp := AXQLResponse{
		Kind: string(axql.StmtUpdate), Entity: axql.EntitySessions,
		Columns: cols, ColumnTypes: colTypes, Rows: rows, Total: len(plan.items),
		Action: axqlPlaceAction, Destination: plan.destParent.Session, DestinationMux: plan.destMux,
		DestinationInstance: opaqueInst, DestinationParentID: plan.destParent.SessionID,
		Applied: applied, AlreadyPlaced: plan.alreadyPlaced, WillResume: plan.willResume,
		WillUnarchive: plan.willUnarchive, WillMove: plan.willMove, WillPrefer: plan.willPrefer,
		SnapshotAt: plan.snapshotAt,
		Preview: fmt.Sprintf(
			"Placed %d local session(s) in %s %q (Client: %s, parent_id=%s; %s).",
			applied, noun, plan.destParent.Session, plan.destMux, plan.destParent.SessionID, formatPlaceDetails(plan, true),
		),
	}
	if len(keys) > 0 {
		resp.Keys = keys
	}
	return resp
}
