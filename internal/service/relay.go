package service

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/build"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/convert"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
)

const (
	relayTransportMarker = "\x00relay"
	maxDynamicRelayPeers = 32
)

type relayPeer struct {
	name        string
	nodeID      string
	pinned      bool
	connectedAt time.Time
	conn        *peerlink.Conn
	cap         wire.Capability
	history     atomic.Pointer[peerlink.TurnsBasis]
}

type ConnectionInfo struct {
	Name         string    `json:"name"`
	Kind         string    `json:"kind"`
	Source       string    `json:"source"`
	Status       string    `json:"status"`
	NodeID       string    `json:"node_id,omitempty"`
	OS           string    `json:"os,omitempty"`
	AxVersion    string    `json:"ax_version,omitempty"`
	Mux          string    `json:"mux,omitempty"`
	Harnesses    []string  `json:"harnesses,omitempty"`
	Sessions     int       `json:"sessions"`
	LiveSessions int       `json:"live_sessions"`
	Locations    int       `json:"locations"`
	LastSeen     time.Time `json:"last_seen,omitzero"`
	ConnectedAt  time.Time `json:"connected_at,omitzero"`
}

type relayHub struct {
	mu    sync.RWMutex
	peers map[string]*relayPeer
}

func newRelayHub() *relayHub {
	return &relayHub{peers: map[string]*relayPeer{}}
}

func (h *relayHub) get(name string) *relayPeer {
	if h == nil || name == "" {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.peers[name]
}

func (h *relayHub) snapshot() map[string]*relayPeer {
	if h == nil {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	if len(h.peers) == 0 {
		return nil
	}
	out := make(map[string]*relayPeer, len(h.peers))
	for k, v := range h.peers {
		out[k] = v
	}
	return out
}

func (h *relayHub) names() []string {
	if h == nil {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]string, 0, len(h.peers))
	for name := range h.peers {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func (s *Service) LocalNodeID() string {
	cfg, _, err := s.configAndMux()
	if err != nil {
		return axdir.LoadOrCreateNodeID("")
	}
	return axdir.LoadOrCreateNodeID(cfg.NodeID)
}

func (s *Service) PrepareRelayPeer(name, nodeID string, pinned bool) error {
	name = strings.TrimSpace(name)
	nodeID = strings.TrimSpace(nodeID)
	if !peerlink.ValidPeerName(name) || nodeID == "" {
		return fmt.Errorf("%w: invalid relay peer identity", ErrInvalidInput)
	}
	cfg, _, err := s.configAndMux()
	if err != nil {
		return err
	}
	localNodeID := strings.TrimSpace(axdir.LoadOrCreateNodeID(cfg.NodeID))
	if localNodeID == "" {
		return fmt.Errorf("%w: local node identity unavailable", ErrInvalidInput)
	}
	if nodeID == localNodeID {
		return fmt.Errorf("%w: peer cannot connect to itself", ErrInvalidInput)
	}
	if !pinned {
		for _, h := range cfg.Hosts {
			if strings.EqualFold(strings.TrimSpace(h.Name), name) {
				return fmt.Errorf("%w: shared peer token cannot claim configured host %q", ErrInvalidInput, name)
			}
		}
		for _, p := range cfg.Server.Peers {
			if strings.EqualFold(strings.TrimSpace(p.Name), name) {
				return fmt.Errorf("%w: shared peer token cannot claim named peer %q", ErrInvalidInput, name)
			}
		}
		if s.relay != nil {
			s.relay.mu.RLock()
			dynCount := 0
			existingPeer := s.relay.peers[name]
			if existingPeer != nil {
				s.relay.mu.RUnlock()
				return fmt.Errorf("%w: peer alias %q is already active", ErrInvalidInput, name)
			}
			for _, existing := range s.relay.peers {
				if existing != nil && !existing.pinned {
					dynCount++
				}
			}
			s.relay.mu.RUnlock()
			if existingPeer == nil && dynCount >= maxDynamicRelayPeers {
				return fmt.Errorf("%w: dynamic peer limit reached", ErrInvalidInput)
			}
		}
	}
	return nil
}

func (s *Service) ActivateRelayPeer(name, nodeID string, pinned bool, conn *peerlink.Conn, cap wire.Capability) (func(), error) {
	name = strings.TrimSpace(name)
	nodeID = strings.TrimSpace(nodeID)
	if conn == nil {
		return nil, fmt.Errorf("%w: invalid relay peer connection", ErrInvalidInput)
	}
	if err := s.PrepareRelayPeer(name, nodeID, pinned); err != nil {
		return nil, err
	}
	if s.relay == nil {
		s.relay = newRelayHub()
	}

	now := time.Now().UTC()
	rp := &relayPeer{
		name:        name,
		nodeID:      nodeID,
		pinned:      pinned,
		connectedAt: now,
		conn:        conn,
		cap:         cap,
	}

	s.relay.mu.Lock()
	if s.relay.peers == nil {
		s.relay.peers = map[string]*relayPeer{}
	}
	prev := s.relay.peers[name]
	if !pinned {
		if prev != nil {
			s.relay.mu.Unlock()
			return nil, fmt.Errorf("%w: peer alias %q is already active", ErrInvalidInput, name)
		}
		dynCount := 0
		for _, existing := range s.relay.peers {
			if existing != nil && !existing.pinned {
				dynCount++
			}
		}
		if prev == nil && dynCount >= maxDynamicRelayPeers {
			s.relay.mu.Unlock()
			return nil, fmt.Errorf("%w: dynamic peer limit reached", ErrInvalidInput)
		}
	}
	s.relay.peers[name] = rp
	s.peers.mu.Lock()
	if s.peers.entries == nil {
		s.peers.entries = map[string]*peerSnapshot{}
	}
	e, ok := s.peers.entries[name]
	if !ok {
		e = &peerSnapshot{}
		s.peers.entries[name] = e
	}
	e.ownerKind = "relay"
	e.ownerConn = conn
	e.ownerTarget = ""
	e.ownerGen++
	e.fetchSeq = 0
	e.appliedSeq = 0
	e.nodeID = nodeID
	cp := cap
	e.capability = &cp
	e.sessions = nil
	e.runtimes = nil
	e.locations = nil
	e.pendingLaunches = nil
	e.launchAliases = nil
	e.status = "online"
	e.failCount = 0
	e.lastFetched = now
	s.peers.mu.Unlock()
	s.relay.mu.Unlock()

	if prev != nil && prev.conn != conn {
		_ = prev.conn.Close()
	}

	s.NotifyRefresh()

	unregister := func() {
		removed := false
		s.relay.mu.Lock()
		if s.relay.peers[name] == rp {
			delete(s.relay.peers, name)
			removed = true
			s.peers.mu.Lock()
			if e := s.peers.entries[name]; e != nil && e.ownerConn == conn {
				if pinned {
					e.status = "offline"
					e.ownerConn = nil
					e.sessions = nil
					e.runtimes = nil
					e.locations = nil
					e.pendingLaunches = nil
					e.launchAliases = nil
				} else {
					delete(s.peers.entries, name)
				}
			}
			s.peers.mu.Unlock()
		}
		s.relay.mu.Unlock()
		if removed {
			s.NotifyRefresh()
		}
	}
	return unregister, nil
}

func (s *Service) ApplyRelayReport(name string, conn *peerlink.Conn, rep wire.Report) {
	if s.peers == nil || s.relay == nil || name == "" || conn == nil {
		return
	}
	cfg, _, cfgErr := s.configAndMux()
	now := time.Now()
	s.relay.mu.RLock()
	rp := s.relay.peers[name]
	if rp == nil || rp.conn != conn {
		s.relay.mu.RUnlock()
		return
	}
	if cfgErr == nil && !rp.pinned {
		if _, isSSH := findConfiguredHost(cfg, name); isSSH {
			s.relay.mu.RUnlock()
			return
		}
	}
	if repNode := strings.TrimSpace(rep.NodeID); repNode != "" && rp.nodeID != "" && repNode != rp.nodeID {
		s.relay.mu.RUnlock()
		return
	}
	rep.NodeID = rp.nodeID
	s.peers.mu.Lock()
	if s.peers.entries == nil {
		s.peers.entries = map[string]*peerSnapshot{}
	}
	e, ok := s.peers.entries[name]
	if !ok {
		e = &peerSnapshot{ownerKind: "relay", ownerConn: conn}
		s.peers.entries[name] = e
	} else if e.ownerKind != "relay" || e.ownerConn != conn {
		e.ownerKind = "relay"
		e.ownerConn = conn
		e.ownerTarget = ""
		e.ownerGen++
		e.fetchSeq = 0
		e.appliedSeq = 0
		e.pendingLaunches = nil
		e.launchAliases = nil
	}
	applyPeerReportLocked(e, name, rep, nil, now)
	s.peers.mu.Unlock()
	s.relay.mu.RUnlock()
	s.NotifyRefresh()
}

func (s *Service) isConfiguredRelayPeer(cfg config.Config, name string) bool {
	for _, p := range cfg.Server.Peers {
		if strings.TrimSpace(p.Name) == name {
			return true
		}
	}
	return false
}

func (s *Service) isRelayHost(cfg config.Config, name string) bool {
	if s.localOnly {
		return false
	}
	_, isSSH := findConfiguredHost(cfg, name)
	if rp := s.relay.get(name); rp != nil {
		if !isSSH || rp.pinned {
			return true
		}
		return false
	}
	if s.isConfiguredRelayPeer(cfg, name) && !isSSH {
		return true
	}
	return false
}

func (s *Service) hasPeerHost(cfg config.Config, name string) bool {
	if s.localOnly {
		return false
	}
	if _, ok := findConfiguredHost(cfg, name); ok {
		return true
	}
	return s.isRelayHost(cfg, name)
}

func (s *Service) allPeerHosts(cfg config.Config) []config.Host {
	if s.localOnly {
		return nil
	}
	hosts := slices.Clone(cfg.Hosts)
	seen := make(map[string]bool, len(hosts))
	for _, h := range hosts {
		seen[h.Name] = true
	}
	for _, p := range cfg.Server.Peers {
		name := strings.TrimSpace(p.Name)
		if name != "" && !seen[name] {
			seen[name] = true
			hosts = append(hosts, config.Host{Name: name, Transport: relayTransportMarker})
		}
	}
	for _, name := range s.relay.names() {
		if name != "" && !seen[name] {
			seen[name] = true
			hosts = append(hosts, config.Host{Name: name, Transport: relayTransportMarker})
		}
	}
	return hosts
}

func (s *Service) configuredHostNamesWithRelay(cfg config.Config) []string {
	hosts := s.allPeerHosts(cfg)
	out := make([]string, 0, len(hosts)+1)
	out = append(out, "local")
	for _, h := range hosts {
		name := strings.TrimSpace(h.Name)
		if name != "" && !strings.EqualFold(name, "local") && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

func (s *Service) visibleHostNamesWithRelay(cfg config.Config, peerStatus map[string]string) []string {
	all := s.configuredHostNamesWithRelay(cfg)
	out := make([]string, 0, len(all))
	for _, name := range all {
		if name != "local" {
			st := peerStatus[name]
			if st == "self" || st == "duplicate" {
				continue
			}
		}
		out = append(out, name)
	}
	return out
}

func (s *Service) requireRelayConn(host string) (*relayPeer, error) {
	rp := s.relay.get(host)
	if rp == nil {
		return nil, fmt.Errorf("host %s is offline", host)
	}
	return rp, nil
}

func mapRelayErr(action, host string, err error) error {
	if err == nil {
		return nil
	}
	var re *peerlink.RPCError
	if errors.As(err, &re) {
		switch re.Code {
		case peerlink.ErrCodeNotFound:
			return fmt.Errorf("%w: %s", ErrNotFound, re.Message)
		case peerlink.ErrCodeInvalidInput:
			return fmt.Errorf("%w: %s", ErrInvalidInput, re.Message)
		case peerlink.ErrCodeAmbiguous:
			return fmt.Errorf("%w: %s", ErrAmbiguousID, re.Message)
		case peerlink.ErrCodeThreadUnverified:
			return mux.ErrThreadUnverified
		case peerlink.ErrCodeDeliveryUnknown:
			return live.ErrCodexDeliveryUnknown
		case peerlink.ErrCodeTextStaged:
			return mux.ErrTextStaged
		case peerlink.ErrCodeSessionInUse:
			return mux.ErrSessionInUse
		case peerlink.ErrCodeNoMux:
			return fmt.Errorf("%w: %s", ErrNoMux, re.Message)
		default:
			return fmt.Errorf("%s on %s: %s", action, host, re.Message)
		}
	}
	if errors.Is(err, peerlink.ErrClosed) {
		return fmt.Errorf("%s on %s: host disconnected", action, host)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s on %s: connection timed out", action, host)
	}
	return fmt.Errorf("%s on %s: %w", action, host, err)
}

func ClassifyServiceErr(err error) (string, string) {
	if err == nil {
		return "", ""
	}
	switch {
	case errors.Is(err, live.ErrCodexDeliveryUnknown):
		return peerlink.ErrCodeDeliveryUnknown, err.Error()
	case errors.Is(err, mux.ErrTextStaged):
		return peerlink.ErrCodeTextStaged, err.Error()
	case errors.Is(err, mux.ErrThreadUnverified):
		return peerlink.ErrCodeThreadUnverified, err.Error()
	case errors.Is(err, mux.ErrSessionInUse):
		return peerlink.ErrCodeSessionInUse, err.Error()
	case errors.Is(err, ErrNotFound):
		return peerlink.ErrCodeNotFound, err.Error()
	case errors.Is(err, ErrInvalidInput):
		return peerlink.ErrCodeInvalidInput, err.Error()
	case errors.Is(err, ErrAmbiguousID):
		return peerlink.ErrCodeAmbiguous, err.Error()
	case errors.Is(err, ErrNoMux):
		return peerlink.ErrCodeNoMux, err.Error()
	default:
		return peerlink.ErrCodeInternal, err.Error()
	}
}

func toPeerLinkLocation(loc *TargetLocation, stripHost string) *peerlink.TargetLocation {
	if loc == nil {
		return nil
	}
	inst := strings.TrimSpace(loc.Instance)
	if stripHost != "" && strings.HasPrefix(inst, stripHost+"::") {
		inst = strings.TrimPrefix(inst, stripHost+"::")
	}
	return &peerlink.TargetLocation{
		Instance:    inst,
		SessionID:   strings.TrimSpace(loc.SessionID),
		Session:     strings.TrimSpace(loc.Session),
		WindowID:    strings.TrimSpace(loc.WindowID),
		Window:      strings.TrimSpace(loc.Window),
		DisplayPath: strings.TrimSpace(loc.DisplayPath),
	}
}

func fromPeerLinkLocation(loc *peerlink.TargetLocation, host string) *TargetLocation {
	if loc == nil {
		return nil
	}
	inst := strings.TrimSpace(loc.Instance)
	if host != "" && !strings.HasPrefix(inst, host+"::") {
		inst = host + "::" + cmp.Or(inst, "tmux")
	}
	return &TargetLocation{
		Instance:    inst,
		SessionID:   loc.SessionID,
		Session:     loc.Session,
		WindowID:    loc.WindowID,
		Window:      loc.Window,
		DisplayPath: loc.DisplayPath,
	}
}

func (s *Service) requireExpectedRelayConn(host string, expected *peerlink.Conn) (*relayPeer, error) {
	if expected == nil {
		return nil, fmt.Errorf("%w: host %s is offline", ErrNotFound, host)
	}
	rp, err := s.requireRelayConn(host)
	if err != nil {
		return nil, err
	}
	if rp.conn != expected {
		return nil, fmt.Errorf("%w: peer connection changed for %s", ErrNotFound, host)
	}
	return rp, nil
}

func (s *Service) relayRefreshNow(ctx context.Context, host string, expectedConn *peerlink.Conn) bool {
	_, ok := s.refreshRelayReport(ctx, host, expectedConn)
	return ok
}

func (s *Service) refreshRelayReport(ctx context.Context, host string, expectedConn *peerlink.Conn) (wire.Report, bool) {
	var (
		rp  *relayPeer
		err error
	)
	if expectedConn != nil {
		rp, err = s.requireExpectedRelayConn(host, expectedConn)
		if err != nil {
			return wire.Report{}, false
		}
	} else {
		rp = s.relay.get(host)
		if rp == nil {
			return wire.Report{}, false
		}
	}
	rctx, cancel := context.WithTimeout(ctx, peerFetchTimeout)
	defer cancel()
	var rep wire.Report
	if err := rp.conn.Call(rctx, peerlink.MethodReport, nil, &rep); err != nil {
		return wire.Report{}, false
	}
	if node := strings.TrimSpace(rep.NodeID); node != "" && rp.nodeID != "" && node != rp.nodeID {
		return wire.Report{}, false
	}
	s.ApplyRelayReport(host, rp.conn, rep)
	return rep, s.relay.get(host) == rp
}

func (s *Service) RelayTurnsChanged(host string, conn *peerlink.Conn, id string) {
	if !validPeerSessionID(id) {
		return
	}
	if _, err := s.requireExpectedRelayConn(host, conn); err != nil {
		return
	}
	s.hubMu.Lock()
	s.notifyTurnsLocked(host + "/" + id)
	s.hubMu.Unlock()
}

func (s *Service) relayTurns(ctx context.Context, host, id string, opts TurnOptions, expectedConn *peerlink.Conn) ([]session.Turn, session.LiveStatus, string, *peerlink.Conn, error) {
	rp, err := s.requireExpectedRelayConn(host, expectedConn)
	if err != nil {
		return nil, session.LiveStatus{}, "", nil, err
	}
	rctx, cancel := context.WithTimeout(ctx, peerActionTimeout)
	defer cancel()
	var res peerlink.TurnsRes
	req := peerlink.TurnsReq{
		SessionID:    id,
		Limit:        opts.Limit,
		IncludeTools: opts.IncludeTools,
		TraceSummary: opts.TraceSummary,
		HistoryOnly:  !opts.IncludeStatus,
		Watch:        opts.Watch,
	}
	basis := rp.history.Load()
	req.KnownTurns = basis.Match(req)
	if err = rp.conn.Call(rctx, peerlink.MethodTurns, req, &res); err != nil {
		return nil, session.LiveStatus{}, "", nil, mapRelayErr("read peer Session", host, err)
	}
	unchanged := res.Unchanged(req)
	if err := basis.Restore(req, &res); err != nil {
		return nil, session.LiveStatus{}, "", nil, err
	}
	if !unchanged && opts.IncludeTools {
		rp.history.CompareAndSwap(basis, peerlink.NewTurnsBasis(req, res))
	}
	resolved := ""
	if validPeerSessionID(res.ResolvedID) && res.ResolvedID != id {
		resolved = res.ResolvedID
	}
	return res.Turns, res.LiveStatus, resolved, rp.conn, nil
}

func (s *Service) relaySend(ctx context.Context, host, id string, opts SendOptions, expectedConn *peerlink.Conn) error {
	rp, err := s.requireExpectedRelayConn(host, expectedConn)
	if err != nil {
		return err
	}
	rctx, cancel := context.WithTimeout(ctx, peerActionTimeout)
	defer cancel()
	err = rp.conn.Call(rctx, peerlink.MethodSend, peerlink.SendReq{
		ResumeIfStopped: opts.ResumeIfStopped,
		RequestID:       opts.RequestID,
		SessionID:       id,
		Text:            opts.Text,
		Enter:           opts.Enter,
		Interrupt:       opts.Interrupt,
	}, nil)
	return mapRelayErr("send to peer Session", host, err)
}

func (s *Service) ternRelayHost(cfg config.Config, loc mux.Location) (string, bool) {
	host, native, tagged := mux.UnwrapValue(loc.Instance)
	return host, tagged && strings.HasPrefix(native, "tern:") && s.isRelayHost(cfg, host)
}

// Only address a Location advertised by the current connection. Never retry
// a mutation on a replacement connector, or fall back to the gateway's mux.
func (s *Service) relayTernLocation(ctx context.Context, host string, loc mux.Location, verb, value string) (peerlink.TernLocationRes, error) {
	var out peerlink.TernLocationRes
	rp, err := s.requireRelayConn(host)
	if err != nil {
		return out, err
	}
	s.peers.mu.Lock()
	e := s.peers.entries[host]
	allowed := e != nil && e.ownerKind == "relay" && e.ownerConn == rp.conn && e.status == "online" &&
		slices.ContainsFunc(e.locations, func(v LocationView) bool {
			if !v.RelayActions || v.Instance != loc.Instance || !v.Live {
				return false
			}
			if verb == "create" && loc.WindowID == "" {
				return loc.SessionID == "" || v.SessionID == loc.SessionID
			}
			return v.SessionID == loc.SessionID && v.WindowID == loc.WindowID
		})
	s.peers.mu.Unlock()
	if !allowed {
		return out, fmt.Errorf("%w: refresh the live Tern Location on %s", ErrInvalidInput, host)
	}
	target := toTargetLocation(loc)
	req := peerlink.TernLocationReq{Location: *toPeerLinkLocation(&target, host), Verb: verb, Value: value}
	rctx, cancel := context.WithTimeout(ctx, peerActionTimeout)
	defer cancel()
	if err := rp.conn.Call(rctx, peerlink.MethodTernLocation, req, &out); err != nil {
		return out, mapRelayErr(verb+" Tern Location", host, err)
	}
	if verb == "create" && (out.Location.Instance != req.Location.Instance || out.Location.SessionID == "" ||
		(loc.SessionID != "" && (out.Location.SessionID != loc.SessionID || out.Location.WindowID == ""))) {
		return out, fmt.Errorf("peer did not confirm the requested Tern Location; refresh before retrying")
	}
	return out, nil
}

// LocalTernLocation handles one hop only. Require the connector's exact
// native address form; an unqualified ID must not select a composite default.
func (s *Service) LocalTernLocation(ctx context.Context, req peerlink.TernLocationReq) (peerlink.TernLocationRes, error) {
	var out peerlink.TernLocationRes
	if err := ctx.Err(); err != nil {
		return out, err
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return out, err
	}
	loc := fromPeerLinkLocation(&req.Location, "").ToMux()
	owner, raw, wrapped := mux.UnwrapLocation(loc)
	backend := mux.BackendName(m, cfg)
	if !strings.HasPrefix(raw.Instance, "tern:") || strings.Contains(raw.Instance, "::") ||
		!(backend == "composite" && wrapped && owner == "tern" || backend == "tern" && !wrapped) {
		return out, fmt.Errorf("%w: expected a local Tern Location", ErrInvalidInput)
	}
	switch req.Verb {
	case "focus":
		wa, ok := m.(mux.WindowActions)
		if !ok || !loc.IsTarget() {
			return out, fmt.Errorf("%w: select a live Tern tab", ErrInvalidInput)
		}
		out.PaneID, err = wa.FocusLocation(loc)
	case "create":
		if loc.WindowID != "" {
			return out, fmt.Errorf("%w: select a Tern session for a new tab", ErrInvalidInput)
		}
		loc.Session = "" // never resolve a parent by a forwarded label
		var created mux.Location
		created, err = mux.CreateLocation(m, loc, req.Value)
		if err == nil {
			result := toTargetLocation(created)
			out.Location = *toPeerLinkLocation(&result, "")
		}
	case "rename", "close":
		err = mux.ChangeLocation(m, loc, req.Verb, req.Value, mux.Location{})
	default:
		return out, fmt.Errorf("%w: unsupported Tern Location action", ErrInvalidInput)
	}
	if err == nil {
		s.NotifyRefresh()
	}
	return out, err
}

func (s *Service) relayLaunch(ctx context.Context, cfg config.Config, host string, opts LaunchOptions) (LaunchResult, *peerlink.Conn, error) {
	rp, err := s.requireRelayConn(host)
	if err != nil {
		return LaunchResult{}, nil, err
	}
	hName := cmp.Or(strings.TrimSpace(opts.Harness), cfg.DefaultHarness)
	if strings.EqualFold(hName, "shell") {
		return LaunchResult{}, nil, fmt.Errorf("%w: plain shell launch is only supported on local multiplexer Targets; choose an agent harness for remote hosts", ErrInvalidInput)
	}
	if opts.Location != nil {
		if inst := strings.TrimSpace(opts.Location.Instance); inst != "" {
			prefix, _, tagged := strings.Cut(inst, "::")
			if !tagged || prefix != host {
				return LaunchResult{}, nil, fmt.Errorf("%w: target location does not belong to host %q", ErrInvalidInput, host)
			}
		}
	}
	rctx, cancel := context.WithTimeout(ctx, peerLaunchTimeout)
	defer cancel()
	var res peerlink.LaunchRes
	err = rp.conn.Call(rctx, peerlink.MethodLaunch, peerlink.LaunchReq{
		Harness:  hName,
		Dir:      strings.TrimSpace(opts.Dir),
		Model:    strings.TrimSpace(opts.Model),
		Yolo:     opts.Yolo,
		Args:     opts.Args,
		Target:   strings.TrimSpace(opts.Target),
		Location: toPeerLinkLocation(opts.Location, host),
		Focus:    opts.Focus,
	}, &res)
	if err != nil {
		return LaunchResult{}, nil, mapRelayErr("launch peer Session", host, err)
	}
	if !validPeerSessionID(res.ID) {
		return LaunchResult{}, nil, fmt.Errorf("launch peer Session on %s: invalid returned Session id %q", host, res.ID)
	}
	return LaunchResult{
		ID:       res.ID,
		Host:     host,
		Harness:  cmp.Or(res.Harness, hName),
		Format:   res.Format,
		Dir:      cmp.Or(res.Dir, strings.TrimSpace(opts.Dir)),
		PaneID:   "remote:" + host + "/" + res.ID,
		Location: fromPeerLinkLocation(res.Location, host),
	}, rp.conn, nil
}

func (s *Service) relayResume(ctx context.Context, host, id string, opts ResumeOptions, expectedConn *peerlink.Conn) error {
	rp, err := s.requireExpectedRelayConn(host, expectedConn)
	if err != nil {
		return err
	}
	rctx, cancel := context.WithTimeout(ctx, peerActionTimeout)
	defer cancel()
	err = rp.conn.Call(rctx, peerlink.MethodResume, peerlink.ResumeReq{
		SessionID:     id,
		Model:         strings.TrimSpace(opts.Model),
		Yolo:          opts.Yolo,
		Args:          strings.TrimSpace(opts.Args),
		Target:        strings.TrimSpace(opts.Target),
		Location:      toPeerLinkLocation(opts.Location, host),
		NoFocus:       opts.NoFocus,
		RestoreTarget: opts.RestoreTarget,
	}, nil)
	return mapRelayErr("resume peer Session", host, err)
}

func (s *Service) relayKill(ctx context.Context, host, id string, expectedConn *peerlink.Conn) error {
	rp, err := s.requireExpectedRelayConn(host, expectedConn)
	if err != nil {
		return err
	}
	rctx, cancel := context.WithTimeout(ctx, peerActionTimeout)
	defer cancel()
	err = rp.conn.Call(rctx, peerlink.MethodKill, peerlink.KillReq{SessionID: id}, nil)
	return mapRelayErr("kill peer Session", host, err)
}

func (s *Service) relayUpdateMeta(ctx context.Context, host, id string, patch MetaPatch, expectedConn *peerlink.Conn) error {
	rp, err := s.requireExpectedRelayConn(host, expectedConn)
	if err != nil {
		return err
	}
	rctx, cancel := context.WithTimeout(ctx, peerActionTimeout)
	defer cancel()
	err = rp.conn.Call(rctx, peerlink.MethodSetMeta, peerlink.SetMetaReq{
		SessionID:    id,
		Name:         patch.Name,
		Group:        patch.Group,
		AddLabels:    patch.AddLabels,
		RemoveLabels: patch.RemoveLabels,
		Archived:     patch.Archived,
	}, nil)
	return mapRelayErr("update peer Session metadata", host, err)
}

func (s *Service) relaySetPermissions(ctx context.Context, host, id, mode string, expectedConn *peerlink.Conn) error {
	rp, err := s.requireExpectedRelayConn(host, expectedConn)
	if err != nil {
		return err
	}
	rctx, cancel := context.WithTimeout(ctx, peerActionTimeout)
	defer cancel()
	err = rp.conn.Call(rctx, peerlink.MethodSetPermissions, peerlink.SetPermissionsReq{
		SessionID: id,
		Mode:      mode,
	}, nil)
	return mapRelayErr("update peer Session permissions", host, err)
}

func (s *Service) relaySearchHost(ctx context.Context, host, query string, limit int) ([]SearchHit, error) {
	rp, err := s.requireRelayConn(host)
	if err != nil {
		return nil, err
	}
	rctx, cancel := context.WithTimeout(ctx, peerFetchTimeout)
	defer cancel()
	var res peerlink.SearchRes
	err = rp.conn.Call(rctx, peerlink.MethodSearch, peerlink.SearchReq{Query: query, Limit: limit}, &res)
	if err != nil {
		return nil, mapRelayErr("search peer Sessions", host, err)
	}
	out := make([]SearchHit, 0, len(res.Hits))
	for _, h := range res.Hits {
		if !validPeerSessionID(h.ID) {
			continue
		}
		m := h.Matches
		if m < 1 {
			m = 1
		}
		out = append(out, SearchHit{
			ID:      h.ID,
			Host:    host,
			Harness: h.Harness,
			Title:   h.Title,
			Name:    h.Name,
			Dir:     h.Dir,
			Matches: m,
			Lines:   h.Lines,
		})
	}
	return out, nil
}

func (s *Service) relayCheckHost(ctx context.Context, host string) HostCheckResult {
	rp := s.relay.get(host)
	if rp == nil {
		return HostCheckResult{Host: host, Online: false, Error: "host is offline"}
	}
	rctx, cancel := context.WithTimeout(ctx, remoteProbeTimeout)
	defer cancel()
	start := time.Now()
	var res peerlink.CheckRes
	err := rp.conn.Call(rctx, peerlink.MethodCheck, nil, &res)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		return HostCheckResult{
			Host:      host,
			Online:    false,
			LatencyMS: latency,
			Error:     mapRelayErr("check host", host, err).Error(),
		}
	}
	return HostCheckResult{
		Host:                  host,
		NodeID:                cmp.Or(res.NodeID, rp.nodeID),
		Online:                true,
		LatencyMS:             latency,
		OS:                    res.OS,
		Shell:                 res.Shell,
		Home:                  res.Home,
		Harnesses:             res.Harnesses,
		RecentDirs:            res.RecentDirs,
		RecentDirsByHarness:   res.RecentDirsByHarness,
		RecentModelsByHarness: res.RecentModelsByHarness,
	}
}

func (s *Service) relayBrowseDirs(ctx context.Context, host, query string) HostDirsResult {
	rp := s.relay.get(host)
	if rp == nil {
		return HostDirsResult{Host: host, Online: false, Prefix: query, Dirs: []string{}, Error: "host is offline"}
	}
	rctx, cancel := context.WithTimeout(ctx, remoteProbeTimeout)
	defer cancel()
	var res peerlink.DirsRes
	err := rp.conn.Call(rctx, peerlink.MethodDirs, peerlink.DirsReq{Prefix: query}, &res)
	if err != nil {
		return HostDirsResult{
			Host:   host,
			Online: false,
			Prefix: query,
			Dirs:   []string{},
			Error:  mapRelayErr("browse dirs", host, err).Error(),
		}
	}
	dirs := res.Dirs
	if dirs == nil {
		dirs = []string{}
	}
	return HostDirsResult{
		Host:       host,
		Online:     true,
		Home:       res.Home,
		Prefix:     res.Prefix,
		Exists:     res.Exists,
		Dirs:       dirs,
		RecentDirs: res.RecentDirs,
	}
}

func sanitizePortableConversation(conv convert.Conversation) convert.Conversation {
	return convert.Conversation{
		Source: session.Session{
			Details: session.Details{
				Harness: conv.Source.Harness,
				Dir:     conv.Source.Dir,
				Model:   conv.Source.Model,
				Name:    conv.Source.Name,
				Title:   conv.Source.Title,
				Last:    conv.Source.Last,
			},
			Format: conv.Source.Format,
		},
		PiEntries: conv.PiEntries,
		Messages:  conv.Messages,
		Losses:    conv.Losses,
		Notes:     conv.Notes,
	}
}

func (s *Service) relayExportIR(ctx context.Context, host, id string, expectedConn *peerlink.Conn) (convert.Conversation, *peerlink.Conn, error) {
	rp, err := s.requireExpectedRelayConn(host, expectedConn)
	if err != nil {
		return convert.Conversation{}, nil, err
	}
	rctx, cancel := context.WithTimeout(ctx, forkTransferTimeout)
	defer cancel()
	var beginRes peerlink.ExportIRBeginRes
	if err := rp.conn.Call(rctx, peerlink.MethodExportIRBegin, peerlink.ExportIRReq{SessionID: id}, &beginRes); err != nil {
		var re *peerlink.RPCError
		if errors.As(err, &re) && strings.Contains(re.Message, "unknown rpc method") {
			var legacy peerlink.ExportIRRes
			if lErr := rp.conn.Call(rctx, peerlink.MethodExportIR, peerlink.ExportIRReq{SessionID: id}, &legacy); lErr != nil {
				return convert.Conversation{}, nil, mapRelayErr("export peer Session", host, lErr)
			}
			return sanitizePortableConversation(legacy.Conversation), rp.conn, nil
		}
		return convert.Conversation{}, nil, mapRelayErr("export peer Session", host, err)
	}
	if beginRes.Size < 0 || beginRes.Size > maxForkIRBytes {
		if beginRes.HandleID != "" {
			cctx, ccancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = rp.conn.Call(cctx, peerlink.MethodExportIRClose, peerlink.ExportIRCloseReq{HandleID: beginRes.HandleID}, nil)
			ccancel()
		}
		return convert.Conversation{}, nil, fmt.Errorf("%w: peer transcript exceeds %d MiB fork limit", ErrInvalidInput, maxForkIRBytes>>20)
	}
	if beginRes.HandleID != "" && !beginRes.EOF {
		defer func() {
			cctx, ccancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer ccancel()
			_ = rp.conn.Call(cctx, peerlink.MethodExportIRClose, peerlink.ExportIRCloseReq{HandleID: beginRes.HandleID}, nil)
		}()
	}
	var buf bytes.Buffer
	if int64(len(beginRes.Data)) > maxForkIRBytes {
		return convert.Conversation{}, nil, fmt.Errorf("%w: peer transcript exceeds %d MiB fork limit", ErrInvalidInput, maxForkIRBytes>>20)
	}
	if len(beginRes.Data) > 0 {
		buf.Write(beginRes.Data)
	}
	if !beginRes.EOF && beginRes.HandleID != "" {
		for {
			var chunk peerlink.ExportIRChunkRes
			if err := rp.conn.Call(rctx, peerlink.MethodExportIRChunk, peerlink.ExportIRChunkReq{
				HandleID: beginRes.HandleID,
				Limit:    peerlink.TransferChunkCap,
			}, &chunk); err != nil {
				return convert.Conversation{}, nil, mapRelayErr("export peer Session", host, err)
			}
			if int64(buf.Len())+int64(len(chunk.Data)) > maxForkIRBytes {
				return convert.Conversation{}, nil, fmt.Errorf("%w: peer transcript exceeds %d MiB fork limit", ErrInvalidInput, maxForkIRBytes>>20)
			}
			if len(chunk.Data) > 0 {
				buf.Write(chunk.Data)
			}
			if chunk.EOF {
				break
			}
			if len(chunk.Data) == 0 {
				return convert.Conversation{}, nil, fmt.Errorf("export peer Session on %s: truncated transfer", host)
			}
		}
	}
	if beginRes.Size > 0 && int64(buf.Len()) != beginRes.Size {
		return convert.Conversation{}, nil, fmt.Errorf("export peer Session on %s: incomplete transfer (%d/%d bytes)", host, buf.Len(), beginRes.Size)
	}
	var conv convert.Conversation
	if err := json.Unmarshal(buf.Bytes(), &conv); err != nil {
		return convert.Conversation{}, nil, fmt.Errorf("export peer Session on %s: decode transcript: %w", host, err)
	}
	return sanitizePortableConversation(conv), rp.conn, nil
}

func (s *Service) relayForkLocal(ctx context.Context, host, id string, req peerlink.ImportIRReq, expected *peerlink.Conn) (ForkResult, error) {
	rp, err := s.requireExpectedRelayConn(host, expected)
	if err != nil {
		return ForkResult{}, err
	}
	rctx, cancel := context.WithTimeout(ctx, forkTransferTimeout)
	defer cancel()
	var res peerlink.ImportIRRes
	if err := rp.conn.Call(rctx, peerlink.MethodForkLocal, peerlink.ForkLocalReq{SessionID: id, Destination: req.Begin(0)}, &res); err != nil {
		return ForkResult{}, mapRelayErr("fork Session", host, err)
	}
	return relayForkResult(host, req, res), nil
}

func (s *Service) relayImportIR(ctx context.Context, host string, req peerlink.ImportIRReq, expectedConn *peerlink.Conn) (ForkResult, *peerlink.Conn, error) {
	rp, err := s.requireRelayConn(host)
	if err != nil {
		return ForkResult{}, nil, err
	}
	if expectedConn != nil && rp.conn != expectedConn {
		return ForkResult{}, nil, fmt.Errorf("%w: peer connection changed during fork on %s", ErrNotFound, host)
	}
	payload, err := json.Marshal(sanitizePortableConversation(req.Conversation))
	if err != nil {
		return ForkResult{}, nil, err
	}
	if len(payload) > maxForkIRBytes {
		return ForkResult{}, nil, fmt.Errorf("%w: transcript exceeds %d MiB fork transfer limit", ErrInvalidInput, maxForkIRBytes>>20)
	}
	rctx, cancel := context.WithTimeout(ctx, forkTransferTimeout)
	defer cancel()
	var beginRes peerlink.ImportIRBeginRes
	if err := rp.conn.Call(rctx, peerlink.MethodImportIRBegin, req.Begin(int64(len(payload))), &beginRes); err != nil {
		var re *peerlink.RPCError
		if errors.As(err, &re) && strings.Contains(re.Message, "unknown rpc method") {
			legacyReq := req
			legacyReq.Conversation = sanitizePortableConversation(req.Conversation)
			var legacyRes peerlink.ImportIRRes
			if lErr := rp.conn.Call(rctx, peerlink.MethodImportIR, legacyReq, &legacyRes); lErr != nil {
				return ForkResult{}, nil, mapRelayErr("import peer Session", host, lErr)
			}
			return relayForkResult(host, req, legacyRes), rp.conn, nil
		}
		return ForkResult{}, nil, mapRelayErr("import peer Session", host, err)
	}
	abortImport := func() {
		actx, acancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer acancel()
		_ = rp.conn.Call(actx, peerlink.MethodImportIRAbort, peerlink.ImportIRAbortReq{TransferID: beginRes.TransferID}, nil)
	}
	for off := 0; off < len(payload); off += peerlink.TransferChunkCap {
		end := min(off+peerlink.TransferChunkCap, len(payload))
		if err := rp.conn.Call(rctx, peerlink.MethodImportIRChunk, peerlink.ImportIRChunkReq{
			TransferID: beginRes.TransferID,
			Data:       payload[off:end],
		}, nil); err != nil {
			abortImport()
			return ForkResult{}, nil, mapRelayErr("import peer Session", host, err)
		}
	}
	var res peerlink.ImportIRRes
	if err := rp.conn.Call(rctx, peerlink.MethodImportIRCommit, peerlink.ImportIRCommitReq{
		TransferID: beginRes.TransferID,
	}, &res); err != nil {
		abortImport()
		return ForkResult{}, nil, mapRelayErr("import peer Session", host, err)
	}
	return relayForkResult(host, req, res), rp.conn, nil
}

func relayForkResult(host string, req peerlink.ImportIRReq, res peerlink.ImportIRRes) ForkResult {
	return ForkResult{
		ID:          res.ID,
		Key:         host + "/" + res.ID,
		Host:        host,
		Harness:     cmp.Or(res.Harness, req.Harness),
		Dir:         cmp.Or(res.Dir, req.Dir),
		Model:       cmp.Or(res.Model, req.Model),
		Name:        cmp.Or(res.Name, req.Name),
		Messages:    res.Messages,
		Launched:    res.Launched,
		LaunchError: res.LaunchError,
		PaneID:      res.PaneID,
		Location:    fromPeerLinkLocation(res.Location, host),
		Losses:      res.Losses,
		Notes:       res.Notes,
	}
}

func (s *Service) relaySaveAttachments(ctx context.Context, host, remoteID string, batch []AttachmentUpload, expectedConn *peerlink.Conn) ([]AttachmentResult, error) {
	rp, err := s.requireExpectedRelayConn(host, expectedConn)
	if err != nil {
		return nil, err
	}
	results := make([]AttachmentResult, 0, len(batch))
	for _, item := range batch {
		rctx, cancel := context.WithTimeout(ctx, peerUploadTimeout)
		var beginRes peerlink.UploadBeginRes
		err := rp.conn.Call(rctx, peerlink.MethodUploadBegin, peerlink.UploadBeginReq{
			SessionID: remoteID,
			Name:      item.Name,
			MIME:      item.MIME,
			Size:      int64(len(item.Data)),
		}, &beginRes)
		if err != nil {
			cancel()
			return nil, mapRelayErr("upload attachment", host, err)
		}
		abortUpload := func() {
			actx, acancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer acancel()
			_ = rp.conn.Call(actx, peerlink.MethodUploadAbort, peerlink.UploadAbortReq{UploadID: beginRes.UploadID}, nil)
		}
		for off := 0; off < len(item.Data); off += peerlink.TransferChunkCap {
			end := min(off+peerlink.TransferChunkCap, len(item.Data))
			if err := rp.conn.Call(rctx, peerlink.MethodUploadChunk, peerlink.UploadChunkReq{
				UploadID: beginRes.UploadID,
				Data:     item.Data[off:end],
			}, nil); err != nil {
				cancel()
				abortUpload()
				return nil, mapRelayErr("upload attachment", host, err)
			}
		}
		var att peerlink.AttachmentResult
		err = rp.conn.Call(rctx, peerlink.MethodUploadCommit, peerlink.UploadCommitReq{
			UploadID: beginRes.UploadID,
		}, &att)
		cancel()
		if err != nil {
			abortUpload()
			return nil, mapRelayErr("upload attachment", host, err)
		}
		results = append(results, AttachmentResult{
			Path: att.Path,
			Name: att.Name,
			MIME: att.MIME,
			Size: att.Size,
			Kind: att.Kind,
		})
	}
	return results, nil
}

type relaySliceReadSeeker struct {
	size       int64
	sliceStart int64
	slice      []byte
	pos        int64
}

func (r *relaySliceReadSeeker) Seek(offset int64, whence int) (int64, error) {
	var next int64
	switch whence {
	case io.SeekStart:
		next = offset
	case io.SeekCurrent:
		next = r.pos + offset
	case io.SeekEnd:
		next = r.size + offset
	default:
		return 0, fmt.Errorf("%w: invalid seek whence", ErrInvalidInput)
	}
	if next < 0 {
		return 0, fmt.Errorf("%w: negative seek position", ErrInvalidInput)
	}
	r.pos = next
	return r.pos, nil
}

func (r *relaySliceReadSeeker) Read(p []byte) (int, error) {
	if r.pos >= r.size {
		return 0, io.EOF
	}
	if r.pos < r.sliceStart || r.pos >= r.sliceStart+int64(len(r.slice)) {
		return 0, io.EOF
	}
	n := copy(p, r.slice[r.pos-r.sliceStart:])
	r.pos += int64(n)
	return n, nil
}

// Keep just the current chunk. Sequential playback reuses the owner's open
// file; a non-contiguous range (e.g. a suffix or multipart seek) reopens on
// the same connection, never a replacement peer. ServeContent probes the size
// with Seek, so only an actual Read should cause a transfer.
type relayVideoReader struct {
	relaySliceReadSeeker
	ctx     context.Context
	conn    *peerlink.Conn
	req     peerlink.MediaOpenReq
	modTime time.Time
	mu      sync.Mutex // a multipart response can be closed while a read is in flight
	handle  string
	closed  bool
}

func (r *relayVideoReader) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	return r.closeHandle()
}

func (r *relayVideoReader) closeHandle() error {
	if r.handle == "" {
		return nil
	}
	id := r.handle
	r.handle = ""
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return r.conn.Call(ctx, peerlink.MethodMediaClose, peerlink.MediaCloseReq{HandleID: id}, nil)
}

func (r *relayVideoReader) Read(p []byte) (int, error) {
	if r.pos >= r.size || r.pos >= r.sliceStart && r.pos < r.sliceStart+int64(len(r.slice)) {
		return r.relaySliceReadSeeker.Read(p)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, io.ErrClosedPipe
	}
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(r.ctx, peerUploadTimeout)
	defer cancel()
	var data []byte
	if r.pos == r.sliceStart+int64(len(r.slice)) && r.handle != "" {
		var chunk peerlink.MediaReadRes
		req := peerlink.MediaReadReq{HandleID: r.handle, Limit: peerlink.MediaChunkSize}
		if err := r.conn.Call(ctx, peerlink.MethodMediaRead, req, &chunk); err != nil {
			return 0, err
		}
		if chunk.EOF {
			r.handle = ""
		}
		data = chunk.Data
	} else {
		_ = r.closeHandle()
		r.req.HasRange, r.req.RangeStart, r.req.RangeEnd = true, r.pos, -1
		var part peerlink.MediaOpenRes
		if err := r.conn.Call(ctx, peerlink.MethodMediaOpen, r.req, &part); err != nil {
			return 0, err
		}
		r.handle = part.HandleID
		if part.Size != r.size || !part.ModTime.Equal(r.modTime) {
			return 0, fmt.Errorf("%w: peer video changed during playback", ErrInvalidInput)
		}
		data = part.Data
	}
	if len(data) == 0 || len(data) > peerlink.TransferChunkCap || int64(len(data)) > r.size-r.pos {
		return 0, io.ErrUnexpectedEOF
	}
	r.sliceStart, r.slice = r.pos, data
	return r.relaySliceReadSeeker.Read(p)
}

func (s *Service) relayOpenMedia(ctx context.Context, host, remoteID, cleanReq, ext, mediaMIME, kind string, opts MediaOpenOptions, expectedConn *peerlink.Conn) (*MediaFile, error) {
	rp, err := s.requireExpectedRelayConn(host, expectedConn)
	if err != nil {
		return nil, err
	}
	rctx, cancel := context.WithTimeout(ctx, peerUploadTimeout)
	defer cancel()
	var openRes peerlink.MediaOpenRes
	req := peerlink.MediaOpenReq{
		SessionID:  remoteID,
		Path:       cleanReq,
		MetaOnly:   opts.MetaOnly,
		Thumbnail:  opts.Thumbnail,
		HasRange:   opts.HasRange,
		RangeStart: opts.RangeStart,
		RangeEnd:   opts.RangeEnd,
	}
	err = rp.conn.Call(rctx, peerlink.MethodMediaOpen, req, &openRes)
	if err != nil {
		return nil, mapRelayErr("read peer media", host, err)
	}
	if openRes.Size < 0 || openRes.Size > MaxMediaBytes {
		if openRes.HandleID != "" {
			cctx, ccancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = rp.conn.Call(cctx, peerlink.MethodMediaClose, peerlink.MediaCloseReq{HandleID: openRes.HandleID}, nil)
			ccancel()
		}
		return nil, fmt.Errorf("%w: media file exceeds %d MiB limit", ErrInvalidInput, MaxMediaBytes>>20)
	}
	safeName := path.Base(cleanReq)
	if rasterMIME(mediaMIME) && rasterMIME(openRes.ContentType) {
		mediaMIME = openRes.ContentType
	}
	if opts.MetaOnly {
		return &MediaFile{
			Name:        safeName,
			ContentType: mediaMIME,
			Kind:        kind,
			ModTime:     openRes.ModTime,
			Size:        openRes.Size,
			Reader:      &relaySliceReadSeeker{size: openRes.Size},
		}, nil
	}
	sliceStart := int64(0)
	expectedBytes := openRes.Size
	if opts.HasRange && openRes.Size > 0 {
		start := max(opts.RangeStart, 0)
		end := opts.RangeEnd
		if end < 0 || end >= openRes.Size {
			end = openRes.Size - 1
		}
		if start > end || start >= openRes.Size {
			sliceStart = openRes.Size
			expectedBytes = 0
		} else {
			sliceStart = start
			expectedBytes = end - start + 1
		}
	}
	if kind == "video" && !openRes.EOF && openRes.HandleID != "" {
		r := &relayVideoReader{
			relaySliceReadSeeker: relaySliceReadSeeker{size: openRes.Size, sliceStart: sliceStart, slice: openRes.Data},
			ctx:                  ctx, conn: rp.conn, req: req, modTime: openRes.ModTime, handle: openRes.HandleID,
		}
		if len(r.slice) == 0 || len(r.slice) > peerlink.TransferChunkCap || int64(len(r.slice)) > expectedBytes ||
			(sliceStart == 0 && !validateMediaHeader(ext, r.slice)) {
			_ = r.Close()
			return nil, fmt.Errorf("%w: invalid peer video data", ErrInvalidInput)
		}
		return &MediaFile{Name: safeName, ContentType: mediaMIME, Kind: kind, ModTime: r.modTime, Size: r.size, Reader: r}, nil
	}
	if openRes.HandleID != "" && !openRes.EOF {
		defer func() {
			cctx, ccancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer ccancel()
			_ = rp.conn.Call(cctx, peerlink.MethodMediaClose, peerlink.MediaCloseReq{HandleID: openRes.HandleID}, nil)
		}()
	}
	var buf bytes.Buffer
	if int64(len(openRes.Data)) > MaxMediaBytes || int64(len(openRes.Data)) > expectedBytes {
		return nil, fmt.Errorf("%w: peer media response exceeds expected size", ErrInvalidInput)
	}
	if len(openRes.Data) > 0 {
		buf.Write(openRes.Data)
	}
	if !openRes.EOF && openRes.HandleID != "" {
		limit := peerlink.TransferChunkCap
		if opts.Thumbnail {
			limit = peerlink.MediaChunkSize
		}
		for {
			var chunk peerlink.MediaReadRes
			if err := rp.conn.Call(rctx, peerlink.MethodMediaRead, peerlink.MediaReadReq{
				HandleID: openRes.HandleID,
				Limit:    limit,
			}, &chunk); err != nil {
				return nil, mapRelayErr("read peer media", host, err)
			}
			if int64(buf.Len())+int64(len(chunk.Data)) > MaxMediaBytes || int64(buf.Len())+int64(len(chunk.Data)) > expectedBytes {
				return nil, fmt.Errorf("%w: peer media response exceeds size limit", ErrInvalidInput)
			}
			if len(chunk.Data) > 0 {
				buf.Write(chunk.Data)
			}
			if chunk.EOF {
				break
			}
			if len(chunk.Data) == 0 {
				return nil, fmt.Errorf("read peer media on %s: truncated stream", host)
			}
		}
	}
	data := buf.Bytes()
	if int64(len(data)) != expectedBytes {
		return nil, fmt.Errorf("read peer media on %s: incomplete stream (%d/%d bytes)", host, len(data), expectedBytes)
	}
	if sliceStart == 0 && len(data) > 0 && (int64(len(data)) == openRes.Size || len(data) >= 4096) {
		mediaMIME = mediaHeaderMIME(ext, data[:min(len(data), 4096)])
		if mediaMIME == "" {
			return nil, fmt.Errorf("%w: remote file contents do not match media type %s", ErrInvalidInput, ext)
		}
	}
	return &MediaFile{
		Name:        safeName,
		ContentType: mediaMIME,
		Kind:        kind,
		ModTime:     openRes.ModTime,
		Reader: &relaySliceReadSeeker{
			size:       openRes.Size,
			sliceStart: sliceStart,
			slice:      data,
		},
		Size: openRes.Size,
	}, nil
}

func (s *Service) OpenRelayPTY(ctx context.Context, plan TerminalPlan, cols, rows uint16) (*peerlink.PTYStream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	host, remoteID, isPeer, err := splitPeerKey(plan.SessionID)
	if err != nil || !isPeer {
		return nil, fmt.Errorf("%w: invalid relay terminal session", ErrInvalidInput)
	}
	expected, _ := plan.peerRelayConn.(*peerlink.Conn)
	rp, err := s.requireExpectedRelayConn(host, expected)
	if err != nil {
		return nil, err
	}
	st, err := rp.conn.OpenPTY(peerlink.PTYOpenReq{
		SessionID:  remoteID,
		Cols:       cols,
		Rows:       rows,
		Yolo:       plan.Options.Yolo,
		Args:       plan.Options.Args,
		HideStatus: plan.Options.HideStatus,
		AttachOnly: plan.Options.AttachOnly,
	})
	if err != nil {
		return nil, mapRelayErr("open terminal", host, err)
	}
	return st, nil
}

func (s *Service) BuildLocalReport(ctx context.Context) (wire.Report, error) {
	if err := ctx.Err(); err != nil {
		return wire.Report{}, err
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return wire.Report{}, err
	}
	snap, err := s.Snapshot(ctx, ListOptions{IncludeArchived: true})
	if err != nil {
		return wire.Report{}, err
	}
	hostname, _ := os.Hostname()
	harnesses := make([]string, 0, len(cfg.Harnesses))
	for _, h := range cfg.Harnesses {
		if h.Name != "" {
			harnesses = append(harnesses, h.Name)
		}
	}
	sessions := make([]wire.Session, 0, len(snap.Sessions))
	// Native pane handles are deliberately absent from persisted Location
	// history. Use observed live ownership, including pre-transcript Sessions.
	liveByLoc := map[string][]string{}
	for _, sv := range snap.Sessions {
		if sv.NonAgent || sv.Host != "" || sv.ID == "" || strings.Contains(sv.ID, "/") {
			continue
		}
		if sv.State == state.Live && sv.LocationKey != "" {
			liveByLoc[sv.LocationKey] = append(liveByLoc[sv.LocationKey], sv.ID)
		}
		rt := state.Runtime{
			State:       sv.State,
			Activity:    sv.Activity,
			DirExists:   sv.DirExists,
			Yolo:        sv.Yolo,
			YoloPending: sv.YoloPending,
			YoloError:   sv.YoloError,
			Waiting:     sv.Waiting,
			Done:        sv.Done,
			Failed:      sv.Failed,
			TerminalAt:  sv.TerminalAt,
			StoppedAt:   sv.StoppedAt,
		}
		sessions = append(sessions, wire.Session{
			Details:    sv.Details,
			Runtime:    rt,
			Format:     sv.Format,
			Lifecycle:  state.Lifecycle(rt),
			Ephemeral:  state.Ephemeral(sv.Parent),
			IdleSince:  sv.Last,
			LastOpened: sv.LastOpened,
			ViewPaneID: sv.viewPaneID,
		})
	}
	locs := make([]wire.Location, 0, len(snap.Locations))
	for _, lv := range snap.Locations {
		if lv.Remote || lv.Host != "" || !lv.Live {
			continue
		}
		localAgents := liveByLoc[lv.Key]
		locs = append(locs, wire.Location{
			Mux:         lv.Mux,
			Instance:    lv.Instance,
			SessionID:   lv.SessionID,
			Session:     lv.Session,
			WindowID:    lv.WindowID,
			Window:      lv.Window,
			DisplayName: lv.DisplayName,
			DisplayPath: lv.DisplayPath,
			ShellOnly:   lv.ShellOnly && len(localAgents) == 0,
			Agents:      localAgents,
			Dirs:        slices.Clone(lv.Dirs),
		})
	}
	return wire.Report{
		SchemaVersion: wire.SchemaVersion,
		NodeID:        axdir.LoadOrCreateNodeID(cfg.NodeID),
		Hostname:      hostname,
		GeneratedAt:   time.Now().UTC(),
		ActiveMuxes:   slices.Clone(snap.ActiveMuxes),
		Locations:     locs,
		Sessions:      sessions,
		Capability: &wire.Capability{
			AxVersion:     build.Version,
			WireVersion:   wire.SchemaVersion,
			Harnesses:     harnesses,
			OS:            runtime.GOOS,
			Shell:         cmp.Or(cfg.Shell, strings.Join(shell.Prefix(), " ")),
			Mux:           mux.BackendName(m, cfg),
			Headless:      m == nil || !m.Active(),
			TernLocations: slices.Contains(snap.ActiveMuxes, "tern"),
		},
	}, nil
}

func (s *Service) ImportForkIRLocal(ctx context.Context, req peerlink.ImportIRReq) (peerlink.ImportIRRes, error) {
	if err := ctx.Err(); err != nil {
		return peerlink.ImportIRRes{}, err
	}
	cfg, _, err := s.configAndMux()
	if err != nil {
		return peerlink.ImportIRRes{}, err
	}
	dstDir := config.ExpandHome(strings.TrimSpace(req.Dir))
	if dstDir == "" || !config.DirExists(dstDir) {
		return peerlink.ImportIRRes{}, fmt.Errorf("%w: directory does not exist: %s", ErrInvalidInput, req.Dir)
	}
	dstHarness, ok := lookupHarness(cfg.Harnesses, strings.TrimSpace(req.Harness))
	if !ok {
		return peerlink.ImportIRRes{}, fmt.Errorf("%w: unknown destination harness %q", ErrInvalidInput, req.Harness)
	}
	conv := req.Conversation
	conv.Source.Dir = dstDir
	if name := strings.TrimSpace(req.Name); name != "" {
		conv.Source.Name = name
	}
	writeRes, err := convert.Write(conv, dstHarness, true)
	if err != nil {
		return peerlink.ImportIRRes{}, err
	}
	if strings.TrimSpace(req.Name) != "" {
		n := strings.TrimSpace(req.Name)
		_ = s.UpdateMeta(ctx, writeRes.ID, MetaPatch{Name: &n})
	}
	out := peerlink.ImportIRRes{
		ID:       writeRes.ID,
		Harness:  cmp.Or(writeRes.Harness, dstHarness.Name),
		Dir:      dstDir,
		Model:    strings.TrimSpace(req.Model),
		Name:     strings.TrimSpace(req.Name),
		Messages: writeRes.Messages,
		Losses:   writeRes.Losses,
		Notes:    writeRes.Notes,
	}
	if req.Launch {
		var loc *TargetLocation
		if req.Location != nil {
			loc = &TargetLocation{
				Instance:  req.Location.Instance,
				SessionID: req.Location.SessionID,
				Session:   req.Location.Session,
				WindowID:  req.Location.WindowID,
				Window:    req.Location.Window,
			}
		}
		if rErr := s.Resume(ctx, ResumeOptions{
			ID:       writeRes.ID,
			Model:    strings.TrimSpace(req.Model),
			Yolo:     req.Yolo,
			Args:     strings.TrimSpace(req.Args),
			Target:   strings.TrimSpace(req.Target),
			Location: loc,
			NoFocus:  !req.Focus,
		}); rErr != nil {
			out.LaunchError = rErr.Error()
		} else {
			out.Launched = true
		}
	}
	s.NotifyRefresh()
	return out, nil
}

func (s *Service) ExportForkIRLocal(ctx context.Context, id, localDestination string) (convert.Conversation, error) {
	if err := ctx.Err(); err != nil {
		return convert.Conversation{}, err
	}
	cfg, _, err := s.configAndMux()
	if err != nil {
		return convert.Conversation{}, err
	}
	sess, _, err := s.resolveLocalSession(cfg, id)
	if err != nil {
		return convert.Conversation{}, err
	}
	srcH, _ := lookupHarness(cfg.Harnesses, sess.Harness)
	dst, _ := lookupHarness(cfg.Harnesses, localDestination)
	conv, err := convert.LoadForForkTo(cmp.Or(srcH.Format, sess.Format, sess.Harness), sess, dst.Format)
	if err != nil {
		return convert.Conversation{}, err
	}
	return sanitizePortableConversation(conv), nil
}

func (s *Service) ListConnections(ctx context.Context) ([]ConnectionInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return nil, err
	}
	snap, err := s.Snapshot(ctx, ListOptions{IncludeArchived: true})
	if err != nil {
		return nil, err
	}

	sessTotal := map[string]int{}
	sessLive := map[string]int{}
	locCount := map[string]int{}
	for _, sv := range snap.Sessions {
		if sv.NonAgent {
			continue
		}
		h := cmp.Or(sv.Host, "local")
		sessTotal[h]++
		if sv.State == state.Live {
			sessLive[h]++
		}
	}
	for _, lv := range snap.Locations {
		if !lv.Live {
			continue
		}
		h := cmp.Or(lv.Host, "local")
		locCount[h]++
	}

	localStatus := "online"
	localMux := mux.BackendName(m, cfg)
	if strings.EqualFold(strings.TrimSpace(cfg.Mux), "none") {
		localStatus = "gateway"
		localMux = "none"
	}
	localHarnesses := make([]string, 0, len(cfg.Harnesses))
	for _, h := range cfg.Harnesses {
		if h.Name != "" {
			localHarnesses = append(localHarnesses, h.Name)
		}
	}
	out := []ConnectionInfo{{
		Name:         "local",
		Kind:         "local",
		Source:       "local",
		Status:       localStatus,
		NodeID:       axdir.LoadOrCreateNodeID(cfg.NodeID),
		OS:           runtime.GOOS,
		AxVersion:    build.Version,
		Mux:          localMux,
		Harnesses:    localHarnesses,
		Sessions:     sessTotal["local"],
		LiveSessions: sessLive["local"],
		Locations:    locCount["local"],
	}}

	configuredRelay := map[string]bool{}
	for _, p := range cfg.Server.Peers {
		if n := strings.TrimSpace(p.Name); n != "" {
			configuredRelay[n] = true
		}
	}
	configuredSSH := map[string]bool{}
	for _, h := range cfg.Hosts {
		if n := strings.TrimSpace(h.Name); n != "" {
			configuredSSH[n] = true
		}
	}

	hosts := s.allPeerHosts(cfg)
	for _, h := range hosts {
		name := strings.TrimSpace(h.Name)
		if name == "" || strings.EqualFold(name, "local") {
			continue
		}
		st := snap.PeerStatus[name]
		if st == "self" || st == "duplicate" {
			continue
		}
		if st == "" {
			st = "checking"
		}
		kind := "custom"
		source := "config"
		if s.isRelayHost(cfg, name) {
			kind = "relay"
			if !configuredRelay[name] && !configuredSSH[name] {
				source = "dynamic"
			}
		} else if _, ssh, err := h.TransportFields(false); err == nil && ssh {
			kind = "ssh"
		}

		ci := ConnectionInfo{
			Name:         name,
			Kind:         kind,
			Source:       source,
			Status:       st,
			Sessions:     sessTotal[name],
			LiveSessions: sessLive[name],
			Locations:    locCount[name],
		}
		if rp := s.relay.get(name); rp != nil {
			ci.ConnectedAt = rp.connectedAt
			if rp.nodeID != "" {
				ci.NodeID = rp.nodeID
			}
			if rp.cap.OS != "" {
				ci.OS = rp.cap.OS
			}
			if rp.cap.AxVersion != "" {
				ci.AxVersion = rp.cap.AxVersion
			}
			if rp.cap.Mux != "" {
				ci.Mux = rp.cap.Mux
			}
			if len(rp.cap.Harnesses) > 0 {
				ci.Harnesses = slices.Clone(rp.cap.Harnesses)
			}
		}
		if s.peers != nil {
			s.peers.mu.Lock()
			if e := s.peers.entries[name]; e != nil {
				if e.nodeID != "" {
					ci.NodeID = e.nodeID
				}
				if !e.lastFetched.IsZero() {
					ci.LastSeen = e.lastFetched
				}
				if e.capability != nil {
					if e.capability.OS != "" {
						ci.OS = e.capability.OS
					}
					if e.capability.AxVersion != "" {
						ci.AxVersion = e.capability.AxVersion
					}
					if e.capability.Mux != "" {
						ci.Mux = e.capability.Mux
					}
					if len(e.capability.Harnesses) > 0 {
						ci.Harnesses = slices.Clone(e.capability.Harnesses)
					}
				}
			}
			s.peers.mu.Unlock()
		}
		out = append(out, ci)
	}
	return out, nil
}

var _ io.Closer = (*MediaFile)(nil)
