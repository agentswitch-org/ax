package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
)

const MaxDraftBytes = 64 << 10

// DraftKey identifies an exact Session, never a changing prefix match or a
// viewer. Drafts live at the gateway, not on the SSH or relay peer.
func (s *Service) DraftKey(ctx context.Context, key string) (string, error) {
	host, id, remote, err := splitPeerKey(key)
	if err != nil || key != strings.TrimSpace(key) || !validPeerSessionID(id) || axdir.ValidateSessionID(id) != nil || adopt.IsNativeID(id) || adopt.IsNonAgentID(id) {
		return "", ErrInvalidInput
	}
	if !remote {
		// The chat's existing inventory normally supplies this without an
		// index scan on each save. Never use it to authorize terminal input.
		s.targetCacheMu.Lock()
		snap, at := s.snapCache, s.snapCacheAt
		s.targetCacheMu.Unlock()
		if snap != nil && time.Since(at) < 5*time.Second {
			for _, row := range snap.Sessions {
				if row.Key == id && !row.NonAgent {
					return id, nil
				}
			}
		}
	}
	cfg, err := s.loadCfg()
	if err != nil {
		return "", err
	}
	if !remote {
		for _, row := range s.indexForTurns(ctx, cfg) {
			if session.Key(row) == key {
				return key, nil
			}
		}
		if info, ok := broker.Lookup(id); ok && info.ID == id {
			return key, nil
		}
		return "", ErrNotFound
	}
	row, _, err := s.resolveSessionFresh(ctx, cfg, key)
	if err != nil {
		return "", err
	}
	if row.Host != host || row.ID != id {
		return "", ErrNotFound
	}
	s.peers.mu.Lock()
	defer s.peers.mu.Unlock()
	peer := s.peers.entries[host]
	if peer == nil {
		return "", ErrNotFound
	}
	return key + "\x00" + peer.nodeID + "\x00" + peer.ownerTarget, nil
}

// A PTY without bracketed paste treats LF as Enter.
func validateStage(opts SendOptions) error {
	if opts.RunID == "" || opts.RequestID == "" || opts.Enter || opts.Interrupt || opts.ResumeIfStopped ||
		opts.Text == "" || len(opts.Text) > MaxDraftBytes || !utf8.ValidString(opts.Text) || strings.IndexFunc(opts.Text, unicode.IsControl) >= 0 {
		return fmt.Errorf("%w: stage requires run_id, request_id and single-line text without control characters, with enter=false", ErrInvalidInput)
	}
	return nil
}

func (s *Service) stageDraft(ctx context.Context, opts SendOptions) error {
	cfg, err := s.loadCfg()
	if err != nil {
		return err
	}
	r, _, err := s.resolvePeerRouteInfo(cfg, opts.ID, nil)
	if err != nil {
		return err
	}
	if r.host+"/"+r.id != opts.ID {
		return ErrNotFound
	}
	opts.ID = r.id
	ctx, cancel := context.WithTimeout(ctx, peerActionTimeout)
	defer cancel()
	if r.relay {
		rp, err := s.requireExpectedRelayConn(r.host, r.conn)
		if err != nil {
			return err
		}
		s.peers.mu.Lock()
		peer := s.peers.entries[r.host]
		supported := peer != nil && peer.ownerConn == rp.conn && peer.status == "online" &&
			peer.capability != nil && peer.capability.StageDraft
		if supported {
			rt := peer.runtimes[r.host+"/"+r.id]
			supported = rt.State == state.Live && rt.ManagedRunID == opts.RunID
		}
		s.peers.mu.Unlock()
		if !supported {
			return fmt.Errorf("%w: peer does not confirm staging for this run", ErrNotFound)
		}
		err = rp.conn.Call(ctx, peerlink.MethodStageDraft, opts, nil)
		return relayDeliveryErr("stage draft", r.host, err)
	}
	h, ok := findConfiguredHost(cfg, r.host)
	if !ok {
		return ErrNotFound
	}
	// The remote executable can change independently of the gateway's
	// cached inventory. Never give an unrecognized command to an old CLI.
	fetch := s.fetchPeerFn
	if fetch == nil {
		fetch = defaultFetchPeer
	}
	report, err := fetch(ctx, h)
	if err != nil || !canStageSSH(report, opts) {
		return fmt.Errorf("%w: peer does not confirm staging for this run", ErrNotFound)
	}
	s.recordSSHContact(cfg, h, report, time.Now())
	cmd, err := remoteAXAction(ctx, h, false, "__ax_stage")
	if err != nil {
		return err
	}
	// Keep text off argv. Require an explicit acknowledgement; no fallback
	// to plain send on older peers or after an interrupted exchange.
	data, err := json.Marshal(opts)
	if err != nil {
		return err
	}
	ack, err := execRemoteHostWithStdinLimited(ctx, cmd, data, 128)
	if err != nil {
		if mapped := peerExecErr("stage draft", r.host, err); errors.Is(mapped, ErrForbidden) {
			return mapped
		}
		return ErrDeliveryUnknown
	}
	switch string(ack) {
	case opts.RequestID:
		return nil
	case "text_staged:" + opts.RequestID:
		return mux.ErrTextStaged
	default:
		return ErrDeliveryUnknown
	}
}

func canStageSSH(report wire.Report, opts SendOptions) bool {
	if !ValidPeerReportVersion(report) || report.Capability == nil || !report.Capability.StageDraft {
		return false
	}
	for _, row := range report.Sessions {
		if row.ID == opts.ID && row.Managed && row.State == state.Live && row.ManagedRunID == opts.RunID {
			return true
		}
	}
	return false
}

// ServeDraftStage is the one-shot SSH receiver, never a forwarding endpoint.
func ServeDraftStage(ctx context.Context, in io.Reader, out io.Writer) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if err := requirePeerPolicyScope(cfg, ScopeSessionInteract); err != nil {
		return err
	}
	var opts SendOptions
	if err := json.NewDecoder(io.LimitReader(in, 8*MaxDraftBytes)).Decode(&opts); err != nil {
		return ErrInvalidInput
	}
	if err := validateStage(opts); err != nil {
		return err
	}
	if host, _, err := inspectKey(opts.ID); err != nil || host != "" {
		return ErrInvalidInput
	}
	info, err := pinnedInputOwner(opts.ID, opts.RunID, session.Session{})
	if err != nil {
		return err
	}
	ack := opts.RequestID
	if err := dispatchManagedInput(ctx, info, opts); err != nil {
		if !errors.Is(err, mux.ErrTextStaged) {
			return err
		}
		ack = "text_staged:" + ack
	}
	_, err = io.WriteString(out, ack)
	return err
}
