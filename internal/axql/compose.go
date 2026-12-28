package axql

import (
	"fmt"
	"strings"
)

// PredicateGroup represents an OR-disjunction of one or more AXQL boolean
// expressions. Multiple PredicateGroups are combined with AND.
type PredicateGroup struct {
	Label      string
	Predicates []string
}

// OrderExpr specifies one ORDER BY expression for ComposeSelect.
type OrderExpr struct {
	Expr       string
	Desc       bool
	NullsFirst bool
}

// SelectComposition describes a read-only single-entity SELECT query built
// from validated and parenthesized expression fragments.
type SelectComposition struct {
	Entity      string
	Select      []string
	GroupExprs  []string
	WhereGroups []PredicateGroup
	OrderBy     []OrderExpr
	Limit       int
	Offset      int
}

type composeBudget struct {
	bytes  int
	tokens int
	nodes  int
}

func (b *composeBudget) addBytes(n, maxBytes int) error {
	b.bytes += n
	if b.bytes > maxBytes {
		return singleDiagError(
			DiagLimit,
			"ERR_QUERY_TOO_LARGE",
			fmt.Sprintf("composed query exceeds maximum size of %d bytes", maxBytes),
			Span{},
			"reduce the number or size of active preset expressions",
		)
	}
	return nil
}

func (b *composeBudget) addTokens(n, maxTokens int) error {
	b.tokens += n
	if b.tokens > maxTokens {
		return singleDiagError(
			DiagLimit,
			"ERR_TOO_MANY_TOKENS",
			fmt.Sprintf("composed query exceeds maximum of %d tokens", maxTokens),
			Span{},
			"reduce the number or complexity of active preset expressions",
		)
	}
	return nil
}

func (b *composeBudget) addNode(maxNodes int) error {
	b.nodes++
	if b.nodes > maxNodes {
		return singleDiagError(
			DiagLimit,
			"ERR_MAX_EXPR_NODES",
			fmt.Sprintf("composed expression complexity exceeds maximum of %d nodes", maxNodes),
			Span{},
			"simplify the active preset predicates or group expressions",
		)
	}
	return nil
}

// ParseReadOnlySelect validates a single read-only SQLite SELECT
// statement. Mutations (UPDATE, CREATE), stacked statements, trailing tokens,
// and NUL bytes are rejected explicitly.
func ParseReadOnlySelect(input string, opts ParseOptions) (*Query, error) {
	if strings.ContainsRune(input, '\x00') {
		return nil, singleDiagError(DiagSyntax, "ERR_INVALID_CHAR", "query contains NUL byte", Span{}, "")
	}
	q, err := ParseWithOptions(input, opts)
	if err != nil {
		return nil, err
	}
	if q.Kind() != StmtSelect || q.TargetHost() != "" {
		return nil, singleDiagError(
			DiagSemantic,
			"ERR_READ_ONLY_SELECT_REQUIRED",
			fmt.Sprintf("only read-only SELECT statements are allowed, got %s", strings.ToUpper(string(q.Kind()))),
			Span{Start: 0, End: len(input)},
			"use a single read-only SELECT statement",
		)
	}
	return q, nil
}

// ValidatePredicate parses and strictly type-checks a standalone AXQL boolean
// WHERE predicate against entity using the canonical parser and typechecker.
func ValidatePredicate(entity, expr string, opts ParseOptions) error {
	limits := resolveLimits(opts.Limits)
	es, err := lookupEntityWithOptions(identNode{name: entity}, opts.AllowLocalPanes)
	if err != nil {
		return err
	}
	var budget composeBudget
	node, err := parseStandaloneExpr(expr, limits, &budget)
	if err != nil {
		return err
	}
	return validateTypedPredicate(es, node, limits)
}

// ValidateGroupExpr parses and strictly type-checks a standalone scalar per-row
// grouping projection expression against entity. Aggregates, window functions,
// duration values, and statement fragments are rejected explicitly.
func ValidateGroupExpr(entity, expr string, opts ParseOptions) (ValueType, error) {
	limits := resolveLimits(opts.Limits)
	es, err := lookupEntityWithOptions(identNode{name: entity}, opts.AllowLocalPanes)
	if err != nil {
		return TypeUnknown, err
	}
	var budget composeBudget
	node, err := parseStandaloneExpr(expr, limits, &budget)
	if err != nil {
		return TypeUnknown, err
	}
	return validateTypedGroupExpr(es, node, limits)
}

// ComposeSelect compiles a single read-only SELECT Query by composing parsed
// predicate groups (AND across groups, OR within each group) and ordered
// per-row group projections at the AST level. Detail rows are never collapsed
// by GROUP BY.
func ComposeSelect(spec SelectComposition, opts ParseOptions) (*Query, error) {
	limits := resolveLimits(opts.Limits)
	es, err := lookupEntityWithOptions(identNode{name: spec.Entity}, opts.AllowLocalPanes)
	if err != nil {
		return nil, err
	}
	if spec.Limit < 0 {
		return nil, singleDiagError(DiagSemantic, "ERR_INVALID_LIMIT", "LIMIT must be non-negative", Span{}, "")
	}
	if spec.Limit > limits.MaxLimit {
		return nil, singleDiagError(DiagLimit, "ERR_MAX_LIMIT", fmt.Sprintf("LIMIT %d exceeds maximum of %d", spec.Limit, limits.MaxLimit), Span{}, "")
	}
	if spec.Offset < 0 {
		return nil, singleDiagError(DiagSemantic, "ERR_INVALID_OFFSET", "OFFSET must be non-negative", Span{}, "")
	}
	if spec.Offset > limits.MaxOffset {
		return nil, singleDiagError(DiagLimit, "ERR_MAX_OFFSET", fmt.Sprintf("OFFSET %d exceeds maximum of %d", spec.Offset, limits.MaxOffset), Span{}, "")
	}
	if len(spec.OrderBy) > limits.MaxOrderBy {
		return nil, singleDiagError(DiagLimit, "ERR_TOO_MANY_ORDER_BY", fmt.Sprintf("ORDER BY exceeds maximum of %d items", limits.MaxOrderBy), Span{}, "")
	}

	var budget composeBudget

	whereNode, err := composePredicateGroups(es, spec.WhereGroups, limits, &budget)
	if err != nil {
		return nil, err
	}

	items := make([]selectItem, 0, max(1, len(spec.Select))+len(spec.GroupExprs))
	if len(spec.Select) == 0 {
		keyField := es.spec.PrimaryKey[0]
		items = append(items, selectItem{
			expr: &colRefExpr{name: keyField},
		})
	} else {
		for _, raw := range spec.Select {
			node, err := parseStandaloneExpr(raw, limits, &budget)
			if err != nil {
				return nil, err
			}
			if _, err := validateTypedGroupExpr(es, node, limits); err != nil {
				return nil, err
			}
			items = append(items, selectItem{expr: node})
		}
	}

	for i, raw := range spec.GroupExprs {
		node, err := parseStandaloneExpr(raw, limits, &budget)
		if err != nil {
			return nil, err
		}
		if _, err := validateTypedGroupExpr(es, node, limits); err != nil {
			return nil, err
		}
		items = append(items, selectItem{
			expr:  node,
			alias: "__ax_group_" + itoa(i),
		})
	}
	if len(items) > limits.MaxColumns {
		return nil, singleDiagError(
			DiagLimit,
			"ERR_TOO_MANY_COLUMNS",
			fmt.Sprintf("SELECT projection exceeds maximum of %d columns", limits.MaxColumns),
			Span{},
			"reduce projected columns or group dimensions",
		)
	}

	var orderItems []orderItem
	for _, ord := range spec.OrderBy {
		node, err := parseStandaloneExpr(ord.Expr, limits, &budget)
		if err != nil {
			return nil, err
		}
		if _, err := validateTypedScalarExpr(es, node, limits, true, "ORDER BY"); err != nil {
			return nil, err
		}
		orderItems = append(orderItems, orderItem{
			expr:       node,
			desc:       ord.Desc,
			nullsFirst: ord.NullsFirst,
		})
	}

	var projections []string
	for _, item := range items {
		sql := printExpr(item.expr)
		if item.alias != "" {
			sql += " AS " + quoteID(item.alias)
		}
		projections = append(projections, sql)
	}
	sql := "SELECT " + strings.Join(projections, ",") + " FROM " + quoteID(es.spec.Name) + selectionSQL(whereNode, orderItems, spec.Limit > 0, spec.Limit)
	if spec.Offset > 0 {
		sql += " OFFSET " + itoa(spec.Offset)
	}
	q, err := ParseReadOnlySelect(sql, opts)
	if err != nil {
		return nil, err
	}
	q.source = composeSummary(es, spec)
	return q, nil
}

// RefineSelect adds validated, fully parenthesized predicates and dimensions
// to a direct AX source. SQLite validates the complete statement again.
func RefineSelect(baseQuery string, extraWhere []PredicateGroup, extraGroupExprs []string, opts ParseOptions) (*Query, int, error) {
	base, err := ParseReadOnlySelect(baseQuery, opts)
	if err != nil {
		return nil, 0, err
	}
	count := len(base.plan.columns)
	if len(extraWhere) == 0 && len(extraGroupExprs) == 0 {
		return base, count, nil
	}
	if base.Aggregated() && len(extraGroupExprs) > 0 {
		return nil, 0, singleDiagError(DiagSemantic, "ERR_GROUP_ON_AGGREGATE", "cannot apply per-row groups to aggregates", Span{}, "")
	}
	if len(base.plan.tableSources) == 0 {
		return nil, 0, singleDiagError(DiagSemantic, "ERR_UNKNOWN_ENTITY", "refinement requires a direct AX source", Span{}, "")
	}
	src := base.plan.tableSources[0]
	limits := resolveLimits(opts.Limits)
	ts, err := lex(baseQuery, limits, false)
	if err != nil {
		return nil, 0, err
	}
	ts = ts[:len(ts)-1]
	if ts[len(ts)-1].kind == tokSemi {
		ts = ts[:len(ts)-1]
	}
	b := boundaries(ts)
	budget := composeBudget{bytes: len(baseQuery), tokens: len(ts)}
	where, err := composePredicateGroups(src.entity, extraWhere, limits, &budget)
	if err != nil {
		return nil, 0, err
	}
	rewrite := func(node exprNode) string {
		rewriteBaseColQualifiers(node, src.entity.spec.Name, src.alias, true)
		return printExpr(node)
	}
	sql := joined(ts[:b.from])
	for i, raw := range extraGroupExprs {
		node, err := parseStandaloneExpr(raw, limits, &budget)
		if err != nil {
			return nil, 0, err
		}
		if _, err = validateTypedGroupExpr(src.entity, node, limits); err != nil {
			return nil, 0, err
		}
		sql += "," + rewrite(node) + " AS " + quoteID("__ax_group_"+itoa(i))
	}
	after := b.afterWhere()
	sql += " " + joined(ts[b.from:min(b.where, after)])
	var predicates []string
	if b.where < len(ts) {
		predicates = append(predicates, "("+joined(ts[b.where+1:after])+")")
	}
	if where != nil {
		predicates = append(predicates, "("+rewrite(where)+")")
	}
	if len(predicates) > 0 {
		sql += " WHERE " + strings.Join(predicates, " AND ")
	}
	sql += " " + joined(ts[after:])
	q, err := ParseReadOnlySelect(sql, opts)
	if err != nil {
		return nil, 0, err
	}
	q.source = baseQuery
	return q, count, nil
}

func composePredicateGroups(es *entitySchema, groups []PredicateGroup, limits Limits, budget *composeBudget) (exprNode, error) {
	if len(groups) == 0 {
		return nil, nil
	}
	andParts := make([]exprNode, 0, len(groups))
	for _, g := range groups {
		if len(g.Predicates) == 0 {
			continue
		}
		orParts := make([]exprNode, 0, len(g.Predicates))
		for _, raw := range g.Predicates {
			node, err := parseStandaloneExpr(raw, limits, budget)
			if err != nil {
				return nil, annotatePredicateGroupError(err, g.Label)
			}
			if err := validateTypedPredicate(es, node, limits); err != nil {
				return nil, annotatePredicateGroupError(err, g.Label)
			}
			orParts = append(orParts, node)
		}
		orNode, err := foldBalancedBinary(opOr, orParts, budget, limits)
		if err != nil {
			return nil, annotatePredicateGroupError(err, g.Label)
		}
		andParts = append(andParts, orNode)
	}
	if len(andParts) == 0 {
		return nil, nil
	}
	root, err := foldBalancedBinary(opAnd, andParts, budget, limits)
	if err != nil {
		return nil, err
	}
	if exprASTDepth(root) > limits.MaxASTDepth {
		return nil, singleDiagError(
			DiagLimit,
			"ERR_MAX_DEPTH",
			fmt.Sprintf("composed expression nesting exceeds maximum depth of %d", limits.MaxASTDepth),
			Span{},
			"reduce active filter presets",
		)
	}
	return root, nil
}

func annotatePredicateGroupError(err error, label string) error {
	if err == nil || label == "" {
		return err
	}
	aerr, ok := AsError(err)
	if !ok || len(aerr.Diagnostics) == 0 {
		return err
	}
	diags := make([]Diagnostic, len(aerr.Diagnostics))
	copy(diags, aerr.Diagnostics)
	diags[0].Message = label + ": " + diags[0].Message
	return &Error{Diagnostics: diags, cause: aerr.cause}
}

func parseStandaloneExpr(raw string, limits Limits, budget *composeBudget) (exprNode, error) {
	if strings.ContainsRune(raw, '\x00') {
		return nil, singleDiagError(DiagSyntax, "ERR_INVALID_CHAR", "expression contains NUL byte", Span{}, "")
	}
	if err := budget.addBytes(len(raw), limits.MaxQueryBytes); err != nil {
		return nil, err
	}
	tokens, err := lex(raw, limits, false)
	if err != nil {
		return nil, err
	}
	if err := budget.addTokens(max(0, len(tokens)-1), limits.MaxTokens); err != nil {
		return nil, err
	}
	p := &parser{
		tokens: tokens,
		limits: limits,
		nodes:  budget.nodes,
	}
	if p.cur().kind == tokEOF {
		return nil, singleDiagError(
			DiagSyntax,
			"ERR_EMPTY_EXPR",
			"expression must not be empty",
			Span{Start: 0, End: len(raw)},
			"provide a single AXQL expression",
		)
	}
	expr, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	budget.nodes = p.nodes
	if p.cur().kind != tokEOF {
		tok := p.cur()
		return nil, singleDiagError(
			DiagSyntax,
			"ERR_TRAILING_TOKENS",
			fmt.Sprintf("unexpected trailing %s %q", tok.kind.describe(), tok.raw),
			tok.span,
			"only a single AXQL expression is allowed",
		)
	}
	if exprASTDepth(expr) > limits.MaxASTDepth {
		return nil, singleDiagError(
			DiagLimit,
			"ERR_MAX_DEPTH",
			fmt.Sprintf("expression nesting exceeds maximum depth of %d", limits.MaxASTDepth),
			expr.exprSpan(),
			"reduce nested parentheses or chained expressions",
		)
	}
	return expr, nil
}

func validateTypedPredicate(es *entitySchema, expr exprNode, limits Limits) error {
	tc := newTypeChecker(es, nil, limits)
	tc.ctx = ctxWhere
	te, err := tc.checkExpr(expr)
	if err != nil {
		return err
	}
	if te.valType() != TypeBool && te.valType() != TypeNull {
		return singleDiagError(
			DiagType,
			"ERR_WHERE_NOT_BOOL",
			fmt.Sprintf("filter predicate must evaluate to bool, got %s", te.valType()),
			expr.exprSpan(),
			"",
		)
	}
	return nil
}

func validateTypedGroupExpr(es *entitySchema, expr exprNode, limits Limits) (ValueType, error) {
	return validateTypedScalarExpr(es, expr, limits, false, "group key")
}

func validateTypedScalarExpr(es *entitySchema, expr exprNode, limits Limits, allowDuration bool, role string) (ValueType, error) {
	tc := newTypeChecker(es, nil, limits)
	tc.ctx = ctxSelect
	te, err := tc.checkExpr(expr)
	if err != nil {
		return TypeUnknown, err
	}
	if tc.hasAggregate {
		return TypeUnknown, singleDiagError(
			DiagSemantic,
			"ERR_AGGREGATE_IN_GROUP_KEY",
			role+" expressions cannot use aggregate functions",
			expr.exprSpan(),
			"use scalar fields or expressions that preserve detail rows",
		)
	}
	if tc.hasWindow {
		return TypeUnknown, singleDiagError(
			DiagSemantic,
			"ERR_WINDOW_IN_GROUP_KEY",
			role+" expressions cannot use window functions",
			expr.exprSpan(),
			"use scalar fields or expressions that preserve detail rows",
		)
	}
	if !allowDuration && te.valType() == TypeDuration {
		return TypeUnknown, singleDiagError(
			DiagType,
			"ERR_UNPROJECTABLE_TYPE",
			"duration expressions cannot be used as group keys",
			expr.exprSpan(),
			"",
		)
	}
	return te.valType(), nil
}

func foldBalancedBinary(op binaryOp, exprs []exprNode, budget *composeBudget, limits Limits) (exprNode, error) {
	switch len(exprs) {
	case 0:
		return nil, nil
	case 1:
		return exprs[0], nil
	}
	mid := len(exprs) / 2
	left, err := foldBalancedBinary(op, exprs[:mid], budget, limits)
	if err != nil {
		return nil, err
	}
	right, err := foldBalancedBinary(op, exprs[mid:], budget, limits)
	if err != nil {
		return nil, err
	}
	if err := budget.addNode(limits.MaxExprNodes); err != nil {
		return nil, err
	}
	return &binaryExpr{op: op, left: left, right: right}, nil
}

func rewriteBaseColQualifiers(node exprNode, baseEntity, baseAlias string, qualifyBare bool) {
	if node == nil || baseAlias == "" {
		return
	}
	switch e := node.(type) {
	case *colRefExpr:
		if e.qualifier == "" {
			if qualifyBare {
				e.qualifier = baseAlias
			}
		} else if canonicalIdent(e.qualifier) == baseEntity {
			e.qualifier = baseAlias
		}
	case *unaryExpr:
		rewriteBaseColQualifiers(e.arg, baseEntity, baseAlias, qualifyBare)
	case *binaryExpr:
		rewriteBaseColQualifiers(e.left, baseEntity, baseAlias, qualifyBare)
		rewriteBaseColQualifiers(e.right, baseEntity, baseAlias, qualifyBare)
	case *isExpr:
		rewriteBaseColQualifiers(e.arg, baseEntity, baseAlias, qualifyBare)
	case *likeExpr:
		rewriteBaseColQualifiers(e.arg, baseEntity, baseAlias, qualifyBare)
		rewriteBaseColQualifiers(e.pattern, baseEntity, baseAlias, qualifyBare)
		rewriteBaseColQualifiers(e.escape, baseEntity, baseAlias, qualifyBare)
	case *inExpr:
		rewriteBaseColQualifiers(e.arg, baseEntity, baseAlias, qualifyBare)
		for _, item := range e.items {
			rewriteBaseColQualifiers(item, baseEntity, baseAlias, qualifyBare)
		}
	case *betweenExpr:
		rewriteBaseColQualifiers(e.arg, baseEntity, baseAlias, qualifyBare)
		rewriteBaseColQualifiers(e.low, baseEntity, baseAlias, qualifyBare)
		rewriteBaseColQualifiers(e.high, baseEntity, baseAlias, qualifyBare)
	case *callExpr:
		for _, arg := range e.args {
			rewriteBaseColQualifiers(arg, baseEntity, baseAlias, qualifyBare)
		}
	case *windowExpr:
		if e.fn != nil {
			rewriteBaseColQualifiers(e.fn, baseEntity, baseAlias, qualifyBare)
		}
		for _, p := range e.partitionBy {
			rewriteBaseColQualifiers(p, baseEntity, baseAlias, qualifyBare)
		}
		for _, o := range e.orderBy {
			rewriteBaseColQualifiers(o.expr, baseEntity, baseAlias, qualifyBare)
		}
	}
}

func exprASTDepth(node exprNode) int {
	if node == nil {
		return 0
	}
	switch e := node.(type) {
	case *literalExpr, *colRefExpr:
		return 1
	case *unaryExpr:
		return 1 + exprASTDepth(e.arg)
	case *binaryExpr:
		return 1 + max(exprASTDepth(e.left), exprASTDepth(e.right))
	case *isExpr:
		return 1 + exprASTDepth(e.arg)
	case *likeExpr:
		return 1 + max(exprASTDepth(e.arg), max(exprASTDepth(e.pattern), exprASTDepth(e.escape)))
	case *inExpr:
		best := exprASTDepth(e.arg)
		for _, item := range e.items {
			best = max(best, exprASTDepth(item))
		}
		return 1 + best
	case *betweenExpr:
		return 1 + max(exprASTDepth(e.arg), max(exprASTDepth(e.low), exprASTDepth(e.high)))
	case *callExpr:
		best := 0
		for _, arg := range e.args {
			best = max(best, exprASTDepth(arg))
		}
		return 1 + best
	case *windowExpr:
		best := exprASTDepth(e.fn)
		for _, p := range e.partitionBy {
			best = max(best, exprASTDepth(p))
		}
		for _, o := range e.orderBy {
			best = max(best, exprASTDepth(o.expr))
		}
		return 1 + best
	default:
		return 1
	}
}

func countExprNodes(node exprNode) int {
	if node == nil {
		return 0
	}
	switch e := node.(type) {
	case *literalExpr, *colRefExpr:
		return 1
	case *unaryExpr:
		return 1 + countExprNodes(e.arg)
	case *binaryExpr:
		return 1 + countExprNodes(e.left) + countExprNodes(e.right)
	case *isExpr:
		return 1 + countExprNodes(e.arg)
	case *likeExpr:
		return 1 + countExprNodes(e.arg) + countExprNodes(e.pattern) + countExprNodes(e.escape)
	case *inExpr:
		n := 1 + countExprNodes(e.arg)
		for _, item := range e.items {
			n += countExprNodes(item)
		}
		return n
	case *betweenExpr:
		return 1 + countExprNodes(e.arg) + countExprNodes(e.low) + countExprNodes(e.high)
	case *callExpr:
		n := 1
		for _, arg := range e.args {
			n += countExprNodes(arg)
		}
		return n
	case *windowExpr:
		n := 1 + countExprNodes(e.fn)
		for _, p := range e.partitionBy {
			n += countExprNodes(p)
		}
		for _, o := range e.orderBy {
			n += countExprNodes(o.expr)
		}
		return n
	default:
		return 1
	}
}

func composeSummary(es *entitySchema, spec SelectComposition) string {
	var b strings.Builder
	b.WriteString("SELECT ")
	if len(spec.Select) > 0 {
		b.WriteString(strings.Join(spec.Select, ", "))
	} else {
		b.WriteString(es.spec.PrimaryKey[0])
	}
	for i, g := range spec.GroupExprs {
		b.WriteString(", ")
		b.WriteString(g)
		b.WriteString(" AS __ax_group_")
		b.WriteString(itoa(i))
	}
	b.WriteString(" FROM ")
	b.WriteString(es.spec.Name)
	if len(spec.WhereGroups) > 0 {
		var parts []string
		for _, g := range spec.WhereGroups {
			if len(g.Predicates) == 0 {
				continue
			}
			if len(g.Predicates) == 1 {
				parts = append(parts, "("+g.Predicates[0]+")")
			} else {
				sub := make([]string, len(g.Predicates))
				for i, p := range g.Predicates {
					sub[i] = "(" + p + ")"
				}
				parts = append(parts, "("+strings.Join(sub, " OR ")+")")
			}
		}
		if len(parts) > 0 {
			b.WriteString(" WHERE ")
			b.WriteString(strings.Join(parts, " AND "))
		}
	}
	return b.String()
}
