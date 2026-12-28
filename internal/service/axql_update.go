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
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/state"
)

const axqlArchiveAction = "archive"

type axqlUpdatePlan struct {
	snapData        *axqlCapturedSnapshot
	desiredStatus   string
	matched         []axqlSessionRecord
	toArchive       []string
	alreadyArchived int
	diskMeta        map[string]meta.Meta
	planHash        string
	snapshotAt      time.Time
}

func (s *Service) executeAXQLUpdate(ctx context.Context, req AXQLRequest, q *axql.Query, caps Capabilities) (AXQLResponse, error) {
	assigns := q.Assignments()
	isPlace := q.Entity() == axql.EntitySessions && len(assigns) == 1 && assigns[0].Field == axql.SessionFieldLocation
	isMeta := isAXQLMetadataUpdate(q)

	// Pre-scan per-action capability enforcement.
	if isPlace {
		if err := requireAXQLCapability(caps, ScopeSessionLifecycle, "UPDATE sessions SET location"); err != nil {
			return AXQLResponse{}, err
		}
	} else {
		if err := requireAXQLCapability(caps, ScopeMetadataWrite, "UPDATE"); err != nil {
			return AXQLResponse{}, err
		}
	}
	if strings.TrimSpace(req.Cursor) != "" {
		return AXQLResponse{}, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, "paging cursor is not valid for UPDATE statements", nil, nil, nil)
	}
	if req.PageSize != 0 {
		return AXQLResponse{}, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, "page_size is not supported for UPDATE statements", nil, nil, nil)
	}
	if isPlace {
		destSpec, ok := assigns[0].Value.(string)
		if !ok {
			return AXQLResponse{}, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, "UPDATE sessions location must be a non-empty string", nil, nil, nil)
		}
		return s.executeAXQLPlace(ctx, req, q, destSpec)
	}
	if isMeta {
		return s.executeAXQLMetadata(ctx, req, q)
	}
	desiredStatus, err := validateAXQLUpdatePlan(q)
	if err != nil {
		return AXQLResponse{}, err
	}

	now := axqlNow()
	queryHash := axqlQueryHash(req)
	confirmRaw := strings.TrimSpace(req.Confirm)

	// Non-destructive preview path (no confirmation token supplied).
	if confirmRaw == "" {
		plan, err := s.planAXQLUpdate(ctx, req, q, desiredStatus, queryHash, now, nil)
		if err != nil {
			return AXQLResponse{}, err
		}
		return buildAXQLUpdatePreviewResponse(plan, queryHash, now)
	}

	// Pre-scan confirmation token structure, HMAC, query binding, and TTL checks.
	tok, err := decodeAndCheckAXQLConfirm(confirmRaw, queryHash, now)
	if err != nil {
		return AXQLResponse{}, err
	}

	// Reject replays before dialing peers. The record is checked again after
	// peer warming, under the lock held until the last local write.
	if !req.LocalOnly && !s.localOnly {
		if err := axdir.WithLock(axqlConfirmLockPath(), func() error {
			_, err := loadPendingAXQLConfirmLocked(tok, axqlNow())
			return err
		}); err != nil {
			return AXQLResponse{}, err
		}
	}

	confirm := &axqlConfirmation{token: tok}
	defer confirm.release()
	plan, err := s.planAXQLUpdate(ctx, req, q, desiredStatus, queryHash, now, confirm)
	if err != nil {
		return AXQLResponse{}, err
	}
	if subtle.ConstantTimeCompare([]byte(plan.snapData.scopeHash), []byte(tok.ScopeHash)) != 1 ||
		subtle.ConstantTimeCompare([]byte(plan.planHash), []byte(tok.PlanHash)) != 1 ||
		!slices.Equal(plan.toArchive, confirm.record.TargetIDs) {
		return AXQLResponse{}, staleAXQLPlan()
	}

	failed, err := meta.ArchiveBatch(ctx, plan.toArchive, plan.diskMeta, func() error {
		// Consumption commits the batch. No cancellation or TTL checks after
		// this point: attempt every write and report actual per-row failures.
		if axqlNow().UnixNano() >= tok.ExpiresAtNano {
			return expiredAXQLConfirmation()
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := consumeAXQLConfirmLocked(confirm.record); err != nil {
			return fmt.Errorf("record axql confirmation consumption: %w", err)
		}
		return nil
	})
	if errors.Is(err, meta.ErrChanged) {
		return AXQLResponse{}, staleAXQLPlan()
	}
	if err != nil {
		return AXQLResponse{}, err
	}
	applied := len(plan.toArchive) - len(failed)
	if applied > 0 {
		s.snapshotRevision.Add(1)
		bumpAXQLEpochLocked()
		s.NotifyRefresh()
	}
	if len(failed) > 0 {
		failedKeys := make([]string, 0, len(failed))
		var firstErr error
		for _, id := range plan.toArchive {
			if ferr := failed[id]; ferr != nil {
				if safeAXQLKey(id) {
					failedKeys = append(failedKeys, id)
				}
				if firstErr == nil {
					firstErr = ferr
				}
			}
		}
		msg := fmt.Sprintf("archived %d of %d session(s); %d failed", applied, len(plan.toArchive), len(failed))
		if len(failedKeys) > 0 {
			msg += " (" + strings.Join(failedKeys, ", ") + ")"
		}
		return AXQLResponse{}, &AXQLError{
			Category:   AXQLErrPartial,
			HTTPStatus: http.StatusConflict,
			Message:    msg,
			Applied:    applied,
			Failed:     failedKeys,
			sentinel:   ErrAXQLPartial,
			cause:      firstErr,
		}
	}
	return buildAXQLUpdateAppliedResponse(plan, applied), nil
}

func expiredAXQLConfirmation() error {
	return newAXQLError(AXQLErrStaleConfirm, ErrAXQLStaleConfirm, "confirmation token has expired; re-run preview", nil, nil, nil)
}

func staleAXQLPlan() error {
	return newAXQLError(AXQLErrStaleConfirm, ErrAXQLStaleConfirm, "sessions or service revision changed since preview; re-run preview to confirm", nil, nil, nil)
}

type axqlConfirmation struct {
	action  string
	token   axqlConfirmPayload
	record  axqlConfirmRecord
	now     time.Time
	unlocks []func()
}

func (c *axqlConfirmation) release() {
	for i := len(c.unlocks) - 1; i >= 0; i-- {
		c.unlocks[i]()
	}
	c.unlocks = nil
}

func rejectAXQLClaim(id string, err error) error {
	return newAXQLError(AXQLErrMutationRejected, ErrAXQLMutationRejected,
		"cannot establish exclusive Session ownership; refresh and try again", nil, []string{id}, err)
}

// Lock order: confirmation ledger, then Service mutex, resume file and live
// claim per sorted local ID. File claims never wait on a competing owner.
// Restart guards follow projection, then metadata locks in the same ID order.
func (c *axqlConfirmation) lock(ctx context.Context, s *Service, maxUpdateRows int) error {
	ledger, err := axdir.AcquireLock(axqlConfirmLockPath(), true)
	if err != nil {
		return err
	}
	c.unlocks = append(c.unlocks, func() { ledger.Close() })
	c.record, err = loadPendingAXQLConfirmLocked(c.token, axqlNow())
	if err != nil {
		return err
	}
	wantAction := cmp.Or(c.action, axqlArchiveAction)
	if wantAction == axqlArchiveAction {
		if c.record.Action != "" && c.record.Action != axqlArchiveAction {
			return staleAXQLPlan()
		}
	} else if c.record.Action != wantAction {
		return staleAXQLPlan()
	}
	ids := c.record.TargetIDs
	if maxUpdateRows <= 0 {
		maxUpdateRows = MaxAXQLUpdateRows
	}
	if len(ids) == 0 || len(ids) > maxUpdateRows {
		return staleAXQLPlan()
	}
	for i, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		if wantAction == axqlDeleteLocations {
			if !isOpaqueAXQLKey(id, "loc:", 32) || i > 0 && ids[i-1] >= id {
				return staleAXQLPlan()
			}
			continue
		}
		if axdir.ValidateSessionID(id) != nil || (i > 0 && ids[i-1] >= id) {
			return staleAXQLPlan()
		}
		c.unlocks = append(c.unlocks, s.lockSession(id))
		if wantAction == axqlArchiveAction || wantAction == axqlDeleteSessions {
			resume, err := axdir.AcquireLock(resumeLockPath(id), false)
			if err != nil {
				return rejectAXQLClaim(id, err)
			}
			c.unlocks = append(c.unlocks, func() { resume.Close() })
			release, err := live.Claim(id)
			if err != nil {
				return rejectAXQLClaim(id, err)
			}
			c.unlocks = append(c.unlocks, release)
		}
	}
	c.now = axqlNow()
	if c.now.UnixNano() >= c.token.ExpiresAtNano {
		return expiredAXQLConfirmation()
	}
	return ctx.Err()
}

func validateAXQLUpdatePlan(q *axql.Query) (string, error) {
	if q.Entity() != axql.EntitySessions {
		return "", newAXQLError(
			AXQLErrInvalid,
			ErrAXQLInvalid,
			fmt.Sprintf("entity %q is read-only; only sessions supports UPDATE", q.Entity()),
			nil, nil, nil,
		)
	}
	assigns := q.Assignments()
	if len(assigns) != 1 || assigns[0].Field != axql.SessionFieldStatus {
		return "", newAXQLError(
			AXQLErrInvalid,
			ErrAXQLInvalid,
			"UPDATE sessions only supports SET status = 'archived' or SET status = 'closed'",
			nil, nil, nil,
		)
	}
	desired, ok := assigns[0].Value.(string)
	if !ok || (desired != axql.StatusArchived && desired != axql.StatusClosed) {
		return "", newAXQLError(
			AXQLErrInvalid,
			ErrAXQLInvalid,
			"UPDATE sessions status must be 'archived' or 'closed'",
			nil, nil, nil,
		)
	}
	return desired, nil
}

func (s *Service) planAXQLUpdate(
	ctx context.Context,
	req AXQLRequest,
	q *axql.Query,
	desiredStatus string,
	queryHash string,
	now time.Time,
	confirm *axqlConfirmation,
) (*axqlUpdatePlan, error) {
	// Capture only the sessions entity (no location history scan or write).
	snapData, err := s.captureAXQLSnapshot(ctx, req, axql.EntitySessions, now, true, confirm)
	if err != nil {
		return nil, err
	}
	if confirm != nil {
		now = confirm.now
		// Taking these before projection would show our own locks as
		// pending permission changes in the query's runtime fields.
		for _, id := range confirm.record.TargetIDs {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			release, err := live.ClaimPermissionRestart(id)
			if err != nil {
				return nil, rejectAXQLClaim(id, err)
			}
			confirm.unlocks = append(confirm.unlocks, release)
		}
	}
	res, err := axql.Run(ctx, snapData.axqlSnap, q, axql.RunOptions{Now: now})
	if err != nil {
		return nil, wrapEngineAXQLError(err)
	}
	if res.Update == nil {
		return nil, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, "axql update did not produce an update preview", nil, nil, nil)
	}
	targets := res.Update.Targets
	maxUpdate := snapData.cfg.AXQL.EffectiveMaxUpdateRows()
	if len(targets) > maxUpdate {
		return nil, newAXQLError(
			AXQLErrLimitExceeded,
			ErrAXQLLimitExceeded,
			fmt.Sprintf("UPDATE matched %d sessions, exceeding maximum of %d; narrow the WHERE clause", len(targets), maxUpdate),
			nil, nil, nil,
		)
	}

	// If an active mux failed inventory inspection, we cannot prove stopped status.
	if len(targets) > 0 && snapData.muxActive && snapData.invErr != nil {
		return nil, newAXQLError(
			AXQLErrMutationRejected,
			ErrAXQLMutationRejected,
			fmt.Sprintf("cannot verify whether matched sessions are stopped while Client inventory is unavailable: %v", snapData.invErr),
			nil, nil, snapData.invErr,
		)
	}

	// Snapshot live registrations once for this validation pass.
	liveEntries := live.Snapshot()

	matched := make([]axqlSessionRecord, 0, len(targets))
	seenIdx := make(map[int]bool, len(targets))
	var rejectedKeys []string
	var rejectReasons []string

	addReject := func(key, reason string) {
		if key == "" {
			key = "<unknown>"
		}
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
		claimed := false
		if confirm != nil {
			_, claimed = slices.BinarySearch(confirm.record.TargetIDs, rec.id)
		}
		if reason := rejectAXQLUpdateTarget(rec, snapData, liveEntries, claimed); reason != "" {
			addReject(rec.key, reason)
			continue
		}
		matched = append(matched, rec)
	}

	if len(rejectedKeys) > 0 {
		slices.Sort(rejectedKeys)
		slices.Sort(rejectReasons)
		summary := strings.Join(rejectReasons[:min(len(rejectReasons), 5)], "; ")
		if len(rejectReasons) > 5 {
			summary += fmt.Sprintf("; and %d more", len(rejectReasons)-5)
		}
		return nil, newAXQLError(
			AXQLErrMutationRejected,
			ErrAXQLMutationRejected,
			fmt.Sprintf("cannot archive matched session(s): %s (AXQL UPDATE only archives stopped local saved sessions and never stops harnesses, closes panes, or mutates remote/native sessions)", summary),
			nil,
			rejectedKeys,
			nil,
		)
	}

	// Deterministic row order by canonical key for stable fingerprint and preview.
	slices.SortFunc(matched, func(a, b axqlSessionRecord) int {
		return strings.Compare(a.key, b.key)
	})

	// Read on-disk metadata once per matched row and reuse for classification + plan hash.
	diskMetaByID := make(map[string]meta.Meta, len(matched))
	toArchive := make([]string, 0, len(matched))
	alreadyArchived := 0
	for _, rec := range matched {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		diskMeta := meta.Load(rec.id)
		diskMetaByID[rec.id] = diskMeta
		if rec.sess.Archived || (diskMeta.Archived && (diskMeta.ArchiveOwner == "" || diskMeta.ArchiveOwner == rec.sess.ArchiveOwner)) {
			alreadyArchived++
		} else {
			toArchive = append(toArchive, rec.id)
		}
	}

	planHash := computeAXQLUpdatePlanHash(queryHash, desiredStatus, snapData, matched, diskMetaByID)
	return &axqlUpdatePlan{
		snapData:        snapData,
		desiredStatus:   desiredStatus,
		matched:         matched,
		toArchive:       toArchive,
		alreadyArchived: alreadyArchived,
		diskMeta:        diskMetaByID,
		planHash:        planHash,
		snapshotAt:      now,
	}, nil
}

func (rec *axqlSessionRecord) matchesUpdateTarget(t axql.UpdateTarget, writeHost string) bool {
	return rec.key == axql.SessionReference(rec.sess.Host, rec.id) &&
		t.SourceKey == t.SessionID && t.SourceKey == axql.SessionReference(writeHost, rec.key)
}

// rejectAXQLLocalSavedBase enforces common local saved-session identity rules
// shared by archive UPDATE and placement UPDATE.
func rejectAXQLLocalSavedBase(rec axqlSessionRecord) string {
	if rec.sess.Host != "" || strings.Contains(rec.key, "/") {
		return "remote session cannot be mutated"
	}
	if rec.sess.NonAgent || adopt.IsNonAgentID(rec.id) {
		return "non-agent pane is not an agent Session"
	}
	if rec.nativePane || rec.preSave || rec.sess.LivePane != "" || adopt.IsNativeID(rec.id) || rec.sess.ObservedOnly {
		return "native or observed-only session cannot be mutated via AXQL"
	}
	if rec.id == "" || strings.HasPrefix(rec.id, "-") || !noControlChars(rec.id) || localKey(rec.id) != nil || axdir.ValidateSessionID(rec.id) != nil {
		return "unknown or invalid local session ID"
	}
	if rec.ambiguous || rec.sess.AmbiguousHistory {
		return "ambiguous session identity"
	}
	return ""
}

// rejectAXQLStoppedWriter checks active-writer guards shared by archive and
// stopped-session placement without creating lock files on preview.
func rejectAXQLStoppedWriter(rec axqlSessionRecord, cfg config.Config, claimed bool) string {
	if live.LaunchPendingOrRunning(rec.id) {
		return "session has active launch"
	}
	if !claimed {
		if !axqlClaimAvailable("permission-restarts", rec.id) {
			return "pending or unverifiable permission restart"
		}
		if !axqlClaimAvailable("claims", rec.id) {
			return "active or unverifiable Session claim"
		}
	}
	h, ok := lookupHarness(cfg.Harnesses, rec.sess.Harness)
	if !ok {
		h = config.Harness{Name: rec.sess.Harness, Format: cmp.Or(rec.sess.Format, rec.sess.Harness)}
	}
	if err := harness.CheckAttachBusy(h, rec.sess); err != nil {
		return "session has an active harness writer"
	}
	return ""
}

func rejectAXQLUpdateTarget(rec axqlSessionRecord, snapData *axqlCapturedSnapshot, liveEntries map[string]live.Entry, claimed bool) string {
	if reason := rejectAXQLLocalSavedBase(rec); reason != "" {
		return reason
	}
	// Live session checks (runtime projection, managed supervisor, live entries, mux panes).
	if rec.live || rec.runtime.State == state.Live || rec.view.State == state.Live {
		return "session is live"
	}
	if rec.sess.Managed || rec.sess.ManagedRun != nil || rec.sess.ManagedRunID != "" {
		return "managed session has active owner metadata"
	}
	if snapData.supervised[rec.id] {
		return "session has live managed supervisor"
	}
	if e, ok := liveEntries[rec.id]; ok && live.Running(e) {
		return "session has live harness process"
	}
	if snapData.inv != nil {
		if _, ok := snapData.inv.LiveSessions[rec.id]; ok {
			return "session is live in a Client"
		}
		for _, p := range snapData.inv.Panes {
			if p.Dead {
				continue
			}
			if p.SessionID == rec.id || p.Tag == rec.id {
				return "session has a live Client pane"
			}
		}
	}
	return rejectAXQLStoppedWriter(rec, snapData.cfg, claimed)
}

// Preview must not create lock files. Only an absent file or a successful
// exclusive probe is evidence of availability.
func axqlClaimAvailable(dir, id string) bool {
	f, err := os.OpenFile(filepath.Join(axdir.StatePath(dir), id), os.O_RDWR, 0)
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	defer f.Close()
	return axdir.Lock(f, false) == nil
}

func computeAXQLUpdatePlanHash(queryHash, desiredStatus string, snapData *axqlCapturedSnapshot, matched []axqlSessionRecord, diskMetaByID map[string]meta.Meta) string {
	h := sha256.New()
	h.Write([]byte("ax-axql-update-plan-v2\x00"))
	writeHashStr(h, axql.EntitySessions)
	writeHashStr(h, axqlArchiveAction)
	writeHashStr(h, desiredStatus)
	writeHashStr(h, queryHash)
	writeHashStr(h, snapData.scopeHash)
	writeHashU64(h, snapData.serviceRev)
	writeHashU64(h, snapData.axqlEpoch)
	writeHashU64(h, uint64(len(matched)))

	for _, rec := range matched {
		writeHashStr(h, rec.key)
		writeHashStr(h, rec.id)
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
		writeHashU64(h, uint64(rec.updatedAt.UTC().UnixNano()))
		writeHashStr(h, rec.sess.Name)
		writeHashStr(h, rec.sess.Title)
		writeHashStr(h, rec.sess.File)
		writeHashStr(h, rec.sess.Database)

		m := diskMetaByID[rec.id]
		if m.Archived {
			h.Write([]byte{'M'})
		} else {
			h.Write([]byte{'N'})
		}
		writeHashU64(h, uint64(m.ArchivedAt.UTC().UnixNano()))
		writeHashU64(h, uint64(m.ArchiveEdit.UTC().UnixNano()))
		writeHashU64(h, uint64(m.Updated.UTC().UnixNano()))
		writeHashStr(h, m.ArchiveOwner)
		writeHashStr(h, m.Name)
		writeHashStr(h, m.Group)
		writeHashStr(h, m.Mode)
		writeHashStr(h, m.Effort)
		writeHashStr(h, m.RestoredFrom)
		writeHashU64(h, uint64(len(m.Labels)))
		for _, label := range m.Labels {
			writeHashStr(h, label)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func updatePreviewTable(records []axqlSessionRecord, applied bool) ([]string, []string, [][]any, []string) {
	cols := []string{"id", "status", "action", "harness", "description", "updated_timestamp"}
	colTypes := []string{
		string(axql.TypeString),
		string(axql.TypeString),
		string(axql.TypeString),
		string(axql.TypeString),
		string(axql.TypeString),
		string(axql.TypeTimestamp),
	}
	rows := make([][]any, len(records))
	keys := make([]string, len(records))
	for i, rec := range records {
		st := rec.status
		action := axqlArchiveAction
		if rec.sess.Archived {
			action = "already_archived"
		} else if applied {
			st = axql.StatusArchived
			action = "archived"
		}
		var desc any
		if d := strings.TrimSpace(rec.sess.Name); d != "" {
			desc = d
		} else if t := strings.TrimSpace(rec.sess.Title); t != "" {
			desc = t
		}
		var harnessName any
		if rec.sess.Harness != "" {
			harnessName = rec.sess.Harness
		}
		var updated any
		if !rec.updatedAt.IsZero() {
			updated = rec.updatedAt.UTC()
		}
		rows[i] = []any{rec.id, st, action, harnessName, desc, updated}
		keys[i] = rec.key
	}
	return cols, colTypes, rows, keys
}

func buildAXQLUpdatePreviewResponse(plan *axqlUpdatePlan, queryHash string, now time.Time) (AXQLResponse, error) {
	cols, colTypes, rows, keys := updatePreviewTable(plan.matched, false)
	resp := AXQLResponse{
		Kind:            string(axql.StmtUpdate),
		Entity:          axql.EntitySessions,
		Columns:         cols,
		ColumnTypes:     colTypes,
		Rows:            rows,
		Total:           len(plan.matched),
		Action:          axqlArchiveAction,
		RequestedStatus: plan.desiredStatus,
		Applied:         0,
		AlreadyArchived: plan.alreadyArchived,
		SnapshotAt:      plan.snapshotAt,
	}
	if len(keys) > 0 {
		resp.Keys = keys
	}

	if len(plan.toArchive) == 0 {
		if len(plan.matched) == 0 {
			resp.Preview = "Preview: no matching sessions to archive."
		} else {
			resp.Preview = fmt.Sprintf(
				"Preview: no changes needed; all %d matching stopped local session(s) are already archived.",
				plan.alreadyArchived,
			)
		}
		return resp, nil
	}

	token, expiresAt, err := mintAXQLConfirm(queryHash, plan.snapData.scopeHash, plan.planHash, plan.toArchive, plan.snapData.peerNodes, now)
	if err != nil {
		return AXQLResponse{}, err
	}
	resp.RequiresConfirm = true
	resp.Confirm = token
	resp.ExpiresAt = expiresAt

	alreadyNote := ""
	if plan.alreadyArchived > 0 {
		alreadyNote = fmt.Sprintf(" (%d already archived)", plan.alreadyArchived)
	}
	if plan.desiredStatus == axql.StatusClosed {
		resp.Preview = fmt.Sprintf(
			"Preview: close (archive only) %d stopped local session(s)%s. Closing stopped sessions archives them in AX (matching picker x for stopped sessions) without stopping harnesses, closing panes, or deleting transcripts. Re-run with confirm token to apply.",
			len(plan.toArchive), alreadyNote,
		)
	} else {
		resp.Preview = fmt.Sprintf(
			"Preview: archive %d stopped local session(s)%s without stopping harnesses, closing panes, or deleting transcripts. Re-run with confirm token to apply.",
			len(plan.toArchive), alreadyNote,
		)
	}
	return resp, nil
}

func buildAXQLUpdateAppliedResponse(plan *axqlUpdatePlan, applied int) AXQLResponse {
	cols, colTypes, rows, keys := updatePreviewTable(plan.matched, true)
	alreadyNote := ""
	if plan.alreadyArchived > 0 {
		alreadyNote = fmt.Sprintf(" (%d already archived)", plan.alreadyArchived)
	}
	var summary string
	if plan.desiredStatus == axql.StatusClosed {
		summary = fmt.Sprintf(
			"Archived %d stopped local session(s)%s (closing stopped sessions archives them only; no harness was stopped, no pane closed, and no transcript deleted).",
			applied, alreadyNote,
		)
	} else {
		summary = fmt.Sprintf(
			"Archived %d stopped local session(s)%s (no harness was stopped, no pane closed, and no transcript deleted).",
			applied, alreadyNote,
		)
	}
	resp := AXQLResponse{
		Kind:            string(axql.StmtUpdate),
		Entity:          axql.EntitySessions,
		Columns:         cols,
		ColumnTypes:     colTypes,
		Rows:            rows,
		Total:           len(plan.matched),
		Action:          axqlArchiveAction,
		RequestedStatus: plan.desiredStatus,
		Applied:         applied,
		AlreadyArchived: plan.alreadyArchived,
		Preview:         summary,
		SnapshotAt:      plan.snapshotAt,
	}
	if len(keys) > 0 {
		resp.Keys = keys
	}
	return resp
}
