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
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/meta"
)

const axqlMetadataAction = "metadata"

type axqlMetadataChanges struct {
	fields      []string
	hasName     bool
	name        string
	hasGroup    bool
	group       string
	hasLabels   bool
	labels      []string
	labelsStr   string
	hasArchived bool
	archived    bool
}

type axqlMetadataItem struct {
	rec      axqlSessionRecord
	diskMeta meta.Meta
	changed  bool
}

type axqlMetadataPlan struct {
	snapData   *axqlCapturedSnapshot
	changes    axqlMetadataChanges
	matched    []axqlMetadataItem
	toUpdate   []string
	unchanged  int
	diskMeta   map[string]meta.Meta
	planHash   string
	snapshotAt time.Time
}

func isAXQLMetadataUpdate(q *axql.Query) bool {
	if q == nil || q.Kind() != axql.StmtUpdate || q.Entity() != axql.EntitySessions {
		return false
	}
	assigns := q.Assignments()
	if len(assigns) == 0 {
		return false
	}
	for _, a := range assigns {
		switch a.Field {
		case axql.SessionFieldName, axql.SessionFieldGroup, axql.SessionFieldLabels, axql.SessionFieldArchived:
		default:
			return false
		}
	}
	return true
}

func parseAXQLMetadataChanges(q *axql.Query) (axqlMetadataChanges, error) {
	if q.Entity() != axql.EntitySessions {
		return axqlMetadataChanges{}, newAXQLError(
			AXQLErrInvalid,
			ErrAXQLInvalid,
			fmt.Sprintf("entity %q is read-only; only sessions supports UPDATE", q.Entity()),
			nil, nil, nil,
		)
	}
	assigns := q.Assignments()
	if len(assigns) == 0 {
		return axqlMetadataChanges{}, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, "UPDATE requires at least one metadata assignment", nil, nil, nil)
	}
	var out axqlMetadataChanges
	seen := make(map[string]bool, len(assigns))
	for _, a := range assigns {
		if seen[a.Field] {
			return axqlMetadataChanges{}, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, fmt.Sprintf("duplicate assignment for %q", a.Field), nil, nil, nil)
		}
		seen[a.Field] = true
		out.fields = append(out.fields, a.Field)

		switch a.Field {
		case axql.SessionFieldName:
			val, err := parseMetadataStringValue(a.Field, a.Value)
			if err != nil {
				return axqlMetadataChanges{}, err
			}
			out.hasName = true
			out.name = val

		case axql.SessionFieldGroup:
			val, err := parseMetadataStringValue(a.Field, a.Value)
			if err != nil {
				return axqlMetadataChanges{}, err
			}
			out.hasGroup = true
			out.group = val

		case axql.SessionFieldLabels:
			raw, err := parseMetadataStringValue(a.Field, a.Value)
			if err != nil {
				return axqlMetadataChanges{}, err
			}
			out.hasLabels = true
			parts := strings.Fields(raw)
			if len(parts) > 0 {
				slices.Sort(parts)
				parts = slices.Compact(parts)
				out.labels = parts
				out.labelsStr = strings.Join(parts, " ")
			}

		case axql.SessionFieldArchived:
			b, ok := a.Value.(bool)
			if !ok {
				return axqlMetadataChanges{}, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, "UPDATE sessions archived must be TRUE or FALSE", nil, nil, nil)
			}
			out.hasArchived = true
			out.archived = b

		default:
			return axqlMetadataChanges{}, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, fmt.Sprintf("unsupported metadata assignment field %q", a.Field), nil, nil, nil)
		}
	}
	return out, nil
}

func parseMetadataStringValue(field string, v any) (string, error) {
	if v == nil {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, fmt.Sprintf("UPDATE sessions %s must be a string or NULL", field), nil, nil, nil)
	}
	if !utf8.ValidString(s) || strings.IndexFunc(s, unicode.IsControl) >= 0 {
		return "", newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, fmt.Sprintf("UPDATE sessions %s contains invalid control characters", field), nil, nil, nil)
	}
	if field != axql.SessionFieldLabels && utf8.RuneCountInString(s) > 256 {
		return "", newAXQLError(AXQLErrLimitExceeded, ErrAXQLLimitExceeded, fmt.Sprintf("UPDATE sessions %s exceeds maximum length of 256 characters", field), nil, nil, nil)
	}
	return s, nil
}

func (s *Service) executeAXQLMetadata(ctx context.Context, req AXQLRequest, q *axql.Query) (AXQLResponse, error) {
	changes, err := parseAXQLMetadataChanges(q)
	if err != nil {
		return AXQLResponse{}, err
	}
	if req.Peer != "" {
		return AXQLResponse{}, newAXQLError(
			AXQLErrMutationRejected,
			ErrAXQLMutationRejected,
			"UPDATE sessions metadata only operates on local sessions; choose Host: local",
			nil, []string{req.Peer}, nil,
		)
	}

	now := axqlNow()
	queryHash := axqlQueryHash(req)
	confirmRaw := strings.TrimSpace(req.Confirm)

	// Non-destructive preview path.
	if confirmRaw == "" {
		plan, err := s.planAXQLMetadata(ctx, req, q, changes, queryHash, now, nil)
		if err != nil {
			return AXQLResponse{}, err
		}
		return buildAXQLMetadataPreviewResponse(plan, queryHash, now)
	}

	tok, err := decodeAndCheckAXQLConfirm(confirmRaw, queryHash, now)
	if err != nil {
		return AXQLResponse{}, err
	}

	// Reject replays before dialing peers. Peer warming runs inside
	// captureAXQLSnapshot BEFORE confirm.lock acquires confirm.lock and
	// per-session locks, so network I/O is never performed under locks.
	if !req.LocalOnly && !s.localOnly {
		if err := axdir.WithLock(axqlConfirmLockPath(), func() error {
			rec, err := loadPendingAXQLConfirmLocked(tok, axqlNow())
			if err != nil {
				return err
			}
			if rec.Action != axqlMetadataAction {
				return staleAXQLPlan()
			}
			return nil
		}); err != nil {
			return AXQLResponse{}, err
		}
	}

	confirm := &axqlConfirmation{action: axqlMetadataAction, token: tok}
	defer confirm.release()
	plan, err := s.planAXQLMetadata(ctx, req, q, changes, queryHash, now, confirm)
	if err != nil {
		return AXQLResponse{}, err
	}
	if subtle.ConstantTimeCompare([]byte(plan.snapData.scopeHash), []byte(tok.ScopeHash)) != 1 ||
		subtle.ConstantTimeCompare([]byte(plan.planHash), []byte(tok.PlanHash)) != 1 ||
		!slices.Equal(plan.toUpdate, confirm.record.TargetIDs) {
		return AXQLResponse{}, staleAXQLPlan()
	}

	byID := make(map[string]axqlSessionRecord, len(plan.matched))
	for _, item := range plan.matched {
		byID[item.rec.id] = item.rec
	}
	failed, err := meta.UpdateBatch(ctx, plan.toUpdate, plan.diskMeta, func() error {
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
	}, func(id string, m *meta.Meta) {
		applyAXQLMetadataChanges(m, changes, byID[id].sess.ArchiveOwner)
	})
	if errors.Is(err, meta.ErrChanged) {
		return AXQLResponse{}, staleAXQLPlan()
	}
	if err != nil {
		return AXQLResponse{}, err
	}

	applied := len(plan.toUpdate) - len(failed)
	if applied > 0 {
		s.snapshotRevision.Add(1)
		bumpAXQLEpochLocked()
	}
	confirm.release()
	if applied > 0 {
		s.invalidateSnapshots(false)
		s.NotifyRefresh()
	}
	if len(failed) > 0 {
		failedKeys := make([]string, 0, len(failed))
		var firstErr error
		for _, id := range plan.toUpdate {
			if ferr := failed[id]; ferr != nil {
				if safeAXQLKey(id) {
					failedKeys = append(failedKeys, id)
				}
				if firstErr == nil {
					firstErr = ferr
				}
			}
		}
		msg := fmt.Sprintf("updated metadata for %d of %d session(s); %d failed", applied, len(plan.toUpdate), len(failed))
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
	return buildAXQLMetadataAppliedResponse(plan, applied), nil
}

func (s *Service) planAXQLMetadata(
	ctx context.Context,
	req AXQLRequest,
	q *axql.Query,
	changes axqlMetadataChanges,
	queryHash string,
	now time.Time,
	confirm *axqlConfirmation,
) (*axqlMetadataPlan, error) {
	snapData, err := s.captureAXQLSnapshot(ctx, req, axql.EntitySessions, now, true, confirm)
	if err != nil {
		return nil, err
	}
	if confirm != nil {
		now = confirm.now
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

	records := make([]axqlSessionRecord, 0, len(targets))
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
		if reason := rejectAXQLLocalSavedBase(rec); reason != "" {
			addReject(rec.key, reason)
			continue
		}
		if seenID[rec.id] {
			addReject(rec.key, "duplicate session ID in batch")
			continue
		}
		seenID[rec.id] = true
		records = append(records, rec)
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
			fmt.Sprintf("cannot update metadata on matched session(s): %s (AXQL metadata UPDATE only edits local saved sessions; no sessions were modified)", summary),
			nil,
			rejectedKeys,
			nil,
		)
	}

	slices.SortFunc(records, func(a, b axqlSessionRecord) int {
		return strings.Compare(a.key, b.key)
	})

	diskMetaByID := make(map[string]meta.Meta, len(records))
	items := make([]axqlMetadataItem, len(records))
	toUpdate := make([]string, 0, len(records))
	unchanged := 0
	for i, rec := range records {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		diskMeta := meta.Load(rec.id)
		diskMetaByID[rec.id] = diskMeta
		changed := axqlMetadataItemChanged(rec, diskMeta, changes)
		items[i] = axqlMetadataItem{
			rec:      rec,
			diskMeta: diskMeta,
			changed:  changed,
		}
		if changed {
			toUpdate = append(toUpdate, rec.id)
		} else {
			unchanged++
		}
	}

	planHash := computeAXQLMetadataPlanHash(queryHash, changes, snapData, items)
	return &axqlMetadataPlan{
		snapData:   snapData,
		changes:    changes,
		matched:    items,
		toUpdate:   toUpdate,
		unchanged:  unchanged,
		diskMeta:   diskMetaByID,
		planHash:   planHash,
		snapshotAt: now,
	}, nil
}

func axqlMetadataItemChanged(rec axqlSessionRecord, diskMeta meta.Meta, changes axqlMetadataChanges) bool {
	if changes.hasName && diskMeta.Name != changes.name {
		return true
	}
	if changes.hasGroup && diskMeta.Group != changes.group {
		return true
	}
	if changes.hasLabels {
		if len(diskMeta.Labels) != len(changes.labels) || !slices.Equal(diskMeta.Labels, changes.labels) {
			return true
		}
	}
	if changes.hasArchived {
		if changes.archived {
			if !diskMeta.Archived || (diskMeta.ArchiveOwner != "" && diskMeta.ArchiveOwner != rec.sess.ArchiveOwner) {
				return true
			}
		} else {
			if diskMeta.Archived || rec.sess.Archived {
				return true
			}
		}
	}
	return false
}

func applyAXQLMetadataChanges(m *meta.Meta, changes axqlMetadataChanges, archiveOwner string) {
	if changes.hasName {
		m.Name = changes.name
	}
	if changes.hasGroup {
		m.Group = changes.group
	}
	if changes.hasLabels {
		if len(changes.labels) == 0 {
			m.Labels = nil
		} else {
			m.Labels = slices.Clone(changes.labels)
		}
	}
	if changes.hasArchived {
		m.SetArchive(changes.archived, archiveOwner)
	}
}

func computeAXQLMetadataPlanHash(queryHash string, changes axqlMetadataChanges, snapData *axqlCapturedSnapshot, items []axqlMetadataItem) string {
	h := sha256.New()
	h.Write([]byte("ax-axql-metadata-plan-v1\x00"))
	writeHashStr(h, axql.EntitySessions)
	writeHashStr(h, axqlMetadataAction)
	writeHashStr(h, queryHash)
	writeHashStr(h, snapData.scopeHash)
	writeHashU64(h, snapData.serviceRev)
	writeHashU64(h, snapData.axqlEpoch)

	if changes.hasName {
		h.Write([]byte{'1'})
		writeHashStr(h, changes.name)
	} else {
		h.Write([]byte{'0'})
	}
	if changes.hasGroup {
		h.Write([]byte{'1'})
		writeHashStr(h, changes.group)
	} else {
		h.Write([]byte{'0'})
	}
	if changes.hasLabels {
		h.Write([]byte{'1'})
		writeHashStr(h, changes.labelsStr)
	} else {
		h.Write([]byte{'0'})
	}
	if changes.hasArchived {
		if changes.archived {
			h.Write([]byte{'T'})
		} else {
			h.Write([]byte{'F'})
		}
	} else {
		h.Write([]byte{'0'})
	}

	writeHashU64(h, uint64(len(items)))
	for _, item := range items {
		rec := item.rec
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
		writeHashStr(h, rec.sess.Name)
		writeHashStr(h, rec.sess.Group)
		writeHashU64(h, uint64(len(rec.sess.Labels)))
		for _, label := range rec.sess.Labels {
			writeHashStr(h, label)
		}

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

func metadataPreviewTable(plan *axqlMetadataPlan, applied bool) ([]string, []string, [][]any, []string) {
	cols := []string{"id", "status", "action", "name", "group", "labels", "archived"}
	colTypes := []string{
		string(axql.TypeString),
		string(axql.TypeString),
		string(axql.TypeString),
		string(axql.TypeString),
		string(axql.TypeString),
		string(axql.TypeString),
		string(axql.TypeBool),
	}
	rows := make([][]any, len(plan.matched))
	keys := make([]string, len(plan.matched))
	changes := plan.changes
	for i, item := range plan.matched {
		rec := item.rec
		m := item.diskMeta

		effName := cmp.Or(m.Name, rec.sess.Name)
		if changes.hasName {
			effName = changes.name
		}
		effGroup := cmp.Or(m.Group, rec.sess.Group)
		if changes.hasGroup {
			effGroup = changes.group
		}
		effLabels := strings.Join(m.Labels, " ")
		if effLabels == "" && len(rec.sess.Labels) > 0 {
			effLabels = strings.Join(rec.sess.Labels, " ")
		}
		if changes.hasLabels {
			effLabels = changes.labelsStr
		}
		effArchived := m.Archived || rec.sess.Archived
		if changes.hasArchived {
			effArchived = changes.archived
		}

		st := rec.status
		if applied && item.changed && changes.hasArchived {
			st = classifySessionState(effArchived, rec.runtime.State, rec.runtime.Activity, rec.runtime.Waiting)
		}

		action := "unchanged"
		if item.changed {
			if applied {
				action = "updated_metadata"
			} else {
				action = "update_metadata"
			}
		}

		var nameCell, groupCell, labelsCell any
		if effName != "" {
			nameCell = effName
		}
		if effGroup != "" {
			groupCell = effGroup
		}
		if effLabels != "" {
			labelsCell = effLabels
		}

		rows[i] = []any{rec.id, st, action, nameCell, groupCell, labelsCell, effArchived}
		keys[i] = rec.key
	}
	return cols, colTypes, rows, keys
}

func buildAXQLMetadataPreviewResponse(plan *axqlMetadataPlan, queryHash string, now time.Time) (AXQLResponse, error) {
	cols, colTypes, rows, keys := metadataPreviewTable(plan, false)
	resp := AXQLResponse{
		Kind:        string(axql.StmtUpdate),
		Entity:      axql.EntitySessions,
		Columns:     cols,
		ColumnTypes: colTypes,
		Rows:        rows,
		Total:       len(plan.matched),
		Action:      axqlMetadataAction,
		Applied:     0,
		Unchanged:   plan.unchanged,
		SnapshotAt:  plan.snapshotAt,
	}
	if len(keys) > 0 {
		resp.Keys = keys
	}

	if len(plan.toUpdate) == 0 {
		if len(plan.matched) == 0 {
			resp.Preview = "Preview: no matching sessions to update."
		} else {
			resp.Preview = fmt.Sprintf(
				"Preview: no changes needed; all %d matching local session(s) already have the requested metadata.",
				len(plan.matched),
			)
		}
		return resp, nil
	}

	sortedTargets := slices.Clone(plan.toUpdate)
	slices.Sort(sortedTargets)
	sortedTargets = slices.Compact(sortedTargets)
	token, expiresAt, err := mintAXQLConfirmRecord(axqlConfirmRecord{
		Action:    axqlMetadataAction,
		QueryHash: queryHash,
		ScopeHash: plan.snapData.scopeHash,
		PlanHash:  plan.planHash,
		TargetIDs: sortedTargets,
		PeerNodes: plan.snapData.peerNodes,
	}, now)
	if err != nil {
		return AXQLResponse{}, err
	}
	resp.RequiresConfirm = true
	resp.Confirm = token
	resp.ExpiresAt = expiresAt

	unchangedNote := ""
	if plan.unchanged > 0 {
		unchangedNote = fmt.Sprintf(" (%d unchanged)", plan.unchanged)
	}
	resp.Preview = fmt.Sprintf(
		"Preview: update metadata (%s) on %d local session(s)%s without stopping harnesses, closing panes, or modifying transcripts. Re-run with confirm token to apply.",
		strings.Join(plan.changes.fields, ", "),
		len(plan.toUpdate),
		unchangedNote,
	)
	return resp, nil
}

func buildAXQLMetadataAppliedResponse(plan *axqlMetadataPlan, applied int) AXQLResponse {
	cols, colTypes, rows, keys := metadataPreviewTable(plan, true)
	unchangedNote := ""
	if plan.unchanged > 0 {
		unchangedNote = fmt.Sprintf(" (%d unchanged)", plan.unchanged)
	}
	resp := AXQLResponse{
		Kind:        string(axql.StmtUpdate),
		Entity:      axql.EntitySessions,
		Columns:     cols,
		ColumnTypes: colTypes,
		Rows:        rows,
		Total:       len(plan.matched),
		Action:      axqlMetadataAction,
		Applied:     applied,
		Unchanged:   plan.unchanged,
		Preview: fmt.Sprintf(
			"Updated metadata (%s) on %d local session(s)%s.",
			strings.Join(plan.changes.fields, ", "),
			applied,
			unchangedNote,
		),
		SnapshotAt: plan.snapshotAt,
	}
	if len(keys) > 0 {
		resp.Keys = keys
	}
	return resp
}
