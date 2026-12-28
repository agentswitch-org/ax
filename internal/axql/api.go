// Package axql executes read-only SQLite queries over authorized AgentSwitch
// snapshots. AXQL commands produce previews; only the service can apply them.
package axql

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
)

// Canonical AXQL entity and built-in read-only view names.
const (
	EntitySessions          = "sessions"
	EntityLocations         = "locations"
	EntityHosts             = "hosts"
	EntityMessages          = "messages"
	EntitySessionLocations  = "session_locations"
	EntitySessionActivity   = "session_activity"
	EntityLocationOccupancy = "location_occupancy"
	EntityHostSummary       = "host_summary"

	// EntityPanes is a picker-local read-only entity for live non-agent
	// multiplexer panes. It is intentionally omitted from Schema(),
	// EntityNames(), Complete(), and default Parse() so public AXQL scope is
	// never widened; callers must explicitly opt in via
	// ParseOptions{AllowLocalPanes: true}.
	EntityPanes = "panes"
)

// Canonical values for locations.kind and location_occupancy.kind.
const (
	LocationKindParent   = "parent"
	LocationKindConcrete = "concrete"
)

// Allowed literal values for UPDATE sessions SET status = ...
const (
	StatusArchived = "archived"
	StatusClosed   = "closed"
)

// Canonical field names for the "sessions" entity.
const (
	SessionFieldID = "id"

	SessionFieldHost                = "host"
	SessionFieldName                = "name"
	SessionFieldTitle               = "title"
	SessionFieldDescription         = "description"
	SessionFieldStatus              = "status"
	SessionFieldState               = "state"
	SessionFieldLifecycle           = "lifecycle"
	SessionFieldActivity            = "activity"
	SessionFieldDisplayPhase        = "display_phase"
	SessionFieldWaiting             = "waiting"
	SessionFieldHarness             = "harness"
	SessionFieldStore               = "store"
	SessionFieldModel               = "model"
	SessionFieldModelProvider       = "model_provider"
	SessionFieldEffort              = "effort"
	SessionFieldDir                 = "dir"
	SessionFieldDirExists           = "dir_exists"
	SessionFieldGroup               = "group"
	SessionFieldParentID            = "parent_id"
	SessionFieldSubagent            = "subagent"
	SessionFieldMode                = "mode"
	SessionFieldProject             = "project"
	SessionFieldLabels              = "labels"
	SessionFieldLocation            = "location"
	SessionFieldLocationID          = "location_id"
	SessionFieldPreferredLocationID = "preferred_location_id"
	SessionFieldMux                 = "mux"
	SessionFieldLive                = "live"
	SessionFieldArchived            = "archived"
	SessionFieldManaged             = "managed"
	SessionFieldManagedRunID        = "managed_run_id"
	SessionFieldObservedOnly        = "observed_only"
	SessionFieldNonAgent            = "non_agent"
	SessionFieldUnread              = "unread"
	SessionFieldYolo                = "yolo"
	SessionFieldDone                = "done"
	SessionFieldFailed              = "failed"
	SessionFieldDetached            = "detached"
	SessionFieldUpdatedTimestamp    = "updated_timestamp"
	SessionFieldCreatedTimestamp    = "created_timestamp"
	SessionFieldLastOpenedTimestamp = "last_opened_timestamp"
	SessionFieldArchivedTimestamp   = "archived_timestamp"
	SessionFieldInTokens            = "in_tokens"
	SessionFieldOutTokens           = "out_tokens"
	SessionFieldContextTokens       = "context_tokens"
	SessionFieldContextWindow       = "context_window"
	SessionFieldContextPct          = "context_pct"
)

// Canonical field names for the read-only "session_locations" table.
const (
	SessionLocationFieldID = "id"

	SessionLocationFieldSessionID      = "session_id"
	SessionLocationFieldLocationID     = "location_id"
	SessionLocationFieldHost           = "host"
	SessionLocationFieldPreferred      = "preferred"
	SessionLocationFieldRepresentative = "representative"
)

// Canonical field names for the read-only "session_activity" view.
const (
	SessionActivityFieldID = "id"

	SessionActivityFieldName                    = "name"
	SessionActivityFieldHost                    = "host"
	SessionActivityFieldHarness                 = "harness"
	SessionActivityFieldLastUserMessage         = "last_user_message"
	SessionActivityFieldLastUserTimestamp       = "last_user_timestamp"
	SessionActivityFieldLastUserOrigin          = "last_user_origin"
	SessionActivityFieldLastUserSenderSessionID = "last_user_sender_session_id"
	SessionActivityFieldLastAssistantMessage    = "last_assistant_message"
	SessionActivityFieldLastAssistantTimestamp  = "last_assistant_timestamp"
)

// Canonical field names for the read-only "location_occupancy" view.
const (
	LocationOccupancyFieldID = "id"

	LocationOccupancyFieldHost         = "host"
	LocationOccupancyFieldMux          = "mux"
	LocationOccupancyFieldPath         = "path"
	LocationOccupancyFieldKind         = "kind"
	LocationOccupancyFieldLive         = "live"
	LocationOccupancyFieldSessionCount = "session_count"
	LocationOccupancyFieldPaneCount    = "pane_count"
	LocationOccupancyFieldShellOnly    = "shell_only"
)

// Canonical field names for the read-only "host_summary" view.
const (
	HostSummaryFieldID = "id"

	HostSummaryFieldName             = "name"
	HostSummaryFieldStatus           = "status"
	HostSummaryFieldSessionCount     = "session_count"
	HostSummaryFieldLiveSessionCount = "live_session_count"
	HostSummaryFieldLocationCount    = "location_count"
)

// Canonical field names for the read-only "messages" entity.
const (
	MessageFieldID        = "id"
	MessageFieldSessionID = "session_id"

	MessageFieldHost            = "host"
	MessageFieldHarness         = "harness"
	MessageFieldSeq             = "seq"
	MessageFieldTimestamp       = "timestamp"
	MessageFieldRole            = "role"
	MessageFieldContent         = "content"
	MessageFieldOrigin          = "origin"
	MessageFieldSenderSessionID = "sender_session_id"
)

// Canonical field names for the read-only "hosts" entity.
const (
	HostFieldName       = "name"
	HostFieldStatus     = "status"
	HostFieldFirstSeen  = "first_seen"
	HostFieldLastSeen   = "last_seen"
	HostFieldConfigured = "configured"
	HostFieldID         = "id"
)

// Canonical field names for the read-only "locations" entity.
const (
	LocationFieldID               = "id"
	LocationFieldParentLocationID = "parent_location_id"
	LocationFieldMux              = "mux"
	LocationFieldInstance         = "instance"
	LocationFieldParentID         = "parent_id"
	LocationFieldParent           = "parent"
	LocationFieldWindowID         = "window_id"
	LocationFieldWindow           = "window"
	LocationFieldName             = "name"
	LocationFieldPath             = "path"
	LocationFieldHost             = "host"
	LocationFieldRemote           = "remote"
	LocationFieldLive             = "live"
	LocationFieldKind             = "kind"
	LocationFieldOrigin           = "origin"
	LocationFieldShellOnly        = "shell_only"
	LocationFieldPaneCount        = "pane_count"
	LocationFieldWindowIndex      = "window_index"
	LocationFieldSessionCount     = "session_count"
	LocationFieldDirs             = "dirs"
	LocationFieldUpdatedTimestamp = "updated_timestamp"
)

// Canonical field names for the picker-local read-only "panes" entity.
// Command bodies, arguments, PIDs, TTYs, and screen contents are intentionally
// excluded to preserve privacy and permission boundaries.
const (
	PaneFieldID               = "id"
	PaneFieldProcess          = "process"
	PaneFieldShell            = "shell"
	PaneFieldTitle            = "title"
	PaneFieldDir              = "dir"
	PaneFieldDirExists        = "dir_exists"
	PaneFieldHost             = "host"
	PaneFieldMux              = "mux"
	PaneFieldLocation         = "location"
	PaneFieldLocationID       = "location_id"
	PaneFieldLive             = "live"
	PaneFieldUpdatedTimestamp = "updated_timestamp"
)

// ValueType describes a field or a statically known expression type. SQLite
// expressions with dynamic result types use TypeUnknown on every page.
type ValueType string

const (
	TypeUnknown   ValueType = "unknown"
	TypeNull      ValueType = "null"
	TypeString    ValueType = "string"
	TypeBool      ValueType = "bool"
	TypeInt       ValueType = "int"
	TypeFloat     ValueType = "float"
	TypeTimestamp ValueType = "timestamp"
	TypeDuration  ValueType = "duration"
)

// StatementKind identifies the top-level AXQL statement form.
type StatementKind string

const (
	StmtSelect StatementKind = "select"
	StmtUpdate StatementKind = "update"
	StmtDelete StatementKind = "delete"
	StmtCreate StatementKind = "create"
)

// Row is a single entity record keyed by canonical schema field name.
// Non-nil values for schema fields must use the exact Go type matching their
// FieldSpec.Type:
//   - TypeString:    string
//   - TypeBool:      bool
//   - TypeInt:       int64
//   - TypeFloat:     float64
//   - TypeTimestamp: time.Time (normalized to UTC; zero time.Time{} is treated as NULL)
//
// Missing keys and nil values represent SQL NULL.
type Row map[string]any

// Span is a half-open UTF-8 byte range [Start, End) within the query text.
type Span struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

// DiagnosticKind classifies an AXQL diagnostic error.
type DiagnosticKind string

const (
	DiagLimit    DiagnosticKind = "limit"
	DiagSyntax   DiagnosticKind = "syntax"
	DiagSchema   DiagnosticKind = "schema"
	DiagType     DiagnosticKind = "type"
	DiagSemantic DiagnosticKind = "semantic"
	DiagRuntime  DiagnosticKind = "runtime"
)

// Diagnostic is a structured, span-located error produced by parsing,
// validation, planning, snapshot creation, or query execution.
type Diagnostic struct {
	Kind    DiagnosticKind `json:"kind"`
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Span    Span           `json:"span"`
	Hint    string         `json:"hint,omitempty"`
}

// Error is the structured error type returned by AXQL operations.
// Use AsError or errors.As to inspect individual Diagnostics.
type Error struct {
	Diagnostics []Diagnostic `json:"diagnostics"`
	cause       error
}

// Error implements the standard error interface.
func (e *Error) Error() string {
	if e == nil || len(e.Diagnostics) == 0 {
		if e != nil && e.cause != nil {
			return e.cause.Error()
		}
		return "axql error"
	}
	var b strings.Builder
	for i, d := range e.Diagnostics {
		if i > 0 {
			b.WriteString("; ")
		}
		b.WriteString("axql ")
		b.WriteString(string(d.Kind))
		if d.Code != "" {
			b.WriteByte(' ')
			b.WriteString(d.Code)
		}
		if d.Span.Start >= 0 && (d.Span.Start > 0 || d.Span.End > 0) {
			b.WriteString(" [")
			b.WriteString(itoa(d.Span.Start))
			b.WriteByte(':')
			b.WriteString(itoa(d.Span.End))
			b.WriteByte(']')
		}
		b.WriteString(": ")
		b.WriteString(d.Message)
		if d.Hint != "" {
			b.WriteString(" (hint: ")
			b.WriteString(d.Hint)
			b.WriteByte(')')
		}
	}
	return b.String()
}

// Unwrap exposes an underlying cancellation or runtime cause (such as
// context.Canceled or context.DeadlineExceeded) when present.
func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// AsError extracts a structured *Error from err when present.
func AsError(err error) (*Error, bool) {
	var axqlErr *Error
	if errors.As(err, &axqlErr) {
		return axqlErr, true
	}
	return nil, false
}

// FieldSpec describes one typed column in an AXQL entity schema.
type FieldSpec struct {
	Name         string    `json:"name"`
	Type         ValueType `json:"type"`
	Nullable     bool      `json:"nullable"`
	Indexed      bool      `json:"indexed"`
	ExplicitOnly bool      `json:"explicit_only,omitempty"`
	Updatable    bool      `json:"updatable,omitempty"`
	AllowedSet   []string  `json:"allowed_set,omitempty"`
	Description  string    `json:"description"`
}

// EntitySpec describes one queryable AXQL core table or built-in read-only view.
type EntitySpec struct {
	Name        string      `json:"name"`
	ReadOnly    bool        `json:"read_only"`
	View        bool        `json:"view,omitempty"`
	PrimaryKey  []string    `json:"primary_key"`
	Fields      []FieldSpec `json:"fields"`
	Description string      `json:"description"`
}

// Field looks up a field by name (case-insensitive).
func (e EntitySpec) Field(name string) (FieldSpec, bool) {
	needle := strings.ToLower(name)
	for _, f := range e.Fields {
		if f.Name == needle {
			return f, true
		}
	}
	return FieldSpec{}, false
}

// FunctionSpec describes one built-in AXQL function for schema introspection
// and contextual completion.
type FunctionSpec struct {
	Name        string    `json:"name"`
	Kind        string    `json:"kind,omitempty"`
	Signature   string    `json:"signature"`
	ReturnType  ValueType `json:"return_type"`
	Description string    `json:"description"`
}

// LikeSyntaxSpec describes AXQL LIKE/ILIKE pattern matching rules for schema clients.
type LikeSyntaxSpec struct {
	BareWildcard      string `json:"bare_wildcard"`
	QuotedLiteral     string `json:"quoted_literal"`
	StandardWildcards bool   `json:"standard_wildcards"`
	QuotedWildcard    string `json:"quoted_wildcard"`
	BareEscape        string `json:"bare_escape"`
}

// CatalogSchema is the complete built-in AXQL schema returned by Schema().
type CatalogSchema struct {
	Entities   []EntitySpec    `json:"entities"`
	Functions  []FunctionSpec  `json:"functions"`
	LikeSyntax *LikeSyntaxSpec `json:"like_syntax,omitempty"`
}

// Entity looks up an entity specification by name (case-insensitive).
func (s CatalogSchema) Entity(name string) (EntitySpec, bool) {
	needle := strings.ToLower(name)
	for _, e := range s.Entities {
		if e.Name == needle {
			return e, true
		}
	}
	return EntitySpec{}, false
}

// Schema returns a defensive copy of the built-in AXQL catalog schema covering
// sessions, locations, hosts, messages, and built-in functions.
func Schema() CatalogSchema {
	return cloneSchema()
}

// LocalPanesEntitySpec returns a defensive copy of the picker-local read-only
// "panes" entity specification. It is not part of public Schema().
func LocalPanesEntitySpec() EntitySpec {
	return cloneEntitySpec(builtinRegistry.localPanes.spec)
}

// IsTranscriptField reports whether (entity, field) reads transcript or
// message history and therefore requires the transcript:read scope.
func IsTranscriptField(entity, field string) bool {
	return isTranscriptField(entity, field)
}

// Limits configures resource bounds enforced on untrusted or malformed queries.
// Any field <= 0 falls back to its value in DefaultLimits().
type Limits struct {
	MaxQueryBytes     int `json:"max_query_bytes"`
	MaxTokens         int `json:"max_tokens"`
	MaxASTDepth       int `json:"max_ast_depth"`
	MaxExprNodes      int `json:"max_expr_nodes"`
	MaxColumns        int `json:"max_columns"`
	MaxOrderBy        int `json:"max_order_by"`
	MaxInList         int `json:"max_in_list"`
	MaxLikePatternLen int `json:"max_like_pattern_len"`
	MaxLikeWildcards  int `json:"max_like_wildcards"`
	MaxLimit          int `json:"max_limit"`
	MaxOffset         int `json:"max_offset"`
	MaxJoins          int `json:"max_joins,omitempty"`
	MaxGroupBy        int `json:"max_group_by,omitempty"`
	MaxAggregates     int `json:"max_aggregates,omitempty"`
	MaxWindows        int `json:"max_windows,omitempty"`
}

// DefaultLimits returns the default safety bounds applied to parsed queries.
func DefaultLimits() Limits {
	return Limits{
		MaxQueryBytes:     8192,
		MaxTokens:         1024,
		MaxASTDepth:       64,
		MaxExprNodes:      256,
		MaxColumns:        64,
		MaxOrderBy:        16,
		MaxInList:         128,
		MaxLikePatternLen: 256,
		MaxLikeWildcards:  32,
		MaxLimit:          10000,
		MaxOffset:         1000000,
		MaxJoins:          8,
		MaxGroupBy:        16,
		MaxAggregates:     32,
		MaxWindows:        16,
	}
}

// ParseOptions controls bounded query parsing and validation.
type ParseOptions struct {
	Limits Limits

	// AllowLocalPanes enables the picker-local read-only "panes" entity for
	// SELECT queries only. Never set on public HTTP, MCP, CLI, or peer AXQL
	// entrypoints so public scope is never widened.
	AllowLocalPanes bool
}

// MessageConstraint is an optional, conjunctive scan hint. Field is canonical;
// Op is one of =, >=, <=, <, >, or contains (content only).
// Value uses the field's Row type. A contains prefilter must allow ASCII
// case differences (SQLite LIKE); ignore hints that cannot be applied safely.
type MessageConstraint struct {
	Field, Op string
	Value     any
}

// SnapshotInput supplies visibility-filtered entity rows and a pinned clock
// from the service layer to construct an immutable, reusable Snapshot.
//
// Each row's 0-based index in its entity table becomes its stable
// SourceIndex in SELECT results and UPDATE previews, independent of SELECT
// projection, ORDER BY, or paging.
type SnapshotInput struct {
	// Now pins the UTC clock used by CURRENT_DATETIME(), NOW(), CURRENT_DATE(),
	// and AGO(). Converted to UTC once; defaults to time.Now().UTC() if zero.
	Now time.Time

	// Sessions holds visibility-filtered session rows in snapshot order.
	Sessions []Row

	// Locations holds visibility-filtered location rows in snapshot order.
	Locations []Row

	// Hosts holds visibility-filtered host rows in snapshot order.
	Hosts []Row

	// Messages holds visibility-filtered message rows in snapshot order.
	Messages []Row

	// ScanMessages supplies a repeatable, visibility-filtered source instead
	// of Messages. It may ignore hints; SQLite rechecks every predicate. Stop
	// on the first emit error or context cancellation. Concurrent Runs may
	// open independent scans. Row, Count and Ref cover resident rows only.
	ScanMessages func(ctx context.Context, constraints []MessageConstraint, emit func(Row) error) error

	// SessionLocations holds verified live session-to-location attachment rows.
	SessionLocations []Row

	// SessionActivity holds transcript-derived per-session latest activity rows.
	SessionActivity []Row

	// LocationOccupancy holds built-in read-only location occupancy view rows.
	LocationOccupancy []Row

	// HostSummary holds built-in read-only host summary view rows.
	HostSummary []Row

	// Panes holds picker-local read-only live non-agent pane rows.
	// Panes are never mixed into Sessions.
	Panes []Row

	// SessionRefs optionally associates a caller-defined opaque stable reference
	// with each Sessions[i]. When non-empty, len(SessionRefs) must equal len(Sessions).
	SessionRefs []any

	// LocationRefs optionally associates a caller-defined opaque stable reference
	// with each Locations[i]. When non-empty, len(LocationRefs) must equal len(Locations).
	LocationRefs []any

	// HostRefs optionally associates a caller-defined opaque stable reference
	// with each Hosts[i]. When non-empty, len(HostRefs) must equal len(Hosts).
	HostRefs []any

	// MessageRefs optionally associates a caller-defined opaque stable reference
	// with each Messages[i]. When non-empty, len(MessageRefs) must equal len(Messages).
	MessageRefs []any

	// PaneRefs optionally associates a caller-defined opaque stable reference
	// with each Panes[i]. When non-empty, len(PaneRefs) must equal len(Panes).
	PaneRefs []any
}

// Snapshot is an immutable, concurrency-safe point-in-time catalog with a
// pinned UTC clock and lazily built equality indexes.
//
// A Snapshot may be reused across multiple queries, goroutines, and stable
// paging calls. Equality indexes are constructed on demand per (entity, field)
// on the first query that can use them.
type Snapshot struct {
	now    time.Time
	tables map[string]*tableData
}

// NewSnapshot validates and freezes visibility-filtered entity rows into an
// immutable, reusable Snapshot. Caller maps and slices are copied into internal
// storage so later caller edits cannot affect the Snapshot.
func NewSnapshot(in SnapshotInput) (*Snapshot, error) {
	return newSnapshot(in)
}

// Now returns the Snapshot's pinned UTC clock.
func (s *Snapshot) Now() time.Time {
	if s == nil {
		return time.Time{}
	}
	return s.now
}

// Count returns the number of rows stored for the given entity,
// or 0 for unknown entities or a nil Snapshot.
func (s *Snapshot) Count(entity string) int {
	if s == nil {
		return 0
	}
	td := s.tables[strings.ToLower(entity)]
	if td == nil {
		return 0
	}
	return len(td.rows)
}

// Row returns a fresh defensive copy of the normalized Row at sourceIndex for
// entity. Missing or NULL fields are omitted from the returned map.
func (s *Snapshot) Row(entity string, sourceIndex int) (Row, bool) {
	if s == nil {
		return nil, false
	}
	td := s.tables[strings.ToLower(entity)]
	if td == nil || sourceIndex < 0 || sourceIndex >= len(td.rows) {
		return nil, false
	}
	return td.materializeRow(sourceIndex), true
}

// Ref returns the caller-supplied opaque reference for (entity, sourceIndex).
// The second return value is false if entity or sourceIndex is out of bounds.
func (s *Snapshot) Ref(entity string, sourceIndex int) (any, bool) {
	if s == nil {
		return nil, false
	}
	td := s.tables[strings.ToLower(entity)]
	if td == nil || sourceIndex < 0 || sourceIndex >= len(td.rows) {
		return nil, false
	}
	if len(td.refs) == 0 {
		return nil, true
	}
	return td.refs[sourceIndex], true
}

// Run executes a compiled Query against this Snapshot.
func (s *Snapshot) Run(ctx context.Context, q *Query, opts RunOptions) (*Result, error) {
	return Run(ctx, s, q, opts)
}

// PlanInfo summarizes the query planner's chosen access path and ordering.
type PlanInfo struct {
	Strategy       string   `json:"strategy"`                  // "index" or "scan"
	IndexField     string   `json:"index_field,omitempty"`     // column indexed when Strategy == "index"
	ResidualFilter bool     `json:"residual_filter,omitempty"` // true when additional WHERE filtering runs after index lookup
	Sorted         bool     `json:"sorted,omitempty"`          // true when explicit ORDER BY sorting runs
	TieBreakers    []string `json:"tie_breakers,omitempty"`    // deterministic total-order tie-breaker fields
}

// Column describes one projected output column in a SELECT Query or Result.
type Column struct {
	Name        string    `json:"name"`
	SourceField string    `json:"source_field,omitempty"`
	Type        ValueType `json:"type"`
}

// Assignment describes one validated SET target in an UPDATE statement.
type Assignment struct {
	Field string `json:"field"`
	Value any    `json:"value"`
}

// Query is an immutable, SQLite-validated statement or guarded AX command.
// It may be executed concurrently against independent snapshots.
type Query struct {
	source string
	plan   *compiledPlan
}

// Source returns the original AXQL query text.
func (q *Query) Source() string {
	if q == nil {
		return ""
	}
	return q.source
}

// Kind returns the compiled statement kind.
func (q *Query) Kind() StatementKind {
	if q == nil || q.plan == nil {
		return ""
	}
	return q.plan.kind
}

// CreateLocationName returns the validated literal parent Location name for a
// CREATE LOCATION statement.
func (q *Query) CreateLocationName() (string, bool) {
	if q == nil || q.plan == nil || q.plan.kind != StmtCreate {
		return "", false
	}
	return q.plan.createName, true
}

// TargetHost returns the validated trimmed host alias from an optional
// ON '<host>' clause on CREATE LOCATION or UPDATE statements, or "" if omitted.
func (q *Query) TargetHost() string {
	if q == nil || q.plan == nil {
		return ""
	}
	return q.plan.targetHost
}

// WithoutTargetHost returns the query text with any ON '<host>' clause cleanly
// removed so a gateway can forward a single-hop statement to the target peer.
func (q *Query) WithoutTargetHost() string {
	if q == nil || q.plan == nil || q.plan.targetHost == "" {
		if q == nil {
			return ""
		}
		return q.source
	}
	sp := q.plan.targetHostSpan
	if sp.Start < 0 || sp.End > len(q.source) || sp.Start >= sp.End {
		return q.source
	}
	left := strings.TrimRight(q.source[:sp.Start], " \t")
	right := strings.TrimLeft(q.source[sp.End:], " \t")
	if right == "" || strings.HasPrefix(right, ";") {
		return left + right
	}
	if left == "" {
		return right
	}
	if strings.HasSuffix(left, "\n") || strings.HasPrefix(right, "\n") {
		return left + right
	}
	return left + " " + right
}

// Entity returns the canonical left (base) source entity name.
func (q *Query) Entity() string {
	if q == nil || q.plan == nil {
		return ""
	}
	return q.plan.entity.spec.Name
}

// Sources returns a defensive copy of the unique canonical table and view names
// referenced by q in deterministic first-appearance order.
func (q *Query) Sources() []string {
	if q == nil || q.plan == nil || len(q.plan.sources) == 0 {
		return nil
	}
	return slices.Clone(q.plan.sources)
}

// Aggregated reports whether q collapses rows (DISTINCT, GROUP BY or an
// aggregate function). Collapsed results do not carry navigable entity keys
// or originating SessionKey ownership.
func (q *Query) Aggregated() bool {
	if q == nil || q.plan == nil {
		return false
	}
	return q.plan.aggregated || q.plan.distinct
}

// RequiresTranscript reports whether executing q reads transcript/message
// history (true if any source is EntityMessages or EntitySessionActivity) and
// therefore requires transcript:read authorization.
func (q *Query) RequiresTranscript() bool {
	if q == nil || q.plan == nil {
		return false
	}
	return q.plan.requiresTranscript
}

// UsesClock reports whether q invokes any relative clock function
// (NOW(), CURRENT_DATETIME(), CURRENT_DATE(), or AGO(...)).
func (q *Query) UsesClock() bool {
	if q == nil || q.plan == nil {
		return false
	}
	return q.plan.usesClock
}

// HasWindows reports whether q uses window functions (OVER (...)) or QUALIFY.
func (q *Query) HasWindows() bool {
	if q == nil || q.plan == nil {
		return false
	}
	return q.plan.hasWindows
}

// MessageContentContainsHint returns a sound literal substring prefilter
// extracted from positive top-level AND conjuncts on messages.content (such as
// `content LIKE %literal%`, `content LIKE '%literal%' ESCAPE '\'`,
// `CONTAINS(content, 'literal')`, or `content = 'literal'`). Every matching row
// contains that substring after Unicode lowercasing both strings. Callers
// must still evaluate the full AXQL query as the exact postfilter.
func (q *Query) MessageContentContainsHint() (string, bool) {
	if q == nil || q.plan == nil || q.plan.contentContainsHint == "" {
		return "", false
	}
	return q.plan.contentContainsHint, true
}

// Columns returns a copy of the ordered output columns for a SELECT query,
// or nil for an UPDATE query.
func (q *Query) Columns() []Column {
	if q == nil || q.plan == nil || len(q.plan.columns) == 0 {
		return nil
	}
	return slices.Clone(q.plan.columns)
}

// Assignments returns a copy of the validated SET assignments for an UPDATE
// query, or nil for a SELECT query.
func (q *Query) Assignments() []Assignment {
	if q == nil || q.plan == nil || len(q.plan.assignments) == 0 {
		return nil
	}
	return slices.Clone(q.plan.assignments)
}

// Limit returns the explicit LIMIT value from a SELECT or UPDATE query, if present.
func (q *Query) Limit() (int, bool) {
	if q == nil || q.plan == nil || !q.plan.hasLimit {
		return 0, false
	}
	return q.plan.limit, true
}

// Offset returns the explicit OFFSET value from a SELECT query, if present.
func (q *Query) Offset() (int, bool) {
	if q == nil || q.plan == nil || !q.plan.hasOffset {
		return 0, false
	}
	return q.plan.offset, true
}

// Plan returns an immutable summary of the planner's chosen access strategy.
func (q *Query) Plan() PlanInfo {
	if q == nil || q.plan == nil {
		return PlanInfo{}
	}
	info := q.plan.info
	info.TieBreakers = slices.Clone(info.TieBreakers)
	return info
}

// ParseLocationSpec parses a literal parent Location name ('axql_test') or an
// explicit backend-qualified parent Location spec ('tmux::axql_test').
// It preserves the literal parent name verbatim and rejects empty, untrimmed,
// control-containing, overlong, or malformed specs.
func ParseLocationSpec(raw string) (muxOwner, name string, qualified bool, err error) {
	return parseLocationSpec(raw)
}

// Parse validates an AXQL statement using DefaultLimits().
func Parse(input string) (*Query, error) {
	return ParseWithOptions(input, ParseOptions{})
}

// ParseWithOptions validates a statement with the supplied resource limits.
func ParseWithOptions(input string, opts ParseOptions) (*Query, error) {
	return parseAndPlan(input, opts)
}

// RunOptions configures execution of a compiled Query against a Snapshot.
type RunOptions struct {
	// PageLimit optionally bounds the number of SELECT rows returned in this
	// page (0 means no external page cap; the query's own LIMIT still applies).
	// Must be 0 for UPDATE statements; non-zero values are rejected so UPDATE
	// previews never silently drop targets under a hidden limit.
	PageLimit int

	// PageOffset optionally skips this many rows within the SELECT query's
	// logical result set (after the query's own OFFSET/LIMIT window).
	// Must be 0 for UPDATE statements.
	PageOffset int

	// Now optionally overrides the Snapshot's pinned clock for this Run.
	// Converted to UTC once; when zero, snap.Now() is used.
	Now time.Time

	// MaxJoinRows bounds intermediate joined tuples. Complex joins without
	// direct snapshot cursors conservatively count SQLite VM steps instead.
	// A zero value uses the engine default.
	MaxJoinRows int

	// MaxGroups optionally bounds distinct GROUP BY groups (<= 0 uses engine default).
	MaxGroups int

	// MaxWorkUnits optionally bounds scan/join/group/window work steps (<= 0 uses engine default).
	MaxWorkUnits int

	// MaxMemoryBytes optionally bounds approximate relational workspace memory (<= 0 uses engine default).
	MaxMemoryBytes int

	// MaxResultRows optionally bounds the logical SELECT result size after query OFFSET/LIMIT.
	// 0 leaves result row capping to the caller or query LIMIT.
	MaxResultRows int
}

// ResultRow represents a single projected row returned by a SELECT query.
type ResultRow struct {
	// Values holds projected column values in Result.Columns order.
	// Every element is nil, string, bool, int64, float64, or time.Time (UTC).
	Values []any `json:"values"`

	// SourceIndex is the stable 0-based index of the matched row in
	// the left SnapshotInput table, or -1 for aggregated rows.
	SourceIndex int `json:"source_index"`

	// SourceKey is a unique, stable key per result row: the entity identity key
	// for single-table non-aggregated SELECTs, or an opaque deterministic
	// composite key for joins and aggregated rows.
	SourceKey string `json:"source_key,omitempty"`

	// SessionKey is the host-qualified originating Session key when
	// non-aggregated and the left source is sessions, messages,
	// session_activity, or session_locations. Omitted otherwise and always empty
	// for aggregated queries.
	SessionKey string `json:"session_key,omitempty"`

	// SourceRef is the caller-supplied opaque reference from SnapshotInput, if any.
	SourceRef any `json:"-"`
}

// UpdateTarget identifies one matched session row in a pure UPDATE preview.
// The engine includes all rows matching WHERE regardless of liveness; the
// service layer is responsible for validating eligibility before mutating.
type UpdateTarget struct {
	SourceIndex     int    `json:"source_index"`
	SourceKey       string `json:"source_key,omitempty"`
	SessionID       string `json:"session_id,omitempty"`
	SourceRef       any    `json:"-"`
	CurrentStatus   string `json:"current_status,omitempty"`
	DesiredStatus   string `json:"desired_status,omitempty"`
	DesiredLocation string `json:"desired_location,omitempty"`
	Description     string `json:"description,omitempty"`
	Target          string `json:"target,omitempty"`
}

// UpdatePreview is the complete, side-effect-free preview plan produced by an
// UPDATE statement. It never applies a partial hidden LIMIT.
type UpdatePreview struct {
	Entity      string         `json:"entity"`
	Assignments []Assignment   `json:"assignments"`
	Targets     []UpdateTarget `json:"targets"`
}

// CreatePreview is the pure, side-effect-free preview plan produced by a
// CREATE LOCATION statement.
type CreatePreview struct {
	Entity string `json:"entity"`
	Name   string `json:"name"`
}

// ExecutionStats reports planner strategy and execution work for one Run.
type ExecutionStats struct {
	Strategy     string `json:"strategy"`              // "index" or "scan"
	IndexField   string `json:"index_field,omitempty"` // column indexed when Strategy == "index"
	RowsExamined int    `json:"rows_examined"`         // rows inspected (candidate bucket size on index hit)
	RowsMatched  int    `json:"rows_matched"`          // total rows satisfying WHERE
	IndexBuilt   bool   `json:"index_built,omitempty"` // true if lazy equality index was built during this Run
}

// Result is the output of executing a SELECT or UPDATE Query against a Snapshot.
type Result struct {
	Kind       StatementKind `json:"kind"`
	Entity     string        `json:"entity"`
	Aggregated bool          `json:"aggregated,omitempty"`
	Now        time.Time     `json:"now"`

	// SELECT outputs (populated when Kind == StmtSelect):
	Columns      []Column    `json:"columns,omitempty"`
	Rows         []ResultRow `json:"rows,omitempty"`
	TotalMatched int         `json:"total_matched"`
	Offset       int         `json:"offset"`
	HasMore      bool        `json:"has_more"`

	// UPDATE and DELETE share the same non-mutating target selection.
	Update *UpdatePreview `json:"update,omitempty"`

	// CREATE preview output (populated when Kind == StmtCreate):
	Create *CreatePreview `json:"create,omitempty"`

	// Planner and runtime execution metrics:
	Stats ExecutionStats `json:"stats"`
}

// Run executes a compiled Query against snap using the pinned UTC clock and
// honoring ctx cancellation. Only the caller-supplied message source can do I/O.
func Run(ctx context.Context, snap *Snapshot, q *Query, opts RunOptions) (*Result, error) {
	return runQuery(ctx, snap, q, opts)
}

// Eval parses input with DefaultLimits and executes it against snap.
// Callers running the same query across multiple pages or snapshots should
// prefer Parse followed by Run.
func Eval(ctx context.Context, snap *Snapshot, input string, opts RunOptions) (*Result, error) {
	q, err := Parse(input)
	if err != nil {
		return nil, err
	}
	return Run(ctx, snap, q, opts)
}

// CompletionKind classifies a contextual autocomplete suggestion.
type CompletionKind string

const (
	CompKeyword  CompletionKind = "keyword"
	CompEntity   CompletionKind = "entity"
	CompField    CompletionKind = "field"
	CompFunction CompletionKind = "function"
	CompOperator CompletionKind = "operator"
	CompValue    CompletionKind = "value"
)

// CompletionCandidate is a single schema-driven contextual suggestion.
type CompletionCandidate struct {
	Label       string         `json:"label"`
	InsertText  string         `json:"insert_text"`
	Kind        CompletionKind `json:"kind"`
	Detail      string         `json:"detail,omitempty"`
	Description string         `json:"description,omitempty"`
}

// CompletionResult holds contextual autocomplete candidates and the exact
// half-open byte range [Replace.Start, Replace.End) in the input to replace.
type CompletionResult struct {
	Entity     string                `json:"-"` // resolved relation for scoped completions
	Replace    Span                  `json:"replace"`
	Context    string                `json:"context"`
	Candidates []CompletionCandidate `json:"candidates"`
}

// Complete computes schema-driven contextual completion candidates for input
// at cursorByte (clamped to [0, len(input)] and valid UTF-8 rune boundaries).
func Complete(input string, cursorByte int) CompletionResult {
	return completeQuery(input, cursorByte)
}
