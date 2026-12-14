//go:build windows

package serve

import "net/http"

func (s *Server) handlePaneStream(w http.ResponseWriter, _ *http.Request) {
	writeError(w, http.StatusNotImplemented, "single-pane terminal streaming is not supported on Windows")
}
