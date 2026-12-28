package service

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/messageindex"
	"github.com/agentswitch-org/ax/internal/models"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

const (
	maxAXQLPeerWarmConcurrency = 8
	axqlPeerWait               = 1500 * time.Millisecond
	axqlSnapCacheMaxEntries    = 8
	axqlSnapCacheMaxBytes      = 8 << 20
	axqlSnapCacheMaxSingle     = 4 << 20
)

// AXQLLocationKey returns the deterministic, opaque Location key used in AXQL
// Location rows, Session location_id references, and AXQLResponse.Keys.
// It never exposes raw multiplexer socket paths or NUL separators.
func AXQLLocationKey(host, rawLocationKey string) string {
	return axql.OpaqueLocationKey(host, rawLocationKey)
}

// AXQLLocationInstance returns an opaque deterministic Location instance
// identifier so SELECT * / SELECT instance FROM locations never leaks local
// multiplexer socket paths, filesystem paths, or control characters.
func AXQLLocationInstance(host, rawInstance string) string {
	return axql.OpaqueLocationInstance(host, rawInstance)
}

func axqlSessionLocationKey(sessionKey, opaqueLocationKey string) string {
	return axql.OpaqueSessionLocationKey(sessionKey, opaqueLocationKey)
}

func axqlLocationKind(lv *LocationView) string {
	if lv != nil && lv.SessionID != "" && lv.WindowID != "" {
		return axql.LocationKindConcrete
	}
	return axql.LocationKindParent
}

type axqlSourcePlan struct {
	sources          []string
	needSessions     bool
	needLocations    bool
	needHosts        bool
	needMessages     bool
	needSessionLocs  bool
	needSessionAct   bool
	needLocOccupancy bool
	needHostSummary  bool
	needTranscript   bool
}

func singleEntitySourcePlan(entity string) axqlSourcePlan {
	var p axqlSourcePlan
	if entity != "" {
		p.add(entity)
	}
	return p
}

func planAXQLSources(q *axql.Query) axqlSourcePlan {
	var p axqlSourcePlan
	if q == nil {
		return p
	}
	srcs := q.Sources()
	if len(srcs) == 0 {
		if ent := q.Entity(); ent != "" {
			srcs = []string{ent}
		}
	}
	for _, src := range srcs {
		p.add(src)
	}
	slices.Sort(p.sources)
	p.sources = slices.Compact(p.sources)
	if q.RequiresTranscript() {
		p.needTranscript = true
	}
	return p
}

func (p *axqlSourcePlan) add(entity string) {
	ent := strings.ToLower(strings.TrimSpace(entity))
	if ent == "" {
		return
	}
	p.sources = append(p.sources, ent)
	switch ent {
	case axql.EntitySessions:
		p.needSessions = true
	case axql.EntityLocations:
		p.needLocations = true
	case axql.EntityHosts:
		p.needHosts = true
	case axql.EntityMessages:
		p.needMessages = true
		p.needTranscript = true
	case axql.EntitySessionLocations:
		p.needSessionLocs = true
	case axql.EntitySessionActivity:
		p.needSessionAct = true
		p.needTranscript = true
	case axql.EntityLocationOccupancy:
		p.needLocOccupancy = true
	case axql.EntityHostSummary:
		p.needHostSummary = true
	}
}

func (p axqlSourcePlan) sourcesKey() string {
	return strings.Join(p.sources, ",")
}

func (p axqlSourcePlan) needHostData() bool {
	return p.needHosts || p.needHostSummary
}

func (p axqlSourcePlan) needSessionRecords() bool {
	return p.needSessions || p.needSessionLocs || p.needSessionAct || p.needHostSummary
}

func (p axqlSourcePlan) needLocationViews() bool {
	return p.needLocations || p.needLocOccupancy || p.needHostSummary
}

func (p axqlSourcePlan) needMuxProjection() bool {
	return p.needSessionRecords() || p.needLocationViews()
}

func (p axqlSourcePlan) needCatalog() bool {
	return p.needMuxProjection() || p.needMessages
}

// requiresLivePeerCatalog reports whether an explicitly selected offline peer
// must fail with ErrAXQLPeerUnavailable rather than returning an offline host row.
func (p axqlSourcePlan) requiresLivePeerCatalog() bool {
	return p.needSessions || p.needLocations || p.needSessionLocs || p.needLocOccupancy
}

type axqlCachedSnap struct {
	id             string
	entity         string
	queryHash      string // populated for bounded message and aggregate results
	scopeHash      string
	transcriptHost string
	withTranscript bool
	serviceRev     uint64
	axqlEpoch      uint64
	pinnedNow      time.Time
	expiresAt      time.Time
	snap           *axql.Snapshot // immutable, zero mutable refs (sessions/locations/hosts)
	columns        []axql.Column
	rows           []axql.ResultRow
	logicalTotal   int
	resultHash     string
	approxBytes    int
}

type axqlSnapshotCache struct {
	mu         sync.Mutex
	entries    map[string]*axqlCachedSnap
	order      []string
	totalBytes int
}

func (c *axqlSnapshotCache) has(id string) bool {
	if id == "" {
		return false
	}
	c.mu.Lock()
	_, ok := c.entries[id]
	c.mu.Unlock()
	return ok
}

func (c *axqlSnapshotCache) get(id, entity, scopeHash string, withTranscript bool, transcriptHost string, curRev, curEpoch uint64, pinnedNow, now time.Time) (*axql.Snapshot, bool) {
	if id == "" {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[id]
	if e == nil {
		return nil, false
	}
	if now.After(e.expiresAt) || e.serviceRev != curRev || e.axqlEpoch != curEpoch {
		c.removeLocked(id)
		return nil, false
	}
	if e.snap == nil || e.entity != entity || e.scopeHash != scopeHash ||
		e.withTranscript != withTranscript || e.transcriptHost != transcriptHost ||
		!e.pinnedNow.Equal(pinnedNow) {
		return nil, false
	}
	c.touchLocked(id)
	return e.snap, true
}

func (c *axqlSnapshotCache) getResult(id, entity, queryHash, scopeHash string, withTranscript bool, transcriptHost string, curRev, curEpoch uint64, pinnedNow, now time.Time) (*axqlCachedSnap, bool) {
	if id == "" {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[id]
	if e == nil {
		return nil, false
	}
	if now.After(e.expiresAt) || e.serviceRev != curRev || e.axqlEpoch != curEpoch {
		c.removeLocked(id)
		return nil, false
	}
	if e.snap != nil || e.entity != entity || e.queryHash != queryHash ||
		e.scopeHash != scopeHash || e.withTranscript != withTranscript || e.transcriptHost != transcriptHost ||
		!e.pinnedNow.Equal(pinnedNow) {
		return nil, false
	}
	c.touchLocked(id)
	return e, true
}

func (c *axqlSnapshotCache) put(entry *axqlCachedSnap, now time.Time) {
	if entry == nil || entry.id == "" || (entry.snap == nil && len(entry.columns) == 0) || entry.approxBytes > axqlSnapCacheMaxSingle {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]*axqlCachedSnap, axqlSnapCacheMaxEntries)
	}
	// Prune expired or superseded revision entries before inserting.
	for _, id := range slices.Clone(c.order) {
		if existing := c.entries[id]; existing != nil &&
			(now.After(existing.expiresAt) || existing.serviceRev != entry.serviceRev || existing.axqlEpoch != entry.axqlEpoch) {
			c.removeLocked(id)
		}
	}
	if _, exists := c.entries[entry.id]; exists {
		c.removeLocked(entry.id)
	}
	c.entries[entry.id] = entry
	c.order = append(c.order, entry.id)
	c.totalBytes += entry.approxBytes

	for len(c.order) > 0 && (len(c.entries) > axqlSnapCacheMaxEntries || c.totalBytes > axqlSnapCacheMaxBytes) {
		c.removeLocked(c.order[0])
	}
}

func (c *axqlSnapshotCache) removeLocked(id string) {
	e, ok := c.entries[id]
	if !ok {
		return
	}
	delete(c.entries, id)
	c.totalBytes -= e.approxBytes
	if c.totalBytes < 0 {
		c.totalBytes = 0
	}
	if idx := slices.Index(c.order, id); idx >= 0 {
		c.order = slices.Delete(c.order, idx, idx+1)
	}
}

func (c *axqlSnapshotCache) touchLocked(id string) {
	if idx := slices.Index(c.order, id); idx >= 0 && idx < len(c.order)-1 {
		c.order = append(slices.Delete(c.order, idx, idx+1), id)
	}
}

type axqlSessionRecord struct {
	sess         session.Session
	view         SessionView
	runtime      state.Runtime
	meta         view.RowMeta
	updatedAt    time.Time
	key          string // host-qualified picker key (id locally, host/id on peer)
	id           string // preserved exact Session ID
	status       string
	localHistory bool // originated on this host before any peer presentation qualification
	live         bool
	nativePane   bool
	preSave      bool
	ambiguous    bool
}

type axqlCapturedSnapshot struct {
	cfg         config.Config
	mux         mux.Multiplexer
	muxActive   bool
	inv         *mux.Inventory
	invErr      error
	serviceRev  uint64
	axqlEpoch   uint64
	scopeHash   string
	peerNodes   map[string]string
	hostRows    []axqlHost
	supervised  map[string]bool
	allSessions []session.Session
	locators    map[string]string
	sessions    []axqlSessionRecord
	locations   map[string]mux.LocationRecord // locked history snapshot for DELETE only
	axqlSnap    *axql.Snapshot
	messages    *axqlMessageSource // open for one Run only; never put in the cursor cache
	approxBytes int
}

func (s *Service) axqlPeerHosts(cfg config.Config, req AXQLRequest) []config.Host {
	if req.LocalOnly || s.localOnly {
		return nil
	}
	hosts := s.allPeerHosts(cfg)
	if req.Peer == "" {
		return hosts
	}
	for i, h := range hosts {
		if h.Name == req.Peer {
			return hosts[i : i+1]
		}
	}
	return nil
}

type axqlPeerData struct {
	nodes             map[string]string
	contacts          map[string]hostContact
	disconnected      map[string]bool
	available         bool
	sessions          []session.Session
	runtimes          map[string]state.Runtime
	locations         []LocationView
	verifiedLocations map[string][]string
}

// Unlike peerSnapshot, a scoped read must not evict unrelated hosts, start
// background polls, or include pending launches not observed in a report.
func (s *Service) axqlPeers(hosts []config.Host, nodeID string, needHosts, needCatalog bool) axqlPeerData {
	var data axqlPeerData
	if len(hosts) == 0 || s.peers == nil {
		return data
	}
	localID := axdir.LoadOrCreateNodeID(nodeID)
	if s.relay != nil {
		s.relay.mu.RLock()
		defer s.relay.mu.RUnlock()
	}
	s.peers.mu.Lock()
	defer s.peers.mu.Unlock()

	now := time.Now()
	ready := make(map[string]*peerSnapshot, len(hosts))
	for _, h := range hosts {
		if strings.EqualFold(h.Name, "local") {
			continue
		}
		e := s.peers.entries[h.Name]
		if e == nil {
			continue
		}
		if e.status != "online" || e.refreshing || !now.Before(e.nextRefresh) {
			if needHosts && !e.firstReport.IsZero() && axdir.ValidNodeID(e.nodeID) &&
				((e.ownerKind == "ssh" && e.ownerTarget == sshTargetKey(h)) ||
					(e.ownerKind == "relay" && h.Transport == relayTransportMarker)) {
				if data.disconnected == nil {
					data.disconnected = make(map[string]bool)
				}
				data.disconnected[h.Name] = true
			}
			continue
		}
		var rp *relayPeer
		if s.relay != nil {
			rp = s.relay.peers[h.Name]
		}
		if h.Transport == relayTransportMarker || (rp != nil && rp.pinned) {
			if rp == nil || e.ownerKind != "relay" || e.ownerConn != rp.conn {
				continue
			}
		} else if e.ownerKind != "ssh" || e.ownerTarget != sshTargetKey(h) {
			continue
		}
		ready[h.Name] = e
	}
	suppressed := ClassifyPeerNodeIDs(hosts, localID, func(name string) (string, bool) {
		if e := ready[name]; e != nil {
			return e.nodeID, true
		}
		return "", false
	})
	for _, h := range hosts {
		e := ready[h.Name]
		if e == nil {
			continue
		}
		if data.nodes == nil {
			data.nodes = make(map[string]string, len(ready))
		}
		data.nodes[h.Name] = e.nodeID
		if suppressed[h.Name] != "" {
			continue
		}
		data.available = true
		if needHosts {
			if data.contacts == nil {
				data.contacts = make(map[string]hostContact, len(ready))
			}
			data.contacts[h.Name] = hostContact{First: e.firstReport.UTC(), Last: e.lastFetched.UTC()}
		}
		if needCatalog {
			data.sessions = append(data.sessions, e.sessions...)
			if len(e.runtimes) > 0 {
				if data.runtimes == nil {
					data.runtimes = make(map[string]state.Runtime, len(e.runtimes))
				}
				maps.Copy(data.runtimes, e.runtimes)
			}
			data.locations = append(data.locations, e.locations...)
			if len(e.verifiedLocations) > 0 {
				if data.verifiedLocations == nil {
					data.verifiedLocations = make(map[string][]string, len(e.verifiedLocations))
				}
				maps.Copy(data.verifiedLocations, e.verifiedLocations)
			}
		}
	}
	return data
}

func transcriptScopeHash(cfg config.Config) string {
	return computeAXQLScopeHash(true, cfg, nil, nil) + ":" + messageindex.InventoryKey(cfg)
}

func (s *Service) axqlLocalScopeHashWithConfig(req AXQLRequest) (string, config.Config, error) {
	cfg, err := s.loadCfg()
	if err != nil {
		return "", config.Config{}, err
	}
	cfg.AXQL = clampAXQLConfig(cfg.AXQL, req.boundsOverride)
	return transcriptScopeHash(cfg), cfg, nil
}

func (s *Service) axqlCurrentScopeHashWithConfig(ctx context.Context, req AXQLRequest) (string, config.Config, error) {
	cfg, err := s.loadCfg()
	if err != nil {
		return "", config.Config{}, err
	}
	cfg.AXQL = clampAXQLConfig(cfg.AXQL, req.boundsOverride)
	if !s.localOnly && !req.LocalOnly {
		cfg.Hosts = hostreg.Merge(cfg.Hosts)
	}
	hosts := s.axqlPeerHosts(cfg, req)
	if s.peerCacheManaged {
		if err := s.warmAXQLPeers(ctx, hosts); err != nil {
			return "", config.Config{}, err
		}
	}
	data := s.axqlPeers(hosts, cfg.NodeID, false, false)
	return computeAXQLScopeHash(s.localOnly || req.LocalOnly, cfg, hosts, data.nodes), cfg, nil
}

func (s *Service) axqlCurrentScopeHash(ctx context.Context, req AXQLRequest) (string, error) {
	h, _, err := s.axqlCurrentScopeHashWithConfig(ctx, req)
	return h, err
}

// warmAXQLPeers synchronously warms unprimed or expired authorized SSH peers in
// parallel, bounded by ctx, peerFetchTimeout, and maxAXQLPeerWarmConcurrency.
// Already-warm peers, relay-owned peers, and peers inside failure backoff are
// never re-dialed; in-flight refreshes are coalesced cleanly via refreshDone.
func (s *Service) warmAXQLPeers(ctx context.Context, hosts []config.Host) error {
	if s.localOnly || len(hosts) == 0 || s.peers == nil {
		return nil
	}
	// One budget across all waves and in-flight waits. A peer timeout is
	// optional; cancellation of the actual query is not.
	warmCtx, cancel := context.WithTimeout(ctx, axqlPeerWait)
	defer cancel()
	s.waitAXQLPeers(warmCtx, hosts)
	return ctx.Err()
}

func (s *Service) waitAXQLPeers(ctx context.Context, hosts []config.Host) {
	type warmWork struct {
		host       config.Host
		entry      *peerSnapshot
		wantTarget string
		reqSeq     uint64
		startGen   uint64
	}

	for attempt := 0; attempt < 2; attempt++ {
		if ctx.Err() != nil {
			return
		}
		now := time.Now()
		var (
			work      []warmWork
			waitChans []chan struct{}
		)

		if s.relay != nil {
			s.relay.mu.RLock()
		}
		s.peers.mu.Lock()
		if s.peers.entries == nil {
			s.peers.entries = map[string]*peerSnapshot{}
		}
		for _, h := range hosts {
			var rp *relayPeer
			if s.relay != nil {
				rp = s.relay.peers[h.Name]
			}
			if h.Transport == relayTransportMarker || (rp != nil && rp.pinned) {
				continue
			}
			wantTarget := sshTargetKey(h)
			e, exists := s.peers.entries[h.Name]
			if !exists {
				e = &peerSnapshot{status: "checking", ownerKind: "ssh", ownerTarget: wantTarget}
				s.peers.entries[h.Name] = e
			} else if e.ownerKind != "ssh" || (e.ownerTarget != "" && e.ownerTarget != wantTarget) {
				if e.ownerKind != "" {
					e.ownerGen++
					e.nodeID, e.capability, e.nextRefresh = "", nil, time.Time{}
					e.firstReport, e.recordedAt = time.Time{}, time.Time{}
					e.sessions, e.runtimes, e.locations, e.inputTargets, e.verifiedLocations, e.pendingLaunches, e.launchAliases = nil, nil, nil, nil, nil, nil, nil
					e.finishRefreshLocked()
				}
				e.ownerKind, e.ownerConn, e.ownerTarget = "ssh", nil, wantTarget
			} else if e.ownerTarget == "" {
				e.ownerTarget = wantTarget
			}

			if e.refreshing && e.refreshDone != nil {
				waitChans = append(waitChans, e.refreshDone)
				continue
			}
			if (!s.peerCacheManaged || attempt > 0) && now.Before(e.nextRefresh) {
				continue
			}

			e.startRefreshLocked()
			e.fetchSeq++
			work = append(work, warmWork{
				host:       h,
				entry:      e,
				wantTarget: wantTarget,
				reqSeq:     e.fetchSeq,
				startGen:   e.ownerGen,
			})
		}
		s.peers.mu.Unlock()
		if s.relay != nil {
			s.relay.mu.RUnlock()
		}

		if len(work) == 0 && len(waitChans) == 0 {
			return
		}

		if len(work) > 0 {
			sem := make(chan struct{}, maxAXQLPeerWarmConcurrency)
			var wg sync.WaitGroup
			for _, w := range work {
				wg.Go(func() {
					select {
					case sem <- struct{}{}:
					case <-ctx.Done():
						s.releaseCanceledAXQLWarm(w.host.Name, w.entry, w.startGen, w.wantTarget)
						return
					}
					defer func() { <-sem }()

					fetchCtx, cancel := context.WithTimeout(ctx, peerFetchTimeout)
					rep, err, latestCfg, cfgErr, targetChanged := s.fetchSSHPeerReport(fetchCtx, w.host)
					cancel()
					done := time.Now()
					callerCanceled := ctx.Err() != nil

					var restartAsync, record bool
					if s.relay != nil {
						s.relay.mu.RLock()
					}
					s.peers.mu.Lock()
					e, ok := s.peers.entries[w.host.Name]
					_, configured := findConfiguredHost(latestCfg, w.host.Name)
					staleOwner := !ok || e != w.entry || e.ownerGen != w.startGen || (e.ownerTarget != "" && e.ownerTarget != w.wantTarget) || targetChanged || !configured || cfgErr != nil || s.relayOwnsHostLocked(latestCfg, cfgErr, w.host.Name)
					switch {
					case staleOwner:
						if ok && e == w.entry && e.ownerGen == w.startGen {
							e.nextRefresh = time.Time{}
							e.dirty = false
							e.finishRefreshLocked()
						}
					case callerCanceled:
						e.nextRefresh = time.Time{}
						// Do not poison peer failure backoff when the caller canceled ctx.
						e.dirty = false
						e.finishRefreshLocked()
					default:
						e.ensureSSHOwnerLocked(w.wantTarget, w.reqSeq)
						if w.reqSeq >= e.appliedSeq {
							e.appliedSeq = w.reqSeq
							applyPeerReportLocked(e, w.host.Name, rep, err, done)
							record = e.contactDue(done)
						}
						restartAsync = e.dirty
						e.dirty = false
						if restartAsync {
							e.startRefreshLocked()
						} else {
							e.finishRefreshLocked()
						}
					}
					s.peers.mu.Unlock()
					if s.relay != nil {
						s.relay.mu.RUnlock()
					}
					if record {
						s.recordSSHContact(latestCfg, w.host, rep, done)
					}
					if restartAsync {
						s.startPeerRefresh(w.host)
					}
				})
			}

			allDone := make(chan struct{})
			go func() {
				wg.Wait()
				close(allDone)
			}()
			select {
			case <-allDone:
			case <-ctx.Done():
				return
			}
		}

		for _, ch := range waitChans {
			select {
			case <-ch:
			case <-ctx.Done():
				return
			}
		}
		// Only retry once if we waited on another caller's refresh that may have
		// been canceled before populating nextRefresh.
		if len(waitChans) == 0 {
			break
		}
	}
}

func (s *Service) releaseCanceledAXQLWarm(host string, entry *peerSnapshot, startGen uint64, wantTarget string) {
	s.peers.mu.Lock()
	if e, ok := s.peers.entries[host]; ok && e == entry && e.ownerGen == startGen && (e.ownerTarget == "" || e.ownerTarget == wantTarget) {
		e.nextRefresh = time.Time{}
		e.dirty = false
		e.finishRefreshLocked()
	}
	s.peers.mu.Unlock()
}

func (s *Service) captureAXQLSnapshot(ctx context.Context, req AXQLRequest, entity string, pinnedNow time.Time, needRefs bool, confirm *axqlConfirmation) (*axqlCapturedSnapshot, error) {
	return s.captureAXQLSnapshotForPlan(ctx, req, singleEntitySourcePlan(entity), pinnedNow, needRefs, confirm, axqlCursorPayload{})
}

func (s *Service) captureAXQLSnapshotForPlan(ctx context.Context, req AXQLRequest, plan axqlSourcePlan, pinnedNow time.Time, needRefs bool, confirm *axqlConfirmation, cur axqlCursorPayload) (*axqlCapturedSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var serviceRev, axqlEpoch uint64
	if confirm == nil {
		serviceRev, axqlEpoch = s.snapshotRevision.Load(), readAXQLEpoch()
	}

	effectiveLocalOnly := s.localOnly || req.LocalOnly || plan.needTranscript
	hostAlias := ""
	if plan.needTranscript {
		hostAlias = strings.TrimSpace(req.transcriptHost)
	}

	var (
		cfg config.Config
		m   mux.Multiplexer
		err error
	)
	if plan.needMuxProjection() && (req.Peer == "" || plan.needTranscript) {
		cfg, m, err = s.configAndMux()
	} else {
		cfg, err = s.loadCfg()
		if err == nil && !effectiveLocalOnly {
			cfg.Hosts = hostreg.Merge(cfg.Hosts)
		}
	}
	if err != nil {
		return nil, err
	}
	cfg.AXQL = clampAXQLConfig(cfg.AXQL, req.boundsOverride)
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var peerHosts []config.Host
	if !effectiveLocalOnly {
		peerHosts = s.axqlPeerHosts(cfg, req)
		if req.Peer != "" && len(peerHosts) == 0 {
			return nil, newAXQLError(AXQLErrPeerUnavailable, ErrAXQLPeerUnavailable,
				"Selected peer is no longer configured. Choose Host: All to see history.", nil, []string{req.Peer}, nil)
		}
		if err := s.warmAXQLPeers(ctx, peerHosts); err != nil {
			return nil, err
		}
	}
	// Never hold local publication locks while waiting for a peer. Recheck
	// the ledger after warming, before observing local owners and revisions.
	if confirm != nil {
		if err := confirm.lock(ctx, s, cfg.AXQL.EffectiveMaxUpdateRows()); err != nil {
			return nil, err
		}
		pinnedNow = confirm.now
		serviceRev, axqlEpoch = s.snapshotRevision.Load(), readAXQLEpoch()
	}

	var peers axqlPeerData
	if !effectiveLocalOnly {
		peers = s.axqlPeers(peerHosts, cfg.NodeID, plan.needHostData(), plan.needCatalog())
		if req.Peer != "" && !peers.available && plan.requiresLivePeerCatalog() {
			return nil, newAXQLError(AXQLErrPeerUnavailable, ErrAXQLPeerUnavailable,
				"Selected peer unavailable. Choose Host: local to query this host.", nil, []string{req.Peer}, nil)
		}
	}

	var (
		hostRecords []axqlHost
		hostRows    []axql.Row
	)
	if plan.needHostData() {
		if hostAlias != "" {
			hostRecords = []axqlHost{{
				hostContact: hostContact{Name: hostDisplayName(hostAlias)},
				Key:         hostDigest("alias", hostAlias),
				Status:      "online",
				Configured:  true,
				RawAlias:    hostAlias,
			}}
		} else if req.OwnerHistory && cur.SnapID != "" {
			// A fresh CLI process observes a newer last_seen on every successful
			// fetch. Reuse the frozen rows only after rechecking the live scope.
			if computeAXQLScopeHash(effectiveLocalOnly, cfg, peerHosts, peers.nodes) != cur.ScopeHash ||
				axdir.ReadJSON(axqlStatePath("host-pages", cur.SnapID+".json"), &hostRecords) != nil {
				return nil, newAXQLError(AXQLErrStaleCursor, ErrAXQLStaleCursor, "host snapshot unavailable or changed; restart from page 1", nil, nil, nil)
			}
		} else {
			hostRecords, err = s.axqlHostRows(req, cfg, peerHosts, peers)
			if err != nil {
				return nil, err
			}
		}
		if plan.needHosts || plan.needHostSummary {
			hostRecords = filterUniqueByKey(hostRecords, func(i int) string { return hostRecords[i].Key })
		}
		if plan.needHosts {
			hostRows = make([]axql.Row, len(hostRecords))
			for i, r := range hostRecords {
				hostRows[i] = r.row()
			}
		}
	}

	var (
		supervised      map[string]bool
		catalog         = Catalog{cfg: cfg}
		inv             *mux.Inventory
		invErr          error
		sessRecords     []axqlSessionRecord
		sessRows        []axql.Row
		sessRefs        []any
		locRows         []axql.Row
		deleteHistory   map[string]mux.LocationRecord
		messages        *axqlMessageSource
		sessLocRows     []axql.Row
		sessActRows     []axql.Row
		locOccRows      []axql.Row
		hostSummaryRows []axql.Row
		history         []session.Session
	)

	if plan.needCatalog() {
		if plan.needMuxProjection() {
			if req.Peer == "" || plan.needTranscript {
				var index func(config.Config) []session.Session
				if s.customIndex {
					index = s.indexFn
				}
				census := sync.OnceValue(broker.Census)
				catalog = indexCatalogWithCensus(cfg, m, index, census)
				if needRefs {
					// The mux, display index and UPDATE veto share one bounded sweep,
					// even if the supplied index omits a live supervisor.
					runs := census()
					supervised = make(map[string]bool, len(runs))
					for i := range runs {
						if id := runs[i].ID; id != "" {
							supervised[id] = true
						}
					}
				}
				// A combined index is not an authorization source for remote rows.
				remote := func(row session.Session) bool { return row.Host != "" }
				if slices.ContainsFunc(catalog.Sessions, remote) {
					catalog.Sessions = slices.DeleteFunc(slices.Clone(catalog.Sessions), remote)
				}
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				catalog.discover(ctx, cfg, m, s.ompViewFn)
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			muxName := mux.BackendName(m, cfg)
			peerLocs := peers.locations
			if !effectiveLocalOnly {
				peerSessions := peers.sessions
				if !needRefs {
					// Enforce unique peer source identities centrally for AXQL
					// discovery before projection (zero-copy when conflict-free).
					// Keep UPDATE (needRefs=true) unfiltered so explicit write
					// checks reject conflicted/remote targets fail-closed.
					peerSessions = filterUniqueByKey(peerSessions, func(i int) string { return session.Key(peerSessions[i]) })
					peerLocs = filterUniqueLocations(peerLocs)
				}
				catalog.Sessions = append(catalog.Sessions, peerSessions...)
			}

			// A journal projection can mark a saved OMP Session observed-only for
			// live interaction. Read history from its authorized saved row, not the
			// terminal projection, just as FROM messages does.
			if plan.needTranscript {
				history = filterAuthorizedLocalTranscriptSessions(catalog.Sessions)
			}
			// Always exclude non-agent panes from Sessions; keep archived Sessions.
			projection := catalog.Project(cfg.HarnessNames(), peers.runtimes, false)
			views := newSnapshotProjection(&projection, muxName, peerLocs, nil)
			inv = views.inv
			invErr = projection.InventoryErr

			if plan.needSessionRecords() {
				sessRecords = views.axqlSessionRecords(models.Load())
			}

			var (
				locViews      []LocationView
				locHistory    map[string]mux.LocationRecord
				locSessCounts []int
				locLastSeen   []time.Time
			)
			if plan.needLocationViews() {
				// Reading a key to preview DELETE must not itself prune that
				// closed Location. Overlay live inventory without persisting it.
				if needRefs && (invErr != nil || inv == nil || inv.Scope == "" || !inv.Complete) {
					return nil, rejectAXQLDelete("", "complete local Client inventory required")
				}
				if inv == nil || inv.Scope == "" || invErr != nil {
					locViews, locHistory = views.locations()
				} else {
					locHistory, err = mux.EditLocationHistoryWithScopes(inv.Scope, inv.MemberScopes(), nil)
					if err != nil {
						if needRefs {
							return nil, rejectAXQLDelete("", "cannot read local Location history")
						}
						locHistory = inv.Windows
					} else {
						for key, live := range inv.Windows {
							if live.LastSeen.IsZero() {
								live.LastSeen = locHistory[key].LastSeen
							}
							locHistory[key] = live
						}
					}
					if needRefs {
						deleteHistory = locHistory
					}
					locViews = views.locationsFromRecords(locHistory)
				}
				liveCounts := views.countLiveAgentsByLocation(peers.verifiedLocations)
				locSessCounts = make([]int, len(locViews))
				for i := range locViews {
					locSessCounts[i] = locationSessionCount(&locViews[i], liveCounts)
				}
				if plan.needLocations && hostAlias == "" {
					locLastSeen = make([]time.Time, len(locViews))
					for i := range locViews {
						lv := &locViews[i]
						if lv.Remote {
							continue
						}
						ts := locHistory[lv.Key].LastSeen
						if ts.IsZero() && views.inv != nil {
							ts = views.inv.Windows[lv.Key].LastSeen
						}
						locLastSeen[i] = ts
					}
				}
			}

			// Explicit local->peer identity boundary for host-scoped peer
			// transcript queries: derive host-qualified Session and Location
			// identities once so every AXQL table agrees with gateway inventory.
			if hostAlias != "" {
				sessRecords, locViews, locSessCounts = qualifyLocalAXQLProjectionForPeer(hostAlias, sessRecords, locViews, locSessCounts)
			}

			// Central source identity uniqueness guard for AXQL discovery:
			// drop all occurrences of any conflicted key (never invent suffixes
			// or pick a winner). Skip during UPDATE (needRefs=true) so local
			// duplicate and remote safety checks fail closed explicitly.
			if !needRefs {
				sessRecords = uniqueAXQLSessionRecords(sessRecords)
				locViews, locSessCounts, locLastSeen = uniqueAXQLLocationViews(locViews, locSessCounts, locLastSeen)
			}

			if plan.needLocations {
				locRows = make([]axql.Row, len(locViews))
				for i := range locViews {
					var lastSeen time.Time
					if i < len(locLastSeen) {
						lastSeen = locLastSeen[i]
					}
					locRows[i] = locationToAXQLRow(&locViews[i], locSessCounts[i], lastSeen)
				}
			}
			if plan.needLocOccupancy {
				locOccRows = make([]axql.Row, len(locViews))
				for i := range locViews {
					locOccRows[i] = locationOccupancyToAXQLRow(&locViews[i], locSessCounts[i])
				}
			}

			if plan.needSessions {
				sessRows = make([]axql.Row, 0, len(sessRecords))
				if needRefs {
					sessRefs = make([]any, 0, len(sessRecords))
				}
				for i := range sessRecords {
					rec := &sessRecords[i]
					sessRows = append(sessRows, sessionRecordToAXQLRow(rec, peers.verifiedLocations, req.writeHost))
					if needRefs {
						sessRefs = append(sessRefs, rec)
					}
				}
			}

			if plan.needSessionLocs {
				sessLocRows = axqlSessionLocationRows(sessRecords, peers.verifiedLocations)
			}

			if plan.needHostSummary {
				hostSummaryRows = axqlHostSummaryRows(hostRecords, sessRecords, locViews)
			}
		} else {
			// Messages alone never need mux inventory or Location history.
			var rawSessions []session.Session
			if s.customIndex {
				rawSessions = session.VisibleRecords(s.indexFn(cfg), nil)
			} else {
				rawSessions = session.IndexSaved(cfg)
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			catalog.Sessions = rawSessions
			history = filterAuthorizedLocalTranscriptSessions(rawSessions)
		}
	}

	// Synchronize local stores before entering SQLite. Activity and every
	// messages cursor (including self-joins) then read one pinned WAL view.
	keepIndex := false
	if plan.needMessages || plan.needSessionAct {
		index, err := messageindex.OpenSnapshot(ctx, cfg, history)
		if err != nil {
			return nil, err
		}
		defer func() {
			if !keepIndex {
				index.Close()
			}
		}()
		if plan.needSessionAct {
			latestByID, err := collectLocalSessionLatest(ctx, index)
			if err != nil {
				return nil, err
			}
			sessActRows = axqlSessionActivityRows(sessRecords, latestByID)
		}
		if plan.needMessages {
			messages = newAXQLMessageSource(index, history, hostAlias)
		}
	}

	input := axql.SnapshotInput{
		Now:               pinnedNow.UTC(),
		Sessions:          sessRows,
		Locations:         locRows,
		Hosts:             hostRows,
		SessionLocations:  sessLocRows,
		SessionActivity:   sessActRows,
		LocationOccupancy: locOccRows,
		HostSummary:       hostSummaryRows,
		SessionRefs:       sessRefs,
	}
	if messages != nil {
		input.ScanMessages = messages.scan
	}
	axqlSnap, err := axql.NewSnapshot(input)
	if err != nil {
		return nil, wrapEngineAXQLError(err)
	}

	// Revalidate every previously verified peer that is still reachable.
	// A disconnect alone cannot change a local plan. Newly reachable rows
	// still go through full matching and eligibility checks below.
	if confirm != nil {
		previewNodes := confirm.record.PeerNodes
		for name, previous := range previewNodes {
			if current, online := peers.nodes[name]; online && current != previous {
				return nil, newAXQLError(AXQLErrStaleConfirm, ErrAXQLStaleConfirm, "peer identity changed; re-run preview", nil, nil, nil)
			}
		}
		peers.nodes = previewNodes
	}
	var scopeHash string
	if plan.needTranscript {
		scopeHash = transcriptScopeHash(cfg)
	} else {
		scopeHash = computeAXQLScopeHash(effectiveLocalOnly, cfg, peerHosts, peers.nodes)
	}

	approxBytes := estimateAXQLRowsBytes(sessRows) +
		estimateAXQLRowsBytes(locRows) +
		estimateAXQLRowsBytes(hostRows) +
		estimateAXQLRowsBytes(sessLocRows) +
		estimateAXQLRowsBytes(sessActRows) +
		estimateAXQLRowsBytes(locOccRows) +
		estimateAXQLRowsBytes(hostSummaryRows)

	keepIndex = messages != nil
	return &axqlCapturedSnapshot{
		cfg:         cfg,
		messages:    messages,
		mux:         m,
		muxActive:   m != nil && m.Active(),
		inv:         inv,
		invErr:      invErr,
		serviceRev:  serviceRev,
		axqlEpoch:   axqlEpoch,
		scopeHash:   scopeHash,
		peerNodes:   peers.nodes,
		hostRows:    hostRecords,
		supervised:  supervised,
		allSessions: catalog.Sessions,
		locators:    catalog.Locators,
		sessions:    sessRecords,
		locations:   deleteHistory,
		axqlSnap:    axqlSnap,
		approxBytes: approxBytes,
	}, nil
}

func (v *snapshotProjection) countLiveAgentsByLocation(peerVerifiedLocs map[string][]string) map[string]int {
	byLoc := make(map[string]map[string]struct{})
	add := func(locKey, sessKey string) {
		if locKey == "" || sessKey == "" {
			return
		}
		set := byLoc[locKey]
		if set == nil {
			set = make(map[string]struct{})
			byLoc[locKey] = set
		}
		set[sessKey] = struct{}{}
	}
	for i := range v.catalog.Sessions {
		sess := &v.catalog.Sessions[i]
		if sess.NonAgent || adopt.IsNonAgentID(sess.ID) || sess.ObservedOnly {
			continue
		}
		key := session.Key(*sess)
		if v.catalog.runtimes[key].State != state.Live {
			continue
		}
		sessKey := cmp.Or(v.catalog.Targets.PreSave[key], key)
		if sess.Host != "" {
			for _, lk := range peerVerifiedLocs[key] {
				add(lk, sessKey)
			}
			continue
		}
		for _, lk := range v.keys[key] {
			add(lk, sessKey)
		}
	}
	counts := make(map[string]int, len(byLoc))
	for lk, set := range byLoc {
		counts[lk] = len(set)
	}
	return counts
}

func (v *snapshotProjection) axqlSessionRecords(db models.DB) []axqlSessionRecord {
	c := v.catalog
	backend := c.backend()
	records := make([]axqlSessionRecord, 0, len(c.Sessions))
	for i := range c.Sessions {
		sess := &c.Sessions[i]
		if sess.NonAgent || adopt.IsNonAgentID(sess.ID) {
			continue
		}
		key := session.Key(*sess)
		rm := c.rowMeta(sess, key, backend)
		rt := rm.Runtime
		sv, ok := v.sessionView(sess, key, rt, db)
		if !ok {
			continue
		}
		preSave := c.Targets.PreSave[key] != ""
		nativePane := sess.LivePane != "" || adopt.IsNativeID(sess.ID) || preSave
		updatedAt := view.ActivityTime(*sess, rm)
		status := classifySessionState(sess.Archived, rt.State, rt.Activity, rt.Waiting)

		records = append(records, axqlSessionRecord{
			sess:         *sess,
			view:         sv,
			runtime:      rt,
			meta:         rm,
			updatedAt:    updatedAt,
			key:          sv.Key,
			id:           sv.ID,
			status:       status,
			localHistory: sess.Host == "",
			live:         rt.State == state.Live,
			nativePane:   nativePane,
			preSave:      preSave,
			ambiguous:    sess.AmbiguousHistory,
		})
	}

	// Flag any duplicate canonical keys or duplicate local IDs as ambiguous so
	// mutations fail closed on ambiguous identity.
	keyCounts := make(map[string]int, len(records))
	localIDCounts := make(map[string]int, len(records))
	for i := range records {
		keyCounts[records[i].key]++
		if records[i].sess.Host == "" {
			localIDCounts[records[i].id]++
		}
	}
	for i := range records {
		if keyCounts[records[i].key] > 1 || (records[i].sess.Host == "" && localIDCounts[records[i].id] > 1) {
			records[i].ambiguous = true
		}
	}

	slices.SortStableFunc(records, func(a, b axqlSessionRecord) int {
		return cmp.Or(compareSessionViews(&a.view, &b.view), strings.Compare(a.id, b.id))
	})
	return records
}

func locationSessionCount(lv *LocationView, liveCounts map[string]int) int {
	if lv.Live {
		return liveCounts[lv.Key]
	}
	seen := make(map[string]struct{}, len(lv.Agents))
	for _, aid := range lv.Agents {
		if aid == "" || adopt.IsNonAgentID(aid) {
			continue
		}
		seen[aid] = struct{}{}
	}
	return len(seen)
}

// qualifyLocalAXQLProjectionForPeer applies the explicit local->peer identity
// boundary once for host-scoped peer transcript queries so sessions,
// locations, session_locations, session_activity, location_occupancy, and
// host_summary emit the exact same host-qualified identities as gateway
// UnpackPeerLocation/unpackPeerReport.
func qualifyLocalAXQLProjectionForPeer(
	hostAlias string,
	sessRecords []axqlSessionRecord,
	locViews []LocationView,
	locSessCounts []int,
) ([]axqlSessionRecord, []LocationView, []int) {
	if hostAlias == "" {
		return sessRecords, locViews, locSessCounts
	}
	var keyMap map[string]string
	if len(locViews) > 0 {
		keyMap = make(map[string]string, len(locViews))
		qLocs := make([]LocationView, 0, len(locViews))
		qCounts := make([]int, 0, len(locViews))
		for i := range locViews {
			lv := locViews[i]
			if lv.Remote || lv.Host != "" || (lv.SessionID == "" && lv.Session == "") {
				continue
			}
			origKey := lv.Key
			peerML := peerLocationFromLocal(hostAlias, mux.Location{
				Instance:  lv.Instance,
				SessionID: lv.SessionID,
				Session:   lv.Session,
				WindowID:  lv.WindowID,
				Window:    lv.Window,
			})
			peerKey := peerML.Key()
			if origKey != "" {
				keyMap[origKey] = peerKey
			}
			lv.Host = hostAlias
			lv.Remote = true
			lv.Origin = false
			lv.Instance = peerML.Instance
			lv.SessionID = peerML.SessionID
			lv.Key = peerKey
			lv.AXQLKey = AXQLLocationKey(hostAlias, peerKey)
			lv.ParentKey = peerML.ParentKey()
			qLocs = append(qLocs, lv)
			if i < len(locSessCounts) {
				qCounts = append(qCounts, locSessCounts[i])
			} else {
				qCounts = append(qCounts, 0)
			}
		}
		locViews = qLocs
		locSessCounts = qCounts
	}

	qualifyLocKey := func(raw string) string {
		if raw == "" {
			return ""
		}
		if mapped, ok := keyMap[raw]; ok {
			return mapped
		}
		return peerLocationKeyFromLocal(hostAlias, raw)
	}

	if len(sessRecords) > 0 {
		qSess := make([]axqlSessionRecord, 0, len(sessRecords))
		for i := range sessRecords {
			rec := sessRecords[i]
			if rec.sess.Host != "" || axdir.ValidateSessionID(rec.id) != nil || localKey(rec.id) != nil {
				continue
			}
			rec.sess.Host = hostAlias
			rec.view.Host = hostAlias
			rec.key = hostAlias + "/" + rec.id
			rec.view.Key = rec.key
			rec.view.LocationKey = qualifyLocKey(rec.view.LocationKey)
			rec.view.PreferredLocationKey = qualifyLocKey(rec.view.PreferredLocationKey)
			if len(rec.view.LocationKeys) > 0 {
				qKeys := make([]string, len(rec.view.LocationKeys))
				for j, rawLK := range rec.view.LocationKeys {
					qKeys[j] = qualifyLocKey(rawLK)
				}
				rec.view.LocationKeys = qKeys
			}
			qSess = append(qSess, rec)
		}
		sessRecords = qSess
	}

	return sessRecords, locViews, locSessCounts
}

// uniqueDualKeyedMask detects empty or duplicated keys across n items in one
// pass (checking keyA and optionally keyB when non-nil). In the common
// conflict-free case it returns (nil, false) so callers return their input
// slices directly without allocating new output slices.
func uniqueDualKeyedMask(n int, keyA, keyB func(int) string, requireB bool) ([]bool, bool) {
	if n == 0 {
		return nil, false
	}
	firstA := make(map[string]int, n)
	var firstB map[string]int
	if keyB != nil {
		firstB = make(map[string]int, n)
	}
	var drop []bool
	mark := func(idx int) {
		if drop == nil {
			drop = make([]bool, n)
		}
		drop[idx] = true
	}
	for i := range n {
		a := keyA(i)
		if a == "" {
			mark(i)
		} else if prev, dup := firstA[a]; dup {
			mark(prev)
			mark(i)
		} else {
			firstA[a] = i
		}
		if keyB == nil {
			continue
		}
		b := keyB(i)
		if b == "" {
			if requireB {
				mark(i)
			}
		} else if prev, dup := firstB[b]; dup {
			mark(prev)
			mark(i)
		} else {
			firstB[b] = i
		}
	}
	return drop, drop != nil
}

func filterUniqueByKey[T any](items []T, keyFn func(int) string) []T {
	drop, hasConflict := uniqueDualKeyedMask(len(items), keyFn, nil, false)
	if !hasConflict {
		return items
	}
	out := make([]T, 0, len(items))
	for i := range items {
		if !drop[i] {
			out = append(out, items[i])
		}
	}
	return out
}

func filterUniqueLocations(locs []LocationView) []LocationView {
	drop, hasConflict := uniqueDualKeyedMask(
		len(locs),
		func(i int) string { return locs[i].Key },
		func(i int) string { return locs[i].AXQLKey },
		true,
	)
	if !hasConflict {
		return locs
	}
	out := make([]LocationView, 0, len(locs))
	for i := range locs {
		if !drop[i] {
			out = append(out, locs[i])
		}
	}
	return out
}

func uniqueAXQLSessionRecords(records []axqlSessionRecord) []axqlSessionRecord {
	drop, hasConflict := uniqueDualKeyedMask(
		len(records),
		func(i int) string { return records[i].key },
		func(i int) string {
			if records[i].sess.Host == "" {
				return records[i].id
			}
			return ""
		},
		false,
	)
	if !hasConflict {
		return records
	}
	out := make([]axqlSessionRecord, 0, len(records))
	for i := range records {
		if !drop[i] {
			out = append(out, records[i])
		}
	}
	return out
}

func uniqueAXQLLocationViews(locs []LocationView, counts []int, lastSeen []time.Time) ([]LocationView, []int, []time.Time) {
	drop, hasConflict := uniqueDualKeyedMask(
		len(locs),
		func(i int) string { return locs[i].Key },
		func(i int) string { return locs[i].AXQLKey },
		true,
	)
	if !hasConflict {
		return locs, counts, lastSeen
	}
	outLocs := make([]LocationView, 0, len(locs))
	var outCounts []int
	if len(counts) > 0 {
		outCounts = make([]int, 0, len(counts))
	}
	var outSeen []time.Time
	if len(lastSeen) > 0 {
		outSeen = make([]time.Time, 0, len(lastSeen))
	}
	for i := range locs {
		if drop[i] {
			continue
		}
		outLocs = append(outLocs, locs[i])
		if outCounts != nil {
			if i < len(counts) {
				outCounts = append(outCounts, counts[i])
			} else {
				outCounts = append(outCounts, 0)
			}
		}
		if outSeen != nil {
			if i < len(lastSeen) {
				outSeen = append(outSeen, lastSeen[i])
			} else {
				outSeen = append(outSeen, time.Time{})
			}
		}
	}
	return outLocs, outCounts, outSeen
}

// axqlVerifiedLocationKeys returns strictly verified host-qualified live
// concrete Location keys for rec (local adopt.LiveTargetKeys for local
// Sessions, or explicit peerVerifiedLocs for remote peer Sessions). Unverified
// display hints and observed-only rows return nil.
func axqlVerifiedLocationKeys(rec *axqlSessionRecord, peerVerifiedLocs map[string][]string) []string {
	if rec == nil || !rec.live || rec.view.ObservedOnly {
		return nil
	}
	if rec.localHistory {
		return rec.view.LocationKeys
	}
	return peerVerifiedLocs[rec.key]
}

// axqlVerifiedRepresentativeLocation selects the representative and preferred
// keys strictly inside verifiedKeys, respecting managed preference.
func axqlVerifiedRepresentativeLocation(rec *axqlSessionRecord, verifiedKeys []string) (repKey, prefKey string) {
	if len(verifiedKeys) == 0 {
		return "", ""
	}
	if rec.view.PreferredLocationKey != "" && slices.Contains(verifiedKeys, rec.view.PreferredLocationKey) {
		prefKey = rec.view.PreferredLocationKey
	}
	repKey = prefKey
	if repKey == "" && rec.view.LocationKey != "" && slices.Contains(verifiedKeys, rec.view.LocationKey) {
		repKey = rec.view.LocationKey
	}
	if repKey == "" {
		repKey = verifiedKeys[0]
	}
	return repKey, prefKey
}

func axqlSessionLocationRows(sessRecords []axqlSessionRecord, peerVerifiedLocs map[string][]string) []axql.Row {
	var rows []axql.Row
	seenKey := make(map[string]bool)
	for i := range sessRecords {
		rec := &sessRecords[i]
		locKeys := axqlVerifiedLocationKeys(rec, peerVerifiedLocs)
		if len(locKeys) == 0 {
			continue
		}
		repKey, prefKey := axqlVerifiedRepresentativeLocation(rec, locKeys)
		for _, rawLocKey := range locKeys {
			if rawLocKey == "" {
				continue
			}
			opaqueLocKey := AXQLLocationKey(rec.sess.Host, rawLocKey)
			if opaqueLocKey == "" {
				continue
			}
			rowKey := axqlSessionLocationKey(rec.key, opaqueLocKey)
			if seenKey[rowKey] {
				continue
			}
			seenKey[rowKey] = true
			row := axql.Row{
				axql.SessionLocationFieldID:             rowKey,
				axql.SessionLocationFieldSessionID:      rec.key,
				axql.SessionLocationFieldLocationID:     opaqueLocKey,
				axql.SessionLocationFieldPreferred:      prefKey != "" && rawLocKey == prefKey,
				axql.SessionLocationFieldRepresentative: repKey != "" && rawLocKey == repKey,
			}
			setOptString(row, axql.SessionLocationFieldHost, rec.sess.Host)
			rows = append(rows, row)
		}
	}
	slices.SortFunc(rows, func(a, b axql.Row) int {
		aSK, _ := a[axql.SessionLocationFieldSessionID].(string)
		bSK, _ := b[axql.SessionLocationFieldSessionID].(string)
		aLK, _ := a[axql.SessionLocationFieldLocationID].(string)
		bLK, _ := b[axql.SessionLocationFieldLocationID].(string)
		return cmp.Or(strings.Compare(aSK, bSK), strings.Compare(aLK, bLK))
	})
	return rows
}

func axqlSessionActivityRows(sessRecords []axqlSessionRecord, latestByID map[string]*axqlSessionLatest) []axql.Row {
	rows := make([]axql.Row, 0, len(sessRecords))
	for i := range sessRecords {
		rec := &sessRecords[i]
		row := make(axql.Row, 12)
		row[axql.SessionActivityFieldID] = rec.key
		setOptString(row, axql.SessionActivityFieldName, rec.sess.Name)
		setOptString(row, axql.SessionActivityFieldHost, rec.sess.Host)
		setOptString(row, axql.SessionActivityFieldHarness, rec.sess.Harness)
		if latest := latestByID[rec.id]; latest != nil && rec.localHistory && !rec.nativePane && !rec.preSave && !rec.ambiguous {
			applySessionActivityTranscriptFields(row, latest, rec.sess.Host)
		}
		rows = append(rows, row)
	}
	return rows
}

func axqlHostSummaryRows(hostRecords []axqlHost, sessRecords []axqlSessionRecord, locViews []LocationView) []axql.Row {
	type hostCounts struct {
		sessions     int64
		liveSessions int64
		locations    int64
	}
	countsByAlias := make(map[string]*hostCounts, len(hostRecords))
	getCounts := func(alias string) *hostCounts {
		c := countsByAlias[alias]
		if c == nil {
			c = &hostCounts{}
			countsByAlias[alias] = c
		}
		return c
	}
	for i := range sessRecords {
		rec := &sessRecords[i]
		c := getCounts(rec.sess.Host)
		c.sessions++
		if rec.live {
			c.liveSessions++
		}
	}
	for i := range locViews {
		lv := &locViews[i]
		getCounts(lv.Host).locations++
	}

	rows := make([]axql.Row, len(hostRecords))
	for i, h := range hostRecords {
		var c hostCounts
		// Attribute counts strictly by raw configured alias (or local) so
		// sanitized display names never merge distinct peers and offline or
		// historical host rows always report zero.
		if h.Status == "local" || (h.Configured && (h.Status == "online" || h.Status == "unverified")) {
			if got := countsByAlias[h.RawAlias]; got != nil {
				c = *got
			}
		}
		rows[i] = axql.Row{
			axql.HostSummaryFieldID:               h.Key,
			axql.HostSummaryFieldName:             h.Name,
			axql.HostSummaryFieldStatus:           h.Status,
			axql.HostSummaryFieldSessionCount:     c.sessions,
			axql.HostSummaryFieldLiveSessionCount: c.liveSessions,
			axql.HostSummaryFieldLocationCount:    c.locations,
		}
	}
	return rows
}

func setOptString(row axql.Row, field, val string) {
	if val != "" {
		row[field] = val
	}
}

func setOptTime(row axql.Row, field string, t time.Time) {
	if !t.IsZero() {
		row[field] = t.UTC()
	}
}

// A peer UPDATE evaluates SQL in the gateway namespace, but its source
// record remains local for authorization, conflict detection and apply.
func sessionRecordToAXQLRow(rec *axqlSessionRecord, peerVerifiedLocs map[string][]string, writeHost string) axql.Row {
	s := &rec.sess
	sv := &rec.view
	rt := &rec.runtime
	rm := &rec.meta

	row := make(axql.Row, 40)
	// Non-nullable fields.
	host := cmp.Or(writeHost, s.Host)
	row[axql.SessionFieldID] = axql.SessionReference(writeHost, rec.key)
	row[axql.SessionFieldStatus] = rec.status

	// Canonical identity and descriptive fields.
	setOptString(row, axql.SessionFieldHost, host)
	setOptString(row, axql.SessionFieldName, s.Name)
	setOptString(row, axql.SessionFieldTitle, s.Title)
	setOptString(row, axql.SessionFieldDescription, cmp.Or(s.Name, s.Title))

	// Runtime and lifecycle fields.
	setOptString(row, axql.SessionFieldState, rt.State)
	setOptString(row, axql.SessionFieldLifecycle, rm.Lifecycle)
	setOptString(row, axql.SessionFieldActivity, rt.Activity)
	setOptString(row, axql.SessionFieldDisplayPhase, rm.DisplayPhase)
	setOptString(row, axql.SessionFieldWaiting, rt.Waiting)

	// Harness / model / directory metadata.
	setOptString(row, axql.SessionFieldHarness, s.Harness)
	setOptString(row, axql.SessionFieldStore, s.Store)
	setOptString(row, axql.SessionFieldModel, s.Model)
	setOptString(row, axql.SessionFieldModelProvider, s.ModelProvider)
	setOptString(row, axql.SessionFieldEffort, s.Effort)
	setOptString(row, axql.SessionFieldDir, s.Dir)
	if s.Dir != "" {
		row[axql.SessionFieldDirExists] = sv.DirExists
	}
	setOptString(row, axql.SessionFieldGroup, s.Group)
	setOptString(row, axql.SessionFieldParentID, axql.SessionReference(host, s.Parent))
	row[axql.SessionFieldSubagent] = s.Subagent
	setOptString(row, axql.SessionFieldMode, s.Mode)
	setOptString(row, axql.SessionFieldProject, session.LabelValue(s.Labels, "project"))
	if len(s.Labels) > 0 {
		setOptString(row, axql.SessionFieldLabels, strings.Join(s.Labels, " "))
	}

	// Location ownership (opaque Location keys). Unverified display hints must
	// not be promoted into sessions.location_id; only verified attachments
	// (or explicit local journal-backed observed-only views) populate it.
	setOptString(row, axql.SessionFieldLocation, cmp.Or(rm.LocationPath, sv.LocationPath, sv.Locator))
	verifiedKeys := axqlVerifiedLocationKeys(rec, peerVerifiedLocs)
	repKey, prefKey := axqlVerifiedRepresentativeLocation(rec, verifiedKeys)
	locationID := func(raw string) string {
		if writeHost != "" {
			raw = peerLocationKeyFromLocal(writeHost, raw)
		}
		return AXQLLocationKey(host, raw)
	}
	if repKey != "" {
		row[axql.SessionFieldLocationID] = locationID(repKey)
	} else if rec.localHistory && sv.ObservedOnly && sv.LocationKey != "" {
		row[axql.SessionFieldLocationID] = locationID(sv.LocationKey)
	}
	if prefKey != "" {
		row[axql.SessionFieldPreferredLocationID] = locationID(prefKey)
	}
	setOptString(row, axql.SessionFieldMux, cmp.Or(sv.Mux, rm.Mux))

	// Booleans.
	row[axql.SessionFieldLive] = rec.live
	row[axql.SessionFieldArchived] = s.Archived
	row[axql.SessionFieldManaged] = sv.Managed
	setOptString(row, axql.SessionFieldManagedRunID, sv.ManagedRunID)
	row[axql.SessionFieldObservedOnly] = sv.ObservedOnly
	row[axql.SessionFieldNonAgent] = false
	row[axql.SessionFieldUnread] = sv.Unread
	row[axql.SessionFieldYolo] = sv.Yolo
	row[axql.SessionFieldDone] = sv.Done
	row[axql.SessionFieldFailed] = sv.Failed
	row[axql.SessionFieldDetached] = rm.Detached

	// Timestamps (nullable UTC; Updated matches picker view.ActivityTime).
	setOptTime(row, axql.SessionFieldUpdatedTimestamp, rec.updatedAt)
	setOptTime(row, axql.SessionFieldCreatedTimestamp, s.Created)
	setOptTime(row, axql.SessionFieldLastOpenedTimestamp, sv.LastOpened)
	if s.Archived {
		setOptTime(row, axql.SessionFieldArchivedTimestamp, s.ArchivedAt)
	}

	// Token & context metrics (nullable when unknown/incomplete).
	if !s.UsageIncomplete || s.InTok > 0 {
		row[axql.SessionFieldInTokens] = int64(s.InTok)
	}
	if !s.UsageIncomplete || s.OutTok > 0 {
		row[axql.SessionFieldOutTokens] = int64(s.OutTok)
	}
	if s.CtxTok > 0 || sv.HasCtx {
		row[axql.SessionFieldContextTokens] = int64(s.CtxTok)
	}
	if sv.CtxWindow > 0 {
		row[axql.SessionFieldContextWindow] = int64(sv.CtxWindow)
	}
	if sv.HasCtx {
		row[axql.SessionFieldContextPct] = int64(sv.CtxPct)
	}

	return row
}

// axqlLocationPaneCount returns the observed pane count when known (a live
// local mux observation or a positive count), and (0, false) for SQL NULL when
// unknown (closed history or remote peer reports that omit pane counts,
// including shell_only=true live peer Locations).
func axqlLocationPaneCount(lv *LocationView) (int64, bool) {
	if lv == nil {
		return 0, false
	}
	if (lv.Live && !lv.Remote) || lv.PaneCount > 0 {
		return int64(lv.PaneCount), true
	}
	return 0, false
}

func locationToAXQLRow(lv *LocationView, sessionCount int, lastSeen time.Time) axql.Row {
	row := make(axql.Row, 21)

	// Non-nullable opaque key; opaque instance prevents leaking socket paths.
	row[axql.LocationFieldID] = lv.AXQLKey
	if lv.SessionID != "" && lv.WindowID != "" {
		parentRawKey := mux.Location{Instance: lv.Instance, SessionID: lv.SessionID}.Key()
		setOptString(row, axql.LocationFieldParentLocationID, AXQLLocationKey(lv.Host, parentRawKey))
	}
	setOptString(row, axql.LocationFieldMux, lv.Mux)
	setOptString(row, axql.LocationFieldInstance, AXQLLocationInstance(lv.Host, lv.Instance))
	setOptString(row, axql.LocationFieldParentID, lv.SessionID)
	setOptString(row, axql.LocationFieldParent, lv.Session)
	setOptString(row, axql.LocationFieldWindowID, lv.WindowID)
	setOptString(row, axql.LocationFieldWindow, lv.Window)
	setOptString(row, axql.LocationFieldName, lv.DisplayName)
	setOptString(row, axql.LocationFieldPath, lv.DisplayPath)
	setOptString(row, axql.LocationFieldHost, lv.Host)

	row[axql.LocationFieldRemote] = lv.Remote
	row[axql.LocationFieldLive] = lv.Live
	row[axql.LocationFieldKind] = axqlLocationKind(lv)
	row[axql.LocationFieldOrigin] = lv.Origin
	row[axql.LocationFieldShellOnly] = lv.ShellOnly

	if paneCount, ok := axqlLocationPaneCount(lv); ok {
		row[axql.LocationFieldPaneCount] = paneCount
	}
	if lv.WindowIndex > 0 || (lv.Live && !lv.Remote && lv.WindowID != "") {
		row[axql.LocationFieldWindowIndex] = int64(lv.WindowIndex)
	}
	row[axql.LocationFieldSessionCount] = int64(sessionCount)
	if len(lv.Dirs) > 0 {
		setOptString(row, axql.LocationFieldDirs, strings.Join(lv.Dirs, " "))
	}
	setOptTime(row, axql.LocationFieldUpdatedTimestamp, lastSeen)
	return row
}

func locationOccupancyToAXQLRow(lv *LocationView, sessionCount int) axql.Row {
	row := axql.Row{
		axql.LocationOccupancyFieldID:           lv.AXQLKey,
		axql.LocationOccupancyFieldKind:         axqlLocationKind(lv),
		axql.LocationOccupancyFieldLive:         lv.Live,
		axql.LocationOccupancyFieldSessionCount: int64(sessionCount),
		axql.LocationOccupancyFieldShellOnly:    lv.ShellOnly,
	}
	if paneCount, ok := axqlLocationPaneCount(lv); ok {
		row[axql.LocationOccupancyFieldPaneCount] = paneCount
	}
	setOptString(row, axql.LocationOccupancyFieldHost, lv.Host)
	setOptString(row, axql.LocationOccupancyFieldMux, lv.Mux)
	setOptString(row, axql.LocationOccupancyFieldPath, lv.DisplayPath)
	return row
}

func estimateAXQLRowsBytes(rows []axql.Row) int {
	if len(rows) == 0 {
		return 0
	}
	total := 1024
	for _, row := range rows {
		total += 512
		for _, v := range row {
			if s, ok := v.(string); ok {
				total += len(s)
			}
		}
	}
	return total
}

func computeAXQLScopeHash(localOnly bool, cfg config.Config, hosts []config.Host, nodes map[string]string) string {
	h := sha256.New()
	h.Write([]byte("ax-axql-scope-v2\x00"))
	if localOnly {
		h.Write([]byte("local-only\x00"))
	} else {
		h.Write([]byte("federated\x00"))
	}
	writeHashStr(h, strings.TrimSpace(cfg.NodeID))
	writeHashStr(h, strings.TrimSpace(cfg.Mux))
	writeHashU64(h, uint64(cfg.AXQL.EffectiveMaxResultRows()))
	writeHashU64(h, uint64(cfg.AXQL.EffectiveMaxUpdateRows()))
	writeHashU64(h, uint64(cfg.AXQL.EffectiveMaxPlacementRows()))
	// The selected host list is private to this scan. Bind endpoints even
	// when offline, never poll times, Session counts or unrelated activity.
	slices.SortFunc(hosts, func(a, b config.Host) int { return strings.Compare(a.Name, b.Name) })
	for _, host := range hosts {
		writeHashStr(h, host.Name)
		writeHashStr(h, sshTargetKey(host))
		for _, peer := range cfg.Server.Peers {
			if peer.Name == host.Name {
				writeHashStr(h, peer.TokenEnv)
				writeHashStr(h, peer.Token)
			}
		}
		if node, ok := nodes[host.Name]; ok {
			h.Write([]byte{1})
			writeHashStr(h, node)
		} else {
			h.Write([]byte{0})
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// hashAXQLResultRows binds cross-process paging cursors strictly to the
// query-visible columns, row values, aligned keys, and service/AXQL revisions,
// preventing unrelated live session churn from falsely invalidating cursors.
func hashAXQLResultRows(entity string, aggregated bool, serviceRev, axqlEpoch uint64, cols []axql.Column, rows []axql.ResultRow) string {
	h := sha256.New()
	h.Write([]byte("ax-axql-result-v2\x00"))
	writeHashStr(h, entity)
	if aggregated {
		h.Write([]byte{1})
	} else {
		h.Write([]byte{0})
	}
	writeHashU64(h, serviceRev)
	writeHashU64(h, axqlEpoch)
	writeHashU64(h, uint64(len(cols)))
	for _, c := range cols {
		writeHashStr(h, c.Name)
		writeHashStr(h, string(c.Type))
	}
	writeHashU64(h, uint64(len(rows)))
	for _, r := range rows {
		writeHashStr(h, r.SourceKey)
		if r.SessionKey != "" {
			h.Write([]byte{'K'})
			writeHashStr(h, r.SessionKey)
		}
		writeHashU64(h, uint64(len(r.Values)))
		for _, v := range r.Values {
			if v == nil {
				h.Write([]byte{0})
				continue
			}
			switch x := v.(type) {
			case string:
				h.Write([]byte{'S'})
				writeHashStr(h, x)
			case bool:
				if x {
					h.Write([]byte{'T'})
				} else {
					h.Write([]byte{'F'})
				}
			case int64:
				h.Write([]byte{'I'})
				writeHashU64(h, uint64(x))
			case time.Time:
				h.Write([]byte{'D'})
				writeHashU64(h, uint64(x.UTC().UnixNano()))
			case time.Duration:
				h.Write([]byte{'R'})
				writeHashU64(h, uint64(x))
			case float64:
				if x == 0 {
					x = 0
				}
				h.Write([]byte{'N'})
				writeHashU64(h, math.Float64bits(x))
			default:
				h.Write([]byte{'?'})
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func writeHashStr(h interface{ Write([]byte) (int, error) }, s string) {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(len(s)))
	_, _ = h.Write(buf[:])
	_, _ = h.Write([]byte(s))
}

func writeHashU64(h interface{ Write([]byte) (int, error) }, v uint64) {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], v)
	_, _ = h.Write(buf[:])
}
