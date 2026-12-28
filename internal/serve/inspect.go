package serve

import (
	"errors"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/state"
)

// Server-wide vocabulary, not an advertisement of this caller's permissions
// or the capabilities of any particular owner.
var sessionContract = map[string]any{
	"version": 1,
	"compatibility": map[string]any{
		"changes": "additive", "unknown_fields": "ignore", "unknown_enum": "unsupported",
		"missing_capability": false, "capabilities": "advisory; inspect again on reconnect or run change",
	},
	"identity": map[string]any{
		"fields": []string{"host", "id"}, "id": "full, unqualified Session ID",
		"local_host": "local", "local_inspect_host": "", "peer_key": "host/id",
		"run_id": "opaque managed process generation, not a Session ID",
	},
	"enums": map[string][]string{
		"state":        {"", state.Live, state.Crash},
		"activity":     {"", state.Working, state.Idle},
		"lifecycle":    {state.LifecycleLive, state.LifecycleConcluded, state.LifecycleCrashed, state.LifecycleDormant},
		"capabilities": {"send", "stage", "interrupt", "respond", "terminal", "turns", "events", "draft", "history_pages", "run_input"},
		"phase":        {"working", "tool", "waiting", "error", "idle"},
		"history_role": {"user", "assistant", "error", "trace"},
		"event":        {service.EventSnapshot, service.EventTurnsChanged, "status", "live", "reset"},
		"delivery":     {"submitted", "staged", "interrupted", "rejected", "unknown"},
	},
	"lifecycle": "state describes the process; concluded can still be live and does not imply success",
	"inventory": map[string]any{
		"hosts":                  "GET /api/v1/hosts",
		"locations":              "GET /api/v1/locations",
		"sessions":               "GET /api/v1/sessions",
		"client_history_limit":   service.ClientHistoryLimit,
		"client_history":         "local history only; inspect for current connections",
		"preferred_location_key": "opaque live concrete Location key; never input authority",
		"project":                "PATCH with exact_local:true and add_labels:[\"project=VALUE\"]; blank clears",
	},
	"history": map[string]any{
		"start_after": "0", "default_limit": 100, "max_limit": 500,
		"cursor":        "opaque forward page prefix; use only as after for the same Session",
		"recovery":      "on 409 discard partial pages and restart at after=0; follow more until false",
		"without_after": "recent tail only, not a page",
	},
	"events": map[string]any{
		"cursor":   "opaque SSE id scoped to Session and run; not a history page cursor",
		"resume":   []string{"Last-Event-ID", "cursor"},
		"history":  "replace the tail on snapshot and turns.changed; live is provisional",
		"recovery": "on reset discard provisional state and rebuild from forward pages; unavailable closes the stream",
	},
	"delivery": map[string]any{
		"run_input": "local managed only; pin run_id with text and enter:true or interrupt:true",
		"success":   "action dispatched, not agent acceptance or completion",
		"retry":     "never retry automatically; inspect the prompt and saved turns on uncertainty",
	},
	"query": map[string]any{
		"language":               "axql",
		"execute":                "POST /api/v1/query",
		"schema":                 "GET /api/v1/query/schema",
		"complete":               "POST /api/v1/query/complete",
		"statements":             "POST /api/v1/query/statements",
		"max_script_statements":  axql.MaxScriptStatements,
		"statements_per_request": 1,
		"supports_local_only":    true,
		"offset_unit":            "utf8_bytes",
		"paging":                 "repeat query, host, and local_only with next_cursor as cursor under the same login",
		"writes":                 "preview UPDATE or CREATE LOCATION, review rows, then confirm once under the same login and scope; never retry automatically",
	},
}

func (s *Server) handleContract(w http.ResponseWriter, r *http.Request) {
	out := maps.Clone(sessionContract)
	out["scopes"] = s.callerCapabilities(r).Scopes()
	writeJSON(w, http.StatusOK, out)
}

// An encoded host/id path and the host query must never name different
// owners. A malformed query must not silently drop the peer and act locally.
func validSessionHost(r *http.Request) bool {
	id := r.PathValue("id")
	if id == "" || !strings.Contains(r.Pattern, " /api/v1/sessions/") {
		return true
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q["host"]) > 1 {
		return false
	}
	for name := range q {
		if name != "host" && strings.EqualFold(strings.TrimSuffix(strings.TrimSpace(name), "[]"), "host") {
			return false
		}
	}
	valid := func(s string) bool {
		return s != "" && s != "." && s != ".." && utf8.ValidString(s) && strings.TrimSpace(s) == s &&
			!strings.ContainsAny(s, "/\\") && strings.IndexFunc(s, unicode.IsControl) < 0
	}
	// Legacy clients send host= for local IDs. On a qualified path
	// even an empty host is explicit and must match the owner below.
	host := q.Get("host")
	if host != "" && !valid(host) {
		return false
	}
	owner, raw, qualified := strings.Cut(id, "/")
	if !qualified {
		return valid(id)
	}
	return valid(owner) && owner != "local" && valid(raw) && (!q.Has("host") || host == owner)
}

func (s *Server) localTerminalEnabled() bool {
	return !s.noTerminal && terminalSupported()
}

func (s *Server) inspectSession(r *http.Request) (any, error) {
	id, _ := IdentityFromContext(r.Context())
	caps := s.callerCapabilities(r)
	remote := requestTargetsRemoteSession(r)
	// Inspect itself is an authenticated read. Events and all writes also
	// require same-origin access; don't issue a challenge they cannot use.
	sameOrigin := s.sameOrigin(r)
	canInteract := caps.Has(service.ScopeSessionInteract) && (!remote || caps.Has(service.ScopeRemoteWrite))
	canDraft := sameOrigin && id.canUseDrafts() && caps.Has(service.ScopeMetadataWrite) && (!remote || caps.Has(service.ScopeRemoteWrite))
	terminal := s.localTerminalEnabled()
	out, err := s.svc.Inspect(r.Context(), requestSessionKey(r), service.InspectOptions{
		ReadOnly:      !canInteract || !sameOrigin,
		Terminal:      terminal,
		RelayTerminal: !s.noTerminal && s.peerAuth != nil && caps.Has(service.ScopeRemoteWrite),
		Events:        sameOrigin,
		HistoryPages:  sameOrigin,
		RunInput:      sameOrigin,
		Draft:         canDraft,
		Stage:         terminal,
	})
	if err != nil {
		return out, err
	}
	// Service.Inspect derives Draft from !ReadOnly (session:interact), while
	// HTTP /draft is authorized by metadata:write (+ same-origin + identified
	// principal + remote:write when remote). Keep observed-only managed guard.
	if !(out.Managed && out.ObservedOnly) {
		out.Capabilities.Draft = canDraft
	}
	return out, nil
}

func (s *Server) handleRespond(w http.ResponseWriter, r *http.Request) {
	var body service.PromptResponse
	if err := s.decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	receipt, err := s.svc.Respond(actionContext(r), requestSessionKey(r), body)
	if err != nil {
		code := "prompt_changed"
		if errors.Is(err, service.ErrResponseUnknown) {
			code = "delivery_unknown"
		} else if !errors.Is(err, service.ErrPromptChanged) {
			writeServiceErr(w, err)
			return
		}
		if rec, ok := w.(*statusRecorder); ok {
			rec.errorCode = code
		}
		writeJSON(w, http.StatusConflict, map[string]string{"code": code, "error": err.Error()})
		return
	}
	s.svc.NotifyRefresh()
	writeJSON(w, http.StatusOK, receipt)
}
