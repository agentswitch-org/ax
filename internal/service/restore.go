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
	// The representative fits in LiveSessions, but every verified viewer
	// owns a distinct occupancy record.
	for _, pane := range inv.Panes {
		if pane.Managed && pane.SessionVerified && !pane.Dead && pane.Location.IsTarget() {
			if s, ok := byKey[pane.SessionID]; ok && s.Managed {
				inv.RecordPaneBinding(pane, s.ID, s.Harness, runtimes[s.ID].Yolo, now)
			}
		}
	}
	for key, pane := range inv.LiveSessions {
		if pane.Managed || !pane.Location.IsTarget() || adopt.IsNativeID(key) {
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
		return SnapshotOccupancyResult{}, fmt.Errorf("%w: no active Client", ErrInvalidInput)
	}
	sessions := s.indexFn(cfg)
	sessions, locators, inv, invErr := adopt.Discover(m, sessions, cfg.HarnessNames())
	if invErr != nil {
		return SnapshotOccupancyResult{}, invErr
	}
	if inv == nil || inv.Scope == "" {
		return SnapshotOccupancyResult{}, fmt.Errorf("%w: Client inventory unavailable", ErrInvalidInput)
	}
	panePIDs := map[string]int{}
	for id, p := range inv.LiveSessions {
		if p.PID > 0 {
			panePIDs[id] = p.PID
		}
	}
	runtimes := state.ComputeWithConfig(cfg, sessions, locators, panePIDs)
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
			return plan, fmt.Errorf("%w: no Client available", ErrInvalidInput)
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
		s.recordSSHContact(cfg, target, rep, time.Now())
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

func buildHarnessAndHostMaps(cfg config.Config) (map[string]config.Harness, map[string]config.Host) {
	harnessByName := make(map[string]config.Harness, len(cfg.Harnesses))
	for _, h := range cfg.Harnesses {
		harnessByName[h.Name] = h
	}
	hostByName := map[string]config.Host{}
	for _, h := range hostreg.Merge(cfg.Hosts) {
		hostByName[h.Name] = h
	}
	return harnessByName, hostByName
}

func lookupHarnessByMap(cfg config.Config, byName map[string]config.Harness, name string) (config.Harness, bool) {
	if h, ok := byName[name]; ok {
		return h, true
	}
	return harness.LookupConfig(cfg.Harnesses, name)
}

func peerAttachExecCommand(hc config.Host, args ...string) (cmd, dir, endpoint string, err error) {
	if mux.HostTransportUsesRelativePaths(hc) {
		wd, wdErr := os.Getwd()
		if wdErr != nil || wd == "" {
			return "", "", "", fmt.Errorf("resolve working directory for remote host %q: %w", hc.Name, wdErr)
		}
		dir = wd
	}
	fields, endpoint, ok := mux.ResolveHostTransport(hc, dir)
	if !ok {
		if _, _, tErr := hc.TransportFields(true); tErr != nil {
			return "", "", "", tErr
		}
		return "", "", "", fmt.Errorf("invalid transport for remote host %q", hc.Name)
	}
	words := hc.AXWords(args...)
	if len(args) > 0 && (args[0] == "attach" || args[0] == "new") {
		words = hc.SSHPeerAXWords(fields, args...)
	}
	argv := append(slices.Clone(fields), words...)
	return renderExecArgv(argv), dir, endpoint, nil
}

func remoteSessionResumeSupported(cfg config.Config, harnessByName map[string]config.Harness, sess session.Session) error {
	if sess.ObservedOnly {
		return ErrObservedOnly
	}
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
	hc, ok := lookupHarnessByMap(cfg, harnessByName, hName)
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

type restoreScopeFilter struct {
	scope       string
	sessionName string
	targetSess  string
	targetWin   string
	origin      mux.Location
}

func parseRestoreScope(opts RestoreOptions, origin mux.Location) (restoreScopeFilter, error) {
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
		if !origin.IsTarget() {
			return restoreScopeFilter{}, fmt.Errorf("%w: --here requires running inside a live Location", ErrInvalidInput)
		}
	case "session":
		if strings.TrimSpace(opts.SessionName) == "" {
			return restoreScopeFilter{}, fmt.Errorf("%w: session scope requires session_name", ErrInvalidInput)
		}
	case "target":
		if strings.TrimSpace(opts.Target) == "" {
			return restoreScopeFilter{}, fmt.Errorf("%w: target scope requires target", ErrInvalidInput)
		}
	default:
		return restoreScopeFilter{}, fmt.Errorf("%w: unknown restore scope %q", ErrInvalidInput, scope)
	}
	targetSess, targetWin := parseTargetFilter(opts.Target)
	return restoreScopeFilter{
		scope:       scope,
		sessionName: strings.TrimSpace(opts.SessionName),
		targetSess:  targetSess,
		targetWin:   targetWin,
		origin:      origin,
	}, nil
}

func (f restoreScopeFilter) matches(loc mux.Location, winIdx int) bool {
	switch f.scope {
	case "all":
		return true
	case "here":
		return loc.Key() == f.origin.Key()
	case "session":
		if strings.HasPrefix(f.sessionName, "session:") {
			return loc.SessionID == f.sessionName
		}
		return strings.EqualFold(loc.Session, f.sessionName)
	case "target":
		if strings.HasPrefix(f.targetSess, "session:") || strings.HasPrefix(f.targetWin, "window:") {
			return strings.HasPrefix(loc.Instance, "rex:") &&
				(f.targetSess == "" || loc.SessionID == f.targetSess) &&
				(f.targetWin == "" || loc.WindowID == f.targetWin)
		}
		if !strings.EqualFold(loc.Session, f.targetSess) {
			return false
		}
		if f.targetWin == "" {
			return true
		}
		if strings.EqualFold(loc.Window, f.targetWin) {
			return true
		}
		if idx, err := strconv.Atoi(f.targetWin); err == nil && idx == winIdx {
			return true
		}
		return false
	default:
		return false
	}
}

type validatedRestoreCandidate struct {
	sess     session.Session
	isRemote bool
	hostCfg  config.Host
	title    string
	dir      string
	subagent bool
	parentID string
}

type pendingRestorePane struct {
	pr   mux.PaneRecord
	cand validatedRestoreCandidate
	yolo bool
}

type restorePlanner struct {
	ctx                    context.Context
	s                      *Service
	cfg                    config.Config
	m                      mux.Multiplexer
	inv                    *mux.Inventory
	opts                   RestoreOptions
	scopeFilter            restoreScopeFilter
	includeInfer           bool
	createMissing          bool
	preserveYolo           bool
	includeRemote          bool
	includeSubagents       bool
	sessionByKey           map[string]session.Session
	remoteSessions         map[string]session.Session
	verifiedRemoteHosts    map[string]bool
	attemptedRemoteRefresh map[string]bool
	harnessByName          map[string]config.Harness
	harnessNames           map[string]bool
	hostByName             map[string]config.Host
	selectedFilter         map[string]bool
	confirmedBySession     map[string]RestoreConfirmation
	confirmedPaneIDs       map[string]bool
	liveKeys               map[string]bool
	paneSessionsByLocator  map[string][]string
	panesByTarget          map[string][]mux.Pane
	deadPanesByTarget      map[string][]mux.Pane
	claimedSessions        map[string]bool
	claimedPanes           map[string]bool
	tier1Targets           map[string]bool
	plan                   *RestorePlan
}

func (p *restorePlanner) recordHasOnlyForeignEndpoint(rec mux.LocationRecord, id string) bool {
	hostName, _, isRem := strings.Cut(id, "/")
	if !isRem || hostName == "" {
		return false
	}
	hc, hasHost := p.hostByName[hostName]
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

func checkRestoreSessionEligible(
	cfg config.Config,
	harnessByName map[string]config.Harness,
	sess session.Session,
	recordedHarness string,
	includeSubagents bool,
	isRemote bool,
) string {
	if !isRemote && sess.ObservedOnly {
		return ErrObservedOnly.Error()
	}
	if sess.Subagent && !includeSubagents {
		return "subagent excluded"
	}
	if sess.Archived {
		return "session is archived"
	}
	if isRemote {
		if rErr := remoteSessionResumeSupported(cfg, harnessByName, sess); rErr != nil {
			return rErr.Error()
		}
		return ""
	}
	if sess.Dir != "" && !config.DirExists(sess.Dir) {
		return fmt.Sprintf("directory does not exist: %s", sess.Dir)
	}
	hName := cmp.Or(sess.Harness, recordedHarness)
	hc, ok := lookupHarnessByMap(cfg, harnessByName, hName)
	if !ok {
		return fmt.Sprintf("unknown harness %q", hName)
	}
	if err := harness.ResumeSupported(hc, sess); err != nil {
		return err.Error()
	}
	return ""
}

func (p *restorePlanner) validateCandidate(sessionID, recordedHarness, recordedEndpoint, recordedCwd string) (validatedRestoreCandidate, string) {
	var out validatedRestoreCandidate
	if p.liveKeys[sessionID] || p.s.wasRecentlyOpened(sessionID) {
		return out, "already live"
	}
	if p.claimedSessions[sessionID] {
		return out, "already scheduled"
	}
	if hostName, remoteID, ok := strings.Cut(sessionID, "/"); ok && hostName != "" && remoteID != "" {
		out.isRemote = true
		out.title = sessionID
		if !p.includeRemote {
			return out, "remote session excluded"
		}
		hc, found := p.hostByName[hostName]
		if !found {
			return out, fmt.Sprintf("unknown remote host %q", hostName)
		}
		if recordedEndpoint != "" {
			if curTag := mux.RemoteEndpointTag(hc); curTag != "" && !mux.RemoteEndpointTagMatches(hc, recordedEndpoint, recordedCwd) {
				return out, "remote host endpoint changed"
			}
		}
		if !p.verifiedRemoteHosts[hostName] && !p.opts.SkipRemoteRefresh && !p.attemptedRemoteRefresh[hostName] {
			p.attemptedRemoteRefresh[hostName] = true
			if peerSess, ok := p.s.ensureRemotePeerHostForRestore(p.ctx, p.cfg, p.hostByName, hostName, true); ok {
				p.verifiedRemoteHosts[hostName] = true
				for _, ps := range peerSess {
					if ps.LivePane == "" && ps.Host != "" {
						p.remoteSessions[session.Key(ps)] = ps
					}
				}
			}
		}
		if !p.verifiedRemoteHosts[hostName] {
			return out, "remote host unavailable; cannot verify subagent status"
		}
		remSess, foundRem := p.remoteSessions[sessionID]
		if !foundRem {
			return out, "remote session not found on host"
		}
		out.sess = remSess
		out.title = cmp.Or(remSess.Name, remSess.Title, sessionID)
		out.dir = remSess.Dir
		if remSess.Subagent {
			out.subagent, out.parentID = true, remSess.Parent
		}
		if reason := checkRestoreSessionEligible(p.cfg, p.harnessByName, remSess, "", p.includeSubagents, true); reason != "" {
			return out, reason
		}
		out.hostCfg = hc
		return out, ""
	}
	found, ok := p.sessionByKey[sessionID]
	if !ok {
		out.title = sessionID
		return out, "session transcript not found"
	}
	out.sess = found
	out.title = cmp.Or(found.Name, found.Title, found.ID)
	out.dir = found.Dir
	out.subagent = found.Subagent
	out.parentID = found.Parent
	if reason := checkRestoreSessionEligible(p.cfg, p.harnessByName, found, recordedHarness, p.includeSubagents, false); reason != "" {
		return out, reason
	}
	return out, ""
}

func (p *restorePlanner) addEntry(
	sessionID, harnessName string,
	cand validatedRestoreCandidate,
	yolo bool,
	action RestoreActionKind,
	conf RestoreConfidence,
	reason string,
	target, saved TargetLocation,
	pane *mux.Pane,
	paneIdx int,
	priorInstance string,
) {
	hostName, remoteEndpoint := p.remoteMeta(sessionID, cand)
	entry := RestoreEntry{
		SessionID:      sessionID,
		Harness:        cmp.Or(cand.sess.Harness, harnessName),
		Title:          cand.title,
		Dir:            cand.dir,
		Host:           hostName,
		RemoteEndpoint: remoteEndpoint,
		Yolo:           yolo,
		Subagent:       cand.subagent,
		Parent:         cand.parentID,
		Action:         action,
		Confidence:     conf,
		Reason:         reason,
		Target:         target,
		PaneIndex:      paneIdx,
		SavedLocation:  saved,
		PriorInstance:  priorInstance,
	}
	if pane != nil {
		entry.PaneID = pane.ID
		entry.PaneIndex = pane.PaneIndex
		entry.PanePID = pane.PID
		p.claimedPanes[pane.Target()] = true
	}
	p.claimedSessions[sessionID] = true
	p.plan.Restorable = append(p.plan.Restorable, entry)
}

func (p *restorePlanner) appendSkip(sessionID, harnessName, title string, target TargetLocation, paneID, reason string) {
	if reason == "already live" || reason == "already scheduled" {
		return
	}
	p.plan.Skipped = append(p.plan.Skipped, RestoreSkipped{
		SessionID: sessionID,
		Harness:   harnessName,
		Title:     title,
		Target:    target,
		PaneID:    paneID,
		Reason:    reason,
	})
}

func (p *restorePlanner) remoteMeta(sessionID string, cand validatedRestoreCandidate) (hostName, remoteEndpoint string) {
	if !cand.isRemote {
		return "", ""
	}
	hostName, _, _ = strings.Cut(sessionID, "/")
	return hostName, remoteEndpointFingerprint(cand.hostCfg)
}

func (p *restorePlanner) selectDeadPaneForUnmatched(
	sessionID, wantDir string,
	liveTarget mux.LocationRecord,
	deadTargetPanes []mux.Pane,
) (mux.Pane, bool) {
	conf, hasConf := p.confirmedBySession[sessionID]
	sameTarget := hasConf && conf.Target.SessionID == liveTarget.SessionID && conf.Target.WindowID == liveTarget.WindowID
	if sameTarget && conf.Action == RestoreSplitTarget {
		return mux.Pane{}, false
	}
	if sameTarget && conf.Action == RestoreInPlace && conf.PaneID != "" {
		for _, dp := range deadTargetPanes {
			if !p.claimedPanes[dp.Target()] && dp.ID == conf.PaneID {
				return dp, true
			}
		}
	}
	if wantDir != "" {
		for _, dp := range deadTargetPanes {
			if !p.claimedPanes[dp.Target()] && sameCleanPath(dp.Cwd, wantDir) {
				return dp, true
			}
		}
	}
	for _, dp := range deadTargetPanes {
		if !p.claimedPanes[dp.Target()] {
			return dp, true
		}
	}
	return mux.Pane{}, false
}

func (p *restorePlanner) planTier1LiveTarget(saved, liveTarget mux.LocationRecord, seenCurrent map[string]bool) {
	targetLoc := toTargetLocation(liveTarget.Location)
	savedLoc := toTargetLocation(saved.Location)
	targetPanes := p.panesByTarget[liveTarget.Key()]
	deadTargetPanes := p.deadPanesByTarget[liveTarget.Key()]
	var unmatched []pendingRestorePane

	for _, pr := range saved.Panes {
		if seenCurrent[pr.SessionID] && !p.liveKeys[pr.SessionID] {
			continue
		}
		if len(p.selectedFilter) > 0 && !p.selectedFilter[pr.SessionID] && strings.Contains(pr.SessionID, "/") {
			if !p.liveKeys[pr.SessionID] {
				for _, dp := range deadTargetPanes {
					if dp.PaneIndex == pr.PaneIndex && !p.claimedPanes[dp.Target()] && !p.confirmedPaneIDs[dp.ID] {
						p.claimedPanes[dp.Target()] = true
						break
					}
				}
			}
			continue
		}
		cand, skipReason := p.validateCandidate(pr.SessionID, pr.Harness, pr.Endpoint, pr.Cwd)
		if skipReason != "" {
			p.appendSkip(pr.SessionID, cmp.Or(cand.sess.Harness, pr.Harness), cand.title, targetLoc, "", skipReason)
			continue
		}
		useYolo := pr.Yolo && p.preserveYolo
		if dp, ok := findPaneByIndex(deadTargetPanes, pr.PaneIndex); ok && !p.claimedPanes[dp.Target()] {
			p.addEntry(pr.SessionID, pr.Harness, cand, useYolo, RestoreInPlace, RestoreExact, "exact pane match", targetLoc, savedLoc, &dp, dp.PaneIndex, saved.Instance)
			continue
		}
		if lp, ok := findPaneByIndex(targetPanes, pr.PaneIndex); ok {
			if !lp.Shell() && !paneOccupiedByRestoredSibling(lp, pr.SessionID, saved, p.inv, p.paneSessionsByLocator, p.harnessNames, p.harnessByName, p.sessionByKey, p.hostByName) {
				reason := fmt.Sprintf("pane busy (running %s)", cmp.Or(lp.Cmd, "process"))
				p.appendSkip(pr.SessionID, cmp.Or(cand.sess.Harness, pr.Harness), cand.title, targetLoc, lp.ID, reason)
				continue
			}
		}
		unmatched = append(unmatched, pendingRestorePane{pr: pr, cand: cand, yolo: useYolo})
	}

	for _, up := range unmatched {
		if p.claimedSessions[up.pr.SessionID] {
			continue
		}
		wantDir := cmp.Or(up.pr.Cwd, up.cand.dir)
		if matchedPane, ok := p.selectDeadPaneForUnmatched(up.pr.SessionID, wantDir, liveTarget, deadTargetPanes); ok {
			p.addEntry(up.pr.SessionID, up.pr.Harness, up.cand, up.yolo, RestoreInPlace, RestoreExact, "matched dead pane in Location", targetLoc, savedLoc, &matchedPane, matchedPane.PaneIndex, saved.Instance)
		} else if p.createMissing && mux.CanRestoreSplit(p.m, liveTarget.Location) {
			p.addEntry(up.pr.SessionID, up.pr.Harness, up.cand, up.yolo, RestoreSplitTarget, RestoreExact, "split pane in Location", targetLoc, savedLoc, nil, up.pr.PaneIndex, saved.Instance)
		} else {
			reason := "no dead pane available in Location; preserving live panes"
			if p.createMissing {
				reason = "Client does not support splitting live Locations for restore"
			}
			p.appendSkip(up.pr.SessionID, cmp.Or(up.cand.sess.Harness, up.pr.Harness), up.cand.title, targetLoc, "", reason)
		}
	}
}

func (p *restorePlanner) planTier1MissingTarget(owner string, saved mux.LocationRecord, seenCurrent map[string]bool) {
	savedLoc := toTargetLocation(saved.Location)
	for _, pr := range saved.Panes {
		if seenCurrent[pr.SessionID] && !p.liveKeys[pr.SessionID] {
			continue
		}
		if len(p.selectedFilter) > 0 && !p.selectedFilter[pr.SessionID] && strings.Contains(pr.SessionID, "/") {
			continue
		}
		cand, skipReason := p.validateCandidate(pr.SessionID, pr.Harness, pr.Endpoint, pr.Cwd)
		if skipReason != "" {
			p.appendSkip(pr.SessionID, cmp.Or(cand.sess.Harness, pr.Harness), cand.title, savedLoc, "", skipReason)
			continue
		}
		if owner == "rex" {
			p.appendSkip(pr.SessionID, pr.Harness, cand.title, savedLoc, "", "original Rex window is no longer live")
			continue
		}
		if !p.createMissing {
			p.appendSkip(pr.SessionID, cmp.Or(cand.sess.Harness, pr.Harness), cand.title, savedLoc, "", "Location not present in this Client")
			continue
		}
		p.addEntry(pr.SessionID, pr.Harness, cand, pr.Yolo && p.preserveYolo, RestoreNewWindow, RestoreExact, "recreate missing Location", savedLoc, savedLoc, nil, pr.PaneIndex, saved.Instance)
	}
}

func (p *restorePlanner) planTier2Inference(
	liveTargets []mux.LocationRecord,
	priorInstances map[string][]mux.LocationRecord,
	seenCurrent map[string]bool,
) {
	var inferPanes []mux.Pane
	for _, lt := range liveTargets {
		if !p.scopeFilter.matches(lt.Location, lt.WindowIndex) {
			continue
		}
		for _, dp := range p.deadPanesByTarget[lt.Key()] {
			if !p.claimedPanes[dp.Target()] {
				inferPanes = append(inferPanes, dp)
			}
		}
		if p.createMissing && mux.CanRestoreSplit(p.m, lt.Location) {
			for _, lp := range p.panesByTarget[lt.Key()] {
				if lp.Shell() && lp.SessionID == "" && lp.Agent == "" && !p.claimedPanes[lp.Target()] {
					inferPanes = append(inferPanes, lp)
				}
			}
		}
	}
	if len(inferPanes) == 0 {
		return
	}

	scrollbacks := readPaneScrollbacks(p.m, inferPanes)
	allPriorRecs := flattenPriorRecords(priorInstances)

	inferMatchesConfirmed := func(matchedID string, lp mux.Pane) bool {
		conf, hasConf := p.confirmedBySession[matchedID]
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
	scheduleInferred := func(lp mux.Pane, pKey, matchedID, reason string) {
		cand, skipReason := p.validateCandidate(matchedID, "", "", lp.Cwd)
		target := toTargetLocation(lp.Location)
		if skipReason != "" {
			p.appendSkip(matchedID, cand.sess.Harness, cand.title, target, lp.ID, skipReason)
			return
		}
		if lp.Dead {
			p.addEntry(matchedID, "", cand, false, RestoreInPlace, RestoreInferred, reason, target, TargetLocation{}, &lp, lp.PaneIndex, "")
		} else {
			p.claimedPanes[pKey] = true
			p.addEntry(matchedID, "", cand, false, RestoreSplitTarget, RestoreInferred, reason, target, target, nil, lp.PaneIndex, "")
		}
	}

	for _, lp := range inferPanes {
		pKey := lp.Target()
		if p.claimedPanes[pKey] {
			continue
		}
		if sb := scrollbacks[pKey]; sb != "" {
			matchedID, reason, stopFallback := matchSessionFromScrollback(sb, lp.Cwd, p.sessionByKey)
			if matchedID != "" {
				if seenCurrent[matchedID] && !p.liveKeys[matchedID] {
					continue
				}
				if !inferMatchesConfirmed(matchedID, lp) {
					continue
				}
				scheduleInferred(lp, pKey, matchedID, reason)
				continue
			}
			if stopFallback {
				continue
			}
		}
		if p.tier1Targets[lp.Location.Key()] || lp.Cwd == "" {
			continue
		}
		if matchedID, skipMsg := matchLegacyLatestForPane(lp, allPriorRecs, p.sessionByKey, p.liveKeys, p.claimedSessions, seenCurrent); matchedID != "" {
			if !inferMatchesConfirmed(matchedID, lp) {
				continue
			}
			scheduleInferred(lp, pKey, matchedID, "last session in Location matching directory")
		} else if skipMsg != "" {
			p.appendSkip("", "", "", toTargetLocation(lp.Location), lp.ID, skipMsg)
		}
	}
}

func findPaneByIndex(panes []mux.Pane, paneIdx int) (mux.Pane, bool) {
	for _, p := range panes {
		if p.PaneIndex == paneIdx {
			return p, true
		}
	}
	return mux.Pane{}, false
}

func sortLocationRecords(recs []mux.LocationRecord) {
	slices.SortFunc(recs, func(a, b mux.LocationRecord) int {
		return cmp.Or(
			strings.Compare(a.Session, b.Session),
			cmp.Compare(a.WindowIndex, b.WindowIndex),
			strings.Compare(a.Window, b.Window),
			strings.Compare(a.Key(), b.Key()),
		)
	})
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
	scopeFilter, err := parseRestoreScope(opts, inv.Origin)
	if err != nil {
		return plan, err
	}

	harnessByName, hostByName := buildHarnessAndHostMaps(cfg)
	planner := &restorePlanner{
		ctx:                    ctx,
		s:                      s,
		cfg:                    cfg,
		m:                      m,
		inv:                    inv,
		opts:                   opts,
		scopeFilter:            scopeFilter,
		includeInfer:           optBool(opts.IncludeInfer, true),
		createMissing:          optBool(opts.CreateMissing, true),
		preserveYolo:           optBool(opts.PreserveYolo, true),
		includeRemote:          optBool(opts.IncludeRemote, true),
		includeSubagents:       optBool(opts.IncludeSubagents, false),
		sessionByKey:           make(map[string]session.Session, len(sessions)),
		remoteSessions:         map[string]session.Session{},
		verifiedRemoteHosts:    map[string]bool{},
		attemptedRemoteRefresh: map[string]bool{},
		harnessByName:          harnessByName,
		harnessNames:           cfg.HarnessNames(),
		hostByName:             hostByName,
		selectedFilter:         map[string]bool{},
		confirmedBySession:     map[string]RestoreConfirmation{},
		confirmedPaneIDs:       map[string]bool{},
		liveKeys:               map[string]bool{},
		paneSessionsByLocator:  map[string][]string{},
		panesByTarget:          map[string][]mux.Pane{},
		deadPanesByTarget:      map[string][]mux.Pane{},
		claimedSessions:        map[string]bool{},
		claimedPanes:           map[string]bool{},
		tier1Targets:           map[string]bool{},
		plan:                   &plan,
	}

	for hostName, ok := range opts.VerifiedRemoteHosts {
		if ok && hostName != "" {
			planner.verifiedRemoteHosts[hostName] = true
		}
	}
	if onlinePeers, cachedPeerSessions := s.onlinePeerState(cfg); len(onlinePeers) > 0 {
		for hostName := range onlinePeers {
			planner.verifiedRemoteHosts[hostName] = true
		}
		for _, sess := range cachedPeerSessions {
			if sess.LivePane == "" && sess.Host != "" {
				planner.remoteSessions[session.Key(sess)] = sess
			}
		}
	}
	for _, sess := range sessions {
		if sess.LivePane != "" {
			continue
		}
		if sess.Host != "" {
			planner.verifiedRemoteHosts[sess.Host] = true
			planner.remoteSessions[session.Key(sess)] = sess
			continue
		}
		planner.sessionByKey[session.Key(sess)] = sess
	}
	for _, id := range opts.SessionIDs {
		if id = strings.TrimSpace(id); id != "" {
			planner.selectedFilter[id] = true
		}
	}
	if opts.Confirmed != nil {
		for _, c := range opts.Confirmed {
			if id := strings.TrimSpace(c.SessionID); id != "" {
				if len(opts.SessionIDs) == 0 {
					planner.selectedFilter[id] = true
				}
				planner.confirmedBySession[id] = c
				if c.PaneID != "" {
					planner.confirmedPaneIDs[c.PaneID] = true
				}
			}
		}
	}

	for k := range inv.LiveSessions {
		planner.liveKeys[k] = true
	}
	for k, loc := range locators {
		if loc != "" {
			planner.liveKeys[k] = true
			planner.paneSessionsByLocator[loc] = append(planner.paneSessionsByLocator[loc], k)
		}
	}
	for k := range live.LiveIDs() {
		planner.liveKeys[k] = true
	}
	for key, sess := range planner.sessionByKey {
		if sess.Managed {
			planner.liveKeys[key] = true
		}
	}

	for _, p := range inv.Panes {
		if p.Location.IsTarget() {
			k := p.Location.Key()
			planner.panesByTarget[k] = append(planner.panesByTarget[k], p)
		}
	}
	for _, p := range inv.DeadPanes {
		if p.Location.IsTarget() {
			p.Dead = true
			k := p.Location.Key()
			planner.deadPanesByTarget[k] = append(planner.deadPanesByTarget[k], p)
		}
	}
	sortPanes := func(m map[string][]mux.Pane) {
		for k := range m {
			slices.SortFunc(m[k], func(a, b mux.Pane) int {
				return cmp.Or(cmp.Compare(a.PaneIndex, b.PaneIndex), strings.Compare(a.ID, b.ID))
			})
		}
	}
	sortPanes(planner.panesByTarget)
	sortPanes(planner.deadPanesByTarget)

	// Group live windows and persisted records by mux owner (supports both
	// standalone tmux and composite multi-mux setups).
	liveTargetsByOwner := map[string][]mux.LocationRecord{}
	liveInstancesByOwner := map[string]map[string]bool{}
	seenInCurrentByOwner := map[string]map[string]bool{}
	markSeen := func(owner string, rec mux.LocationRecord, ids []string) {
		if seenInCurrentByOwner[owner] == nil {
			seenInCurrentByOwner[owner] = map[string]bool{}
		}
		for _, id := range ids {
			if !planner.recordHasOnlyForeignEndpoint(rec, id) {
				seenInCurrentByOwner[owner][id] = true
			}
		}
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
		markSeen(owner, rec, rec.Agents)
		markSeen(owner, rec, rec.Latest)
		for _, pr := range rec.Panes {
			if !planner.recordHasOnlyForeignEndpoint(rec, pr.SessionID) {
				seenInCurrentByOwner[owner][pr.SessionID] = true
			}
		}
	}
	// Also include persisted records from the current instance in seenInCurrent
	// so sessions that ran and cleanly exited on the current instance are never
	// re-offered from a previous dead instance.
	priorByOwner := map[string]map[string][]mux.LocationRecord{}
	for _, rec := range records {
		if !rec.IsTarget() || rec.Instance == "" {
			continue
		}
		owner := muxOwnerOf(inv.Scope, rec.Location)
		if liveInstancesByOwner[owner][rec.Instance] {
			markSeen(owner, rec, rec.Agents)
			markSeen(owner, rec, rec.Latest)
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
	if !opts.ActiveMuxOnly && planner.createMissing {
		for owner := range priorByOwner {
			ownerSet[owner] = true
		}
	}
	owners := make([]string, 0, len(ownerSet))
	for owner := range ownerSet {
		owners = append(owners, owner)
	}
	slices.Sort(owners)

	for _, owner := range owners {
		liveTargets := liveTargetsByOwner[owner]
		sortLocationRecords(liveTargets)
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
		sortLocationRecords(bestRecs)
		matchedLiveTarget := map[string]bool{}
		for _, saved := range bestRecs {
			if len(saved.Panes) == 0 {
				continue
			}
			if liveTarget, hasLiveTarget := matchLiveTarget(saved, liveTargets, matchedLiveTarget); hasLiveTarget {
				if !scopeFilter.matches(liveTarget.Location, liveTarget.WindowIndex) {
					continue
				}
				matchedLiveTarget[liveTarget.Key()] = true
				planner.tier1Targets[liveTarget.Key()] = true
				planner.planTier1LiveTarget(saved, liveTarget, seenCurrent)
				continue
			}
			// Saved Target did NOT come back in the live mux (e.g. without tmux-resurrect
			// or a window wasn't saved). Recreate it when CreateMissing is enabled.
			if !scopeFilter.matches(saved.Location, saved.WindowIndex) {
				continue
			}
			planner.planTier1MissingTarget(owner, saved, seenCurrent)
		}

		// --- Tier 2: Best-effort inference (scrollback + legacy Latest) ---
		if planner.includeInfer {
			planner.planTier2Inference(liveTargets, priorInstances, seenCurrent)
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

func (s *Service) verifyRestoreEntryBeforeExec(
	ctx context.Context,
	cfg config.Config,
	opts RestoreOptions,
	includeSubagents bool,
	entry RestoreEntry,
	harnessByName map[string]config.Harness,
	hostByName map[string]config.Host,
) (map[string]session.Session, string) {
	if entry.Host != "" {
		peerSessions, verified := s.ensureRemotePeerHostForRestore(ctx, cfg, hostByName, entry.Host, !opts.SkipRemoteRefresh)
		if !verified {
			return nil, "remote host unavailable; cannot verify subagent status"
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
			return nil, "remote session not found on host"
		}
		if remSess.Archived {
			return nil, "session is archived"
		}
		if remSess.Subagent != entry.Subagent || (remSess.Subagent && !includeSubagents) {
			return nil, "session classification changed before restore"
		}
		if rErr := remoteSessionResumeSupported(cfg, harnessByName, remSess); rErr != nil {
			return nil, rErr.Error()
		}
		return nil, ""
	}
	sessions := s.indexFn(cfg)
	allLocal := make(map[string]session.Session, len(sessions))
	sessionByKey := make(map[string]session.Session, len(sessions))
	for _, sess := range sessions {
		if sess.Host == "" && sess.LivePane == "" {
			k := session.Key(sess)
			allLocal[k] = sess
			if includeSubagents || !sess.Subagent {
				sessionByKey[k] = sess
			}
		}
	}
	curSess, ok := allLocal[entry.SessionID]
	if !ok || curSess.Subagent != entry.Subagent || (curSess.Subagent && !includeSubagents) {
		return nil, "session classification changed before restore"
	}
	if curSess.Archived {
		return nil, "session is archived"
	}
	if curSess.Dir != "" && !config.DirExists(curSess.Dir) {
		return nil, fmt.Sprintf("directory does not exist: %s", curSess.Dir)
	}
	if rErr := remoteSessionResumeSupported(cfg, harnessByName, curSess); rErr != nil {
		return nil, rErr.Error()
	}
	return sessionByKey, ""
}

func (s *Service) execRestoreEntryPlacement(m mux.Multiplexer, entry RestoreEntry, placement mux.AgentPlacement) error {
	switch entry.Action {
	case RestoreInPlace:
		pr, ok := m.(mux.PaneRestorer)
		if !ok {
			return errors.New("Client does not support in-place pane restore")
		}
		return pr.RestorePane(entry.Target.ToMux(), entry.PaneID, entry.PanePID, placement)
	case RestoreSplitTarget:
		if sr, ok := m.(mux.SplitRestorer); ok {
			unlock := s.lockSession(entry.SessionID)
			defer unlock()
			return sr.RestoreSplit(entry.Target.ToMux(), placement)
		}
		if mux.CanRestoreSplit(m, entry.Target.ToMux()) {
			unlock := s.lockSession(entry.SessionID)
			defer unlock()
			return mux.RestoreSplitWithAgentPlacer(m, entry.Target.ToMux(), placement)
		}
		return errors.New("Client does not support splitting live Locations for restore")
	case RestoreNewWindow:
		wr, ok := m.(mux.WindowRestorer)
		if !ok {
			return errors.New("Client does not support Location restoration")
		}
		dst := entry.SavedLocation.ToMux()
		if !dst.IsTarget() {
			dst = entry.Target.ToMux()
		}
		if dst.Window != "" {
			placement.Title = dst.Window
		}
		return wr.RestoreWindow(dst, placement, false)
	default:
		return fmt.Errorf("unsupported restore action %q", entry.Action)
	}
}

// Restore executes the restore plan, replacing matched idle shell panes in place
// and recreating any missing Targets when enabled.
func (s *Service) Restore(ctx context.Context, opts RestoreOptions) (RestoreResult, error) {
	if err := ctx.Err(); err != nil {
		return RestoreResult{}, err
	}
	caps, hasCaps := CapabilitiesFromContext(ctx)
	if hasCaps {
		if !caps.Has(ScopeSessionLifecycle) {
			return RestoreResult{}, fmt.Errorf("%w: restore requires %s scope", ErrForbidden, ScopeSessionLifecycle)
		}
		if !caps.Has(ScopeRemoteWrite) {
			if (opts.IncludeRemote != nil && *opts.IncludeRemote) || (strings.TrimSpace(opts.Host) != "" && !strings.EqualFold(strings.TrimSpace(opts.Host), "local")) {
				return RestoreResult{}, fmt.Errorf("%w: restoring remote sessions requires %s scope", ErrForbidden, ScopeRemoteWrite)
			}
		}
		if !caps.Has(ScopeLocationWrite) && opts.CreateMissing != nil && *opts.CreateMissing {
			return RestoreResult{}, fmt.Errorf("%w: creating missing Locations requires %s scope", ErrForbidden, ScopeLocationWrite)
		}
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
			return res, fmt.Errorf("%w: no Client available", ErrInvalidInput)
		}
	}
	includeSubagents := optBool(opts.IncludeSubagents, false)

	var inv *mux.Inventory
	scope := plan.scope
	memberScopes := plan.memberScopes
	if insp, ok := m.(mux.Inspector); ok {
		got, iErr := insp.Inventory()
		if iErr != nil {
			return res, iErr
		}
		if scope != "" && got.Scope != "" && got.Scope != scope {
			return res, fmt.Errorf("%w: Client scope changed from %q to %q", ErrInvalidInput, scope, got.Scope)
		}
		if plan.scopeSig != "" && got.ScopeSignature() != "" && got.ScopeSignature() != plan.scopeSig {
			return res, fmt.Errorf("%w: Client member scope changed before restore", ErrInvalidInput)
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

	recordOutcome := func(entry RestoreEntry, status, errMsg string) {
		switch status {
		case "restored":
			res.Restored++
		case "skipped":
			res.Skipped++
		case "error":
			res.Failed++
		}
		res.Outcomes = append(res.Outcomes, RestoreOutcome{Entry: entry, Status: status, Error: errMsg})
	}

	var entries []RestoreEntry
	for _, e := range plan.Restorable {
		if len(selectedSet) > 0 && !selectedSet[e.SessionID] || opts.Confirmed != nil && !matchesRestoreConfirmation(opts.Confirmed, e) {
			recordOutcome(e, "skipped", "")
			continue
		}
		entries = append(entries, e)
	}
	if hasCaps {
		for _, e := range entries {
			if (e.Host != "" || strings.Contains(e.SessionID, "/")) && !caps.Has(ScopeRemoteWrite) {
				return res, fmt.Errorf("%w: restoring remote session %s requires %s scope", ErrForbidden, e.SessionID, ScopeRemoteWrite)
			}
			if e.Action == RestoreNewWindow && !caps.Has(ScopeLocationWrite) {
				return res, fmt.Errorf("%w: creating missing Location for %s requires %s scope", ErrForbidden, e.SessionID, ScopeLocationWrite)
			}
		}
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
		harnessByName, hostByName := buildHarnessAndHostMaps(cfg)
		sessionByKey, errMsg := s.verifyRestoreEntryBeforeExec(ctx, cfg, opts, includeSubagents, entry, harnessByName, hostByName)
		if errMsg != "" {
			recordOutcome(entry, "error", errMsg)
			continue
		}
		cmd, dir, endpoint, buildErr := buildRestoreEntryCommand(ctx, cfg, harnessByName, hostByName, sessionByKey, entry)
		if buildErr != nil {
			recordOutcome(entry, "error", buildErr.Error())
			continue
		}

		placement := mux.AgentPlacement{
			Agent:    entry.SessionID,
			Dir:      dir,
			Title:    cmp.Or(entry.Title, entry.Target.Window),
			Command:  cmd,
			Harness:  entry.Harness,
			Endpoint: endpoint,
			Yolo:     entry.Yolo,
		}
		if entry.Host == "" && !strings.Contains(entry.SessionID, "/") && (entry.Harness == "codex" || mux.IsCodexHarnessName(entry.Harness, cfg.Harnesses)) {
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

		execErr := s.execRestoreEntryPlacement(m, entry, placement)
		if errors.Is(execErr, mux.ErrAlreadyLive) {
			recordOutcome(entry, "skipped", "already live")
			continue
		}
		if execErr != nil {
			recordOutcome(entry, "error", execErr.Error())
			continue
		}
		s.markRecentlyOpened(entry.SessionID)
		recordOutcome(entry, "restored", "")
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
	ctx context.Context,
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
		attachArgs := []string{"attach", remoteID}
		if entry.Yolo {
			attachArgs = append(attachArgs, "--yolo")
		}
		return peerAttachExecCommand(hc, attachArgs...)
	}
	sess, ok := sessionByKey[entry.SessionID]
	if !ok {
		return "", "", "", fmt.Errorf("%w: session %s", ErrNotFound, entry.SessionID)
	}
	hName := cmp.Or(sess.Harness, entry.Harness)
	h, ok := lookupHarnessByMap(cfg, harnessByName, hName)
	if !ok {
		return "", "", "", fmt.Errorf("%w: unknown harness %q", ErrInvalidInput, hName)
	}
	cmd, dir, err = buildResumeCommand(ctx, cfg, h, sess, "", entry.Yolo, "")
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
		return cmp.Or(
			b.maxSeen.Compare(a.maxSeen),
			cmp.Compare(b.startTime, a.startTime),
			strings.Compare(b.inst, a.inst),
		)
	})
	return cands[0].inst, cands[0].recs
}

func matchLiveTarget(saved mux.LocationRecord, liveTargets []mux.LocationRecord, used map[string]bool) (mux.LocationRecord, bool) {
	if strings.HasPrefix(saved.Instance, "rex:") {
		for _, lt := range liveTargets {
			if !used[lt.Key()] && lt.SessionID == saved.SessionID && lt.WindowID == saved.WindowID {
				return lt, true
			}
		}
		return mux.LocationRecord{}, false
	}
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
	native := strings.TrimPrefix(raw, "rex::")
	if strings.HasPrefix(native, "window:") {
		return "", native
	}
	if strings.HasPrefix(native, "session:") {
		if s, w, ok := strings.Cut(native, "/"); ok {
			return s, w
		}
		return native, ""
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

func nearestNonEmptyLine(lines []string, idx, step, maxSteps int) string {
	for n := 1; n <= maxSteps; n++ {
		pos := idx + n*step
		if pos < 0 || pos >= len(lines) {
			break
		}
		if t := strings.TrimSpace(lines[pos]); t != "" {
			return t
		}
	}
	return ""
}

func hasCodexChromeAt(lines []string, idx int) bool {
	if prev := nearestNonEmptyLine(lines, idx, -1, 3); prev != "" && isCodexRuleLine(prev) {
		return true
	}
	if next := nearestNonEmptyLine(lines, idx, 1, 2); next != "" && isCodexControlsLine(next) {
		return true
	}
	return false
}

func codexFooterPathMatchesCwd(seg, cwd string) bool {
	seg = strings.TrimSpace(seg)
	cwd = strings.TrimSpace(cwd)
	if seg == "" || cwd == "" {
		return false
	}
	home, homeErr := os.UserHomeDir()
	ellip := ""
	if strings.Contains(seg, "…") {
		ellip = "…"
	} else if strings.Contains(seg, "...") {
		ellip = "..."
	}
	if ellip == "" {
		expanded := seg
		if seg == "~" || strings.HasPrefix(seg, "~/") || strings.HasPrefix(seg, `~\`) {
			if homeErr != nil || home == "" {
				return false
			}
			expanded = home
			if len(seg) > 2 {
				expanded = filepath.Join(home, seg[2:])
			}
		}
		return sameCleanPath(filepath.Clean(expanded), cwd)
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
	homeSlash := ""
	if home != "" {
		homeSlash = filepath.ToSlash(filepath.Clean(home))
	}
	matchPrefix := func(cand string) bool {
		if before == "" {
			return true
		}
		if strings.HasPrefix(before, "~") {
			return homeSlash != "" && strings.HasPrefix(cand, strings.Replace(filepath.ToSlash(before), "~", homeSlash, 1))
		}
		return strings.HasPrefix(cand, filepath.ToSlash(before))
	}
	afterSlash := filepath.ToSlash(after)
	return slices.ContainsFunc(candidates, func(cand string) bool {
		return matchPrefix(cand) && (after == "" || strings.HasSuffix(cand, afterSlash))
	})
}

func isCodexPathSegment(seg string) bool {
	if !scrollbackCodexPathSegRe.MatchString(seg) || strings.ContainsAny(seg, ";|`") {
		return false
	}
	for _, bad := range [...]string{"$(", " && ", " $ ", " % ", " # ", " > "} {
		if strings.Contains(seg, bad) {
			return false
		}
	}
	for _, suf := range [...]string{" $", " %", " #"} {
		if strings.HasSuffix(seg, suf) {
			return false
		}
	}
	return true
}

func isCodexFooterSegment(seg string) bool {
	return scrollbackCodexModelSegRe.MatchString(seg) ||
		isCodexPathSegment(seg) ||
		scrollbackCodexCtxSegRe.MatchString(seg)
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

var scrollbackAgentNames = map[string]bool{
	"codex": true, "claude": true, "pi": true, "omp": true, "grok": true,
	"opencode": true, "agy": true, "antigravity": true, "ax": true,
}

func quotePosixTokens(tokens []string) string {
	quoted := make([]string, len(tokens))
	for i, tok := range tokens {
		quoted[i] = shell.QuotePosix(tok)
	}
	return strings.Join(quoted, " ")
}

func scrollbackResumeCommandIDs(cmdText, paneCwd string) ([]string, bool) {
	commands, safe, opaque, err := shell.ScrollbackResumeCommandsInFinalDir(cmdText, paneCwd)
	if err != nil {
		return nil, false
	}
	if opaque {
		return nil, true
	}
	if len(commands) == 0 {
		return nil, false
	}
	var ids []string
	addID := func(id string) bool {
		if id == "" || !scrollbackSessionIDRe.MatchString(id) {
			return false
		}
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
		return true
	}
	sawUnresolvedAgent := false
	for _, raw := range commands {
		if len(raw) == 0 {
			continue
		}
		bin := trimExeLower(raw[0])
		if bin == "ax" {
			if isNonLaunchingAXCommand(raw) {
				continue
			}
			if len(raw) >= 2 && raw[1] == "attach" {
				if safe && parseScrollbackAXAttachDetached(raw[2:]) {
					continue
				}
				sawUnresolvedAgent = true
				continue
			}
			id := ""
			if len(raw) >= 2 {
				sub := trimExeLower(raw[1])
				if sub != "ax" && scrollbackAgentNames[sub] {
					id = mux.SessionIDFromCmd(quotePosixTokens(raw[1:]), scrollbackAgentNames)
					if id == "" && !isOpaqueScrollbackAgentCommand(raw[1:]) {
						continue
					}
				}
			}
			if !addID(id) {
				sawUnresolvedAgent = true
			}
			continue
		}
		if addID(mux.SessionIDFromCmd(quotePosixTokens(raw), scrollbackAgentNames)) {
			continue
		}
		if isOpaqueScrollbackAgentCommand(raw) {
			sawUnresolvedAgent = true
		}
	}
	if sawUnresolvedAgent {
		return nil, true
	}
	if len(ids) == 0 {
		return nil, false
	}
	if len(ids) > 1 || !safe {
		return nil, true
	}
	return ids, false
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
	body := adopt.StripCodexFooterBadge(line)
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
			// Only a prompt or an explicit resume hint can attest a command.
			// Ordinary output must not trigger shell parsing or config discovery.
			cmdText, hasPrompt := stripScrollbackPromptPrefix(line)
			if cmdText != "" && (hasPrompt || isPrecededByResumeHint(lines, i)) {
				ids, ambiguous := scrollbackResumeCommandIDs(cmdText, effectiveCwd)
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
				if hasPrompt && effectiveCwd != "" && shell.ScrollbackLineMayMutateDir(cmdText) {
					effectiveCwd = ""
				}
			}
			if scrollbackCodexLineRe.MatchString(line) {
				var titles []string
				sawFooter := false
				for _, body := range adopt.StripCodexFooterBadgeCandidates(line) {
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

func matchUniqueCodexTitleCandidates(
	titles []string,
	cwd string,
	sessionByKey map[string]session.Session,
) (string, bool) {
	positiveIDs := map[string]bool{}
	conflictIDs := map[string]bool{}
	var matched string
	for id, s := range sessionByKey {
		if cmp.Or(s.Format, s.Harness) != "codex" || !sameCleanPath(s.Dir, cwd) {
			continue
		}
		for _, title := range titles {
			if title == "" {
				continue
			}
			if s.Title != "" && s.Title == title {
				positiveIDs[id], conflictIDs[id], matched = true, true, id
			}
			if s.Name != "" && s.Name == title {
				conflictIDs[id] = true
			}
			prefix, hasEllip := strings.CutSuffix(title, "…")
			if !hasEllip {
				prefix, hasEllip = strings.CutSuffix(title, "...")
			}
			if !hasEllip || prefix == "" {
				continue
			}
			nRunes := utf8.RuneCountInString(prefix)
			if s.Title != "" && strings.HasPrefix(s.Title, prefix) {
				conflictIDs[id] = true
				if nRunes >= 6 {
					positiveIDs[id], matched = true, id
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
	return "", len(conflictIDs) > 1
}

func flattenPriorRecords(byInstance map[string][]mux.LocationRecord) []mux.LocationRecord {
	var all []mux.LocationRecord
	for _, recs := range byInstance {
		all = append(all, recs...)
	}
	slices.SortFunc(all, func(a, b mux.LocationRecord) int {
		return cmp.Or(
			b.LastSeen.Compare(a.LastSeen),
			cmp.Compare(mux.ParseTmuxInstanceTime(b.Instance), mux.ParseTmuxInstanceTime(a.Instance)),
			strings.Compare(b.Key(), a.Key()),
		)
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

func remoteAttachMatchesArgv(argv, wantFields []string, hc config.Host, remoteID string) bool {
	if len(wantFields) == 0 || len(argv) <= len(wantFields) {
		return false
	}
	if trimExeLower(argv[0]) != trimExeLower(wantFields[0]) || !slices.Equal(argv[1:len(wantFields)], wantFields[1:]) {
		return false
	}
	return mux.RemoteAttachTailMatches(argv[len(wantFields):], hc, remoteID)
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
		execFields := mux.UnwrapEnvFields(fields)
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
			finalExec := mux.UnwrapEnvFields(final)
			if len(finalExec) > 0 && trimExeLower(finalExec[0]) == wantBin {
				if len(execFields) < len(fields) && epMatches {
					return remoteAttachMatchesArgv(final, fields, hc, remoteID) || remoteAttachMatchesArgv(final, execFields, hc, remoteID)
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
	return slices.ContainsFunc(confirmed, func(c RestoreConfirmation) bool {
		return strings.TrimSpace(c.SessionID) != "" && c.SessionID == e.SessionID &&
			c.Yolo == e.Yolo && c.Subagent == e.Subagent && c.Action == e.Action &&
			c.PriorInstance == e.PriorInstance && c.PaneID == e.PaneID && c.PaneIndex == e.PaneIndex &&
			c.RemoteEndpoint == e.RemoteEndpoint && (e.Host == "" || c.RemoteEndpoint != "") &&
			c.Target.ToMux() == e.Target.ToMux()
	})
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
