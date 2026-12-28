package axql

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

func quoteID(s string) string   { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
func quoteText(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
func word(t token, w string) bool {
	return t.kind != tokQuotedIdent && t.kind != tokString && strings.EqualFold(t.raw, w)
}
func at(ts []token, i int) token {
	if i < 0 || i >= len(ts) {
		return token{kind: tokEOF}
	}
	return ts[i]
}
func ident(t token) bool { return t.kind == tokIdent || t.kind == tokQuotedIdent }
func joined(ts []token) string {
	var b strings.Builder
	for i, t := range ts {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(t.raw)
	}
	return b.String()
}

// LegacyLikeRisk flags saved patterns whose old literal interpretation can
// broaden a match. SQL comments, strings containing SQL and ESCAPE clauses are
// not patterns. Nonliteral expressions are conservatively flagged.
func LegacyLikeRisk(input string) bool {
	ts, err := lexWithMode(input, MaxScriptBytes, MaxScriptBytes, lexScript)
	if err != nil {
		return true
	}
	for i, t := range ts {
		if t.kind != tokLike && t.kind != tokILike {
			continue
		}
		p := at(ts, i+1)
		if p.kind == tokLikePattern || p.kind == tokNull || at(ts, i+2).kind == tokEscape {
			continue
		}
		if p.kind != tokString || strings.ContainsAny(p.lit, "%_") {
			return true
		}
	}
	return false
}
func splitTerms(ts []token) [][]token {
	var terms [][]token
	start, depth := 0, 0
	for i, t := range ts {
		switch t.kind {
		case tokLParen:
			depth++
		case tokRParen:
			depth--
		case tokComma:
			if depth == 0 {
				terms = append(terms, ts[start:i])
				start = i + 1
			}
		}
	}
	return append(terms, ts[start:])
}
func closeParen(ts []token, start int) int {
	depth := 0
	for i := start; i < len(ts); i++ {
		switch ts[i].kind {
		case tokLParen:
			depth++
		case tokRParen:
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return len(ts)
}
func syntax(msg string, span Span) error {
	return singleDiagError(DiagSyntax, "ERR_SQLITE", msg, span, "")
}
func exceeded(code string, span Span) error {
	return singleDiagError(DiagLimit, code, "query exceeds configured limit", span, "")
}
func validateTokens(ts []token, limits Limits) error {
	depth, nodes, windows, aggs := 0, 0, 0, 0
	for i, t := range ts {
		if (ident(t) || t.kind == tokString) && at(ts, i+1).kind == tokLParen && (builtinRegistry.entities[canonicalIdent(t.lit)] != nil || strings.EqualFold(t.lit, EntityPanes)) && (at(ts, i-1).kind == tokFrom || at(ts, i-1).kind == tokJoin || at(ts, i-1).kind == tokComma) {
			return syntax("snapshot tables take no arguments", t.span)
		}
		if (ident(t) || t.kind == tokString) && strings.HasPrefix(strings.ToLower(t.lit), "__ax_") && !strings.HasPrefix(t.lit, "__ax_group_") {
			return syntax("reserved AXQL identifier", t.span)
		}
		switch t.kind {
		case tokSemi:
			return singleDiagError(DiagSyntax, "ERR_TRAILING_TOKENS", "only a single statement is allowed", t.span, "")
		case tokLParen:
			depth++
			if depth > limits.MaxASTDepth {
				return exceeded("ERR_MAX_DEPTH", t.span)
			}
		case tokRParen:
			depth--
			if depth < 0 {
				return syntax("unmatched closing parenthesis", t.span)
			}
		case tokOver:
			windows++
			if windows > limits.MaxWindows {
				return exceeded("ERR_TOO_MANY_WINDOWS", t.span)
			}
		case tokIn:
			if at(ts, i+1).kind == tokLParen && at(ts, i+2).kind != tokSelect {
				end := closeParen(ts, i+1)
				if len(splitTerms(ts[i+2:end])) > limits.MaxInList {
					return exceeded("ERR_IN_LIST_TOO_LARGE", t.span)
				}
			}
		case tokLike, tokILike:
			pat := at(ts, i+1)
			esc := at(ts, i+2)
			val := at(ts, i+3)
			if pat.kind == tokLikePattern && esc.kind == tokEscape {
				return singleDiagError(DiagSyntax, "ERR_UNEXPECTED_ESCAPE", "bare LIKE uses backslash escapes", esc.span, "")
			}
			var r rune
			var err error
			if esc.kind == tokEscape {
				if val.kind != tokString {
					continue
				}
				r, err = parseEscapeRune(val.lit, val.span)
				if err != nil {
					return err
				}
			}
			if pat.kind == tokString || pat.kind == tokLikePattern {
				if _, err := compileLikePattern(pat.lit, pat.kind == tokLikePattern, esc.kind == tokEscape, r, t.kind == tokILike, limits, pat.span); err != nil {
					return err
				}
			}
		case tokIdent, tokQuotedIdent, tokString, tokInt, tokFloat, tokTrue, tokFalse, tokNull, tokAnd, tokOr, tokEq, tokPlus, tokMinus:
			nodes++
			if nodes > limits.MaxExprNodes {
				return exceeded("ERR_MAX_EXPR_NODES", t.span)
			}
			if at(ts, i+1).kind == tokLParen && aggregateName(t.lit) {
				aggs++
				if aggs > limits.MaxAggregates {
					return exceeded("ERR_TOO_MANY_AGGREGATES", t.span)
				}
			}
			if t.kind == tokFloat {
				if f, err := strconv.ParseFloat(t.lit, 64); err != nil || f == 0 && strings.Trim(t.lit, "0.") != "" {
					return exceeded("ERR_FLOAT_OVERFLOW", t.span)
				}
			}
		}
	}
	if depth != 0 {
		return syntax("unclosed parenthesis", Span{})
	}
	return nil
}
func aggregateName(s string) bool {
	switch strings.ToLower(s) {
	case "count", "sum", "avg", "min", "max", "min_by", "max_by", "total", "group_concat", "string_agg", "json_group_array", "json_group_object", "median", "percentile", "percentile_cont", "percentile_disc":
		return true
	}
	return false
}
func isAggregate(ts []token) bool {
	for i, t := range ts {
		if at(ts, i+1).kind != tokLParen || !aggregateName(t.lit) {
			continue
		}
		end := closeParen(ts, i+1)
		if word(at(ts, end+1), "filter") {
			end = closeParen(ts, end+2)
		}
		if (word(t, "max") || word(t, "min")) && end < len(ts) && len(splitTerms(ts[i+2:end])) > 1 {
			continue
		}
		if at(ts, end+1).kind != tokOver {
			return true
		}
	}
	return false
}

// Only the outer clause boundaries are needed for AXQL paging, QUALIFY,
// composition and provenance. SQLite parses all SQL expressions and SELECTs.
type clauses struct {
	sel, from, where, group, having, window, qualify, order, page int
	compound, nested, nullableRoot                                bool
}

func boundaries(ts []token) clauses {
	n := len(ts)
	b := clauses{sel: n, from: n, where: n, group: n, having: n, window: n, qualify: n, order: n, page: n}
	depth := 0
	for i, t := range ts {
		if t.kind == tokLParen {
			depth++
			continue
		}
		if t.kind == tokRParen {
			depth--
			continue
		}
		if depth != 0 {
			if t.kind == tokSelect {
				b.nested = true
			}
			continue
		}
		switch {
		case t.kind == tokSelect:
			if b.sel != n {
				b.compound = true
			}
			b.sel = min(i, b.sel)
		case t.kind == tokFrom:
			b.from = min(b.from, i)
		case (word(t, "right") || word(t, "full")) && joinModifierAt(ts, i):
			b.nullableRoot = true
		case t.kind == tokWhere:
			b.where = i
		case word(t, "group") && at(ts, i+1).kind == tokBy:
			b.group = i
		case t.kind == tokHaving:
			b.having = i
		case windowClauseAt(ts, i):
			b.window = i
		case t.kind == tokQualify:
			b.qualify = i
		case t.kind == tokOrder && at(ts, i+1).kind == tokBy:
			b.order = i
		case t.kind == tokLimit || t.kind == tokOffset:
			b.page = min(i, b.page)
		case word(t, "union") || word(t, "except") || word(t, "intersect"):
			b.compound = true
		}
	}
	return b
}

// WINDOW is contextual in SQLite: it is also a legal source alias. Only
// the named-window production terminates a FROM or WHERE clause.
func windowClauseAt(ts []token, i int) bool {
	return word(ts[i], "window") && ident(at(ts, i+1)) &&
		at(ts, i+2).kind == tokAs && at(ts, i+3).kind == tokLParen
}

// SQLite accepts up to three join modifiers (e.g. NATURAL RIGHT OUTER).
// Quoted identifiers and explicitly introduced aliases are never modifiers.
func joinModifierAt(ts []token, i int) bool {
	if at(ts, i-1).kind == tokAs || at(ts, i-1).kind == tokDot {
		return false
	}
	for j := i; j < i+3; j++ {
		t := at(ts, j)
		if t.kind != tokLeft && t.kind != tokInner && t.kind != tokOuter &&
			!word(t, "right") && !word(t, "full") && !word(t, "natural") && !word(t, "cross") {
			return false
		}
		if at(ts, j+1).kind == tokJoin {
			return true
		}
	}
	return false
}

// Count join operators in every scope, including CTEs and comma joins.
// Commas in projections, function arguments, GROUP BY and ORDER BY are not joins.
func joinCount(ts []token) int {
	var joins int
	inFrom := []bool{false}
	for i, t := range ts {
		d := len(inFrom) - 1
		switch t.kind {
		case tokLParen:
			inFrom = append(inFrom, inFrom[d] && (at(ts, i-1).kind == tokFrom || at(ts, i-1).kind == tokJoin || at(ts, i-1).kind == tokComma))
		case tokRParen:
			inFrom = inFrom[:d]
		case tokFrom:
			inFrom[d] = true
		case tokSelect, tokWhere, tokHaving, tokOrder, tokLimit, tokOffset, tokQualify:
			inFrom[d] = false
		case tokJoin:
			joins++
		case tokComma:
			if inFrom[d] {
				joins++
			}
		default:
			if word(t, "group") && at(ts, i+1).kind == tokBy || windowClauseAt(ts, i) {
				inFrom[d] = false
			}
		}
	}
	return joins
}

func (b clauses) afterGroup() int    { return min(b.having, b.window, b.qualify, b.order, b.page) }
func (b clauses) afterWhere() int    { return min(b.group, b.afterGroup()) }
func (b clauses) projectionEnd() int { return min(b.from, b.where, b.afterWhere()) }
func (b clauses) directSources(ts []token, allowPanes, accounting bool) []tableSource {
	if !accounting && (b.sel != 0 || b.nullableRoot) || b.compound || b.from >= len(ts) {
		return nil
	}
	var sources []tableSource
	depth := 0
	for i := b.from; i < min(b.where, b.afterWhere()); i++ {
		t := ts[i]
		if t.kind == tokLParen {
			depth++
			continue
		}
		if t.kind == tokRParen {
			depth--
			continue
		}
		if depth != 0 {
			continue
		}
		if !accounting && t.kind == tokComma {
			return nil
		}
		if t.kind != tokFrom && t.kind != tokJoin && t.kind != tokComma {
			continue
		}
		name := at(ts, i+1)
		if !ident(name) || at(ts, i+2).kind == tokDot || at(ts, i+2).kind == tokLParen {
			return nil
		}
		es, err := lookupEntityWithOptions(identNode{name: name.lit}, allowPanes)
		if err != nil {
			return nil
		}
		src := tableSource{entity: es, alias: es.spec.Name}
		a := i + 2
		explicit := at(ts, a).kind == tokAs
		if explicit {
			a++
		}
		alias := at(ts, a)
		if a < min(b.where, b.afterWhere()) && ident(alias) && (explicit || !word(alias, "on") && !word(alias, "using") && !joinModifierAt(ts, a)) {
			src.alias = canonicalIdent(alias.lit)
			src.aliased = true
		}
		sources = append(sources, src)
	}
	return sources
}
func (p *compiledPlan) tieTerms(desc bool) []string {
	var terms []string
	for _, s := range p.tableSources {
		for _, field := range s.entity.tieBreakNames {
			term := quoteID(s.alias) + "." + quoteID(field)
			if desc {
				term += " DESC NULLS FIRST"
			} else {
				term += " NULLS LAST"
			}
			terms = append(terms, term)
		}
	}
	return terms
}
func orderSQL(ts []token) []string {
	var terms []string
	for _, term := range splitTerms(ts) {
		s := joined(term)
		if len(term) < 2 || !word(term[len(term)-2], "nulls") {
			s += " NULLS LAST"
		}
		terms = append(terms, s)
	}
	return terms
}
func parsePage(ts []token, p *compiledPlan) error {
	if len(ts) == 0 {
		return nil
	}
	tokens := append(slices.Clone(ts), token{kind: tokEOF})
	r := parser{tokens: tokens, limits: p.limits}
	var err error
	if r.cur().kind == tokLimit {
		r.advance()
		p.hasLimit = true
		p.limit, _, err = r.parseNonNegInt("LIMIT", p.limits.MaxLimit)
		if err != nil {
			return err
		}
	}
	if r.cur().kind == tokOffset {
		r.advance()
		p.hasOffset = true
		p.offset, _, err = r.parseNonNegInt("OFFSET", p.limits.MaxOffset)
		if err != nil {
			return err
		}
	}
	if r.cur().kind != tokEOF {
		return syntax("expected LIMIT n OFFSET n", r.cur().span)
	}
	return nil
}
func timestampName(name string) bool {
	switch strings.ToLower(name) {
	case "timestamp", "now", "current_datetime", "current_date", "ax_today", "date_add", "date_sub", "ago":
		return true
	}
	return strings.HasSuffix(strings.ToLower(name), "_timestamp")
}

// A folded operand retains its date semantics through any number of
// grouping parentheses. Names, aliases and string literals carry no tag.
type dateOperand uint8

const (
	notDate dateOperand = iota
	calendarDate
	pinnedMidnight
)

func (p *compiledPlan) adapt(ts []token) ([]token, error) {
	// Fold balanced parenthesized arguments into an atom for the few AXQL
	// infix operators. Never interpret text inside a SQL string or comment.
	out := make([]token, 0, len(ts))
	for i := 0; i < len(ts); i++ {
		t := ts[i]
		next := at(ts, i+1)
		switch {
		case t.kind == tokString:
			t.raw = quoteText(t.lit)
		case t.kind == tokLikePattern:
			t.raw = quoteText(t.lit) + ` ESCAPE '\'`
		case word(t, "group") && next.kind != tokBy || word(t, "on") && at(ts, i-1).kind == tokAs:
			t.raw = quoteID(t.lit)
		case word(t, "current_date") && next.kind == tokLParen:
			t.raw = "ax_today"
		case word(t, "current_date") || word(t, "current_timestamp") || word(t, "current_time"):
			p.usesClock = true
			t.raw = "strftime('" + map[string]string{"current_date": "%Y-%m-%d", "current_timestamp": "%Y-%m-%d %H:%M:%S", "current_time": "%H:%M:%S"}[strings.ToLower(t.lit)] + "',now())"
		}
		if t.kind == tokLParen {
			end := closeParen(ts, i)
			if end == len(ts) {
				return nil, syntax("missing )", t.span)
			}
			inside := ts[i+1 : end]
			inner, err := p.adapt(inside)
			if err != nil {
				return nil, err
			}
			prev := at(out, len(out)-1)
			fn := strings.ToLower(prev.lit)
			if prev.kind == tokOver && len(out) >= 2 && word(token{raw: out[len(out)-2].lit}, "row_number") && !p.aggregated && len(p.tableSources) > 0 {
				// ROW_NUMBER breaks peers by verified AX keys. Other window
				// functions must preserve peers (RANK, RANGE frames, etc.).
				frame := slices.ContainsFunc(inner, func(v token) bool { return word(v, "rows") || word(v, "range") || word(v, "groups") })
				if !frame {
					order := slices.IndexFunc(inner, func(v token) bool { return v.kind == tokOrder })
					terms := p.tieTerms(false)
					if order >= 0 && order+2 < len(inner) {
						terms = append(orderSQL(inner[order+2:]), terms...)
						inner = inner[:order]
					}
					inner = append(inner, token{raw: "ORDER BY " + strings.Join(terms, ",")})
				}
			}
			if (durationUnitForFunc(strings.ToUpper(fn)) != 0 || fn == "ago" || fn == "date_add" || fn == "date_sub") && slices.ContainsFunc(inner, func(v token) bool { return v.kind == tokFloat }) {
				return nil, singleDiagError(DiagType, "ERR_TYPE_MISMATCH", "date amounts must be integers or durations", t.span, "")
			}
			if ident(prev) && (prev.kind == tokQuotedIdent || !slices.Contains([]string{"with", "filter", "as", "on", "when", "then", "else", "exists", "case", "using", "window", "materialized"}, fn)) {
				switch fn {
				case "current_datetime", "now", "current_date", "ago":
					p.usesClock = true
					if fn == "current_date" {
						prev.date = pinnedMidnight
					}
				case "coalesce":
					// Propagate timestamp type through a coalesced expression instead
					// of relying on the name of the final function call.
					if at(ts, end+1).kind == tokPlus || at(ts, end+1).kind == tokMinus {
						for _, arg := range splitTerms(inner) {
							if len(arg) == 1 && ident(arg[0]) && timestampName(arg[0].lit) {
								prev.lit = "timestamp"
								break
							}
						}
					}
				case "avg":
					// For a finite constant, MIN has exactly AVG's empty and
					// non-empty results without overflowing a running sum.
					if len(inner) == 1 && inner[0].kind == tokFloat {
						prev.raw = "min"
					}
					if len(inner) == 1 && ident(inner[0]) && len(p.tableSources) == 1 && at(ts, end+1).kind != tokOver && !word(at(ts, end+1), "filter") {
						if f, ok := p.entity.spec.Field(inner[0].lit); ok && f.Type == TypeInt {
							prev.raw = "__ax_avg_int"
						}
					}
				case "min_by", "max_by":
					args := splitTerms(inner)
					if len(args) != 2 {
						return nil, syntax("expected value and ordering expression", t.span)
					}
					order := joined(args[1])
					if fn == "max_by" {
						order += " DESC"
					}
					terms := append([]string{order + " NULLS LAST"}, p.tieTerms(fn == "max_by")...)
					inner = append(inner, token{raw: "ORDER BY " + strings.Join(terms, ",")})
				case "date", "datetime", "time", "strftime", "julianday", "unixepoch":
					if fn == "date" {
						prev.date = calendarDate
					}
					if len(inner) == 0 && fn != "strftime" {
						inner = []token{{raw: "now()"}}
						p.usesClock = true
					}
					j := 0
					if fn == "strftime" {
						j = 2
					}
					if j < len(inner) && inner[j].kind == tokString && strings.EqualFold(inner[j].lit, "now") {
						inner[j].raw = "now()"
						p.usesClock = true
					}
				}
				if len(inner) == 1 && inner[0].kind == tokString {
					switch fn {
					case "timestamp":
						if _, err := parseTimestampString(inner[0].lit, inner[0].span); err != nil {
							return nil, err
						}
					case "duration", "ago":
						if _, err := parseDurationString(inner[0].lit, inner[0].span); err != nil {
							return nil, err
						}
					}
				}
				t = prev
				out = out[:len(out)-1]
				t.raw += "(" + joined(inner) + ")"
				// Preserve native SQLite conversions. The passthrough below measures
				// retained values without reimplementing the underlying functions.
				switch fn {
				case "lower", "upper", "trim":
					if at(out, len(out)-1).kind == tokBy && at(out, len(out)-2).kind == tokPartition && (at(ts, end+1).kind == tokOrder || end+1 == len(ts)) {
						t.raw = "__ax_partition(" + t.raw + ")"
					} else if p.retainStrings {
						t.raw = "__ax_keep(" + t.raw + ")"
					}
				case "printf", "format", "replace", "hex", "concat", "concat_ws", "json_array", "json_object", "json_quote", "json_pretty", "json_set", "json_insert", "json_patch", "json_replace":
					if p.materializes {
						t.raw = "__ax_keep(" + t.raw + ")"
					}
				}
			} else {
				t.raw = "(" + joined(inner) + ")"
				t.kind = tokRaw
				if len(inner) > 0 && durationUnitForFunc(strings.ToUpper(inner[0].lit)) != 0 && slices.ContainsFunc(inner, func(v token) bool { return v.kind == tokFloat }) {
					return nil, singleDiagError(DiagType, "ERR_TYPE_MISMATCH", "duration amounts must be integers", t.span, "")
				}
				if len(inner) == 1 {
					t.lit = inner[0].lit
					t.date = inner[0].date
				}
			}
			i = end
		}
		if len(t.raw) > 64<<10 {
			return nil, exceeded("ERR_QUERY_TOO_LONG", t.span)
		}
		if ident(t) && len(out) >= 2 && out[len(out)-1].kind == tokDot && ident(out[len(out)-2]) {
			t.raw = out[len(out)-2].raw + "." + t.raw
			out = out[:len(out)-2]
		}
		out = append(out, t)
	}
	for i := 1; i+1 < len(out); i++ {
		t := out[i]
		// CURRENT_DATE() is the historical AX timestamp convenience. Native
		// DATE(...) returns only calendar text; compare at equal precision.
		switch t.kind {
		case tokEq, tokNeq, tokLt, tokLte, tokGt, tokGte:
			for _, step := range []int{-1, 1} {
				left, right := out[i-step], &out[i+step]
				if left.date == calendarDate && right.date == pinnedMidnight {
					right.raw = "date(now())"
				}
			}
		}
		if (t.kind == tokPlus || t.kind == tokMinus) && ident(out[i-1]) && timestampName(out[i-1].lit) {
			a, b := out[i-1], out[i+1]
			fn := "date_add"
			if t.kind == tokMinus {
				fn = "date_sub"
				if ident(b) && timestampName(b.lit) {
					fn = "ax_diff"
				}
			}
			if b.kind == tokFloat {
				return nil, singleDiagError(DiagType, "ERR_TYPE_MISMATCH", "timestamp arithmetic requires integer days or a duration", b.span, "")
			}
			out[i-1] = token{raw: fn + "(" + a.raw + "," + b.raw + ")", lit: fn, kind: tokIdent}
			out = slices.Delete(out, i, i+2)
			i--
			continue
		}
		if t.kind != tokILike {
			continue
		}
		j := i - 1
		prefix := ""
		if out[j].kind == tokNot {
			prefix = "NOT "
			j--
		}
		if j < 0 {
			return nil, syntax("missing ILIKE operand", t.span)
		}
		pat := out[i+1]
		args := pat.raw + "," + out[j].raw
		end := i + 2
		if pat.kind == tokLikePattern {
			args = quoteText(pat.lit) + "," + out[j].raw + `,'\'`
		} else if at(out, end).kind == tokEscape && end+1 < len(out) {
			args += "," + out[end+1].raw
			end += 2
		}
		out[j] = token{raw: "(" + prefix + "ax_ilike(" + args + "))", kind: tokRaw}
		out = slices.Delete(out, j+1, end)
		i = j
	}
	return out, nil
}
func (p *compiledPlan) render(ts []token) (string, error) {
	a, err := p.adapt(ts)
	return joined(a), err
}
func hiddenAlias(i int) string { return fmt.Sprintf("__ax_%d", i) }
