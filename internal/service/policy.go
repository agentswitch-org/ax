package service

import (
	"context"
	"fmt"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/policy"
)

// Re-exported canonical capability scopes from internal/policy.
const (
	ScopeRead             = policy.ScopeRead
	ScopeTranscriptRead   = policy.ScopeTranscriptRead
	ScopeMetadataWrite    = policy.ScopeMetadataWrite
	ScopeSessionInteract  = policy.ScopeSessionInteract
	ScopeSessionLifecycle = policy.ScopeSessionLifecycle
	ScopeLocationWrite    = policy.ScopeLocationWrite
	ScopeBatchWrite       = policy.ScopeBatchWrite
	ScopeRemoteWrite      = policy.ScopeRemoteWrite
)

// Capabilities is an alias for policy.Capabilities so callers using
// internal/service do not need an additional import.
type Capabilities = policy.Capabilities

// AllScopes returns all canonical scope names in deterministic order.
func AllScopes() []string { return policy.AllScopes() }

// ParseScopes validates and normalizes scope names.
func ParseScopes(scopes []string) ([]string, error) { return policy.ParseScopes(scopes) }

// AllCapabilities returns a Capabilities set granting all scopes.
func AllCapabilities() Capabilities { return policy.All() }

// ReadOnlyCapabilities returns a Capabilities set granting only ScopeRead.
func ReadOnlyCapabilities() Capabilities { return policy.ReadOnly() }

// CapabilitiesFromScopes constructs a Capabilities set from scope names and
// a fail-closed readOnly flag.
func CapabilitiesFromScopes(scopes []string, readOnly bool) (Capabilities, error) {
	return policy.FromScopes(scopes, readOnly)
}

// WithCapabilities attaches caps to ctx.
func WithCapabilities(ctx context.Context, caps Capabilities) context.Context {
	return policy.WithCapabilities(ctx, caps)
}

// CapabilitiesFromContext retrieves Capabilities from ctx.
func CapabilitiesFromContext(ctx context.Context) (Capabilities, bool) {
	return policy.CapabilitiesFromContext(ctx)
}

// PeerPolicyCapabilities loads the current configuration and returns the
// receiving peer's effective inbound capability set from [peer_policy].
func (s *Service) PeerPolicyCapabilities() (Capabilities, error) {
	if s == nil {
		return ReadOnlyCapabilities(), nil
	}
	cfg, err := s.loadCfg()
	if err != nil {
		return Capabilities{}, err
	}
	return cfg.PeerPolicy.EffectiveCapabilities()
}

func requirePeerPolicyScope(cfg config.Config, scope string) error {
	caps, err := cfg.PeerPolicy.EffectiveCapabilities()
	if err != nil {
		return fmt.Errorf("%w: invalid peer_policy: %v", ErrForbidden, err)
	}
	if !caps.Has(scope) {
		return fmt.Errorf("%w: peer policy denies %s", ErrForbidden, scope)
	}
	return nil
}

func (s *Service) requirePeerPolicy(scope string) error {
	caps, err := s.PeerPolicyCapabilities()
	if err != nil {
		return fmt.Errorf("%w: invalid peer_policy: %v", ErrForbidden, err)
	}
	if !caps.Has(scope) {
		return fmt.Errorf("%w: peer policy denies %s", ErrForbidden, scope)
	}
	return nil
}
