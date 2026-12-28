package app

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/agentswitch-org/ax/internal/state"
)

// SupervisorStatusReport is the structured result of `ax supervisor status`.
type SupervisorStatusReport struct {
	Supported   bool                  `json:"supported"`
	Message     string                `json:"message,omitempty"`
	Installed   broker.SupervisorMeta `json:"installed"`
	Supervisors []SupervisorEntry     `json:"supervisors"`
}

// SupervisorEntry describes one live local AX-managed supervisor from strictly
// read-only inspection. Never exposes raw launch arguments (such as system
// prompts or config paths); PreservedModes contains only safe mode summaries.
type SupervisorEntry struct {
	SessionID      string                 `json:"session_id,omitempty"`
	LaunchID       string                 `json:"launch_id,omitempty"`
	RunID          string                 `json:"run_id"`
	Harness        string                 `json:"harness"`
	Format         string                 `json:"format,omitempty"`
	Dir            string                 `json:"dir,omitempty"`
	SupervisorPID  int                    `json:"supervisor_pid,omitempty"`
	ChildPID       int                    `json:"child_pid"`
	Started        time.Time              `json:"started,omitzero"`
	Viewers        int                    `json:"viewers"`
	Unidentified   bool                   `json:"unidentified,omitempty"`
	NativeVerified bool                   `json:"native_verified,omitempty"`
	Switched       bool                   `json:"switched,omitempty"`
	Supervisor     *broker.SupervisorMeta `json:"supervisor,omitempty"`
	Evidence       broker.VersionEvidence `json:"version_evidence"`
	VersionStatus  broker.VersionStatus   `json:"version_status"`
	VersionDetail  string                 `json:"version_detail,omitempty"`
	Eligibility    string                 `json:"eligibility"` // up_to_date | preview_required | blocked
	PendingChecks  []string               `json:"pending_checks,omitempty"`
	PreservedModes []string               `json:"preserved_modes,omitempty"`
	Blockers       []string               `json:"blockers,omitempty"`
	Recovery       string                 `json:"recovery,omitempty"`
}

// SupervisorUpgradeOptions configures `ax supervisor upgrade`.
type SupervisorUpgradeOptions struct {
	SessionID string
	RunID     string
	DryRun    bool
	Confirm   string
}

// SupervisorUpgradeResult is the structured result of `ax supervisor upgrade`.
type SupervisorUpgradeResult struct {
	Status           string                 `json:"status"` // preview | upgraded | refused | uncertain | failed
	SessionID        string                 `json:"session_id"`
	Harness          string                 `json:"harness,omitempty"`
	Format           string                 `json:"format,omitempty"`
	Dir              string                 `json:"dir,omitempty"`
	OldRunID         string                 `json:"old_run_id,omitempty"`
	NewRunID         string                 `json:"new_run_id,omitempty"`
	OldSupervisorPID int                    `json:"old_supervisor_pid,omitempty"`
	NewSupervisorPID int                    `json:"new_supervisor_pid,omitempty"`
	OldChildPID      int                    `json:"old_child_pid,omitempty"`
	NewChildPID      int                    `json:"new_child_pid,omitempty"`
	PreviousViewers  int                    `json:"previous_viewers,omitempty"`
	From             *broker.SupervisorMeta `json:"from,omitempty"`
	To               broker.SupervisorMeta  `json:"to"`
	Evidence         broker.VersionEvidence `json:"version_evidence,omitempty"`
	VersionStatus    broker.VersionStatus   `json:"version_status,omitempty"`
	InputSeq         uint64                 `json:"input_seq,omitempty"`
	LegacyOMPGuarded bool                   `json:"legacy_omp_guarded,omitempty"`
	PreservedModes   []string               `json:"preserved_modes,omitempty"`
	ConfirmToken     string                 `json:"confirm_token,omitempty"`
	StoppedOld       bool                   `json:"stopped_old"`
	StopUncertain    bool                   `json:"stop_uncertain,omitempty"`
	StartedNew       bool                   `json:"started_new"`
	Verified         bool                   `json:"verified,omitempty"`
	Reason           string                 `json:"reason,omitempty"`
	Blockers         []string               `json:"blockers,omitempty"`
	Recovery         string                 `json:"recovery,omitempty"`
}

// Package hooks for isolated unit testing without altering production behavior.
var (
	supervisorCallerAncestors = live.CallerAncestors
	supervisorStartDetached   = harness.StartDetached
	supervisorStopForUpgrade  = broker.StopForUpgrade
	supervisorStopLegacyOMP   = broker.StopLegacyOMPForUpgrade
	supervisorLookup          = broker.Lookup
	supervisorCensus          = broker.Census
	supervisorReadiness       = broker.Readiness
	supervisorInstalledMeta   = broker.CurrentSupervisorMeta
)

type blockerKind int

const (
	blockerNone blockerKind = iota
	blockerCurrent
	blockerActiveOrDraft
	blockerAmbiguous
	blockerManualOnly
	blockerAhead
	blockerSelf
	blockerLegacy
)

type upgradePreparedPlan struct {
	info           broker.Info
	harness        config.Harness
	session        session.Session
	rawArgv        []string
	innerArgv      []string // kept internal; never emitted in CLI/JSON output
	preservedModes []string
	managedPlan    nativeCommand
	expectInputSeq uint64
	legacyOMP      bool
	confirmToken   string
}

type preflightMode struct {
	liveChecks           bool // run OMP lease + .check/.checked editor probe (upgrade only, never status)
	skipUpgradeLockCheck bool // caller already holds live.ClaimSupervisorUpgrade
}

// ValidateLocalSupervisorSessionID enforces an exact full local Session ID
// (never a prefix, remote host/ID, or pane/proc handle).
func ValidateLocalSupervisorSessionID(id string) error {
	if id == "" || strings.TrimSpace(id) != id || strings.ContainsAny(id, "/\\") ||
		strings.HasPrefix(id, "pane-") || strings.HasPrefix(id, "proc-") ||
		adopt.IsNativeID(id) || adopt.IsNonAgentID(id) || axdir.ValidateSessionID(id) != nil {
		return fmt.Errorf("%w: expected one full local Session ID (no host prefix, shorthand prefix, or pane-/proc- handle)", service.ErrInvalidInput)
	}
	return nil
}

// InspectSupervisors inspects all local managed supervisors (or one exact
// local Session ID when targetID is non-empty). It is strictly read-only:
// it never writes .check files, never stops anything, and indexes saved
// history and runtime state once across all rows.
func InspectSupervisors(ctx context.Context, cfg config.Config, targetID string) (SupervisorStatusReport, error) {
	installed := supervisorInstalledMeta()
	report := SupervisorStatusReport{
		Supported:   broker.Available(),
		Installed:   installed,
		Supervisors: []SupervisorEntry{},
	}
	if targetID != "" {
		if err := ValidateLocalSupervisorSessionID(targetID); err != nil {
			return report, err
		}
	}
	if !report.Supported {
		report.Message = "managed supervisors require macOS or Linux"
		return report, nil
	}

	var runs []broker.Info
	if targetID != "" {
		info, ok := supervisorLookup(targetID)
		if !ok {
			return report, missingLocalSupervisorError(cfg, targetID, "")
		}
		runs = []broker.Info{info}
	} else {
		runs = supervisorCensus()
		if len(runs) == 0 {
			return report, nil
		}
		slices.SortFunc(runs, func(a, b broker.Info) int {
			if c := cmp.Compare(a.ID, b.ID); c != 0 {
				return c
			}
			return cmp.Compare(a.RunID, b.RunID)
		})
	}

	savedByID, runtimes := indexManagedSnapshot(cfg, runs)
	for _, info := range runs {
		rt, hasRT := runtimes[info.ID]
		entry, _ := preflightSupervisor(ctx, cfg, info, installed, savedByID[info.ID], rt, hasRT, preflightMode{})
		report.Supervisors = append(report.Supervisors, entry)
	}
	return report, nil
}

func indexManagedSnapshot(cfg config.Config, runs []broker.Info) (map[string][]session.Session, map[string]state.Runtime) {
	savedByID := make(map[string][]session.Session, len(runs))
	for _, row := range session.IndexSaved(cfg) {
		if row.Host == "" && row.ID != "" {
			savedByID[row.ID] = append(savedByID[row.ID], row)
		}
	}
	liveRows := make([]session.Session, 0, len(runs))
	for i := range runs {
		info := &runs[i]
		if info.ID == "" {
			continue
		}
		matches := savedByID[info.ID]
		if len(matches) != 1 {
			continue
		}
		row := matches[0]
		row.Managed = true
		row.ManagedRunID = info.RunID
		row.ManagedRun = info
		liveRows = append(liveRows, row)
	}
	if len(liveRows) == 0 {
		return savedByID, nil
	}
	return savedByID, state.ComputeWithConfig(cfg, liveRows, nil, nil)
}

// UpgradeSupervisor runs full preflight for one pinned local managed
// supervisor run. Without Confirm (or with DryRun), it returns a preview plan
// and input-sequence-bound confirmation token without stopping anything. With
// a matching Confirm token, it executes a SIGTERM-only guarded stop and
// same-Session cold resume onto the installed ax binary.
func UpgradeSupervisor(ctx context.Context, cfg config.Config, opts SupervisorUpgradeOptions) (SupervisorUpgradeResult, error) {
	installed := supervisorInstalledMeta()
	res := SupervisorUpgradeResult{
		Status:    "refused",
		SessionID: opts.SessionID,
		OldRunID:  opts.RunID,
		To:        installed,
	}
	if err := ValidateLocalSupervisorSessionID(opts.SessionID); err != nil {
		return res, err
	}
	if !broker.ValidRunID(opts.RunID) {
		return res, fmt.Errorf("%w: --run-id must be a 32-character hexadecimal supervisor run ID from ax supervisor status", service.ErrInvalidInput)
	}
	if opts.DryRun && opts.Confirm != "" {
		return res, fmt.Errorf("%w: --dry-run cannot be combined with --confirm", service.ErrInvalidInput)
	}
	if !broker.Available() {
		res.Reason = "managed supervisors require macOS or Linux"
		res.Blockers = []string{res.Reason}
		res.Recovery = "Supervisor upgrades are only supported on macOS and Linux hosts running AX-managed supervisors."
		return res, errors.New(res.Reason)
	}
	if opts.Confirm == "" || opts.DryRun {
		return previewSupervisorUpgrade(ctx, cfg, opts, installed)
	}
	return applySupervisorUpgrade(ctx, cfg, opts, installed)
}

func previewSupervisorUpgrade(ctx context.Context, cfg config.Config, opts SupervisorUpgradeOptions, installed broker.SupervisorMeta) (SupervisorUpgradeResult, error) {
	res := SupervisorUpgradeResult{
		Status:    "refused",
		SessionID: opts.SessionID,
		OldRunID:  opts.RunID,
		To:        installed,
	}
	info, ok := supervisorLookup(opts.SessionID)
	if !ok {
		err := missingLocalSupervisorError(cfg, opts.SessionID, opts.RunID)
		res.Reason = err.Error()
		res.Blockers = []string{res.Reason}
		res.Recovery = unmanagedRecovery(opts.SessionID)
		return res, err
	}
	if info.RunID != opts.RunID {
		return staleRunRefusal(res, info, opts.RunID)
	}
	savedByID, runtimes := indexManagedSnapshot(cfg, []broker.Info{info})
	rt, hasRT := runtimes[info.ID]
	entry, prepared := preflightSupervisor(ctx, cfg, info, installed, savedByID[info.ID], rt, hasRT, preflightMode{liveChecks: true})
	populateResultFromEntry(&res, entry)
	if prepared == nil {
		res.Status = "refused"
		res.Reason = firstBlocker(entry.Blockers, "supervisor upgrade preflight failed")
		return res, errors.New(res.Reason)
	}
	res.Status = "preview"
	res.InputSeq = prepared.expectInputSeq
	res.LegacyOMPGuarded = prepared.legacyOMP
	res.ConfirmToken = prepared.confirmToken
	res.PreservedModes = slices.Clone(prepared.preservedModes)
	return res, nil
}

func applySupervisorUpgrade(ctx context.Context, cfg config.Config, opts SupervisorUpgradeOptions, installed broker.SupervisorMeta) (SupervisorUpgradeResult, error) {
	res := SupervisorUpgradeResult{
		Status:    "refused",
		SessionID: opts.SessionID,
		OldRunID:  opts.RunID,
		To:        installed,
	}
	releaseUpgrade, err := live.ClaimSupervisorUpgrade(opts.SessionID)
	if err != nil {
		res.Reason = err.Error()
		res.Blockers = []string{res.Reason}
		res.Recovery = fmt.Sprintf("Wait for the in-progress supervisor upgrade to finish, then check 'ax supervisor status %s'.", opts.SessionID)
		return res, err
	}
	defer releaseUpgrade()

	var retErr error
	lockErr := service.WithResumeLock(opts.SessionID, func() error {
		info, ok := supervisorLookup(opts.SessionID)
		if !ok {
			retErr = missingLocalSupervisorError(cfg, opts.SessionID, opts.RunID)
			res.Reason = retErr.Error()
			res.Blockers = []string{res.Reason}
			res.Recovery = unmanagedRecovery(opts.SessionID)
			return nil
		}
		if info.RunID != opts.RunID {
			res, retErr = staleRunRefusal(res, info, opts.RunID)
			return nil
		}
		savedByID, runtimes := indexManagedSnapshot(cfg, []broker.Info{info})
		rt, hasRT := runtimes[info.ID]
		entry, prepared := preflightSupervisor(ctx, cfg, info, installed, savedByID[info.ID], rt, hasRT, preflightMode{liveChecks: true, skipUpgradeLockCheck: true})
		populateResultFromEntry(&res, entry)
		if prepared == nil {
			res.Status = "refused"
			res.Reason = firstBlocker(entry.Blockers, "supervisor upgrade preflight failed")
			retErr = errors.New(res.Reason)
			return nil
		}
		res.InputSeq = prepared.expectInputSeq
		res.LegacyOMPGuarded = prepared.legacyOMP
		if subtle.ConstantTimeCompare([]byte(opts.Confirm), []byte(prepared.confirmToken)) != 1 {
			res.Status = "refused"
			res.Reason = "confirmation token does not match current preflight state (input, transcript, or binary changed since preview)"
			res.Blockers = []string{res.Reason}
			res.Recovery = fmt.Sprintf("Re-run 'ax supervisor upgrade %s --run-id %s' to inspect the updated state and obtain a fresh --confirm token.", opts.SessionID, opts.RunID)
			retErr = errors.New(res.Reason)
			return nil
		}
		if !slices.Equal(prepared.rawArgv, live.ProcessArgv(info.PID)) {
			res.Status = "refused"
			res.Reason = "supervised process launch arguments changed before stop; nothing stopped"
			res.Blockers = []string{res.Reason}
			res.Recovery = fmt.Sprintf("Run 'ax supervisor status %s' to inspect the current run before retrying.", opts.SessionID)
			retErr = errors.New(res.Reason)
			return nil
		}

		// Atomic SIGTERM-only guarded stop under the old supervisor's control lock.
		// Verified legacy OMP supervisors use existing Op:"stop_omp_ready" only;
		// never fall back to unguarded Op:"stop" or SIGKILL.
		var stopErr error
		if prepared.legacyOMP {
			stopErr = supervisorStopLegacyOMP(ctx, info, prepared.expectInputSeq)
		} else {
			stopErr = supervisorStopForUpgrade(ctx, info, prepared.expectInputSeq)
		}
		if stopErr != nil {
			switch {
			case errors.Is(stopErr, broker.ErrStopUnknown), errors.Is(stopErr, broker.ErrDeliveryUnknown):
				res.Status = "uncertain"
				res.StopUncertain = true
				res.Reason = stopErr.Error()
				res.Recovery = fmt.Sprintf("Stop outcome is unconfirmed; no replacement was launched. Inspect 'ax supervisor status %s' and 'ax list --all --json' before taking action.", opts.SessionID)
			case errors.Is(stopErr, broker.ErrStopNotExited):
				res.Status = "failed"
				res.Reason = stopErr.Error()
				res.Recovery = manualRestartRecovery(opts.SessionID, prepared.legacyOMP)
			default:
				res.Status = "refused"
				res.Reason = stopErr.Error()
				res.Blockers = []string{res.Reason}
				res.Recovery = fmt.Sprintf("Nothing was stopped. Inspect 'ax supervisor status %s' before retrying.", opts.SessionID)
			}
			retErr = stopErr
			return nil
		}

		// The old supervisor confirmed clean exit and released its claim.
		// Complete the cold resume even if the caller disconnects.
		res.StoppedOld = true
		handoffCtx := context.WithoutCancel(ctx)
		killCleanup(info.ID)

		row, err := upgradeRestartRow(cfg, prepared.harness, prepared.session, "")
		if err == nil {
			err = localAttachPreflight(prepared.harness, row, strings.Join(prepared.innerArgv, " "))
		}
		if err != nil {
			res.Status = "failed"
			res.Reason = fmt.Sprintf("old supervisor stopped cleanly, but pre-resume check failed before launching replacement: %v", err)
			res.Recovery = postStopNotStartedRecovery(opts.SessionID)
			retErr = errors.New(res.Reason)
			return nil
		}

		next, err := supervisorStartDetached(handoffCtx, prepared.harness, row.ID, prepared.managedPlan.Dir, prepared.managedPlan)
		if err != nil {
			res.Status = "failed"
			res.Reason = fmt.Sprintf("old supervisor stopped cleanly, but replacement launch failed: %v", err)
			res.Recovery = postStopNotStartedRecovery(opts.SessionID)
			retErr = errors.New(res.Reason)
			return nil
		}
		res.StartedNew = true
		res.NewRunID = next.RunID
		res.NewChildPID = next.PID
		res.NewSupervisorPID = next.SupervisorPID

		if next.ID != row.ID || next.LaunchID != row.ID || next.Switched || next.Harness != prepared.harness.Name ||
			next.Format != prepared.harness.Format || !broker.ValidRunID(next.RunID) || next.RunID == info.RunID || next.PID <= 1 || next.SupervisorPID <= 1 {
			res.Status = "failed"
			res.Reason = fmt.Sprintf("replacement supervisor reported unexpected identity (id=%q run_id=%q pid=%d)", next.ID, next.RunID, next.PID)
			res.Recovery = postStartVerifyRecovery(opts.SessionID, next.RunID)
			retErr = errors.New(res.Reason)
			return nil
		}

		verifyCtx, cancel := context.WithTimeout(handoffCtx, 8*time.Second)
		defer cancel()
		if prepared.harness.Format == "omp" || prepared.harness.Format == "pi" {
			if err := service.WaitForDetachedRoute(verifyCtx, next); err != nil {
				res.Status = "failed"
				res.Reason = fmt.Sprintf("replacement supervisor started (%s), but harness did not confirm its native route: %v", next.RunID, err)
				res.Recovery = postStartVerifyRecovery(opts.SessionID, next.RunID)
				retErr = errors.New(res.Reason)
				return nil
			}
		}

		fresh, err := waitForUpgradeIdentity(verifyCtx, next)
		if err != nil {
			res.Status = "failed"
			res.Reason = fmt.Sprintf("replacement supervisor (%s) could not confirm native Session identity: %v", next.RunID, err)
			res.Recovery = postStartVerifyRecovery(opts.SessionID, next.RunID)
			retErr = errors.New(res.Reason)
			return nil
		}
		if _, st, detail := broker.CompareSupervisorMeta(fresh.Supervisor, installed); st != broker.VersionCurrent {
			res.Status = "failed"
			res.Reason = fmt.Sprintf("replacement supervisor (%s) did not confirm installed build (%s)", next.RunID, detail)
			res.Recovery = postStartVerifyRecovery(opts.SessionID, next.RunID)
			retErr = errors.New(res.Reason)
			return nil
		}

		res.Status = "upgraded"
		res.Verified = true
		return nil
	})
	if lockErr != nil && retErr == nil {
		res.Status = "refused"
		res.Reason = lockErr.Error()
		res.Blockers = []string{res.Reason}
		res.Recovery = fmt.Sprintf("Inspect 'ax supervisor status %s' before retrying.", opts.SessionID)
		return res, lockErr
	}
	return res, retErr
}

// A cold supervisor may report its launch ID before the harness has identified
// any conversation. Only wait on that exact run; never follow a new owner.
func waitForUpgradeIdentity(ctx context.Context, next broker.Info) (broker.Info, error) {
	for {
		fresh, ok := supervisorLookup(next.ID)
		if err := ctx.Err(); err != nil {
			return broker.Info{}, err
		}
		if !ok || fresh.ID != next.ID || fresh.LaunchID != next.ID || fresh.RunID != next.RunID ||
			fresh.PID != next.PID || fresh.SupervisorPID != next.SupervisorPID || fresh.Switched ||
			fresh.Harness != next.Harness || fresh.Format != next.Format {
			return broker.Info{}, errors.New("replacement owner changed or vanished")
		}
		if fresh.NativeVerified {
			return fresh, nil
		}
		select {
		case <-ctx.Done():
			return broker.Info{}, ctx.Err()
		case <-time.After(60 * time.Millisecond):
		}
	}
}

func populateResultFromEntry(res *SupervisorUpgradeResult, entry SupervisorEntry) {
	res.Harness = entry.Harness
	res.Format = entry.Format
	res.Dir = entry.Dir
	res.OldRunID = entry.RunID
	res.OldSupervisorPID = entry.SupervisorPID
	res.OldChildPID = entry.ChildPID
	res.PreviousViewers = entry.Viewers
	res.From = entry.Supervisor.Clone()
	res.Evidence = entry.Evidence
	res.VersionStatus = entry.VersionStatus
	res.PreservedModes = slices.Clone(entry.PreservedModes)
	res.Blockers = slices.Clone(entry.Blockers)
	res.Recovery = entry.Recovery
}

func staleRunRefusal(res SupervisorUpgradeResult, current broker.Info, wantRun string) (SupervisorUpgradeResult, error) {
	res.Status = "refused"
	res.Harness = current.Harness
	res.Format = current.Format
	res.Dir = current.Dir
	res.OldRunID = wantRun
	res.From = current.Supervisor.Clone()
	res.Reason = fmt.Sprintf("stale --run-id %q: Session %q is currently owned by run %q (started %s)", wantRun, current.ID, current.RunID, current.Started.UTC().Format(time.RFC3339))
	res.Blockers = []string{res.Reason}
	res.Recovery = fmt.Sprintf("Run 'ax supervisor status %s' to inspect the current run_id before retrying.", current.ID)
	return res, errors.New(res.Reason)
}

func missingLocalSupervisorError(cfg config.Config, id, wantRun string) error {
	if wantRun != "" {
		for _, info := range supervisorCensus() {
			if info.RunID == wantRun {
				if info.ID == "" {
					return fmt.Errorf("run %q currently has no verified Session ID (identity gap); wait for the harness to settle or inspect with 'ax supervisor status'", wantRun)
				}
				return fmt.Errorf("run %q belongs to Session %q, not %q", wantRun, info.ID, id)
			}
		}
	}
	for _, row := range session.IndexSaved(cfg) {
		if row.Host == "" && row.ID == id {
			return fmt.Errorf("Session %q is not running under a local AX supervisor (stopped or unmanaged); nothing to upgrade", id)
		}
	}
	return fmt.Errorf("%w: no local managed supervisor found for Session %q", service.ErrNotFound, id)
}

func preflightSupervisor(
	ctx context.Context,
	cfg config.Config,
	info broker.Info,
	installed broker.SupervisorMeta,
	savedMatches []session.Session,
	rt state.Runtime,
	hasRT bool,
	mode preflightMode,
) (SupervisorEntry, *upgradePreparedPlan) {
	evidence, verStatus, verDetail := broker.CompareSupervisorMeta(info.Supervisor, installed)
	legacyOMP := evidence == broker.EvidenceUnknown && info.Format == "omp"
	if legacyOMP {
		verDetail = "legacy OMP supervisor (version unknown; no downgrade guarantee; guarded stop_omp_ready)"
	}

	entry := SupervisorEntry{
		SessionID:      info.ID,
		LaunchID:       info.LaunchID,
		RunID:          info.RunID,
		Harness:        info.Harness,
		Format:         info.Format,
		Dir:            info.Dir,
		SupervisorPID:  info.SupervisorPID,
		ChildPID:       info.PID,
		Started:        info.Started,
		Viewers:        len(info.Clients),
		Unidentified:   info.ID == "",
		NativeVerified: info.NativeVerified,
		Switched:       info.Switched,
		Supervisor:     info.Supervisor.Clone(),
		Evidence:       evidence,
		VersionStatus:  verStatus,
		VersionDetail:  verDetail,
		Eligibility:    "blocked",
	}

	topKind := blockerNone
	addBlocker := func(kind blockerKind, msg string) {
		if msg == "" {
			return
		}
		if kind > topKind {
			topKind = kind
		}
		if !slices.Contains(entry.Blockers, msg) {
			entry.Blockers = append(entry.Blockers, msg)
		}
	}

	// 1. Version evidence & upgrade applicability (never guess).
	switch {
	case legacyOMP:
		// Allowed only if every OMP identity, readiness, lease, editor, argv,
		// and stop_omp_ready check proves safe; version remains explicitly unknown.
	case evidence == broker.EvidenceUnknown:
		addBlocker(blockerLegacy, "legacy supervisor without build version metadata or guarded stop support")
	case !info.Supervisor.HasCapability(broker.CapGuardedStop):
		addBlocker(blockerLegacy, "running supervisor does not advertise guarded upgrade stop support")
	case verStatus == broker.VersionCurrent:
		addBlocker(blockerCurrent, "supervisor is already running the installed ax build")
	case verStatus == broker.VersionAhead:
		addBlocker(blockerAhead, "running supervisor is newer than the installed ax binary; refusing downgrade")
	}

	// 2. Self-hosting and environment guards (fail closed if ancestry unreadable).
	if msg, blocked := checkSelfHosted(info); blocked {
		addBlocker(blockerSelf, msg)
	}
	if strings.TrimSpace(cfg.Shell) != "" {
		addBlocker(blockerManualOnly, "supervisor upgrade with a custom config shell is unsupported")
	}

	// 3. Identity verification.
	if info.ID == "" {
		addBlocker(blockerManualOnly, "supervisor currently has no verified Session ID (identity gap)")
		entry.Recovery = recoveryFor(entry, topKind)
		return entry, nil
	}
	if live.PermissionRestartPending(info.ID) {
		addBlocker(blockerActiveOrDraft, "a permission restart is already in progress for this Session")
	}
	if !mode.skipUpgradeLockCheck && live.SupervisorUpgradePending(info.ID) {
		addBlocker(blockerActiveOrDraft, "a supervisor upgrade is already in progress for this Session")
	}
	if !legacyOMP && !info.NativeVerified {
		addBlocker(blockerActiveOrDraft, "Session native identity is not yet verified by the supervisor")
	}
	if info.Switched {
		addBlocker(blockerManualOnly, "Session switched conversations in-process since launch; cannot safely replay original launch options")
	}

	// 4. Unique saved local Session & resumability.
	var (
		saved          session.Session
		h              config.Harness
		harnessOK      bool
		savedRowOK     bool
		sourcePath     string
		sourceStat     os.FileInfo
		rawArgv        []string
		innerArgv      []string
		preservedModes []string
		managedPlan    nativeCommand
	)
	switch len(savedMatches) {
	case 0:
		addBlocker(blockerManualOnly, "Session has no saved resumable history on disk")
	case 1:
		saved = savedMatches[0]
		if saved.AmbiguousHistory {
			addBlocker(blockerAmbiguous, "ambiguous saved history for this Session; check ax config stores")
		}
		if saved.ObservedOnly {
			addBlocker(blockerManualOnly, "Session is observed-only and cannot be resumed safely")
		}
		if saved.Subagent {
			addBlocker(blockerManualOnly, "subagent Sessions cannot be upgraded directly")
		}
		if saved.LivePane != "" {
			addBlocker(blockerManualOnly, "Session is not backed by saved local history")
		}
		h, harnessOK = harness.LookupConfig(cfg.Harnesses, saved.Harness)
		if !harnessOK || !harnessMatchesSession(h, saved) || h.Format != cmp.Or(info.Format, h.Format) ||
			(info.Harness != "" && info.Harness != h.Name && !(h.Format == "antigravity" && (info.Harness == "antigravity" || info.Harness == "agy"))) {
			harnessOK = false
			addBlocker(blockerManualOnly, "saved Session harness configuration does not match running supervisor")
		} else if !harness.SupportedUpgradeFormat(h.Format) {
			addBlocker(blockerManualOnly, fmt.Sprintf("supervisor upgrade is unsupported for harness format %q", h.Format))
		} else if len(h.ResumeArgv) == 0 {
			addBlocker(blockerManualOnly, fmt.Sprintf("harness %q has no declarative resume_argv configured", h.Name))
		} else if p, st, err := checkUpgradeResumeSource(h, saved, info); err != nil {
			addBlocker(blockerManualOnly, err.Error())
		} else if !saved.AmbiguousHistory && !saved.ObservedOnly && !saved.Subagent && saved.LivePane == "" {
			savedRowOK = true
			sourcePath, sourceStat = p, st
		}
	default:
		addBlocker(blockerAmbiguous, "ambiguous Session ID: multiple saved histories exist across configured stores")
	}

	// 5. Launch options & mode preservation (never expose raw argv in output).
	if savedRowOK && harnessOK {
		rawArgv = live.ProcessArgv(info.PID)
		unwrapped := live.ManagedPermissionArgv(h, rawArgv)
		if len(unwrapped) == 0 || !matchesExpectedHarnessArgv0(unwrapped[0], h) {
			addBlocker(blockerManualOnly, "cannot verify the supervised harness executable and launch arguments")
		} else {
			plan, cleanArgv, modes, err := buildUpgradeResumePlan(cfg, h, saved, info, unwrapped)
			if err != nil {
				addBlocker(blockerManualOnly, err.Error())
			} else {
				innerArgv = cleanArgv
				preservedModes = modes
				managedPlan = plan
				entry.PreservedModes = slices.Clone(modes)
			}
		}
	}

	// 6. Live activity & runtime state (fail closed if runtime state absent).
	if savedRowOK {
		if !hasRT {
			addBlocker(blockerActiveOrDraft, "cannot verify live Session runtime state")
		} else {
			if rt.State != state.Live {
				addBlocker(blockerActiveOrDraft, "Session is not live")
			}
			if rt.Activity != state.Idle {
				addBlocker(blockerActiveOrDraft, "Session is active/working")
			}
			if rt.Waiting != "" {
				addBlocker(blockerActiveOrDraft, fmt.Sprintf("Session is waiting for %s", rt.Waiting))
			}
			if rt.PendingPermission {
				addBlocker(blockerActiveOrDraft, "Session has a pending permission prompt")
			}
			if permissionTurnBusy(saved, info.Started) {
				addBlocker(blockerActiveOrDraft, "Session turn is still active or blocked")
			}
		}
	}

	// 7. Broker PTY readiness, drafts, live feed, and OpenCode prompt proof.
	var (
		ready       broker.ReadyStatus
		readinessOK bool
	)
	if topKind != blockerLegacy {
		st, err := supervisorReadiness(ctx, info.ID, info.RunID)
		if err != nil {
			kind := blockerActiveOrDraft
			if legacyOMP {
				kind = blockerLegacy
			}
			addBlocker(kind, fmt.Sprintf("cannot verify live PTY readiness from supervisor: %v", err))
		} else {
			ready, readinessOK = st, true
			if st.Info.PID != info.PID || st.Info.RunID != info.RunID || st.Info.ID != info.ID {
				readinessOK = false
				addBlocker(blockerActiveOrDraft, "supervisor identity or generation changed during preflight")
			}
			if st.UnsubmittedDraft {
				addBlocker(blockerActiveOrDraft, "Session PTY has an unsubmitted draft or pending input")
			}
			if !st.PTYReady() {
				if !st.ForegroundOK {
					addBlocker(blockerActiveOrDraft, "another foreground process owns the Session PTY")
				} else {
					addBlocker(blockerActiveOrDraft, "interactive harness PTY is not ready")
				}
			}
			if st.FeedPhase != "" && st.FeedPhase != "idle" {
				addBlocker(blockerActiveOrDraft, fmt.Sprintf("harness live feed reports %s", st.FeedPhase))
			}
		}
	}
	if info.Format == "opencode" && topKind != blockerLegacy {
		feedPhase := ""
		if readinessOK {
			feedPhase = ready.FeedPhase
		}
		if err := service.CheckOpenCodePendingPrompts(ctx, info, feedPhase); err != nil {
			addBlocker(blockerActiveOrDraft, err.Error())
		}
	}

	// 8. Live OMP lease and editor/queue checks run ONLY in upgrade preview/apply,
	// never in read-only `ax supervisor status`.
	if len(entry.Blockers) == 0 && savedRowOK && harnessOK && h.Format == "omp" && len(innerArgv) > 0 {
		if mode.liveChecks {
			env := shell.MergeEnv(os.Environ(), managedPlan.Env, managedPlan.UnsetEnv...)
			if err := live.CheckHeldOMPLease(saved.ID, innerArgv[0], managedPlan.Dir, env); err != nil {
				addBlocker(blockerManualOnly, err.Error())
			} else if err := verifyOMPEditorIdle(ctx, saved, info); err != nil {
				addBlocker(blockerActiveOrDraft, err.Error())
			}
		} else {
			entry.PendingChecks = append(entry.PendingChecks, "omp held lease verification", "omp live editor/queue idle check")
		}
	}

	if len(entry.Blockers) == 0 && managedPlan.Managed() && readinessOK && sourceStat != nil && (info.Supervisor != nil || legacyOMP) {
		entry.Eligibility = "preview_required"
		if !mode.liveChecks {
			entry.PendingChecks = append(entry.PendingChecks, "bound preview confirmation token")
			return entry, nil
		}
		token := upgradeConfirmToken(info, info.Supervisor, installed, managedPlan.Dir, innerArgv, managedPlan.Env, managedPlan.UnsetEnv, ready, sourcePath, sourceStat)
		return entry, &upgradePreparedPlan{
			info:           info,
			harness:        h,
			session:        saved,
			rawArgv:        slices.Clone(rawArgv),
			innerArgv:      innerArgv,
			preservedModes: preservedModes,
			managedPlan:    managedPlan,
			expectInputSeq: ready.InputSeq,
			legacyOMP:      legacyOMP,
			confirmToken:   token,
		}
	}

	if topKind == blockerCurrent && len(entry.Blockers) == 1 {
		entry.Eligibility = "up_to_date"
	} else {
		entry.Eligibility = "blocked"
	}
	entry.Recovery = recoveryFor(entry, topKind)
	return entry, nil
}

func checkSelfHosted(info broker.Info) (string, bool) {
	selfPID := os.Getpid()
	if (info.PID > 1 && selfPID == info.PID) || (info.SupervisorPID > 1 && selfPID == info.SupervisorPID) {
		return "cannot upgrade the Session hosting this command; run from a separate shell or terminal", true
	}
	if info.RunID != "" && os.Getenv("AX_MANAGED_RUN_ID") == info.RunID {
		return "cannot upgrade the Session hosting this command; run from a separate shell or terminal", true
	}
	if info.ID != "" && os.Getenv("AX_SESSION_ID") == info.ID {
		return "cannot upgrade the Session hosting this command; run from a separate shell or terminal", true
	}
	ancestors := supervisorCallerAncestors()
	if broker.Available() && os.Getppid() > 1 && len(ancestors) == 0 {
		return "cannot verify caller process ancestry to rule out self-hosted upgrade", true
	}
	if (info.PID > 1 && slices.Contains(ancestors, info.PID)) ||
		(info.SupervisorPID > 1 && slices.Contains(ancestors, info.SupervisorPID)) {
		return "cannot upgrade the Session hosting this command; run from a separate shell or terminal", true
	}
	for _, clientPID := range info.Clients {
		if clientPID > 1 && slices.Contains(ancestors, clientPID) {
			return "cannot upgrade the Session hosting this command; run from a separate shell or terminal", true
		}
	}
	return "", false
}

func checkUpgradeResumeSource(h config.Harness, row session.Session, info broker.Info) (string, os.FileInfo, error) {
	if err := harness.ResumeSupported(h, row); err != nil {
		return "", nil, err
	}
	if row.Subagent || cmp.Or(row.Format, h.Format) != h.Format || !config.DirExists(row.Dir) {
		return "", nil, errors.New("upgrade requires a supported saved Session and an available working directory")
	}
	if info.Dir != "" && service.VerifiedProjectDir(info.Dir, row.Dir) == "" {
		return "", nil, errors.New("saved Session directory disagrees with running supervisor directory")
	}
	var path string
	switch h.Format {
	case "claude", "codex", "grok", "omp", "pi":
		path = row.File
	case "opencode", "antigravity":
		path = row.Database
	default:
		return "", nil, fmt.Errorf("supervisor upgrade is unsupported for harness format %q", h.Format)
	}
	if _, ok := h.TranscriptStore(path); !ok {
		return "", nil, errors.New("upgrade requires a saved Session in a configured local store")
	}
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return "", nil, errors.New("saved Session transcript or database is unavailable")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", nil, err
	}
	if err := f.Close(); err != nil {
		return "", nil, err
	}
	switch h.Format {
	case "omp":
		if row.OMPMoved {
			return "", nil, errors.New("OMP Session moved away; cannot upgrade this copy")
		}
		if id, _ := session.OMPHeader(row.File); id != row.ID {
			return "", nil, fmt.Errorf("OMP transcript no longer identifies Session %q", row.ID)
		}
		if info.RunID != "" && (info.LaunchID != row.ID || live.OMPOwners()[row.ID].PID != info.PID) {
			return "", nil, errors.New("OMP running owner does not match the original Session")
		}
	case "pi":
		if id, omp := session.OMPHeader(row.File); omp || id != row.ID {
			return "", nil, fmt.Errorf("Pi transcript no longer identifies Session %q", row.ID)
		}
		if info.RunID != "" {
			launch, active := live.PiRoute(info.PID)
			if info.LaunchID != row.ID || active != row.ID || launch != info.LaunchID {
				return "", nil, errors.New("Pi running owner does not match the original Session")
			}
		}
	}
	return path, st, nil
}

func buildUpgradeResumePlan(cfg config.Config, h config.Harness, s session.Session, info broker.Info, runningArgv []string) (nativeCommand, []string, []string, error) {
	filtered, ok := harness.FilterUpgradeArgs(h.Format, s.ID, s.File, runningArgv[1:])
	if !ok {
		return nativeCommand{}, nil, nil, errors.New("cannot preserve this process's launch options; nothing stopped")
	}
	flag, binding, target := upgradeResumeSelector(h.Format, s)
	if len(h.ResumeArgv) < 3 || h.ResumeArgv[1] != flag || h.ResumeArgv[2] != binding ||
		target == "" || strings.HasPrefix(target, "-") {
		return nativeCommand{}, nil, nil, errors.New("upgrade requires a direct, exact Session selector in resume_argv; nothing stopped")
	}
	empty := ""
	plan, err := resumePlan(h, s, &empty)
	if err != nil {
		return nativeCommand{}, nil, nil, err
	}
	if len(plan.Argv) < 3 || plan.Argv[1] != flag || plan.Argv[2] != target {
		return nativeCommand{}, nil, nil, errors.New("resume_argv did not select the saved Session; nothing stopped")
	}
	// Everything after the selector must be AX's own injected options or
	// match the selector-free, allowlisted options of the live invocation.
	staticBase := plan.Argv[3:]
	if h.Format == "codex" && len(staticBase) >= 2 && staticBase[0] == "-c" && staticBase[1] == "check_for_update_on_startup=false" {
		staticBase = staticBase[2:]
	}
	if h.Format == "opencode" && len(staticBase) > 0 && staticBase[0] == "--standalone" {
		staticBase = staticBase[1:]
	}
	if len(filtered.Extra) < len(staticBase) || !slices.Equal(staticBase, filtered.Extra[:len(staticBase)]) {
		return nativeCommand{}, nil, nil, errors.New("resume_argv options changed since launch; nothing stopped")
	}
	extra := filtered.Extra[len(staticBase):]
	isolated := s.Isolated || filtered.Isolated
	if h.Format == "opencode" && filtered.Isolated && !slices.Contains(plan.Argv, "--standalone") {
		plan.Argv = append(plan.Argv, "--standalone")
	}
	plan.Argv = append(plan.Argv, extra...)
	if !harness.InteractiveCommand(h, plan.Argv) {
		return nativeCommand{}, nil, nil, errors.New("reconstructed resume command is not interactive")
	}
	if overlay, hasOverlay := harness.ObserveStateWithConfig(cfg, s, info.PID, info.Started); hasOverlay && overlay.HasYolo {
		planYolo := state.IsYolo(nativeShellCommand(plan.Argv))
		if overlay.Yolo != planYolo {
			return nativeCommand{}, nil, nil, errors.New("permission mode changed in-place after launch and differs from launch arguments; cannot prove exact mode preservation")
		}
	}
	innerArgv := slices.Clone(plan.Argv)
	modes := describePreservedModes(h, filtered.Extra, isolated, innerArgv)
	managedPlan, err := harness.ManagedPlan(h, s.ID, plan)
	if err != nil {
		return nativeCommand{}, nil, nil, err
	}
	if !managedPlan.Managed() {
		return nativeCommand{}, nil, nil, errors.New("resume plan is not an interactive managed launch")
	}
	if err := managedPlan.CheckManagedExecutable(); err != nil {
		return nativeCommand{}, nil, nil, fmt.Errorf("resume executable unavailable: %w", err)
	}
	return managedPlan, innerArgv, modes, nil
}

// describePreservedModes builds a safe, redacted explanation of preserved
// harness modes and option categories without exposing raw flag values
// (such as system prompts, config files, directories, or tool lists).
func describePreservedModes(h config.Harness, extra []string, isolated bool, innerArgv []string) []string {
	var modes []string
	add := func(label string) {
		if label != "" && !slices.Contains(modes, label) {
			modes = append(modes, label)
		}
	}

	if h.Format == "omp" {
		policy, count := live.OMPApproval(extra)
		switch {
		case count > 0 && slices.Contains([]string{"yolo", "always-ask", "always-ask-cached", "write"}, policy):
			add("approval mode: " + policy)
		case count > 0:
			add("approval mode preserved")
		default:
			add("approval mode: default")
		}
	} else if h.AlwaysYOLO && h.GuardedPermissions == "" {
		add("permission mode: native default")
	} else if state.IsYolo(nativeShellCommand(innerArgv)) {
		add("permission mode: yolo")
	} else if hasExplicitPermissionFlag(extra) {
		add("permission mode: guarded")
	} else {
		add("permission mode: default")
	}

	if h.Format == "opencode" && isolated {
		add("isolation: standalone")
	}

	classifyFlag := func(flag string) {
		switch flag {
		case "--approval-mode", "--auto-approve", "--dangerously-skip-permissions",
			"--allow-dangerously-skip-permissions", "--permission-mode", "--sandbox", "-s",
			"--ask-for-approval", "-a", "--dangerously-bypass-approvals-and-sandbox",
			"--approve-for-me", "--full-auto", "--auto", "--always-approve":
		case "--model", "-m", "--models", "--provider", "--smol", "--slow", "--plan", "--preset":
			add("model settings")
		case "--thinking", "--effort", "--reasoning-effort", "--service-tier", "--hide-thinking", "--external-thinking":
			add("reasoning/thinking settings")
		case "--tools", "--allowedTools", "--allowed-tools", "--allow", "--no-tools":
			add("tool settings")
		case "--system-prompt", "--system-prompt-template", "--append-system-prompt":
			add("system prompt (redacted)")
		case "--add-dir", "--project", "--worktree":
			add("workspace paths (redacted)")
		case "--config", "--extension", "-e", "--hook", "--skill", "--skills",
			"--only-mcp", "--no-extensions", "--no-skills", "--no-rules", "--no-context-files", "--no-mcp":
			add("extension/config options (redacted)")
		default:
			add("interactive options")
		}
	}

	if h.Format == "omp" {
		for rest := extra; len(rest) > 0; {
			name, _, n := live.OMPOption(rest)
			if n == 0 {
				break
			}
			classifyFlag(name)
			rest = rest[n:]
		}
	} else {
		for i := 0; i < len(extra); i++ {
			flag, _, inline := strings.Cut(extra[i], "=")
			if !strings.HasPrefix(flag, "-") {
				continue
			}
			classifyFlag(flag)
			if !inline && isValueOptionFlag(flag) && i+1 < len(extra) {
				i++
			}
		}
	}
	add("same Session ID, working directory, store, and history")
	return modes
}

func isValueOptionFlag(flag string) bool {
	switch flag {
	case "--model", "-m", "--effort", "--reasoning-effort", "--agent", "--add-dir",
		"--tools", "--allowedTools", "--allowed-tools", "--allow", "--project",
		"--permission-mode", "--sandbox", "-s", "--ask-for-approval", "-a",
		"--mode", "--provider", "--thinking", "--system-prompt", "--append-system-prompt":
		return true
	}
	return false
}

func hasExplicitPermissionFlag(args []string) bool {
	for i := 0; i < len(args); i++ {
		flag, _, inline := strings.Cut(args[i], "=")
		switch flag {
		case "--permission-mode", "--sandbox", "-s", "--ask-for-approval", "-a",
			"--auto", "--dangerously-skip-permissions", "--allow-dangerously-skip-permissions":
			return true
		}
		if !inline && isValueOptionFlag(flag) && i+1 < len(args) {
			i++
		}
	}
	return false
}

// A launch selector, interactive picker or "most recent" command is not a
// pinned cold resume. Check both the declarative binding and its expansion.
func upgradeResumeSelector(format string, s session.Session) (flag, binding, target string) {
	switch format {
	case "claude", "omp":
		return "--resume", "{transcript}", s.File
	case "pi":
		return "--session", "{transcript}", s.File
	case "codex":
		return "resume", "{id}", s.ID
	case "opencode":
		return "--session", "{id}", s.ID
	case "grok":
		return "--resume", "{id}", s.ID
	case "antigravity":
		return "--conversation", "{id}", s.ID
	default:
		return "", "", ""
	}
}

func upgradeRestartRow(cfg config.Config, h config.Harness, selected session.Session, runID string) (session.Session, error) {
	var current session.Session
	for _, row := range session.IndexSaved(cfg) {
		if row.Host != "" || row.ID != selected.ID {
			continue
		}
		if current.ID != "" {
			return session.Session{}, service.ErrAmbiguousID
		}
		current = row
	}
	if current.ID == "" || !harnessMatchesSession(h, current) || current.File != selected.File ||
		current.Database != selected.Database || current.Dir != selected.Dir || current.Isolated != selected.Isolated {
		return session.Session{}, errManagedChanged
	}
	info, managed, err := service.LocalManaged(current)
	if err != nil || managed != (runID != "") || info.RunID != runID {
		return session.Session{}, errManagedChanged
	}
	_, _, err = checkUpgradeResumeSource(h, current, broker.Info{})
	return current, err
}

func upgradeConfirmToken(
	info broker.Info,
	from *broker.SupervisorMeta,
	to broker.SupervisorMeta,
	dir string,
	innerArgv, env, unsetEnv []string,
	ready broker.ReadyStatus,
	sourcePath string,
	sourceStat os.FileInfo,
) string {
	sortedEnv := slices.Clone(env)
	slices.Sort(sortedEnv)
	sortedUnset := slices.Clone(unsetEnv)
	slices.Sort(sortedUnset)
	lastInput := ""
	if !ready.LastInputAt.IsZero() {
		lastInput = ready.LastInputAt.UTC().Format(time.RFC3339Nano)
	}
	payload := struct {
		SessionID     string                 `json:"session_id"`
		RunID         string                 `json:"run_id"`
		SupervisorPID int                    `json:"supervisor_pid"`
		ChildPID      int                    `json:"child_pid"`
		Harness       string                 `json:"harness"`
		Format        string                 `json:"format"`
		Dir           string                 `json:"dir"`
		From          *broker.SupervisorMeta `json:"from,omitempty"`
		To            broker.SupervisorMeta  `json:"to"`
		Argv          []string               `json:"argv"`
		Env           []string               `json:"env"`
		UnsetEnv      []string               `json:"unset_env"`
		InputSeq      uint64                 `json:"input_seq"`
		LastInputAt   string                 `json:"last_input_at,omitempty"`
		SourcePath    string                 `json:"source_path"`
		SourceSize    int64                  `json:"source_size"`
		SourceModTime string                 `json:"source_mod_time"`
	}{
		SessionID:     info.ID,
		RunID:         info.RunID,
		SupervisorPID: info.SupervisorPID,
		ChildPID:      info.PID,
		Harness:       info.Harness,
		Format:        info.Format,
		Dir:           dir,
		From:          from,
		To:            to,
		Argv:          innerArgv,
		Env:           sortedEnv,
		UnsetEnv:      sortedUnset,
		InputSeq:      ready.InputSeq,
		LastInputAt:   lastInput,
		SourcePath:    sourcePath,
		SourceSize:    sourceStat.Size(),
		SourceModTime: sourceStat.ModTime().UTC().Format(time.RFC3339Nano),
	}
	b, _ := json.Marshal(payload)
	sum := sha256.Sum256(b)
	return "upg-" + hex.EncodeToString(sum[:8])
}

func recoveryFor(entry SupervisorEntry, kind blockerKind) string {
	id := cmp.Or(entry.SessionID, "<id>")
	switch kind {
	case blockerNone, blockerCurrent:
		return ""
	case blockerLegacy:
		return manualRestartRecovery(id, true)
	case blockerSelf:
		return fmt.Sprintf("Run 'ax supervisor upgrade %s --run-id %s' from a separate shell or terminal outside this Session.", id, entry.RunID)
	case blockerAhead:
		return "Update the installed ax binary to match or exceed the running supervisor version instead of downgrading."
	case blockerAmbiguous:
		return "Resolve duplicate saved histories first (check 'ax config stores'), then re-run 'ax supervisor status'."
	case blockerActiveOrDraft:
		return fmt.Sprintf("Finish any active turn or prompt and submit or clear any draft in 'ax attach %s', then re-run 'ax supervisor status %s'.", id, id)
	default:
		return manualRestartRecovery(id, false)
	}
}

func manualRestartRecovery(id string, legacy bool) string {
	prefix := "Cannot prove a safe automated cold resume."
	if legacy {
		prefix = "Legacy supervisor cannot be upgraded automatically because it lacks verified guarded-stop support."
	}
	return fmt.Sprintf("%s Attach with 'ax attach %s', finish any active turn, copy unsaved drafts, confirm resumable history, quit the harness normally (Ctrl+] only detaches), verify stopped in 'ax list --all --json', then resume once with 'ax attach %s' (or 'ax attach --detach %s').", prefix, id, id, id)
}

func unmanagedRecovery(id string) string {
	return fmt.Sprintf("Check 'ax supervisor status' and 'ax list --all --json'. Stopped Sessions start on the installed supervisor automatically when resumed with 'ax attach %s'.", id)
}

func postStopNotStartedRecovery(id string) string {
	return fmt.Sprintf("Old supervisor stopped cleanly, but no replacement supervisor started. Do NOT kill anything; check 'ax supervisor status %s' and 'ax list --all --json', and if stopped resume once with 'ax attach %s' (or 'ax attach --detach %s').", id, id, id)
}

func postStartVerifyRecovery(id, newRunID string) string {
	return fmt.Sprintf("Replacement supervisor started (%s) but verification did not complete. Do NOT start a second copy; inspect with 'ax inspect %s --json' and 'ax supervisor status %s'.", newRunID, id, id)
}

func firstBlocker(blockers []string, fallback string) string {
	if len(blockers) > 0 {
		return blockers[0]
	}
	return fallback
}
