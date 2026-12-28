package axql

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

type parser struct {
	tokens []token
	pos    int
	limits Limits
	depth  int
	nodes  int
}

func parseCommand(tokens []token, limits Limits) (stmtNode, error) {
	var err error
	p := &parser{
		tokens: tokens,
		limits: limits,
	}

	var stmt stmtNode
	switch p.cur().kind {
	case tokUpdate:
		stmt, err = p.parseUpdate()
	case tokDelete:
		stmt, err = p.parseDelete()
	case tokCreate:
		stmt, err = p.parseCreate()
	default:
		tok := p.cur()
		return nil, singleDiagError(
			DiagSyntax,
			"ERR_EXPECTED_STATEMENT",
			fmt.Sprintf("unexpected %s %q; expected SELECT, UPDATE, DELETE, or CREATE", tok.kind.describe(), tok.raw),
			tok.span,
			"AXQL supports SELECT, UPDATE, DELETE, and CREATE LOCATION statements",
		)
	}
	if err != nil {
		return nil, err
	}

	// Optional single trailing semicolon.
	if p.cur().kind == tokSemi {
		p.advance()
	}
	if p.cur().kind != tokEOF {
		tok := p.cur()
		return nil, singleDiagError(
			DiagSyntax,
			"ERR_TRAILING_TOKENS",
			fmt.Sprintf("unexpected trailing %s %q", tok.kind.describe(), tok.raw),
			tok.span,
			"only a single AXQL statement is allowed",
		)
	}
	return stmt, nil
}

func (p *parser) cur() token {
	if p.pos >= len(p.tokens) {
		return p.tokens[len(p.tokens)-1]
	}
	return p.tokens[p.pos]
}

func (p *parser) peek(offset int) token {
	idx := p.pos + offset
	if idx < 0 || idx >= len(p.tokens) {
		return p.tokens[len(p.tokens)-1]
	}
	return p.tokens[idx]
}

func (p *parser) advance() token {
	tok := p.cur()
	if p.pos < len(p.tokens)-1 {
		p.pos++
	}
	return tok
}

func (p *parser) expect(kind tokenKind) (token, error) {
	tok := p.cur()
	if tok.kind != kind {
		return token{}, singleDiagError(
			DiagSyntax,
			"ERR_UNEXPECTED_TOKEN",
			fmt.Sprintf("expected %s, got %s", kind.describe(), tok.kind.describe()),
			tok.span,
			"",
		)
	}
	p.advance()
	return tok, nil
}

func (p *parser) expectIdent(what string) (identNode, error) {
	tok := p.cur()
	if tok.kind != tokIdent && tok.kind != tokQuotedIdent {
		return identNode{}, singleDiagError(
			DiagSyntax,
			"ERR_EXPECTED_IDENT",
			fmt.Sprintf("expected %s, got %s", what, tok.kind.describe()),
			tok.span,
			"",
		)
	}
	p.advance()
	return identNode{name: tok.lit, span: tok.span}, nil
}

func (p *parser) enterExpr(span Span) error {
	p.depth++
	if p.depth > p.limits.MaxASTDepth {
		return singleDiagError(
			DiagLimit,
			"ERR_MAX_DEPTH",
			fmt.Sprintf("expression nesting exceeds maximum depth of %d", p.limits.MaxASTDepth),
			span,
			"reduce nested parentheses or chained expressions",
		)
	}
	return nil
}

func (p *parser) leaveExpr() {
	p.depth--
}

func (p *parser) countNode(span Span) error {
	p.nodes++
	if p.nodes > p.limits.MaxExprNodes {
		return singleDiagError(
			DiagLimit,
			"ERR_MAX_EXPR_NODES",
			fmt.Sprintf("expression complexity exceeds maximum of %d nodes", p.limits.MaxExprNodes),
			span,
			"simplify the query predicate or projection list",
		)
	}
	return nil
}

func (p *parser) parseSelectItem() (selectItem, error) {
	if p.cur().kind == tokStar {
		tok := p.advance()
		return selectItem{star: true, span: tok.span}, nil
	}
	if (p.cur().kind == tokIdent || p.cur().kind == tokQuotedIdent) &&
		p.peek(1).kind == tokDot && p.peek(2).kind == tokStar {
		qual := p.advance()
		p.advance() // .
		star := p.advance()
		return selectItem{
			star:      true,
			qualifier: qual.lit,
			qualSpan:  qual.span,
			span:      Span{Start: qual.span.Start, End: star.span.End},
		}, nil
	}

	expr, err := p.parseExpr()
	if err != nil {
		return selectItem{}, err
	}
	item := selectItem{
		expr: expr,
		span: expr.exprSpan(),
	}
	if p.cur().kind == tokAs {
		p.advance()
		alias, err := p.expectIdent("column alias")
		if err != nil {
			return selectItem{}, err
		}
		item.alias = alias.name
		item.aliasSpan = alias.span
		item.span.End = alias.span.End
	} else if p.cur().kind == tokIdent || p.cur().kind == tokQuotedIdent {
		alias := p.advance()
		item.alias = alias.lit
		item.aliasSpan = alias.span
		item.span.End = alias.span.End
	}
	return item, nil
}

func isImplicitTableAliasStop(tok token) bool {
	if tok.kind != tokIdent {
		return false
	}
	switch strings.ToUpper(tok.lit) {
	case "ON", "GROUP", "RIGHT", "FULL", "CROSS", "NATURAL", "WINDOW", "UNION", "INTERSECT", "EXCEPT":
		return true
	default:
		return false
	}
}

func (p *parser) parseOptionalTableAlias() (*identNode, error) {
	if p.cur().kind == tokAs {
		p.advance()
		alias, err := p.expectIdent("table alias")
		if err != nil {
			return nil, err
		}
		return &alias, nil
	}
	if p.cur().kind == tokQuotedIdent || (p.cur().kind == tokIdent && !isImplicitTableAliasStop(p.cur())) {
		tok := p.advance()
		return &identNode{name: tok.lit, span: tok.span}, nil
	}
	return nil, nil
}

func (p *parser) parseOrderByClause() ([]orderItem, Span, error) {
	orderTok := p.advance() // ORDER
	if _, err := p.expect(tokBy); err != nil {
		return nil, Span{}, err
	}
	var orderBy []orderItem
	for {
		if len(orderBy) >= p.limits.MaxOrderBy {
			return nil, Span{}, singleDiagError(
				DiagLimit,
				"ERR_TOO_MANY_ORDER_BY",
				fmt.Sprintf("ORDER BY exceeds maximum of %d terms", p.limits.MaxOrderBy),
				p.cur().span,
				"",
			)
		}
		oi, err := p.parseOrderItem()
		if err != nil {
			return nil, Span{}, err
		}
		orderBy = append(orderBy, oi)
		if p.cur().kind != tokComma {
			break
		}
		p.advance()
	}
	return orderBy, Span{Start: orderTok.span.Start, End: orderBy[len(orderBy)-1].span.End}, nil
}

func (p *parser) parseOrderItem() (orderItem, error) {
	expr, err := p.parseExpr()
	if err != nil {
		return orderItem{}, err
	}
	oi := orderItem{
		expr: expr,
		span: expr.exprSpan(),
	}
	if p.cur().kind == tokIdent {
		if strings.EqualFold(p.cur().lit, "ASC") {
			tok := p.advance()
			oi.desc = false
			oi.span.End = tok.span.End
		} else if strings.EqualFold(p.cur().lit, "DESC") {
			tok := p.advance()
			oi.desc = true
			oi.span.End = tok.span.End
		}
	}
	if p.cur().kind == tokIdent && strings.EqualFold(p.cur().lit, "NULLS") {
		p.advance()
		tok := p.cur()
		if tok.kind == tokIdent && strings.EqualFold(tok.lit, "FIRST") {
			p.advance()
			oi.nullsFirst = true
			oi.span.End = tok.span.End
		} else if tok.kind == tokIdent && strings.EqualFold(tok.lit, "LAST") {
			p.advance()
			oi.nullsFirst = false
			oi.span.End = tok.span.End
		} else {
			return orderItem{}, singleDiagError(DiagSyntax, "ERR_EXPECTED_NULLS_DIR", "expected FIRST or LAST after NULLS", tok.span, "use NULLS FIRST or NULLS LAST")
		}
	}
	return oi, nil
}

func (p *parser) parseNonNegInt(clause string, maxVal int) (int, Span, error) {
	if p.cur().kind == tokMinus {
		minusSpan := p.cur().span
		p.advance()
		end := minusSpan.End
		if p.cur().kind == tokInt || p.cur().kind == tokFloat {
			end = p.cur().span.End
		}
		return 0, Span{}, singleDiagError(
			DiagSemantic,
			"ERR_NEGATIVE_"+clause,
			fmt.Sprintf("%s must be a non-negative integer", clause),
			Span{Start: minusSpan.Start, End: end},
			"",
		)
	}
	if p.cur().kind == tokFloat {
		tok := p.cur()
		return 0, Span{}, singleDiagError(
			DiagType,
			"ERR_INVALID_"+clause,
			fmt.Sprintf("%s requires a non-negative integer, got decimal literal %q", clause, tok.raw),
			tok.span,
			"use an integer literal without a fractional part",
		)
	}
	tok, err := p.expect(tokInt)
	if err != nil {
		return 0, Span{}, err
	}
	v, parseErr := strconv.ParseInt(tok.lit, 10, 64)
	if parseErr != nil || v < 0 {
		return 0, Span{}, singleDiagError(
			DiagLimit,
			"ERR_INVALID_"+clause,
			fmt.Sprintf("%s value %q is out of range", clause, tok.lit),
			tok.span,
			"",
		)
	}
	if v > int64(maxVal) {
		return 0, Span{}, singleDiagError(
			DiagLimit,
			"ERR_"+clause+"_EXCEEDED",
			fmt.Sprintf("%s %d exceeds maximum of %d", clause, v, maxVal),
			tok.span,
			"",
		)
	}
	return int(v), tok.span, nil
}

func (p *parser) parseDelete() (*deleteStmt, error) {
	start := p.advance().span.Start
	if _, err := p.expect(tokFrom); err != nil {
		return nil, err
	}
	entity, err := p.expectIdent("entity name")
	if err != nil {
		return nil, err
	}
	alias, err := p.parseOptionalTableAlias()
	if err != nil {
		return nil, err
	}
	if _, err := p.expect(tokWhere); err != nil {
		return nil, err
	}
	where, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	return &deleteStmt{entity, alias, where, Span{Start: start, End: where.exprSpan().End}}, nil
}

func (p *parser) parseUpdate() (*updateStmt, error) {
	startTok := p.advance() // UPDATE
	entity, err := p.expectIdent("entity name")
	if err != nil {
		return nil, err
	}
	alias, err := p.parseOptionalTableAlias()
	if err != nil {
		return nil, err
	}
	if _, err := p.expect(tokSet); err != nil {
		return nil, err
	}

	var assignments []setItem
	for {
		field, err := p.expectIdent("field name")
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(tokEq); err != nil {
			return nil, err
		}
		val, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		assignments = append(assignments, setItem{
			field: field,
			value: val,
			span:  Span{Start: field.span.Start, End: val.exprSpan().End},
		})
		if p.cur().kind != tokComma {
			break
		}
		p.advance()
	}

	var onHost exprNode
	var onSpan Span
	if p.cur().kind == tokIdent && strings.EqualFold(p.cur().lit, "ON") {
		onTok := p.advance()
		if p.cur().kind == tokEOF || p.cur().kind == tokSemi || p.cur().kind == tokWhere || p.cur().kind == tokOrder || p.cur().kind == tokLimit || p.cur().kind == tokOffset {
			return nil, singleDiagError(
				DiagSyntax,
				"ERR_EXPECTED_TARGET_HOST",
				"expected host name string literal after ON",
				p.cur().span,
				"example: UPDATE sessions SET group = 'x' ON 'box' WHERE ...",
			)
		}
		onHost, err = p.parseExpr()
		if err != nil {
			return nil, err
		}
		onSpan = Span{Start: onTok.span.Start, End: p.tokens[max(0, p.pos-1)].span.End}
	}

	var where exprNode
	if p.cur().kind == tokWhere {
		p.advance()
		where, err = p.parseExpr()
		if err != nil {
			return nil, err
		}
	}

	var orderBy []orderItem
	var orderSpan Span
	if p.cur().kind == tokOrder {
		orderBy, orderSpan, err = p.parseOrderByClause()
		if err != nil {
			return nil, err
		}
	}

	var (
		hasLimit  bool
		limit     int
		limitSpan Span
	)
	if p.cur().kind == tokLimit {
		kw := p.advance()
		val, valSpan, err := p.parseNonNegInt("LIMIT", p.limits.MaxLimit)
		if err != nil {
			return nil, err
		}
		hasLimit = true
		limit = val
		limitSpan = Span{Start: kw.span.Start, End: valSpan.End}
	}

	if p.cur().kind == tokOffset {
		tok := p.cur()
		return nil, singleDiagError(
			DiagSemantic,
			"ERR_UPDATE_NO_LIMIT",
			"UPDATE does not allow OFFSET",
			tok.span,
			"use WHERE or ORDER BY ... LIMIT without OFFSET",
		)
	}
	if p.cur().kind == tokLimit {
		return nil, singleDiagError(DiagSyntax, "ERR_DUPLICATE_LIMIT", "duplicate LIMIT clause", p.cur().span, "")
	}

	end := p.tokens[max(0, p.pos-1)].span.End
	return &updateStmt{
		entity:      entity,
		alias:       alias,
		assignments: assignments,
		onHost:      onHost,
		onSpan:      onSpan,
		where:       where,
		orderBy:     orderBy,
		orderSpan:   orderSpan,
		hasLimit:    hasLimit,
		limit:       limit,
		limitSpan:   limitSpan,
		span:        Span{Start: startTok.span.Start, End: end},
	}, nil
}

func (p *parser) parseCreate() (*createLocationStmt, error) {
	startTok := p.advance() // CREATE
	tok := p.cur()
	if tok.kind != tokIdent || !strings.EqualFold(tok.lit, "LOCATION") {
		return nil, singleDiagError(
			DiagSyntax,
			"ERR_EXPECTED_CREATE_TARGET",
			fmt.Sprintf("expected LOCATION after CREATE, got %s %q", tok.kind.describe(), tok.raw),
			tok.span,
			"AXQL supports CREATE LOCATION '<name>'",
		)
	}
	p.advance() // LOCATION
	if p.cur().kind == tokEOF || p.cur().kind == tokSemi {
		return nil, singleDiagError(
			DiagSyntax,
			"ERR_EXPECTED_LOCATION_NAME",
			"expected location name string literal after CREATE LOCATION",
			p.cur().span,
			"example: CREATE LOCATION 'axql_test'",
		)
	}
	name, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	var onHost exprNode
	var onSpan Span
	if p.cur().kind == tokIdent && strings.EqualFold(p.cur().lit, "ON") {
		onTok := p.advance()
		if p.cur().kind == tokEOF || p.cur().kind == tokSemi {
			return nil, singleDiagError(
				DiagSyntax,
				"ERR_EXPECTED_TARGET_HOST",
				"expected host name string literal after ON",
				p.cur().span,
				"example: CREATE LOCATION 'axql_test' ON 'box'",
			)
		}
		onHost, err = p.parseExpr()
		if err != nil {
			return nil, err
		}
		onSpan = Span{Start: onTok.span.Start, End: p.tokens[max(0, p.pos-1)].span.End}
	}
	end := p.tokens[max(0, p.pos-1)].span.End
	return &createLocationStmt{
		name:   name,
		onHost: onHost,
		onSpan: onSpan,
		span:   Span{Start: startTok.span.Start, End: end},
	}, nil
}

func (p *parser) parseExpr() (exprNode, error) {
	return p.parseOr()
}

func (p *parser) parseOr() (exprNode, error) {
	if err := p.enterExpr(p.cur().span); err != nil {
		return nil, err
	}
	defer p.leaveExpr()

	left, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	for p.cur().kind == tokOr {
		p.advance()
		right, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		span := Span{Start: left.exprSpan().Start, End: right.exprSpan().End}
		if err := p.countNode(span); err != nil {
			return nil, err
		}
		left = &binaryExpr{op: opOr, left: left, right: right, span: span}
	}
	return left, nil
}

func (p *parser) parseAnd() (exprNode, error) {
	if err := p.enterExpr(p.cur().span); err != nil {
		return nil, err
	}
	defer p.leaveExpr()

	left, err := p.parseNot()
	if err != nil {
		return nil, err
	}
	for p.cur().kind == tokAnd {
		p.advance()
		right, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		span := Span{Start: left.exprSpan().Start, End: right.exprSpan().End}
		if err := p.countNode(span); err != nil {
			return nil, err
		}
		left = &binaryExpr{op: opAnd, left: left, right: right, span: span}
	}
	return left, nil
}

func (p *parser) parseNot() (exprNode, error) {
	if p.cur().kind == tokNot {
		notTok := p.advance()
		if err := p.enterExpr(notTok.span); err != nil {
			return nil, err
		}
		defer p.leaveExpr()
		arg, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		span := Span{Start: notTok.span.Start, End: arg.exprSpan().End}
		if err := p.countNode(span); err != nil {
			return nil, err
		}
		return &unaryExpr{op: opNot, arg: arg, span: span}, nil
	}
	return p.parseComparison()
}

func (p *parser) parseComparison() (exprNode, error) {
	left, err := p.parseAdditive()
	if err != nil {
		return nil, err
	}

	switch p.cur().kind {
	case tokEq, tokNeq, tokLt, tokLte, tokGt, tokGte:
		opTok := p.advance()
		var op binaryOp
		switch opTok.kind {
		case tokEq:
			op = opEq
		case tokNeq:
			op = opNeq
		case tokLt:
			op = opLt
		case tokLte:
			op = opLte
		case tokGt:
			op = opGt
		case tokGte:
			op = opGte
		}
		right, err := p.parseAdditive()
		if err != nil {
			return nil, err
		}
		span := Span{Start: left.exprSpan().Start, End: right.exprSpan().End}
		if err := p.countNode(span); err != nil {
			return nil, err
		}
		return &binaryExpr{op: op, left: left, right: right, span: span}, nil

	case tokIs:
		p.advance()
		negated := false
		if p.cur().kind == tokNot {
			negated = true
			p.advance()
		}
		tok := p.cur()
		var test isTestKind
		switch tok.kind {
		case tokNull:
			test = isNull
		case tokTrue:
			test = isTrue
		case tokFalse:
			test = isFalse
		default:
			return nil, singleDiagError(DiagSyntax, "ERR_EXPECTED_IS_TARGET", "expected NULL, TRUE, or FALSE after IS", tok.span, "")
		}
		p.advance()
		span := Span{Start: left.exprSpan().Start, End: tok.span.End}
		if err := p.countNode(span); err != nil {
			return nil, err
		}
		return &isExpr{arg: left, test: test, negated: negated, span: span}, nil

	case tokLike, tokILike:
		return p.parseLikeTail(left, false)

	case tokIn:
		return p.parseInTail(left, false)

	case tokBetween:
		return p.parseBetweenTail(left, false)

	case tokNot:
		next := p.peek(1).kind
		switch next {
		case tokLike, tokILike:
			p.advance()
			return p.parseLikeTail(left, true)
		case tokIn:
			p.advance()
			return p.parseInTail(left, true)
		case tokBetween:
			p.advance()
			return p.parseBetweenTail(left, true)
		}
	}
	return left, nil
}

func (p *parser) parseLikeTail(left exprNode, negated bool) (exprNode, error) {
	opTok := p.advance()
	caseInsensitive := opTok.kind == tokILike
	if p.cur().kind == tokLikePattern {
		patTok := p.advance()
		if err := p.countNode(patTok.span); err != nil {
			return nil, err
		}
		if p.cur().kind == tokEscape {
			return nil, singleDiagError(
				DiagSyntax,
				"ERR_UNEXPECTED_ESCAPE",
				"ESCAPE cannot be used with an unquoted LIKE pattern",
				p.cur().span,
				`unquoted LIKE patterns already use '\' escapes; omit ESCAPE or use a quoted pattern with ESCAPE '\'`,
			)
		}
		pat := &literalExpr{valType: TypeString, val: patTok.lit, span: patTok.span}
		span := Span{Start: left.exprSpan().Start, End: patTok.span.End}
		if err := p.countNode(span); err != nil {
			return nil, err
		}
		return &likeExpr{
			arg:             left,
			pattern:         pat,
			barePattern:     true,
			caseInsensitive: caseInsensitive,
			negated:         negated,
			span:            span,
		}, nil
	}
	pat, err := p.parseAdditive()
	if err != nil {
		return nil, err
	}
	end := pat.exprSpan().End
	var esc exprNode
	if p.cur().kind == tokEscape {
		p.advance()
		esc, err = p.parseAdditive()
		if err != nil {
			return nil, err
		}
		end = esc.exprSpan().End
	}
	span := Span{Start: left.exprSpan().Start, End: end}
	if err := p.countNode(span); err != nil {
		return nil, err
	}
	return &likeExpr{
		arg:             left,
		pattern:         pat,
		escape:          esc,
		caseInsensitive: caseInsensitive,
		negated:         negated,
		span:            span,
	}, nil
}

func (p *parser) parseInTail(left exprNode, negated bool) (exprNode, error) {
	p.advance() // IN
	if _, err := p.expect(tokLParen); err != nil {
		return nil, err
	}
	if p.cur().kind == tokRParen {
		return nil, singleDiagError(DiagSyntax, "ERR_EMPTY_IN_LIST", "IN list cannot be empty", p.cur().span, "")
	}
	var items []exprNode
	for {
		if len(items) >= p.limits.MaxInList {
			return nil, singleDiagError(
				DiagLimit,
				"ERR_IN_LIST_TOO_LARGE",
				fmt.Sprintf("IN list exceeds maximum of %d items", p.limits.MaxInList),
				p.cur().span,
				"",
			)
		}
		item, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		items = append(items, item)
		if p.cur().kind != tokComma {
			break
		}
		p.advance()
	}
	rp, err := p.expect(tokRParen)
	if err != nil {
		return nil, err
	}
	span := Span{Start: left.exprSpan().Start, End: rp.span.End}
	if err := p.countNode(span); err != nil {
		return nil, err
	}
	return &inExpr{arg: left, items: items, negated: negated, span: span}, nil
}

func (p *parser) parseBetweenTail(left exprNode, negated bool) (exprNode, error) {
	p.advance() // BETWEEN
	low, err := p.parseAdditive()
	if err != nil {
		return nil, err
	}
	if _, err := p.expect(tokAnd); err != nil {
		return nil, err
	}
	high, err := p.parseAdditive()
	if err != nil {
		return nil, err
	}
	span := Span{Start: left.exprSpan().Start, End: high.exprSpan().End}
	if err := p.countNode(span); err != nil {
		return nil, err
	}
	return &betweenExpr{arg: left, low: low, high: high, negated: negated, span: span}, nil
}

func (p *parser) parseAdditive() (exprNode, error) {
	left, err := p.parseUnary()
	if err != nil {
		return nil, err
	}
	for p.cur().kind == tokPlus || p.cur().kind == tokMinus {
		opTok := p.advance()
		op := opAdd
		if opTok.kind == tokMinus {
			op = opSub
		}
		right, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		span := Span{Start: left.exprSpan().Start, End: right.exprSpan().End}
		if err := p.countNode(span); err != nil {
			return nil, err
		}
		left = &binaryExpr{op: op, left: left, right: right, span: span}
	}
	return left, nil
}

func (p *parser) parseUnary() (exprNode, error) {
	if p.cur().kind == tokMinus || p.cur().kind == tokPlus {
		opTok := p.advance()
		if err := p.enterExpr(opTok.span); err != nil {
			return nil, err
		}
		defer p.leaveExpr()

		// Handle -9223372036854775808 (math.MinInt64) directly without overflow.
		if opTok.kind == tokMinus && p.cur().kind == tokInt && p.cur().lit == "9223372036854775808" {
			numTok := p.advance()
			span := Span{Start: opTok.span.Start, End: numTok.span.End}
			if err := p.countNode(span); err != nil {
				return nil, err
			}
			return &literalExpr{valType: TypeInt, val: int64(math.MinInt64), span: span}, nil
		}

		arg, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		span := Span{Start: opTok.span.Start, End: arg.exprSpan().End}
		if err := p.countNode(span); err != nil {
			return nil, err
		}
		op := opPos
		if opTok.kind == tokMinus {
			op = opNeg
		}
		return &unaryExpr{op: op, arg: arg, span: span}, nil
	}
	return p.parsePrimary()
}

func (p *parser) parsePrimary() (exprNode, error) {
	tok := p.cur()
	switch tok.kind {
	case tokNull:
		p.advance()
		if err := p.countNode(tok.span); err != nil {
			return nil, err
		}
		return &literalExpr{valType: TypeNull, val: nil, span: tok.span}, nil

	case tokTrue:
		p.advance()
		if err := p.countNode(tok.span); err != nil {
			return nil, err
		}
		return &literalExpr{valType: TypeBool, val: true, span: tok.span}, nil

	case tokFalse:
		p.advance()
		if err := p.countNode(tok.span); err != nil {
			return nil, err
		}
		return &literalExpr{valType: TypeBool, val: false, span: tok.span}, nil

	case tokString:
		p.advance()
		if err := p.countNode(tok.span); err != nil {
			return nil, err
		}
		return &literalExpr{valType: TypeString, val: tok.lit, span: tok.span}, nil

	case tokInt:
		p.advance()
		v, err := strconv.ParseInt(tok.lit, 10, 64)
		if err != nil {
			return nil, singleDiagError(DiagLimit, "ERR_INT_OVERFLOW", fmt.Sprintf("integer literal %q overflows int64", tok.lit), tok.span, "")
		}
		if err := p.countNode(tok.span); err != nil {
			return nil, err
		}
		return &literalExpr{valType: TypeInt, val: v, span: tok.span}, nil

	case tokFloat:
		p.advance()
		v, err := strconv.ParseFloat(tok.lit, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || (v == 0 && strings.ContainsAny(tok.lit, "123456789")) {
			return nil, singleDiagError(DiagLimit, "ERR_FLOAT_OVERFLOW", fmt.Sprintf("decimal literal %q is out of finite float64 range", tok.lit), tok.span, "")
		}
		if v == 0 {
			v = 0
		}
		if err := p.countNode(tok.span); err != nil {
			return nil, err
		}
		return &literalExpr{valType: TypeFloat, val: v, span: tok.span}, nil

	case tokLParen:
		p.advance()
		if err := p.enterExpr(tok.span); err != nil {
			return nil, err
		}
		defer p.leaveExpr()
		inner, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(tokRParen); err != nil {
			return nil, err
		}
		return inner, nil

	case tokIdent, tokQuotedIdent:
		p.advance()
		// Function call: IDENT(...) [OVER (...)]
		if tok.kind == tokIdent && p.cur().kind == tokLParen {
			p.advance() // (
			if err := p.enterExpr(tok.span); err != nil {
				return nil, err
			}
			defer p.leaveExpr()
			var (
				args     []exprNode
				isStar   bool
				distinct bool
			)
			if p.cur().kind == tokStar && p.peek(1).kind == tokRParen {
				p.advance()
				isStar = true
			} else if p.cur().kind != tokRParen {
				if p.cur().kind == tokDistinct {
					p.advance()
					distinct = true
				}
				for {
					arg, err := p.parseExpr()
					if err != nil {
						return nil, err
					}
					args = append(args, arg)
					if p.cur().kind != tokComma {
						break
					}
					p.advance()
				}
			}
			rp, err := p.expect(tokRParen)
			if err != nil {
				return nil, err
			}
			callSpan := Span{Start: tok.span.Start, End: rp.span.End}
			if err := p.countNode(callSpan); err != nil {
				return nil, err
			}
			call := &callExpr{
				name:     strings.ToUpper(tok.lit),
				nameSpan: tok.span,
				star:     isStar,
				distinct: distinct,
				args:     args,
				span:     callSpan,
			}
			if p.cur().kind == tokOver {
				return p.parseWindowSuffix(call)
			}
			return call, nil
		}

		// Qualified column reference: qualifier.field
		if p.cur().kind == tokDot {
			p.advance()
			fieldTok, err := p.expectIdent("field name")
			if err != nil {
				return nil, err
			}
			span := Span{Start: tok.span.Start, End: fieldTok.span.End}
			if err := p.countNode(span); err != nil {
				return nil, err
			}
			return &colRefExpr{
				qualifier: tok.lit,
				qualSpan:  tok.span,
				name:      fieldTok.name,
				span:      span,
			}, nil
		}

		if err := p.countNode(tok.span); err != nil {
			return nil, err
		}
		return &colRefExpr{name: tok.lit, span: tok.span}, nil

	default:
		return nil, singleDiagError(
			DiagSyntax,
			"ERR_EXPECTED_EXPR",
			fmt.Sprintf("unexpected %s %q; expected expression", tok.kind.describe(), tok.raw),
			tok.span,
			"",
		)
	}
}

func (p *parser) parseWindowSuffix(fn *callExpr) (exprNode, error) {
	overTok := p.advance() // OVER
	if _, err := p.expect(tokLParen); err != nil {
		return nil, err
	}
	if err := p.enterExpr(overTok.span); err != nil {
		return nil, err
	}
	defer p.leaveExpr()

	var partBy []exprNode
	if p.cur().kind == tokPartition {
		p.advance()
		if _, err := p.expect(tokBy); err != nil {
			return nil, err
		}
		for {
			if len(partBy) >= p.limits.MaxGroupBy {
				return nil, singleDiagError(
					DiagLimit,
					"ERR_TOO_MANY_PARTITION_BY",
					fmt.Sprintf("PARTITION BY exceeds maximum of %d expressions", p.limits.MaxGroupBy),
					p.cur().span,
					"",
				)
			}
			pe, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			partBy = append(partBy, pe)
			if p.cur().kind != tokComma {
				break
			}
			p.advance()
		}
	}

	var orderBy []orderItem
	if p.cur().kind == tokOrder {
		var err error
		orderBy, _, err = p.parseOrderByClause()
		if err != nil {
			return nil, err
		}
	}

	rp, err := p.expect(tokRParen)
	if err != nil {
		return nil, err
	}
	span := Span{Start: fn.span.Start, End: rp.span.End}
	if err := p.countNode(span); err != nil {
		return nil, err
	}
	return &windowExpr{
		fn:          fn,
		partitionBy: partBy,
		orderBy:     orderBy,
		span:        span,
	}, nil
}
