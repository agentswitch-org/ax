package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/wire"
)

// ErrPeerUnavailable indicates that a target peer host is offline,
// unreachable, or lacks a verified node identity.
var ErrPeerUnavailable = errors.New("peer unavailable")

var errPeerUnavailable = ErrPeerUnavailable

type remotePeerTarget struct {
	route  peerRoute
	host   config.Host
	nodeID string
	cap    *wire.Capability
}

func (s *Service) remoteLocationHost(cfg config.Config, m mux.Multiplexer, loc mux.Location) (string, bool) {
	host, rest, tagged := mux.UnwrapValue(loc.Instance)
	if !tagged || host == "" || strings.EqualFold(host, "local") {
		return "", false
	}
	if !s.hasPeerHost(cfg, host) {
		return "", false
	}
	if m != nil && m.Active() && slices.Contains(activeLocalMuxMembers(m, cfg), host) && !strings.Contains(rest, "::") {
		return "", false
	}
	return host, true
}

// ApplyCreateLocationOwner resolves the optional mux selector without losing
// an explicit host or silently changing an existing parent's owner.
func ApplyCreateLocationOwner(ctx context.Context, targetHost, muxName string, parent mux.Location, isRemote func(context.Context, mux.Location) bool) (mux.Location, bool) {
	owner := strings.TrimSpace(muxName)
	if owner == "" {
		return parent, true
	}
	if strings.Contains(owner, "::") {
		return parent, false
	}
	inst := parent.Instance
	hostPrefix := ""
	if targetHost != "" && !strings.EqualFold(targetHost, "local") {
		if rest, ok := strings.CutPrefix(inst, targetHost+"::"); ok {
			hostPrefix, inst = targetHost+"::", rest
		}
	} else if targetHost == "" && isRemote(ctx, parent) {
		if host, rest, ok := mux.UnwrapValue(inst); ok && host != "" {
			hostPrefix, inst = host+"::", rest
		}
	}
	if rest, ok := strings.CutPrefix(inst, owner+"::"); ok {
		return parent, !strings.Contains(rest, "::")
	}
	if inst != "" && (hostPrefix == "" || strings.Contains(inst, "::")) {
		return parent, false
	}
	parent.Instance = hostPrefix + owner + "::" + inst
	return parent, true
}

func requireRemoteLocationCaps(ctx context.Context, verb string) error {
	caps, ok := CapabilitiesFromContext(ctx)
	if !ok {
		return nil
	}
	actionScope := ScopeLocationWrite
	if verb == "focus" || verb == "focus-session" {
		actionScope = ScopeSessionInteract
	}
	if !caps.Has(ScopeRemoteWrite) {
		return fmt.Errorf("%w: remote location action %q requires %s scope", ErrForbidden, verb, ScopeRemoteWrite)
	}
	if !caps.Has(actionScope) {
		return fmt.Errorf("%w: location action %q requires %s scope", ErrForbidden, verb, actionScope)
	}
	return nil
}

func (s *Service) resolveRemotePeerTarget(ctx context.Context, cfg config.Config, host string, requireNodeID, forceRefreshSSH bool) (remotePeerTarget, error) {
	if s.localOnly {
		return remotePeerTarget{}, fmt.Errorf("%w: remote actions are disabled in local-only mode", ErrInvalidInput)
	}
	host = strings.TrimSpace(host)
	if !peerlink.ValidPeerName(host) {
		return remotePeerTarget{}, fmt.Errorf("%w: invalid host %q", ErrInvalidInput, host)
	}
	cfg.Hosts = hostreg.Merge(cfg.Hosts)
	if !s.hasPeerHost(cfg, host) {
		return remotePeerTarget{}, fmt.Errorf("%w: unknown host %q", ErrInvalidInput, host)
	}
	localNodeID := strings.TrimSpace(axdir.LoadOrCreateNodeID(cfg.NodeID))

	if s.isRelayHost(cfg, host) {
		rp := s.relay.get(host)
		if rp == nil {
			return remotePeerTarget{}, fmt.Errorf("%w: host %s is offline", errPeerUnavailable, host)
		}
		nodeID := strings.TrimSpace(rp.nodeID)
		if localNodeID != "" && nodeID != "" && nodeID == localNodeID {
			return remotePeerTarget{}, fmt.Errorf("%w: cannot route remote action to local node %q", ErrInvalidInput, host)
		}
		if requireNodeID && nodeID == "" {
			return remotePeerTarget{}, fmt.Errorf("%w: host %s node identity is unverified", errPeerUnavailable, host)
		}
		capCopy := rp.cap
		if s.peers != nil {
			s.peers.mu.Lock()
			if e := s.peers.entries[host]; e != nil && e.ownerKind == "relay" && e.ownerConn == rp.conn && e.capability != nil {
				capCopy = *e.capability
			}
			s.peers.mu.Unlock()
		}
		return remotePeerTarget{
			route:  peerRoute{host: host, relay: true, conn: rp.conn},
			nodeID: nodeID,
			cap:    &capCopy,
		}, nil
	}

	h, ok := findConfiguredHost(cfg, host)
	if !ok {
		return remotePeerTarget{}, fmt.Errorf("%w: unknown host %q", ErrInvalidInput, host)
	}

	readCached := func() (nodeID string, capPtr *wire.Capability, fresh bool) {
		if s.peers == nil {
			return "", nil, false
		}
		wantTarget := sshTargetKey(h)
		s.peers.mu.Lock()
		defer s.peers.mu.Unlock()
		if e := s.peers.entries[host]; e != nil && e.ownerKind == "ssh" && e.ownerTarget == wantTarget {
			nodeID = strings.TrimSpace(e.nodeID)
			if e.capability != nil {
				cp := *e.capability
				capPtr = &cp
			}
			fresh = e.status == "online" && nodeID != "" && time.Now().Before(e.nextRefresh)
		}
		return nodeID, capPtr, fresh
	}

	nodeID, capPtr, fresh := readCached()
	if !forceRefreshSSH && localNodeID != "" && nodeID != "" && nodeID == localNodeID {
		return remotePeerTarget{}, fmt.Errorf("%w: cannot route remote action to local node %q", ErrInvalidInput, host)
	}
	if forceRefreshSSH || !fresh {
		online := s.refreshPeer(ctx, h, true)
		nodeID, capPtr, _ = readCached()
		if localNodeID != "" && nodeID != "" && nodeID == localNodeID {
			return remotePeerTarget{}, fmt.Errorf("%w: cannot route remote action to local node %q", ErrInvalidInput, host)
		}
		if !online {
			return remotePeerTarget{}, fmt.Errorf("%w: host %s is offline or unreachable", errPeerUnavailable, host)
		}
	}
	if requireNodeID && nodeID == "" {
		return remotePeerTarget{}, fmt.Errorf("%w: host %s node identity is unverified", errPeerUnavailable, host)
	}
	return remotePeerTarget{
		route:  peerRoute{host: host, relay: false},
		host:   h,
		nodeID: nodeID,
		cap:    capPtr,
	}, nil
}

func (s *Service) validateRemoteLocationArg(cfg config.Config, targetHost string, loc mux.Location) (peerlink.TargetLocation, error) {
	for _, raw := range []string{loc.Instance, loc.SessionID, loc.Session, loc.WindowID, loc.Window} {
		if !noControlChars(raw) {
			return peerlink.TargetLocation{}, fmt.Errorf("%w: invalid location field", ErrInvalidInput)
		}
	}
	if loc.Instance != "" {
		if prefix, rest, ok := strings.Cut(loc.Instance, "::"); ok {
			if prefix == targetHost {
				if _, inner, wrapped := strings.Cut(rest, "::"); wrapped && strings.Contains(inner, "::") {
					return peerlink.TargetLocation{}, fmt.Errorf("%w: multi-hop location address is not allowed", ErrInvalidInput)
				}
			} else if s.hasPeerHost(cfg, prefix) || strings.EqualFold(prefix, "local") {
				return peerlink.TargetLocation{}, fmt.Errorf("%w: location does not belong to host %q", ErrInvalidInput, targetHost)
			} else if strings.Contains(rest, "::") {
				return peerlink.TargetLocation{}, fmt.Errorf("%w: multi-hop location address is not allowed", ErrInvalidInput)
			}
		}
	}
	tl := toTargetLocation(loc)
	return *toPeerLinkLocation(&tl, targetHost), nil
}

func isLegacyRelayLocationPeer(cap *wire.Capability, loc peerlink.TargetLocation) (string, bool) {
	if cap == nil {
		return "", false
	}
	// Modern peers advertise RemoteLocations, RemoteAXQL, or PeerScopes and
	// handle peerlink.MethodLocation directly (including [peer_policy] denials).
	if cap.RemoteLocations || cap.RemoteAXQL || len(cap.PeerScopes) > 0 {
		return "", false
	}
	_, raw, _ := mux.UnwrapLocation(fromPeerLinkLocation(&loc, "").ToMux())
	if cap.TernLocations && strings.HasPrefix(raw.Instance, "tern:") {
		return peerlink.MethodTernLocation, true
	}
	if cap.RexLocations && strings.HasPrefix(raw.Instance, "rex:") {
		return peerlink.MethodRexLocation, true
	}
	return "", false
}

func (s *Service) executeRemoteLocationAction(ctx context.Context, cfg config.Config, host string, loc mux.Location, verb, value string, dest mux.Location) (peerlink.LocationRes, error) {
	var out peerlink.LocationRes
	if err := requireRemoteLocationCaps(ctx, verb); err != nil {
		return out, err
	}
	if !noControlChars(value) {
		return out, fmt.Errorf("%w: invalid location value", ErrInvalidInput)
	}
	cfg.Hosts = hostreg.Merge(cfg.Hosts)
	target, err := s.resolveRemotePeerTarget(ctx, cfg, host, false, false)
	if err != nil {
		return out, err
	}
	wireLoc, err := s.validateRemoteLocationArg(cfg, host, loc)
	if err != nil {
		return out, err
	}
	var wireDest peerlink.TargetLocation
	if dest != (mux.Location{}) {
		wireDest, err = s.validateRemoteLocationArg(cfg, host, dest)
		if err != nil {
			return out, err
		}
	}
	req := peerlink.LocationReq{
		Location: wireLoc,
		Dest:     wireDest,
		Verb:     verb,
		Value:    value,
	}

	err = s.dispatchPeerAction(cfg, target.route,
		func(conn *peerlink.Conn) error {
			rctx, cancel := context.WithTimeout(ctx, peerActionTimeout)
			defer cancel()
			if legacyMethod, useLegacy := isLegacyRelayLocationPeer(target.cap, wireLoc); useLegacy {
				if verb == "move" || verb == "swap" {
					return fmt.Errorf("%w: peer %s does not support %s Location action (upgrade ax on %s)", ErrInvalidInput, host, verb, host)
				}
				legacyReq := peerlink.LocationReq{Location: wireLoc, Verb: verb, Value: value}
				if verb != "create" {
					legacyReq.Verb = "native-" + verb
				}
				if callErr := conn.Call(rctx, legacyMethod, legacyReq, &out); callErr != nil {
					return mapRelayErr(verb+" Location", host, callErr)
				}
				return nil
			}
			if callErr := conn.Call(rctx, peerlink.MethodLocation, req, &out); callErr != nil {
				if isUnknownRPCMethod(callErr) {
					return fmt.Errorf("%w: peer %s does not support remote location actions (upgrade ax on %s)", ErrInvalidInput, host, host)
				}
				return mapRelayErr(verb+" Location", host, callErr)
			}
			return nil
		},
		func() error {
			if target.cap == nil || (!target.cap.RemoteLocations && !target.cap.RemoteAXQL && len(target.cap.PeerScopes) == 0) {
				return fmt.Errorf("%w: peer %s does not support remote location actions (upgrade ax on %s)", ErrInvalidInput, host, host)
			}
			raw, sshErr := runSSHPeerJSON(ctx, target.host, peerActionTimeout, verb+" Location", req, 64<<10, "serve", "--location-action")
			if sshErr != nil {
				return sshErr
			}
			if len(bytes.TrimSpace(raw)) == 0 {
				if verb == "create" || verb == "focus" {
					return fmt.Errorf("%s Location on %s: empty peer response", verb, host)
				}
				return nil
			}
			if decErr := json.Unmarshal(raw, &out); decErr != nil {
				return fmt.Errorf("%s Location on %s: invalid peer response: %w", verb, host, decErr)
			}
			return nil
		},
	)
	if err != nil {
		return out, err
	}
	if verb == "create" {
		if out.Location.SessionID == "" || (wireLoc.SessionID != "" && (out.Location.SessionID != wireLoc.SessionID || out.Location.WindowID == "")) {
			return out, fmt.Errorf("peer %s did not confirm the requested Location; refresh before retrying", host)
		}
	}
	s.NotifyRefresh()
	return out, nil
}

func (s *Service) createLocationRemote(ctx context.Context, cfg config.Config, host string, parent mux.Location, name string) (mux.Location, error) {
	if strings.TrimSpace(name) == "" {
		return mux.Location{}, fmt.Errorf("%w: location name is required", ErrInvalidInput)
	}
	if parent.WindowID != "" {
		return mux.Location{}, fmt.Errorf("%w: select a parent Location to create a child Location", ErrInvalidInput)
	}
	res, err := s.executeRemoteLocationAction(ctx, cfg, host, parent, "create", name, mux.Location{})
	if err != nil {
		return mux.Location{}, err
	}
	return fromPeerLinkLocation(&res.Location, host).ToMux(), nil
}

func (s *Service) changeLocationRemote(ctx context.Context, cfg config.Config, host string, loc mux.Location, verb, value string, dest mux.Location) error {
	verb = strings.ToLower(strings.TrimSpace(verb))
	switch verb {
	case "rename", "close", "move", "swap", "left", "right", "focus", "focus-session":
	default:
		return fmt.Errorf("%w: unsupported remote Location action %q", ErrInvalidInput, verb)
	}
	_, err := s.executeRemoteLocationAction(ctx, cfg, host, loc, verb, value, dest)
	return err
}

func (s *Service) focusLocationOnHost(ctx context.Context, host string, loc mux.Location) (string, error) {
	cfg, err := s.loadCfg()
	if err != nil {
		return "", err
	}
	res, err := s.executeRemoteLocationAction(ctx, cfg, host, loc, "focus", "", mux.Location{})
	if err != nil {
		return "", err
	}
	return res.PaneID, nil
}

// CreateLocationOnHost creates a parent or child Location on the specified
// host ("", "local", or a configured Relay/SSH peer host).
func (s *Service) CreateLocationOnHost(ctx context.Context, host string, parent mux.Location, name string) (mux.Location, error) {
	if err := ctx.Err(); err != nil {
		return mux.Location{}, err
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return s.CreateLocation(ctx, parent, name)
	}
	if strings.EqualFold(host, "local") {
		if strings.TrimSpace(name) == "" {
			return mux.Location{}, fmt.Errorf("%w: location name is required", ErrInvalidInput)
		}
		cfg, m, err := s.configAndMux()
		if err != nil {
			return mux.Location{}, err
		}
		if remoteHost, ok := s.remoteLocationHost(cfg, m, parent); ok {
			return mux.Location{}, fmt.Errorf("%w: parent location belongs to remote host %q, not local", ErrInvalidInput, remoteHost)
		}
		return LocalLocations{Config: cfg, Mux: m}.Create(parent, name)
	}
	cfg, err := s.loadCfg()
	if err != nil {
		return mux.Location{}, err
	}
	return s.createLocationRemote(ctx, cfg, host, parent, name)
}

// ChangeLocationOnHost edits or focuses a Location on the specified host ("",
// "local", or a configured Relay/SSH peer host).
func (s *Service) ChangeLocationOnHost(ctx context.Context, host, scope string, loc mux.Location, verb, value string, dest mux.Location) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return s.ChangeLocation(ctx, scope, loc, verb, value, dest)
	}
	if strings.EqualFold(host, "local") {
		cfg, m, err := s.configAndMux()
		if err != nil {
			return err
		}
		if remoteHost, ok := s.remoteLocationHost(cfg, m, loc); ok {
			return fmt.Errorf("%w: location belongs to remote host %q, not local", ErrInvalidInput, remoteHost)
		}
		if remoteHost, ok := s.remoteLocationHost(cfg, m, dest); ok {
			return fmt.Errorf("%w: destination location belongs to remote host %q, not local", ErrInvalidInput, remoteHost)
		}
		return s.ChangeLocation(ctx, scope, loc, verb, value, dest)
	}
	cfg, err := s.loadCfg()
	if err != nil {
		return err
	}
	return s.changeLocationRemote(ctx, cfg, host, loc, verb, value, dest)
}

// ServeLocationAction handles exactly one local Location action over SSH stdin/stdout.
func (s *Service) ServeLocationAction(ctx context.Context, in io.Reader, out io.Writer) error {
	var req peerlink.LocationReq
	if err := decodeStrictJSON(in, 64<<10, &req); err != nil {
		return err
	}
	res, err := s.LocalRelayLocation(ctx, peerlink.MethodLocation, req)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(res)
}
