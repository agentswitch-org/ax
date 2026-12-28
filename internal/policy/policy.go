// Package policy defines canonical AgentSwitch capability scopes and immutable
// capability sets shared across CLI, HTTP, MCP, peer, and service surfaces.
//
// The package intentionally has zero non-stdlib dependencies so low-level
// packages (such as internal/config) and higher-level packages (such as
// internal/service, internal/serve, and internal/mcp) can share one policy
// vocabulary without import cycles.
package policy

import (
	"context"
	"fmt"
	"strings"
)

// Canonical AgentSwitch capability scope identifiers.
const (
	ScopeRead             = "read"
	ScopeTranscriptRead   = "transcript:read"
	ScopeMetadataWrite    = "metadata:write"
	ScopeSessionInteract  = "session:interact"
	ScopeSessionLifecycle = "session:lifecycle"
	ScopeLocationWrite    = "location:write"
	ScopeBatchWrite       = "batch:write"
	ScopeRemoteWrite      = "remote:write"
)

const (
	bitRead uint32 = 1 << iota
	bitTranscriptRead
	bitMetadataWrite
	bitSessionInteract
	bitSessionLifecycle
	bitLocationWrite
	bitBatchWrite
	bitRemoteWrite

	writeBits = bitMetadataWrite |
		bitSessionInteract |
		bitSessionLifecycle |
		bitLocationWrite |
		bitBatchWrite |
		bitRemoteWrite

	allBits = bitRead |
		bitTranscriptRead |
		writeBits
)

var canonicalScopes = [...]string{
	ScopeRead,
	ScopeTranscriptRead,
	ScopeMetadataWrite,
	ScopeSessionInteract,
	ScopeSessionLifecycle,
	ScopeLocationWrite,
	ScopeBatchWrite,
	ScopeRemoteWrite,
}

func scopeBit(scope string) uint32 {
	switch scope {
	case ScopeRead:
		return bitRead
	case ScopeTranscriptRead:
		return bitTranscriptRead
	case ScopeMetadataWrite:
		return bitMetadataWrite
	case ScopeSessionInteract:
		return bitSessionInteract
	case ScopeSessionLifecycle:
		return bitSessionLifecycle
	case ScopeLocationWrite:
		return bitLocationWrite
	case ScopeBatchWrite:
		return bitBatchWrite
	case ScopeRemoteWrite:
		return bitRemoteWrite
	default:
		return 0
	}
}

// AllScopes returns all canonical scope names in deterministic order.
func AllScopes() []string {
	out := make([]string, len(canonicalScopes))
	copy(out, canonicalScopes[:])
	return out
}

// ParseScopes normalizes, expands ("*" / "all"), deduplicates, and validates
// a slice of scope names. Empty or unknown entries fail with a clear error
// listing the valid scopes. An empty input slice returns (nil, nil).
func ParseScopes(scopes []string) ([]string, error) {
	if len(scopes) == 0 {
		return nil, nil
	}
	var bits uint32
	for _, raw := range scopes {
		norm := strings.ToLower(strings.TrimSpace(raw))
		if norm == "" {
			return nil, fmt.Errorf("empty scope name; valid scopes: %s (or \"*\" / \"all\")", strings.Join(canonicalScopes[:], ", "))
		}
		if norm == "*" || norm == "all" {
			bits |= allBits
			continue
		}
		b := scopeBit(norm)
		if b == 0 {
			return nil, fmt.Errorf("unknown scope %q; valid scopes: %s (or \"*\" / \"all\")", raw, strings.Join(canonicalScopes[:], ", "))
		}
		bits |= b
	}
	return Capabilities{bits: bits}.Scopes(), nil
}

// Capabilities is an immutable value type representing an authorized set of
// AgentSwitch capability scopes. Its zero value denies every operation
// (fail-closed).
type Capabilities struct {
	bits uint32
}

// All returns a Capabilities set granting all canonical scopes.
func All() Capabilities {
	return Capabilities{bits: allBits}
}

// ReadOnly returns a Capabilities set granting only ScopeRead.
func ReadOnly() Capabilities {
	return Capabilities{bits: bitRead}
}

// FromScopes builds a Capabilities set from optional scope names and a
// readOnly flag:
//   - If readOnly is true, returns ReadOnly() (fail-closed).
//   - If len(scopes) == 0, returns All() (backwards-compatible default for
//     writable surfaces).
//   - Otherwise validates scopes via ParseScopes and always includes ScopeRead.
func FromScopes(scopes []string, readOnly bool) (Capabilities, error) {
	if readOnly {
		return ReadOnly(), nil
	}
	if len(scopes) == 0 {
		return All(), nil
	}
	parsed, err := ParseScopes(scopes)
	if err != nil {
		return Capabilities{}, err
	}
	bits := bitRead
	for _, s := range parsed {
		bits |= scopeBit(s)
	}
	return Capabilities{bits: bits}, nil
}

// Has reports whether c includes the given canonical scope.
func (c Capabilities) Has(scope string) bool {
	b := scopeBit(scope)
	return b != 0 && (c.bits&b) == b
}

// IsZero reports whether c grants no scopes at all.
func (c Capabilities) IsZero() bool {
	return c.bits == 0
}

// AllowWrite reports whether c grants at least one write scope. Non-write
// scopes such as ScopeRead and ScopeTranscriptRead never imply write access.
func (c Capabilities) AllowWrite() bool {
	return (c.bits & writeBits) != 0
}

// ReadOnly reports whether c grants no write scopes (including the zero value).
func (c Capabilities) ReadOnly() bool {
	return !c.AllowWrite()
}

// AllowAXQLWrite reports whether c grants batch:write together with at least
// one AXQL-writable domain scope (metadata:write, location:write, or
// session:lifecycle).
func (c Capabilities) AllowAXQLWrite() bool {
	return c.Has(ScopeBatchWrite) &&
		(c.Has(ScopeMetadataWrite) || c.Has(ScopeLocationWrite) || c.Has(ScopeSessionLifecycle))
}

// Intersect returns a new Capabilities containing only scopes present in both
// c and other.
func (c Capabilities) Intersect(other Capabilities) Capabilities {
	return Capabilities{bits: c.bits & other.bits}
}

// Without returns a new Capabilities with the specified scopes removed.
func (c Capabilities) Without(scopes ...string) Capabilities {
	bits := c.bits
	for _, s := range scopes {
		bits &^= scopeBit(s)
	}
	return Capabilities{bits: bits}
}

// Scopes returns the enabled canonical scope names in deterministic order, or
// nil for the zero Capabilities value.
func (c Capabilities) Scopes() []string {
	if c.bits == 0 {
		return nil
	}
	out := make([]string, 0, len(canonicalScopes))
	for _, s := range canonicalScopes {
		if b := scopeBit(s); (c.bits & b) == b {
			out = append(out, s)
		}
	}
	return out
}

type ctxKey struct{}

// WithCapabilities returns a derived context carrying caps.
func WithCapabilities(ctx context.Context, caps Capabilities) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, ctxKey{}, caps)
}

// CapabilitiesFromContext extracts Capabilities attached via WithCapabilities.
func CapabilitiesFromContext(ctx context.Context) (Capabilities, bool) {
	if ctx == nil {
		return Capabilities{}, false
	}
	caps, ok := ctx.Value(ctxKey{}).(Capabilities)
	return caps, ok
}
