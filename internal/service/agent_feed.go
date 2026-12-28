package service

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/agentswitch-org/ax/internal/agentfeed"
	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/state"
)

const maxFeedBytes = 16 << 10

func validFeedID(id string) bool {
	return len(id) <= 512 && validPeerSessionID(id) && strings.TrimSpace(id) == id &&
		strings.IndexFunc(id, unicode.IsControl) < 0 && axdir.ValidateSessionID(id) == nil
}

func validFeedSnapshot(v agentfeed.Snapshot, id, run string) bool {
	if v.SessionID != id || v.RunID != run || v.Time.IsZero() || v.Revision == "" || len(v.Revision) > 256 ||
		len(v.Text)+len(v.Tool)+len(v.Error) > maxFeedBytes {
		return false
	}
	switch v.Phase {
	case "working", "tool", "waiting", "error", "idle":
	default:
		return false
	}
	for _, field := range []string{v.Revision, v.Text, v.Tool, v.Error} {
		for _, r := range field {
			if unicode.IsControl(r) && r != '\n' && r != '\t' {
				return false
			}
		}
	}
	return true
}

func localFeed(ctx context.Context, id, expected string) (agentfeed.Snapshot, bool, error) {
	if err := ctx.Err(); err != nil {
		return agentfeed.Snapshot{}, false, err
	}
	// A feed miss is never a reason to enumerate supervisors. The broker
	// verifies the current Session and generation on the feed socket itself.
	if expected == "" {
		info, ok := broker.LookupRouted(id)
		if !ok || info.ID != id || info.RunID == "" {
			return agentfeed.Snapshot{}, false, ctx.Err()
		}
		expected = info.RunID
	}
	v, ok := agentfeed.Read(id, expected)
	if !ok || !validFeedSnapshot(v, id, expected) || ctx.Err() != nil {
		return agentfeed.Snapshot{}, false, ctx.Err()
	}
	return v, true, nil
}

// ReadLocalAgentFeed is the one-hop endpoint shared by SSH and the connector.
// Never pass a peer-supplied key through federated routing or alias resolution.
func ReadLocalAgentFeed(ctx context.Context, req peerlink.AgentFeedReq) (peerlink.AgentFeedRes, error) {
	if !validFeedID(req.SessionID) || req.RunID == "" || len(req.RunID) > 128 || len(req.Revision) > 256 {
		return peerlink.AgentFeedRes{}, fmt.Errorf("%w: expected local feed identity", ErrInvalidInput)
	}
	v, ok, err := localFeed(ctx, req.SessionID, req.RunID)
	if !ok {
		return peerlink.AgentFeedRes{}, err
	}
	if req.Revision == v.Revision {
		return peerlink.AgentFeedRes{Unchanged: true}, nil
	}
	return peerlink.AgentFeedRes{Snapshot: &v}, nil
}

// AgentFeed reads only a current managed run, never saved history or screen
// output. The caller supplies the canonical Session key; the result carries
// that same host-qualified key. Missing hooks and older peers have no feed.
func (s *Service) AgentFeed(ctx context.Context, id string) (agentfeed.Snapshot, bool, error) {
	if err := ctx.Err(); err != nil {
		return agentfeed.Snapshot{}, false, err
	}
	host, raw, remote, err := splitPeerKey(id)
	if err != nil || !validFeedID(raw) || strings.TrimSpace(id) != id || strings.TrimSpace(host) != host {
		return agentfeed.Snapshot{}, false, ErrInvalidInput
	}
	if !remote {
		return localFeed(ctx, raw, "")
	}
	key, err := s.feedOwner(host, raw)
	if err != nil || key.run == "" {
		return agentfeed.Snapshot{}, false, err
	}
	v, err := s.peers.feeds.read(ctx, key)
	if err != nil || v == nil {
		return agentfeed.Snapshot{}, false, err
	}
	// An RPC may finish after a disconnect, configuration change or /new.
	current, err := s.feedOwner(host, raw)
	if err != nil || current != key {
		return agentfeed.Snapshot{}, false, err
	}
	if err := ctx.Err(); err != nil {
		return agentfeed.Snapshot{}, false, err
	}
	out := *v
	out.SessionID = id
	return out, true, nil
}

type feedKey struct {
	host, id, run, node string
	generation          uint64
	conn                *peerlink.Conn
	ssh                 config.Host
}

// Use the existing inventory and its refresh budget, without probing the mux,
// copying the Session index, or forcing a synchronous list on every read.
func (s *Service) feedOwner(host, id string) (feedKey, error) {
	if s.localOnly {
		return feedKey{}, ErrInvalidInput
	}
	cfg, err := s.loadCfg()
	if err != nil {
		return feedKey{}, err
	}
	cfg.Hosts = hostreg.Merge(cfg.Hosts)
	h, ssh := findConfiguredHost(cfg, host)
	localNode := axdir.LoadOrCreateNodeID(cfg.NodeID)
	s.relay.mu.RLock()
	defer s.relay.mu.RUnlock()
	s.peers.mu.Lock()
	defer s.peers.mu.Unlock()
	p := s.peers.entries[host]
	key := feedKey{host: host, id: id}
	if rp := s.relay.peers[host]; rp != nil && (rp.pinned || !ssh) {
		if !rp.cap.AgentFeed || p == nil || p.ownerKind != "relay" || p.ownerConn != rp.conn || p.nodeID != rp.nodeID {
			return feedKey{}, nil
		}
		select {
		case <-rp.conn.Done():
			return feedKey{}, peerlink.ErrClosed
		default:
		}
		key.conn = rp.conn
	} else {
		if !ssh {
			return feedKey{}, ErrNotFound
		}
		target := sshTargetKey(h)
		if p == nil {
			p = &peerSnapshot{ownerKind: "ssh", ownerTarget: target, status: "checking"}
			s.peers.entries[host] = p
		}
		if p.ownerKind != "ssh" || p.ownerTarget != target {
			return feedKey{}, nil
		}
		if !p.refreshing && !time.Now().Before(p.nextRefresh) {
			p.refreshing = true
			s.startPeerRefresh(h)
		}
		if p.capability == nil || !p.capability.AgentFeed {
			return feedKey{}, nil
		}
		key.ssh = h
	}
	rt := p.runtimes[host+"/"+id]
	if p.status != "online" || p.suppressed != "" || !axdir.ValidNodeID(p.nodeID) || p.nodeID == localNode || rt.State != state.Live ||
		rt.ManagedRunID == "" || len(rt.ManagedRunID) > 128 || strings.IndexFunc(rt.ManagedRunID, unicode.IsControl) >= 0 {
		return feedKey{}, nil
	}
	key.node, key.generation, key.run = p.nodeID, p.ownerGen, rt.ManagedRunID
	return key, nil
}
