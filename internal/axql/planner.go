package axql

import "strings"

type compiledPlan struct {
	kind                                                            StatementKind
	entity                                                          *entitySchema
	tableSources                                                    []tableSource
	sources                                                         []string
	aggregated, distinct, hasWindows, requiresTranscript, usesClock bool
	createName, targetHost, contentContainsHint                     string
	targetHostSpan                                                  Span
	columns                                                         []Column
	assignments                                                     []Assignment
	hasLimit, hasOffset                                             bool
	limit, offset                                                   int
	info                                                            PlanInfo

	sql                         string
	limits                      Limits
	allowPanes                  bool
	identity                    bool
	directFields                []int // SQLite-proven, unmodified fields from a single input
	exactContentHint            string
	ctes                        []string
	joinInputs                  []tableSource
	indirectJoin                bool
	hidden                      int
	groupKeys                   []int // one-based projected ordinal, or zero for a hidden key
	topK                        bool
	materializes, retainStrings bool
}

func buildCreatePlan(es *entitySchema, name string) *compiledPlan {
	return &compiledPlan{
		kind:         StmtCreate,
		entity:       es,
		tableSources: []tableSource{{entity: es, alias: es.spec.Name}},
		sources:      []string{es.spec.Name},
		createName:   name,
		info: PlanInfo{
			Strategy: "create",
		},
	}
}

func flattenAnd(e typedExpr) []typedExpr {
	if b, ok := e.(*tBinary); ok && b.op == opAnd {
		left := flattenAnd(b.left)
		right := flattenAnd(b.right)
		return append(left, right...)
	}
	return []typedExpr{e}
}

func fieldBaseRank(f FieldSpec) int {
	switch f.Name {
	case "id", "managed_run_id":
		return 100
	case MessageFieldSessionID:
		return 90
	}
	switch f.Type {
	case TypeString, TypeInt:
		return 80
	case TypeBool:
		return 40
	default:
		return 0
	}
}

func extractMessageContentContainsHint(terms []typedExpr, exactOnly bool) string {
	best := ""
	consider := func(lit string) {
		if lit == "" {
			return
		}
		if len(lit) > len(best) || (len(lit) == len(best) && lit < best) {
			best = lit
		}
	}
	for _, term := range terms {
		switch e := term.(type) {
		case *tLike:
			if e.negated || e.compiled == nil || exactOnly && e.caseInsensitive {
				continue
			}
			f, ok := e.arg.(*tField)
			if !ok || f.name != MessageFieldContent {
				continue
			}
			consider(longestLikeLiteral(e.compiled.tokens))

		case *tCall:
			if e.name != "CONTAINS" && e.name != "STARTS_WITH" && e.name != "ENDS_WITH" {
				continue
			}
			if len(e.args) != 2 {
				continue
			}
			f, ok := e.args[0].(*tField)
			if !ok || f.name != MessageFieldContent {
				continue
			}
			lit, ok := e.args[1].(*tLiteral)
			if !ok || lit.typ != TypeString || lit.val == nil {
				continue
			}
			if s, ok := lit.val.(string); ok {
				consider(s)
			}

		case *tBinary:
			if e.op != opEq {
				continue
			}
			var f *tField
			var lit *tLiteral
			if lf, ok := e.left.(*tField); ok {
				f = lf
				lit, _ = e.right.(*tLiteral)
			} else if rf, ok := e.right.(*tField); ok {
				f = rf
				lit, _ = e.left.(*tLiteral)
			}
			if f == nil || f.name != MessageFieldContent || lit == nil || lit.typ != TypeString || lit.val == nil {
				continue
			}
			if s, ok := lit.val.(string); ok {
				consider(s)
			}
		}
	}
	return best
}

func longestLikeLiteral(tokens []likeTok) string {
	var best string
	var cur strings.Builder
	flush := func() {
		if cur.Len() == 0 {
			return
		}
		s := cur.String()
		if len(s) > len(best) || (len(s) == len(best) && s < best) {
			best = s
		}
		cur.Reset()
	}
	for _, tok := range tokens {
		if tok.anyMany || tok.anyOne {
			flush()
			continue
		}
		cur.WriteRune(tok.ch)
	}
	flush()
	return best
}
