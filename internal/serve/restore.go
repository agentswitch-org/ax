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
	caps := s.callerCapabilities(r)
	if !caps.Has(service.ScopeRemoteWrite) {
		wantsRemote := (opts.IncludeRemote != nil && *opts.IncludeRemote) || isRemoteHostName(opts.Host)
		for _, id := range opts.SessionIDs {
			if strings.Contains(id, "/") {
				wantsRemote = true
				break
			}
		}
		if !wantsRemote {
			for _, c := range opts.Confirmed {
				if strings.Contains(c.SessionID, "/") || strings.TrimSpace(c.RemoteEndpoint) != "" || s.locationIsRemote(r.Context(), c.Target.ToMux()) {
					wantsRemote = true
					break
				}
			}
		}
		if wantsRemote {
			s.requireRemoteWrite(w, r)
			return
		}
		opts.IncludeRemote = service.BoolPtr(false)
	}
	if !caps.Has(service.ScopeLocationWrite) {
		wantsCreateMissing := opts.CreateMissing != nil && *opts.CreateMissing
		if !wantsCreateMissing {
			for _, c := range opts.Confirmed {
				if c.Action == service.RestoreNewWindow {
					wantsCreateMissing = true
					break
				}
			}
		}
		if wantsCreateMissing {
			s.requireCallerScope(w, r, service.ScopeLocationWrite)
			return
		}
		opts.CreateMissing = service.BoolPtr(false)
	}
	opts.ActiveMuxOnly = true
	res, err := s.svc.Restore(actionContext(r), opts)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	s.svc.NotifyRefresh()
	writeJSON(w, http.StatusOK, res)
}
