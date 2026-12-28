package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/peerlink"
)

// RunControl is deliberately separate from Session-scoped kill and permissions.
// Older receivers must reject the operation, not ignore an unfamiliar field.
type RunControl struct {
	SessionID string `json:"session_id"`
	RunID     string `json:"run_id"`
	Action    string `json:"action"`
	Mode      string `json:"mode,omitempty"`
}

// ControlRun never follows a prefix or launch alias. Only the owning service
// can authorize a mutation, under its Session lock and against the live broker.
func (s *Service) ControlRun(ctx context.Context, req RunControl) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if caps, ok := CapabilitiesFromContext(ctx); ok {
		if host, _, _, _ := splitPeerKey(req.SessionID); host != "" && !caps.Has(ScopeRemoteWrite) {
			return fmt.Errorf("%w: remote run control requires %s scope", ErrForbidden, ScopeRemoteWrite)
		}
		switch req.Action {
		case "stop":
			if !caps.Has(ScopeSessionLifecycle) {
				return fmt.Errorf("%w: stopping a managed run requires %s scope", ErrForbidden, ScopeSessionLifecycle)
			}
		case "permissions":
			if !caps.Has(ScopeSessionInteract) {
				return fmt.Errorf("%w: changing permissions requires %s scope", ErrForbidden, ScopeSessionInteract)
			}
		default:
			if !caps.Has(ScopeSessionInteract) && !caps.Has(ScopeSessionLifecycle) {
				return fmt.Errorf("%w: run control requires %s or %s scope", ErrForbidden, ScopeSessionInteract, ScopeSessionLifecycle)
			}
		}
	}
	host, id, err := inspectKey(req.SessionID)
	if err != nil || strings.TrimSpace(req.RunID) == "" || len(req.RunID) > 256 || !noControlChars(req.RunID) ||
		!(req.Action == "stop" && req.Mode == "" || req.Action == "permissions" && (req.Mode == "on" || req.Mode == "off")) {
		return fmt.Errorf("%w: expected a Session, run_id and stop or permissions action", ErrInvalidInput)
	}
	cfg, m, err := s.configAndMux()
	if err != nil {
		return err
	}
	if host != "" {
		r, _, err := s.resolvePeerRouteInfo(cfg, req.SessionID, checkPeerControl)
		if err != nil {
			return err
		}
		if r.id != id {
			return ErrRunChanged
		}
		req.SessionID = id
		return s.dispatchPeerAction(cfg, r,
			func(conn *peerlink.Conn) error {
				return s.relayDoPinned(ctx, host, conn, peerActionTimeout, peerlink.MethodControlRun, "control managed run", req)
			},
			func() error {
				h, err := lookupPeerSession(cfg, host, id)
				if err != nil {
					return err
				}
				return sshRunControl(ctx, h, req)
			},
		)
	}
	row, err := localEditRow(s.indexFn(cfg), id)
	if errors.Is(err, ErrNotFound) {
		return ErrRunChanged
	}
	if err != nil {
		return err
	}
	if row.ObservedOnly {
		return ErrObservedOnly
	}
	if err := agentRow(row); err != nil {
		return err
	}
	unlock := s.lockSession(id)
	defer unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	info, managed, err := selectedOwner(row)
	if err != nil || !managed || info.RunID != req.RunID || s.CanonicalSessionKey(id) != id {
		return ErrRunChanged
	}
	if req.Action == "stop" {
		return s.stopManagedRun(ctx, info)
	}
	row.ManagedRun, row.ManagedRunID = &info, info.RunID
	return s.applyPermissions(ctx, cfg, m, row, req.Mode)
}

func sshRunControl(ctx context.Context, h config.Host, req RunControl) error {
	// A legacy `kill` treats every argument as another Session ID. Use a
	// strict, known verb and keep all mutation arguments off its command line.
	ack, err := runSSHPeerJSON(ctx, h, peerActionTimeout, "control managed run", req, 256, "serve", "--run-control")
	if err != nil {
		return err
	}
	if string(ack) != req.RunID {
		return ErrDeliveryUnknown
	}
	return nil
}

// ServeRunControl handles exactly one local request, never another peer hop.
func (s *Service) ServeRunControl(ctx context.Context, in io.Reader, out io.Writer) error {
	peerCaps, err := s.PeerPolicyCapabilities()
	if err != nil {
		return fmt.Errorf("%w: invalid peer_policy: %v", ErrForbidden, err)
	}
	if !peerCaps.Has(ScopeSessionInteract) && !peerCaps.Has(ScopeSessionLifecycle) {
		return fmt.Errorf("%w: peer policy denies %s", ErrForbidden, ScopeSessionInteract)
	}
	var req RunControl
	if err := decodeStrictJSON(in, 8<<10, &req); err != nil || strings.Contains(req.SessionID, "/") {
		return ErrInvalidInput
	}
	switch req.Action {
	case "stop":
		if !peerCaps.Has(ScopeSessionLifecycle) {
			return fmt.Errorf("%w: peer policy denies %s", ErrForbidden, ScopeSessionLifecycle)
		}
	case "permissions":
		if !peerCaps.Has(ScopeSessionInteract) {
			return fmt.Errorf("%w: peer policy denies %s", ErrForbidden, ScopeSessionInteract)
		}
	default:
		return fmt.Errorf("%w: unknown run control action", ErrInvalidInput)
	}
	if err := s.ControlRun(ctx, req); err != nil {
		return err
	}
	_, err = io.WriteString(out, req.RunID)
	return err
}
