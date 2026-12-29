package caller

import (
	"cmp"
	"context"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/messageorigin"
)

// VerifiedOrigin carries process-verified sender provenance for informational
// message-origin attribution. It is never derived from request headers or
// spoofable environment variables, and is never an authorization credential.
type VerifiedOrigin struct {
	Origin          string
	SenderSessionID string
	Verified        bool
}

type verifiedOriginKey struct{}

func withVerifiedOrigin(ctx context.Context, vo VerifiedOrigin) context.Context {
	return context.WithValue(ctx, verifiedOriginKey{}, vo)
}

// MessageOrigin returns the verified sender provenance attached to ctx, or the
// zero value when none is present.
func MessageOrigin(ctx context.Context) VerifiedOrigin {
	if ctx == nil {
		return VerifiedOrigin{}
	}
	vo, _ := ctx.Value(verifiedOriginKey{}).(VerifiedOrigin)
	return vo
}

// Hooks overridden only in unit tests inside this package.
var (
	callerAncestorsFn  = live.CallerAncestors
	ancestorRunsFn     = broker.AncestorRuns
	processStartedAtFn = live.ProcessStartedAt
)

// CLISend attaches standard CLI ClientOrigin plus verified managed-session
// ancestry attribution when invoked from a descendant process of a live
// managed AX session. Environment variables such as AX_SESSION_ID,
// AX_MANAGED_RUN_ID, and AX_ORIGIN_CLIENT are never trusted to grant agent or
// automation identity.
func CLISend(ctx context.Context) context.Context {
	ctx = CLI(ctx)
	if strings.HasPrefix(os.Getenv(Env), "ssh:") {
		return ctx
	}
	if senderID := resolveVerifiedAgentSender(); senderID != "" {
		return withVerifiedOrigin(ctx, VerifiedOrigin{
			Origin:          messageorigin.OriginAgent,
			SenderSessionID: senderID,
			Verified:        true,
		})
	}
	return ctx
}

func resolveVerifiedAgentSender() string {
	ancestors := callerAncestorsFn()
	if len(ancestors) == 0 {
		return ""
	}
	runs := ancestorRunsFn(ancestors)
	if len(runs) == 0 {
		return ""
	}
	var match *broker.Info
	for i := range runs {
		r := &runs[i]
		if r.PID <= 1 || !slices.Contains(ancestors, r.PID) {
			continue
		}
		procStart := processStartedAtFn(r.PID)
		if procStart.IsZero() {
			return ""
		}
		if !r.Started.IsZero() && procStart.After(r.Started.Add(5*time.Second)) {
			return ""
		}
		if match != nil {
			// Ambiguous multiple managed ancestors: fail closed.
			return ""
		}
		match = r
	}
	if match == nil {
		return ""
	}
	if !broker.ValidRunID(match.RunID) {
		return ""
	}
	if match.ID == "" || axdir.ValidateSessionID(match.ID) != nil ||
		strings.HasPrefix(match.ID, "pane-") || strings.HasPrefix(match.ID, "proc-") {
		return ""
	}
	if isNativeIdentityFormat(cmp.Or(match.Format, match.Harness)) && !match.NativeVerified {
		return ""
	}
	return match.ID
}

func isNativeIdentityFormat(format string) bool {
	return format == "pi" || format == "omp"
}
