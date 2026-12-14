//go:build windows

package serve

import "net/http"

func terminalSupported() bool { return false }

func (s *Server) handleSessionTerminal(w http.ResponseWriter, r *http.Request) {
	writeError(w, http.StatusNotImplemented, "interactive browser PTY terminal is not yet supported on Windows")
}

func (s *Server) handleLocationTerminal(w http.ResponseWriter, r *http.Request) {
	writeError(w, http.StatusNotImplemented, "interactive browser PTY terminal is not yet supported on Windows")
}
