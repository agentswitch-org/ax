//go:build windows

package serve

import (
	"net/http"

	"github.com/agentswitch-org/ax/internal/service"
)

func terminalSupported() bool { return false }

func (s *Server) handleSessionTerminal(w http.ResponseWriter, r *http.Request) {
	id, _ := IdentityFromContext(r.Context())
	if s.readOnly || id.ReadOnly || s.noTerminal {
		writeError(w, http.StatusForbidden, "interactive terminal is disabled on this server")
		return
	}
	if !s.sameOrigin(r) {
		writeError(w, http.StatusForbidden, "cross-origin terminal request rejected")
		return
	}
	sessID := requestSessionKey(r)
	opts := service.TerminalOptions{
		Yolo:       r.URL.Query().Get("yolo") == "1" || r.URL.Query().Get("yolo") == "true",
		Args:       r.URL.Query().Get("args"),
		HideStatus: r.URL.Query().Get("status") == "off" || r.URL.Query().Get("hide_status") == "1",
		AttachOnly: r.URL.Query().Get("attach_only") == "1" || r.URL.Query().Get("attach_only") == "true",
	}
	plan, err := s.svc.PlanSessionTerminal(r.Context(), sessID, opts)
	if err != nil {
		writeServiceErr(w, err)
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
