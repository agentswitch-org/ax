package serve

import (
	"net/http"

	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
)

func (s *Server) handleSessionTarget(w http.ResponseWriter, r *http.Request) {
	id := requestSessionKey(r)
	layout, err := s.svc.SessionTargetLayout(r.Context(), id)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, layout)
}

func (s *Server) handleTargetLayout(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	loc := mux.Location{
		Instance:  q.Get("instance"),
		SessionID: q.Get("session_id"),
		Session:   q.Get("session"),
		WindowID:  q.Get("window_id"),
		Window:    q.Get("window"),
	}
	layout, err := s.svc.TargetLayout(r.Context(), loc)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, layout)
}

func (s *Server) handleTargetAction(w http.ResponseWriter, r *http.Request) {
	var opts service.TargetActionOptions
	if err := s.decodeJSON(r, &opts); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	layout, err := s.svc.TargetAction(r.Context(), opts)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, layout)
}
