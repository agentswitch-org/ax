package serve

import (
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/agentswitch-org/ax/internal/service"
)

func parseOptionalQueryBool(q string) *bool {
	switch strings.ToLower(strings.TrimSpace(q)) {
	case "1", "true", "yes", "on":
		return service.BoolPtr(true)
	case "0", "false", "no", "off":
		return service.BoolPtr(false)
	default:
		return nil
	}
}

func (s *Server) handleRestorePlan(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	opts := service.RestoreOptions{
		Scope:            strings.TrimSpace(q.Get("scope")),
		SessionName:      strings.TrimSpace(q.Get("session")),
		Target:           strings.TrimSpace(q.Get("target")),
		IncludeInfer:     parseOptionalQueryBool(q.Get("infer")),
		CreateMissing:    parseOptionalQueryBool(q.Get("create_missing")),
		PreserveYolo:     parseOptionalQueryBool(q.Get("preserve_yolo")),
		IncludeRemote:    parseOptionalQueryBool(q.Get("remote")),
		IncludeSubagents: parseOptionalQueryBool(q.Get("subagents")),
		ActiveMuxOnly:    true,
	}
	plan, err := s.svc.PlanRestore(r.Context(), opts)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

func (s *Server) handleRestoreExecute(w http.ResponseWriter, r *http.Request) {
	var opts service.RestoreOptions
	if err := s.decodeJSON(r, &opts); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	opts.ActiveMuxOnly = true
	res, err := s.svc.Restore(r.Context(), opts)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	s.svc.NotifyRefresh()
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleRestoreDismiss(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.DismissRestore(r.Context()); err != nil {
		writeServiceErr(w, err)
		return
	}
	s.svc.NotifyRefresh()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
