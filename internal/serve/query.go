package serve

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/service"
)

const (
	maxAXQLRequestBodyBytes int64 = 32 << 10
	// First use may need to index the authorized history. Match the CLI deadline.
	axqlRequestTimeout = 60 * time.Second
)

type axqlErrorEnvelope struct {
	Code        string                   `json:"code"`
	Error       string                   `json:"error"`
	Diagnostics []service.AXQLDiagnostic `json:"diagnostics,omitempty"`
	Rejected    []string                 `json:"rejected,omitempty"`
	Applied     *int                     `json:"applied,omitempty"`
	Failed      []string                 `json:"failed,omitempty"`
}

func writeExactJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeAXQLErrorEnvelope(w http.ResponseWriter, status int, env axqlErrorEnvelope) {
	if rec, ok := w.(*statusRecorder); ok {
		rec.errorCode = env.Code
	}
	writeExactJSON(w, status, env)
}

func writeAXQLError(w http.ResponseWriter, status int, code, msg string, diags []service.AXQLDiagnostic, rejected []string) {
	writeAXQLErrorEnvelope(w, status, axqlErrorEnvelope{
		Code:        code,
		Error:       msg,
		Diagnostics: diags,
		Rejected:    rejected,
	})
}

func (s *Server) queryBodyLimit() int64 {
	if s.maxBodySize > 0 && s.maxBodySize < maxAXQLRequestBodyBytes {
		return s.maxBodySize
	}
	return maxAXQLRequestBodyBytes
}

func (s *Server) decodeAXQLJSON(w http.ResponseWriter, r *http.Request, fields map[string]any) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.queryBodyLimit()))
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		writeAXQLError(w, http.StatusRequestEntityTooLarge, "axql_limit_exceeded", "request body exceeds maximum size", nil, nil)
		return false
	}
	if err != nil || r.URL.RawQuery != "" || service.DecodeAXQLFields(raw, fields) != nil {
		writeAXQLError(w, http.StatusBadRequest, "axql_invalid", "expected one JSON object with query and unique, correctly typed fields in the body only", nil, nil)
		return false
	}
	return true
}

func validateAXQLText(w http.ResponseWriter, query string) bool {
	if len(query) > service.AXQLParseLimits().MaxQueryBytes {
		writeAXQLError(w, http.StatusBadRequest, "axql_limit_exceeded", "query exceeds maximum byte length", nil, nil)
		return false
	}
	if !utf8.ValidString(query) || strings.ContainsRune(query, '\x00') {
		writeAXQLError(w, http.StatusBadRequest, "axql_invalid", "query must be valid UTF-8 without NUL bytes", nil, nil)
		return false
	}
	return true
}

func (s *Server) callerAXQLCapabilities(r *http.Request) service.Capabilities {
	caps := s.callerCapabilities(r)
	id, ok := IdentityFromContext(r.Context())
	if !ok || id.Subject == "" || id.Provider == "" {
		return caps.Intersect(service.ReadOnlyCapabilities())
	}
	return caps
}

func (s *Server) handleAXQL(w http.ResponseWriter, r *http.Request) {
	caps := s.callerAXQLCapabilities(r)
	allowWrite := caps.AllowAXQLWrite()
	var req service.AXQLRequest
	fields := service.AXQLSelectFields(&req)
	fields["confirm"] = &req.Confirm
	if !s.decodeAXQLJSON(w, r, fields) || !validateAXQLText(w, req.Query) {
		return
	}
	id, _ := IdentityFromContext(r.Context())
	scopes := caps.Scopes()
	slices.Sort(scopes)
	req.ClientScope = s.loginScope(id) + ":scopes=" + strings.Join(scopes, ",")

	if strings.TrimSpace(req.Query) == "" {
		writeAXQLError(w, http.StatusBadRequest, "axql_invalid", "query is required", nil, nil)
		return
	}
	if req.PageSize < 0 {
		writeAXQLError(w, http.StatusBadRequest, "axql_invalid", "page_size must be non-negative", nil, nil)
		return
	}
	if _, omitted := fields["cursor"]; !omitted && (req.Cursor == "" || !service.ValidAXQLToken(req.Cursor)) {
		writeAXQLError(w, http.StatusBadRequest, "axql_invalid", "cursor is malformed or exceeds maximum length", nil, nil)
		return
	}
	if _, omitted := fields["confirm"]; !omitted && (req.Confirm == "" || !service.ValidAXQLToken(req.Confirm)) {
		writeAXQLError(w, http.StatusBadRequest, "axql_invalid", "confirm token is malformed or exceeds maximum length", nil, nil)
		return
	}
	if !allowWrite && strings.TrimSpace(req.Confirm) != "" {
		s.telemetry.recordAuthFailure("forbidden")
		writeAXQLError(w, http.StatusForbidden, "axql_read_only", "AXQL writes are disabled in read-only mode", nil, nil)
		return
	}

	ctx, cancel := context.WithTimeout(actionContext(r), axqlRequestTimeout)
	defer cancel()

	resp, err := s.svc.AXQLWithCapabilities(ctx, req, caps)
	if err != nil {
		s.writeAXQLServiceErr(w, r, err)
		return
	}
	if resp.Columns == nil {
		resp.Columns = []string{}
	}
	if resp.Rows == nil {
		resp.Rows = [][]any{}
	}
	writeExactJSON(w, http.StatusOK, resp)
}

func (s *Server) writeAXQLServiceErr(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, context.Canceled) && r.Context().Err() == context.Canceled {
		writeAXQLError(w, 499, "client_closed", "request canceled", nil, nil)
		return
	}
	if errors.Is(err, context.DeadlineExceeded) {
		writeAXQLError(w, http.StatusGatewayTimeout, "timeout", "query timed out", nil, nil)
		return
	}
	if code, status, msg, ok := service.ClassifyAXQLErr(err); ok {
		if status == http.StatusForbidden {
			s.telemetry.recordAuthFailure("forbidden")
		}
		env := axqlErrorEnvelope{
			Code:  code,
			Error: msg,
		}
		if ae, matched := service.AsAXQLError(err); matched {
			env.Diagnostics = ae.Diagnostics
			env.Rejected = ae.Rejected
			if ae.Category == service.AXQLErrPartial || ae.Applied > 0 || len(ae.Failed) > 0 {
				applied := ae.Applied
				env.Applied = &applied
				env.Failed = ae.Failed
			}
		}
		if status >= 500 {
			env = axqlErrorEnvelope{Code: code, Error: "query execution failed"}
		}
		writeAXQLErrorEnvelope(w, status, env)
		return
	}
	if xerr, ok := axql.AsError(err); ok {
		code := "axql_invalid"
		diags := make([]service.AXQLDiagnostic, 0, len(xerr.Diagnostics))
		for _, d := range xerr.Diagnostics {
			if d.Kind == axql.DiagLimit {
				code = "axql_limit_exceeded"
			}
			diags = append(diags, service.AXQLDiagnostic{
				Kind:    string(d.Kind),
				Code:    d.Code,
				Message: d.Message,
				Start:   d.Span.Start,
				End:     d.Span.End,
				Hint:    d.Hint,
			})
		}
		writeAXQLError(w, http.StatusBadRequest, code, xerr.Error(), diags, nil)
		return
	}
	code, msg := service.ClassifyServiceErr(err)
	status := serviceErrStatus(err)
	if status >= 500 {
		msg = "query execution failed"
	}
	writeAXQLError(w, status, code, msg, nil, nil)
}

func (s *Server) handleAXQLSchema(w http.ResponseWriter, r *http.Request) {
	var cfg config.Config
	if s.svc != nil {
		loaded, err := s.svc.LocalConfig()
		if err != nil {
			s.writeAXQLServiceErr(w, r, err)
			return
		}
		cfg = loaded
	}
	writeExactJSON(w, http.StatusOK, struct {
		service.AXQLSchema
		LocalOnly    bool  `json:"local_only"`
		MaxBodyBytes int64 `json:"max_body_bytes"`
	}{
		AXQLSchema:   service.AXQLSchemaInfoFor(cfg, s.callerAXQLCapabilities(r)),
		LocalOnly:    s.svc != nil && s.svc.AXQLLocalOnly(),
		MaxBodyBytes: s.queryBodyLimit(),
	})
}

func (s *Server) decodeAXQLEditor(w http.ResponseWriter, r *http.Request) (string, *int, bool) {
	var query string
	var offset *int
	if !s.decodeAXQLJSON(w, r, map[string]any{"query": &query, "cursor": &offset}) || !validateAXQLText(w, query) {
		return "", nil, false
	}
	if offset != nil {
		cursor := *offset
		if cursor < 0 || cursor > len(query) || cursor < len(query) && !utf8.RuneStart(query[cursor]) {
			writeAXQLError(w, http.StatusBadRequest, "axql_invalid", "cursor must be a UTF-8 character boundary in the query (byte offset)", nil, nil)
			return "", nil, false
		}
	}
	return query, offset, true
}

func (s *Server) handleAXQLStatements(w http.ResponseWriter, r *http.Request) {
	query, cursor, ok := s.decodeAXQLEditor(w, r)
	if !ok {
		return
	}
	spans := []axql.Span{}
	if cursor == nil {
		parts, err := axql.SplitStatements(query)
		if err != nil {
			s.writeAXQLServiceErr(w, r, err)
			return
		}
		for _, part := range parts {
			spans = append(spans, part.Span)
		}
	} else {
		part, found, err := axql.StatementAt(query, *cursor)
		if err != nil {
			s.writeAXQLServiceErr(w, r, err)
			return
		}
		if found {
			spans = append(spans, part.Span)
		}
	}
	writeExactJSON(w, http.StatusOK, map[string][]axql.Span{"statements": spans})
}

func isTranscriptCompletionCandidate(entity string, c axql.CompletionCandidate) bool {
	if c.Kind == axql.CompEntity {
		return axql.IsTranscriptEntity(c.Label)
	}
	if c.Kind == axql.CompField {
		if axql.IsTranscriptEntity(entity) {
			return true
		}
		if qual, _, ok := strings.Cut(c.Label, "."); ok && axql.IsTranscriptEntity(qual) {
			return true
		}
		if qual, _, ok := strings.Cut(c.InsertText, "."); ok && axql.IsTranscriptEntity(qual) {
			return true
		}
	}
	return false
}

func filterAXQLCompletion(res axql.CompletionResult, query string, cursor int, caps service.Capabilities, localOnly bool) axql.CompletionResult {
	canBatch := caps.Has(service.ScopeBatchWrite)
	canMeta := canBatch && caps.Has(service.ScopeMetadataWrite)
	canPlace := canBatch && caps.Has(service.ScopeSessionLifecycle)
	canCreate := canBatch && caps.Has(service.ScopeLocationWrite)
	canUpdate := canMeta || canPlace
	canRemote := caps.Has(service.ScopeRemoteWrite)
	canReadTranscript := caps.Has(service.ScopeTranscriptRead)
	allowRemoteKeyword := canRemote && !localOnly

	scope := axql.InspectCompletionScope(query, cursor)
	if (!canReadTranscript && (axql.IsTranscriptEntity(res.Entity) || scope.HasTranscriptRef)) ||
		(scope.StatementKind == axql.StmtCreate && !canCreate) ||
		(scope.StatementKind == axql.StmtDelete && (!canMeta && !canCreate ||
			res.Context != "delete_from" && res.Context != "from_entity" &&
				(res.Entity == axql.EntitySessions && !canMeta || res.Entity == axql.EntityLocations && !canCreate))) ||
		(scope.StatementKind == axql.StmtUpdate && !canUpdate) ||
		(scope.StatementKind == axql.StmtUpdate && scope.HasSetLocation && !canPlace) ||
		(scope.StatementKind == axql.StmtUpdate && scope.HasSetMetadata && !canMeta) {
		res.Candidates = []axql.CompletionCandidate{}
		return res
	}

	if !canMeta || !canPlace || !canCreate || !allowRemoteKeyword || !canReadTranscript {
		filtered := make([]axql.CompletionCandidate, 0, len(res.Candidates))
		for _, c := range res.Candidates {
			if c.Kind == axql.CompKeyword && c.Label == "DELETE" && !canMeta && !canCreate ||
				scope.StatementKind == axql.StmtDelete && c.Kind == axql.CompEntity &&
					(c.Label == axql.EntitySessions && !canMeta || c.Label == axql.EntityLocations && !canCreate) {
				continue
			}
			if !canReadTranscript && isTranscriptCompletionCandidate(res.Entity, c) {
				continue
			}
			if !canCreate && (res.Context == "create_target" || res.Context == "create_name" ||
				c.Kind == axql.CompKeyword && (c.Label == "CREATE" || c.Label == "LOCATION")) {
				continue
			}
			if !canUpdate && (res.Context == "update_entity" || res.Context == "set_field" || res.Context == "set_value" ||
				c.Kind == axql.CompKeyword && (c.Label == "UPDATE" || c.Label == "SET")) {
				continue
			}
			// Gate ON for remote CREATE/UPDATE clauses only; never strip JOIN ... ON in SELECT.
			if (!allowRemoteKeyword || (!canCreate && !canUpdate)) &&
				(res.Context == "target_host" || (scope.StatementKind != axql.StmtSelect && c.Kind == axql.CompKeyword && c.Label == "ON")) {
				continue
			}
			if res.Context == "set_field" && c.Kind == axql.CompField {
				if c.Label == axql.SessionFieldLocation {
					if !canPlace {
						continue
					}
				} else if !canMeta {
					continue
				}
			}
			if res.Context == "set_value" && !canMeta {
				continue
			}
			filtered = append(filtered, c)
		}
		res.Candidates = filtered
	}
	if res.Candidates == nil {
		res.Candidates = []axql.CompletionCandidate{}
	}
	return res
}

func (s *Server) handleAXQLComplete(w http.ResponseWriter, r *http.Request) {
	query, offset, ok := s.decodeAXQLEditor(w, r)
	if !ok {
		return
	}
	cursor := len(query)
	if offset != nil {
		cursor = *offset
	}

	res := axql.Complete(query, cursor)
	localOnly := s.svc != nil && s.svc.AXQLLocalOnly()
	res = filterAXQLCompletion(res, query, cursor, s.callerAXQLCapabilities(r), localOnly)
	writeExactJSON(w, http.StatusOK, res)
}
