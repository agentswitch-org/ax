//go:build windows

package serve

import (
	"errors"
	"net/http"

	"github.com/agentswitch-org/ax/internal/service"
)

func terminalSupported() bool { return false }

func (s *Server) handleSessionTerminal(w http.ResponseWriter, r *http.Request) {
	if !s.allowTerminalWebSocket(w, r) {
		return
	}
	sessID := requestSessionKey(r)
	opts := sessionTerminalOptions(r)
	if opts.Resume && !s.requireCallerScope(w, r, service.ScopeSessionLifecycle) {
		return
	}
	plan, err := s.svc.PlanSessionTerminal(r.Context(), sessID, opts)
	if err != nil {
		if errors.Is(err, service.ErrForbidden) {
			s.telemetry.recordAuthFailure("forbidden")
		}
		writeServiceErr(w, err)
		return
	}
	if terminalRequiresLifecycle(opts, plan) &&
		!s.requireCallerScope(w, r, service.ScopeSessionLifecycle) {
		return
	}
	if plan.Mode == "relay-pty" {
		s.serveRelayPTYWebSocket(w, r, plan)
		return
	}
	writeError(w, http.StatusNotImplemented, "interactive browser PTY terminal is not yet supported on Windows")
}

func (s *Server) handleLocationTerminal(w http.ResponseWriter, r *http.Request) {
	writeError(w, http.StatusNotImplemented, "interactive browser PTY terminal is not yet supported on Windows")
}
