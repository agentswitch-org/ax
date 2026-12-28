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

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/build"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/convert"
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

func (s *Service) checkDynamicRelaySlotLocked(name string) error {
	if s.relay == nil {
		return nil
	}
	if s.relay.peers[name] != nil {
		return fmt.Errorf("%w: peer alias %q is already active", ErrInvalidInput, name)
	}
	dynCount := 0
	for _, existing := range s.relay.peers {
		if existing != nil && !existing.pinned {
			dynCount++
		}
	}
	if dynCount >= maxDynamicRelayPeers {
		return fmt.Errorf("%w: dynamic peer limit reached", ErrInvalidInput)
	}
	return nil
}

func (s *Service) PrepareRelayPeer(name, nodeID string, pinned bool) error {
	name, nodeID = strings.TrimSpace(name), strings.TrimSpace(nodeID)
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
			err = s.checkDynamicRelaySlotLocked(name)
			s.relay.mu.RUnlock()
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) ActivateRelayPeer(name, nodeID string, pinned bool, conn *peerlink.Conn, cap wire.Capability) (func(), error) {
	name, nodeID = strings.TrimSpace(name), strings.TrimSpace(nodeID)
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
	rp := &relayPeer{name: name, nodeID: nodeID, pinned: pinned, connectedAt: now, conn: conn, cap: cap}

	s.relay.mu.Lock()
	if s.relay.peers == nil {
		s.relay.peers = map[string]*relayPeer{}
	}
	prev := s.relay.peers[name]
	if !pinned {
		if err := s.checkDynamicRelaySlotLocked(name); err != nil {
			s.relay.mu.Unlock()
			return nil, err
		}
	}
	s.relay.peers[name] = rp
	s.peers.mu.Lock()
	e := s.peers.ensureEntryLocked(name)
	e.resetOwnerLocked("relay", conn, "")
	e.nextRefresh = time.Time{}
	e.nodeID = nodeID
	cp := cap
	e.capability = &cp
	e.sessions, e.runtimes, e.locations, e.inputTargets, e.verifiedLocations = nil, nil, nil, nil, nil
	e.status, e.failCount, e.lastFetched = "online", 0, now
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
					e.status, e.ownerConn = "offline", nil
					e.sessions, e.runtimes, e.locations, e.inputTargets, e.verifiedLocations, e.pendingLaunches, e.launchAliases = nil, nil, nil, nil, nil, nil, nil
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
		e.resetOwnerLocked("relay", conn, "")
	}
	applyPeerReportLocked(e, name, rep, nil, now)
	record := cfgErr == nil && e.contactDue(now)
	s.peers.mu.Unlock()
	s.relay.mu.RUnlock()
	if record {
		_ = RecordHostReport(cfg, config.Host{Name: name, Transport: relayTransportMarker}, rep, now)
	}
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
		case peerlink.ErrCodeForbidden:
			return fmt.Errorf("%w: %s", ErrForbidden, re.Message)
		case peerlink.ErrCodeAmbiguous:
			return fmt.Errorf("%w: %s", ErrAmbiguousID, re.Message)
		case peerlink.ErrCodeThreadUnverified:
			return mux.ErrThreadUnverified
		case peerlink.ErrCodeDeliveryUnknown:
			return ErrDeliveryUnknown
		case "run_changed":
			return ErrRunChanged
		case peerlink.ErrCodeTextStaged:
			return mux.ErrTextStaged
		case peerlink.ErrCodeSessionInUse:
			return mux.ErrSessionInUse
		case peerlink.ErrCodeNoMux:
			return fmt.Errorf("%w: %s", ErrNoMux, re.Message)
		case "peer_unavailable":
			return fmt.Errorf("%w: %s", ErrPeerUnavailable, re.Message)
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
	case IsDeliveryUnknown(err):
		return peerlink.ErrCodeDeliveryUnknown, err.Error()
	case errors.Is(err, ErrRunChanged):
		return "run_changed", err.Error()
	case errors.Is(err, mux.ErrTextStaged):
		return peerlink.ErrCodeTextStaged, err.Error()
	case errors.Is(err, mux.ErrThreadUnverified):
		return peerlink.ErrCodeThreadUnverified, err.Error()
	case errors.Is(err, mux.ErrSessionInUse):
		return peerlink.ErrCodeSessionInUse, err.Error()
	case errors.Is(err, ErrForbidden), errors.Is(err, ErrAXQLReadOnly):
		return peerlink.ErrCodeForbidden, err.Error()
	case errors.Is(err, ErrNotFound):
		return peerlink.ErrCodeNotFound, err.Error()
	case errors.Is(err, ErrInvalidInput):
		return peerlink.ErrCodeInvalidInput, err.Error()
	case errors.Is(err, ErrAmbiguousID):
		return peerlink.ErrCodeAmbiguous, err.Error()
	case errors.Is(err, ErrNoMux):
		return peerlink.ErrCodeNoMux, err.Error()
	case errors.Is(err, ErrPeerUnavailable), errors.Is(err, ErrAXQLPeerUnavailable):
		return "peer_unavailable", err.Error()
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
	if host != "" {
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
	return relayDeliveryErr("send to peer Session", host, err)
}

// A lost RPC response, unlike a typed refusal from the owner, cannot
// establish that the input was rejected. Never retry it on a new connection.
func relayDeliveryErr(action, host string, err error) error {
	var rpc *peerlink.RPCError
	if err != nil && !errors.As(err, &rpc) && !errors.Is(err, peerlink.ErrFrameTooLarge) {
		return fmt.Errorf("%w: %v", ErrDeliveryUnknown, mapRelayErr(action, host, err))
	}
	return mapRelayErr(action, host, err)
}

func (s *Service) locationRelayHost(cfg config.Config, loc mux.Location) (string, bool) {
	host, native, tagged := mux.UnwrapValue(loc.Instance)
	return host, tagged && (strings.HasPrefix(native, "tern:") || strings.HasPrefix(native, "rex:")) && s.isRelayHost(cfg, host)
}

// Only address a Location advertised by the current connection. Never retry
// a mutation on a replacement connector, or fall back to the gateway's mux.
func (s *Service) relayLocation(ctx context.Context, host string, expected *peerlink.Conn, loc mux.Location, verb, value string) (peerlink.LocationRes, error) {
	var out peerlink.LocationRes
	rp, err := s.requireExpectedRelayConn(host, expected)
	if err != nil {
		return out, err
	}
	s.peers.mu.Lock()
	e := s.peers.entries[host]
	var method string
	if e != nil && e.ownerKind == "relay" && e.ownerConn == rp.conn && e.status == "online" {
		for _, v := range e.locations {
			if !v.RelayActions || !v.Live {
				continue
			}
			if verb == "focus-session" {
				if v.Mux != "rex" || v.WindowID == "" || !slices.Contains(v.Agents, host+"/"+value) {
					continue
				}
				if method != "" {
					s.peers.mu.Unlock()
					return out, fmt.Errorf("%w: multiple live Rex Locations for Session %q", ErrAmbiguousID, value)
				}
				loc = locationFromView(v)
			} else if v.Instance != loc.Instance || !(verb == "create" && loc.WindowID == "" && (loc.SessionID == "" || v.SessionID == loc.SessionID) ||
				v.SessionID == loc.SessionID && v.WindowID == loc.WindowID) {
				continue
			}
			switch v.Mux {
			case "tern":
				method = peerlink.MethodTernLocation
			case "rex":
				method = peerlink.MethodRexLocation
			}
		}
	}
	s.peers.mu.Unlock()
	if method == "" {
		return out, fmt.Errorf("%w: refresh the live Location on %s", ErrInvalidInput, host)
	}
	target := toTargetLocation(loc)
	req := peerlink.LocationReq{Location: *toPeerLinkLocation(&target, host), Verb: verb, Value: value}
	// Old connectors performed raw Location edits without checking AX
	// clients. Require the guarded verb, never retry with a legacy edit.
	if verb != "create" {
		req.Verb = "native-" + verb
	}
	rctx, cancel := context.WithTimeout(ctx, peerActionTimeout)
	defer cancel()
	if err := rp.conn.Call(rctx, method, req, &out); err != nil {
		return out, mapRelayErr(verb+" Location", host, err)
	}
	if verb == "create" && (out.Location.Instance != req.Location.Instance || out.Location.SessionID == "" ||
		(loc.SessionID != "" && (out.Location.SessionID != loc.SessionID || out.Location.WindowID == ""))) {
		return out, fmt.Errorf("peer did not confirm the requested Location; refresh before retrying")
	}
	return out, nil
}

// LocalRelayLocation handles one hop only. For legacy tern/rex methods it
// requires the connector's exact native address form; for MethodLocation it
// supports any active local multiplexer backend while enforcing [peer_policy].
func (s *Service) LocalRelayLocation(ctx context.Context, method string, req peerlink.LocationReq) (peerlink.LocationRes, error) {
	var out peerlink.LocationRes
	if err := ctx.Err(); err != nil {
		return out, err
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return out, err
	}
	rawVerb := strings.ToLower(strings.TrimSpace(req.Verb))
	verb := strings.TrimPrefix(rawVerb, "native-")
	neededScope := ScopeLocationWrite
	if verb == "focus" || verb == "focus-session" {
		neededScope = ScopeSessionInteract
	}
	if err := requirePeerPolicyScope(cfg, neededScope); err != nil {
		return out, err
	}
	if method == peerlink.MethodLocation {
		return s.localGenericLocation(ctx, cfg, m, req, verb)
	}
	loc := fromPeerLinkLocation(&req.Location, "").ToMux()
	owner, raw, wrapped := mux.UnwrapLocation(loc)
	backend := mux.BackendName(m, cfg)
	var name string
	switch method {
	case peerlink.MethodTernLocation:
		name = "tern"
	case peerlink.MethodRexLocation:
		name = "rex"
	default:
		return out, fmt.Errorf("%w: unsupported Location method", ErrInvalidInput)
	}
	if !strings.HasPrefix(raw.Instance, name+":") || strings.Contains(raw.Instance, "::") ||
		!(backend == "composite" && wrapped && owner == name || backend == name && !wrapped) {
		return out, fmt.Errorf("%w: expected a local %s Location", ErrInvalidInput, name)
	}
	req.Verb = verb
	local := LocalLocations{Config: cfg, Mux: m}
	switch req.Verb {
	case "focus-session":
		if name != "rex" || !loc.IsTarget() || !validPeerSessionID(req.Value) {
			return out, fmt.Errorf("%w: select a live Rex Session", ErrInvalidInput)
		}
		if _, managed := broker.Lookup(req.Value); managed {
			return out, managedFocusError(req.Value)
		}
		p, err := discoverSessionPane(m, s.indexFn(cfg), cfg.HarnessNames(), req.Value)
		if err != nil {
			return out, err
		}
		if isManagedClient(p) {
			return out, managedFocusError(req.Value)
		}
		if p.ID == "" || p.Dead || p.Shell() || p.Location.Key() != loc.Key() ||
			!adopt.IsNativeID(req.Value) && p.SessionID != req.Value {
			return out, fmt.Errorf("%w: Rex Session changed; refresh before focusing", ErrNotFound)
		}
		out.PaneID = p.ID
		return out, m.Focus(p.ID)
	case "focus":
		out.PaneID, err = local.Focus(loc)
	case "create":
		if loc.WindowID != "" {
			return out, fmt.Errorf("%w: select a %s session for a new %s", ErrInvalidInput, name, mux.Controls(name).ChildName)
		}
		loc.Session = "" // never resolve a parent by a forwarded label
		var created mux.Location
		created, err = mux.CreateLocation(m, loc, req.Value)
		if err == nil {
			result := toTargetLocation(created)
			out.Location = *toPeerLinkLocation(&result, "")
		}
	case "left", "right":
		if !mux.Controls(name).Reorder || !loc.IsTarget() {
			return out, fmt.Errorf("%w: select a reorderable Location", ErrInvalidInput)
		}
		fallthrough
	case "rename", "close":
		if loc.SessionID == "" {
			return out, fmt.Errorf("%w: select a live Location", ErrInvalidInput)
		}
		err = local.Change("", loc, req.Verb, req.Value, mux.Location{})
	default:
		return out, fmt.Errorf("%w: unsupported %s Location action", ErrInvalidInput, name)
	}
	if err == nil {
		s.NotifyRefresh()
	}
	return out, err
}

func normalizePeerLocationForBackend(backend string, loc mux.Location) mux.Location {
	if backend == "zellij" {
		if loc.Instance == "mux" || loc.Instance == "zellij" || loc.Instance == "tmux" {
			loc.Instance = ""
		}
	}
	return loc
}

func validateLocalWireLocationFields(loc peerlink.TargetLocation) error {
	for _, raw := range []string{loc.Instance, loc.SessionID, loc.Session, loc.WindowID, loc.Window, loc.DisplayPath} {
		if !noControlChars(raw) {
			return fmt.Errorf("%w: invalid location field", ErrInvalidInput)
		}
	}
	if _, raw, wrapped := mux.UnwrapLocation(fromPeerLinkLocation(&loc, "").ToMux()); wrapped && strings.Contains(raw.Instance, "::") {
		return fmt.Errorf("%w: multi-hop location address is not allowed", ErrInvalidInput)
	}
	return nil
}

func (s *Service) localGenericLocation(ctx context.Context, cfg config.Config, m mux.Multiplexer, req peerlink.LocationReq, verb string) (peerlink.LocationRes, error) {
	var out peerlink.LocationRes
	if m == nil || !m.Active() {
		return out, ErrNoMux
	}
	if !noControlChars(req.Mux) || !noControlChars(req.Value) {
		return out, fmt.Errorf("%w: invalid location request", ErrInvalidInput)
	}
	if err := validateLocalWireLocationFields(req.Location); err != nil {
		return out, err
	}
	if err := validateLocalWireLocationFields(req.Dest); err != nil {
		return out, err
	}
	backend := mux.BackendName(m, cfg)
	active := activeLocalMuxMembers(m, cfg)
	reqMux := strings.TrimSpace(req.Mux)
	loc := fromPeerLinkLocation(&req.Location, "").ToMux()
	dest := fromPeerLinkLocation(&req.Dest, "").ToMux()
	local := LocalLocations{Config: cfg, Mux: m}

	var err error
	switch verb {
	case "focus-session":
		if !loc.IsTarget() || !validPeerSessionID(req.Value) {
			return out, fmt.Errorf("%w: select a live Rex Session", ErrInvalidInput)
		}
		if _, raw, _ := mux.UnwrapLocation(loc); !strings.HasPrefix(raw.Instance, "rex:") {
			return out, fmt.Errorf("%w: focus-session requires a live Rex Location", ErrInvalidInput)
		}
		if _, managed := broker.Lookup(req.Value); managed {
			return out, managedFocusError(req.Value)
		}
		p, dErr := discoverSessionPane(m, s.indexFn(cfg), cfg.HarnessNames(), req.Value)
		if dErr != nil {
			return out, dErr
		}
		if isManagedClient(p) {
			return out, managedFocusError(req.Value)
		}
		if p.ID == "" || p.Dead || p.Shell() || p.Location.Key() != loc.Key() ||
			!adopt.IsNativeID(req.Value) && p.SessionID != req.Value {
			return out, fmt.Errorf("%w: Rex Session changed; refresh before focusing", ErrNotFound)
		}
		out.PaneID = p.ID
		return out, m.Focus(p.ID)

	case "focus":
		loc = normalizePeerLocationForBackend(backend, loc)
		out.PaneID, err = local.Focus(loc)

	case "create":
		if loc.WindowID != "" {
			return out, fmt.Errorf("%w: select a parent Location to create a child Location", ErrInvalidInput)
		}
		name := req.Value
		if strings.TrimSpace(name) == "" {
			return out, fmt.Errorf("%w: location name is required", ErrInvalidInput)
		}
		if loc.SessionID == "" {
			if strings.Contains(name, "::") {
				explicitMux, literalName, _, specErr := axql.ParseLocationSpec(name)
				if specErr != nil {
					return out, fmt.Errorf("%w: %v", ErrInvalidInput, specErr)
				}
				if reqMux != "" && reqMux != explicitMux {
					return out, fmt.Errorf("%w: conflicting Client %q and %q", ErrInvalidInput, reqMux, explicitMux)
				}
				reqMux = explicitMux
				name = literalName
			}
			owner, raw, wrapped := mux.UnwrapLocation(loc)
			if wrapped {
				if reqMux != "" && reqMux != owner {
					return out, fmt.Errorf("%w: conflicting Client %q and %q", ErrInvalidInput, reqMux, owner)
				}
				reqMux = owner
				if backend != "composite" {
					loc.Instance = raw.Instance
				}
			}
			if backend == "composite" {
				if reqMux != "" {
					if !slices.Contains(active, reqMux) {
						return out, fmt.Errorf("%w: Client %q is not active (active: %s)", ErrInvalidInput, reqMux, strings.Join(active, ", "))
					}
					if !wrapped {
						loc.Instance = reqMux + "::" + loc.Instance
					}
				} else if len(active) == 1 {
					if !wrapped {
						loc.Instance = active[0] + "::" + loc.Instance
					}
				} else if len(active) == 0 {
					return out, ErrNoMux
				} else {
					return out, fmt.Errorf("%w: multiple active Clients (%s); set the mux field to the Client type or use <client>::<name>", ErrInvalidInput, strings.Join(active, ", "))
				}
			} else {
				if reqMux != "" && reqMux != backend {
					return out, fmt.Errorf("%w: Client %q is not active (active: %s)", ErrInvalidInput, reqMux, backend)
				}
				loc = normalizePeerLocationForBackend(backend, loc)
			}
			loc.Session = "" // never resolve empty parent by forwarded label
		} else {
			if owner, _, wrapped := mux.UnwrapLocation(loc); wrapped {
				if reqMux != "" && reqMux != owner {
					return out, fmt.Errorf("%w: conflicting Client %q and %q", ErrInvalidInput, reqMux, owner)
				}
			} else if reqMux != "" {
				if backend == "composite" {
					if !slices.Contains(active, reqMux) {
						return out, fmt.Errorf("%w: Client %q is not active", ErrInvalidInput, reqMux)
					}
					loc.Instance = reqMux + "::" + loc.Instance
				} else if reqMux != backend {
					return out, fmt.Errorf("%w: Client %q is not active (active: %s)", ErrInvalidInput, reqMux, backend)
				}
			}
			loc = normalizePeerLocationForBackend(backend, loc)
		}
		var created mux.Location
		created, err = local.Create(loc, name)
		if err == nil {
			result := toTargetLocation(created)
			out.Location = *toPeerLinkLocation(&result, "")
		}

	case "rename", "close", "move", "swap", "left", "right":
		if loc.SessionID == "" {
			return out, fmt.Errorf("%w: select a live Location", ErrInvalidInput)
		}
		if (verb == "move" || verb == "swap") && dest.SessionID == "" {
			return out, fmt.Errorf("%w: destination Location is required for %s", ErrInvalidInput, verb)
		}
		loc = normalizePeerLocationForBackend(backend, loc)
		if dest != (mux.Location{}) {
			dest = normalizePeerLocationForBackend(backend, dest)
		}
		err = local.Change("", loc, verb, req.Value, dest)

	default:
		return out, fmt.Errorf("%w: unsupported Location action %q", ErrInvalidInput, req.Verb)
	}
	if err == nil {
		s.NotifyRefresh()
	}
	return out, err
}

func validateRelayDestination(host string, loc *TargetLocation) error {
	if loc != nil && loc.Instance != "" && !strings.HasPrefix(loc.Instance, host+"::") {
		return fmt.Errorf("%w: Location does not belong to host %q", ErrInvalidInput, host)
	}
	return nil
}

func relayCloseHandle(conn *peerlink.Conn, method string, req any) {
	cctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	_ = conn.Call(cctx, method, req, nil)
	cancel()
}

func relayCallOn[Res any](ctx context.Context, rp *relayPeer, host string, timeout time.Duration, method, action string, req any) (Res, error) {
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var res Res
	if err := rp.conn.Call(rctx, method, req, &res); err != nil {
		return res, mapRelayErr(action, host, err)
	}
	return res, nil
}

func (s *Service) relayDoPinned(ctx context.Context, host string, expected *peerlink.Conn, timeout time.Duration, method, action string, req any) error {
	rp, err := s.requireExpectedRelayConn(host, expected)
	if err != nil {
		return err
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return mapRelayErr(action, host, rp.conn.Call(rctx, method, req, nil))
}

func relayPushChunks(host, action string, data []byte, sendChunk func([]byte) error, abort func()) error {
	for off := 0; off < len(data); off += peerlink.TransferChunkCap {
		end := min(off+peerlink.TransferChunkCap, len(data))
		if err := sendChunk(data[off:end]); err != nil {
			abort()
			return mapRelayErr(action, host, err)
		}
	}
	return nil
}

func relayPullChunks(host, action string, initial []byte, eof bool, maxBytes, expectedBytes int64, initLimitMsg, chunkLimitMsg, truncMsg string, nextChunk func() ([]byte, bool, error)) ([]byte, error) {
	var buf bytes.Buffer
	check := func(n int, msg string) error {
		next := int64(buf.Len()) + int64(n)
		if next > maxBytes || (expectedBytes >= 0 && next > expectedBytes) {
			return fmt.Errorf("%w: %s", ErrInvalidInput, msg)
		}
		return nil
	}
	if err := check(len(initial), initLimitMsg); err != nil {
		return nil, err
	}
	if len(initial) > 0 {
		buf.Write(initial)
	}
	for !eof {
		chunk, done, err := nextChunk()
		if err != nil {
			return nil, mapRelayErr(action, host, err)
		}
		if err := check(len(chunk), chunkLimitMsg); err != nil {
			return nil, err
		}
		if len(chunk) > 0 {
			buf.Write(chunk)
		}
		if done {
			break
		}
		if len(chunk) == 0 {
			return nil, fmt.Errorf("%s on %s: %s", action, host, truncMsg)
		}
	}
	return buf.Bytes(), nil
}

func isUnknownRPCMethod(err error) bool {
	var re *peerlink.RPCError
	return errors.As(err, &re) && strings.Contains(re.Message, "unknown rpc method")
}

func (s *Service) relayLaunch(ctx context.Context, cfg config.Config, host string, opts LaunchOptions) (LaunchResult, *peerlink.Conn, error) {
	rp, err := s.requireRelayConn(host)
	if err != nil {
		return LaunchResult{}, nil, err
	}
	hName := cmp.Or(strings.TrimSpace(opts.Harness), cfg.DefaultHarness)
	if strings.EqualFold(hName, "shell") {
		return LaunchResult{}, nil, fmt.Errorf("%w: plain shell launch is only supported on local Locations; choose an agent harness for remote hosts", ErrInvalidInput)
	}
	if err := validateRelayDestination(host, opts.Location); err != nil {
		return LaunchResult{}, nil, err
	}
	res, err := relayCallOn[peerlink.LaunchRes](ctx, rp, host, peerLaunchTimeout, peerlink.MethodLaunch, "launch peer Session", peerlink.LaunchReq{
		Harness:  hName,
		Dir:      strings.TrimSpace(opts.Dir),
		Model:    strings.TrimSpace(opts.Model),
		Yolo:     opts.Yolo,
		Args:     opts.Args,
		Target:   strings.TrimSpace(opts.Target),
		Location: toPeerLinkLocation(opts.Location, host),
		Focus:    opts.Focus,
	})
	if err != nil {
		return LaunchResult{}, nil, err
	}
	if !validPeerSessionID(res.ID) {
		return LaunchResult{}, nil, fmt.Errorf("launch peer Session on %s: invalid returned Session id %q", host, res.ID)
	}
	return LaunchResult{
		ID:              res.ID,
		Host:            host,
		ManagedLaunchID: res.ManagedLaunchID, ManagedRunID: res.ManagedRunID,
		Harness:  cmp.Or(res.Harness, hName),
		Format:   res.Format,
		Dir:      cmp.Or(res.Dir, strings.TrimSpace(opts.Dir)),
		PaneID:   "remote:" + host + "/" + res.ID,
		Location: fromPeerLinkLocation(res.Location, host),
	}, rp.conn, nil
}

func (s *Service) relayResume(ctx context.Context, host, id string, opts ResumeOptions, expectedConn *peerlink.Conn) error {
	if err := validateRelayDestination(host, opts.Location); err != nil {
		return err
	}
	return s.relayDoPinned(ctx, host, expectedConn, peerActionTimeout, peerlink.MethodResume, "resume peer Session", peerlink.ResumeReq{
		SessionID:     id,
		Model:         strings.TrimSpace(opts.Model),
		Yolo:          opts.Yolo,
		Args:          strings.TrimSpace(opts.Args),
		Target:        strings.TrimSpace(opts.Target),
		Location:      toPeerLinkLocation(opts.Location, host),
		NoFocus:       opts.NoFocus,
		RestoreTarget: opts.RestoreTarget,
	})
}

func (s *Service) relayKill(ctx context.Context, host, id string, expectedConn *peerlink.Conn) error {
	return s.relayDoPinned(ctx, host, expectedConn, peerActionTimeout, peerlink.MethodKill, "kill peer Session", peerlink.KillReq{SessionID: id})
}

func (s *Service) relayUpdateMeta(ctx context.Context, host, id string, patch MetaPatch, expectedConn *peerlink.Conn) error {
	return s.relayDoPinned(ctx, host, expectedConn, peerActionTimeout, peerlink.MethodSetMeta, "update peer Session metadata", peerlink.SetMetaReq{
		SessionID:    id,
		Name:         patch.Name,
		Group:        patch.Group,
		AddLabels:    patch.AddLabels,
		RemoveLabels: patch.RemoveLabels,
		Archived:     patch.Archived,
	})
}

func (s *Service) relaySetPermissions(ctx context.Context, host, id, mode string, expectedConn *peerlink.Conn) error {
	return s.relayDoPinned(ctx, host, expectedConn, peerActionTimeout, peerlink.MethodSetPermissions, "update peer Session permissions", peerlink.SetPermissionsReq{
		SessionID: id,
		Mode:      mode,
	})
}

func (s *Service) relaySearchHost(ctx context.Context, host, query string, limit int) ([]SearchHit, error) {
	rp, err := s.requireRelayConn(host)
	if err != nil {
		return nil, err
	}
	res, err := relayCallOn[peerlink.SearchRes](ctx, rp, host, peerFetchTimeout, peerlink.MethodSearch, "search peer Sessions", peerlink.SearchReq{Query: query, Limit: limit})
	if err != nil {
		return nil, err
	}
	out := make([]SearchHit, 0, len(res.Hits))
	for _, h := range res.Hits {
		if !validPeerSessionID(h.ID) {
			continue
		}
		out = append(out, SearchHit{
			ID: h.ID, Host: host, Harness: h.Harness, Title: h.Title, Name: h.Name, Dir: h.Dir,
			Matches: max(1, h.Matches), Lines: h.Lines,
		})
	}
	return out, nil
}

func (s *Service) relayCheckHost(ctx context.Context, host string) HostCheckResult {
	rp := s.relay.get(host)
	if rp == nil {
		return HostCheckResult{Host: host, Online: false, Error: "host is offline"}
	}
	start := time.Now()
	res, err := relayCallOn[peerlink.CheckRes](ctx, rp, host, remoteProbeTimeout, peerlink.MethodCheck, "check host", nil)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		return HostCheckResult{Host: host, Online: false, LatencyMS: latency, Error: err.Error()}
	}
	return HostCheckResult{
		Host: host, NodeID: cmp.Or(res.NodeID, rp.nodeID), Online: true, LatencyMS: latency,
		OS: res.OS, Shell: res.Shell, Home: res.Home, Harnesses: res.Harnesses,
		RecentDirs: res.RecentDirs, RecentDirsByHarness: res.RecentDirsByHarness, RecentModelsByHarness: res.RecentModelsByHarness,
	}
}

func (s *Service) relayBrowseDirs(ctx context.Context, host, query string) HostDirsResult {
	rp := s.relay.get(host)
	if rp == nil {
		return HostDirsResult{Host: host, Online: false, Prefix: query, Dirs: []string{}, Error: "host is offline"}
	}
	res, err := relayCallOn[peerlink.DirsRes](ctx, rp, host, remoteProbeTimeout, peerlink.MethodDirs, "browse dirs", peerlink.DirsReq{Prefix: query})
	if err != nil {
		return HostDirsResult{Host: host, Online: false, Prefix: query, Dirs: []string{}, Error: err.Error()}
	}
	dirs := res.Dirs
	if dirs == nil {
		dirs = []string{}
	}
	return HostDirsResult{Host: host, Online: true, Home: res.Home, Prefix: res.Prefix, Exists: res.Exists, Dirs: dirs, RecentDirs: res.RecentDirs}
}

func sanitizePortableConversation(conv convert.Conversation) convert.Conversation {
	return convert.Conversation{
		Source: session.Session{
			Details: session.Details{
				Harness: conv.Source.Harness, Dir: conv.Source.Dir, Model: conv.Source.Model,
				Name: conv.Source.Name, Title: conv.Source.Title, Last: conv.Source.Last,
			},
			Format: conv.Source.Format,
		},
		PiEntries: conv.PiEntries, Messages: conv.Messages, Losses: conv.Losses, Notes: conv.Notes,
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
		if isUnknownRPCMethod(err) {
			var legacy peerlink.ExportIRRes
			if lErr := rp.conn.Call(rctx, peerlink.MethodExportIR, peerlink.ExportIRReq{SessionID: id}, &legacy); lErr != nil {
				return convert.Conversation{}, nil, mapRelayErr("export peer Session", host, lErr)
			}
			return sanitizePortableConversation(legacy.Conversation), rp.conn, nil
		}
		return convert.Conversation{}, nil, mapRelayErr("export peer Session", host, err)
	}
	limitMsg := fmt.Sprintf("peer transcript exceeds %d MiB fork limit", maxForkIRBytes>>20)
	if beginRes.Size < 0 || beginRes.Size > maxForkIRBytes {
		if beginRes.HandleID != "" {
			relayCloseHandle(rp.conn, peerlink.MethodExportIRClose, peerlink.ExportIRCloseReq{HandleID: beginRes.HandleID})
		}
		return convert.Conversation{}, nil, fmt.Errorf("%w: %s", ErrInvalidInput, limitMsg)
	}
	if beginRes.HandleID != "" && !beginRes.EOF {
		defer relayCloseHandle(rp.conn, peerlink.MethodExportIRClose, peerlink.ExportIRCloseReq{HandleID: beginRes.HandleID})
	}
	raw, err := relayPullChunks(host, "export peer Session", beginRes.Data, beginRes.EOF || beginRes.HandleID == "", maxForkIRBytes, -1, limitMsg, limitMsg, "truncated transfer", func() ([]byte, bool, error) {
		var chunk peerlink.ExportIRChunkRes
		err := rp.conn.Call(rctx, peerlink.MethodExportIRChunk, peerlink.ExportIRChunkReq{
			HandleID: beginRes.HandleID, Limit: peerlink.TransferChunkCap,
		}, &chunk)
		return chunk.Data, chunk.EOF, err
	})
	if err != nil {
		return convert.Conversation{}, nil, err
	}
	if beginRes.Size > 0 && int64(len(raw)) != beginRes.Size {
		return convert.Conversation{}, nil, fmt.Errorf("export peer Session on %s: incomplete transfer (%d/%d bytes)", host, len(raw), beginRes.Size)
	}
	var conv convert.Conversation
	if err := json.Unmarshal(raw, &conv); err != nil {
		return convert.Conversation{}, nil, fmt.Errorf("export peer Session on %s: decode transcript: %w", host, err)
	}
	return sanitizePortableConversation(conv), rp.conn, nil
}

// Older connectors accept both write RPCs but silently ignore allow_loss.
// Only the destination connection's hello can authorize a strict fork.
func (rp *relayPeer) checkForkLossPolicy(allowLoss *bool) error {
	if !rp.cap.StrictFork && !forkAllowsLoss(allowLoss) {
		return fmt.Errorf("%w: peer %s cannot enforce a strict fork; upgrade its connector", ErrInvalidInput, rp.name)
	}
	return nil
}

func (s *Service) relayForkLocal(ctx context.Context, host, id string, req peerlink.ImportIRReq, expected *peerlink.Conn) (ForkResult, error) {
	rp, err := s.requireExpectedRelayConn(host, expected)
	if err != nil {
		return ForkResult{}, err
	}
	if err := rp.checkForkLossPolicy(req.AllowLoss); err != nil {
		return ForkResult{}, err
	}
	res, err := relayCallOn[peerlink.ImportIRRes](ctx, rp, host, forkTransferTimeout, peerlink.MethodForkLocal, "fork Session", peerlink.ForkLocalReq{
		SessionID: id, Destination: req.Begin(0),
	})
	if err != nil {
		return ForkResult{}, err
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
	if err := rp.checkForkLossPolicy(req.AllowLoss); err != nil {
		return ForkResult{}, nil, err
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
		if forkAllowsLoss(req.AllowLoss) && isUnknownRPCMethod(err) {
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
	abort := func() {
		relayCloseHandle(rp.conn, peerlink.MethodImportIRAbort, peerlink.ImportIRAbortReq{TransferID: beginRes.TransferID})
	}
	if err := relayPushChunks(host, "import peer Session", payload, func(chunk []byte) error {
		return rp.conn.Call(rctx, peerlink.MethodImportIRChunk, peerlink.ImportIRChunkReq{TransferID: beginRes.TransferID, Data: chunk}, nil)
	}, abort); err != nil {
		return ForkResult{}, nil, err
	}
	var res peerlink.ImportIRRes
	if err := rp.conn.Call(rctx, peerlink.MethodImportIRCommit, peerlink.ImportIRCommitReq{TransferID: beginRes.TransferID}, &res); err != nil {
		abort()
		return ForkResult{}, nil, mapRelayErr("import peer Session", host, err)
	}
	return relayForkResult(host, req, res), rp.conn, nil
}

func relayForkResult(host string, req peerlink.ImportIRReq, res peerlink.ImportIRRes) ForkResult {
	return ForkResult{
		ID: res.ID, Key: host + "/" + res.ID, Host: host,
		Harness: cmp.Or(res.Harness, req.Harness), Dir: cmp.Or(res.Dir, req.Dir),
		Model: cmp.Or(res.Model, req.Model), Name: cmp.Or(res.Name, req.Name),
		Messages: res.Messages, Launched: res.Launched, LaunchError: res.LaunchError,
		PaneID: res.PaneID, Location: fromPeerLinkLocation(res.Location, host),
		Losses: res.Losses, Notes: res.Notes,
	}
}

func (s *Service) relaySaveAttachments(ctx context.Context, host, remoteID string, batch []AttachmentUpload, expectedConn *peerlink.Conn) ([]AttachmentResult, error) {
	rp, err := s.requireExpectedRelayConn(host, expectedConn)
	if err != nil {
		return nil, err
	}
	results := make([]AttachmentResult, 0, len(batch))
	for _, item := range batch {
		att, err := func() (peerlink.AttachmentResult, error) {
			rctx, cancel := context.WithTimeout(ctx, peerUploadTimeout)
			defer cancel()
			var beginRes peerlink.UploadBeginRes
			if err := rp.conn.Call(rctx, peerlink.MethodUploadBegin, peerlink.UploadBeginReq{
				SessionID: remoteID, Name: item.Name, MIME: item.MIME, Size: int64(len(item.Data)),
			}, &beginRes); err != nil {
				return peerlink.AttachmentResult{}, mapRelayErr("upload attachment", host, err)
			}
			abort := func() {
				cancel()
				relayCloseHandle(rp.conn, peerlink.MethodUploadAbort, peerlink.UploadAbortReq{UploadID: beginRes.UploadID})
			}
			if err := relayPushChunks(host, "upload attachment", item.Data, func(chunk []byte) error {
				return rp.conn.Call(rctx, peerlink.MethodUploadChunk, peerlink.UploadChunkReq{UploadID: beginRes.UploadID, Data: chunk}, nil)
			}, abort); err != nil {
				return peerlink.AttachmentResult{}, err
			}
			var att peerlink.AttachmentResult
			if err := rp.conn.Call(rctx, peerlink.MethodUploadCommit, peerlink.UploadCommitReq{UploadID: beginRes.UploadID}, &att); err != nil {
				abort()
				return peerlink.AttachmentResult{}, mapRelayErr("upload attachment", host, err)
			}
			return att, nil
		}()
		if err != nil {
			return nil, err
		}
		results = append(results, AttachmentResult(att))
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
	return seekBounded(&r.pos, r.size, offset, whence)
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
			relayCloseHandle(rp.conn, peerlink.MethodMediaClose, peerlink.MediaCloseReq{HandleID: openRes.HandleID})
		}
		return nil, fmt.Errorf("%w: media file exceeds %d MiB limit", ErrInvalidInput, MaxMediaBytes>>20)
	}
	safeName := path.Base(cleanReq)
	if rasterMIME(mediaMIME) && rasterMIME(openRes.ContentType) {
		mediaMIME = openRes.ContentType
	}
	if opts.MetaOnly {
		return &MediaFile{
			Name: safeName, ContentType: mediaMIME, Kind: kind, ModTime: openRes.ModTime, Size: openRes.Size,
			Reader: &relaySliceReadSeeker{size: openRes.Size},
		}, nil
	}
	sliceStart, expectedBytes := int64(0), openRes.Size
	if opts.HasRange && openRes.Size > 0 {
		start := max(opts.RangeStart, 0)
		end := opts.RangeEnd
		if end < 0 || end >= openRes.Size {
			end = openRes.Size - 1
		}
		if start > end || start >= openRes.Size {
			sliceStart, expectedBytes = openRes.Size, 0
		} else {
			sliceStart, expectedBytes = start, end-start+1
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
		defer relayCloseHandle(rp.conn, peerlink.MethodMediaClose, peerlink.MediaCloseReq{HandleID: openRes.HandleID})
	}
	limit := peerlink.TransferChunkCap
	if opts.Thumbnail {
		limit = peerlink.MediaChunkSize
	}
	data, err := relayPullChunks(host, "read peer media", openRes.Data, openRes.EOF || openRes.HandleID == "", MaxMediaBytes, expectedBytes,
		"peer media response exceeds expected size", "peer media response exceeds size limit", "truncated stream", func() ([]byte, bool, error) {
			var chunk peerlink.MediaReadRes
			err := rp.conn.Call(rctx, peerlink.MethodMediaRead, peerlink.MediaReadReq{HandleID: openRes.HandleID, Limit: limit}, &chunk)
			return chunk.Data, chunk.EOF, err
		})
	if err != nil {
		return nil, err
	}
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
		Name: safeName, ContentType: mediaMIME, Kind: kind, ModTime: openRes.ModTime, Size: openRes.Size,
		Reader: &relaySliceReadSeeker{size: openRes.Size, sliceStart: sliceStart, slice: data},
	}, nil
}

func (s *Service) OpenRelayPTY(ctx context.Context, plan TerminalPlan, cols, rows uint16) (*peerlink.PTYStream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := checkTerminalPlanCapabilities(ctx, plan); err != nil {
		return nil, err
	}
	cfg, err := s.loadCfg()
	if err != nil {
		return nil, err
	}
	r, peer, err := s.resolvePeerRouteInfo(cfg, plan.SessionID, checkPeerControl)
	if err != nil {
		return nil, err
	}
	expected, _ := plan.peerRelayConn.(*peerlink.Conn)
	if !peer || !r.relay || r.conn != expected || r.host+"/"+r.id != plan.SessionID {
		return nil, fmt.Errorf("%w: relay Session changed before attach", ErrNotFound)
	}
	rp, err := s.requireExpectedRelayConn(r.host, expected)
	if err != nil {
		return nil, err
	}
	st, err := rp.conn.OpenPTY(ctx, peerlink.PTYOpenReq{
		SessionID:  r.id,
		RunID:      plan.RunID,
		Cols:       cols,
		Rows:       rows,
		Yolo:       plan.Options.Yolo,
		Args:       plan.Options.Args,
		HideStatus: plan.Options.HideStatus,
		AttachOnly: plan.Options.AttachOnly,
	})
	if err != nil {
		return nil, mapRelayErr("open terminal", r.host, err)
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
	harnesses := configuredHarnessNames(cfg)
	sessions := make([]wire.Session, 0, len(snap.Sessions))
	// Native pane handles are deliberately absent from persisted Location
	// history. Use observed live ownership, including pre-transcript Sessions.
	liveByLoc := map[string][]string{}
	for _, sv := range snap.Sessions {
		if sv.NonAgent || sv.Host != "" || sv.ID == "" || strings.Contains(sv.ID, "/") {
			continue
		}
		if sv.State == state.Live {
			for _, key := range sv.LocationKeys {
				liveByLoc[key] = append(liveByLoc[key], sv.ID)
			}
			if !sv.Managed && sv.LocationKey != "" && !slices.Contains(sv.LocationKeys, sv.LocationKey) {
				liveByLoc[sv.LocationKey] = append(liveByLoc[sv.LocationKey], sv.ID)
			}
		}
		rt := state.Runtime{
			State:        sv.State,
			Activity:     sv.Activity,
			DirExists:    sv.DirExists,
			Yolo:         sv.Yolo,
			YoloPending:  sv.YoloPending,
			YoloError:    sv.YoloError,
			Waiting:      sv.Waiting,
			Done:         sv.Done,
			Failed:       sv.Failed,
			TerminalAt:   sv.TerminalAt,
			StoppedAt:    sv.StoppedAt,
			ManagedRunID: sv.ManagedRunID,
		}
		sessions = append(sessions, wire.Session{
			Details:         sv.Details,
			Managed:         sv.Managed,
			LocationKeys:    sv.LocationKeys,
			ManagedLaunchID: sv.ManagedLaunchID,
			Runtime:         rt,
			Format:          sv.Format,
			Lifecycle:       state.Lifecycle(rt),
			Ephemeral:       state.Ephemeral(sv.Parent),
			IdleSince:       sv.Last,
			LastOpened:      sv.LastOpened,
			ViewPaneID:      sv.viewPaneID,
			ObservedOnly:    sv.ObservedOnly,

			PreferredLocationKey: sv.PreferredLocationKey,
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
	peerCaps, peerCapsErr := cfg.PeerPolicy.EffectiveCapabilities()
	if peerCapsErr != nil {
		peerCaps = Capabilities{}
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
			AxVersion:       build.Version,
			WireVersion:     wire.SchemaVersion,
			AgentFeed:       broker.Available(),
			StageDraft:      broker.Available(),
			Harnesses:       harnesses,
			OS:              runtime.GOOS,
			Shell:           cmp.Or(cfg.Shell, strings.Join(shell.Prefix(), " ")),
			Mux:             mux.BackendName(m, cfg),
			Headless:        m == nil || !m.Active(),
			TernLocations:   peerCaps.Has(ScopeLocationWrite) && slices.Contains(snap.ActiveMuxes, "tern"),
			RexLocations:    peerCaps.Has(ScopeLocationWrite) && slices.Contains(snap.ActiveMuxes, "rex"),
			RemoteLocations: peerCaps.Has(ScopeLocationWrite),
			RemoteAXQL:      true,
			AXQLSchema:      wire.AXQLSchemaVersion,
			PeerScopes:      peerCaps.Scopes(),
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
	writeRes, err := convert.Write(conv, dstHarness, forkAllowsLoss(req.AllowLoss))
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
	if err := checkForkSource(sess.ID, sess); err != nil {
		return convert.Conversation{}, err
	}
	srcH, _ := lookupHarness(cfg.Harnesses, sess.Harness)
	dst, _ := lookupHarness(cfg.Harnesses, localDestination)
	conv, err := convert.LoadForForkTo(cfg, cmp.Or(srcH.Format, sess.Format, sess.Harness), sess, dst.Format)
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
	localHarnesses := configuredHarnessNames(cfg)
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
			ci.NodeID = cmp.Or(rp.nodeID, ci.NodeID)
			applyCapabilityToConnection(&ci, rp.cap)
		}
		if s.peers != nil {
			s.peers.mu.Lock()
			if e := s.peers.entries[name]; e != nil {
				ci.NodeID = cmp.Or(e.nodeID, ci.NodeID)
				if !e.lastFetched.IsZero() {
					ci.LastSeen = e.lastFetched
				}
				if e.capability != nil {
					applyCapabilityToConnection(&ci, *e.capability)
				}
			}
			s.peers.mu.Unlock()
		}
		out = append(out, ci)
	}
	return out, nil
}

func applyCapabilityToConnection(ci *ConnectionInfo, cap wire.Capability) {
	ci.OS = cmp.Or(cap.OS, ci.OS)
	ci.AxVersion = cmp.Or(cap.AxVersion, ci.AxVersion)
	ci.Mux = cmp.Or(cap.Mux, ci.Mux)
	if len(cap.Harnesses) > 0 {
		ci.Harnesses = slices.Clone(cap.Harnesses)
	}
}
