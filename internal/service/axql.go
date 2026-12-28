package service

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/peerlink"
)

const (
	// DefaultAXQLPageSize is the default SELECT page size when PageSize is 0.
	DefaultAXQLPageSize = 100
	// MaxAXQLPageSize is the upper bound for SELECT PageSize.
	MaxAXQLPageSize = 500
	// MaxAXQLResultRows bounds the total logical SELECT result size to prevent
	// unbounded scans or silent truncation.
	MaxAXQLResultRows = 5000
	// MaxAXQLUpdateRows bounds the number of sessions an archive UPDATE may match.
	MaxAXQLUpdateRows = 500
	// MaxAXQLPlacementRows bounds the number of sessions a placement UPDATE
	// (SET location = ...) may select and place in a single confirmation.
	MaxAXQLPlacementRows = 20
	// AXQLCursorTTL is how long a snapshot-bound paging cursor remains valid.
	AXQLCursorTTL = 5 * time.Minute
	// AXQLConfirmTTL is how long an UPDATE preview confirmation token remains valid.
	AXQLConfirmTTL = 2 * time.Minute
)

// AXQLErrorCategory identifies the stable machine-readable category of an AXQL error.
type AXQLErrorCategory string

const (
	AXQLErrInvalid          AXQLErrorCategory = "axql_invalid"
	AXQLErrLimitExceeded    AXQLErrorCategory = "axql_limit_exceeded"
	AXQLErrReadOnly         AXQLErrorCategory = "axql_read_only"
	AXQLErrStaleCursor      AXQLErrorCategory = "axql_stale_cursor"
	AXQLErrStaleConfirm     AXQLErrorCategory = "axql_stale_confirm"
	AXQLErrMutationRejected AXQLErrorCategory = "axql_mutation_rejected"
	AXQLErrPartial          AXQLErrorCategory = "axql_partial"
	AXQLErrPeerUnavailable  AXQLErrorCategory = "axql_peer_unavailable"
)

var (
	// ErrAXQLInvalid indicates a syntax, schema, type, semantic, or request
	// validation failure detected before scanning (HTTP 400).
	ErrAXQLInvalid = fmt.Errorf("%w: invalid axql query", ErrInvalidInput)

	// ErrAXQLLimitExceeded indicates a query, page size, or result set exceeded
	// bounded AXQL limits (HTTP 400).
	ErrAXQLLimitExceeded = fmt.Errorf("%w: axql limit exceeded", ErrInvalidInput)

	// ErrAXQLReadOnly indicates an UPDATE statement was attempted when writes
	// are disallowed (HTTP 403).
	ErrAXQLReadOnly = errors.New("axql updates are disabled in read-only mode")

	// ErrAXQLStaleCursor indicates a paging cursor is expired, malformed,
	// tampered, mismatched, or invalidated by snapshot/scope changes (HTTP 409).
	ErrAXQLStaleCursor = errors.New("axql paging cursor is stale or invalid")

	// ErrAXQLStaleConfirm indicates an UPDATE confirmation token is expired,
	// already used (replayed), mismatched, or invalidated by state changes (HTTP 409).
	ErrAXQLStaleConfirm = errors.New("axql confirmation is stale, already used, or does not match current state")

	// ErrAXQLMutationRejected indicates an UPDATE matched one or more sessions
	// that cannot be archived safely (live, remote, native pane, observed-only,
	// non-agent, unknown, or ambiguous identity; HTTP 409).
	ErrAXQLMutationRejected = errors.New("axql update rejected")

	// ErrAXQLPartial indicates a confirmed UPDATE archived only part of the
	// batch (or failed to persist some targets) after consuming its confirm
	// token (HTTP 409).
	ErrAXQLPartial = errors.New("axql update partially applied")

	// ErrAXQLPeerUnavailable means an explicitly selected peer is unavailable.
	ErrAXQLPeerUnavailable = errors.New("axql peer unavailable")
)

// AXQLDiagnostic carries a structured, span-located query diagnostic.
type AXQLDiagnostic struct {
	Kind    string `json:"kind"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
	Start   int    `json:"start"`
	End     int    `json:"end"`
	Hint    string `json:"hint,omitempty"`
}

// AXQLError is a typed error returned by Service.AXQL with stable category
// classification, HTTP status recommendation, optional query diagnostics,
// optional rejected target keys, and optional partial-archive details.
type AXQLError struct {
	Category    AXQLErrorCategory `json:"code"`
	HTTPStatus  int               `json:"-"`
	Message     string            `json:"error"`
	Diagnostics []AXQLDiagnostic  `json:"diagnostics,omitempty"`
	Rejected    []string          `json:"rejected,omitempty"`
	Applied     int               `json:"applied,omitempty"`
	Failed      []string          `json:"failed,omitempty"`
	sentinel    error
	cause       error
}

func (e *AXQLError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	if e.sentinel != nil {
		return e.sentinel.Error()
	}
	if e.cause != nil {
		return e.cause.Error()
	}
	return string(e.Category)
}

func (e *AXQLError) Unwrap() []error {
	if e == nil {
		return nil
	}
	var out []error
	if e.sentinel != nil {
		out = append(out, e.sentinel)
	}
	if e.cause != nil {
		out = append(out, e.cause)
	}
	return out
}

// AsAXQLError extracts a typed *AXQLError from err when present.
func AsAXQLError(err error) (*AXQLError, bool) {
	var ae *AXQLError
	if errors.As(err, &ae) {
		return ae, true
	}
	return nil, false
}

// ClassifyAXQLErr maps typed AXQL errors to stable error codes and HTTP statuses.
// Callers (such as internal/serve) can check ok before falling back to
// ClassifyServiceErr.
func ClassifyAXQLErr(err error) (code string, status int, msg string, ok bool) {
	if err == nil {
		return "", 0, "", false
	}
	if ae, matched := AsAXQLError(err); matched {
		st := ae.HTTPStatus
		if st == 0 {
			st = axqlCategoryHTTPStatus(ae.Category)
		}
		return string(ae.Category), st, ae.Error(), true
	}
	switch {
	case errors.Is(err, ErrAXQLReadOnly):
		return string(AXQLErrReadOnly), http.StatusForbidden, err.Error(), true
	case errors.Is(err, ErrAXQLStaleCursor):
		return string(AXQLErrStaleCursor), http.StatusConflict, err.Error(), true
	case errors.Is(err, ErrAXQLStaleConfirm):
		return string(AXQLErrStaleConfirm), http.StatusConflict, err.Error(), true
	case errors.Is(err, ErrAXQLMutationRejected):
		return string(AXQLErrMutationRejected), http.StatusConflict, err.Error(), true
	case errors.Is(err, ErrAXQLPartial):
		return string(AXQLErrPartial), http.StatusConflict, err.Error(), true
	case errors.Is(err, ErrAXQLPeerUnavailable):
		return string(AXQLErrPeerUnavailable), http.StatusServiceUnavailable, err.Error(), true
	case errors.Is(err, ErrAXQLLimitExceeded):
		return string(AXQLErrLimitExceeded), http.StatusBadRequest, err.Error(), true
	case errors.Is(err, ErrAXQLInvalid):
		return string(AXQLErrInvalid), http.StatusBadRequest, err.Error(), true
	default:
		return "", 0, "", false
	}
}

func axqlCategoryHTTPStatus(cat AXQLErrorCategory) int {
	switch cat {
	case AXQLErrReadOnly:
		return http.StatusForbidden
	case AXQLErrStaleCursor, AXQLErrStaleConfirm, AXQLErrMutationRejected, AXQLErrPartial:
		return http.StatusConflict
	case AXQLErrPeerUnavailable:
		return http.StatusServiceUnavailable
	case AXQLErrInvalid, AXQLErrLimitExceeded:
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}

// AXQLRequest executes a typed AXQL SELECT, UPDATE, or CREATE statement through Service.
type AXQLRequest struct {
	Query          string             `json:"query"`
	Host           string             `json:"host,omitempty"`
	PageSize       int                `json:"page_size,omitempty"`
	Cursor         string             `json:"cursor,omitempty"`
	Confirm        string             `json:"confirm,omitempty"`
	LocalOnly      bool               `json:"local_only,omitempty"`
	Peer           string             `json:"-"` // picker-only: one configured peer, never local
	OwnerHistory   bool               `json:"-"` // local CLI and picker only, never HTTP
	AllowCallerMux bool               `json:"-"` // local interactive CLI/picker only; never HTTP or MCP
	ClientScope    string             `json:"-"` // opaque authenticated login binding; never accepted on the wire
	boundsOverride *config.AXQLConfig // internal clamped bounds for remote AXQL
	transcriptHost string             // presentation alias only; never an outbound route
	writeHost      string             // peer UPDATE projection only; never an outbound route
	fromPeer       bool               // local-only on the receiver does not mean local origin
}

func clampAXQLConfig(base config.AXQLConfig, limit *config.AXQLConfig) config.AXQLConfig {
	if limit == nil {
		return base
	}
	effResult := base.EffectiveMaxResultRows()
	if limit.MaxResultRows > 0 && limit.MaxResultRows < effResult {
		effResult = limit.MaxResultRows
	}
	effUpdate := base.EffectiveMaxUpdateRows()
	if limit.MaxUpdateRows > 0 && limit.MaxUpdateRows < effUpdate {
		effUpdate = limit.MaxUpdateRows
	}
	effPlace := base.EffectiveMaxPlacementRows()
	if limit.MaxPlacementRows > 0 && limit.MaxPlacementRows < effPlace {
		effPlace = limit.MaxPlacementRows
	}
	return config.AXQLConfig{
		MaxResultRows:    effResult,
		MaxUpdateRows:    effUpdate,
		MaxPlacementRows: effPlace,
	}
}

// AXQLResponse is the structured result of executing an AXQL statement.
//
// Keys aligns 1-to-1 with Rows independent of SELECT projection and is always
// unique, deterministic, and opaque (never exposing internal socket paths,
// control characters, or raw grouped values):
//   - For single-table non-aggregated "sessions" and "session_activity", Keys[i]
//     is the host-qualified stable Session key ("id" locally, "host/id" on a peer).
//   - For single-table non-aggregated "locations" and "location_occupancy",
//     Keys[i] is an opaque deterministic Location key ("loc:<hex>").
//   - For single-table non-aggregated "hosts" and "host_summary", Keys[i] is an
//     opaque, non-routable host key ("host:local" or "host:<hex>").
//   - For single-table non-aggregated "messages", Keys[i] is "msg:<hex>".
//   - For single-table non-aggregated "session_locations", Keys[i] is "sloc:<hex>".
//   - For joins and aggregated queries, Keys[i] is an opaque composite row/group
//     key ("row:<hex>" or "grp:<hex>").
//
// SessionKeys aligns 1-to-1 with Rows only when the query is non-aggregated
// and its left source has an unambiguous originating Session ("sessions",
// "messages", "session_activity", or "session_locations"); omitted otherwise.
type AXQLResponse struct {
	// Picker-only evidence from the original owner snapshot, independent of
	// projection. Frozen history rows cannot become actionable on reconnect.
	VerifiedHosts       map[string]bool `json:"-"`
	Kind                string          `json:"kind,omitempty"`
	Entity              string          `json:"entity"`
	Host                string          `json:"host,omitempty"`
	Aggregated          bool            `json:"aggregated,omitempty"`
	Columns             []string        `json:"columns"`
	ColumnTypes         []string        `json:"column_types,omitempty"`
	Rows                [][]any         `json:"rows"`
	Keys                []string        `json:"keys,omitempty"`
	SessionKeys         []string        `json:"session_keys,omitempty"`
	NextCursor          string          `json:"next_cursor,omitempty"`
	Total               int             `json:"total"`
	PageSize            int             `json:"page_size,omitempty"`
	HasMore             bool            `json:"has_more,omitempty"`
	Preview             string          `json:"preview,omitempty"`
	Confirm             string          `json:"confirm,omitempty"`
	RequiresConfirm     bool            `json:"requires_confirm,omitempty"`
	Action              string          `json:"action,omitempty"`
	RequestedStatus     string          `json:"requested_status,omitempty"`
	Destination         string          `json:"destination,omitempty"`
	DestinationMux      string          `json:"destination_mux,omitempty"`
	DestinationInstance string          `json:"destination_instance,omitempty"`
	DestinationParentID string          `json:"destination_parent_id,omitempty"`
	Applied             int             `json:"applied"`
	Unchanged           int             `json:"unchanged,omitempty"`
	AlreadyArchived     int             `json:"already_archived,omitempty"`
	AlreadyPlaced       int             `json:"already_placed,omitempty"`
	WillResume          int             `json:"will_resume,omitempty"`
	WillUnarchive       int             `json:"will_unarchive,omitempty"`
	WillMove            int             `json:"will_move,omitempty"`
	WillPrefer          int             `json:"will_prefer,omitempty"`
	ReadOnly            bool            `json:"read_only,omitempty"`
	SnapshotAt          time.Time       `json:"snapshot_at,omitzero"`
	ExpiresAt           time.Time       `json:"expires_at,omitzero"`
}

// AXQLSupport advertises AXQL capabilities, bounds, and write availability for
// HTTP contract/health responses, CLI help, and TUI clients.
type AXQLSupport struct {
	Enabled               bool     `json:"enabled"`
	AllowWrite            bool     `json:"allow_write"`
	ReadOnly              bool     `json:"read_only"`
	Scopes                []string `json:"scopes,omitempty"`
	Entities              []string `json:"entities"`
	ReadOnlyEntities      []string `json:"read_only_entities"`
	WritableEntities      []string `json:"writable_entities,omitempty"`
	WritableActions       []string `json:"writable_actions,omitempty"`
	AllowedUpdateStatuses []string `json:"allowed_update_statuses,omitempty"`
	AllowedUpdateFields   []string `json:"allowed_update_fields,omitempty"`
	CreatableEntities     []string `json:"creatable_entities,omitempty"`
	DeletableEntities     []string `json:"deletable_entities,omitempty"`
	DefaultPageSize       int      `json:"default_page_size"`
	MaxPageSize           int      `json:"max_page_size"`
	MaxResultRows         int      `json:"max_result_rows"`
	MaxUpdateRows         int      `json:"max_update_rows"`
	MaxPlacementRows      int      `json:"max_placement_rows"`
	CursorTTLSeconds      int      `json:"cursor_ttl_seconds"`
	ConfirmTTLSeconds     int      `json:"confirm_ttl_seconds"`
}

// AXQLLocalOnly reports whether the service restricts every query to this host.
func (s *Service) AXQLLocalOnly() bool { return s.localOnly }

// AXQLSupportInfoFor returns AXQL capability metadata derived strictly from
// cfg.AXQL bounds and caps.
func AXQLSupportInfoFor(cfg config.Config, caps Capabilities) AXQLSupport {
	canBatch := caps.Has(ScopeBatchWrite)
	canMeta := canBatch && caps.Has(ScopeMetadataWrite)
	canPlace := canBatch && caps.Has(ScopeSessionLifecycle)
	canCreate := canBatch && caps.Has(ScopeLocationWrite)
	canTranscript := caps.Has(ScopeTranscriptRead)
	allowWrite := caps.AllowAXQLWrite()

	entities := axql.EntityNames(canTranscript)

	sup := AXQLSupport{
		Enabled:           true,
		AllowWrite:        allowWrite,
		ReadOnly:          !allowWrite,
		Scopes:            caps.Scopes(),
		Entities:          entities,
		DefaultPageSize:   DefaultAXQLPageSize,
		MaxPageSize:       MaxAXQLPageSize,
		MaxResultRows:     cfg.AXQL.EffectiveMaxResultRows(),
		MaxUpdateRows:     cfg.AXQL.EffectiveMaxUpdateRows(),
		MaxPlacementRows:  cfg.AXQL.EffectiveMaxPlacementRows(),
		CursorTTLSeconds:  int(AXQLCursorTTL.Seconds()),
		ConfirmTTLSeconds: int(AXQLConfirmTTL.Seconds()),
	}
	sup.ReadOnlyEntities = slices.Clone(entities)
	if !allowWrite {
		return sup
	}
	if canMeta || canPlace {
		sup.WritableEntities = []string{axql.EntitySessions}
		sup.ReadOnlyEntities = slices.DeleteFunc(sup.ReadOnlyEntities, func(name string) bool {
			return name == axql.EntitySessions
		})
	}
	if canMeta {
		sup.WritableActions = append(sup.WritableActions, axqlArchiveAction, axqlMetadataAction)
		sup.AllowedUpdateStatuses = []string{axql.StatusArchived, axql.StatusClosed}
		sup.AllowedUpdateFields = append(sup.AllowedUpdateFields,
			axql.SessionFieldStatus,
			axql.SessionFieldName,
			axql.SessionFieldGroup,
			axql.SessionFieldLabels,
			axql.SessionFieldArchived,
		)
	}
	if canPlace {
		sup.WritableActions = append(sup.WritableActions, axqlPlaceAction)
		sup.AllowedUpdateFields = append(sup.AllowedUpdateFields, axql.SessionFieldLocation)
	}
	if canCreate {
		sup.WritableActions = append(sup.WritableActions, axqlCreateAction)
		sup.CreatableEntities = []string{axql.EntityLocations}
		sup.WritableEntities = append(sup.WritableEntities, axql.EntityLocations)
		sup.ReadOnlyEntities = slices.DeleteFunc(sup.ReadOnlyEntities, func(name string) bool {
			return name == axql.EntityLocations
		})
	}
	if canMeta {
		sup.DeletableEntities = append(sup.DeletableEntities, axql.EntitySessions)
	}
	if canCreate {
		sup.DeletableEntities = append(sup.DeletableEntities, axql.EntityLocations)
	}
	if len(sup.DeletableEntities) > 0 {
		sup.WritableActions = append(sup.WritableActions, axqlDeleteAction)
	}
	return sup
}

// AXQLSupportInfo returns AXQL capability metadata for the given write permission.
// When allowWrite is false, WritableEntities, WritableActions, AllowedUpdateStatuses,
// AllowedUpdateFields, and CreatableEntities are empty and ReadOnly is true.
func AXQLSupportInfo(allowWrite bool) AXQLSupport {
	if allowWrite {
		return AXQLSupportInfoFor(config.Config{}, AllCapabilities())
	}
	return AXQLSupportInfoFor(config.Config{}, ReadOnlyCapabilities())
}

// AXQLParseLimitsFor returns the exact parser and execution bounds enforced for
// cfg so schema endpoints and clients advertise the same limits.
func AXQLParseLimitsFor(cfg config.Config) axql.Limits {
	lim := axql.DefaultLimits()
	lim.MaxLimit = cfg.AXQL.EffectiveMaxResultRows()
	return lim
}

// AXQLParseLimits returns the default parser and execution bounds enforced by
// Service.AXQL.
func AXQLParseLimits() axql.Limits {
	return AXQLParseLimitsFor(config.Config{})
}

func axqlUpperParseLimits() axql.Limits {
	lim := axql.DefaultLimits()
	lim.MaxLimit = config.MaxAllowedAXQLResultRows
	return lim
}

// axqlNowFunc is overridden only in package tests to verify TTL expiry cleanly.
var axqlNowFunc = func() time.Time { return time.Now().UTC() }

func axqlNow() time.Time { return axqlNowFunc().UTC() }

func parseServiceAXQL(query string) (*axql.Query, error) {
	if strings.ContainsRune(query, '\x00') {
		return nil, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, "axql query contains invalid NUL byte", nil, nil, nil)
	}
	if strings.TrimSpace(query) == "" {
		return nil, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, "axql query is empty", nil, nil, nil)
	}
	q, err := axql.ParseWithOptions(query, axql.ParseOptions{Limits: axqlUpperParseLimits()})
	if err != nil {
		return nil, wrapEngineAXQLError(err)
	}
	return q, nil
}

func requireAXQLCapability(caps Capabilities, neededScope, opDesc string) error {
	if caps.Has(ScopeBatchWrite) && caps.Has(neededScope) {
		return nil
	}
	if !caps.AllowAXQLWrite() {
		return newAXQLError(AXQLErrReadOnly, ErrAXQLReadOnly, opDesc+" statements are disabled in read-only mode", nil, nil, nil)
	}
	if !caps.Has(ScopeBatchWrite) {
		return newAXQLError(AXQLErrReadOnly, ErrAXQLReadOnly, opDesc+" requires "+ScopeBatchWrite+" scope", nil, nil, nil)
	}
	return newAXQLError(AXQLErrReadOnly, ErrAXQLReadOnly, opDesc+" requires "+neededScope+" scope", nil, nil, nil)
}

func newAXQLError(cat AXQLErrorCategory, sentinel error, msg string, diags []AXQLDiagnostic, rejected []string, cause error) *AXQLError {
	return &AXQLError{
		Category:    cat,
		HTTPStatus:  axqlCategoryHTTPStatus(cat),
		Message:     msg,
		Diagnostics: diags,
		Rejected:    rejected,
		sentinel:    sentinel,
		cause:       cause,
	}
}

func wrapEngineAXQLError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if _, ok := AsAXQLError(err); ok {
		return err
	}
	aerr, ok := axql.AsError(err)
	if !ok {
		return newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, err.Error(), nil, nil, err)
	}
	diags := make([]AXQLDiagnostic, 0, len(aerr.Diagnostics))
	isLimit := false
	for _, d := range aerr.Diagnostics {
		if d.Kind == axql.DiagLimit {
			isLimit = true
		}
		diags = append(diags, AXQLDiagnostic{
			Kind:    string(d.Kind),
			Code:    d.Code,
			Message: d.Message,
			Start:   d.Span.Start,
			End:     d.Span.End,
			Hint:    d.Hint,
		})
	}
	if isLimit {
		return newAXQLError(AXQLErrLimitExceeded, ErrAXQLLimitExceeded, aerr.Error(), diags, nil, aerr)
	}
	return newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, aerr.Error(), diags, nil, aerr)
}

// AXQL executes a typed AXQL SELECT or UPDATE statement against a real
// authorized Service snapshot.
//
// Validation always occurs before scanning. SELECT supports stable paging bound
// to snapshot, query, scope, and pinned UTC time via opaque HMAC-verified
// cursors reusable across CLI processes (and backed by a bounded immutable
// in-memory snapshot cache for in-process paging). UPDATE requires
// allowWrite == true, produces a non-destructive preview bound to exact plan,
// rows, and revision first, and only archives stopped local saved sessions
// after fresh single-use confirmation and immediate full revalidation.
func (s *Service) AXQL(ctx context.Context, req AXQLRequest, allowWrite bool) (AXQLResponse, error) {
	if allowWrite {
		return s.AXQLWithCapabilities(ctx, req, AllCapabilities())
	}
	// Local CLI/picker owner read-only SELECT path (OwnerHistory is never
	// accepted on HTTP, MCP, or peer wire payloads). Never auto-grant when
	// ClientScope or transcriptHost is set.
	if req.OwnerHistory && req.ClientScope == "" && req.transcriptHost == "" {
		ownerRead, err := CapabilitiesFromScopes([]string{ScopeRead, ScopeTranscriptRead}, false)
		if err != nil {
			return AXQLResponse{}, err
		}
		return s.AXQLWithCapabilities(ctx, req, ownerRead)
	}
	return s.AXQLWithCapabilities(ctx, req, ReadOnlyCapabilities())
}

// AXQLWithCapabilities executes a typed AXQL SELECT, UPDATE, or CREATE
// statement enforcing per-action capability scopes and configured AXQL bounds.
func (s *Service) AXQLWithCapabilities(ctx context.Context, req AXQLRequest, caps Capabilities) (AXQLResponse, error) {
	if s == nil {
		return AXQLResponse{}, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, "service is nil", nil, nil, nil)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return AXQLResponse{}, err
	}

	// Step 1: Parse and strictly validate the statement before any scan.
	q, err := parseServiceAXQL(req.Query)
	if err != nil {
		return AXQLResponse{}, err
	}

	targetHost, err := resolveAXQLTargetHost(q.TargetHost(), req.Host, req.Peer)
	if err != nil {
		return AXQLResponse{}, err
	}
	if strings.EqualFold(targetHost, "local") {
		req.LocalOnly = true
		targetHost = ""
	}

	if targetHost != "" && (req.LocalOnly || s.localOnly) {
		return AXQLResponse{}, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, fmt.Sprintf("cannot target remote host %q in local-only mode", targetHost), nil, nil, nil)
	}
	if req.Peer != "" && (req.LocalOnly || s.localOnly) {
		return AXQLResponse{}, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, "cannot select a peer in local-only mode", nil, nil, nil)
	}
	plan := planAXQLSources(q)
	if q.Kind() != axql.StmtSelect && plan.needTranscript {
		return AXQLResponse{}, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, "transcript sources are only valid in SELECT statements", nil, nil, nil)
	}
	if req.fromPeer && (q.Kind() == axql.StmtUpdate) != (req.writeHost != "") {
		return AXQLResponse{}, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, "peer UPDATE requires an explicit write host and no other statement accepts one", nil, nil, nil)
	}
	if req.transcriptHost != "" {
		if q.Kind() != axql.StmtSelect || !plan.needTranscript {
			return AXQLResponse{}, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, "transcript host presentation alias is only valid for transcript SELECT queries", nil, nil, nil)
		}
		alias := strings.TrimSpace(req.transcriptHost)
		if strings.EqualFold(alias, "local") || !peerlink.ValidPeerName(alias) {
			return AXQLResponse{}, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, fmt.Sprintf("invalid transcript host %q", req.transcriptHost), nil, nil, nil)
		}
	}

	// A literal or derived SELECT without catalog sources has nothing to
	// fetch. In particular, a projected host name never selects a peer.
	if q.Kind() == axql.StmtSelect && !plan.needCatalog() && !plan.needHostData() {
		req.LocalOnly = true
	}
	if !plan.needHostData() || s.localOnly || req.LocalOnly || plan.needTranscript {
		req.OwnerHistory = false
	}
	switch q.Kind() {
	case axql.StmtSelect:
		if !caps.Has(ScopeRead) {
			return AXQLResponse{}, newAXQLError(AXQLErrReadOnly, ErrAXQLReadOnly, "AXQL SELECT requires "+ScopeRead+" scope", nil, nil, ErrForbidden)
		}
		if plan.needTranscript {
			if !caps.Has(ScopeTranscriptRead) {
				return AXQLResponse{}, newAXQLError(AXQLErrReadOnly, ErrAXQLReadOnly, "AXQL transcript access requires "+ScopeTranscriptRead+" scope", nil, nil, ErrForbidden)
			}
			if remoteHost := cmp.Or(targetHost, strings.TrimSpace(req.Peer)); remoteHost != "" {
				return s.executeRemoteAXQL(ctx, req, q, caps, remoteHost)
			}
			return s.executeAXQLSelect(ctx, req, q, caps)
		}
		if targetHost != "" {
			req.Peer = targetHost
		}
		resp, err := s.executeAXQLSelect(ctx, req, q, caps)
		if err == nil && targetHost != "" {
			resp.Host = targetHost
		}
		return resp, err
	case axql.StmtDelete:
		if targetHost != "" || req.Peer != "" || req.fromPeer {
			return AXQLResponse{}, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, "DELETE is local only; peer requests are not permitted", nil, nil, nil)
		}
		return s.executeAXQLDelete(ctx, req, q, caps)
	case axql.StmtUpdate:
		if targetHost != "" {
			return s.executeRemoteAXQL(ctx, req, q, caps, targetHost)
		}
		return s.executeAXQLUpdate(ctx, req, q, caps)
	case axql.StmtCreate:
		if targetHost != "" {
			return s.executeRemoteAXQL(ctx, req, q, caps, targetHost)
		}
		return s.executeAXQLCreate(ctx, req, q, caps)
	default:
		return AXQLResponse{}, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, fmt.Sprintf("unsupported axql statement kind %q", q.Kind()), nil, nil, nil)
	}
}

func sameAXQLHost(a, b string) bool {
	if strings.EqualFold(a, "local") && strings.EqualFold(b, "local") {
		return true
	}
	return a == b
}

func resolveAXQLTargetHost(sqlHost, reqHost, peerHost string) (string, error) {
	sqlHost = strings.TrimSpace(sqlHost)
	reqHost = strings.TrimSpace(reqHost)
	peerHost = strings.TrimSpace(peerHost)

	if sqlHost != "" && !strings.EqualFold(sqlHost, "local") && !peerlink.ValidPeerName(sqlHost) {
		return "", newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, fmt.Sprintf("invalid target host %q", sqlHost), nil, nil, nil)
	}
	if reqHost != "" && !strings.EqualFold(reqHost, "local") && !peerlink.ValidPeerName(reqHost) {
		return "", newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, fmt.Sprintf("invalid target host %q", reqHost), nil, nil, nil)
	}
	if peerHost != "" && (strings.EqualFold(peerHost, "local") || !peerlink.ValidPeerName(peerHost)) {
		return "", newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, fmt.Sprintf("invalid peer host %q", peerHost), nil, nil, nil)
	}
	if sqlHost != "" && reqHost != "" && !sameAXQLHost(sqlHost, reqHost) {
		return "", newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, fmt.Sprintf("conflicting target hosts: query specifies ON %q but request specifies host %q", sqlHost, reqHost), nil, nil, nil)
	}
	if sqlHost != "" && peerHost != "" && !sameAXQLHost(sqlHost, peerHost) {
		return "", newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, fmt.Sprintf("conflicting target hosts: query specifies ON %q but peer scope is %q", sqlHost, peerHost), nil, nil, nil)
	}
	if reqHost != "" && peerHost != "" && !sameAXQLHost(reqHost, peerHost) {
		return "", newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, fmt.Sprintf("conflicting target hosts: request specifies host %q but peer scope is %q", reqHost, peerHost), nil, nil, nil)
	}
	return cmp.Or(sqlHost, reqHost), nil
}

func (s *Service) executeAXQLSelect(ctx context.Context, req AXQLRequest, q *axql.Query, caps Capabilities) (AXQLResponse, error) {
	// Pre-scan capability and argument validation.
	if !caps.Has(ScopeRead) {
		return AXQLResponse{}, newAXQLError(AXQLErrReadOnly, ErrAXQLReadOnly, "AXQL SELECT requires "+ScopeRead+" scope", nil, nil, ErrForbidden)
	}
	plan := planAXQLSources(q)
	requiresTranscript := plan.needTranscript
	if requiresTranscript && !caps.Has(ScopeTranscriptRead) {
		return AXQLResponse{}, newAXQLError(AXQLErrReadOnly, ErrAXQLReadOnly, "AXQL transcript access requires "+ScopeTranscriptRead+" scope", nil, nil, ErrForbidden)
	}
	if strings.TrimSpace(req.Confirm) != "" {
		return AXQLResponse{}, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, "confirm token is only valid for UPDATE statements", nil, nil, nil)
	}
	if req.PageSize < 0 {
		return AXQLResponse{}, newAXQLError(AXQLErrInvalid, ErrAXQLInvalid, "page_size must be non-negative", nil, nil, nil)
	}
	if req.PageSize > MaxAXQLPageSize {
		return AXQLResponse{}, newAXQLError(
			AXQLErrLimitExceeded,
			ErrAXQLLimitExceeded,
			fmt.Sprintf("page_size %d exceeds maximum of %d", req.PageSize, MaxAXQLPageSize),
			nil, nil, nil,
		)
	}

	allowWrite := caps.AllowAXQLWrite()
	now := axqlNow()
	queryHash := axqlQueryHash(req)
	entity := q.Entity()
	sourcesKey := plan.sourcesKey()
	aggregated := q.Aggregated()
	cacheResult := plan.needMessages || aggregated
	hostAlias := strings.TrimSpace(req.transcriptHost)

	var (
		hasCursor = req.Cursor != ""
		cur       axqlCursorPayload
		pageSize  = req.PageSize
		pageOff   = 0
		pinnedNow = now
	)
	if hasCursor {
		var err error
		cur, err = decodeAXQLCursor(req.Cursor)
		if err != nil {
			return AXQLResponse{}, err
		}
		if cur.Entity != entity || cur.QueryHash != queryHash {
			return AXQLResponse{}, newAXQLError(AXQLErrStaleCursor, ErrAXQLStaleCursor, "paging cursor does not match query or host scope; restart from page 1", nil, nil, nil)
		}
		if now.After(time.Unix(0, cur.ExpiresAtNano).UTC()) {
			return AXQLResponse{}, newAXQLError(AXQLErrStaleCursor, ErrAXQLStaleCursor, "paging cursor has expired; re-run query from page 1", nil, nil, nil)
		}
		pageOff = cur.Offset
		pinnedNow = time.Unix(0, cur.PinnedNowNano).UTC()
		if pageSize == 0 {
			pageSize = cur.PageSize
		}
	}
	if pageSize == 0 {
		pageSize = DefaultAXQLPageSize
	}
	if pageSize < 1 || pageSize > MaxAXQLPageSize {
		return AXQLResponse{}, newAXQLError(AXQLErrStaleCursor, ErrAXQLStaleCursor, "paging cursor page_size is out of bounds", nil, nil, nil)
	}

	// Enforce configured SELECT LIMIT before scanning sessions, muxes, or peers.
	if lim, hasLim := q.Limit(); hasLim {
		cfg, cfgErr := s.loadCfg()
		if cfgErr != nil {
			return AXQLResponse{}, cfgErr
		}
		cfg.AXQL = clampAXQLConfig(cfg.AXQL, req.boundsOverride)
		if maxRows := cfg.AXQL.EffectiveMaxResultRows(); lim > maxRows {
			return AXQLResponse{}, newAXQLError(
				AXQLErrLimitExceeded,
				ErrAXQLLimitExceeded,
				fmt.Sprintf("LIMIT %d exceeds maximum of %d", lim, maxRows),
				nil, nil, nil,
			)
		}
	}

	// Fast path for in-process paging: reuse the pinned immutable snapshot or
	// bounded message result without rescanning transcripts, mux inventory, or
	// peers. Transcript queries always run strictly locally and never warm peers.
	localOnly := s.localOnly || req.LocalOnly || requiresTranscript
	if hasCursor && (localOnly || s.axqlCache.has(cur.SnapID)) {
		curRev := s.snapshotRevision.Load()
		curEpoch := readAXQLEpoch()
		var (
			fastScope string
			fastCfg   config.Config
			scopeErr  error
		)
		if requiresTranscript {
			fastScope, fastCfg, scopeErr = s.axqlLocalScopeHashWithConfig(req)
		} else {
			fastScope, fastCfg, scopeErr = s.axqlCurrentScopeHashWithConfig(ctx, req)
		}
		if scopeErr == nil && localOnly && fastScope != cur.ScopeHash {
			return AXQLResponse{}, newAXQLError(
				AXQLErrStaleCursor,
				ErrAXQLStaleCursor,
				"host scope changed since cursor was issued; re-run query from page 1",
				nil, nil, nil,
			)
		}
		if scopeErr == nil && cur.SnapID != "" && fastScope == cur.ScopeHash {
			if cacheResult {
				if cached, ok := s.axqlCache.getResult(cur.SnapID, sourcesKey, queryHash, fastScope, requiresTranscript, hostAlias, curRev, curEpoch, pinnedNow, now); ok && cached.resultHash == cur.SnapHash {
					if pageOff > cached.logicalTotal {
						return AXQLResponse{}, newAXQLError(AXQLErrStaleCursor, ErrAXQLStaleCursor, "paging cursor offset is beyond snapshot result", nil, nil, nil)
					}
					end := min(pageOff+pageSize, len(cached.rows))
					pageRows := cached.rows[min(pageOff, len(cached.rows)):end]
					pageRows, hasMore, err := limitTranscriptPage(hostAlias, pageRows, end < len(cached.rows))
					if err != nil {
						return AXQLResponse{}, err
					}
					return buildAXQLSelectResponse(
						entity,
						plan.sources,
						aggregated,
						cached.columns,
						pageRows,
						cached.logicalTotal,
						pageSize,
						pageOff,
						hasMore,
						allowWrite,
						pinnedNow,
						time.Unix(0, cur.ExpiresAtNano).UTC(),
						cur.SnapID,
						queryHash,
						cur.ScopeHash,
						cur.SnapHash,
					)
				}
			} else if cachedSnap, ok := s.axqlCache.get(cur.SnapID, sourcesKey, fastScope, requiresTranscript, hostAlias, curRev, curEpoch, pinnedNow, now); ok {
				maxRows := fastCfg.AXQL.EffectiveMaxResultRows()
				res, err := axql.Run(ctx, cachedSnap, q, axql.RunOptions{
					PageLimit:     pageSize,
					PageOffset:    pageOff,
					Now:           pinnedNow,
					MaxResultRows: maxRows,
				})
				if err != nil {
					return AXQLResponse{}, wrapEngineAXQLError(err)
				}
				logicalTotal := logicalSelectTotal(q, res.TotalMatched)
				if logicalTotal > maxRows {
					return AXQLResponse{}, newAXQLError(
						AXQLErrLimitExceeded,
						ErrAXQLLimitExceeded,
						fmt.Sprintf("query matched %d rows, exceeding maximum bounded result of %d; narrow the WHERE clause or add LIMIT", logicalTotal, maxRows),
						nil, nil, nil,
					)
				}
				if pageOff > logicalTotal {
					return AXQLResponse{}, newAXQLError(AXQLErrStaleCursor, ErrAXQLStaleCursor, "paging cursor offset is beyond snapshot result", nil, nil, nil)
				}
				rows, more, err := limitTranscriptPage(hostAlias, res.Rows, res.HasMore)
				if err != nil {
					return AXQLResponse{}, err
				}
				return buildAXQLSelectResponse(
					entity,
					plan.sources,
					aggregated,
					res.Columns,
					rows,
					logicalTotal,
					pageSize,
					pageOff,
					more,
					allowWrite,
					pinnedNow,
					time.Unix(0, cur.ExpiresAtNano).UTC(),
					cur.SnapID,
					queryHash,
					cur.ScopeHash,
					cur.SnapHash,
				)
			}
		}
	}

	// Capture only the sources referenced by q from one consistent Service snapshot.
	snapData, err := s.captureAXQLSnapshotForPlan(ctx, req, plan, pinnedNow, false, nil, cur)
	if err != nil {
		return AXQLResponse{}, err
	}
	if snapData.messages != nil {
		defer snapData.messages.index.Close()
	}
	if hasCursor && cur.ScopeHash != snapData.scopeHash {
		return AXQLResponse{}, newAXQLError(
			AXQLErrStaleCursor,
			ErrAXQLStaleCursor,
			"host scope changed since cursor was issued; re-run query from page 1",
			nil, nil, nil,
		)
	}

	// Evaluate the bounded logical result set once so cross-process cursor hashes
	// bind strictly to query-visible data rather than unrelated volatile rows.
	maxRows := snapData.cfg.AXQL.EffectiveMaxResultRows()
	res, err := axql.Run(ctx, snapData.axqlSnap, q, axql.RunOptions{
		PageLimit:     maxRows + 1,
		PageOffset:    0,
		Now:           pinnedNow,
		MaxResultRows: maxRows,
	})
	if err != nil {
		return AXQLResponse{}, wrapEngineAXQLError(err)
	}

	logicalTotal := logicalSelectTotal(q, res.TotalMatched)
	if logicalTotal > maxRows || len(res.Rows) > maxRows {
		return AXQLResponse{}, newAXQLError(
			AXQLErrLimitExceeded,
			ErrAXQLLimitExceeded,
			fmt.Sprintf("query matched %d rows, exceeding maximum bounded result of %d; narrow the WHERE clause or add LIMIT", logicalTotal, maxRows),
			nil, nil, nil,
		)
	}
	if hasCursor && pageOff > logicalTotal {
		return AXQLResponse{}, newAXQLError(AXQLErrStaleCursor, ErrAXQLStaleCursor, "paging cursor offset is beyond snapshot result", nil, nil, nil)
	}

	if aggregated && entity != "query" {
		distinguishAXQLGroups(entity, res.Rows)
	}
	end := min(pageOff+pageSize, len(res.Rows))
	pageRows := res.Rows[min(pageOff, len(res.Rows)):end]
	pageRows, hasMore, err := limitTranscriptPage(hostAlias, pageRows, end < len(res.Rows))
	if err != nil {
		return AXQLResponse{}, err
	}

	var resultHash string
	if hasCursor || hasMore {
		resultHash = hashAXQLResultRows(entity, aggregated, snapData.serviceRev, snapData.axqlEpoch, res.Columns, res.Rows)
	}
	if hasCursor && cur.SnapHash != resultHash {
		return AXQLResponse{}, newAXQLError(
			AXQLErrStaleCursor,
			ErrAXQLStaleCursor,
			"query-visible data or service revision changed since cursor was issued; re-run query from page 1",
			nil, nil, nil,
		)
	}

	var (
		snapID    string
		expiresAt time.Time
	)
	if hasMore {
		expiresAt = now.Add(AXQLCursorTTL)
		if hasCursor {
			expiresAt = time.Unix(0, cur.ExpiresAtNano).UTC()
			snapID = cur.SnapID
		}
		if snapID == "" {
			if id, idErr := newAXQLNonce(); idErr == nil {
				snapID = id
			}
		}
		if snapID != "" {
			if req.OwnerHistory && plan.needHostData() && !plan.needTranscript && !hasCursor {
				if err := saveAXQLHostPage(snapID, snapData.hostRows); err != nil {
					return AXQLResponse{}, fmt.Errorf("save host query page: %w", err)
				}
			}
			entry := &axqlCachedSnap{
				id:             snapID,
				entity:         sourcesKey,
				scopeHash:      snapData.scopeHash,
				transcriptHost: hostAlias,
				withTranscript: requiresTranscript,
				serviceRev:     snapData.serviceRev,
				axqlEpoch:      snapData.axqlEpoch,
				pinnedNow:      pinnedNow,
				expiresAt:      expiresAt,
			}
			if cacheResult {
				// Never retain an index transaction. Groups also need keys
				// resolved against the entire result, not one page at a time.
				entry.queryHash = queryHash
				entry.columns = res.Columns
				entry.rows = res.Rows
				entry.logicalTotal = logicalTotal
				entry.resultHash = resultHash
				entry.approxBytes = estimateAXQLResultRowsBytes(res.Rows)
			} else {
				entry.snap = snapData.axqlSnap
				entry.approxBytes = snapData.approxBytes
			}
			s.axqlCache.put(entry, now)
		}
	}

	resp, err := buildAXQLSelectResponse(
		entity,
		plan.sources,
		aggregated,
		res.Columns,
		pageRows,
		logicalTotal,
		pageSize,
		pageOff,
		hasMore,
		allowWrite,
		pinnedNow,
		expiresAt,
		snapID,
		queryHash,
		snapData.scopeHash,
		resultHash,
	)
	if err == nil && req.OwnerHistory && !hasCursor && !aggregated && (entity == axql.EntityHosts || entity == axql.EntityHostSummary) {
		resp.VerifiedHosts = make(map[string]bool)
		for _, h := range snapData.hostRows {
			if h.Configured && h.Status == "online" {
				resp.VerifiedHosts[h.Key] = true
			}
		}
	}
	return resp, err
}

// Preserve canonical group identities, including groups with equal counts
// whose grouping columns were not projected. If the engine supplies the same
// identity for different groups, disambiguate by typed projection first and
// absolute position only for otherwise indistinguishable rows.
func distinguishAXQLGroups(entity string, rows []axql.ResultRow) {
	if len(rows) < 2 {
		return
	}
	counts := make(map[string]int, len(rows))
	for _, row := range rows {
		counts[row.SourceKey]++
	}
	if len(counts) == len(rows) {
		return
	}
	for i := range rows {
		if counts[rows[i].SourceKey] < 2 {
			continue
		}
		digest := hashAXQLResultRows(entity, true, 0, 0, nil, rows[i:i+1])
		key := "grp:" + digest[:32]
		if counts[key] != 0 {
			key = axqlHashedRowKey("grp", entity, digest+":"+strconv.Itoa(i), i)
		}
		counts[key] = 1
		rows[i].SourceKey = key
	}
}

func axqlHashedRowKey(prefix, entity, raw string, rowIndex int) string {
	h := sha256.New()
	h.Write([]byte("ax-axql-key-v1\x00"))
	writeHashStr(h, prefix)
	writeHashStr(h, entity)
	if raw != "" {
		h.Write([]byte{1})
		writeHashStr(h, raw)
	}
	if raw == "" || entity == "query" {
		h.Write([]byte{0})
		writeHashU64(h, uint64(rowIndex))
	}
	sum := h.Sum(nil)
	return prefix + ":" + hex.EncodeToString(sum[:16])
}

func isLowerHex(s string, wantLen int) bool {
	if len(s) != wantLen {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func isOpaqueAXQLKey(k, prefix string, hexLen int) bool {
	rest, ok := strings.CutPrefix(k, prefix)
	return ok && isLowerHex(rest, hexLen)
}

func isCanonicalSingleSourceKey(entity, sourceKey, sessionKey string) bool {
	if sourceKey == "" || strings.IndexFunc(sourceKey, unicode.IsControl) >= 0 {
		return false
	}
	switch entity {
	case axql.EntityLocations, axql.EntityLocationOccupancy:
		return isOpaqueAXQLKey(sourceKey, "loc:", 32)
	case axql.EntityHosts, axql.EntityHostSummary:
		return sourceKey == "host:local" || isOpaqueAXQLKey(sourceKey, "host:", 32)
	case axql.EntityMessages:
		return sessionKey != "" && isOpaqueAXQLKey(sourceKey, "msg:", 32)
	case axql.EntitySessionLocations:
		return sessionKey != "" && isOpaqueAXQLKey(sourceKey, "sloc:", 32)
	case axql.EntitySessions, axql.EntitySessionActivity:
		// Single-table non-joined rows use the exact canonical Session key as
		// both SourceKey and SessionKey. Self-joins produce composite SourceKeys
		// differing from SessionKey.
		return sessionKey != "" && sourceKey == sessionKey
	default:
		return false
	}
}

func responseRowKey(entity string, sources []string, aggregated bool, r axql.ResultRow, rowIndex int) string {
	// Neutral results have no proven source identity. UNION ALL may even
	// return identical groups, so bind their keys to absolute result position.
	if entity == "query" {
		prefix := "row"
		if aggregated {
			prefix = "grp"
		}
		return axqlHashedRowKey(prefix, entity, r.SourceKey, rowIndex)
	}
	if aggregated {
		if isOpaqueAXQLKey(r.SourceKey, "grp:", 32) {
			return r.SourceKey
		}
		return axqlHashedRowKey("grp", entity, r.SourceKey, rowIndex)
	}
	// Sources also includes subqueries. An EXISTS predicate on a second
	// table does not turn a verified base row into a joined identity.
	if slices.Contains(sources, entity) && isCanonicalSingleSourceKey(entity, r.SourceKey, r.SessionKey) {
		return r.SourceKey
	}
	// A self-join has one distinct source. Check literal Session IDs above
	// before treating a join-shaped key as an engine-generated digest.
	if digest, ok := strings.CutPrefix(r.SourceKey, "join:"); ok && isLowerHex(digest, 32) &&
		(!axql.HasSessionOwner(entity) || r.SessionKey != "") {
		return "row:" + digest
	}
	return axqlHashedRowKey("row", entity, r.SourceKey, rowIndex)
}

func buildAXQLSelectResponse(
	entity string,
	sources []string,
	aggregated bool,
	columns []axql.Column,
	pageRows []axql.ResultRow,
	logicalTotal int,
	pageSize int,
	pageOff int,
	hasMore bool,
	allowWrite bool,
	pinnedNow time.Time,
	expiresAt time.Time,
	snapID string,
	queryHash string,
	scopeHash string,
	resultHash string,
) (AXQLResponse, error) {
	cols := make([]string, len(columns))
	colTypes := make([]string, len(columns))
	for i, c := range columns {
		cols[i] = c.Name
		colTypes[i] = string(c.Type)
	}

	rows := make([][]any, len(pageRows))
	keys := make([]string, len(pageRows))
	wantSessionKeys := !aggregated && axql.HasSessionOwner(entity) && len(pageRows) > 0
	var sessionKeys []string
	if wantSessionKeys {
		sessionKeys = make([]string, len(pageRows))
	}
	allOwned := wantSessionKeys
	for i, r := range pageRows {
		vals := make([]any, len(r.Values))
		copy(vals, r.Values)
		rows[i] = vals
		keys[i] = responseRowKey(entity, sources, aggregated, r, pageOff+i)
		if allOwned {
			if r.SessionKey == "" {
				allOwned = false
				sessionKeys = nil
			} else {
				sessionKeys[i] = r.SessionKey
			}
		}
	}

	resp := AXQLResponse{
		Kind:        string(axql.StmtSelect),
		Entity:      entity,
		Aggregated:  aggregated,
		Columns:     cols,
		ColumnTypes: colTypes,
		Rows:        rows,
		Total:       logicalTotal,
		PageSize:    pageSize,
		HasMore:     hasMore,
		ReadOnly:    !allowWrite,
		SnapshotAt:  pinnedNow,
	}
	if len(keys) > 0 {
		resp.Keys = keys
	}
	if len(sessionKeys) > 0 {
		resp.SessionKeys = sessionKeys
	}

	if hasMore {
		nextCursor, err := encodeAXQLCursor(axqlCursorPayload{
			Version:       axqlCursorVersion,
			SnapID:        snapID,
			Entity:        entity,
			QueryHash:     queryHash,
			ScopeHash:     scopeHash,
			SnapHash:      resultHash,
			PinnedNowNano: pinnedNow.UnixNano(),
			ExpiresAtNano: expiresAt.UnixNano(),
			Offset:        pageOff + len(rows),
			PageSize:      pageSize,
		})
		if err != nil {
			return AXQLResponse{}, err
		}
		resp.NextCursor = nextCursor
		resp.ExpiresAt = expiresAt
	}

	return resp, nil
}

func logicalSelectTotal(q *axql.Query, totalMatched int) int {
	start := 0
	if off, hasOff := q.Offset(); hasOff {
		start = min(off, totalMatched)
	}
	end := totalMatched
	if lim, hasLim := q.Limit(); hasLim {
		end = min(start+lim, totalMatched)
	}
	return max(0, end-start)
}
