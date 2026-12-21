package service

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/agentswitch-org/ax/internal/wire"
	"github.com/google/uuid"
)

const defaultRestoreStagger = 150 * time.Millisecond

// RestoreConfidence describes how a dead Session was matched to a mux Target/pane.
type RestoreConfidence string

const (
	RestoreExact    RestoreConfidence = "exact"
	RestoreInferred RestoreConfidence = "inferred"
)

// RestoreActionKind describes how a dead Session will be relaunched.
type RestoreActionKind string

const (
	RestoreInPlace     RestoreActionKind = "in_place"
	RestoreSplitTarget RestoreActionKind = "split_target"
	RestoreNewWindow   RestoreActionKind = "new_window"
)

// RestoreOptions parameterizes planning and executing a full post-restart restore.
// Nil boolean pointers default to true so bare `ax restore` performs a full
// restore matching the pre-crash state.
type RestoreConfirmation struct {
	SessionID      string            `json:"session_id"`
	Action         RestoreActionKind `json:"action,omitempty"`
	Target         TargetLocation    `json:"target,omitempty"`
	PaneID         string            `json:"pane_id,omitempty"`
	PaneIndex      int               `json:"pane_index,omitempty"`
	Yolo           bool              `json:"yolo"`
	Subagent       bool              `json:"subagent,omitempty"`
	PriorInstance  string            `json:"prior_instance,omitempty"`
	RemoteEndpoint string            `json:"remote_endpoint,omitempty"`
}

type RestoreOptions struct {
	Host                string                `json:"host,omitempty"`
	Scope               string                `json:"scope,omitempty"`
	SessionName         string                `json:"session_name,omitempty"`
	Target              string                `json:"target,omitempty"`
	IncludeInfer        *bool                 `json:"include_infer,omitempty"`
	CreateMissing       *bool                 `json:"create_missing,omitempty"`
	PreserveYolo        *bool                 `json:"preserve_yolo,omitempty"`
	IncludeRemote       *bool                 `json:"include_remote,omitempty"`
	IncludeSubagents    *bool                 `json:"include_subagents,omitempty"`
	ActiveMuxOnly       bool                  `json:"active_mux_only,omitempty"`
	StaggerMS           int                   `json:"stagger_ms,omitempty"`
	SessionIDs          []string              `json:"session_ids,omitempty"`
	Confirmed           []RestoreConfirmation `json:"confirmed,omitempty"`
	VerifiedRemoteHosts map[string]bool       `json:"-"`
	SkipRemoteRefresh   bool                  `json:"-"`
}

// RestoreEntry represents one restorable Session and its target mux pane/window.
type RestoreEntry struct {
	SessionID      string            `json:"session_id"`
	Harness        string            `json:"harness,omitempty"`
	Title          string            `json:"title,omitempty"`
	Dir            string            `json:"dir,omitempty"`
	Host           string            `json:"host,omitempty"`
	RemoteEndpoint string            `json:"remote_endpoint,omitempty"`
	Yolo           bool              `json:"yolo,omitempty"`
	Subagent       bool              `json:"subagent,omitempty"`
	Parent         string            `json:"parent,omitempty"`
	Action         RestoreActionKind `json:"action"`
	Confidence     RestoreConfidence `json:"confidence"`
	Reason         string            `json:"reason,omitempty"`
	Target         TargetLocation    `json:"target"`
	PaneID         string            `json:"pane_id,omitempty"`
	PaneIndex      int               `json:"pane_index"`
	PanePID        int               `json:"-"`
	SavedLocation  TargetLocation    `json:"saved_location,omitempty"`
	PriorInstance  string            `json:"prior_instance,omitempty"`
}

// RestoreSkipped explains why a candidate pane or Session was not scheduled.
type RestoreSkipped struct {
	SessionID string         `json:"session_id,omitempty"`
	Harness   string         `json:"harness,omitempty"`
	Title     string         `json:"title,omitempty"`
	Target    TargetLocation `json:"target,omitempty"`
	PaneID    string         `json:"pane_id,omitempty"`
	Reason    string         `json:"reason"`
}

// RestorePlan is the dry-run plan computed before touching any mux panes.
type RestorePlan struct {
	Mux             string           `json:"mux"`
	CurrentInstance string           `json:"current_instance,omitempty"`
	PriorInstance   string           `json:"prior_instance,omitempty"`
	Restorable      []RestoreEntry   `json:"restorable"`
	Skipped         []RestoreSkipped `json:"skipped,omitempty"`
	scope           string
	scopeSig        string
	memberScopes    map[string]string
}

// RestoreOutcome records the execution result for a single planned entry.
type RestoreOutcome struct {
	Entry  RestoreEntry `json:"entry"`
	Status string       `json:"status"` // "restored", "skipped", "error"
	Error  string       `json:"error,omitempty"`
}

// RestoreResult summarizes a completed Restore run.
type RestoreResult struct {
	Plan     RestorePlan      `json:"plan"`
	Restored int              `json:"restored"`
	Skipped  int              `json:"skipped"`
	Failed   int              `json:"failed"`
	Outcomes []RestoreOutcome `json:"outcomes"`
}

// SnapshotOccupancyResult reports how many live pane bindings were persisted.
type SnapshotOccupancyResult struct {
	Scope   string `json:"scope"`
	Targets int    `json:"targets"`
	Panes   int    `json:"panes"`
}

// BoolPtr returns a pointer to v for populating RestoreOptions fields.
func BoolPtr(v bool) *bool { return &v }

func optBool(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

// recordLivePaneOccupancy enriches live Inventory windows with each active
// Session's harness name and YOLO permission mode before RememberLocations
// persists the occupancy snapshot to disk.
func recordLivePaneOccupancy(inv *mux.Inventory, sessions []session.Session, runtimes map[string]state.Runtime) {
	if inv == nil {
		return
	}
	now := time.Now().UTC()
	byKey := make(map[string]session.Session, len(sessions))
	for _, s := range sessions {
		if s.LivePane == "" {
			byKey[session.Key(s)] = s
		}
	}
	for key, pane := range inv.LiveSessions {
		if !pane.Location.IsTarget() || adopt.IsNativeID(key) {
			continue
		}
		var hName string
		var yolo bool
		if s, ok := byKey[key]; ok {
			hName = s.Harness
			if rt, ok := runtimes[key]; ok {
				yolo = rt.Yolo
			}
		} else if strings.Contains(key, "/") {
			// Remote SSH-attached pane (host/id).
			hName = "ssh"
			if rt, ok := runtimes[key]; ok {
				yolo = rt.Yolo
			}
		} else {
			continue
		}
		inv.RecordPaneBinding(pane, key, hName, yolo, now)
	}
}

// SnapshotOccupancy captures the current live mux pane -> Session bindings
// (including harness and YOLO state) and persists them immediately. Designed
// for on-demand snapshots and tmux-resurrect save hooks.
func (s *Service) SnapshotOccupancy(ctx context.Context) (SnapshotOccupancyResult, error) {
	if err := ctx.Err(); err != nil {
		return SnapshotOccupancyResult{}, err
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return SnapshotOccupancyResult{}, err
	}
	if m == nil || !m.Active() {
		return SnapshotOccupancyResult{}, fmt.Errorf("%w: no active multiplexer", ErrInvalidInput)
	}
	sessions := s.indexFn(cfg)
	sessions, locators, inv, invErr := adopt.Discover(m, sessions, cfg.HarnessNames())
	if invErr != nil {
		return SnapshotOccupancyResult{}, invErr
	}
	if inv == nil || inv.Scope == "" {
		return SnapshotOccupancyResult{}, fmt.Errorf("%w: multiplexer inventory unavailable", ErrInvalidInput)
	}
	panePIDs := map[string]int{}
	for id, p := range inv.LiveSessions {
		if p.PID > 0 {
			panePIDs[id] = p.PID
		}
	}
	runtimes := state.ComputeWithOwners(sessions, locators, panePIDs)
	recordLivePaneOccupancy(inv, sessions, runtimes)
	if _, err := mux.RememberLocations(*inv); err != nil {
		return SnapshotOccupancyResult{}, err
	}
	targets, panes := 0, 0
	for _, rec := range inv.Windows {
		if len(rec.Panes) > 0 {
			targets++
			panes += len(rec.Panes)
		}
	}
	return SnapshotOccupancyResult{Scope: inv.Scope, Targets: targets, Panes: panes}, nil
}

// PlanRestore inspects the live mux inventory and persisted Location history
// from prior mux server Instances to build a deterministic restore plan.
func (s *Service) PlanRestore(ctx context.Context, opts RestoreOptions) (RestorePlan, error) {
	if err := ctx.Err(); err != nil {
		return RestorePlan{}, err
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return RestorePlan{}, err
	}
	plan := RestorePlan{Mux: mux.BackendName(m, cfg)}
	if m == nil || !m.Active() {
		if opts.ActiveMuxOnly {
			return plan, nil
		}
		// Allow planning against tmux history even if tmux hasn't been started yet
		// when CreateMissing is enabled.
		m = mux.EnsureForLaunch(m, cfg)
		if m == nil {
			return plan, fmt.Errorf("%w: no multiplexer available", ErrInvalidInput)
		}
		plan.Mux = mux.BackendName(m, cfg)
	}

	sessions := s.indexFn(cfg)
	sessions, locators, inv, invErr := adopt.Discover(m, sessions, cfg.HarnessNames())
	if invErr != nil {
		return plan, invErr
	}
	return s.PlanRestoreFrom(ctx, cfg, m, sessions, locators, inv, opts)
}

func (s *Service) onlinePeerSnapshotLocked(h config.Host) ([]session.Session, bool) {
	if s.peers == nil || h.Name == "" {
		return nil, false
	}
	e := s.peers.entries[h.Name]
	if e == nil || e.status != "online" || e.suppressed == "self" || e.suppressed == "duplicate" {
		return nil, false
	}
	now := time.Now()
	if e.lastFetched.IsZero() || e.nextRefresh.IsZero() {
		return nil, false
	}
	if h.Transport != relayTransportMarker {
		if now.After(e.nextRefresh) || now.Sub(e.lastFetched) > peerRefreshInterval {
			return nil, false
		}
		if e.ownerKind != "" && e.ownerKind != "ssh" {
			return nil, false
		}
		if e.ownerTarget != "" && e.ownerTarget != sshTargetKey(h) {
			return nil, false
		}
	}
	return slices.Clone(e.sessions), true
}

func (s *Service) onlinePeerState(cfg config.Config) (map[string]bool, []session.Session) {
	if s.peers == nil {
		return nil, nil
	}
	hosts := hostreg.Merge(cfg.Hosts)
	if len(hosts) == 0 {
		return nil, nil
	}
	online := map[string]bool{}
	var sessions []session.Session
	s.peers.mu.Lock()
	for _, h := range hosts {
		if ss, ok := s.onlinePeerSnapshotLocked(h); ok {
			online[h.Name] = true
			sessions = append(sessions, ss...)
		}
	}
	s.peers.mu.Unlock()
	return online, sessions
}

func (s *Service) ensureRemotePeerHostForRestore(ctx context.Context, cfg config.Config, hostByName map[string]config.Host, hostName string, allowRefresh bool) ([]session.Session, bool) {
	if s.peers == nil || hostName == "" {
		return nil, false
	}
	target, found := hostByName[hostName]
	if !found {
		return nil, false
	}
	relayOwned := false
	if s.relay != nil {
		s.relay.mu.RLock()
	}
	s.peers.mu.Lock()
	ss, ok := s.onlinePeerSnapshotLocked(target)
	if !ok && target.Transport != relayTransportMarker {
		if s.relayOwnsHostLocked(cfg, nil, target.Name) {
			relayOwned = true
		} else if e := s.peers.entries[target.Name]; e != nil && e.ownerKind == "relay" {
			relayOwned = true
		} else if allowRefresh && e != nil && e.ownerKind == "ssh" && e.ownerTarget != "" && e.ownerTarget != sshTargetKey(target) {
			s.peers.entries[target.Name] = &peerSnapshot{
				ownerKind:   "ssh",
				ownerTarget: sshTargetKey(target),
				ownerGen:    e.ownerGen + 1,
			}
		}
	}
	s.peers.mu.Unlock()
	if s.relay != nil {
		s.relay.mu.RUnlock()
	}
	if ok {
		return ss, true
	}
	if !allowRefresh {
		return nil, false
	}
	if relayOwned {
		fetch := s.fetchPeerFn
		if fetch == nil {
			fetch = defaultFetchPeer
		}
		rep, err := fetch(ctx, target)
		if err != nil || rep.SchemaVersion < wire.MinSchemaVersion || rep.SchemaVersion > wire.SchemaVersion {
			return nil, false
		}
		unpacked, _, _ := unpackPeerReport(target.Name, rep)
		return unpacked, true
	}
	if !s.refreshPeerNow(ctx, target) {
		return nil, false
	}
	s.peers.mu.Lock()
	ss, ok = s.onlinePeerSnapshotLocked(target)
	s.peers.mu.Unlock()
	return ss, ok
}

func isKnownBuiltinHarnessFormat(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "claude", "codex", "opencode", "pi", "omp", "grok", "agy", "antigravity":
		return true
	}
	return false
}

func remoteSessionResumeSupported(cfg config.Config, harnessByName map[string]config.Harness, sess session.Session) error {
	if format := strings.TrimSpace(sess.Format); format != "" {
		return harness.ResumeSupported(config.Harness{Name: cmp.Or(sess.Harness, format), Format: format}, sess)
	}
	hName := strings.TrimSpace(sess.Harness)
	if hName == "" {
		if sess.Subagent {
			return fmt.Errorf("cannot verify standalone subagent resume for session %s with unknown harness", sess.ID)
		}
		return nil
	}
	if sess.Host != "" {
		if isKnownBuiltinHarnessFormat(hName) {
			return harness.ResumeSupported(config.Harness{Name: hName, Format: strings.ToLower(hName)}, sess)
		}
		if sess.Subagent {
			return fmt.Errorf("cannot verify standalone subagent resume for remote harness %q without format", hName)
		}
		return nil
	}
	hc, ok := harnessByName[hName]
	if !ok {
		if looked, found := harness.LookupConfig(cfg.Harnesses, hName); found {
			hc, ok = looked, true
		}
	}
	if !ok {
		if isKnownBuiltinHarnessFormat(hName) {
			hc = config.Harness{Name: hName, Format: strings.ToLower(hName)}
		} else if sess.Subagent {
			return fmt.Errorf("cannot verify standalone subagent resume for unknown harness %q", hName)
		} else {
			return nil
		}
	}
	return harness.ResumeSupported(hc, sess)
}

// PlanRestoreFrom computes a RestorePlan using an already-fetched mux inventory
// and session index, avoiding redundant tmux/transcript scans in interactive UIs.
func (s *Service) PlanRestoreFrom(
	ctx context.Context,
	cfg config.Config,
	m mux.Multiplexer,
	sessions []session.Session,
	locators map[string]string,
	inv *mux.Inventory,
	opts RestoreOptions,
) (RestorePlan, error) {
	if err := ctx.Err(); err != nil {
		return RestorePlan{}, err
	}
	plan := RestorePlan{Mux: mux.BackendName(m, cfg)}
	if inv == nil || inv.Scope == "" {
		return plan, nil
	}
	plan.scope = inv.Scope
	plan.scopeSig = inv.ScopeSignature()
	plan.memberScopes = inv.MemberScopes()

	records, err := mux.EditLocationHistoryWithScopes(inv.Scope, plan.memberScopes, nil)
	if err != nil {
		return plan, err
	}

	includeInfer := optBool(opts.IncludeInfer, true)
	createMissing := optBool(opts.CreateMissing, true)
	preserveYolo := optBool(opts.PreserveYolo, true)
	includeRemote := optBool(opts.IncludeRemote, true)
	includeSubagents := optBool(opts.IncludeSubagents, false)

	scope := strings.ToLower(strings.TrimSpace(opts.Scope))
	if scope == "" {
		switch {
		case strings.TrimSpace(opts.Target) != "":
			scope = "target"
		case strings.TrimSpace(opts.SessionName) != "":
			scope = "session"
		default:
			scope = "all"
		}
	}
	switch scope {
	case "all":
	case "here":
		if !inv.Origin.IsTarget() {
			return plan, fmt.Errorf("%w: --here requires running inside a live mux Target", ErrInvalidInput)
		}
	case "session":
		if strings.TrimSpace(opts.SessionName) == "" {
			return plan, fmt.Errorf("%w: session scope requires session_name", ErrInvalidInput)
		}
	case "target":
		if strings.TrimSpace(opts.Target) == "" {
			return plan, fmt.Errorf("%w: target scope requires target", ErrInvalidInput)
		}
	default:
		return plan, fmt.Errorf("%w: unknown restore scope %q", ErrInvalidInput, scope)
	}
	targetSessFilter, targetWinFilter := parseTargetFilter(opts.Target)

	// Build session index and live sets.
	sessionByKey := make(map[string]session.Session, len(sessions))
	remoteSessions := map[string]session.Session{}
	verifiedRemoteHosts := map[string]bool{}
	for hostName, ok := range opts.VerifiedRemoteHosts {
		if ok && hostName != "" {
			verifiedRemoteHosts[hostName] = true
		}
	}
	if onlinePeers, cachedPeerSessions := s.onlinePeerState(cfg); len(onlinePeers) > 0 {
		for hostName := range onlinePeers {
			verifiedRemoteHosts[hostName] = true
		}
		for _, sess := range cachedPeerSessions {
			if sess.LivePane == "" && sess.Host != "" {
				remoteSessions[session.Key(sess)] = sess
			}
		}
	}
	harnessByName := make(map[string]config.Harness, len(cfg.Harnesses))
	harnessNames := cfg.HarnessNames()
	for _, h := range cfg.Harnesses {
		harnessByName[h.Name] = h
	}
	for _, sess := range sessions {
		if sess.LivePane != "" {
			continue
		}
		if sess.Host != "" {
			verifiedRemoteHosts[sess.Host] = true
			remoteSessions[session.Key(sess)] = sess
			continue
		}
		sessionByKey[session.Key(sess)] = sess
	}
	hostByName := map[string]config.Host{}
	for _, h := range hostreg.Merge(cfg.Hosts) {
		hostByName[h.Name] = h
	}
	selectedFilter := map[string]bool{}
	for _, id := range opts.SessionIDs {
		if id = strings.TrimSpace(id); id != "" {
			selectedFilter[id] = true
		}
	}
	confirmedBySession := map[string]RestoreConfirmation{}
	confirmedPaneIDs := map[string]bool{}
	if opts.Confirmed != nil {
		for _, c := range opts.Confirmed {
			if id := strings.TrimSpace(c.SessionID); id != "" {
				if len(opts.SessionIDs) == 0 {
					selectedFilter[id] = true
				}
				confirmedBySession[id] = c
				if c.PaneID != "" {
					confirmedPaneIDs[c.PaneID] = true
				}
			}
		}
	}
	attemptedRemoteRefresh := map[string]bool{}

	liveKeys := map[string]bool{}
	paneSessionsByLocator := map[string][]string{}
	for k := range inv.LiveSessions {
		liveKeys[k] = true
	}
	for k, loc := range locators {
		if loc != "" {
			liveKeys[k] = true
			paneSessionsByLocator[loc] = append(paneSessionsByLocator[loc], k)
		}
	}
	for k := range live.LiveIDs() {
		liveKeys[k] = true
	}

	// Group live windows and panes by mux owner (supports both standalone tmux
	// and composite multi-mux setups).
	liveTargetsByOwner := map[string][]mux.LocationRecord{}
	liveInstancesByOwner := map[string]map[string]bool{}
	seenInCurrentByOwner := map[string]map[string]bool{}
	panesByTarget := map[string][]mux.Pane{}
	deadPanesByTarget := map[string][]mux.Pane{}

	for _, p := range inv.Panes {
		if p.Location.IsTarget() {
			k := p.Location.Key()
			panesByTarget[k] = append(panesByTarget[k], p)
		}
	}
	for _, p := range inv.DeadPanes {
		if p.Location.IsTarget() {
			p.Dead = true
			k := p.Location.Key()
			deadPanesByTarget[k] = append(deadPanesByTarget[k], p)
		}
	}
	for k := range panesByTarget {
		slices.SortFunc(panesByTarget[k], func(a, b mux.Pane) int {
			return cmp.Or(cmp.Compare(a.PaneIndex, b.PaneIndex), strings.Compare(a.ID, b.ID))
		})
	}
	for k := range deadPanesByTarget {
		slices.SortFunc(deadPanesByTarget[k], func(a, b mux.Pane) int {
			return cmp.Or(cmp.Compare(a.PaneIndex, b.PaneIndex), strings.Compare(a.ID, b.ID))
		})
	}

	recordHasOnlyForeignEndpoint := func(rec mux.LocationRecord, id string) bool {
		hostName, _, isRem := strings.Cut(id, "/")
		if !isRem || hostName == "" {
			return false
		}
		hc, hasHost := hostByName[hostName]
		sawForID := false
		for _, pr := range rec.Panes {
			if pr.SessionID != id {
				continue
			}
			sawForID = true
			if pr.Endpoint == "" {
				return false
			}
			if hasHost && mux.RemoteEndpointTagMatches(hc, pr.Endpoint, pr.Cwd) {
				return false
			}
		}
		if eps := rec.AgentEndpoints[id]; len(eps) > 0 {
			sawForID = true
			for _, ep := range eps {
				if ep == "" {
					return false
				}
				if hasHost && mux.RemoteEndpointTagMatches(hc, ep, rec.Dirs...) {
					return false
				}
			}
		}
		return sawForID
	}

	for _, rec := range inv.Windows {
		if !rec.IsTarget() {
			continue
		}
		owner := muxOwnerOf(inv.Scope, rec.Location)
		liveTargetsByOwner[owner] = append(liveTargetsByOwner[owner], rec)
		if liveInstancesByOwner[owner] == nil {
			liveInstancesByOwner[owner] = map[string]bool{}
		}
		if rec.Instance != "" {
			liveInstancesByOwner[owner][rec.Instance] = true
		}
		if seenInCurrentByOwner[owner] == nil {
			seenInCurrentByOwner[owner] = map[string]bool{}
		}
		for _, id := range rec.Agents {
			if !recordHasOnlyForeignEndpoint(rec, id) {
				seenInCurrentByOwner[owner][id] = true
			}
		}
		for _, id := range rec.Latest {
			if !recordHasOnlyForeignEndpoint(rec, id) {
				seenInCurrentByOwner[owner][id] = true
			}
		}
		for _, pr := range rec.Panes {
			if !recordHasOnlyForeignEndpoint(rec, pr.SessionID) {
				seenInCurrentByOwner[owner][pr.SessionID] = true
			}
		}
	}
	// Also include persisted records from the current instance in seenInCurrent
	// so sessions that ran and cleanly exited on the current instance are never
	// re-offered from a previous dead instance.
	for _, rec := range records {
		if !rec.IsTarget() || rec.Instance == "" {
			continue
		}
		owner := muxOwnerOf(inv.Scope, rec.Location)
		if liveInstancesByOwner[owner][rec.Instance] {
			if seenInCurrentByOwner[owner] == nil {
				seenInCurrentByOwner[owner] = map[string]bool{}
			}
			for _, id := range rec.Agents {
				if !recordHasOnlyForeignEndpoint(rec, id) {
					seenInCurrentByOwner[owner][id] = true
				}
			}
			for _, id := range rec.Latest {
				if !recordHasOnlyForeignEndpoint(rec, id) {
					seenInCurrentByOwner[owner][id] = true
				}
			}
		}
	}

	// Group persisted records from prior instances by owner -> instance.
	priorByOwner := map[string]map[string][]mux.LocationRecord{}
	for _, rec := range records {
		if !rec.IsTarget() || rec.Instance == "" {
			continue
		}
		owner := muxOwnerOf(inv.Scope, rec.Location)
		if liveInstancesByOwner[owner][rec.Instance] {
			continue
		}
		if priorByOwner[owner] == nil {
			priorByOwner[owner] = map[string][]mux.LocationRecord{}
		}
		priorByOwner[owner][rec.Instance] = append(priorByOwner[owner][rec.Instance], rec)
	}

	// Determine owners to consider (sorted for determinism).
	ownerSet := map[string]bool{}
	for owner := range liveTargetsByOwner {
		ownerSet[owner] = true
	}
	if !opts.ActiveMuxOnly && createMissing {
		for owner := range priorByOwner {
			ownerSet[owner] = true
		}
	}
	owners := make([]string, 0, len(ownerSet))
	for owner := range ownerSet {
		owners = append(owners, owner)
	}
	slices.Sort(owners)

	claimedSessions := map[string]bool{}
	claimedPanes := map[string]bool{}
	tier1Targets := map[string]bool{}

	matchesScope := func(loc mux.Location, winIdx int) bool {
		switch scope {
		case "all":
			return true
		case "here":
			return loc.Key() == inv.Origin.Key()
		case "session":
			return strings.EqualFold(loc.Session, strings.TrimSpace(opts.SessionName))
		case "target":
			if !strings.EqualFold(loc.Session, targetSessFilter) {
				return false
			}
			if targetWinFilter == "" {
				return true
			}
			if strings.EqualFold(loc.Window, targetWinFilter) {
				return true
			}
			if idx, err := strconv.Atoi(targetWinFilter); err == nil && idx == winIdx {
				return true
			}
			return false
		default:
			return false
		}
	}

	validateCandidate := func(sessionID, recordedHarness, recordedEndpoint, recordedCwd string, recordedYolo bool) (sess session.Session, h config.Harness, isRemote bool, hostCfg config.Host, title, dir string, isSubagent bool, parentID string, skipReason string) {
		if liveKeys[sessionID] || s.wasRecentlyOpened(sessionID) {
			return sess, h, false, hostCfg, "", "", false, "", "already live"
		}
		if claimedSessions[sessionID] {
			return sess, h, false, hostCfg, "", "", false, "", "already scheduled"
		}
		if hostName, remoteID, ok := strings.Cut(sessionID, "/"); ok && hostName != "" && remoteID != "" {
			if !includeRemote {
				return sess, h, true, hostCfg, sessionID, "", false, "", "remote session excluded"
			}
			hc, found := hostByName[hostName]
			if !found {
				return sess, h, true, hostCfg, sessionID, "", false, "", fmt.Sprintf("unknown remote host %q", hostName)
			}
			if recordedEndpoint != "" {
				if curTag := mux.RemoteEndpointTag(hc); curTag != "" && !mux.RemoteEndpointTagMatches(hc, recordedEndpoint, recordedCwd) {
					return sess, h, true, hostCfg, sessionID, "", false, "", "remote host endpoint changed"
				}
			}
			if !verifiedRemoteHosts[hostName] && !opts.SkipRemoteRefresh && !attemptedRemoteRefresh[hostName] {
				attemptedRemoteRefresh[hostName] = true
				if peerSess, ok := s.ensureRemotePeerHostForRestore(ctx, cfg, hostByName, hostName, true); ok {
					verifiedRemoteHosts[hostName] = true
					for _, ps := range peerSess {
						if ps.LivePane == "" && ps.Host != "" {
							remoteSessions[session.Key(ps)] = ps
						}
					}
				}
			}
			if !verifiedRemoteHosts[hostName] {
				return sess, h, true, hostCfg, sessionID, "", false, "", "remote host unavailable; cannot verify subagent status"
			}
			remSess, foundRem := remoteSessions[sessionID]
			if !foundRem {
				return sess, h, true, hostCfg, sessionID, "", false, "", "remote session not found on host"
			}
			title = cmp.Or(remSess.Name, remSess.Title, sessionID)
			if remSess.Subagent {
				isSubagent, parentID = true, remSess.Parent
				if !includeSubagents {
					return remSess, h, true, hostCfg, title, remSess.Dir, true, remSess.Parent, "subagent excluded"
				}
			}
			if remSess.Archived {
				return remSess, h, true, hostCfg, title, remSess.Dir, isSubagent, parentID, "session is archived"
			}
			if rErr := remoteSessionResumeSupported(cfg, harnessByName, remSess); rErr != nil {
				return remSess, h, true, hostCfg, title, remSess.Dir, isSubagent, parentID, rErr.Error()
			}
			return remSess, h, true, hc, title, remSess.Dir, isSubagent, parentID, ""
		}
		found, ok := sessionByKey[sessionID]
		if !ok {
			return sess, h, false, hostCfg, sessionID, "", false, "", "session transcript not found"
		}
		title = cmp.Or(found.Name, found.Title, found.ID)
		dir = found.Dir
		if found.Subagent && !includeSubagents {
			return found, h, false, hostCfg, title, dir, true, found.Parent, "subagent excluded"
		}
		if found.Archived {
			return found, h, false, hostCfg, title, dir, found.Subagent, found.Parent, "session is archived"
		}
		if dir != "" && !config.DirExists(dir) {
			return found, h, false, hostCfg, title, dir, found.Subagent, found.Parent, fmt.Sprintf("directory does not exist: %s", dir)
		}
		hName := cmp.Or(found.Harness, recordedHarness)
		hc, ok := harnessByName[hName]
		if !ok {
			if looked, foundH := harness.LookupConfig(cfg.Harnesses, hName); foundH {
				hc, ok = looked, true
			}
		}
		if !ok {
			return found, h, false, hostCfg, title, dir, found.Subagent, found.Parent, fmt.Sprintf("unknown harness %q", hName)
		}
		if err := harness.ResumeSupported(hc, found); err != nil {
			return found, hc, false, hostCfg, title, dir, found.Subagent, found.Parent, err.Error()
		}
		return found, hc, false, hostCfg, title, dir, found.Subagent, found.Parent, ""
	}

	for _, owner := range owners {
		liveTargets := liveTargetsByOwner[owner]
		slices.SortFunc(liveTargets, func(a, b mux.LocationRecord) int {
			return cmp.Or(
				strings.Compare(a.Session, b.Session),
				cmp.Compare(a.WindowIndex, b.WindowIndex),
				strings.Compare(a.Window, b.Window),
				strings.Compare(a.Key(), b.Key()),
			)
		})
		if plan.CurrentInstance == "" {
			for inst := range liveInstancesByOwner[owner] {
				plan.CurrentInstance = inst
				break
			}
		}

		priorInstances := priorByOwner[owner]
		bestInst, bestRecs := selectBestPriorInstance(priorInstances)
		if bestInst != "" && plan.PriorInstance == "" {
			plan.PriorInstance = bestInst
		}
		seenCurrent := seenInCurrentByOwner[owner]

		// --- Tier 1: Exact pane-level occupancy from prior Instance ---
		slices.SortFunc(bestRecs, func(a, b mux.LocationRecord) int {
			return cmp.Or(
				strings.Compare(a.Session, b.Session),
				cmp.Compare(a.WindowIndex, b.WindowIndex),
				strings.Compare(a.Window, b.Window),
				strings.Compare(a.Key(), b.Key()),
			)
		})
		matchedLiveTarget := map[string]bool{}

		for _, saved := range bestRecs {
			if len(saved.Panes) == 0 {
				continue
			}
			liveTarget, hasLiveTarget := matchLiveTarget(saved, liveTargets, matchedLiveTarget)
			if hasLiveTarget {
				if !matchesScope(liveTarget.Location, liveTarget.WindowIndex) {
					continue
				}
				matchedLiveTarget[liveTarget.Key()] = true
				tier1Targets[liveTarget.Key()] = true
				targetPanes := panesByTarget[liveTarget.Key()]
				deadTargetPanes := deadPanesByTarget[liveTarget.Key()]

				type pendingPane struct {
					pr       mux.PaneRecord
					sess     session.Session
					isRem    bool
					hostCfg  config.Host
					title    string
					dir      string
					yolo     bool
					subagent bool
					parent   string
				}
				var unmatched []pendingPane

				for _, pr := range saved.Panes {
					if seenCurrent[pr.SessionID] && !liveKeys[pr.SessionID] {
						continue
					}
					if len(selectedFilter) > 0 && !selectedFilter[pr.SessionID] && strings.Contains(pr.SessionID, "/") {
						if !liveKeys[pr.SessionID] {
							for _, dp := range deadTargetPanes {
								if dp.PaneIndex == pr.PaneIndex && !claimedPanes[dp.Target()] && !confirmedPaneIDs[dp.ID] {
									claimedPanes[dp.Target()] = true
									break
								}
							}
						}
						continue
					}
					sess, _, isRem, hostCfg, title, dir, isSub, parentID, skipReason := validateCandidate(pr.SessionID, pr.Harness, pr.Endpoint, pr.Cwd, pr.Yolo)
					if skipReason != "" {
						if skipReason != "already live" && skipReason != "already scheduled" {
							plan.Skipped = append(plan.Skipped, RestoreSkipped{
								SessionID: pr.SessionID,
								Harness:   cmp.Or(sess.Harness, pr.Harness),
								Title:     title,
								Target:    toTargetLocation(liveTarget.Location),
								Reason:    skipReason,
							})
						}
						continue
					}
					useYolo := pr.Yolo && preserveYolo
					var hostName, remoteEndpoint string
					if isRem {
						hostName, _, _ = strings.Cut(pr.SessionID, "/")
						remoteEndpoint = remoteEndpointFingerprint(hostCfg)
					}
					deadIdx := -1
					for i, dp := range deadTargetPanes {
						if dp.PaneIndex == pr.PaneIndex {
							deadIdx = i
							break
						}
					}
					if deadIdx >= 0 {
						dp := deadTargetPanes[deadIdx]
						pKey := dp.Target()
						if !claimedPanes[pKey] {
							claimedPanes[pKey] = true
							claimedSessions[pr.SessionID] = true
							plan.Restorable = append(plan.Restorable, RestoreEntry{
								SessionID:      pr.SessionID,
								Harness:        cmp.Or(sess.Harness, pr.Harness),
								Title:          title,
								Dir:            dir,
								Host:           hostName,
								RemoteEndpoint: remoteEndpoint,
								Yolo:           useYolo,
								Subagent:       isSub,
								Parent:         parentID,
								Action:         RestoreInPlace,
								Confidence:     RestoreExact,
								Reason:         "exact pane match",
								Target:         toTargetLocation(liveTarget.Location),
								PaneID:         dp.ID,
								PaneIndex:      dp.PaneIndex,
								PanePID:        dp.PID,
								SavedLocation:  toTargetLocation(saved.Location),
								PriorInstance:  saved.Instance,
							})
							continue
						}
					}
					liveIdx := -1
					for i, lp := range targetPanes {
						if lp.PaneIndex == pr.PaneIndex {
							liveIdx = i
							break
						}
					}
					if liveIdx >= 0 {
						lp := targetPanes[liveIdx]
						if !lp.Shell() && !paneOccupiedByRestoredSibling(lp, pr.SessionID, saved, inv, paneSessionsByLocator, harnessNames, harnessByName, sessionByKey, hostByName) {
							reason := fmt.Sprintf("pane busy (running %s)", cmp.Or(lp.Cmd, "process"))
							plan.Skipped = append(plan.Skipped, RestoreSkipped{
								SessionID: pr.SessionID,
								Harness:   cmp.Or(sess.Harness, pr.Harness),
								Title:     title,
								Target:    toTargetLocation(liveTarget.Location),
								PaneID:    lp.ID,
								Reason:    reason,
							})
							continue
						}
					}
					unmatched = append(unmatched, pendingPane{pr: pr, sess: sess, isRem: isRem, hostCfg: hostCfg, title: title, dir: dir, yolo: useYolo, subagent: isSub, parent: parentID})
				}

				for _, up := range unmatched {
					if claimedSessions[up.pr.SessionID] {
						continue
					}
					var hostName, remoteEndpoint string
					if up.isRem {
						hostName, _, _ = strings.Cut(up.pr.SessionID, "/")
						remoteEndpoint = remoteEndpointFingerprint(up.hostCfg)
					}
					wantDir := cmp.Or(up.pr.Cwd, up.dir)
					var matchedPane mux.Pane
					foundPane := false
					conf, hasConf := confirmedBySession[up.pr.SessionID]
					wantSplit := hasConf && conf.Action == RestoreSplitTarget &&
						conf.Target.SessionID == liveTarget.SessionID && conf.Target.WindowID == liveTarget.WindowID
					if !wantSplit {
						if hasConf && conf.Action == RestoreInPlace && conf.PaneID != "" &&
							conf.Target.SessionID == liveTarget.SessionID && conf.Target.WindowID == liveTarget.WindowID {
							for _, dp := range deadTargetPanes {
								pKey := dp.Target()
								if !claimedPanes[pKey] && dp.ID == conf.PaneID {
									matchedPane = dp
									foundPane = true
									break
								}
							}
						}
						if !foundPane && wantDir != "" {
							for _, dp := range deadTargetPanes {
								pKey := dp.Target()
								if !claimedPanes[pKey] && sameCleanPath(dp.Cwd, wantDir) {
									matchedPane = dp
									foundPane = true
									break
								}
							}
						}
						if !foundPane {
							for _, dp := range deadTargetPanes {
								pKey := dp.Target()
								if !claimedPanes[pKey] {
									matchedPane = dp
									foundPane = true
									break
								}
							}
						}
					}
					if foundPane {
						pKey := matchedPane.Target()
						claimedPanes[pKey] = true
						claimedSessions[up.pr.SessionID] = true
						plan.Restorable = append(plan.Restorable, RestoreEntry{
							SessionID:      up.pr.SessionID,
							Harness:        cmp.Or(up.sess.Harness, up.pr.Harness),
							Title:          up.title,
							Dir:            up.dir,
							Host:           hostName,
							RemoteEndpoint: remoteEndpoint,
							Yolo:           up.yolo,
							Subagent:       up.subagent,
							Parent:         up.parent,
							Action:         RestoreInPlace,
							Confidence:     RestoreExact,
							Reason:         "matched dead pane in target",
							Target:         toTargetLocation(liveTarget.Location),
							PaneID:         matchedPane.ID,
							PaneIndex:      matchedPane.PaneIndex,
							PanePID:        matchedPane.PID,
							SavedLocation:  toTargetLocation(saved.Location),
							PriorInstance:  saved.Instance,
						})
					} else if createMissing && mux.CanRestoreSplit(m, liveTarget.Location) {
						claimedSessions[up.pr.SessionID] = true
						plan.Restorable = append(plan.Restorable, RestoreEntry{
							SessionID:      up.pr.SessionID,
							Harness:        cmp.Or(up.sess.Harness, up.pr.Harness),
							Title:          up.title,
							Dir:            up.dir,
							Host:           hostName,
							RemoteEndpoint: remoteEndpoint,
							Yolo:           up.yolo,
							Subagent:       up.subagent,
							Parent:         up.parent,
							Action:         RestoreSplitTarget,
							Confidence:     RestoreExact,
							Reason:         "split pane in target",
							Target:         toTargetLocation(liveTarget.Location),
							PaneIndex:      up.pr.PaneIndex,
							SavedLocation:  toTargetLocation(saved.Location),
							PriorInstance:  saved.Instance,
						})
					} else {
						reason := "no dead pane available in target; preserving live panes"
						if createMissing {
							reason = "multiplexer does not support splitting live Targets for restore"
						}
						plan.Skipped = append(plan.Skipped, RestoreSkipped{
							SessionID: up.pr.SessionID,
							Harness:   cmp.Or(up.sess.Harness, up.pr.Harness),
							Title:     up.title,
							Target:    toTargetLocation(liveTarget.Location),
							Reason:    reason,
						})
					}
				}
				continue
			}

			// Saved Target did NOT come back in the live mux (e.g. without tmux-resurrect
			// or a window wasn't saved). Recreate it when CreateMissing is enabled.
			if !matchesScope(saved.Location, saved.WindowIndex) {
				continue
			}
			for _, pr := range saved.Panes {
				if seenCurrent[pr.SessionID] && !liveKeys[pr.SessionID] {
					continue
				}
				if len(selectedFilter) > 0 && !selectedFilter[pr.SessionID] && strings.Contains(pr.SessionID, "/") {
					continue
				}
				sess, _, isRem, hostCfg, title, dir, isSub, parentID, skipReason := validateCandidate(pr.SessionID, pr.Harness, pr.Endpoint, pr.Cwd, pr.Yolo)
				if skipReason != "" {
					if skipReason != "already live" && skipReason != "already scheduled" {
						plan.Skipped = append(plan.Skipped, RestoreSkipped{
							SessionID: pr.SessionID,
							Harness:   cmp.Or(sess.Harness, pr.Harness),
							Title:     title,
							Target:    toTargetLocation(saved.Location),
							Reason:    skipReason,
						})
					}
					continue
				}
				if !createMissing {
					plan.Skipped = append(plan.Skipped, RestoreSkipped{
						SessionID: pr.SessionID,
						Harness:   cmp.Or(sess.Harness, pr.Harness),
						Title:     title,
						Target:    toTargetLocation(saved.Location),
						Reason:    "target not present in mux",
					})
					continue
				}
				var hostName, remoteEndpoint string
				if isRem {
					hostName, _, _ = strings.Cut(pr.SessionID, "/")
					remoteEndpoint = remoteEndpointFingerprint(hostCfg)
				}
				claimedSessions[pr.SessionID] = true
				plan.Restorable = append(plan.Restorable, RestoreEntry{
					SessionID:      pr.SessionID,
					Harness:        cmp.Or(sess.Harness, pr.Harness),
					Title:          title,
					Dir:            dir,
					Host:           hostName,
					RemoteEndpoint: remoteEndpoint,
					Yolo:           pr.Yolo && preserveYolo,
					Subagent:       isSub,
					Parent:         parentID,
					Action:         RestoreNewWindow,
					Confidence:     RestoreExact,
					Reason:         "recreate missing target",
					Target:         toTargetLocation(saved.Location),
					PaneIndex:      pr.PaneIndex,
					SavedLocation:  toTargetLocation(saved.Location),
					PriorInstance:  saved.Instance,
				})
			}
		}

		// --- Tier 2: Best-effort inference (scrollback + legacy Latest) ---
		if !includeInfer {
			continue
		}
		var inferPanes []mux.Pane
		for _, lt := range liveTargets {
			if !matchesScope(lt.Location, lt.WindowIndex) {
				continue
			}
			for _, dp := range deadPanesByTarget[lt.Key()] {
				pKey := dp.Target()
				if !claimedPanes[pKey] {
					inferPanes = append(inferPanes, dp)
				}
			}
			if createMissing && mux.CanRestoreSplit(m, lt.Location) {
				for _, lp := range panesByTarget[lt.Key()] {
					pKey := lp.Target()
					if lp.Shell() && lp.SessionID == "" && lp.Agent == "" && !claimedPanes[pKey] {
						inferPanes = append(inferPanes, lp)
					}
				}
			}
		}
		if len(inferPanes) == 0 {
			continue
		}

		scrollbacks := readPaneScrollbacks(m, inferPanes)
		allPriorRecs := flattenPriorRecords(priorInstances)

		makeInferEntry := func(lp mux.Pane, matchedID, hName, title, dir, reason string, isSub bool, parentID string) RestoreEntry {
			entry := RestoreEntry{
				SessionID:  matchedID,
				Harness:    hName,
				Title:      title,
				Dir:        dir,
				Subagent:   isSub,
				Parent:     parentID,
				Confidence: RestoreInferred,
				Reason:     reason,
				Target:     toTargetLocation(lp.Location),
				PaneIndex:  lp.PaneIndex,
			}
			if lp.Dead {
				entry.Action = RestoreInPlace
				entry.PaneID = lp.ID
				entry.PanePID = lp.PID
			} else {
				entry.Action = RestoreSplitTarget
				entry.SavedLocation = toTargetLocation(lp.Location)
			}
			return entry
		}

		inferMatchesConfirmed := func(matchedID string, lp mux.Pane) bool {
			conf, hasConf := confirmedBySession[matchedID]
			if !hasConf {
				return true
			}
			if conf.Action == RestoreInPlace {
				return lp.Dead && (conf.PaneID == "" || conf.PaneID == lp.ID)
			}
			if conf.Action == RestoreSplitTarget {
				return !lp.Dead && conf.Target.SessionID == lp.Location.SessionID && conf.Target.WindowID == lp.Location.WindowID
			}
			return true
		}

		for _, lp := range inferPanes {
			pKey := lp.Target()
			if claimedPanes[pKey] {
				continue
			}
			if sb := scrollbacks[pKey]; sb != "" {
				matchedID, reason, stopFallback := matchSessionFromScrollback(sb, lp.Cwd, sessionByKey)
				if matchedID != "" {
					if seenCurrent[matchedID] && !liveKeys[matchedID] {
						continue
					}
					if !inferMatchesConfirmed(matchedID, lp) {
						continue
					}
					sess, _, _, _, title, dir, isSub, parentID, skipReason := validateCandidate(matchedID, "", "", lp.Cwd, false)
					if skipReason == "" {
						claimedPanes[pKey] = true
						claimedSessions[matchedID] = true
						plan.Restorable = append(plan.Restorable, makeInferEntry(lp, matchedID, sess.Harness, title, dir, reason, isSub, parentID))
					} else if skipReason != "already live" && skipReason != "already scheduled" {
						plan.Skipped = append(plan.Skipped, RestoreSkipped{
							SessionID: matchedID,
							Harness:   sess.Harness,
							Title:     title,
							Target:    toTargetLocation(lp.Location),
							PaneID:    lp.ID,
							Reason:    skipReason,
						})
					}
					continue
				}
				if stopFallback {
					continue
				}
			}

			if tier1Targets[lp.Location.Key()] || lp.Cwd == "" {
				continue
			}
			if matchedID, skipMsg := matchLegacyLatestForPane(lp, allPriorRecs, sessionByKey, liveKeys, claimedSessions, seenCurrent); matchedID != "" {
				if !inferMatchesConfirmed(matchedID, lp) {
					continue
				}
				sess, _, _, _, title, dir, isSub, parentID, skipReason := validateCandidate(matchedID, "", "", lp.Cwd, false)
				if skipReason == "" {
					claimedPanes[pKey] = true
					claimedSessions[matchedID] = true
					plan.Restorable = append(plan.Restorable, makeInferEntry(lp, matchedID, sess.Harness, title, dir, "last session in target matching directory", isSub, parentID))
				} else if skipReason != "already live" && skipReason != "already scheduled" {
					plan.Skipped = append(plan.Skipped, RestoreSkipped{
						SessionID: matchedID,
						Harness:   sess.Harness,
						Title:     title,
						Target:    toTargetLocation(lp.Location),
						PaneID:    lp.ID,
						Reason:    skipReason,
					})
				}
			} else if skipMsg != "" {
				plan.Skipped = append(plan.Skipped, RestoreSkipped{
					Target: toTargetLocation(lp.Location),
					PaneID: lp.ID,
					Reason: skipMsg,
				})
			}
		}
	}

	slices.SortFunc(plan.Restorable, func(a, b RestoreEntry) int {
		return cmp.Or(
			strings.Compare(a.Target.Session, b.Target.Session),
			strings.Compare(a.Target.Window, b.Target.Window),
			cmp.Compare(a.PaneIndex, b.PaneIndex),
			strings.Compare(a.SessionID, b.SessionID),
		)
	})
	return plan, nil
}

// Restore executes the restore plan, replacing matched idle shell panes in place
// and recreating any missing Targets when enabled.
func (s *Service) Restore(ctx context.Context, opts RestoreOptions) (RestoreResult, error) {
	if err := ctx.Err(); err != nil {
		return RestoreResult{}, err
	}
	plan, err := s.PlanRestore(ctx, opts)
	if err != nil {
		return RestoreResult{}, err
	}
	res := RestoreResult{Plan: plan}
	if len(plan.Restorable) == 0 {
		return res, nil
	}

	selectedSet := map[string]bool{}
	for _, id := range opts.SessionIDs {
		if id = strings.TrimSpace(id); id != "" {
			selectedSet[id] = true
		}
	}

	cfg, m, err := s.configAndMux()
	if err != nil {
		return res, err
	}
	if m == nil || !m.Active() {
		m = mux.EnsureForLaunch(m, cfg)
		if m == nil {
			return res, fmt.Errorf("%w: no multiplexer available", ErrInvalidInput)
		}
	}
	includeSubagents := optBool(opts.IncludeSubagents, false)
	loadLocalMaps := func(curCfg config.Config) (map[string]session.Session, map[string]session.Session) {
		sessions := s.indexFn(curCfg)
		allLocal := make(map[string]session.Session, len(sessions))
		byKey := make(map[string]session.Session, len(sessions))
		for _, sess := range sessions {
			if sess.Host == "" && sess.LivePane == "" {
				k := session.Key(sess)
				allLocal[k] = sess
				if includeSubagents || !sess.Subagent {
					byKey[k] = sess
				}
			}
		}
		return allLocal, byKey
	}
	var allLocalSessions, sessionByKey map[string]session.Session
	var harnessByName map[string]config.Harness
	var hostByName map[string]config.Host

	var inv *mux.Inventory
	scope := plan.scope
	memberScopes := plan.memberScopes
	if insp, ok := m.(mux.Inspector); ok {
		got, iErr := insp.Inventory()
		if iErr != nil {
			return res, iErr
		}
		if scope != "" && got.Scope != "" && got.Scope != scope {
			return res, fmt.Errorf("%w: multiplexer scope changed from %q to %q", ErrInvalidInput, scope, got.Scope)
		}
		if plan.scopeSig != "" && got.ScopeSignature() != "" && got.ScopeSignature() != plan.scopeSig {
			return res, fmt.Errorf("%w: multiplexer member scope changed before restore", ErrInvalidInput)
		}
		inv = &got
		if scope == "" {
			scope = inv.Scope
		}
		if len(memberScopes) == 0 {
			memberScopes = inv.MemberScopes()
		}
	}

	stagger := defaultRestoreStagger
	if opts.StaggerMS < 0 {
		stagger = 0
	} else if opts.StaggerMS > 0 {
		stagger = time.Duration(opts.StaggerMS) * time.Millisecond
	}

	var entries []RestoreEntry
	for _, e := range plan.Restorable {
		if len(selectedSet) > 0 && !selectedSet[e.SessionID] {
			res.Skipped++
			res.Outcomes = append(res.Outcomes, RestoreOutcome{Entry: e, Status: "skipped"})
			continue
		}
		if opts.Confirmed != nil && !matchesRestoreConfirmation(opts.Confirmed, e) {
			res.Skipped++
			res.Outcomes = append(res.Outcomes, RestoreOutcome{Entry: e, Status: "skipped"})
			continue
		}
		entries = append(entries, e)
	}

	for i, entry := range entries {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		curCfg, _, cfgErr := s.configAndMux()
		if cfgErr != nil {
			return res, cfgErr
		}
		cfg = curCfg
		harnessByName = make(map[string]config.Harness, len(cfg.Harnesses))
		for _, h := range cfg.Harnesses {
			harnessByName[h.Name] = h
		}
		hostByName = map[string]config.Host{}
		for _, h := range hostreg.Merge(cfg.Hosts) {
			hostByName[h.Name] = h
		}
		if entry.Host != "" {
			peerSessions, verified := s.ensureRemotePeerHostForRestore(ctx, cfg, hostByName, entry.Host, !opts.SkipRemoteRefresh)
			if !verified {
				res.Failed++
				res.Outcomes = append(res.Outcomes, RestoreOutcome{Entry: entry, Status: "error", Error: "remote host unavailable; cannot verify subagent status"})
				continue
			}
			var remSess session.Session
			foundRem := false
			for _, ps := range peerSessions {
				if ps.LivePane == "" && ps.Host != "" && session.Key(ps) == entry.SessionID {
					remSess = ps
					foundRem = true
					break
				}
			}
			if !foundRem {
				res.Failed++
				res.Outcomes = append(res.Outcomes, RestoreOutcome{Entry: entry, Status: "error", Error: "remote session not found on host"})
				continue
			}
			if remSess.Archived {
				res.Failed++
				res.Outcomes = append(res.Outcomes, RestoreOutcome{Entry: entry, Status: "error", Error: "session is archived"})
				continue
			}
			if remSess.Subagent != entry.Subagent || (remSess.Subagent && !includeSubagents) {
				res.Failed++
				res.Outcomes = append(res.Outcomes, RestoreOutcome{Entry: entry, Status: "error", Error: "session classification changed before restore"})
				continue
			}
			if rErr := remoteSessionResumeSupported(cfg, harnessByName, remSess); rErr != nil {
				res.Failed++
				res.Outcomes = append(res.Outcomes, RestoreOutcome{Entry: entry, Status: "error", Error: rErr.Error()})
				continue
			}
		} else {
			allLocalSessions, sessionByKey = loadLocalMaps(cfg)
			curSess, ok := allLocalSessions[entry.SessionID]
			if !ok || curSess.Subagent != entry.Subagent || (curSess.Subagent && !includeSubagents) {
				res.Failed++
				res.Outcomes = append(res.Outcomes, RestoreOutcome{Entry: entry, Status: "error", Error: "session classification changed before restore"})
				continue
			}
			if curSess.Archived {
				res.Failed++
				res.Outcomes = append(res.Outcomes, RestoreOutcome{Entry: entry, Status: "error", Error: "session is archived"})
				continue
			}
			if curSess.Dir != "" && !config.DirExists(curSess.Dir) {
				res.Failed++
				res.Outcomes = append(res.Outcomes, RestoreOutcome{Entry: entry, Status: "error", Error: fmt.Sprintf("directory does not exist: %s", curSess.Dir)})
				continue
			}
			if rErr := remoteSessionResumeSupported(cfg, harnessByName, curSess); rErr != nil {
				res.Failed++
				res.Outcomes = append(res.Outcomes, RestoreOutcome{Entry: entry, Status: "error", Error: rErr.Error()})
				continue
			}
		}
		cmd, dir, endpoint, buildErr := buildRestoreEntryCommand(cfg, harnessByName, hostByName, sessionByKey, entry)
		if buildErr != nil {
			res.Failed++
			res.Outcomes = append(res.Outcomes, RestoreOutcome{Entry: entry, Status: "error", Error: buildErr.Error()})
			continue
		}

		title := entry.Title
		if title == "" {
			title = entry.Target.Window
		}
		placement := mux.AgentPlacement{
			Agent:    entry.SessionID,
			Dir:      dir,
			Title:    title,
			Command:  cmd,
			Harness:  entry.Harness,
			Endpoint: endpoint,
			Yolo:     entry.Yolo,
		}
		if entry.Host == "" && !strings.Contains(entry.SessionID, "/") && (entry.Harness == "codex" || mux.IsCodexHarnessName(entry.Harness)) {
			wantID, fallbackCwd := entry.SessionID, dir
			placement.VerifyScreen = func(text, cwd string) bool {
				return adopt.VerifyCodexScreenText(text, cmp.Or(cwd, fallbackCwd), wantID)
			}
		}
		if inv != nil {
			if sock, ok := inv.TmuxSocket(entry.Target.ToMux()); ok {
				placement.Socket = sock
			}
		}

		var execErr error
		switch entry.Action {
		case RestoreInPlace:
			pr, ok := m.(mux.PaneRestorer)
			if !ok {
				execErr = errors.New("multiplexer does not support in-place pane restore")
			} else {
				execErr = pr.RestorePane(entry.Target.ToMux(), entry.PaneID, entry.PanePID, placement)
			}
		case RestoreSplitTarget:
			if sr, ok := m.(mux.SplitRestorer); ok {
				unlock := s.lockSession(entry.SessionID)
				execErr = sr.RestoreSplit(entry.Target.ToMux(), placement)
				unlock()
			} else if mux.CanRestoreSplit(m, entry.Target.ToMux()) {
				unlock := s.lockSession(entry.SessionID)
				execErr = mux.RestoreSplitWithAgentPlacer(m, entry.Target.ToMux(), placement)
				unlock()
			} else {
				execErr = errors.New("multiplexer does not support splitting live Targets for restore")
			}
		case RestoreNewWindow:
			wr, ok := m.(mux.WindowRestorer)
			if !ok {
				execErr = errors.New("multiplexer does not support Target restoration")
			} else {
				dst := entry.SavedLocation.ToMux()
				if !dst.IsTarget() {
					dst = entry.Target.ToMux()
				}
				if dst.Window != "" {
					placement.Title = dst.Window
				}
				execErr = wr.RestoreWindow(dst, placement, false)
			}
		default:
			execErr = fmt.Errorf("unsupported restore action %q", entry.Action)
		}

		if errors.Is(execErr, mux.ErrAlreadyLive) {
			res.Skipped++
			res.Outcomes = append(res.Outcomes, RestoreOutcome{Entry: entry, Status: "skipped", Error: "already live"})
			continue
		}
		if execErr != nil {
			res.Failed++
			res.Outcomes = append(res.Outcomes, RestoreOutcome{Entry: entry, Status: "error", Error: execErr.Error()})
			continue
		}
		s.markRecentlyOpened(entry.SessionID)
		res.Restored++
		res.Outcomes = append(res.Outcomes, RestoreOutcome{Entry: entry, Status: "restored"})
		if entry.PriorInstance != "" && scope != "" {
			savedKey := ""
			if savedLoc := entry.SavedLocation.ToMux(); savedLoc.IsTarget() {
				savedKey = savedLoc.Key()
			}
			hostCfg, hasHost := hostByName[entry.Host]
			if clearErr := clearRestoredPriorPane(scope, memberScopes, entry.PriorInstance, savedKey, entry.SessionID, placement.Endpoint, hostCfg, hasHost); clearErr != nil {
				return res, clearErr
			}
		}

		if stagger > 0 && i+1 < len(entries) {
			timer := time.NewTimer(stagger)
			select {
			case <-ctx.Done():
				timer.Stop()
				return res, ctx.Err()
			case <-timer.C:
			}
		}
	}

	return res, nil
}

// DismissRestore clears frozen active pane bindings on prior dead mux server
// Instances so the TUI/Web UI restore prompt stops surfacing for an old crash
// while keeping Agents/Latest closed-Location history intact.
func (s *Service) DismissRestore(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, m, err := s.configAndMux()
	if err != nil {
		return err
	}
	if m == nil || !m.Active() {
		return nil
	}
	insp, ok := m.(mux.Inspector)
	if !ok {
		return nil
	}
	inv, err := insp.Inventory()
	if err != nil || inv.Scope == "" {
		return err
	}
	clearPriorPaneRecords(&inv, nil, true)
	return nil
}

func clearRestoredPriorPane(scope string, memberScopes map[string]string, priorInstance, savedKey, sessionID, restoredEndpoint string, hostCfg config.Host, hasHost bool) error {
	if scope == "" || priorInstance == "" || sessionID == "" {
		return nil
	}
	_, err := mux.EditLocationHistoryWithScopes(scope, memberScopes, func(records map[string]mux.LocationRecord) bool {
		changed := false
		for k, rec := range records {
			if rec.Instance != priorInstance || len(rec.Panes) == 0 {
				continue
			}
			hasMatchingPinned := false
			if restoredEndpoint != "" {
				for _, pr := range rec.Panes {
					if pr.SessionID != sessionID || pr.Endpoint == "" {
						continue
					}
					if pr.Endpoint == restoredEndpoint || (hasHost && mux.RemoteEndpointTagMatches(hostCfg, pr.Endpoint, pr.Cwd)) {
						hasMatchingPinned = true
						break
					}
				}
			}
			before := len(rec.Panes)
			rec.Panes = slices.DeleteFunc(rec.Panes, func(pr mux.PaneRecord) bool {
				if pr.SessionID != sessionID {
					return false
				}
				if restoredEndpoint != "" {
					if pr.Endpoint == "" {
						return (savedKey == "" || k == savedKey) && !hasMatchingPinned
					}
					if pr.Endpoint != restoredEndpoint && (!hasHost || !mux.RemoteEndpointTagMatches(hostCfg, pr.Endpoint, pr.Cwd)) {
						return false
					}
				}
				return true
			})
			if len(rec.Panes) != before {
				if savedKey != "" && k == savedKey && !slices.Contains(rec.RestoredPanes, sessionID) {
					rec.RestoredPanes = append(rec.RestoredPanes, sessionID)
				}
				records[k] = rec
				changed = true
			}
		}
		return changed
	})
	return err
}

func clearPriorPaneRecords(inv *mux.Inventory, onlySessions map[string]bool, clearAllPrior bool) {
	if inv == nil || inv.Scope == "" {
		return
	}
	liveInstances := map[string]bool{}
	for _, rec := range inv.Windows {
		if rec.Instance != "" {
			liveInstances[rec.Instance] = true
		}
	}
	_, _ = mux.EditLocationHistoryWithScopes(inv.Scope, inv.MemberScopes(), func(records map[string]mux.LocationRecord) bool {
		changed := false
		for k, rec := range records {
			if rec.Instance == "" || liveInstances[rec.Instance] || (len(rec.Panes) == 0 && len(rec.RestoredPanes) == 0) {
				continue
			}
			if clearAllPrior {
				rec.Panes = nil
				rec.RestoredPanes = nil
				records[k] = rec
				changed = true
				continue
			}
			before := len(rec.Panes)
			rec.Panes = slices.DeleteFunc(rec.Panes, func(pr mux.PaneRecord) bool {
				return onlySessions[pr.SessionID]
			})
			if len(rec.Panes) != before {
				records[k] = rec
				changed = true
			}
		}
		return changed
	})
}

func buildRestoreEntryCommand(
	cfg config.Config,
	harnessByName map[string]config.Harness,
	hostByName map[string]config.Host,
	sessionByKey map[string]session.Session,
	entry RestoreEntry,
) (cmd, dir, endpoint string, err error) {
	if entry.Host != "" {
		hostName, remoteID, ok := strings.Cut(entry.SessionID, "/")
		if !ok || hostName == "" || remoteID == "" {
			return "", "", "", fmt.Errorf("invalid remote session key %q", entry.SessionID)
		}
		hc, found := hostByName[hostName]
		if !found {
			return "", "", "", fmt.Errorf("unknown remote host %q", hostName)
		}
		if entry.RemoteEndpoint != "" && remoteEndpointFingerprint(hc) != entry.RemoteEndpoint {
			return "", "", "", fmt.Errorf("%w: remote host %q endpoint changed before restore", ErrNotFound, hostName)
		}
		dir := ""
		if mux.HostTransportUsesRelativePaths(hc) {
			wd, wdErr := os.Getwd()
			if wdErr != nil || wd == "" {
				return "", "", "", fmt.Errorf("resolve working directory for remote host %q: %w", hostName, wdErr)
			}
			dir = wd
		}
		fields, endpoint, ok := mux.ResolveHostTransport(hc, dir)
		if !ok {
			if _, _, tErr := hc.TransportFields(true); tErr != nil {
				return "", "", "", tErr
			}
			return "", "", "", fmt.Errorf("invalid transport for remote host %q", hostName)
		}
		attachArgs := []string{"attach", remoteID}
		if entry.Yolo {
			attachArgs = append(attachArgs, "--yolo")
		}
		argv := append(slices.Clone(fields), hc.AXWords(attachArgs...)...)
		return renderExecArgv(argv), dir, endpoint, nil
	}
	sess, ok := sessionByKey[entry.SessionID]
	if !ok {
		return "", "", "", fmt.Errorf("%w: session %s", ErrNotFound, entry.SessionID)
	}
	hName := cmp.Or(sess.Harness, entry.Harness)
	h, ok := harnessByName[hName]
	if !ok {
		if looked, found := harness.LookupConfig(cfg.Harnesses, hName); found {
			h, ok = looked, true
		}
	}
	if !ok {
		return "", "", "", fmt.Errorf("%w: unknown harness %q", ErrInvalidInput, hName)
	}
	cmd, dir, err = buildResumeCommandWithModel(cfg, h, sess, "", entry.Yolo, "")
	return cmd, dir, "", err
}

func renderExecArgv(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	words := make([]string, len(argv))
	words[0] = shell.Invoke(argv[0])
	for i := 1; i < len(argv); i++ {
		words[i] = shell.Quote(argv[i])
	}
	cmd := strings.Join(words, " ")
	if runtime.GOOS != "windows" {
		cmd = "exec " + cmd
	}
	return cmd
}

func muxOwnerOf(scope string, loc mux.Location) string {
	if owner, _, wrapped := mux.UnwrapLocation(loc); wrapped && owner != "" {
		return owner
	}
	owner, _, _ := strings.Cut(scope, ":")
	return cmp.Or(owner, "mux")
}

func selectBestPriorInstance(byInstance map[string][]mux.LocationRecord) (string, []mux.LocationRecord) {
	if len(byInstance) == 0 {
		return "", nil
	}
	type cand struct {
		inst      string
		recs      []mux.LocationRecord
		hasPanes  bool
		maxSeen   time.Time
		startTime int64
	}
	var cands []cand
	for inst, recs := range byInstance {
		c := cand{
			inst:      inst,
			recs:      recs,
			startTime: mux.ParseTmuxInstanceTime(inst),
		}
		for _, r := range recs {
			if len(r.Panes) > 0 {
				c.hasPanes = true
			}
			if r.LastSeen.After(c.maxSeen) {
				c.maxSeen = r.LastSeen
			}
		}
		cands = append(cands, c)
	}
	slices.SortFunc(cands, func(a, b cand) int {
		if a.hasPanes != b.hasPanes {
			if a.hasPanes {
				return -1
			}
			return 1
		}
		if !a.maxSeen.Equal(b.maxSeen) {
			if a.maxSeen.After(b.maxSeen) {
				return -1
			}
			return 1
		}
		if a.startTime != b.startTime {
			if a.startTime > b.startTime {
				return -1
			}
			return 1
		}
		return strings.Compare(b.inst, a.inst)
	})
	return cands[0].inst, cands[0].recs
}

func matchLiveTarget(saved mux.LocationRecord, liveTargets []mux.LocationRecord, used map[string]bool) (mux.LocationRecord, bool) {
	// 1. Exact (Session, Window) match; disambiguate duplicate names by WindowIndex.
	var nameMatches []mux.LocationRecord
	for _, lt := range liveTargets {
		if used[lt.Key()] {
			continue
		}
		if lt.Session == saved.Session && lt.Window == saved.Window {
			nameMatches = append(nameMatches, lt)
		}
	}
	if len(nameMatches) == 1 {
		return nameMatches[0], true
	}
	if len(nameMatches) > 1 {
		for _, lt := range nameMatches {
			if lt.WindowIndex == saved.WindowIndex {
				return lt, true
			}
		}
		return mux.LocationRecord{}, false
	}

	// 2. Fallback: exact (Session, WindowIndex) when automatic-rename changed
	// the resurrected window name back to the shell name (e.g. "zsh").
	if saved.Session != "" && saved.WindowIndex >= 0 {
		var idxMatches []mux.LocationRecord
		for _, lt := range liveTargets {
			if used[lt.Key()] {
				continue
			}
			if lt.Session == saved.Session && lt.WindowIndex == saved.WindowIndex && (saved.WindowIndex > 0 || lt.WindowIndex == 0 && len(saved.Dirs) > 0 && sharesAnyDir(saved.Dirs, lt.Dirs)) {
				idxMatches = append(idxMatches, lt)
			}
		}
		if len(idxMatches) == 1 {
			return idxMatches[0], true
		}
	}
	return mux.LocationRecord{}, false
}

func sharesAnyDir(a, b []string) bool {
	for _, da := range a {
		for _, db := range b {
			if sameCleanPath(da, db) {
				return true
			}
		}
	}
	return false
}

func parseTargetFilter(raw string) (sess, win string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", ""
	}
	if s, w, ok := strings.Cut(raw, " / "); ok {
		return strings.TrimSpace(s), strings.TrimSpace(w)
	}
	if s, w, ok := strings.Cut(raw, ":"); ok {
		return strings.TrimSpace(s), strings.TrimSpace(w)
	}
	return raw, ""
}

func readPaneScrollbacks(m mux.Multiplexer, panes []mux.Pane) map[string]string {
	out := make(map[string]string, len(panes))
	if m == nil || len(panes) == 0 {
		return out
	}
	sbReader, hasSB := m.(mux.ScrollbackReader)
	scReader, hasSC := m.(mux.ScreenReader)
	if !hasSB && !hasSC {
		return out
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, min(8, len(panes)))
	for _, p := range panes {
		target := p.Target()
		if target == "" {
			continue
		}
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			var text string
			var err error
			if hasSB {
				text, err = sbReader.ReadScrollback(target, 250)
			} else {
				text, err = scReader.ReadScreen(target)
			}
			if err == nil && strings.TrimSpace(text) != "" {
				mu.Lock()
				out[target] = text
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return out
}

var (
	scrollbackSessionIDRe          = regexp.MustCompile(`^(?:[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}|ses_[A-Za-z0-9_-]{8,})$`)
	scrollbackCodexModelSegRe      = regexp.MustCompile(`(?i)^(?:gpt-[a-z0-9][a-z0-9._-]*|codex-[a-z0-9][a-z0-9._-]*|o[1-9][a-z0-9._-]*)(?: (?:default|none|minimal|low|medium|high|xhigh))?$`)
	scrollbackCodexPathSegRe       = regexp.MustCompile(`^(?:~(?:/|$)|/|[A-Z]:\\).*$`)
	scrollbackCodexCtxSegRe        = regexp.MustCompile(`(?i)^[0-9]{1,3}% (?:left|used)$`)
	scrollbackCodexBadgeRe         = regexp.MustCompile(`(?i)^(?:⚠\s*[0-9]+\s+warnings?(?:\s+·\s+.*)?|[0-9]{1,3}%\s+(?:left|used))$`)
	scrollbackAttachedHostPromptRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._-]{0,63}$`)
	scrollbackCodexLineRe          = regexp.MustCompile(`(?i)^(?:gpt-[a-z0-9][a-z0-9._-]*|codex-[a-z0-9][a-z0-9._-]*|o[1-9][a-z0-9._-]*)(?: (?:default|none|minimal|low|medium|high|xhigh))? · (?:~|/|[A-Z]:\\)[^\n]*`)
)

func isCodexRuleLine(s string) bool {
	s = strings.TrimSpace(s)
	return len([]rune(s)) >= 9 && strings.Trim(s, "─") == ""
}

func isCodexControlsLine(s string) bool {
	controls, _, _ := strings.Cut(strings.TrimSpace(s), "  ")
	return controls == "? for shortcuts" || controls == "← for agents · ? for shortcuts"
}

func hasCodexChromeAt(lines []string, idx int) bool {
	for p := idx - 1; p >= max(0, idx-3); p-- {
		t := strings.TrimSpace(lines[p])
		if t == "" {
			continue
		}
		if isCodexRuleLine(t) {
			return true
		}
		break
	}
	for n := idx + 1; n < min(len(lines), idx+3); n++ {
		t := strings.TrimSpace(lines[n])
		if t == "" {
			continue
		}
		if isCodexControlsLine(t) {
			return true
		}
		break
	}
	return false
}

func codexFooterPathMatchesCwd(seg, cwd string) bool {
	seg = strings.TrimSpace(seg)
	cwd = strings.TrimSpace(cwd)
	if seg == "" || cwd == "" {
		return false
	}
	expandTilde := func(p string) (string, bool) {
		if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
			home, err := os.UserHomeDir()
			if err != nil || home == "" {
				return "", false
			}
			if p == "~" {
				return filepath.Clean(home), true
			}
			return filepath.Clean(filepath.Join(home, p[2:])), true
		}
		return filepath.Clean(p), true
	}
	ellip := ""
	if strings.Contains(seg, "…") {
		ellip = "…"
	} else if strings.Contains(seg, "...") {
		ellip = "..."
	}
	if ellip == "" {
		expanded, ok := expandTilde(seg)
		if !ok {
			return false
		}
		return sameCleanPath(expanded, cwd)
	}
	before, after, _ := strings.Cut(seg, ellip)
	if strings.Contains(after, ellip) {
		return false
	}
	candidates := []string{filepath.ToSlash(filepath.Clean(cwd))}
	if real, err := filepath.EvalSymlinks(cwd); err == nil {
		if rs := filepath.ToSlash(filepath.Clean(real)); rs != candidates[0] {
			candidates = append(candidates, rs)
		}
	}
	home, _ := os.UserHomeDir()
	homeSlash := ""
	if home != "" {
		homeSlash = filepath.ToSlash(filepath.Clean(home))
	}
	matchPrefix := func(cand string) bool {
		if before == "" {
			return true
		}
		if strings.HasPrefix(before, "~") {
			if homeSlash == "" {
				return false
			}
			b := strings.Replace(filepath.ToSlash(before), "~", homeSlash, 1)
			return strings.HasPrefix(cand, b)
		}
		return strings.HasPrefix(cand, filepath.ToSlash(before))
	}
	matchSuffix := func(cand string) bool {
		if after == "" {
			return true
		}
		return strings.HasSuffix(cand, filepath.ToSlash(after))
	}
	for _, cand := range candidates {
		if matchPrefix(cand) && matchSuffix(cand) {
			return true
		}
	}
	return false
}

func isCodexPathSegment(seg string) bool {
	if !scrollbackCodexPathSegRe.MatchString(seg) {
		return false
	}
	if strings.ContainsAny(seg, ";|`") ||
		strings.Contains(seg, "$(") ||
		strings.Contains(seg, " && ") ||
		strings.Contains(seg, " $ ") ||
		strings.Contains(seg, " % ") ||
		strings.Contains(seg, " # ") ||
		strings.Contains(seg, " > ") ||
		strings.HasSuffix(seg, " $") ||
		strings.HasSuffix(seg, " %") ||
		strings.HasSuffix(seg, " #") {
		return false
	}
	return true
}

func isCodexFooterSegment(seg string) bool {
	return scrollbackCodexModelSegRe.MatchString(seg) ||
		isCodexPathSegment(seg) ||
		scrollbackCodexCtxSegRe.MatchString(seg)
}

func stripCodexFooterBadgeCandidates(line string) []string {
	cur := strings.TrimSpace(line)
	if cur == "" {
		return nil
	}
	out := []string{cur}
	for {
		gapIdx := strings.LastIndex(cur, "  ")
		if gapIdx < 0 {
			return out
		}
		r := strings.TrimSpace(cur[gapIdx+2:])
		if r != "" && !scrollbackCodexBadgeRe.MatchString(r) {
			return out
		}
		cur = strings.TrimSpace(cur[:gapIdx])
		if cur == "" {
			return out
		}
		out = append(out, cur)
	}
}

func stripCodexFooterBadge(line string) string {
	cands := stripCodexFooterBadgeCandidates(line)
	if len(cands) == 0 {
		return line
	}
	return cands[len(cands)-1]
}

func isValidScrollbackPromptPrefix(prefix string, sigil rune) bool {
	if prefix == "" {
		return true
	}
	if strings.ContainsAny(prefix, "\"'`;|&<>=") {
		return false
	}
	trimmed := strings.TrimSpace(prefix)
	if trimmed == "" {
		return true
	}
	if strings.HasSuffix(trimmed, ":") {
		return false
	}
	fields := strings.Fields(trimmed)
	if len(fields) > 3 {
		return false
	}
	first := strings.ToLower(filepath.Base(fields[0]))
	switch first {
	case "echo", "printf", "cat", "grep", "rg", "sed", "awk", "head", "tail", "less", "more":
		if len(fields) > 1 || strings.HasSuffix(prefix, " ") {
			return false
		}
	}
	for i := 0; i < len(trimmed); {
		open := strings.IndexByte(trimmed[i:], '[')
		if open < 0 {
			break
		}
		open += i
		closeIdx := strings.IndexByte(trimmed[open+1:], ']')
		if closeIdx < 0 {
			return false
		}
		closeIdx += open + 1
		inner := trimmed[open+1 : closeIdx]
		if !strings.Contains(inner, "@") {
			isAttachedDir := !strings.HasSuffix(prefix, " ") &&
				closeIdx == len(trimmed)-1 &&
				(strings.HasPrefix(inner, "/") || strings.HasPrefix(inner, "~"))
			if !isAttachedDir {
				return false
			}
		}
		i = closeIdx + 1
	}
	if strings.HasSuffix(prefix, " ") {
		return strings.ContainsAny(trimmed, "@~/")
	}
	if sigil == '%' {
		last := strings.TrimLeft(fields[len(fields)-1], "([+-")
		if last != "" && strings.Trim(last, "0123456789.") == "" {
			return false
		}
	}
	if strings.ContainsAny(trimmed, "@~/") {
		return true
	}
	if len(fields) == 1 {
		if idx := strings.IndexByte(trimmed, ':'); idx > 0 && idx < len(trimmed)-1 {
			return true
		}
		if scrollbackAttachedHostPromptRe.MatchString(trimmed) {
			return true
		}
	}
	return false
}

func stripScrollbackPromptPrefix(line string) (string, bool) {
	for _, p := range []string{"$ ", "% ", "# ", "> ", "❯ ", "➜ "} {
		if rest, ok := strings.CutPrefix(line, p); ok {
			return strings.TrimSpace(rest), true
		}
	}
	for i, r := range line {
		if r != '$' && r != '%' && r != '#' && r != '❯' && r != '➜' {
			continue
		}
		next := i + utf8.RuneLen(r)
		if next >= len(line) || (line[next] != ' ' && line[next] != '\t') {
			continue
		}
		if isValidScrollbackPromptPrefix(line[:i], r) {
			return strings.TrimSpace(line[next:]), true
		}
	}
	return line, false
}

func isPrecededByResumeHint(lines []string, idx int) bool {
	for p := idx - 1; p >= 0; p-- {
		prev := strings.TrimSpace(lines[p])
		if prev == "" {
			continue
		}
		lower := strings.ToLower(prev)
		return strings.HasSuffix(lower, "resume this session with:") ||
			strings.HasSuffix(lower, "to continue this session, run:")
	}
	return false
}

func isNonLaunchingAXCommand(raw []string) bool {
	if len(raw) < 2 {
		return false
	}
	sub := raw[1]
	switch sub {
	case "kill", "list", "preview", "search", "convert", "archive", "unarchive",
		"tag", "read", "send", "move", "metrics", "host", "config", "hook", "hookstate",
		"skill", "adapter", "serve", "connect", "mcp", "bindings", "log", "models",
		"version", "--version", "help", "-h", "--help":
		return true
	case "pick", "new", "attach", "permissions", "fork", "restore":
		return len(raw) >= 3 && (raw[2] == "--help" || raw[2] == "-h")
	}
	return false
}

func isOpaqueScrollbackAgentCommand(raw []string) bool {
	if len(raw) == 0 {
		return false
	}
	bin := strings.TrimSuffix(strings.ToLower(filepath.Base(raw[0])), ".exe")
	switch bin {
	case "codex", "claude", "pi", "omp", "grok", "opencode", "agy", "antigravity":
		if len(raw) == 2 {
			switch raw[1] {
			case "--version", "-V", "--help", "-h", "version", "help":
				return false
			}
		}
		return true
	case "ax":
		return !isNonLaunchingAXCommand(raw)
	}
	return false
}

func parseScrollbackAXAttachDetached(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return false
		}
		if a == "--detach" {
			return true
		}
		switch a {
		case "--host", "--args", "--model", "--target", "--location-json":
			i++
		}
	}
	return false
}

func scrollbackResumeCommandIDs(line, paneCwd string) ([]string, bool, bool) {
	cmdText, hasPrompt := stripScrollbackPromptPrefix(line)
	if cmdText == "" {
		return nil, hasPrompt, false
	}
	commands, safe, opaque, err := shell.ScrollbackResumeCommandsInFinalDir(cmdText, paneCwd)
	if err != nil {
		return nil, hasPrompt, false
	}
	if opaque {
		return nil, hasPrompt, true
	}
	if len(commands) == 0 {
		return nil, hasPrompt, false
	}
	var ids []string
	sawUnresolvedAgent := false
	names := map[string]bool{
		"codex": true, "claude": true, "pi": true, "omp": true, "grok": true,
		"opencode": true, "agy": true, "antigravity": true, "ax": true,
	}
	for _, raw := range commands {
		if len(raw) == 0 {
			continue
		}
		quoteSlice := func(tokens []string) string {
			quoted := make([]string, len(tokens))
			for i, tok := range tokens {
				quoted[i] = shell.QuotePosix(tok)
			}
			return strings.Join(quoted, " ")
		}
		bin := strings.TrimSuffix(strings.ToLower(filepath.Base(raw[0])), ".exe")
		if bin == "ax" {
			if isNonLaunchingAXCommand(raw) {
				continue
			}
			id := ""
			if len(raw) >= 2 && raw[1] == "attach" {
				if safe && parseScrollbackAXAttachDetached(raw[2:]) {
					continue
				}
				sawUnresolvedAgent = true
				continue
			} else if len(raw) >= 2 {
				sub := strings.TrimSuffix(strings.ToLower(filepath.Base(raw[1])), ".exe")
				if sub != "ax" && names[sub] {
					id = mux.SessionIDFromCmd(quoteSlice(raw[1:]), names)
					if id == "" && !isOpaqueScrollbackAgentCommand(raw[1:]) {
						continue
					}
				}
			}
			if id != "" && scrollbackSessionIDRe.MatchString(id) {
				if !slices.Contains(ids, id) {
					ids = append(ids, id)
				}
				continue
			}
			sawUnresolvedAgent = true
			continue
		}
		id := mux.SessionIDFromCmd(quoteSlice(raw), names)
		if id != "" && scrollbackSessionIDRe.MatchString(id) {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
			continue
		}
		if isOpaqueScrollbackAgentCommand(raw) {
			sawUnresolvedAgent = true
		}
	}
	if sawUnresolvedAgent {
		return nil, hasPrompt, true
	}
	if len(ids) == 0 {
		return nil, hasPrompt, false
	}
	if len(ids) > 1 || !safe {
		return nil, hasPrompt, true
	}
	return ids, hasPrompt, false
}

func isCodexTUIPromptOrStatusLine(line string) bool {
	return strings.HasPrefix(line, "›") ||
		strings.HasPrefix(line, "•") ||
		strings.HasPrefix(line, "◦") ||
		strings.HasPrefix(line, "└")
}

func codexFooterUUIDAt(lines []string, idx int) (string, string, bool) {
	line := strings.TrimSpace(lines[idx])
	if line == "" ||
		isCodexTUIPromptOrStatusLine(line) ||
		strings.HasPrefix(line, "$ ") ||
		strings.HasPrefix(line, "% ") ||
		strings.HasPrefix(line, "# ") ||
		strings.HasPrefix(line, "> ") {
		return "", "", false
	}
	body := stripCodexFooterBadge(line)
	parts := strings.Split(body, " · ")
	foundID := ""
	pathSeg := ""
	hasCodexSeg := false
	for _, raw := range parts {
		seg := strings.TrimSpace(raw)
		if len(seg) == 36 && uuid.Validate(seg) == nil {
			if foundID != "" {
				return "", "", false
			}
			foundID = seg
			continue
		}
		if isCodexPathSegment(seg) && pathSeg == "" {
			pathSeg = seg
		}
		if isCodexFooterSegment(seg) {
			hasCodexSeg = true
		}
	}
	if foundID == "" {
		return "", "", false
	}
	hasChrome := hasCodexChromeAt(lines, idx)
	if len(parts) == 1 {
		return foundID, pathSeg, hasChrome
	}
	if hasChrome {
		return foundID, pathSeg, true
	}
	first := strings.TrimSpace(parts[0])
	firstOK := first == foundID || isCodexFooterSegment(first)
	if hasCodexSeg && firstOK {
		return foundID, pathSeg, true
	}
	return "", "", false
}

func matchSessionFromScrollback(
	raw string,
	paneCwd string,
	sessionByKey map[string]session.Session,
) (string, string, bool) {
	clean := view.StripANSI(raw)
	lines := strings.Split(clean, "\n")

	effectiveCwd := paneCwd
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" || strings.HasPrefix(line, `"`) || strings.HasPrefix(line, "{") {
			continue
		}
		if id, pathSeg, isFooter := codexFooterUUIDAt(lines, i); isFooter {
			sess, ok := sessionByKey[id]
			if !ok {
				return "", "", true
			}
			if paneCwd != "" && effectiveCwd == "" {
				return "", "", true
			}
			if pathSeg != "" && effectiveCwd != "" && !codexFooterPathMatchesCwd(pathSeg, effectiveCwd) {
				return "", "", true
			}
			if effectiveCwd != "" && sess.Dir != "" && !sameCleanPath(sess.Dir, effectiveCwd) {
				return "", "", true
			}
			return id, "matched session id in resurrected scrollback", true
		}
		if !isCodexTUIPromptOrStatusLine(line) {
			ids, hasPrompt, ambiguous := scrollbackResumeCommandIDs(line, effectiveCwd)
			if hasPrompt || isPrecededByResumeHint(lines, i) {
				if ambiguous {
					return "", "", true
				}
				if len(ids) == 1 {
					id := ids[0]
					sess, ok := sessionByKey[id]
					if !ok || (paneCwd != "" && sess.Dir != "" && !sameCleanPath(sess.Dir, paneCwd)) {
						return "", "", true
					}
					return id, "matched session id in resurrected scrollback", true
				}
				if hasPrompt && effectiveCwd != "" {
					if cmdText, _ := stripScrollbackPromptPrefix(line); cmdText != "" && shell.ScrollbackLineMayMutateDir(cmdText) {
						effectiveCwd = ""
					}
				}
			}
			if scrollbackCodexLineRe.MatchString(line) {
				var titles []string
				sawFooter := false
				for _, body := range stripCodexFooterBadgeCandidates(line) {
					parts := strings.Split(body, " · ")
					if len(parts) >= 3 && isCodexPathSegment(strings.TrimSpace(parts[1])) {
						title := strings.TrimSpace(strings.Join(parts[2:], " · "))
						if title == "" {
							continue
						}
						sawFooter = true
						if effectiveCwd != "" && codexFooterPathMatchesCwd(strings.TrimSpace(parts[1]), effectiveCwd) && !slices.Contains(titles, title) {
							titles = append(titles, title)
						}
					}
				}
				if sawFooter {
					if len(titles) > 0 {
						if id, _ := matchUniqueCodexTitleCandidates(titles, effectiveCwd, sessionByKey); id != "" {
							return id, "matched Codex footer title in resurrected scrollback", true
						}
					}
					return "", "", true
				}
			}
		}
	}
	return "", "", false
}

func matchUniqueCodexTitle(
	title, cwd string,
	sessionByKey map[string]session.Session,
) (string, bool) {
	return matchUniqueCodexTitleCandidates([]string{title}, cwd, sessionByKey)
}

func matchUniqueCodexTitleCandidates(
	titles []string,
	cwd string,
	sessionByKey map[string]session.Session,
) (string, bool) {
	positiveIDs := map[string]bool{}
	conflictIDs := map[string]bool{}
	var matched string
	for _, title := range titles {
		if title == "" {
			continue
		}
		for id, s := range sessionByKey {
			if cmp.Or(s.Format, s.Harness) != "codex" {
				continue
			}
			if !sameCleanPath(s.Dir, cwd) {
				continue
			}
			if s.Title != "" && s.Title == title {
				positiveIDs[id] = true
				conflictIDs[id] = true
				matched = id
			}
			if s.Name != "" && s.Name == title {
				conflictIDs[id] = true
			}
		}
		var prefix string
		if cut, ok := strings.CutSuffix(title, "…"); ok {
			prefix = cut
		} else if cut, ok := strings.CutSuffix(title, "..."); ok {
			prefix = cut
		} else {
			continue
		}
		nRunes := utf8.RuneCountInString(prefix)
		if nRunes == 0 {
			continue
		}
		for id, s := range sessionByKey {
			if cmp.Or(s.Format, s.Harness) != "codex" {
				continue
			}
			if !sameCleanPath(s.Dir, cwd) {
				continue
			}
			if s.Title != "" && strings.HasPrefix(s.Title, prefix) {
				conflictIDs[id] = true
				if nRunes >= 6 {
					positiveIDs[id] = true
					matched = id
				}
			}
			if s.Name != "" && strings.HasPrefix(s.Name, prefix) {
				conflictIDs[id] = true
			}
		}
	}
	if len(positiveIDs) == 1 && len(conflictIDs) == 1 {
		return matched, true
	}
	if len(conflictIDs) > 1 {
		return "", true
	}
	return "", false
}

func flattenPriorRecords(byInstance map[string][]mux.LocationRecord) []mux.LocationRecord {
	var all []mux.LocationRecord
	for _, recs := range byInstance {
		all = append(all, recs...)
	}
	slices.SortFunc(all, func(a, b mux.LocationRecord) int {
		if !a.LastSeen.Equal(b.LastSeen) {
			if a.LastSeen.After(b.LastSeen) {
				return -1
			}
			return 1
		}
		ta, tb := mux.ParseTmuxInstanceTime(a.Instance), mux.ParseTmuxInstanceTime(b.Instance)
		if ta != tb {
			if ta > tb {
				return -1
			}
			return 1
		}
		return strings.Compare(b.Key(), a.Key())
	})
	return all
}

func matchLegacyLatestForPane(
	p mux.Pane,
	priorRecs []mux.LocationRecord,
	sessionByKey map[string]session.Session,
	liveKeys, claimed, seenCurrent map[string]bool,
) (string, string) {
	for _, rec := range priorRecs {
		if rec.Session != p.Location.Session {
			continue
		}
		if rec.Window != p.Location.Window && (rec.WindowIndex <= 0 || rec.WindowIndex != p.WindowIndex) {
			continue
		}
		if len(rec.Latest) == 0 {
			continue
		}
		var matches []string
		for _, id := range rec.Latest {
			if liveKeys[id] || claimed[id] || seenCurrent[id] {
				continue
			}
			s, ok := sessionByKey[id]
			if !ok || s.Archived {
				continue
			}
			if sameCleanPath(s.Dir, p.Cwd) {
				matches = append(matches, id)
			}
		}
		if len(matches) == 1 {
			return matches[0], ""
		}
		if len(matches) > 1 {
			return "", fmt.Sprintf("multiple prior sessions (%d) in %s matching %s; use ax attach", len(matches), p.Location.DisplayPath(), filepath.Base(p.Cwd))
		}
	}
	return "", ""
}

func sameLivePane(a, b mux.Pane) bool {
	if a.ID != "" && b.ID != "" {
		return a.ID == b.ID
	}
	if a.Locator != "" && b.Locator != "" {
		return a.Locator == b.Locator
	}
	return false
}

func currentLivePaneSessions(lp mux.Pane, inv *mux.Inventory, byLoc map[string][]string) []string {
	var out []string
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id != "" && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	add(lp.SessionID)
	if inv != nil {
		for id, p := range inv.LiveSessions {
			if sameLivePane(lp, p) {
				add(id)
			}
		}
	}
	for _, loc := range []string{lp.ID, lp.Locator} {
		if loc == "" {
			continue
		}
		for _, id := range byLoc[loc] {
			add(id)
		}
	}
	return out
}

func trimExeLower(name string) string {
	return strings.TrimSuffix(strings.ToLower(filepath.Base(strings.TrimSpace(name))), ".exe")
}

func expectedHarnessNames(harnessName string, harnessByName map[string]config.Harness) map[string]bool {
	out := map[string]bool{}
	add := func(v string) {
		if k := trimExeLower(v); k != "" {
			out[k] = true
		}
	}
	add(harnessName)
	if h, ok := harnessByName[harnessName]; ok {
		add(h.Name)
		if h.Format == "antigravity" {
			add("antigravity")
		}
		for _, command := range []struct {
			argv []string
			text string
		}{{h.LaunchArgv, h.Launch}, {h.ResumeArgv, h.Resume}} {
			commands, err := shell.ArgvCommands(command.argv)
			if len(command.argv) == 0 {
				commands, err = shell.Commands(command.text)
			}
			if err == nil && len(commands) > 0 {
				argv := commands[len(commands)-1]
				if len(argv) > 0 {
					add(argv[0])
				}
			}
		}
	}
	return out
}

func unwrapEnvArgv(fields []string) []string {
	return mux.UnwrapEnvFields(fields)
}

func finalShellArgv(start string) []string {
	if strings.TrimSpace(start) == "" {
		return nil
	}
	argv, ok := shell.FinalRawCommand(start)
	if !ok || len(argv) == 0 {
		return nil
	}
	return argv
}

func remoteAttachTailMatches(rest []string, hc config.Host, remoteID string) bool {
	return mux.RemoteAttachTailMatches(rest, hc, remoteID)
}

func remoteAttachMatchesArgv(argv, wantFields []string, hc config.Host, remoteID string) bool {
	if len(wantFields) == 0 || len(argv) <= len(wantFields) {
		return false
	}
	if trimExeLower(argv[0]) != trimExeLower(wantFields[0]) {
		return false
	}
	if !slices.Equal(argv[1:len(wantFields)], wantFields[1:]) {
		return false
	}
	return remoteAttachTailMatches(argv[len(wantFields):], hc, remoteID)
}

func paneRunningSessionProcess(
	lp mux.Pane,
	sessionID string,
	harnessNames map[string]bool,
	harnessByName map[string]config.Harness,
	sessionByKey map[string]session.Session,
	hostByName map[string]config.Host,
) bool {
	if hostName, remoteID, ok := strings.Cut(sessionID, "/"); ok && hostName != "" && remoteID != "" {
		hc, found := hostByName[hostName]
		if !found {
			return false
		}
		fields, _, err := hc.TransportFields(true)
		if err != nil || len(fields) == 0 {
			return false
		}
		execFields := unwrapEnvArgv(fields)
		if len(execFields) == 0 {
			return false
		}
		wantBin := trimExeLower(execFields[0])
		if trimExeLower(lp.Cmd) != wantBin && trimExeLower(lp.Agent) != wantBin {
			return false
		}
		wantEP := mux.RemoteEndpointTag(hc)
		epMatches := lp.Endpoint != "" && mux.RemoteEndpointTagMatches(hc, lp.Endpoint, lp.Cwd)
		if lp.Endpoint != "" && wantEP != "" && !epMatches {
			return false
		}
		if trimExeLower(lp.Agent) == wantBin {
			return true
		}
		if final := finalShellArgv(lp.Start); len(final) > 0 {
			finalExec := unwrapEnvArgv(final)
			if len(finalExec) > 0 && trimExeLower(finalExec[0]) == wantBin {
				if len(execFields) < len(fields) && epMatches {
					return remoteAttachMatchesArgv(final, execFields, hc, remoteID)
				}
				return remoteAttachMatchesArgv(final, fields, hc, remoteID)
			}
		}
		if strings.Contains(lp.Start, mux.RestoreWrapperMarker(sessionID)) {
			return len(execFields) == len(fields) || epMatches
		}
		return false
	}
	sess, ok := sessionByKey[sessionID]
	if !ok || strings.TrimSpace(sess.Harness) == "" {
		return false
	}
	if sess.Harness == "omp" || mux.IsOMPPane(lp) {
		return sess.Harness == "omp" && mux.VerifiedOMP(lp, sessionID)
	}
	gotHarness := trimExeLower(lp.Harness(harnessNames))
	expected := expectedHarnessNames(sess.Harness, harnessByName)
	if gotHarness == "" || !expected[gotHarness] {
		return false
	}
	if strings.TrimSpace(lp.Start) != "" {
		if strings.Contains(lp.Start, mux.RestoreWrapperMarker(sessionID)) {
			return true
		}
		if cmdID := mux.SessionIDFromCmd(lp.Start, harnessNames); cmdID != "" {
			return cmdID == sessionID
		}
		if lp.Tag == sessionID {
			return false
		}
	}
	return true
}

func paneOccupiedByRestoredSibling(
	lp mux.Pane,
	wantSessionID string,
	saved mux.LocationRecord,
	inv *mux.Inventory,
	byLoc map[string][]string,
	harnessNames map[string]bool,
	harnessByName map[string]config.Harness,
	sessionByKey map[string]session.Session,
	hostByName map[string]config.Host,
) bool {
	if len(saved.RestoredPanes) == 0 {
		return false
	}
	liveIDs := currentLivePaneSessions(lp, inv, byLoc)
	if len(liveIDs) > 0 {
		for _, id := range liveIDs {
			if id == wantSessionID || !slices.Contains(saved.RestoredPanes, id) {
				return false
			}
			if !paneRunningSessionProcess(lp, id, harnessNames, harnessByName, sessionByKey, hostByName) && !mux.IsRestoreWrapperPane(lp, id) {
				return false
			}
		}
		return true
	}
	for _, id := range saved.RestoredPanes {
		if id != "" && id != wantSessionID && mux.IsRestoreWrapperPane(lp, id) {
			return true
		}
	}
	return false
}

func remoteEndpointFingerprint(h config.Host) string {
	key := sshTargetKey(h)
	if mux.HostTransportUsesRelativePaths(h) || mux.HostTransportUsesDynamicEnv(h) {
		key += "\x00ep=" + mux.RemoteEndpointTag(h)
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:16])
}

func matchesRestoreConfirmation(confirmed []RestoreConfirmation, e RestoreEntry) bool {
	for _, c := range confirmed {
		if strings.TrimSpace(c.SessionID) == "" || c.SessionID != e.SessionID {
			continue
		}
		if c.Yolo != e.Yolo || c.Subagent != e.Subagent || c.Action != e.Action || c.PriorInstance != e.PriorInstance || c.PaneID != e.PaneID || c.PaneIndex != e.PaneIndex {
			continue
		}
		if c.RemoteEndpoint != e.RemoteEndpoint || (e.Host != "" && c.RemoteEndpoint == "") {
			continue
		}
		if c.Target.Instance != e.Target.Instance ||
			c.Target.SessionID != e.Target.SessionID ||
			c.Target.Session != e.Target.Session ||
			c.Target.WindowID != e.Target.WindowID ||
			c.Target.Window != e.Target.Window {
			continue
		}
		return true
	}
	return false
}

func sameCleanPath(a, b string) bool {
	if strings.TrimSpace(a) == "" || strings.TrimSpace(b) == "" {
		return false
	}
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if ca == cb {
		return true
	}
	ra, errA := filepath.EvalSymlinks(ca)
	rb, errB := filepath.EvalSymlinks(cb)
	return errA == nil && errB == nil && ra == rb
}
