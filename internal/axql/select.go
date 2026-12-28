package axql

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"modernc.org/libc"
	sql "modernc.org/sqlite/lib"
)

var genericEntity = &entitySchema{spec: EntitySpec{Name: "query", ReadOnly: true}}

func parseAndPlan(input string, opts ParseOptions) (*Query, error) {
	limits := resolveLimits(opts.Limits)
	tokens, err := lex(input, limits, false)
	if err != nil {
		return nil, err
	}
	ts := tokens[:len(tokens)-1]
	if len(ts) > 0 && ts[len(ts)-1].kind == tokSemi {
		ts = ts[:len(ts)-1]
	}
	if len(ts) == 0 {
		return nil, singleDiagError(DiagSyntax, "ERR_EMPTY_QUERY", "query is empty", Span{End: len(input)}, "")
	}
	if err := validateTokens(ts, limits); err != nil {
		return nil, err
	}
	var p *compiledPlan
	if ts[0].kind == tokSelect || word(ts[0], "with") {
		p, err = prepareSelect(ts, limits, opts.AllowLocalPanes)
	} else {
		cmd, e := parseCommand(tokens, limits)
		if e != nil {
			return nil, e
		}
		switch s := cmd.(type) {
		case *updateStmt:
			p, err = compileUpdate(s, limits)
		case *deleteStmt:
			p, err = compileDelete(s, limits)
		case *createLocationStmt:
			p, err = compileCreateLocation(s, limits)
		}
	}
	if err != nil {
		return nil, err
	}
	return &Query{source: input, plan: p}, nil
}
func prepareSelect(ts []token, limits Limits, panes bool) (*compiledPlan, error) {
	b := boundaries(ts)
	n := len(ts)
	if b.sel == n || b.sel >= b.projectionEnd() || b.order < b.qualify && b.qualify < n || b.page < b.order && b.order < n || b.page < b.qualify && b.qualify < n {
		return nil, syntax("invalid SELECT clauses", Span{})
	}
	p := &compiledPlan{kind: StmtSelect, entity: genericEntity, limits: limits, allowPanes: panes, info: PlanInfo{Strategy: "scan"}}
	if err := parsePage(ts[b.page:], p); err != nil {
		return nil, err
	}
	p.tableSources = b.directSources(ts, panes, false)
	joins := joinCount(ts)
	if joins > limits.MaxJoins {
		return nil, exceeded("ERR_TOO_MANY_JOINS", Span{})
	}
	if joins > 0 {
		p.joinInputs = b.directSources(ts, panes, true)
	}
	if len(p.tableSources) > 0 {
		p.entity = p.tableSources[0].entity
		p.info.TieBreakers = p.entity.tieBreakNames
	}
	start := b.sel + 1
	p.distinct = at(ts, start).kind == tokDistinct
	if p.distinct || word(at(ts, start), "all") {
		start++
	}
	end := b.projectionEnd()
	if start >= end {
		return nil, syntax("empty SELECT list", ts[b.sel].span)
	}
	items := splitTerms(ts[start:end])
	if len(items) > limits.MaxColumns {
		return nil, exceeded("ERR_TOO_MANY_COLUMNS", Span{})
	}
	p.hasWindows = b.qualify < n || slices.ContainsFunc(ts, func(t token) bool { return t.kind == tokOver })
	p.aggregated = b.group < n || b.having < n || isAggregate(ts[:b.page]) || b.compound
	p.identity = !p.aggregated && !p.distinct && len(p.tableSources) > 0
	if b.nested && p.aggregated && b.group == n && b.having == n {
		p.entity = genericEntity
	}
	if b.where < n && b.where >= b.afterWhere() {
		return nil, syntax("invalid WHERE clause", ts[b.where].span)
	}
	if b.where < n && p.entity.spec.Name == EntityMessages && len(p.tableSources) == 1 && !b.nested {
		// Hints are derived only from the fully recognized positive predicate
		// subset. Native SQL outside that subset receives no content prefilter.
		expr, err := standaloneTokens(ts[b.where+1:b.afterWhere()], limits)
		if err == nil {
			tc := newTypeChecker(p.entity, nil, limits)
			tc.sources = p.tableSources
			tc.ctx = ctxWhere
			if te, err := tc.checkExpr(expr); err == nil {
				terms := flattenAnd(te)
				p.contentContainsHint = extractMessageContentContainsHint(terms, false)
				p.exactContentHint = extractMessageContentContainsHint(terms, true)
			}
		}
	}
	if b.group < n {
		end := b.afterGroup()
		if end <= b.group+2 {
			return nil, syntax("invalid GROUP BY", ts[b.group].span)
		}
		if len(splitTerms(ts[b.group+2:end])) > limits.MaxGroupBy {
			return nil, exceeded("ERR_TOO_MANY_GROUP_BY", ts[b.group].span)
		}
	}
	if b.order < n {
		if b.order+2 >= b.page {
			return nil, syntax("invalid ORDER BY", ts[b.order].span)
		}
		if len(splitTerms(ts[b.order+2:b.page])) > limits.MaxOrderBy {
			return nil, exceeded("ERR_TOO_MANY_ORDER_BY", ts[b.order].span)
		}
	}
	p.info.Sorted = b.order < n
	p.materializes = p.info.Sorted || p.aggregated || p.distinct || p.hasWindows || len(p.tableSources) > 1 || b.nested
	// Charge retained scalar materializations, not streaming WHERE predicates.
	for i, t := range ts {
		// SQLite reports a zero-column READ for COUNT(*) on a CTE. Only
		// allow this callback for names introduced by a WITH binding.
		if word(t, "with") || t.kind == tokComma {
			j := i + 1
			if word(at(ts, j), "recursive") {
				j++
			}
			name := at(ts, j)
			j++
			if ident(name) {
				if at(ts, j).kind == tokLParen {
					j = closeParen(ts, j) + 1
				}
				if at(ts, j).kind == tokAs {
					j++
					if at(ts, j).kind == tokNot {
						j++
					}
					if word(at(ts, j), "materialized") {
						j++
					}
					if at(ts, j).kind == tokLParen && (at(ts, j+1).kind == tokSelect || word(at(ts, j+1), "values") || word(at(ts, j+1), "with")) {
						p.ctes = append(p.ctes, canonicalIdent(name.lit))
					}
				}
			}
		}
		if !ident(t) || at(ts, i+1).kind != tokLParen {
			continue
		}
		if word(t, "lower") || word(t, "upper") || word(t, "trim") {
			if i >= b.order || i >= b.from && i < b.where && len(p.tableSources) > 1 || i < end && (p.distinct || p.hasWindows || b.group < n || at(ts, i-1).kind == tokDistinct) {
				p.retainStrings = true
			}
		}
	}
	if len(p.tableSources) == 1 && b.where < n && b.afterWhere() == b.where+2 && ident(ts[b.where+1]) {
		if field, ok := p.entity.spec.Field(ts[b.where+1].lit); ok && field.Type == TypeBool {
			ts = slices.Clone(ts)
			ts[b.where+1].raw += " = 1"
		}
	}
	// A WITH binding may shadow a snapshot table. Never inject a private
	// cursor reference into a CTE, or attach navigation to an indirect join.
	for _, s := range p.joinInputs {
		if slices.Contains(p.ctes, s.entity.spec.Name) {
			p.joinInputs = nil
			break
		}
	}
	p.indirectJoin = joins > max(0, len(p.joinInputs)-1)
	p.info.ResidualFilter = b.where < n
	var err error
	if b.compound {
		p.entity = genericEntity
		p.sql, err = p.render(ts[:b.page])
	} else {
		p.sql, err = p.selectSQL(ts, b, start, end, items)
	}
	if err != nil {
		return nil, err
	}
	if err := p.describe(ts, items); err != nil {
		if e, ok := AsError(err); ok && len(e.Diagnostics) > 0 && e.Diagnostics[0].Code == "ERR_UNKNOWN_FIELD" {
			for i, v := range ts {
				if (v.kind == tokLike || v.kind == tokILike) && at(ts, i+1).kind == tokIdent {
					e.Diagnostics[0].Hint = "use %" + ts[i+1].lit + "% for a wildcard pattern"
					break
				}
			}
		}
		return nil, err
	}
	return p, nil
}
func standaloneTokens(ts []token, limits Limits) (exprNode, error) {
	p := parser{tokens: append(slices.Clone(ts), token{kind: tokEOF}), limits: limits}
	node, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	if p.cur().kind != tokEOF {
		return nil, syntax("unexpected token", p.cur().span)
	}
	return node, nil
}
func (p *compiledPlan) selectSQL(ts []token, b clauses, start, end int, items [][]token) (string, error) {
	n := len(ts)
	qualify := b.qualify < n
	prefixEnd := start
	if qualify && p.distinct {
		prefixEnd-- // Apply DISTINCT after QUALIFY, preserving any WITH clause.
	}
	prefix, err := p.render(ts[:prefixEnd])
	if err != nil {
		return "", err
	}
	projection, err := p.render(ts[start:end])
	if err != nil {
		return "", err
	}
	bodyEnd := min(b.qualify, b.order, b.page)
	var body, guard string
	if len(p.joinInputs) > 1 {
		// Reference every cursor so SQLite cannot hoist the predicate.
		args := make([]string, len(p.joinInputs))
		for i, s := range p.joinInputs {
			args[i] = quoteID(s.alias) + ".__ax_index"
		}
		guard = "__ax_join(" + strings.Join(args, ",") + ")"
	}
	// SQLite repeats WHERE predicates during the unmatched RIGHT/FULL
	// pass, including on rows already matched. Charge in the projection
	// instead. Keep the conservative predicate for nested aggregates where
	// adding an aggregate could change the cardinality of the outer query.
	projectGuard := guard != "" && b.nullableRoot && !(b.nested && p.aggregated) && !(qualify && p.distinct)
	if guard != "" && !projectGuard {
		before, err := p.render(ts[end:min(b.where, b.afterWhere())])
		if err != nil {
			return "", err
		}
		after, err := p.render(ts[b.afterWhere():bodyEnd])
		if err != nil {
			return "", err
		}
		body = before + " WHERE "
		if b.where < n {
			predicate, err := p.render(ts[b.where+1 : b.afterWhere()])
			if err != nil {
				return "", err
			}
			body += "(" + predicate + ") AND "
		}
		body += guard + " " + after
	} else {
		body, err = p.render(ts[end:bodyEnd])
		if err != nil {
			return "", err
		}
	}
	var extra []string
	add := func(expr string) string {
		alias := hiddenAlias(len(extra))
		extra = append(extra, expr+" AS "+alias)
		return alias
	}
	if p.identity {
		for _, s := range p.tableSources {
			alias := quoteID(s.alias) + "."
			add(alias + "__ax_index")
			if s.entity.spec.Name == EntityMessages {
				add(alias + MessageFieldID)
				add(alias + MessageFieldSessionID)
			}
		}
	}
	var order []string
	if b.order < n {
		orderTokens := ts[b.order+2 : b.page]
		if qualify {
			var clean []token
			for i := 0; i < len(orderTokens); i++ {
				// A subquery can shadow the outer table aliases. The positional
				// rewrite only resolves references in the outer SELECT's scope.
				if p.distinct && orderTokens[i].kind == tokSelect {
					return "", syntax("DISTINCT QUALIFY does not support subqueries in ORDER BY", orderTokens[i].span)
				}
				if ident(orderTokens[i]) && at(orderTokens, i+1).kind == tokDot {
					if p.distinct {
						if !ident(at(orderTokens, i+2)) {
							return "", syntax("expected a qualified ORDER BY field", orderTokens[i].span)
						}
						field, err := distinctOrderField(items, orderTokens[i], orderTokens[i+2])
						if err != nil {
							return "", err
						}
						clean = append(clean, field)
						i += 2
						continue
					}
					i++
					continue
				}
				clean = append(clean, orderTokens[i])
			}
			orderTokens = clean
		}
		terms, err := p.adapt(orderTokens)
		if err != nil {
			return "", err
		}
		order = orderSQL(terms)
	}
	if p.identity && (len(order) > 0 || len(p.tableSources) > 1 || p.hasWindows) {
		for _, term := range p.tieTerms(false) {
			if qualify {
				term = add(strings.TrimSuffix(term, " NULLS LAST")) + " NULLS LAST"
			}
			order = append(order, term)
		}
	}
	if b.group < n && !p.distinct {
		for _, term := range splitTerms(ts[b.group+2 : b.afterGroup()]) {
			// GROUP BY ordinals refer to the expanded SELECT column, not an
			// integer constant. Reuse SQLite's actual value, including for stars.
			if pos := p.groupOrdinal(term, items); pos > 0 {
				p.groupKeys = append(p.groupKeys, pos)
				order = append(order, itoa(pos)+" NULLS LAST")
				continue
			}
			s, err := p.render(term)
			if err != nil {
				return "", err
			}
			alias := add(s)
			p.groupKeys = append(p.groupKeys, 0)
			order = append(order, alias+" NULLS LAST")
		}
	}
	if p.distinct {
		for i := range items {
			order = append(order, itoa(i+1)+" NULLS LAST")
		}
	}
	if projectGuard {
		// COUNT evaluates the guard for each input tuple, not once per
		// group. Keep the hidden value constant so DISTINCT is unchanged.
		if p.aggregated {
			guard = "(count(" + guard + ") >= 0)"
		}
		add(guard)
	}
	var filter string
	if qualify {
		q := ts[b.qualify+1 : min(b.order, b.page)]
		if len(q) == 0 {
			return "", syntax("missing QUALIFY predicate", ts[b.qualify].span)
		}
		filter, err = p.render(q)
		if err != nil {
			return "", err
		}
		if slices.ContainsFunc(q, func(t token) bool { return t.kind == tokOver }) {
			filter = add(filter)
		}
	}
	if len(extra) > 0 {
		projection += "," + strings.Join(extra, ",")
	}
	text := prefix + " " + projection + " " + body
	if qualify {
		text = "SELECT * FROM (" + text + ") WHERE " + filter
	}
	if qualify && p.distinct {
		// SQLite disambiguates duplicate subquery labels (id, id:1, ...).
		// Bind the filtered columns by position, then restore their public
		// labels without including the window predicate in DISTINCT.
		slots := make([]string, len(items)+len(extra))
		for i := range slots {
			slots[i] = hiddenAlias(i)
		}
		columns := make([]string, len(items))
		for i, item := range items {
			if len(item) == 0 || !ident(item[len(item)-1]) {
				return "", syntax("DISTINCT QUALIFY requires named columns", Span{})
			}
			columns[i] = slots[i] + " AS " + quoteID(item[len(item)-1].lit)
		}
		text = "WITH __ax_qualified(" + strings.Join(slots, ",") + ") AS (" + text +
			") SELECT DISTINCT " + strings.Join(columns, ",") + " FROM __ax_qualified"
	} else {
		p.hidden = len(extra)
	}
	// The volatile constant is evaluated once per candidate before SQLite's
	// top-K sorter discards it. Keep total counts without a second scan.
	if p.hasLimit && p.limit > 0 && p.identity && !p.hasWindows && len(order) > 0 {
		p.topK = true
		order = append([]string{"__ax_tally()"}, order...)
	}
	if len(order) > 0 {
		text += " ORDER BY " + strings.Join(order, ",")
	}
	if p.topK && len(p.tableSources) == 1 && len(items) == 1 && len(items[0]) >= 4 && word(ts[start], "timestamp") && ts[start+1].kind == tokLParen && !slices.ContainsFunc(ts[start:end], func(t token) bool { return t.kind == tokStar || t.kind == tokAs }) {
		alias := quoteID(p.tableSources[0].alias)
		// Defer conversions until after the sorter: a discarded message may not
		// be a valid timestamp and must not poison the retained result.
		inner := "SELECT " + alias + ".*, " + alias + ".__ax_index " + body + " ORDER BY " + strings.Join(order, ",") + " LIMIT " + itoa(p.offset+p.limit)
		return prefix + " " + projection + " FROM (" + inner + ") AS " + alias, nil
	}
	if p.topK {
		text += " LIMIT " + itoa(p.limit+p.offset)
	}
	return text, nil
}

// After QUALIFY the source tables are out of scope. Resolve a projected
// table.field to its slot before dropping the qualifier, even inside ORDER
// BY expressions. Unqualified aliases and ordinals remain SQLite's to resolve.
func distinctOrderField(items [][]token, table, field token) (token, error) {
	for i, item := range items {
		// Remove an explicit or implicit result alias, then only parentheses
		// around the whole field. An expression using the field is not it.
		if n := len(item); n > 1 && ident(item[n-1]) && item[n-2].kind != tokDot {
			item = item[:n-1]
			if item[n-2].kind == tokAs {
				item = item[:n-2]
			}
		}
		for len(item) > 3 && item[0].kind == tokLParen && item[len(item)-1].kind == tokRParen {
			item = item[1 : len(item)-1]
		}
		if len(item) == 3 && ident(item[0]) && item[1].kind == tokDot && ident(item[2]) &&
			strings.EqualFold(item[0].lit, table.lit) && strings.EqualFold(item[2].lit, field.lit) {
			field.kind, field.raw = tokQuotedIdent, hiddenAlias(i)
			return field, nil
		}
	}
	// Dropping an unresolved qualifier can silently sort by another table's
	// column with the same label.
	return token{}, syntax("DISTINCT QUALIFY requires a projected field for qualified ORDER BY", table.span)
}

func (p *compiledPlan) describe(ts []token, items [][]token) error {
	b := boundaries(ts)
	c, err := acquire(context.Background(), p, nil, time.Time{}, RunOptions{})
	if err != nil {
		return err
	}
	defer c.release()
	stmt, err := c.prepare(p.sql)
	if err != nil {
		return err
	}
	t := c.tls
	defer sql.Xsqlite3_finalize(t, stmt)
	// Authorizer READ callbacks, not textual name matches, determine access.
	// Reorder only known sources to preserve the API's first-appearance order.
	for i, tok := range ts {
		if tok.kind == tokFrom || tok.kind == tokJoin {
			name := canonicalIdent(at(ts, i+1).lit)
			if slices.Contains(c.sources, name) && !slices.Contains(p.sources, name) {
				p.sources = append(p.sources, name)
			}
		}
	}
	for _, name := range c.sources {
		if !slices.Contains(p.sources, name) {
			p.sources = append(p.sources, name)
		}
		p.requiresTranscript = p.requiresTranscript || IsTranscriptEntity(name)
	}
	if len(p.tableSources) > 1 {
		p.info.Strategy = "sqlite_join"
		p.info.IndexField = ""
	}
	count := int(sql.Xsqlite3_column_count(t, stmt)) - p.hidden
	if count < 1 || count > p.limits.MaxColumns {
		return exceeded("ERR_TOO_MANY_COLUMNS", Span{})
	}
	for _, pos := range p.groupKeys {
		if pos > count {
			return syntax("GROUP BY position out of range", Span{})
		}
	}
	p.columns = make([]Column, count)
	for i := range count {
		j := int32(i)
		col := Column{Name: libc.GoString(sql.Xsqlite3_column_name(t, stmt, j)), Type: TypeUnknown}
		if strings.Contains(col.Name, "__ax_") && len(items) == count && !strings.HasPrefix(col.Name, "__ax_group_") {
			col.Name = joined(items[i])
		}
		if !b.compound {
			if ptr := sql.Xsqlite3_column_origin_name(t, stmt, j); ptr != 0 {
				col.SourceField = libc.GoString(ptr)
			}
			if ptr := sql.Xsqlite3_column_decltype(t, stmt, j); ptr != 0 {
				switch strings.ToUpper(libc.GoString(ptr)) {
				case "AX_TIME_TEXT":
					col.Type = TypeTimestamp
				case "BOOLEAN":
					col.Type = TypeBool
				case "TEXT":
					col.Type = TypeString
				case "INTEGER":
					col.Type = TypeInt
				case "REAL":
					col.Type = TypeFloat
				}
			}
			if col.Type == TypeUnknown && len(items) == count {
				col.Type = p.projectionType(items[i])
			}
		}
		if col.Type == TypeDuration {
			return singleDiagError(DiagType, "ERR_UNPROJECTABLE_TYPE", "duration values cannot be projected", Span{}, "")
		}
		// SQL consumers address columns positionally: keep duplicate labels.
		if strings.TrimSpace(col.Name) == "" {
			col.Name = "column_" + itoa(i+1)
		}
		p.columns[i] = col
	}
	if p.identity {
		j := int32(count)
		for _, s := range p.tableSources {
			orig, table := sql.Xsqlite3_column_origin_name(t, stmt, j), sql.Xsqlite3_column_table_name(t, stmt, j)
			if orig == 0 || table == 0 || libc.GoString(orig) != "__ax_index" || libc.GoString(table) != s.entity.spec.Name {
				p.identity = false
				p.entity = genericEntity
				break
			}
			j++
			if s.entity.spec.Name == EntityMessages {
				j += 2
			}
		}
	}
	// Origin metadata is not sufficient with subqueries or joins: another
	// cursor could have supplied the same field. Only reuse an entire direct
	// projection when a single snapshot cursor owns every column.
	if p.identity && len(p.tableSources) == 1 && !b.nested && !p.hasWindows {
		for i, col := range p.columns {
			idx, ok := p.entity.fieldIndex[col.SourceField]
			if !ok {
				p.directFields = nil
				break
			}
			if i == 0 {
				p.directFields = make([]int, count)
			}
			p.directFields[i] = idx
		}
	}
	return nil
}
func (p *compiledPlan) groupOrdinal(term []token, items [][]token) int {
	for len(term) > 2 && term[0].kind == tokLParen && closeParen(term, 0) == len(term)-1 {
		term = term[1 : len(term)-1]
	}
	if len(term) != 1 {
		return 0
	}
	if term[0].kind == tokInt {
		n, _ := strconv.Atoi(term[0].lit)
		return n
	}
	if !ident(term[0]) {
		return 0
	}
	// Input fields win over SELECT aliases in SQLite GROUP BY.
	for _, src := range p.tableSources {
		if _, ok := src.entity.spec.Field(term[0].lit); ok {
			return 0
		}
	}
	for i, item := range items {
		if len(item) == 1 && item[0].kind == tokStar || len(item) == 3 && item[2].kind == tokStar {
			return 0
		}
		if len(item) >= 2 && ident(item[len(item)-1]) && strings.EqualFold(item[len(item)-1].lit, term[0].lit) && item[len(item)-2].kind != tokDot {
			return i + 1
		}
	}
	return 0
}

func (p *compiledPlan) projectionType(ts []token) ValueType {
	if word(at(ts, 0), "date") && at(ts, 1).kind == tokLParen {
		end := closeParen(ts, 1)
		if end == len(ts)-1 || at(ts, end+1).kind == tokAs {
			return TypeString
		}
	}
	// The restricted command/preset expression grammar can also supply precise
	// types for AXQL projections. It never decides whether native SQL is valid.
	r := parser{tokens: append(slices.Clone(ts), token{kind: tokEOF}), limits: p.limits}
	item, err := r.parseSelectItem()
	if err != nil || r.cur().kind != tokEOF || item.star {
		return TypeUnknown
	}
	tc := &typeChecker{entity: p.entity, sources: p.tableSources, maxVisibleSlot: len(p.tableSources) - 1, ctx: ctxSelect, limits: p.limits}
	if e, err := tc.checkExpr(item.expr); err == nil {
		return e.valType()
	}
	return TypeUnknown
}
