package axql

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type typedExpr interface {
	valType() ValueType
	rowConst() bool
	exprSpan() Span
}

type tLiteral struct {
	typ  ValueType
	val  any // nil, string, bool, int64, time.Time (UTC), time.Duration
	span Span
}

func (e *tLiteral) valType() ValueType { return e.typ }
func (e *tLiteral) rowConst() bool     { return true }
func (e *tLiteral) exprSpan() Span     { return e.span }

type tField struct {
	name string
	typ  ValueType
	span Span
}

func (e *tField) valType() ValueType { return e.typ }
func (e *tField) rowConst() bool     { return false }
func (e *tField) exprSpan() Span     { return e.span }

type tableSource struct {
	entity  *entitySchema
	alias   string // canonical explicit alias, or the entity name
	aliased bool
}

type tUnary struct {
	op   unaryOp
	arg  typedExpr
	typ  ValueType
	span Span
}

func (e *tUnary) valType() ValueType { return e.typ }
func (e *tUnary) rowConst() bool     { return e.arg.rowConst() }
func (e *tUnary) exprSpan() Span     { return e.span }

type tBinary struct {
	op    binaryOp
	left  typedExpr
	right typedExpr
	typ   ValueType
	span  Span
}

func (e *tBinary) valType() ValueType { return e.typ }
func (e *tBinary) rowConst() bool     { return e.left.rowConst() && e.right.rowConst() }
func (e *tBinary) exprSpan() Span     { return e.span }

type tIs struct {
	arg     typedExpr
	test    isTestKind
	negated bool
	span    Span
}

func (e *tIs) valType() ValueType { return TypeBool }
func (e *tIs) rowConst() bool     { return e.arg.rowConst() }
func (e *tIs) exprSpan() Span     { return e.span }

type compiledLikePattern struct {
	tokens          []likeTok
	caseInsensitive bool
}

type likeTok struct {
	anyMany bool
	anyOne  bool
	ch      rune
}

type tLike struct {
	arg             typedExpr
	pattern         typedExpr
	escape          typedExpr
	compiled        *compiledLikePattern // non-nil when pattern and escape are static literals
	barePattern     bool                 // true for unquoted wildcard pattern (uses '\' escape)
	caseInsensitive bool
	negated         bool
	limits          Limits
	span            Span
}

func (e *tLike) valType() ValueType { return TypeBool }
func (e *tLike) rowConst() bool {
	return e.arg.rowConst() && e.pattern.rowConst() && (e.escape == nil || e.escape.rowConst())
}
func (e *tLike) exprSpan() Span { return e.span }

type tIn struct {
	arg     typedExpr
	items   []typedExpr
	negated bool
	span    Span
}

func (e *tIn) valType() ValueType { return TypeBool }
func (e *tIn) rowConst() bool {
	if !e.arg.rowConst() {
		return false
	}
	for _, it := range e.items {
		if !it.rowConst() {
			return false
		}
	}
	return true
}
func (e *tIn) exprSpan() Span { return e.span }

type tBetween struct {
	arg     typedExpr
	low     typedExpr
	high    typedExpr
	negated bool
	span    Span
}

func (e *tBetween) valType() ValueType { return TypeBool }
func (e *tBetween) rowConst() bool     { return e.arg.rowConst() && e.low.rowConst() && e.high.rowConst() }
func (e *tBetween) exprSpan() Span     { return e.span }

type tCall struct {
	name      string
	args      []typedExpr
	typ       ValueType
	unitScale time.Duration // used by 3-arg DATE_ADD / DATE_SUB
	span      Span
}

func (e *tCall) valType() ValueType { return e.typ }
func (e *tCall) rowConst() bool {
	for _, a := range e.args {
		if !a.rowConst() {
			return false
		}
	}
	return true
}
func (e *tCall) exprSpan() Span { return e.span }

type exprContext uint8

const (
	ctxSelect exprContext = iota
	ctxWhere
	ctxUpdate
	ctxCreate
)

// Only commands and structured preset fragments use strict AX typing. For
// SELECT, this checker is an optional source of metadata, never a planner.
type typeChecker struct {
	entity                      *entitySchema
	sources                     []tableSource
	maxVisibleSlot              int
	limits                      Limits
	ctx                         exprContext
	clockUsed, forbidTranscript bool
	hasAggregate, hasWindow     bool
}

func lookupEntity(id identNode) (*entitySchema, error) {
	return lookupEntityWithOptions(id, false)
}

func lookupEntityWithOptions(id identNode, allowLocalPanes bool) (*entitySchema, error) {
	canon := canonicalIdent(id.name)
	es := builtinRegistry.entities[canon]
	if es == nil && allowLocalPanes && canon == EntityPanes {
		es = builtinRegistry.localPanes
	}
	if es == nil {
		return nil, singleDiagError(
			DiagSchema,
			"ERR_UNKNOWN_ENTITY",
			fmt.Sprintf("unknown entity %q", id.name),
			id.span,
			"valid entities are sessions, locations, hosts, messages, session_locations, session_activity, location_occupancy, and host_summary",
		)
	}
	return es, nil
}

func newTypeChecker(es *entitySchema, alias *identNode, limits Limits) *typeChecker {
	src := tableSource{
		entity: es,
		alias:  es.spec.Name,
	}
	if alias != nil {
		src.alias = canonicalIdent(alias.name)
		src.aliased = true
	}
	return &typeChecker{
		entity:         es,
		sources:        []tableSource{src},
		maxVisibleSlot: 0,
		limits:         limits,
	}
}

func isValidMuxOwnerToken(owner string) bool {
	if owner == "" || len(owner) > 32 {
		return false
	}
	switch owner {
	case "composite", "all", "auto", "none", "local":
		return false
	}
	for i := 0; i < len(owner); i++ {
		b := owner[i]
		isLower := b >= 'a' && b <= 'z'
		isNum := b >= '0' && b <= '9'
		if i == 0 {
			if !isLower && !isNum {
				return false
			}
		} else if !isLower && !isNum && b != '-' && b != '_' {
			return false
		}
	}
	return true
}

func validateLiteralParentName(name string) error {
	if name == "" || strings.TrimSpace(name) == "" {
		return fmt.Errorf("location name must not be empty")
	}
	if strings.TrimSpace(name) != name {
		return fmt.Errorf("location name %q must not have leading or trailing whitespace", name)
	}
	if !utf8.ValidString(name) || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return fmt.Errorf("location name must be valid UTF-8 without control characters")
	}
	if utf8.RuneCountInString(name) > 128 {
		return fmt.Errorf("location name exceeds maximum length of 128 characters")
	}
	return nil
}

func parseLocationSpec(raw string) (muxOwner, name string, qualified bool, err error) {
	if raw == "" || strings.TrimSpace(raw) == "" {
		return "", "", false, fmt.Errorf("location name must not be empty")
	}
	if strings.TrimSpace(raw) != raw {
		return "", "", false, fmt.Errorf("location name %q must not have leading or trailing whitespace", raw)
	}
	if !utf8.ValidString(raw) || strings.IndexFunc(raw, unicode.IsControl) >= 0 {
		return "", "", false, fmt.Errorf("location name must be valid UTF-8 without control characters")
	}
	if owner, rest, ok := strings.Cut(raw, "::"); ok {
		if strings.Contains(rest, "::") {
			return "", "", false, fmt.Errorf("invalid backend-qualified location %q: only one '::' separator is allowed", raw)
		}
		if !isValidMuxOwnerToken(owner) {
			return "", "", false, fmt.Errorf("invalid Client prefix %q in %q", owner, raw)
		}
		if err := validateLiteralParentName(rest); err != nil {
			return "", "", false, err
		}
		return owner, rest, true, nil
	}
	if err := validateLiteralParentName(raw); err != nil {
		return "", "", false, err
	}
	return "", raw, false, nil
}

func validateLocationNameLiteral(val any, span Span) (string, error) {
	sval, ok := val.(string)
	if !ok {
		return "", singleDiagError(
			DiagType,
			"ERR_INVALID_LOCATION_NAME",
			"location name must be a string",
			span,
			"example: 'axql_test' or 'tmux::axql_test'",
		)
	}
	if _, _, _, err := parseLocationSpec(sval); err != nil {
		kind := DiagSemantic
		if strings.Contains(err.Error(), "exceeds maximum length") {
			kind = DiagLimit
		}
		return "", singleDiagError(
			kind,
			"ERR_INVALID_LOCATION_NAME",
			err.Error(),
			span,
			"use a literal parent location name such as 'axql_test' or 'tmux::axql_test'",
		)
	}
	return sval, nil
}

func validateTargetHostExpr(expr exprNode, limits Limits) (string, error) {
	if expr == nil {
		return "", nil
	}
	tc := &typeChecker{limits: limits, ctx: ctxCreate}
	ve, err := tc.checkExpr(expr)
	if err != nil {
		return "", err
	}
	if !ve.rowConst() || tc.clockUsed {
		return "", singleDiagError(
			DiagSemantic,
			"ERR_TARGET_HOST_MUST_BE_CONST",
			"ON target host must be a constant string literal",
			expr.exprSpan(),
			"example: ON 'box'",
		)
	}
	if ve.valType() == TypeNull {
		return "", singleDiagError(
			DiagSemantic,
			"ERR_INVALID_TARGET_HOST",
			"target host cannot be NULL",
			expr.exprSpan(),
			"example: ON 'box'",
		)
	}
	if ve.valType() != TypeString {
		return "", singleDiagError(
			DiagType,
			"ERR_TYPE_MISMATCH",
			fmt.Sprintf("ON target host must be string, got %s", ve.valType()),
			expr.exprSpan(),
			"example: ON 'box'",
		)
	}
	val, err := evalConstant(expr, ve)
	if err != nil {
		return "", err
	}
	raw, ok := val.(string)
	if !ok {
		return "", singleDiagError(
			DiagSemantic,
			"ERR_INVALID_TARGET_HOST",
			"target host must be a non-empty string",
			expr.exprSpan(),
			"example: ON 'box'",
		)
	}
	if !utf8.ValidString(raw) || strings.IndexFunc(raw, unicode.IsControl) >= 0 {
		return "", singleDiagError(
			DiagSemantic,
			"ERR_INVALID_TARGET_HOST",
			"target host must be valid UTF-8 without control characters",
			expr.exprSpan(),
			"use a configured host name without control characters",
		)
	}
	host := strings.TrimSpace(raw)
	if host == "" {
		return "", singleDiagError(
			DiagSemantic,
			"ERR_INVALID_TARGET_HOST",
			"target host must not be empty",
			expr.exprSpan(),
			"example: ON 'box'",
		)
	}
	if len(host) > 64 || strings.HasPrefix(host, "-") || strings.ContainsAny(host, "/\\") || strings.IndexFunc(host, unicode.IsSpace) >= 0 {
		return "", singleDiagError(
			DiagSemantic,
			"ERR_INVALID_TARGET_HOST",
			fmt.Sprintf("invalid target host %q", host),
			expr.exprSpan(),
			"use a single host alias without slashes, whitespace, or leading dashes",
		)
	}
	return host, nil
}

func compileCreateLocation(c *createLocationStmt, limits Limits) (*compiledPlan, error) {
	tc := &typeChecker{limits: limits, ctx: ctxCreate}
	ve, err := tc.checkExpr(c.name)
	if err != nil {
		return nil, err
	}
	if !ve.rowConst() || tc.clockUsed {
		return nil, singleDiagError(
			DiagSemantic,
			"ERR_CREATE_NAME_MUST_BE_CONST",
			"CREATE LOCATION name must be a constant string literal",
			c.name.exprSpan(),
			"example: CREATE LOCATION 'axql_test'",
		)
	}
	if ve.valType() == TypeNull {
		return nil, singleDiagError(
			DiagSemantic,
			"ERR_INVALID_LOCATION_NAME",
			"location name cannot be NULL",
			c.name.exprSpan(),
			"example: CREATE LOCATION 'axql_test'",
		)
	}
	if ve.valType() != TypeString {
		return nil, singleDiagError(
			DiagType,
			"ERR_TYPE_MISMATCH",
			fmt.Sprintf("CREATE LOCATION name must be string, got %s", ve.valType()),
			c.name.exprSpan(),
			"example: CREATE LOCATION 'axql_test'",
		)
	}
	val, err := evalConstant(c.name, ve)
	if err != nil {
		return nil, err
	}
	name, err := validateLocationNameLiteral(val, c.name.exprSpan())
	if err != nil {
		return nil, err
	}
	targetHost, err := validateTargetHostExpr(c.onHost, limits)
	if err != nil {
		return nil, err
	}
	plan := buildCreatePlan(builtinRegistry.entities[EntityLocations], name)
	plan.targetHost = targetHost
	plan.targetHostSpan = c.onSpan
	return plan, nil
}

func isValidLabelKey(s string) bool {
	if s == "" || utf8.RuneCountInString(s) > 128 {
		return false
	}
	for i, r := range s {
		isAlphaNum := unicode.IsLetter(r) || unicode.IsDigit(r)
		if i == 0 {
			if !isAlphaNum && r != '_' {
				return false
			}
			continue
		}
		if !isAlphaNum && r != '.' && r != '_' && r != '-' && r != '/' && r != ':' {
			return false
		}
	}
	return true
}

func isValidLabelValue(s string) bool {
	if s == "" || utf8.RuneCountInString(s) > 128 {
		return false
	}
	for _, r := range s {
		isAlphaNum := unicode.IsLetter(r) || unicode.IsDigit(r)
		if !isAlphaNum && r != '.' && r != '_' && r != '-' && r != '/' && r != ':' && r != '@' && r != '+' {
			return false
		}
	}
	return true
}

func isValidLabelToken(tok string) bool {
	if tok == "" || strings.HasPrefix(tok, "-") || utf8.RuneCountInString(tok) > 128 {
		return false
	}
	if key, val, hasEq := strings.Cut(tok, "="); hasEq {
		return isValidLabelKey(key) && isValidLabelValue(val)
	}
	return isValidLabelKey(tok)
}

func validateMetadataStringLiteral(field, s string, span Span) (string, error) {
	if !utf8.ValidString(s) || strings.IndexFunc(s, unicode.IsControl) >= 0 {
		return "", singleDiagError(
			DiagSemantic,
			"ERR_INVALID_SET_VALUE",
			fmt.Sprintf("field %q must be valid UTF-8 without control characters", field),
			span,
			"",
		)
	}
	if utf8.RuneCountInString(s) > 256 {
		return "", singleDiagError(
			DiagLimit,
			"ERR_INVALID_SET_VALUE",
			fmt.Sprintf("field %q exceeds maximum length of 256 characters", field),
			span,
			"",
		)
	}
	return s, nil
}

func validateLabelsLiteral(raw string, span Span) (string, error) {
	if !utf8.ValidString(raw) || strings.IndexFunc(raw, unicode.IsControl) >= 0 {
		return "", singleDiagError(
			DiagSemantic,
			"ERR_INVALID_SET_VALUE",
			`field "labels" must be valid UTF-8 without control characters`,
			span,
			"use space- or comma-separated label tokens such as 'env=prod team=ops'",
		)
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return unicode.IsSpace(r) || r == ','
	})
	if len(parts) == 0 {
		return "", nil
	}
	if len(parts) > 64 {
		return "", singleDiagError(
			DiagLimit,
			"ERR_INVALID_SET_VALUE",
			`field "labels" exceeds maximum of 64 label tokens`,
			span,
			"",
		)
	}
	keyValues := make(map[string]string, len(parts))
	for _, tok := range parts {
		if !isValidLabelToken(tok) {
			return "", singleDiagError(
				DiagSemantic,
				"ERR_INVALID_SET_VALUE",
				fmt.Sprintf("invalid label token %q for labels", tok),
				span,
				"use space- or comma-separated bare or key=value label tokens",
			)
		}
		if key, val, hasEq := strings.Cut(tok, "="); hasEq {
			if prev, exists := keyValues[key]; exists && prev != val {
				return "", singleDiagError(
					DiagSemantic,
					"ERR_INVALID_SET_VALUE",
					fmt.Sprintf("conflicting values for label key %q (%q and %q)", key, prev, val),
					span,
					"specify at most one value per label key",
				)
			}
			keyValues[key] = val
		}
	}
	slices.Sort(parts)
	parts = slices.Compact(parts)
	return strings.Join(parts, " "), nil
}

func compileDelete(d *deleteStmt, limits Limits) (*compiledPlan, error) {
	es, err := lookupEntity(d.entity)
	if err != nil {
		return nil, err
	}
	if es.spec.Name != EntitySessions && es.spec.Name != EntityLocations {
		return nil, singleDiagError(DiagSemantic, "ERR_READONLY_ENTITY", "DELETE supports only sessions or locations", d.entity.span, "")
	}
	tc := newTypeChecker(es, d.alias, limits)
	tc.ctx, tc.forbidTranscript = ctxUpdate, true
	where, err := tc.checkExpr(d.where)
	if err != nil {
		return nil, err
	}
	if !deleteBound(d.where) {
		return nil, singleDiagError(DiagSemantic, "ERR_DELETE_UNBOUNDED",
			"DELETE requires a literal id equality or IN list in WHERE",
			d.where.exprSpan(), "select exact local IDs first; use AND for additional conditions")
	}
	if where.valType() != TypeBool {
		return nil, singleDiagError(DiagType, "ERR_WHERE_NOT_BOOL", "DELETE requires a boolean predicate", d.where.exprSpan(), "")
	}
	return commandPlan(StmtDelete, es, d.alias, d.where, nil, false, 0, limits)
}

// Only a positive conjunct can bound the entire predicate. Never infer a
// target from a LIKE pattern, computed value, negation or branch of an OR.
func deleteBound(expr exprNode) bool {
	identity := func(e exprNode) bool {
		col, ok := e.(*colRefExpr)
		return ok && canonicalIdent(col.name) == "id"
	}
	literal := func(e exprNode) bool {
		lit, ok := e.(*literalExpr)
		if !ok || lit.valType != TypeString {
			return false
		}
		s := lit.val.(string)
		return strings.TrimSpace(s) != "" && !strings.ContainsAny(s, "/\\")
	}
	switch e := expr.(type) {
	case *binaryExpr:
		if e.op == opAnd {
			return deleteBound(e.left) || deleteBound(e.right)
		}
		return e.op == opEq && (identity(e.left) && literal(e.right) || identity(e.right) && literal(e.left))
	case *inExpr:
		return !e.negated && identity(e.arg) && len(e.items) > 0 &&
			!slices.ContainsFunc(e.items, func(item exprNode) bool { return !literal(item) })
	}
	return false
}

func compileUpdate(u *updateStmt, limits Limits) (*compiledPlan, error) {
	es, err := lookupEntity(u.entity)
	if err != nil {
		return nil, err
	}
	if es.spec.Name != EntitySessions {
		return nil, singleDiagError(
			DiagSemantic,
			"ERR_READONLY_ENTITY",
			fmt.Sprintf("entity %q is read-only and cannot be updated", es.spec.Name),
			u.entity.span,
			"only sessions supports UPDATE previews",
		)
	}

	tc := newTypeChecker(es, u.alias, limits)
	tc.ctx = ctxUpdate
	tc.forbidTranscript = true
	seen := make(map[string]bool, len(u.assignments))
	assignments := make([]Assignment, 0, len(u.assignments))
	hasStatus := false
	hasLocation := false
	hasMetadata := false
	hasArchived := false

	for _, item := range u.assignments {
		fname := canonicalIdent(item.field.name)
		if seen[fname] {
			return nil, singleDiagError(
				DiagSemantic,
				"ERR_DUPLICATE_ASSIGNMENT",
				fmt.Sprintf("field %q is assigned more than once in SET", fname),
				item.field.span,
				"",
			)
		}
		seen[fname] = true

		if es.spec.Name == EntitySessions && fname == SessionFieldLocation {
			hasLocation = true
			tc.clockUsed = false
			ve, err := tc.checkExpr(item.value)
			if err != nil {
				return nil, err
			}
			if !ve.rowConst() || tc.clockUsed {
				return nil, singleDiagError(
					DiagSemantic,
					"ERR_SET_MUST_BE_CONST",
					`SET value for "location" must be a constant string literal`,
					item.value.exprSpan(),
					"use a literal live parent location name such as 'axql_test'",
				)
			}
			if ve.valType() == TypeNull {
				return nil, singleDiagError(
					DiagSemantic,
					"ERR_INVALID_SET_VALUE",
					`field "location" cannot be set to NULL`,
					item.value.exprSpan(),
					"use a literal live parent location name such as 'axql_test'",
				)
			}
			if ve.valType() != TypeString {
				return nil, singleDiagError(
					DiagType,
					"ERR_SET_TYPE_MISMATCH",
					fmt.Sprintf(`cannot assign %s to string field "location"`, ve.valType()),
					item.value.exprSpan(),
					"",
				)
			}
			val, err := evalConstant(item.value, ve)
			if err != nil {
				return nil, err
			}
			locName, err := validateLocationNameLiteral(val, item.value.exprSpan())
			if err != nil {
				return nil, err
			}
			assignments = append(assignments, Assignment{Field: SessionFieldLocation, Value: locName})
			continue
		}

		fidx, ok := es.fieldIndex[fname]
		if !ok {
			return nil, singleDiagError(
				DiagSchema,
				"ERR_UNKNOWN_FIELD",
				fmt.Sprintf("unknown field %q on entity %q", item.field.name, es.spec.Name),
				item.field.span,
				"sessions allows updating status, name, group, labels, archived, or location",
			)
		}

		fspec := es.spec.Fields[fidx]
		if es.transcriptField[fidx] {
			return nil, singleDiagError(
				DiagSemantic,
				"ERR_TRANSCRIPT_FIELD_IN_MUTATION",
				fmt.Sprintf("transcript field %q cannot be used in UPDATE statements", fspec.Name),
				item.field.span,
				"query transcript fields with SELECT first, then target explicit session keys in UPDATE",
			)
		}
		if !fspec.Updatable {
			return nil, singleDiagError(
				DiagSemantic,
				"ERR_FIELD_NOT_UPDATABLE",
				fmt.Sprintf("field %q on entity %q is not updatable", fspec.Name, es.spec.Name),
				item.field.span,
				"only status, name, group, labels, archived, or location can be updated on sessions",
			)
		}

		tc.clockUsed = false
		ve, err := tc.checkExpr(item.value)
		if err != nil {
			return nil, err
		}

		switch fspec.Name {
		case SessionFieldStatus:
			hasStatus = true
			if !ve.rowConst() || tc.clockUsed {
				return nil, singleDiagError(
					DiagSemantic,
					"ERR_SET_MUST_BE_CONST",
					fmt.Sprintf("SET value for %q must be a constant literal", fspec.Name),
					item.value.exprSpan(),
					"use 'archived' or 'closed'",
				)
			}
			if ve.valType() == TypeNull {
				return nil, singleDiagError(
					DiagSemantic,
					"ERR_INVALID_SET_VALUE",
					fmt.Sprintf("field %q cannot be set to NULL", fspec.Name),
					item.value.exprSpan(),
					"use 'archived' or 'closed'",
				)
			}
			if ve.valType() != fspec.Type {
				return nil, singleDiagError(
					DiagType,
					"ERR_SET_TYPE_MISMATCH",
					fmt.Sprintf("cannot assign %s to %s field %q", ve.valType(), fspec.Type, fspec.Name),
					item.value.exprSpan(),
					"",
				)
			}
			val, err := evalConstant(item.value, ve)
			if err != nil {
				return nil, err
			}
			if len(fspec.AllowedSet) > 0 {
				sval, ok := val.(string)
				if !ok || !slices.Contains(fspec.AllowedSet, sval) {
					hint := fmt.Sprintf("%s may only be set to %s", fspec.Name, formatAllowed(fspec.AllowedSet))
					return nil, singleDiagError(
						DiagSemantic,
						"ERR_INVALID_SET_VALUE",
						fmt.Sprintf("invalid value %q for %s", sval, fspec.Name),
						item.value.exprSpan(),
						hint,
					)
				}
			}
			assignments = append(assignments, Assignment{Field: fspec.Name, Value: val})

		case SessionFieldName, SessionFieldGroup:
			hasMetadata = true
			if !ve.rowConst() || tc.clockUsed {
				return nil, singleDiagError(
					DiagSemantic,
					"ERR_SET_MUST_BE_CONST",
					fmt.Sprintf("SET value for %q must be a constant string literal or NULL", fspec.Name),
					item.value.exprSpan(),
					"",
				)
			}
			if ve.valType() == TypeNull {
				assignments = append(assignments, Assignment{Field: fspec.Name, Value: ""})
				continue
			}
			if ve.valType() != TypeString {
				return nil, singleDiagError(
					DiagType,
					"ERR_SET_TYPE_MISMATCH",
					fmt.Sprintf("cannot assign %s to %s field %q", ve.valType(), fspec.Type, fspec.Name),
					item.value.exprSpan(),
					"",
				)
			}
			val, err := evalConstant(item.value, ve)
			if err != nil {
				return nil, err
			}
			if val == nil {
				assignments = append(assignments, Assignment{Field: fspec.Name, Value: ""})
				continue
			}
			sval, err := validateMetadataStringLiteral(fspec.Name, val.(string), item.value.exprSpan())
			if err != nil {
				return nil, err
			}
			assignments = append(assignments, Assignment{Field: fspec.Name, Value: sval})

		case SessionFieldLabels:
			hasMetadata = true
			if !ve.rowConst() || tc.clockUsed {
				return nil, singleDiagError(
					DiagSemantic,
					"ERR_SET_MUST_BE_CONST",
					`SET value for "labels" must be a constant string literal or NULL`,
					item.value.exprSpan(),
					"",
				)
			}
			if ve.valType() == TypeNull {
				assignments = append(assignments, Assignment{Field: fspec.Name, Value: ""})
				continue
			}
			if ve.valType() != TypeString {
				return nil, singleDiagError(
					DiagType,
					"ERR_SET_TYPE_MISMATCH",
					fmt.Sprintf("cannot assign %s to %s field %q", ve.valType(), fspec.Type, fspec.Name),
					item.value.exprSpan(),
					"",
				)
			}
			val, err := evalConstant(item.value, ve)
			if err != nil {
				return nil, err
			}
			if val == nil {
				assignments = append(assignments, Assignment{Field: fspec.Name, Value: ""})
				continue
			}
			norm, err := validateLabelsLiteral(val.(string), item.value.exprSpan())
			if err != nil {
				return nil, err
			}
			assignments = append(assignments, Assignment{Field: fspec.Name, Value: norm})

		case SessionFieldArchived:
			hasMetadata = true
			hasArchived = true
			if !ve.rowConst() || tc.clockUsed {
				return nil, singleDiagError(
					DiagSemantic,
					"ERR_SET_MUST_BE_CONST",
					`SET value for "archived" must be a constant boolean literal`,
					item.value.exprSpan(),
					"use TRUE or FALSE",
				)
			}
			if ve.valType() == TypeNull {
				return nil, singleDiagError(
					DiagSemantic,
					"ERR_INVALID_SET_VALUE",
					`field "archived" cannot be set to NULL`,
					item.value.exprSpan(),
					"use TRUE or FALSE",
				)
			}
			if ve.valType() != TypeBool {
				return nil, singleDiagError(
					DiagType,
					"ERR_SET_TYPE_MISMATCH",
					fmt.Sprintf("cannot assign %s to %s field %q", ve.valType(), fspec.Type, fspec.Name),
					item.value.exprSpan(),
					"use TRUE or FALSE",
				)
			}
			val, err := evalConstant(item.value, ve)
			if err != nil {
				return nil, err
			}
			bval, ok := val.(bool)
			if !ok {
				return nil, singleDiagError(
					DiagSemantic,
					"ERR_INVALID_SET_VALUE",
					`field "archived" cannot be set to NULL`,
					item.value.exprSpan(),
					"use TRUE or FALSE",
				)
			}
			assignments = append(assignments, Assignment{Field: fspec.Name, Value: bval})

		default:
			return nil, singleDiagError(
				DiagSemantic,
				"ERR_FIELD_NOT_UPDATABLE",
				fmt.Sprintf("field %q on entity %q is not updatable", fspec.Name, es.spec.Name),
				item.field.span,
				"",
			)
		}
	}

	if hasLocation && (hasStatus || hasMetadata) {
		return nil, singleDiagError(
			DiagSemantic,
			"ERR_UPDATE_MIXED_ASSIGNMENTS",
			"cannot combine location with status or metadata fields in the same UPDATE statement",
			u.span,
			"run location placements and status or metadata updates as separate statements",
		)
	}
	if hasStatus && hasArchived {
		return nil, singleDiagError(
			DiagSemantic,
			"ERR_CONFLICTING_ASSIGNMENTS",
			"cannot combine status and archived in the same UPDATE statement",
			u.span,
			"use SET status = 'archived'|'closed' for stopped-only archiving, or SET archived = TRUE|FALSE for metadata updates",
		)
	}
	if hasStatus && hasMetadata {
		return nil, singleDiagError(
			DiagSemantic,
			"ERR_UPDATE_MIXED_ASSIGNMENTS",
			"cannot combine status with metadata fields in the same UPDATE statement",
			u.span,
			"run status updates separately, or combine SET archived = TRUE with other metadata fields",
		)
	}

	if hasStatus || hasMetadata {
		// Preserve strict status/metadata rules: WHERE required; ORDER BY and LIMIT forbidden.
		if u.where == nil {
			return nil, singleDiagError(
				DiagSemantic,
				"ERR_UPDATE_NO_WHERE",
				"UPDATE requires a WHERE predicate",
				u.span,
				"add a WHERE clause to select target sessions explicitly",
			)
		}
		if len(u.orderBy) > 0 {
			msg := "UPDATE SET status does not allow ORDER BY"
			if hasMetadata {
				msg = "UPDATE metadata does not allow ORDER BY"
			}
			return nil, singleDiagError(
				DiagSemantic,
				"ERR_UPDATE_NO_LIMIT",
				msg,
				u.orderSpan,
				"UPDATE previews always match the full WHERE predicate without LIMIT, OFFSET, or ORDER BY",
			)
		}
		if u.hasLimit {
			msg := "UPDATE SET status does not allow LIMIT"
			if hasMetadata {
				msg = "UPDATE metadata does not allow LIMIT"
			}
			return nil, singleDiagError(
				DiagSemantic,
				"ERR_UPDATE_NO_LIMIT",
				msg,
				u.limitSpan,
				"UPDATE previews always match the full WHERE predicate without LIMIT, OFFSET, or ORDER BY",
			)
		}
	} else if hasLocation {
		// Safe bounded placement selection: require WHERE or ORDER BY ... LIMIT.
		if u.where == nil && !u.hasLimit {
			return nil, singleDiagError(
				DiagSemantic,
				"ERR_UPDATE_UNBOUNDED",
				"UPDATE sessions SET location requires a WHERE clause or ORDER BY ... LIMIT",
				u.span,
				"add a WHERE predicate or ORDER BY <field> ASC|DESC LIMIT <n>",
			)
		}
		if u.hasLimit && len(u.orderBy) == 0 {
			return nil, singleDiagError(
				DiagSemantic,
				"ERR_UPDATE_LIMIT_REQUIRES_ORDER",
				"UPDATE with LIMIT requires an explicit ORDER BY clause for deterministic selection",
				u.limitSpan,
				"add ORDER BY <field> ASC|DESC before LIMIT",
			)
		}
	}

	var whereExpr typedExpr
	if u.where != nil {
		whereExpr, err = tc.checkExpr(u.where)
		if err != nil {
			return nil, err
		}
		if whereExpr.valType() != TypeBool && whereExpr.valType() != TypeNull {
			return nil, singleDiagError(
				DiagType,
				"ERR_WHERE_NOT_BOOL",
				fmt.Sprintf("WHERE predicate must evaluate to bool, got %s", whereExpr.valType()),
				u.where.exprSpan(),
				"",
			)
		}
	}

	for _, oi := range u.orderBy {
		if _, err := tc.checkExpr(oi.expr); err != nil {
			return nil, err
		}
	}

	targetHost, err := validateTargetHostExpr(u.onHost, limits)
	if err != nil {
		return nil, err
	}

	plan, err := commandPlan(StmtUpdate, es, u.alias, u.where, u.orderBy, u.hasLimit, u.limit, limits)
	if err != nil {
		return nil, err
	}
	plan.assignments = assignments
	plan.targetHost = targetHost
	plan.targetHostSpan = u.onSpan
	return plan, nil
}

func formatAllowed(vals []string) string {
	quoted := make([]string, len(vals))
	for i, v := range vals {
		quoted[i] = "'" + v + "'"
	}
	return strings.Join(quoted, " or ")
}

func (tc *typeChecker) lookupQualifier(qual string, span Span) (int, error) {
	canon := canonicalIdent(qual)
	for i := 0; i <= tc.maxVisibleSlot && i < len(tc.sources); i++ {
		if tc.sources[i].alias == canon {
			return i, nil
		}
	}
	for i := 0; i <= tc.maxVisibleSlot && i < len(tc.sources); i++ {
		src := tc.sources[i]
		if src.aliased && src.entity.spec.Name == canon {
			return -1, singleDiagError(
				DiagSchema,
				"ERR_UNKNOWN_QUALIFIER",
				fmt.Sprintf("unknown qualifier %q; entity %q is aliased as %q", qual, src.entity.spec.Name, src.alias),
				span,
				fmt.Sprintf("use alias %q", src.alias),
			)
		}
	}
	valid := make([]string, 0, tc.maxVisibleSlot+1)
	for i := 0; i <= tc.maxVisibleSlot && i < len(tc.sources); i++ {
		valid = append(valid, fmt.Sprintf("%q", tc.sources[i].alias))
	}
	hint := ""
	if len(valid) == 1 {
		hint = fmt.Sprintf("valid qualifier is %s", valid[0])
	} else if len(valid) > 1 {
		hint = fmt.Sprintf("valid qualifiers are %s", strings.Join(valid, ", "))
	}
	return -1, singleDiagError(
		DiagSchema,
		"ERR_UNKNOWN_QUALIFIER",
		fmt.Sprintf("unknown qualifier %q", qual),
		span,
		hint,
	)
}

func (tc *typeChecker) checkExpr(node exprNode) (typedExpr, error) {
	switch e := node.(type) {
	case *literalExpr:
		return &tLiteral{typ: e.valType, val: e.val, span: e.span}, nil

	case *colRefExpr:
		if len(tc.sources) == 0 {
			return nil, singleDiagError(
				DiagSemantic,
				"ERR_CREATE_NAME_MUST_BE_CONST",
				fmt.Sprintf("unexpected identifier %q; expected a quoted string literal", e.name),
				e.span,
				"example: CREATE LOCATION 'axql_test'",
			)
		}
		canon := canonicalIdent(e.name)
		if e.qualifier != "" {
			slot, err := tc.lookupQualifier(e.qualifier, e.qualSpan)
			if err != nil {
				return nil, err
			}
			srcES := tc.sources[slot].entity
			idx, ok := srcES.fieldIndex[canon]
			if !ok {
				return nil, singleDiagError(
					DiagSchema,
					"ERR_UNKNOWN_FIELD",
					fmt.Sprintf("unknown field %q on entity %q", e.name, srcES.spec.Name),
					e.span,
					"",
				)
			}
			f := srcES.spec.Fields[idx]
			if srcES.transcriptField[idx] {
				if tc.forbidTranscript {
					return nil, singleDiagError(
						DiagSemantic,
						"ERR_TRANSCRIPT_FIELD_IN_MUTATION",
						fmt.Sprintf("transcript field %q cannot be used in UPDATE statements", f.Name),
						e.span,
						"query transcript fields with SELECT first, then target explicit session keys in UPDATE",
					)
				}
			}
			return &tField{name: f.Name, typ: f.Type, span: e.span}, nil
		}

		// Resolve unqualified field across all visible sources.
		var matchSlot, matchIdx int
		var matchAliases []string
		for slot := 0; slot <= tc.maxVisibleSlot && slot < len(tc.sources); slot++ {
			if idx, ok := tc.sources[slot].entity.fieldIndex[canon]; ok {
				if len(matchAliases) == 0 {
					matchSlot = slot
					matchIdx = idx
				}
				matchAliases = append(matchAliases, tc.sources[slot].alias)
			}
		}
		if len(matchAliases) > 1 {
			return nil, singleDiagError(
				DiagSchema,
				"ERR_AMBIGUOUS_FIELD",
				fmt.Sprintf("ambiguous field %q matches multiple sources (%s)", e.name, strings.Join(matchAliases, ", ")),
				e.span,
				fmt.Sprintf("qualify the field with a table name or alias (e.g. %s.%s)", matchAliases[0], canon),
			)
		}
		if len(matchAliases) == 0 {
			return nil, singleDiagError(DiagSchema, "ERR_UNKNOWN_FIELD", fmt.Sprintf("unknown field %q on entity %q", e.name, tc.entity.spec.Name), e.span, "")
		}
		srcES := tc.sources[matchSlot].entity
		f := srcES.spec.Fields[matchIdx]
		if srcES.transcriptField[matchIdx] {
			if tc.forbidTranscript {
				return nil, singleDiagError(
					DiagSemantic,
					"ERR_TRANSCRIPT_FIELD_IN_MUTATION",
					fmt.Sprintf("transcript field %q cannot be used in UPDATE statements", f.Name),
					e.span,
					"query transcript fields with SELECT first, then target explicit session keys in UPDATE",
				)
			}
		}
		return &tField{name: f.Name, typ: f.Type, span: e.span}, nil

	case *unaryExpr:
		arg, err := tc.checkExpr(e.arg)
		if err != nil {
			return nil, err
		}
		at := arg.valType()
		switch e.op {
		case opNot:
			if at != TypeBool && at != TypeNull {
				return nil, singleDiagError(DiagType, "ERR_TYPE_MISMATCH", fmt.Sprintf("NOT requires bool operand, got %s", at), e.span, "")
			}
			return &tUnary{op: opNot, arg: arg, typ: TypeBool, span: e.span}, nil
		case opNeg, opPos:
			if at != TypeInt && at != TypeFloat && at != TypeDuration && at != TypeNull {
				return nil, singleDiagError(DiagType, "ERR_TYPE_MISMATCH", fmt.Sprintf("unary sign requires int, float, or duration operand, got %s", at), e.span, "")
			}
			return &tUnary{op: e.op, arg: arg, typ: at, span: e.span}, nil
		}

	case *binaryExpr:
		return tc.checkBinary(e)

	case *isExpr:
		arg, err := tc.checkExpr(e.arg)
		if err != nil {
			return nil, err
		}
		if (e.test == isTrue || e.test == isFalse) && arg.valType() != TypeBool && arg.valType() != TypeNull {
			return nil, singleDiagError(
				DiagType,
				"ERR_TYPE_MISMATCH",
				fmt.Sprintf("IS TRUE / IS FALSE requires bool operand, got %s", arg.valType()),
				e.span,
				"",
			)
		}
		return &tIs{arg: arg, test: e.test, negated: e.negated, span: e.span}, nil

	case *likeExpr:
		return tc.checkLike(e)

	case *inExpr:
		return tc.checkIn(e)

	case *betweenExpr:
		return tc.checkBetween(e)

	case *callExpr:
		return tc.checkCall(e)

	case *windowExpr:
		return tc.checkWindow(e)
	}
	return nil, singleDiagError(DiagSyntax, "ERR_UNSUPPORTED_EXPR", "unsupported expression", node.exprSpan(), "")
}

func commonComparableType(a, b ValueType) (ValueType, bool) {
	if a == TypeNull {
		return b, true
	}
	if b == TypeNull {
		return a, true
	}
	if a == b {
		return a, true
	}
	if (a == TypeInt && b == TypeFloat) || (a == TypeFloat && b == TypeInt) {
		return TypeFloat, true
	}
	return TypeUnknown, false
}

func (tc *typeChecker) checkBinary(e *binaryExpr) (typedExpr, error) {
	left, err := tc.checkExpr(e.left)
	if err != nil {
		return nil, err
	}
	right, err := tc.checkExpr(e.right)
	if err != nil {
		return nil, err
	}
	lt, rt := left.valType(), right.valType()
	e.leftType, e.rightType = lt, rt

	switch e.op {
	case opAnd, opOr:
		if lt != TypeBool && lt != TypeNull {
			return nil, singleDiagError(DiagType, "ERR_TYPE_MISMATCH", fmt.Sprintf("logical operator requires bool left operand, got %s", lt), e.left.exprSpan(), "")
		}
		if rt != TypeBool && rt != TypeNull {
			return nil, singleDiagError(DiagType, "ERR_TYPE_MISMATCH", fmt.Sprintf("logical operator requires bool right operand, got %s", rt), e.right.exprSpan(), "")
		}
		return &tBinary{op: e.op, left: left, right: right, typ: TypeBool, span: e.span}, nil

	case opEq, opNeq, opLt, opLte, opGt, opGte:
		effType, ok := commonComparableType(lt, rt)
		if !ok {
			hint := ""
			if (lt == TypeTimestamp && rt == TypeString) || (lt == TypeString && rt == TypeTimestamp) {
				hint = "wrap date text in TIMESTAMP(...) or compare DATE(...) on both sides"
			}
			return nil, singleDiagError(
				DiagType,
				"ERR_TYPE_MISMATCH",
				fmt.Sprintf("cannot compare %s with %s", lt, rt),
				e.span,
				hint,
			)
		}
		if e.op != opEq && e.op != opNeq && effType == TypeBool {
			return nil, singleDiagError(
				DiagType,
				"ERR_UNORDERABLE_TYPE",
				"ordering comparison is not supported for bool values",
				e.span,
				"use =, !=, IS TRUE, or IS FALSE",
			)
		}
		return &tBinary{op: e.op, left: left, right: right, typ: TypeBool, span: e.span}, nil

	case opAdd:
		switch {
		case lt == TypeNull && rt == TypeNull:
			return &tBinary{op: opAdd, left: left, right: right, typ: TypeNull, span: e.span}, nil
		case (lt == TypeInt || lt == TypeNull) && (rt == TypeInt || rt == TypeNull):
			return &tBinary{op: opAdd, left: left, right: right, typ: TypeInt, span: e.span}, nil
		case (lt == TypeFloat || lt == TypeInt || lt == TypeNull) && (rt == TypeFloat || rt == TypeInt || rt == TypeNull) && (lt == TypeFloat || rt == TypeFloat):
			return &tBinary{op: opAdd, left: left, right: right, typ: TypeFloat, span: e.span}, nil
		case (lt == TypeTimestamp || lt == TypeNull) && (rt == TypeInt || rt == TypeDuration || rt == TypeNull):
			if lt == TypeTimestamp || rt == TypeDuration {
				typ := TypeTimestamp
				if lt == TypeNull && rt == TypeDuration {
					typ = TypeDuration
				}
				return &tBinary{op: opAdd, left: left, right: right, typ: typ, span: e.span}, nil
			}
		case lt == TypeDuration && (rt == TypeDuration || rt == TypeNull):
			return &tBinary{op: opAdd, left: left, right: right, typ: TypeDuration, span: e.span}, nil
		}
		hint := "supported '+' combinations are int + int, float + numeric, timestamp + int (days), timestamp + duration, and duration + duration"
		if (lt == TypeTimestamp || lt == TypeDuration) && rt == TypeFloat || lt == TypeFloat && (rt == TypeTimestamp || rt == TypeDuration) {
			hint = "fractional numbers cannot be added to timestamps or durations; use integer days or duration functions such as HOURS(12) or DURATION('12h')"
		}
		return nil, singleDiagError(
			DiagType,
			"ERR_TYPE_MISMATCH",
			fmt.Sprintf("cannot add %s and %s", lt, rt),
			e.span,
			hint,
		)

	case opSub:
		switch {
		case lt == TypeNull && rt == TypeNull:
			return &tBinary{op: opSub, left: left, right: right, typ: TypeNull, span: e.span}, nil
		case (lt == TypeInt || lt == TypeNull) && (rt == TypeInt || rt == TypeNull):
			return &tBinary{op: opSub, left: left, right: right, typ: TypeInt, span: e.span}, nil
		case (lt == TypeFloat || lt == TypeInt || lt == TypeNull) && (rt == TypeFloat || rt == TypeInt || rt == TypeNull) && (lt == TypeFloat || rt == TypeFloat):
			return &tBinary{op: opSub, left: left, right: right, typ: TypeFloat, span: e.span}, nil
		case lt == TypeTimestamp && (rt == TypeInt || rt == TypeDuration || rt == TypeNull):
			return &tBinary{op: opSub, left: left, right: right, typ: TypeTimestamp, span: e.span}, nil
		case lt == TypeTimestamp && rt == TypeTimestamp:
			return &tBinary{op: opSub, left: left, right: right, typ: TypeDuration, span: e.span}, nil
		case (lt == TypeDuration || lt == TypeNull) && (rt == TypeDuration || rt == TypeNull):
			return &tBinary{op: opSub, left: left, right: right, typ: TypeDuration, span: e.span}, nil
		case lt == TypeNull && rt == TypeTimestamp:
			return &tBinary{op: opSub, left: left, right: right, typ: TypeDuration, span: e.span}, nil
		}
		hint := "supported '-' combinations are int - int, float - numeric, timestamp - int (days), timestamp - duration, timestamp - timestamp, and duration - duration"
		if (lt == TypeTimestamp || lt == TypeDuration) && rt == TypeFloat || lt == TypeFloat && (rt == TypeTimestamp || rt == TypeDuration) {
			hint = "fractional numbers cannot be subtracted from timestamps or durations; use integer days or duration functions such as HOURS(12) or DURATION('12h')"
		}
		return nil, singleDiagError(
			DiagType,
			"ERR_TYPE_MISMATCH",
			fmt.Sprintf("cannot subtract %s from %s", rt, lt),
			e.span,
			hint,
		)
	}
	return nil, singleDiagError(DiagSyntax, "ERR_UNSUPPORTED_OP", "unsupported binary operator", e.span, "")
}

func (tc *typeChecker) checkLike(e *likeExpr) (typedExpr, error) {
	arg, err := tc.checkExpr(e.arg)
	if err != nil {
		return nil, err
	}
	if arg.valType() != TypeString && arg.valType() != TypeNull {
		return nil, singleDiagError(DiagType, "ERR_TYPE_MISMATCH", fmt.Sprintf("LIKE requires string left operand, got %s", arg.valType()), e.arg.exprSpan(), "")
	}
	pat, err := tc.checkExpr(e.pattern)
	if err != nil {
		if !e.barePattern {
			if col, ok := e.pattern.(*colRefExpr); ok && col.qualifier == "" {
				if axErr, isAx := AsError(err); isAx && len(axErr.Diagnostics) > 0 && axErr.Diagnostics[0].Code == "ERR_UNKNOWN_FIELD" && axErr.Diagnostics[0].Hint == "" {
					axErr.Diagnostics[0].Hint = fmt.Sprintf(`use '%s' for a literal match, %%%s%% for a wildcard pattern, or '...' ESCAPE '\' for a quoted wildcard pattern`, col.name, col.name)
				}
			}
		}
		return nil, err
	}
	if pat.valType() != TypeString && pat.valType() != TypeNull {
		return nil, singleDiagError(DiagType, "ERR_TYPE_MISMATCH", fmt.Sprintf("LIKE pattern must be string, got %s", pat.valType()), e.pattern.exprSpan(), "")
	}
	var esc typedExpr
	if e.escape != nil {
		esc, err = tc.checkExpr(e.escape)
		if err != nil {
			return nil, err
		}
		if esc.valType() != TypeString && esc.valType() != TypeNull {
			return nil, singleDiagError(DiagType, "ERR_TYPE_MISMATCH", fmt.Sprintf("LIKE ESCAPE must be a single-character string, got %s", esc.valType()), e.escape.exprSpan(), "")
		}
	}

	var compiled *compiledLikePattern
	patLit, patStatic := pat.(*tLiteral)
	var escRune rune
	var hasEsc bool
	escStatic := true
	if esc != nil {
		if el, ok := esc.(*tLiteral); ok {
			if el.val != nil {
				r, err := parseEscapeRune(el.val.(string), el.span)
				if err != nil {
					return nil, err
				}
				escRune, hasEsc = r, true
			}
		} else {
			escStatic = false
		}
	}
	if patStatic && escStatic && patLit.val != nil && (esc == nil || hasEsc) {
		compiled, err = compileLikePattern(patLit.val.(string), e.barePattern, hasEsc, escRune, e.caseInsensitive, tc.limits, patLit.span)
		if err != nil {
			return nil, err
		}
	}

	return &tLike{
		arg:             arg,
		pattern:         pat,
		escape:          esc,
		compiled:        compiled,
		barePattern:     e.barePattern,
		caseInsensitive: e.caseInsensitive,
		negated:         e.negated,
		limits:          tc.limits,
		span:            e.span,
	}, nil
}

func (tc *typeChecker) checkIn(e *inExpr) (typedExpr, error) {
	arg, err := tc.checkExpr(e.arg)
	if err != nil {
		return nil, err
	}
	expected := arg.valType()
	items := make([]typedExpr, len(e.items))
	for i, it := range e.items {
		ti, err := tc.checkExpr(it)
		if err != nil {
			return nil, err
		}
		tt := ti.valType()
		next, ok := commonComparableType(expected, tt)
		if !ok {
			return nil, singleDiagError(
				DiagType,
				"ERR_TYPE_MISMATCH",
				fmt.Sprintf("IN list item has type %s, expected %s", tt, expected),
				it.exprSpan(),
				"",
			)
		}
		expected = next
		items[i] = ti
	}
	return &tIn{arg: arg, items: items, negated: e.negated, span: e.span}, nil
}

func (tc *typeChecker) checkBetween(e *betweenExpr) (typedExpr, error) {
	arg, err := tc.checkExpr(e.arg)
	if err != nil {
		return nil, err
	}
	low, err := tc.checkExpr(e.low)
	if err != nil {
		return nil, err
	}
	high, err := tc.checkExpr(e.high)
	if err != nil {
		return nil, err
	}
	eff := TypeNull
	for _, te := range []typedExpr{arg, low, high} {
		next, ok := commonComparableType(eff, te.valType())
		if !ok {
			return nil, singleDiagError(
				DiagType,
				"ERR_TYPE_MISMATCH",
				fmt.Sprintf("BETWEEN operands must share compatible types (got %s and %s)", eff, te.valType()),
				te.exprSpan(),
				"",
			)
		}
		eff = next
	}
	if eff == TypeBool {
		return nil, singleDiagError(DiagType, "ERR_UNORDERABLE_TYPE", "BETWEEN is not supported for bool values", e.span, "")
	}
	return &tBetween{arg: arg, low: low, high: high, negated: e.negated, span: e.span}, nil
}

func (tc *typeChecker) checkCall(e *callExpr) (typedExpr, error) {
	if _, ok := builtinRegistry.functions[e.name]; !ok {
		return nil, singleDiagError(
			DiagSchema,
			"ERR_UNKNOWN_FUNCTION",
			fmt.Sprintf("unknown function %q", e.name),
			e.nameSpan,
			"call Schema() or check AXQL.md for supported built-in functions",
		)
	}
	if e.name == "ROW_NUMBER" {
		return nil, singleDiagError(
			DiagSemantic,
			"ERR_WINDOW_REQUIRES_OVER",
			"window function ROW_NUMBER requires an OVER (...) clause",
			e.span,
			"example: ROW_NUMBER() OVER (PARTITION BY session_id ORDER BY timestamp DESC NULLS LAST, seq DESC)",
		)
	}
	if isAggregateFunction(e.name) {
		return tc.checkAggregateCall(e)
	}
	if e.star || e.distinct {
		return nil, singleDiagError(
			DiagSyntax,
			"ERR_INVALID_FUNC_SYNTAX",
			fmt.Sprintf("function %s does not accept * or DISTINCT", e.name),
			e.span,
			"",
		)
	}

	args := make([]typedExpr, len(e.args))
	for i, a := range e.args {
		ta, err := tc.checkExpr(a)
		if err != nil {
			return nil, err
		}
		args[i] = ta
	}

	expectArity := func(minArgs, maxArgs int) error {
		if len(args) < minArgs || len(args) > maxArgs {
			if minArgs == maxArgs {
				return singleDiagError(DiagType, "ERR_ARITY", fmt.Sprintf("%s expects %d argument(s), got %d", e.name, minArgs, len(args)), e.span, "")
			}
			return singleDiagError(DiagType, "ERR_ARITY", fmt.Sprintf("%s expects %d to %d arguments, got %d", e.name, minArgs, maxArgs, len(args)), e.span, "")
		}
		return nil
	}

	switch e.name {
	case "CURRENT_DATETIME", "NOW", "CURRENT_DATE":
		if err := expectArity(0, 0); err != nil {
			return nil, err
		}
		tc.clockUsed = true
		return &tCall{name: e.name, args: nil, typ: TypeTimestamp, span: e.span}, nil

	case "TIMESTAMP":
		if err := expectArity(1, 1); err != nil {
			return nil, err
		}
		at := args[0].valType()
		if at != TypeString && at != TypeTimestamp && at != TypeNull {
			return nil, singleDiagError(DiagType, "ERR_TYPE_MISMATCH", fmt.Sprintf("TIMESTAMP expects string or timestamp, got %s", at), args[0].exprSpan(), "")
		}
		if lit, ok := args[0].(*tLiteral); ok && lit.typ == TypeString {
			ts, err := parseTimestampString(lit.val.(string), lit.span)
			if err != nil {
				return nil, err
			}
			return &tLiteral{typ: TypeTimestamp, val: ts, span: e.span}, nil
		}
		return &tCall{name: e.name, args: args, typ: TypeTimestamp, span: e.span}, nil

	case "DATE":
		// Native date() is calendar text, not an AX timestamp. Strict write
		// predicates require TIMESTAMP(DATE(...)) for instant comparisons.
		if err := expectArity(1, 1); err != nil {
			return nil, err
		}
		if typ := args[0].valType(); typ != TypeTimestamp && typ != TypeString && typ != TypeNull {
			return nil, singleDiagError(DiagType, "ERR_TYPE_MISMATCH", "DATE expects a string or timestamp", e.span, "")
		}
		return &tCall{name: e.name, args: args, typ: TypeString, span: e.span}, nil

	case "DURATION":
		if err := expectArity(1, 1); err != nil {
			return nil, err
		}
		at := args[0].valType()
		if at != TypeString && at != TypeNull {
			return nil, singleDiagError(DiagType, "ERR_TYPE_MISMATCH", fmt.Sprintf("DURATION expects string literal, got %s", at), args[0].exprSpan(), "example: DURATION('7d') or DURATION('12h30m')")
		}
		if lit, ok := args[0].(*tLiteral); ok && lit.typ == TypeString {
			d, err := parseDurationString(lit.val.(string), lit.span)
			if err != nil {
				return nil, err
			}
			return &tLiteral{typ: TypeDuration, val: d, span: e.span}, nil
		}
		return &tCall{name: e.name, args: args, typ: TypeDuration, span: e.span}, nil

	case "WEEKS", "DAYS", "HOURS", "MINUTES", "SECONDS":
		if err := expectArity(1, 1); err != nil {
			return nil, err
		}
		at := args[0].valType()
		if at != TypeInt && at != TypeNull {
			return nil, singleDiagError(DiagType, "ERR_TYPE_MISMATCH", fmt.Sprintf("%s expects int, got %s", e.name, at), args[0].exprSpan(), "")
		}
		if lit, ok := args[0].(*tLiteral); ok && lit.typ == TypeInt {
			d, err := scaleDuration(lit.val.(int64), durationUnitForFunc(e.name), e.span)
			if err != nil {
				return nil, err
			}
			return &tLiteral{typ: TypeDuration, val: d, span: e.span}, nil
		}
		return &tCall{name: e.name, args: args, typ: TypeDuration, span: e.span}, nil

	case "AGO":
		if err := expectArity(1, 1); err != nil {
			return nil, err
		}
		at := args[0].valType()
		if at != TypeDuration && at != TypeInt && at != TypeString && at != TypeNull {
			return nil, singleDiagError(DiagType, "ERR_TYPE_MISMATCH", fmt.Sprintf("AGO expects duration, int (days), or duration string, got %s", at), args[0].exprSpan(), "examples: AGO('7d'), AGO(HOURS(12)), AGO(3)")
		}
		tc.clockUsed = true
		if lit, ok := args[0].(*tLiteral); ok {
			if lit.typ == TypeString {
				d, err := parseDurationString(lit.val.(string), lit.span)
				if err != nil {
					return nil, err
				}
				args[0] = &tLiteral{typ: TypeDuration, val: d, span: lit.span}
			} else if lit.typ == TypeInt {
				d, err := scaleDuration(lit.val.(int64), 24*time.Hour, lit.span)
				if err != nil {
					return nil, err
				}
				args[0] = &tLiteral{typ: TypeDuration, val: d, span: lit.span}
			}
		}
		return &tCall{name: e.name, args: args, typ: TypeTimestamp, span: e.span}, nil

	case "DATE_ADD", "DATE_SUB":
		if err := expectArity(2, 3); err != nil {
			return nil, err
		}
		if args[0].valType() != TypeTimestamp && args[0].valType() != TypeNull {
			return nil, singleDiagError(DiagType, "ERR_TYPE_MISMATCH", fmt.Sprintf("%s first argument must be timestamp, got %s", e.name, args[0].valType()), args[0].exprSpan(), "")
		}
		if len(args) == 2 {
			a1 := args[1].valType()
			if a1 != TypeDuration && a1 != TypeInt && a1 != TypeNull {
				return nil, singleDiagError(DiagType, "ERR_TYPE_MISMATCH", fmt.Sprintf("%s second argument must be duration or int (days), got %s", e.name, a1), args[1].exprSpan(), "")
			}
			return &tCall{name: e.name, args: args, typ: TypeTimestamp, span: e.span}, nil
		}
		// 3-arg form: DATE_ADD(ts, n, 'day')
		if args[1].valType() != TypeInt && args[1].valType() != TypeNull {
			return nil, singleDiagError(DiagType, "ERR_TYPE_MISMATCH", fmt.Sprintf("%s amount must be int when unit is specified, got %s", e.name, args[1].valType()), args[1].exprSpan(), "")
		}
		unitLit, ok := args[2].(*tLiteral)
		if !ok || unitLit.typ != TypeString {
			return nil, singleDiagError(DiagType, "ERR_TYPE_MISMATCH", fmt.Sprintf("%s unit must be a string literal", e.name), args[2].exprSpan(), "valid units: 'second', 'minute', 'hour', 'day', 'week'")
		}
		unitDur, ok := parseUnitName(unitLit.val.(string))
		if !ok {
			return nil, singleDiagError(DiagSemantic, "ERR_INVALID_TIME_UNIT", fmt.Sprintf("invalid time unit %q", unitLit.val.(string)), unitLit.span, "valid units: 'second', 'minute', 'hour', 'day', 'week'")
		}
		return &tCall{name: e.name, args: args[:2], typ: TypeTimestamp, unitScale: unitDur, span: e.span}, nil

	case "LOWER", "UPPER", "TRIM":
		if err := expectArity(1, 1); err != nil {
			return nil, err
		}
		if args[0].valType() != TypeString && args[0].valType() != TypeNull {
			return nil, singleDiagError(DiagType, "ERR_TYPE_MISMATCH", fmt.Sprintf("%s expects string, got %s", e.name, args[0].valType()), args[0].exprSpan(), "")
		}
		return &tCall{name: e.name, args: args, typ: TypeString, span: e.span}, nil

	case "LENGTH":
		if err := expectArity(1, 1); err != nil {
			return nil, err
		}
		if args[0].valType() != TypeString && args[0].valType() != TypeNull {
			return nil, singleDiagError(DiagType, "ERR_TYPE_MISMATCH", fmt.Sprintf("LENGTH expects string, got %s", args[0].valType()), args[0].exprSpan(), "")
		}
		return &tCall{name: e.name, args: args, typ: TypeInt, span: e.span}, nil

	case "CONTAINS", "STARTS_WITH", "ENDS_WITH":
		if err := expectArity(2, 2); err != nil {
			return nil, err
		}
		for i, a := range args {
			if a.valType() != TypeString && a.valType() != TypeNull {
				return nil, singleDiagError(DiagType, "ERR_TYPE_MISMATCH", fmt.Sprintf("%s argument %d expects string, got %s", e.name, i+1, a.valType()), a.exprSpan(), "")
			}
		}
		return &tCall{name: e.name, args: args, typ: TypeBool, span: e.span}, nil

	case "COALESCE":
		if err := expectArity(2, 16); err != nil {
			return nil, err
		}
		unified := TypeNull
		for _, a := range args {
			next, ok := commonComparableType(unified, a.valType())
			if !ok {
				return nil, singleDiagError(DiagType, "ERR_TYPE_MISMATCH", fmt.Sprintf("COALESCE arguments must have compatible types (got %s and %s)", unified, a.valType()), a.exprSpan(), "")
			}
			unified = next
		}
		return &tCall{name: e.name, args: args, typ: unified, span: e.span}, nil
	}

	return nil, singleDiagError(DiagSchema, "ERR_UNKNOWN_FUNCTION", fmt.Sprintf("unknown function %q", e.name), e.nameSpan, "")
}

func isAggregateFunction(name string) bool {
	switch name {
	case "COUNT", "MIN", "MAX", "SUM", "AVG", "MIN_BY", "MAX_BY":
		return true
	default:
		return false
	}
}

func (tc *typeChecker) checkAggregateCall(e *callExpr) (typedExpr, error) {
	switch tc.ctx {
	case ctxWhere:
		return nil, singleDiagError(DiagSemantic, "ERR_AGGREGATE_IN_WHERE", "aggregate functions cannot be used in filter predicates", e.span, "")
	case ctxUpdate, ctxCreate:
		return nil, singleDiagError(DiagSemantic, "ERR_AGGREGATE_IN_MUTATION", "aggregate functions cannot be used in mutations", e.span, "")
	}
	tc.hasAggregate = true
	typ := TypeUnknown
	switch e.name {
	case "COUNT":
		typ = TypeInt
	case "AVG":
		typ = TypeFloat
	default:
		if len(e.args) > 0 {
			arg, err := tc.checkExpr(e.args[0])
			if err != nil {
				return nil, err
			}
			typ = arg.valType()
			if e.name == "SUM" && typ != TypeInt && typ != TypeFloat || (e.name == "MIN" || e.name == "MAX") && len(e.args) > 1 {
				typ = TypeUnknown
			}
		}
	}
	return &tCall{name: e.name, typ: typ, span: e.span}, nil
}

func (tc *typeChecker) checkWindow(e *windowExpr) (typedExpr, error) {
	switch tc.ctx {
	case ctxWhere:
		return nil, singleDiagError(DiagSemantic, "ERR_WINDOW_IN_WHERE", "window functions cannot be used in filter predicates", e.span, "")
	case ctxUpdate, ctxCreate:
		return nil, singleDiagError(DiagSemantic, "ERR_WINDOW_IN_MUTATION", "window functions cannot be used in mutations", e.span, "")
	}
	tc.hasWindow = true
	typ := TypeUnknown
	switch e.fn.name {
	case "ROW_NUMBER", "DENSE_RANK", "RANK", "NTILE", "COUNT":
		typ = TypeInt
	case "CUME_DIST", "PERCENT_RANK", "AVG", "TOTAL":
		typ = TypeFloat
	}
	return &tCall{name: e.fn.name, typ: typ, span: e.span}, nil
}

func durationUnitForFunc(name string) time.Duration {
	switch name {
	case "WEEKS":
		return 7 * 24 * time.Hour
	case "DAYS":
		return 24 * time.Hour
	case "HOURS":
		return time.Hour
	case "MINUTES":
		return time.Minute
	case "SECONDS":
		return time.Second
	default:
		return 0
	}
}

func parseUnitName(s string) (time.Duration, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "second", "seconds", "s":
		return time.Second, true
	case "minute", "minutes", "m":
		return time.Minute, true
	case "hour", "hours", "h":
		return time.Hour, true
	case "day", "days", "d":
		return 24 * time.Hour, true
	case "week", "weeks", "w":
		return 7 * 24 * time.Hour, true
	default:
		return 0, false
	}
}

func scaleDuration(n int64, unit time.Duration, span Span) (time.Duration, error) {
	u := int64(unit)
	if u == 0 {
		return 0, singleDiagError(DiagRuntime, "ERR_INVALID_TIME_UNIT", "zero time unit", span, "")
	}
	if n > 0 && n > math.MaxInt64/u {
		return 0, singleDiagError(DiagRuntime, "ERR_DURATION_OVERFLOW", "duration overflows int64 nanoseconds", span, "")
	}
	if n < 0 && n < math.MinInt64/u {
		return 0, singleDiagError(DiagRuntime, "ERR_DURATION_OVERFLOW", "duration overflows int64 nanoseconds", span, "")
	}
	return time.Duration(n * u), nil
}

func parseTimestampString(s string, span Span) (time.Time, error) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return time.Time{}, singleDiagError(DiagType, "ERR_INVALID_TIMESTAMP", "empty timestamp literal", span, "expected RFC3339 (e.g. '2026-12-20T10:30:00Z') or 'YYYY-MM-DD'")
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, trimmed); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, singleDiagError(
		DiagType,
		"ERR_INVALID_TIMESTAMP",
		"invalid timestamp",
		span,
		"expected RFC3339 ('2026-12-20T10:30:00Z'), 'YYYY-MM-DD HH:MM:SS', or 'YYYY-MM-DD'",
	)
}

func truncateUTCDate(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
}

// parseDurationString parses compact relative durations such as "7d", "12h",
// "1w2d", "30m", "-45s", or "1d12h30m".
func parseDurationString(s string, span Span) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, singleDiagError(DiagType, "ERR_INVALID_DURATION", "empty duration literal", span, "examples: '7d', '12h', '1w2d', '30m'")
	}
	neg := false
	if s[0] == '-' {
		neg = true
		s = s[1:]
	} else if s[0] == '+' {
		s = s[1:]
	}
	if s == "" {
		return 0, singleDiagError(DiagType, "ERR_INVALID_DURATION", "invalid duration", span, "examples: '7d', '12h', '1w2d', '30m'")
	}

	var total int64
	i := 0
	for i < len(s) {
		numStart := i
		for i < len(s) && isDigit(s[i]) {
			i++
		}
		if i == numStart || i >= len(s) {
			return 0, singleDiagError(DiagType, "ERR_INVALID_DURATION", "invalid duration", span, "use integer segments with units w, d, h, m, s (e.g. '7d', '12h30m')")
		}
		v, err := strconv.ParseInt(s[numStart:i], 10, 64)
		if err != nil {
			return 0, singleDiagError(DiagRuntime, "ERR_DURATION_OVERFLOW", "duration overflows int64", span, "")
		}
		var unit time.Duration
		switch s[i] {
		case 'w', 'W':
			unit = 7 * 24 * time.Hour
		case 'd', 'D':
			unit = 24 * time.Hour
		case 'h', 'H':
			unit = time.Hour
		case 'm', 'M':
			unit = time.Minute
		case 's', 'S':
			unit = time.Second
		default:
			return 0, singleDiagError(DiagType, "ERR_INVALID_DURATION", "unsupported duration unit", span, "supported units are w, d, h, m, s")
		}
		i++
		part, err := scaleDuration(v, unit, span)
		if err != nil {
			return 0, err
		}
		if total > math.MaxInt64-int64(part) {
			return 0, singleDiagError(DiagRuntime, "ERR_DURATION_OVERFLOW", "duration overflows int64", span, "")
		}
		total += int64(part)
	}

	if neg {
		return time.Duration(-total), nil
	}
	return time.Duration(total), nil
}

func parseEscapeRune(s string, span Span) (rune, error) {
	if utf8.RuneCountInString(s) != 1 {
		return 0, singleDiagError(DiagSemantic, "ERR_INVALID_ESCAPE", "LIKE ESCAPE must be exactly one character", span, "")
	}
	r, _ := utf8.DecodeRuneInString(s)
	return r, nil
}

func compileLikePattern(pattern string, barePattern bool, hasEsc bool, esc rune, caseInsensitive bool, limits Limits, span Span) (*compiledLikePattern, error) {
	if barePattern {
		return compileLike(pattern, true, '\\', caseInsensitive, limits, span)
	}
	if hasEsc {
		return compileLike(pattern, true, esc, caseInsensitive, limits, span)
	}
	return compileLike(pattern, false, 0, caseInsensitive, limits, span)
}

func compileLike(pattern string, hasEsc bool, esc rune, caseInsensitive bool, limits Limits, span Span) (*compiledLikePattern, error) {
	if len(pattern) > limits.MaxLikePatternLen {
		return nil, singleDiagError(
			DiagLimit,
			"ERR_LIKE_PATTERN_TOO_LONG",
			fmt.Sprintf("LIKE pattern length %d exceeds limit of %d bytes", len(pattern), limits.MaxLikePatternLen),
			span,
			"",
		)
	}
	// ESCAPE is syntax, not a matched character. Fold only literal tokens.
	literal := func(r rune) likeTok {
		if caseInsensitive {
			r = unicode.ToLower(r)
		}
		return likeTok{ch: r}
	}
	tokens := make([]likeTok, 0, len(pattern))
	wildcards := 0
	runes := []rune(pattern)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if hasEsc && r == esc {
			if i+1 >= len(runes) {
				return nil, singleDiagError(DiagSyntax, "ERR_TRAILING_ESCAPE", "LIKE pattern ends with a dangling escape character", span, "")
			}
			i++
			tokens = append(tokens, literal(runes[i]))
			continue
		}
		switch r {
		case '%':
			wildcards++
			if wildcards > limits.MaxLikeWildcards {
				return nil, singleDiagError(
					DiagLimit,
					"ERR_TOO_MANY_WILDCARDS",
					fmt.Sprintf("LIKE pattern exceeds maximum of %d wildcards", limits.MaxLikeWildcards),
					span,
					"",
				)
			}
			// Collapse consecutive % wildcards to keep matching linear/bounded.
			if len(tokens) == 0 || !tokens[len(tokens)-1].anyMany {
				tokens = append(tokens, likeTok{anyMany: true})
			}
		case '_':
			wildcards++
			if wildcards > limits.MaxLikeWildcards {
				return nil, singleDiagError(
					DiagLimit,
					"ERR_TOO_MANY_WILDCARDS",
					fmt.Sprintf("LIKE pattern exceeds maximum of %d wildcards", limits.MaxLikeWildcards),
					span,
					"",
				)
			}
			tokens = append(tokens, likeTok{anyOne: true})
		default:
			tokens = append(tokens, literal(r))
		}
	}
	return &compiledLikePattern{tokens: tokens, caseInsensitive: caseInsensitive}, nil
}
