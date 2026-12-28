package axql

import (
	"cmp"
	"slices"
	"strings"
)

func completeQuery(input string, cursorByte int) CompletionResult {
	cursorByte = clampUTF8Offset(input, cursorByte)

	limits := DefaultLimits()
	if len(input) > limits.MaxQueryBytes {
		return CompletionResult{
			Replace: Span{Start: cursorByte, End: cursorByte},
			Context: "limit",
		}
	}

	segStart, segEnd := activeStatementBounds(input, cursorByte)
	if segStart > 0 || segEnd < len(input) {
		res := completeSingleStatement(input[segStart:segEnd], cursorByte-segStart, limits)
		res.Replace.Start += segStart
		res.Replace.End += segStart
		return res
	}
	return completeSingleStatement(input, cursorByte, limits)
}

func completeSingleStatement(input string, cursorByte int, limits Limits) CompletionResult {
	fullTokens, _ := lex(input, limits, true)
	prefixTokens, _ := lex(input[:cursorByte], limits, true)

	// Strip trailing EOF token.
	if len(prefixTokens) > 0 && prefixTokens[len(prefixTokens)-1].kind == tokEOF {
		prefixTokens = prefixTokens[:len(prefixTokens)-1]
	}
	if len(fullTokens) > 0 && fullTokens[len(fullTokens)-1].kind == tokEOF {
		fullTokens = fullTokens[:len(fullTokens)-1]
	}

	// Scan full query to discover statement kind, entities, join aliases, and SELECT aliases.
	info := scanCompletionQueryInfo(fullTokens)
	if info.stmtKind == StmtSelect {
		info.selectAliases = scanCompletionSelectAliases(fullTokens, &info, limits)
	}

	// Stay quiet while cursor is inside or touching a bare LIKE/ILIKE pattern
	// (including mid-prefix positions like `LIKE pre|fix%`).
	for _, ft := range fullTokens {
		if ft.kind == tokLikePattern && cursorByte > ft.span.Start && cursorByte <= ft.span.End {
			entity := EntitySessions
			if info.entity != nil {
				entity = info.entity.spec.Name
			}
			return CompletionResult{
				Entity:  entity,
				Replace: Span{Start: cursorByte, End: cursorByte},
				Context: "pattern",
			}
		}
	}

	// Determine active prefix token and replacement byte span.
	replaceSpan := Span{Start: cursorByte, End: cursorByte}
	prefix := ""
	inString := false
	inQuotedIdent := false
	before := prefixTokens

	if len(prefixTokens) > 0 {
		last := prefixTokens[len(prefixTokens)-1]
		if last.span.End == cursorByte {
			switch {
			case last.kind == tokIdent || last.kind.isReservedKeyword():
				end := cursorByte
				for end < len(input) && isIdentContinue(input[end]) {
					end++
				}
				replaceSpan = Span{Start: last.span.Start, End: end}
				prefix = last.lit
				before = prefixTokens[:len(prefixTokens)-1]

			case last.kind == tokQuotedIdent && !isClosedQuotedIdent(last.raw):
				end := cursorByte
				for end < len(input) {
					if input[end] == '"' {
						if end+1 < len(input) && input[end+1] == '"' {
							end += 2
							continue
						}
						end++
						break
					}
					if input[end] == '\n' || input[end] == '\r' {
						break
					}
					end++
				}
				replaceSpan = Span{Start: last.span.Start, End: end}
				prefix = last.lit
				inQuotedIdent = true
				before = prefixTokens[:len(prefixTokens)-1]

			case last.kind == tokUnterminatedString:
				end := cursorByte
				for end < len(input) {
					if input[end] == '\'' {
						if end+1 < len(input) && input[end+1] == '\'' {
							end += 2
							continue
						}
						end++
						break
					}
					if input[end] == '\n' || input[end] == '\r' {
						break
					}
					end++
				}
				replaceSpan = Span{Start: last.span.Start, End: end}
				prefix = last.lit
				inString = true
				before = prefixTokens[:len(prefixTokens)-1]

			case last.kind == tokLikePattern:
				entity := EntitySessions
				if info.entity != nil {
					entity = info.entity.spec.Name
				}
				return CompletionResult{
					Entity:  entity,
					Replace: Span{Start: cursorByte, End: cursorByte},
					Context: "pattern",
				}

			case last.kind == tokString:
				// Cursor right after closing quote: treat as completed value unless editing string.
				inString = false
			}
		}
	}

	ctxName, candidates := computeContextualCandidates(before, &info, inString)
	if ctxName == "string" {
		replaceSpan = Span{Start: cursorByte, End: cursorByte}
	}
	filtered := filterAndRankCandidates(candidates, prefix, inString, inQuotedIdent)
	entity := EntitySessions
	if info.entity != nil {
		entity = info.entity.spec.Name
	}
	return CompletionResult{
		Entity:     entity,
		Replace:    replaceSpan,
		Context:    ctxName,
		Candidates: filtered,
	}
}

type completionSource struct {
	entity      *entitySchema
	alias       string // canonical lowercase
	rawAlias    string // decoded alias preserving original case
	aliasQuoted bool
	aliased     bool
}

type completionSelectAlias struct {
	name         string // decoded alias preserving original case
	canon        string // canonicalIdent(name)
	quoted       bool
	hasAggregate bool
	hasWindow    bool
	ungroupable  bool
	ambiguous    bool
}

type completionQueryInfo struct {
	stmtKind      StatementKind
	entity        *entitySchema
	tableAlias    string
	sources       []completionSource
	selectAliases []completionSelectAlias
}

// isClosedQuotedIdent reports whether raw (starting with '"') ends with an
// unescaped closing '"'.
func isClosedQuotedIdent(raw string) bool {
	if len(raw) < 2 || raw[0] != '"' {
		return false
	}
	for i := 1; i < len(raw); i++ {
		if raw[i] == '"' {
			if i+1 < len(raw) && raw[i+1] == '"' {
				i++
				continue
			}
			return i == len(raw)-1
		}
	}
	return false
}

// needsSQLQuoting reports whether an identifier requires double quotes in AXQL
// expression or qualifier positions.
func needsSQLQuoting(name string) bool {
	if name == "" || !isIdentStart(name[0]) {
		return true
	}
	for i := 1; i < len(name); i++ {
		if !isIdentContinue(name[i]) {
			return true
		}
	}
	_, reserved := reservedKeywords[strings.ToUpper(name)]
	return reserved
}

// quoteCompletionIdent formats an identifier for SQL insertion, preserving
// double-quoting (with "" escaping) when originally quoted or required by
// whitespace, punctuation, embedded quotes, non-ASCII, or reserved keywords.
func quoteCompletionIdent(name string, preserveQuote bool) string {
	if !preserveQuote && !needsSQLQuoting(name) {
		return name
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func formatSourceQualifier(src completionSource) string {
	if src.aliased {
		return quoteCompletionIdent(src.rawAlias, src.aliasQuoted)
	}
	return quoteCompletionIdent(src.entity.spec.Name, false)
}

// unquoteCompletionTarget decodes a leading SQL double-quoted identifier in a
// completion label (preserving any trailing .field) for prefix matching.
func unquoteCompletionTarget(label string) string {
	if len(label) < 2 || label[0] != '"' {
		return label
	}
	var b strings.Builder
	for i := 1; i < len(label); i++ {
		if label[i] == '"' {
			if i+1 < len(label) && label[i+1] == '"' {
				b.WriteByte('"')
				i++
				continue
			}
			b.WriteString(label[i+1:])
			return b.String()
		}
		b.WriteByte(label[i])
	}
	return b.String()
}

func scanCompletionQueryInfo(tokens []token) completionQueryInfo {
	var info completionQueryInfo
	if len(tokens) == 0 {
		return info
	}
	switch tokens[0].kind {
	case tokSelect:
		info.stmtKind = StmtSelect
	case tokUpdate:
		info.stmtKind = StmtUpdate
	case tokDelete:
		info.stmtKind = StmtDelete
	case tokCreate:
		info.stmtKind = StmtCreate
	}

	readSourceAt := func(idx int) (completionSource, bool) {
		if idx >= len(tokens) {
			return completionSource{}, false
		}
		if tokens[idx].kind != tokIdent && tokens[idx].kind != tokQuotedIdent {
			return completionSource{}, false
		}
		es := builtinRegistry.entities[canonicalIdent(tokens[idx].lit)]
		if es == nil {
			return completionSource{}, false
		}
		src := completionSource{entity: es}
		aliasIdx := idx + 1
		if aliasIdx < len(tokens) && tokens[aliasIdx].kind == tokAs {
			aliasIdx++
			if aliasIdx < len(tokens) && (tokens[aliasIdx].kind == tokIdent || tokens[aliasIdx].kind == tokQuotedIdent) {
				src.alias = canonicalIdent(tokens[aliasIdx].lit)
				src.rawAlias = tokens[aliasIdx].lit
				src.aliasQuoted = tokens[aliasIdx].kind == tokQuotedIdent
				src.aliased = true
			}
		} else if aliasIdx < len(tokens) && (tokens[aliasIdx].kind == tokQuotedIdent || (tokens[aliasIdx].kind == tokIdent && !isImplicitTableAliasStop(tokens[aliasIdx]))) {
			src.alias = canonicalIdent(tokens[aliasIdx].lit)
			src.rawAlias = tokens[aliasIdx].lit
			src.aliasQuoted = tokens[aliasIdx].kind == tokQuotedIdent
			src.aliased = true
		}
		return src, true
	}

	// Find base entity and all JOIN sources.
	depth := 0
	for i := 0; i < len(tokens); i++ {
		if tokens[i].kind == tokLParen {
			depth++
			continue
		}
		if tokens[i].kind == tokRParen {
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth > 0 {
			continue
		}

		if (info.stmtKind == StmtSelect || info.stmtKind == StmtDelete) && (tokens[i].kind == tokFrom || tokens[i].kind == tokJoin) {
			if src, ok := readSourceAt(i + 1); ok {
				info.sources = append(info.sources, src)
				if info.entity == nil {
					info.entity = src.entity
					info.tableAlias = src.alias
				}
			}
		}
		if info.stmtKind == StmtUpdate && tokens[i].kind == tokUpdate {
			if src, ok := readSourceAt(i + 1); ok {
				info.sources = append(info.sources, src)
				info.entity = src.entity
				info.tableAlias = src.alias
			}
			break
		}
	}

	return info
}

func (info *completionQueryInfo) newSelectTypeChecker(limits Limits) *typeChecker {
	if len(info.sources) == 0 {
		return nil
	}
	sources := make([]tableSource, len(info.sources))
	for i, src := range info.sources {
		alias := src.entity.spec.Name
		if src.aliased {
			alias = src.alias
		}
		sources[i] = tableSource{
			entity:  src.entity,
			alias:   alias,
			aliased: src.aliased,
		}
	}
	return &typeChecker{
		entity:         info.sources[0].entity,
		sources:        sources,
		maxVisibleSlot: len(sources) - 1,
		limits:         limits,
		ctx:            ctxSelect,
	}
}

func classifyASTExpr(node exprNode) (hasAgg, hasWin, ungroupable bool) {
	if node == nil {
		return false, false, false
	}
	switch n := node.(type) {
	case *windowExpr:
		a, _, _ := classifyASTExpr(n.fn)
		for _, p := range n.partitionBy {
			pa, _, _ := classifyASTExpr(p)
			a = a || pa
		}
		for _, o := range n.orderBy {
			oa, _, _ := classifyASTExpr(o.expr)
			a = a || oa
		}
		return a, true, false
	case *callExpr:
		if isAggregateFunction(n.name) {
			hasAgg = true
		}
		if fn, ok := builtinRegistry.functions[n.name]; ok && fn.Kind == "window" {
			hasWin = true
		}
		if durationUnitForFunc(n.name) > 0 || n.name == "DURATION" {
			ungroupable = true
		}
		for _, arg := range n.args {
			aa, aw, _ := classifyASTExpr(arg)
			hasAgg = hasAgg || aa
			hasWin = hasWin || aw
		}
		return hasAgg, hasWin, ungroupable
	case *unaryExpr:
		return classifyASTExpr(n.arg)
	case *binaryExpr:
		la, lw, _ := classifyASTExpr(n.left)
		ra, rw, _ := classifyASTExpr(n.right)
		return la || ra, lw || rw, false
	case *isExpr:
		a, w, _ := classifyASTExpr(n.arg)
		return a, w, false
	case *likeExpr:
		a1, w1, _ := classifyASTExpr(n.arg)
		a2, w2, _ := classifyASTExpr(n.pattern)
		a3, w3, _ := classifyASTExpr(n.escape)
		return a1 || a2 || a3, w1 || w2 || w3, false
	case *inExpr:
		a, w, _ := classifyASTExpr(n.arg)
		for _, it := range n.items {
			ia, iw, _ := classifyASTExpr(it)
			a = a || ia
			w = w || iw
		}
		return a, w, false
	case *betweenExpr:
		a1, w1, _ := classifyASTExpr(n.arg)
		a2, w2, _ := classifyASTExpr(n.low)
		a3, w3, _ := classifyASTExpr(n.high)
		return a1 || a2 || a3, w1 || w2 || w3, false
	}
	return false, false, false
}

func classifyTokenExpr(tokens []token) (hasAgg, hasWin bool) {
	for i, tok := range tokens {
		if tok.kind == tokOver {
			hasWin = true
		}
		if tok.kind == tokIdent && i+1 < len(tokens) && tokens[i+1].kind == tokLParen {
			upper := strings.ToUpper(tok.lit)
			if isAggregateFunction(upper) {
				hasAgg = true
			}
			if fn, ok := builtinRegistry.functions[upper]; ok && fn.Kind == "window" {
				hasWin = true
			}
		}
	}
	return hasAgg, hasWin
}

// scanCompletionSelectAliases parses and classifies SELECT projection aliases
// using the real parser and typeChecker so completion alias eligibility shares
// rules with semantic validation (GROUP BY, HAVING, QUALIFY, ORDER BY).
func scanCompletionSelectAliases(tokens []token, info *completionQueryInfo, limits Limits) []completionSelectAlias {
	if len(tokens) < 2 || tokens[0].kind != tokSelect {
		return nil
	}
	start := 1
	if start < len(tokens) && tokens[start].kind == tokDistinct {
		start++
	}
	end := len(tokens)
	depth := 0
	for i := start; i < len(tokens); i++ {
		switch tokens[i].kind {
		case tokLParen:
			depth++
		case tokRParen:
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 {
				switch tokens[i].kind {
				case tokFrom, tokWhere, tokHaving, tokQualify, tokOrder, tokLimit, tokOffset, tokSemi:
					end = i
					i = len(tokens)
				default:
					if tokens[i].kind == tokIdent && strings.EqualFold(tokens[i].lit, "GROUP") &&
						i+1 < len(tokens) && tokens[i+1].kind == tokBy {
						end = i
						i = len(tokens)
					}
				}
			}
		}
	}
	if start >= end {
		return nil
	}

	tc := info.newSelectTypeChecker(limits)
	var aliases []completionSelectAlias
	aliasIdx := make(map[string]int)
	recordAlias := func(a completionSelectAlias) {
		if idx, exists := aliasIdx[a.canon]; exists {
			aliases[idx].ambiguous = true
			return
		}
		aliasIdx[a.canon] = len(aliases)
		aliases = append(aliases, a)
	}

	processItem := func(itemTokens []token) {
		if len(itemTokens) == 0 {
			return
		}
		eofPos := itemTokens[len(itemTokens)-1].span.End
		pTokens := make([]token, len(itemTokens)+1)
		copy(pTokens, itemTokens)
		pTokens[len(itemTokens)] = token{kind: tokEOF, span: Span{Start: eofPos, End: eofPos}}
		p := &parser{tokens: pTokens, limits: limits}
		item, err := p.parseSelectItem()
		if err == nil && p.cur().kind == tokEOF {
			if item.star || item.alias == "" {
				return
			}
			quoted := itemTokens[len(itemTokens)-1].kind == tokQuotedIdent
			var hasAgg, hasWin, ungroupable bool
			if tc != nil {
				tc.hasAggregate, tc.hasWindow = false, false
				if te, checkErr := tc.checkExpr(item.expr); checkErr == nil {
					hasAgg, hasWin = tc.hasAggregate, tc.hasWindow
					ungroupable = te.valType() == TypeDuration
				} else {
					hasAgg, hasWin, ungroupable = classifyASTExpr(item.expr)
				}
			} else {
				hasAgg, hasWin, ungroupable = classifyASTExpr(item.expr)
			}
			recordAlias(completionSelectAlias{
				name:         item.alias,
				canon:        canonicalIdent(item.alias),
				quoted:       quoted,
				hasAggregate: hasAgg,
				hasWindow:    hasWin,
				ungroupable:  ungroupable,
			})
			return
		}

		// Fallback for a mid-edit projection item with an explicit trailing AS <alias>.
		if len(itemTokens) >= 3 && itemTokens[len(itemTokens)-2].kind == tokAs {
			last := itemTokens[len(itemTokens)-1]
			if last.kind == tokIdent || last.kind == tokQuotedIdent {
				hasAgg, hasWin := classifyTokenExpr(itemTokens[:len(itemTokens)-2])
				recordAlias(completionSelectAlias{
					name:         last.lit,
					canon:        canonicalIdent(last.lit),
					quoted:       last.kind == tokQuotedIdent,
					hasAggregate: hasAgg,
					hasWindow:    hasWin,
				})
			}
		}
	}

	itemStart := start
	depth = 0
	for i := start; i < end; i++ {
		switch tokens[i].kind {
		case tokLParen:
			depth++
		case tokRParen:
			if depth > 0 {
				depth--
			}
		case tokComma:
			if depth == 0 {
				processItem(tokens[itemStart:i])
				itemStart = i + 1
			}
		}
	}
	processItem(tokens[itemStart:end])
	return aliases
}

func (info *completionQueryInfo) sourceFieldMatchCount(canon string) int {
	if len(info.sources) == 0 {
		if es := builtinRegistry.entities[EntitySessions]; es != nil {
			if _, ok := es.fieldIndex[canon]; ok {
				return 1
			}
		}
		return 0
	}
	matches := 0
	for _, src := range info.sources {
		if _, ok := src.entity.fieldIndex[canon]; ok {
			matches++
		}
	}
	return matches
}

// selectAliasEligibleForClause mirrors typeChecker alias resolution rules:
//   - Ambiguous aliases are rejected in every clause (ERR_AMBIGUOUS_ALIAS).
//   - GROUP BY rejects aggregate (ERR_AGGREGATE_IN_GROUP_BY), window
//     (ERR_WINDOW_IN_GROUP_BY), duration (ERR_UNGROUPABLE_TYPE), and aliases
//     shadowed by source fields (column-first / ERR_AMBIGUOUS_FIELD).
//   - HAVING rejects window aliases (ERR_WINDOW_IN_HAVING).
//   - QUALIFY and ORDER BY accept all unambiguous SELECT aliases.
func selectAliasEligibleForClause(alias completionSelectAlias, clause string, info *completionQueryInfo) bool {
	if alias.ambiguous {
		return false
	}
	switch clause {
	case "group_by":
		if alias.hasAggregate || alias.hasWindow || alias.ungroupable {
			return false
		}
		return info.sourceFieldMatchCount(alias.canon) == 0
	case "having_expr":
		return !alias.hasWindow
	case "qualify_expr", "order_by":
		return true
	default:
		return false
	}
}

func appendSelectAliasCandidates(cands []CompletionCandidate, info *completionQueryInfo, clause string) []CompletionCandidate {
	if len(info.selectAliases) == 0 {
		return cands
	}
	seen := make(map[string]bool, len(cands))
	for _, c := range cands {
		seen[c.Label] = true
	}
	for _, alias := range info.selectAliases {
		if !selectAliasEligibleForClause(alias, clause, info) {
			continue
		}
		formatted := quoteCompletionIdent(alias.name, alias.quoted)
		if seen[formatted] {
			continue
		}
		seen[formatted] = true
		cands = append(cands, CompletionCandidate{
			Label:       formatted,
			InsertText:  formatted,
			Kind:        CompField,
			Detail:      "alias",
			Description: "SELECT projection alias.",
		})
	}
	return cands
}

func (info *completionQueryInfo) resolveQualifier(qual string) *entitySchema {
	for _, src := range info.sources {
		if src.aliased && src.alias == qual {
			return src.entity
		}
		if !src.aliased && src.entity.spec.Name == qual {
			return src.entity
		}
	}
	if len(info.sources) == 0 || (len(info.sources) == 1 && !info.sources[0].aliased) {
		if direct := builtinRegistry.entities[qual]; direct != nil {
			return direct
		}
	}
	return nil
}

func computeContextualCandidates(before []token, info *completionQueryInfo, inString bool) (string, []CompletionCandidate) {
	if len(before) == 0 {
		if inString {
			return "string", nil
		}
		return "statement", []CompletionCandidate{
			{Label: "CREATE", InsertText: "CREATE", Kind: CompKeyword, Description: "Preview creating a live local parent Location."},
			{Label: "DELETE", InsertText: "DELETE", Kind: CompKeyword, Description: "Preview removal of stopped Session or unused closed Location records from local AX history."},
			{Label: "SELECT", InsertText: "SELECT", Kind: CompKeyword, Description: "Query core tables and built-in read-only views."},
			{Label: "WITH", InsertText: "WITH", Kind: CompKeyword, Description: "Name a common table expression for a SELECT query."},
			{Label: "UPDATE", InsertText: "UPDATE", Kind: CompKeyword, Description: "Preview session status, metadata, or location updates."},
		}
	}

	// Qualified column access: <qualifier>.<prefix>
	if !inString && len(before) >= 2 && before[len(before)-1].kind == tokDot {
		qualTok := before[len(before)-2]
		if qualTok.kind == tokIdent || qualTok.kind == tokQuotedIdent {
			qual := canonicalIdent(qualTok.lit)
			if es := info.resolveQualifier(qual); es != nil {
				// Scope suggestions to the qualifier even before FROM is typed.
				info.entity = es
				cands := fieldCandidates(es, false, info.stmtKind == StmtUpdate)
				if currentClause(before) == "select_list" {
					cands = append(cands, CompletionCandidate{Label: "*", InsertText: "*", Kind: CompOperator, Description: "All fields of " + es.spec.Name + "."})
				}
				return "qualified_field", cands
			}
			return "qualified_field", nil
		}
	}

	state := analyzeClause(before)
	clause := state.clause
	parenDepth := state.parenDepth
	setField := state.activeSetField
	assignedSetFields := state.assignedSetFields

	// Inside a string literal: only complete allowed values for SET status = '...'
	if inString {
		if clause == "set_value" && setField != "" {
			es := info.entity
			if es == nil {
				es = builtinRegistry.entities[EntitySessions]
			}
			return "set_value", allowedValueCandidates(es, setField, true)
		}
		return "string", nil
	}

	last := before[len(before)-1]
	var prev token
	if len(before) >= 2 {
		prev = before[len(before)-2]
	}

	// Handle immediate keyword continuations.
	if last.kind == tokSemi {
		return "statement_end", nil
	}
	if last.kind == tokAs {
		return "alias", nil
	}
	if last.kind == tokInner {
		return "join", []CompletionCandidate{
			{Label: "JOIN", InsertText: "JOIN", Kind: CompKeyword, Description: "Inner equi-join with another table or view."},
		}
	}
	if last.kind == tokLeft {
		return "join", []CompletionCandidate{
			{Label: "JOIN", InsertText: "JOIN", Kind: CompKeyword, Description: "Left outer equi-join preserving unmatched left rows."},
			{Label: "OUTER JOIN", InsertText: "OUTER JOIN", Kind: CompKeyword, Description: "Left outer equi-join preserving unmatched left rows."},
		}
	}
	if last.kind == tokOuter {
		return "join", []CompletionCandidate{
			{Label: "JOIN", InsertText: "JOIN", Kind: CompKeyword, Description: "Left outer equi-join preserving unmatched left rows."},
		}
	}
	if last.kind == tokOrder {
		return "order_by", []CompletionCandidate{
			{Label: "BY", InsertText: "BY", Kind: CompKeyword, Description: "Specify sort columns."},
		}
	}
	if last.kind == tokPartition {
		return "window_spec", []CompletionCandidate{
			{Label: "BY", InsertText: "BY", Kind: CompKeyword, Description: "Partition window rows by expression."},
		}
	}
	if last.kind == tokOver {
		return "window_spec", []CompletionCandidate{
			{Label: "(", InsertText: "(", Kind: CompOperator, Description: "Open window specification."},
		}
	}
	if info.stmtKind == StmtSelect && last.kind == tokIdent && strings.EqualFold(last.lit, "GROUP") &&
		(clause == "after_from" || clause == "where_expr" || clause == "join_on" || clause == "group_by_pending") {
		return "group_by", []CompletionCandidate{
			{Label: "BY", InsertText: "BY", Kind: CompKeyword, Description: "Group rows by one or more expressions."},
		}
	}
	if last.kind == tokEscape {
		return "like_escape", []CompletionCandidate{
			{Label: `'\'`, InsertText: `'\'`, Kind: CompValue, Description: "Backslash escape character for quoted LIKE/ILIKE wildcards."},
		}
	}
	if last.kind == tokIs {
		return "where_expr", []CompletionCandidate{
			{Label: "NULL", InsertText: "NULL", Kind: CompKeyword, Description: "Test for NULL."},
			{Label: "NOT NULL", InsertText: "NOT NULL", Kind: CompKeyword, Description: "Test for non-NULL."},
			{Label: "TRUE", InsertText: "TRUE", Kind: CompKeyword, Description: "Test for boolean TRUE."},
			{Label: "FALSE", InsertText: "FALSE", Kind: CompKeyword, Description: "Test for boolean FALSE."},
		}
	}
	if prev.kind == tokIs && last.kind == tokNot {
		return "where_expr", []CompletionCandidate{
			{Label: "NULL", InsertText: "NULL", Kind: CompKeyword, Description: "Test for non-NULL."},
			{Label: "TRUE", InsertText: "TRUE", Kind: CompKeyword, Description: "Test for not TRUE."},
			{Label: "FALSE", InsertText: "FALSE", Kind: CompKeyword, Description: "Test for not FALSE."},
		}
	}
	if (clause == "order_by" || state.inOverOrder) && last.kind == tokIdent && strings.EqualFold(last.lit, "NULLS") {
		return "order_by", []CompletionCandidate{
			{Label: "FIRST", InsertText: "FIRST", Kind: CompKeyword, Description: "Sort NULL values first."},
			{Label: "LAST", InsertText: "LAST", Kind: CompKeyword, Description: "Sort NULL values last."},
		}
	}

	targetEntity := info.entity
	if targetEntity == nil {
		targetEntity = builtinRegistry.entities[EntitySessions]
	}

	// Inside OVER (...) window specification.
	if state.inOver {
		if prev.kind == tokOver && last.kind == tokLParen {
			return "window_spec", []CompletionCandidate{
				{Label: "PARTITION BY", InsertText: "PARTITION BY ", Kind: CompKeyword, Description: "Partition rows before ranking."},
				{Label: "ORDER BY", InsertText: "ORDER BY ", Kind: CompKeyword, Description: "Order rows within each partition."},
			}
		}
		if state.inOverOrder {
			if expectsExprOperand(last) {
				cands := multiSourceFieldCandidates(info, targetEntity, false)
				cands = append(cands, functionCandidates(true, false)...)
				return "window_spec", cands
			}
			if last.kind == tokIdent && (strings.EqualFold(last.lit, "ASC") || strings.EqualFold(last.lit, "DESC")) {
				return "window_spec", []CompletionCandidate{
					{Label: "NULLS FIRST", InsertText: "NULLS FIRST", Kind: CompKeyword, Description: "Sort NULL values first."},
					{Label: "NULLS LAST", InsertText: "NULLS LAST", Kind: CompKeyword, Description: "Sort NULL values last."},
				}
			}
			return "window_spec", []CompletionCandidate{
				{Label: "ASC", InsertText: "ASC", Kind: CompKeyword, Description: "Ascending order."},
				{Label: "DESC", InsertText: "DESC", Kind: CompKeyword, Description: "Descending order."},
				{Label: "NULLS FIRST", InsertText: "NULLS FIRST", Kind: CompKeyword, Description: "Sort NULL values first."},
				{Label: "NULLS LAST", InsertText: "NULLS LAST", Kind: CompKeyword, Description: "Sort NULL values last."},
			}
		}
		if state.inOverPartition {
			if expectsExprOperand(last) {
				cands := multiSourceFieldCandidates(info, targetEntity, false)
				cands = append(cands, functionCandidates(true, false)...)
				return "window_spec", cands
			}
			return "window_spec", []CompletionCandidate{
				{Label: "ORDER BY", InsertText: "ORDER BY ", Kind: CompKeyword, Description: "Order rows within each partition."},
			}
		}
	}

	switch clause {
	case "create_target":
		return "create_target", []CompletionCandidate{
			{Label: "LOCATION", InsertText: "LOCATION", Kind: CompKeyword, Description: "Create a live local parent Location."},
		}

	case "create_name":
		return "create_name", nil

	case "create_done":
		return "clause", []CompletionCandidate{
			{Label: "ON", InsertText: "ON", Kind: CompKeyword, Description: "Target a configured remote host (e.g. ON 'host')."},
		}

	case "create_on_host":
		return "target_host", nil

	case "create_on_done":
		return "statement_end", nil

	case "delete_from":
		return clause, []CompletionCandidate{{Label: "FROM", InsertText: "FROM", Kind: CompKeyword}}
	case "from_entity", "join_entity":
		candidates := entityCandidates(false)
		if info.stmtKind == StmtDelete {
			candidates = slices.DeleteFunc(candidates, func(c CompletionCandidate) bool {
				return c.Label != EntitySessions && c.Label != EntityLocations
			})
		}
		return clause, candidates

	case "update_entity":
		return "update_entity", entityCandidates(true)

	case "after_from":
		if info.stmtKind == StmtDelete {
			return clause, []CompletionCandidate{{Label: "WHERE", InsertText: "WHERE", Kind: CompKeyword, Description: "Require literal id equality or IN list."}}
		}
		cands := appendLimitOffsetCandidates([]CompletionCandidate{
			{Label: "JOIN", InsertText: "JOIN", Kind: CompKeyword, Description: "Inner equi-join with another table or view."},
			{Label: "INNER JOIN", InsertText: "INNER JOIN", Kind: CompKeyword, Description: "Inner equi-join with another table or view."},
			{Label: "LEFT JOIN", InsertText: "LEFT JOIN", Kind: CompKeyword, Description: "Left outer equi-join preserving unmatched left rows."},
			{Label: "WHERE", InsertText: "WHERE", Kind: CompKeyword, Description: "Filter rows with a boolean predicate."},
			{Label: "GROUP BY", InsertText: "GROUP BY", Kind: CompKeyword, Description: "Group rows and compute aggregates."},
			{Label: "QUALIFY", InsertText: "QUALIFY", Kind: CompKeyword, Description: "Filter rows using window function results."},
			{Label: "ORDER BY", InsertText: "ORDER BY", Kind: CompKeyword, Description: "Sort matching rows."},
		}, StmtSelect)
		if info.tableAlias == "" {
			cands = append(cands, CompletionCandidate{Label: "AS", InsertText: "AS", Kind: CompKeyword, Description: "Assign a table alias."})
		}
		return "clause", cands

	case "after_join_entity":
		cands := []CompletionCandidate{
			{Label: "ON", InsertText: "ON", Kind: CompKeyword, Description: "Specify JOIN equality predicate."},
		}
		if !state.lastJoinAliased {
			cands = append(cands, CompletionCandidate{Label: "AS", InsertText: "AS", Kind: CompKeyword, Description: "Assign a join table alias."})
		}
		return "clause", cands

	case "join_on":
		if expectsExprOperand(last) || (last.kind == tokIdent && strings.EqualFold(last.lit, "ON")) {
			cands := multiSourceFieldCandidates(info, targetEntity, false)
			cands = append(cands, functionCandidates(false, false)...)
			cands = append(cands,
				CompletionCandidate{Label: "NOT", InsertText: "NOT", Kind: CompKeyword},
				CompletionCandidate{Label: "TRUE", InsertText: "TRUE", Kind: CompKeyword},
				CompletionCandidate{Label: "FALSE", InsertText: "FALSE", Kind: CompKeyword},
				CompletionCandidate{Label: "NULL", InsertText: "NULL", Kind: CompKeyword},
			)
			return "join_on", cands
		}
		cands := appendLikeEscapeCandidate(operatorCandidates(), before)
		if parenDepth == 0 {
			cands = append(cands,
				CompletionCandidate{Label: "JOIN", InsertText: "JOIN", Kind: CompKeyword, Description: "Add another inner equi-join."},
				CompletionCandidate{Label: "INNER JOIN", InsertText: "INNER JOIN", Kind: CompKeyword, Description: "Add another inner equi-join."},
				CompletionCandidate{Label: "LEFT JOIN", InsertText: "LEFT JOIN", Kind: CompKeyword, Description: "Add another left outer equi-join."},
				CompletionCandidate{Label: "WHERE", InsertText: "WHERE", Kind: CompKeyword, Description: "Filter joined rows."},
				CompletionCandidate{Label: "GROUP BY", InsertText: "GROUP BY", Kind: CompKeyword, Description: "Group rows and compute aggregates."},
				CompletionCandidate{Label: "QUALIFY", InsertText: "QUALIFY", Kind: CompKeyword, Description: "Filter rows using window function results."},
				CompletionCandidate{Label: "ORDER BY", InsertText: "ORDER BY", Kind: CompKeyword, Description: "Sort matching rows."},
			)
			cands = appendLimitOffsetCandidates(cands, StmtSelect)
		}
		return "join_on", cands

	case "after_update_entity":
		cands := []CompletionCandidate{
			{Label: "SET", InsertText: "SET", Kind: CompKeyword, Description: "Assign target field values."},
		}
		if info.tableAlias == "" {
			cands = append(cands, CompletionCandidate{Label: "AS", InsertText: "AS", Kind: CompKeyword, Description: "Assign a table alias."})
		}
		return "clause", cands

	case "set_field":
		if len(assignedSetFields) > 0 {
			if assignedSetFields[SessionFieldLocation] || assignedSetFields[SessionFieldStatus] {
				return "set_field", nil
			}
			var cands []CompletionCandidate
			for _, f := range targetEntity.spec.Fields {
				if !f.Updatable || f.Name == SessionFieldStatus || f.Name == SessionFieldLocation || assignedSetFields[f.Name] {
					continue
				}
				cands = append(cands, CompletionCandidate{
					Label:       f.Name,
					InsertText:  f.Name,
					Kind:        CompField,
					Detail:      string(f.Type),
					Description: f.Description,
				})
			}
			return "set_field", cands
		}
		return "set_field", fieldCandidates(targetEntity, true, true)

	case "after_set_field":
		return "set_field", []CompletionCandidate{
			{Label: "=", InsertText: "=", Kind: CompOperator, Description: "Assign value."},
		}

	case "set_value":
		return "set_value", allowedValueCandidates(targetEntity, setField, false)

	case "after_set_value":
		cands := []CompletionCandidate{
			{Label: "ON", InsertText: "ON", Kind: CompKeyword, Description: "Target a configured remote host (e.g. ON 'host')."},
		}
		if setField == SessionFieldLocation {
			cands = append(cands,
				CompletionCandidate{Label: "WHERE", InsertText: "WHERE", Kind: CompKeyword, Description: "Optional predicate selecting sessions to place."},
				CompletionCandidate{Label: "ORDER BY", InsertText: "ORDER BY", Kind: CompKeyword, Description: "Sort sessions deterministically before LIMIT."},
			)
			return "clause", cands
		}
		cands = append(cands, CompletionCandidate{Label: "WHERE", InsertText: "WHERE", Kind: CompKeyword, Description: "Required predicate selecting sessions to update."})
		return "clause", cands

	case "update_on_host":
		return "target_host", nil

	case "after_update_on_host":
		if setField == SessionFieldLocation {
			return "clause", []CompletionCandidate{
				{Label: "WHERE", InsertText: "WHERE", Kind: CompKeyword, Description: "Optional predicate selecting sessions to place."},
				{Label: "ORDER BY", InsertText: "ORDER BY", Kind: CompKeyword, Description: "Sort sessions deterministically before LIMIT."},
			}
		}
		return "clause", []CompletionCandidate{
			{Label: "WHERE", InsertText: "WHERE", Kind: CompKeyword, Description: "Required predicate selecting sessions to update."},
		}

	case "select_list":
		if expectsExprOperand(last) {
			cands := multiSourceFieldCandidates(info, targetEntity, false)
			cands = append(cands, functionCandidates(true, true)...)
			if last.kind == tokSelect {
				cands = append(cands, CompletionCandidate{Label: "DISTINCT", InsertText: "DISTINCT", Kind: CompKeyword, Description: "Return each projected row once."})
			}
			if last.kind == tokSelect || last.kind == tokDistinct || last.kind == tokComma {
				cands = append(cands, CompletionCandidate{Label: "*", InsertText: "*", Kind: CompOperator, Description: "Project all entity fields."})
			}
			cands = append(cands,
				CompletionCandidate{Label: "TRUE", InsertText: "TRUE", Kind: CompKeyword},
				CompletionCandidate{Label: "FALSE", InsertText: "FALSE", Kind: CompKeyword},
				CompletionCandidate{Label: "NULL", InsertText: "NULL", Kind: CompKeyword},
				CompletionCandidate{Label: "NOT", InsertText: "NOT", Kind: CompKeyword},
			)
			return "select_list", cands
		}
		cands := appendLikeEscapeCandidate([]CompletionCandidate{
			{Label: "FROM", InsertText: "FROM", Kind: CompKeyword, Description: "Specify target entity."},
			{Label: "AS", InsertText: "AS", Kind: CompKeyword, Description: "Assign a column alias."},
		}, before)
		return "select_list", cands

	case "where_expr":
		if expectsExprOperand(last) {
			cands := multiSourceFieldCandidates(info, targetEntity, info.stmtKind == StmtUpdate)
			cands = append(cands, functionCandidates(false, false)...)
			cands = append(cands,
				CompletionCandidate{Label: "NOT", InsertText: "NOT", Kind: CompKeyword},
				CompletionCandidate{Label: "TRUE", InsertText: "TRUE", Kind: CompKeyword},
				CompletionCandidate{Label: "FALSE", InsertText: "FALSE", Kind: CompKeyword},
				CompletionCandidate{Label: "NULL", InsertText: "NULL", Kind: CompKeyword},
			)
			return "where_expr", cands
		}
		cands := appendLikeEscapeCandidate(operatorCandidates(), before)
		if parenDepth == 0 {
			if info.stmtKind == StmtSelect {
				cands = append(cands,
					CompletionCandidate{Label: "GROUP BY", InsertText: "GROUP BY", Kind: CompKeyword, Description: "Group rows and compute aggregates."},
					CompletionCandidate{Label: "QUALIFY", InsertText: "QUALIFY", Kind: CompKeyword, Description: "Filter rows using window function results."},
					CompletionCandidate{Label: "ORDER BY", InsertText: "ORDER BY", Kind: CompKeyword, Description: "Sort matching rows."},
				)
				cands = appendLimitOffsetCandidates(cands, StmtSelect)
			} else if info.stmtKind == StmtUpdate && setField == SessionFieldLocation {
				cands = append(cands,
					CompletionCandidate{Label: "ORDER BY", InsertText: "ORDER BY", Kind: CompKeyword, Description: "Sort matching sessions deterministically before LIMIT."},
				)
			}
		}
		return "where_expr", cands

	case "group_by":
		if expectsExprOperand(last) {
			cands := multiSourceFieldCandidates(info, targetEntity, false)
			cands = appendSelectAliasCandidates(cands, info, "group_by")
			cands = append(cands, functionCandidates(false, false)...)
			return "group_by", cands
		}
		if parenDepth == 0 {
			cands := []CompletionCandidate{
				{Label: "HAVING", InsertText: "HAVING", Kind: CompKeyword, Description: "Filter grouped rows using aggregate predicates."},
				{Label: "QUALIFY", InsertText: "QUALIFY", Kind: CompKeyword, Description: "Filter rows using window function results."},
				{Label: "ORDER BY", InsertText: "ORDER BY", Kind: CompKeyword, Description: "Sort grouped rows."},
			}
			return "group_by", appendLimitOffsetCandidates(cands, StmtSelect)
		}
		return "group_by", operatorCandidates()

	case "having_expr":
		if expectsExprOperand(last) {
			cands := multiSourceFieldCandidates(info, targetEntity, false)
			cands = appendSelectAliasCandidates(cands, info, "having_expr")
			cands = append(cands, functionCandidates(true, false)...)
			cands = append(cands,
				CompletionCandidate{Label: "NOT", InsertText: "NOT", Kind: CompKeyword},
				CompletionCandidate{Label: "TRUE", InsertText: "TRUE", Kind: CompKeyword},
				CompletionCandidate{Label: "FALSE", InsertText: "FALSE", Kind: CompKeyword},
				CompletionCandidate{Label: "NULL", InsertText: "NULL", Kind: CompKeyword},
			)
			return "having_expr", cands
		}
		cands := appendLikeEscapeCandidate(operatorCandidates(), before)
		if parenDepth == 0 {
			cands = append(cands,
				CompletionCandidate{Label: "QUALIFY", InsertText: "QUALIFY", Kind: CompKeyword, Description: "Filter rows using window function results."},
				CompletionCandidate{Label: "ORDER BY", InsertText: "ORDER BY", Kind: CompKeyword, Description: "Sort matching rows."},
			)
			cands = appendLimitOffsetCandidates(cands, StmtSelect)
		}
		return "having_expr", cands

	case "qualify_expr":
		if expectsExprOperand(last) {
			cands := multiSourceFieldCandidates(info, targetEntity, false)
			cands = appendSelectAliasCandidates(cands, info, "qualify_expr")
			cands = append(cands, functionCandidates(true, true)...)
			cands = append(cands,
				CompletionCandidate{Label: "NOT", InsertText: "NOT", Kind: CompKeyword},
				CompletionCandidate{Label: "TRUE", InsertText: "TRUE", Kind: CompKeyword},
				CompletionCandidate{Label: "FALSE", InsertText: "FALSE", Kind: CompKeyword},
				CompletionCandidate{Label: "NULL", InsertText: "NULL", Kind: CompKeyword},
			)
			return "qualify_expr", cands
		}
		cands := appendLikeEscapeCandidate(operatorCandidates(), before)
		if parenDepth == 0 {
			cands = append(cands,
				CompletionCandidate{Label: "ORDER BY", InsertText: "ORDER BY", Kind: CompKeyword, Description: "Sort matching rows."},
			)
			cands = appendLimitOffsetCandidates(cands, StmtSelect)
		}
		return "qualify_expr", cands

	case "order_by":
		if expectsExprOperand(last) {
			cands := multiSourceFieldCandidates(info, targetEntity, info.stmtKind == StmtUpdate)
			cands = appendSelectAliasCandidates(cands, info, "order_by")
			cands = append(cands, functionCandidates(info.stmtKind == StmtSelect, info.stmtKind == StmtSelect)...)
			return "order_by", cands
		}
		if last.kind == tokIdent && (strings.EqualFold(last.lit, "FIRST") || strings.EqualFold(last.lit, "LAST")) &&
			prev.kind == tokIdent && strings.EqualFold(prev.lit, "NULLS") {
			return "order_by", appendLimitOffsetCandidates(nil, info.stmtKind)
		}
		if last.kind == tokIdent && (strings.EqualFold(last.lit, "ASC") || strings.EqualFold(last.lit, "DESC")) {
			cands := []CompletionCandidate{
				{Label: "NULLS FIRST", InsertText: "NULLS FIRST", Kind: CompKeyword, Description: "Sort NULL values first."},
				{Label: "NULLS LAST", InsertText: "NULLS LAST", Kind: CompKeyword, Description: "Sort NULL values last."},
			}
			return "order_by", appendLimitOffsetCandidates(cands, info.stmtKind)
		}
		cands := []CompletionCandidate{
			{Label: "ASC", InsertText: "ASC", Kind: CompKeyword, Description: "Ascending order."},
			{Label: "DESC", InsertText: "DESC", Kind: CompKeyword, Description: "Descending order."},
			{Label: "NULLS FIRST", InsertText: "NULLS FIRST", Kind: CompKeyword, Description: "Sort NULL values first."},
			{Label: "NULLS LAST", InsertText: "NULLS LAST", Kind: CompKeyword, Description: "Sort NULL values last."},
		}
		return "order_by", appendLimitOffsetCandidates(cands, info.stmtKind)

	case "limit":
		if last.kind == tokInt && info.stmtKind == StmtSelect {
			return "clause", []CompletionCandidate{
				{Label: "OFFSET", InsertText: "OFFSET", Kind: CompKeyword, Description: "Skip leading rows."},
			}
		}
		return "limit", nil

	case "offset":
		if last.kind == tokInt {
			return "clause", []CompletionCandidate{
				{Label: "LIMIT", InsertText: "LIMIT", Kind: CompKeyword, Description: "Limit returned rows."},
			}
		}
		return "offset", nil
	}

	return "clause", nil
}

func appendLimitOffsetCandidates(cands []CompletionCandidate, stmtKind StatementKind) []CompletionCandidate {
	cands = append(cands, CompletionCandidate{
		Label:       "LIMIT",
		InsertText:  "LIMIT",
		Kind:        CompKeyword,
		Description: "Limit matched rows.",
	})
	if stmtKind == StmtSelect {
		cands = append(cands, CompletionCandidate{
			Label:       "OFFSET",
			InsertText:  "OFFSET",
			Kind:        CompKeyword,
			Description: "Skip leading rows.",
		})
	}
	return cands
}

type clauseState struct {
	clause            string
	parenDepth        int
	activeSetField    string
	assignedSetFields map[string]bool
	lastJoinAliased   bool
	inOver            bool
	inOverPartition   bool
	inOverOrder       bool
}

func currentClause(tokens []token) string {
	return analyzeClause(tokens).clause
}

func analyzeClause(tokens []token) clauseState {
	if len(tokens) == 0 {
		return clauseState{clause: "statement"}
	}
	var st clauseState
	stmtKind := StatementKind("")
	if tokens[0].kind == tokSelect {
		stmtKind = StmtSelect
		st.clause = "select_list"
	} else if tokens[0].kind == tokUpdate {
		stmtKind = StmtUpdate
		st.clause = "update_entity"
	} else if tokens[0].kind == tokCreate {
		stmtKind = StmtCreate
		st.clause = "create_target"
	}

	overDepth := 0
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if tok.kind == tokLParen {
			st.parenDepth++
			if i > 0 && tokens[i-1].kind == tokOver {
				st.inOver = true
				overDepth = st.parenDepth
				st.inOverPartition = false
				st.inOverOrder = false
			}
			continue
		}
		if tok.kind == tokRParen {
			if st.inOver && st.parenDepth == overDepth {
				st.inOver = false
				st.inOverPartition = false
				st.inOverOrder = false
				overDepth = 0
			}
			if st.parenDepth > 0 {
				st.parenDepth--
			}
			continue
		}
		if st.inOver && st.parenDepth == overDepth {
			switch tok.kind {
			case tokPartition:
				st.inOverPartition = true
				st.inOverOrder = false
			case tokOrder:
				st.inOverOrder = true
				st.inOverPartition = false
			}
			continue
		}
		if st.parenDepth > 0 {
			continue
		}

		switch tok.kind {
		case tokSelect:
			st.clause = "select_list"
		case tokFrom:
			st.clause = "from_entity"
		case tokJoin:
			st.clause = "join_entity"
			st.lastJoinAliased = false
		case tokUpdate:
			st.clause = "update_entity"
		case tokDelete:
			st.clause = "delete_from"
		case tokCreate:
			st.clause = "create_target"
		case tokSet:
			st.clause = "set_field"
			st.activeSetField = ""
			st.assignedSetFields = nil
		case tokWhere:
			st.clause = "where_expr"
		case tokHaving:
			st.clause = "having_expr"
		case tokQualify:
			st.clause = "qualify_expr"
		case tokOrder:
			st.clause = "order_by"
		case tokBy:
			if st.clause == "group_by_pending" {
				st.clause = "group_by"
			} else if st.clause != "group_by" {
				st.clause = "order_by"
			}
		case tokLimit:
			st.clause = "limit"
		case tokOffset:
			st.clause = "offset"
		case tokComma:
			if st.clause == "after_set_value" {
				if st.activeSetField != "" {
					if st.assignedSetFields == nil {
						st.assignedSetFields = make(map[string]bool)
					}
					st.assignedSetFields[st.activeSetField] = true
				}
				st.clause = "set_field"
				st.activeSetField = ""
			}
		case tokEq:
			if st.clause == "after_set_field" {
				st.clause = "set_value"
			}
		default:
			if stmtKind == StmtSelect && tok.kind == tokIdent && strings.EqualFold(tok.lit, "GROUP") &&
				(st.clause == "after_from" || st.clause == "where_expr" || st.clause == "join_on" ||
					(i+1 < len(tokens) && tokens[i+1].kind == tokBy)) {
				st.clause = "group_by_pending"
				continue
			}
			switch st.clause {
			case "create_target":
				if tok.kind == tokIdent && strings.EqualFold(tok.lit, "LOCATION") {
					st.clause = "create_name"
				}
			case "create_name":
				if tok.kind == tokString {
					st.clause = "create_done"
				}
			case "create_done":
				if tok.kind == tokIdent && strings.EqualFold(tok.lit, "ON") {
					st.clause = "create_on_host"
				}
			case "create_on_host":
				if tok.kind == tokString {
					st.clause = "create_on_done"
				}
			case "from_entity":
				if tok.kind == tokIdent || tok.kind == tokQuotedIdent {
					st.clause = "after_from"
				}
			case "join_entity":
				if tok.kind == tokIdent || tok.kind == tokQuotedIdent {
					st.clause = "after_join_entity"
				}
			case "after_join_entity":
				if tok.kind == tokIdent && strings.EqualFold(tok.lit, "ON") {
					st.clause = "join_on"
				} else if tok.kind == tokIdent || tok.kind == tokQuotedIdent {
					st.lastJoinAliased = true
				}
			case "update_entity":
				if tok.kind == tokIdent || tok.kind == tokQuotedIdent {
					st.clause = "after_update_entity"
				}
			case "set_field":
				if tok.kind == tokIdent || tok.kind == tokQuotedIdent {
					st.activeSetField = canonicalIdent(tok.lit)
					st.clause = "after_set_field"
				}
			case "set_value":
				if tok.kind == tokString || tok.kind == tokInt || tok.kind == tokFloat || tok.kind == tokTrue || tok.kind == tokFalse || tok.kind == tokNull || tok.kind == tokIdent {
					st.clause = "after_set_value"
				}
			case "after_set_value":
				if tok.kind == tokIdent && strings.EqualFold(tok.lit, "ON") {
					st.clause = "update_on_host"
				}
			case "update_on_host":
				if tok.kind == tokString {
					st.clause = "after_update_on_host"
				}
			}
		}
	}

	return st
}

func expectsExprOperand(last token) bool {
	switch last.kind {
	case tokSelect, tokWhere, tokHaving, tokQualify, tokBy, tokComma, tokLParen,
		tokAnd, tokOr, tokNot, tokDistinct,
		tokEq, tokNeq, tokLt, tokLte, tokGt, tokGte,
		tokPlus, tokMinus, tokLike, tokILike, tokBetween, tokEscape:
		return true
	default:
		return false
	}
}

func entityCandidates(updateOnly bool) []CompletionCandidate {
	var out []CompletionCandidate
	for _, e := range builtinRegistry.catalog.Entities {
		if updateOnly && e.Name != EntitySessions {
			continue
		}
		detail := "entity"
		if e.View {
			detail = "read-only view"
		} else if e.ReadOnly {
			detail = "read-only entity"
		}
		out = append(out, CompletionCandidate{
			Label:       e.Name,
			InsertText:  e.Name,
			Kind:        CompEntity,
			Detail:      detail,
			Description: e.Description,
		})
	}
	return out
}

func multiSourceFieldCandidates(info *completionQueryInfo, fallback *entitySchema, excludeTranscript bool) []CompletionCandidate {
	if len(info.sources) <= 1 {
		return fieldCandidates(fallback, false, excludeTranscript)
	}
	counts := make(map[string]int, 64)
	for _, src := range info.sources {
		for _, f := range src.entity.spec.Fields {
			counts[f.Name]++
		}
	}
	var out []CompletionCandidate
	for _, src := range info.sources {
		qual := formatSourceQualifier(src)
		for i, f := range src.entity.spec.Fields {
			if excludeTranscript && src.entity.transcriptField[i] {
				continue
			}
			fieldName := quoteCompletionIdent(f.Name, false)
			label := fieldName
			if counts[f.Name] > 1 {
				label = qual + "." + fieldName
			}
			out = append(out, CompletionCandidate{
				Label:       label,
				InsertText:  label,
				Kind:        CompField,
				Detail:      string(f.Type),
				Description: f.Description,
			})
		}
	}
	return out
}

func fieldCandidates(es *entitySchema, updatableOnly, excludeTranscript bool) []CompletionCandidate {
	out := make([]CompletionCandidate, 0, len(es.spec.Fields))
	for i, f := range es.spec.Fields {
		if updatableOnly && !f.Updatable {
			continue
		}
		if excludeTranscript && es.transcriptField[i] {
			continue
		}
		out = append(out, CompletionCandidate{
			Label:       f.Name,
			InsertText:  f.Name,
			Kind:        CompField,
			Detail:      string(f.Type),
			Description: f.Description,
		})
	}
	return out
}

func allowedValueCandidates(es *entitySchema, fieldName string, inString bool) []CompletionCandidate {
	fidx, ok := es.fieldIndex[canonicalIdent(fieldName)]
	if !ok {
		return nil
	}
	f := es.spec.Fields[fidx]
	if len(f.AllowedSet) > 0 {
		out := make([]CompletionCandidate, 0, len(f.AllowedSet))
		for _, val := range f.AllowedSet {
			quoted := "'" + val + "'"
			out = append(out, CompletionCandidate{
				Label:       quoted,
				InsertText:  quoted,
				Kind:        CompValue,
				Detail:      f.Name,
				Description: "Allowed value for " + f.Name + ".",
			})
		}
		return out
	}
	if inString || !f.Updatable {
		return nil
	}
	if f.Type == TypeBool {
		return []CompletionCandidate{
			{Label: "TRUE", InsertText: "TRUE", Kind: CompValue, Detail: f.Name, Description: "Set " + f.Name + " to true."},
			{Label: "FALSE", InsertText: "FALSE", Kind: CompValue, Detail: f.Name, Description: "Set " + f.Name + " to false."},
		}
	}
	// An unplaced Session reads as NULL, but placement requires a destination.
	if f.Type == TypeString && f.Nullable && f.Name != SessionFieldLocation {
		return []CompletionCandidate{
			{Label: "NULL", InsertText: "NULL", Kind: CompKeyword, Detail: f.Name, Description: "Clear " + f.Name + "."},
		}
	}
	return nil
}

func functionCandidates(includeAggregates, includeWindows bool) []CompletionCandidate {
	out := make([]CompletionCandidate, 0, len(builtinRegistry.catalog.Functions))
	for _, fn := range builtinRegistry.catalog.Functions {
		if fn.Kind == "aggregate" && !includeAggregates {
			continue
		}
		if fn.Kind == "window" && !includeWindows {
			continue
		}
		insert := fn.Name + "("
		if fn.Name == "ROW_NUMBER" {
			insert = "ROW_NUMBER() OVER ("
		} else if strings.HasSuffix(fn.Signature, "()") {
			insert = fn.Name + "()"
		}
		out = append(out, CompletionCandidate{
			Label:       fn.Name,
			InsertText:  insert,
			Kind:        CompFunction,
			Detail:      fn.Signature,
			Description: fn.Description,
		})
	}
	return out
}

func appendLikeEscapeCandidate(cands []CompletionCandidate, before []token) []CompletionCandidate {
	if len(before) < 2 {
		return cands
	}
	last := before[len(before)-1]
	prev := before[len(before)-2]
	if last.kind == tokString && (prev.kind == tokLike || prev.kind == tokILike) {
		return append(cands, CompletionCandidate{
			Label:       "ESCAPE",
			InsertText:  `ESCAPE '\'`,
			Kind:        CompKeyword,
			Description: `Choose an escape character to match literal % or _ in a quoted LIKE/ILIKE pattern.`,
		})
	}
	return cands
}

func operatorCandidates() []CompletionCandidate {
	return []CompletionCandidate{
		{Label: "=", InsertText: "=", Kind: CompOperator, Description: "Equal to."},
		{Label: "!=", InsertText: "!=", Kind: CompOperator, Description: "Not equal to."},
		{Label: "<", InsertText: "<", Kind: CompOperator, Description: "Less than."},
		{Label: "<=", InsertText: "<=", Kind: CompOperator, Description: "Less than or equal to."},
		{Label: ">", InsertText: ">", Kind: CompOperator, Description: "Greater than."},
		{Label: ">=", InsertText: ">=", Kind: CompOperator, Description: "Greater than or equal to."},
		{Label: "AND", InsertText: "AND", Kind: CompKeyword, Description: "Logical conjunction."},
		{Label: "OR", InsertText: "OR", Kind: CompKeyword, Description: "Logical disjunction."},
		{Label: "LIKE", InsertText: "LIKE", Kind: CompOperator, Description: `SQLite ASCII-insensitive match: %term% or '%term%' with wildcards; use ESCAPE '\' for literal % and _.`},
		{Label: "NOT LIKE", InsertText: "NOT LIKE", Kind: CompOperator, Description: "Negated SQLite LIKE match (ASCII-insensitive)."},
		{Label: "ILIKE", InsertText: "ILIKE", Kind: CompOperator, Description: `Unicode case-insensitive match: %term% or '%term%' with wildcards; use ESCAPE '\' for literal % and _.`},
		{Label: "NOT ILIKE", InsertText: "NOT ILIKE", Kind: CompOperator, Description: "Negated case-insensitive ILIKE match."},
		{Label: "IN", InsertText: "IN (", Kind: CompOperator, Description: "Match against a list of values."},
		{Label: "NOT IN", InsertText: "NOT IN (", Kind: CompOperator, Description: "Exclude a list of values."},
		{Label: "BETWEEN", InsertText: "BETWEEN", Kind: CompOperator, Description: "Lower AND upper, inclusive. Earlier date first."},
		{Label: "IS NULL", InsertText: "IS NULL", Kind: CompOperator, Description: "Match NULL values."},
		{Label: "IS NOT NULL", InsertText: "IS NOT NULL", Kind: CompOperator, Description: "Match non-NULL values."},
	}
}

func filterAndRankCandidates(cands []CompletionCandidate, prefix string, inString, inQuotedIdent bool) []CompletionCandidate {
	if len(cands) == 0 {
		return nil
	}
	pLower := strings.ToLower(prefix)
	out := make([]CompletionCandidate, 0, len(cands))
	for _, c := range cands {
		if inQuotedIdent && c.Kind != CompField && c.Kind != CompEntity {
			continue
		}
		if pLower == "" {
			out = append(out, c)
			continue
		}
		target := strings.ToLower(c.Label)
		if inString {
			target = strings.Trim(target, "'")
			if strings.HasPrefix(target, pLower) {
				out = append(out, c)
			}
			continue
		}
		unquoted := strings.ToLower(unquoteCompletionTarget(c.Label))
		if inQuotedIdent {
			if strings.HasPrefix(unquoted, pLower) {
				out = append(out, c)
			}
			continue
		}
		if strings.HasPrefix(target, pLower) || ((c.Kind == CompField || c.Kind == CompEntity) && strings.HasPrefix(unquoted, pLower)) {
			out = append(out, c)
		}
	}

	kindPriority := func(k CompletionKind) int {
		switch k {
		case CompValue:
			return 0
		case CompEntity:
			return 1
		case CompField:
			return 2
		case CompFunction:
			return 3
		case CompOperator:
			return 4
		case CompKeyword:
			return 5
		default:
			return 6
		}
	}

	matchKey := func(label string) string {
		if inString {
			return strings.Trim(strings.ToLower(label), "'")
		}
		return strings.ToLower(unquoteCompletionTarget(label))
	}

	slices.SortFunc(out, func(a, b CompletionCandidate) int {
		if pLower != "" {
			aExact := matchKey(a.Label) == pLower
			bExact := matchKey(b.Label) == pLower
			if aExact != bExact {
				if aExact {
					return -1
				}
				return 1
			}
		}
		if kp := cmp.Compare(kindPriority(a.Kind), kindPriority(b.Kind)); kp != 0 {
			return kp
		}
		return cmp.Compare(a.Label, b.Label)
	})

	return out
}
