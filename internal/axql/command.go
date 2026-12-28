package axql

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// Commands and structured presets intentionally accept a narrower expression
// grammar than SELECT. Emit the validated tree, never splice user text into
// a target selector: in particular a DELETE bound must stay a conjunct.
func printExpr(node exprNode) string {
	list := func(args []exprNode) string {
		out := make([]string, len(args))
		for i, arg := range args {
			out[i] = printExpr(arg)
		}
		return strings.Join(out, ",")
	}
	not := func(v bool) string {
		if v {
			return " NOT"
		}
		return ""
	}
	switch e := node.(type) {
	case *literalExpr:
		if e.val == nil {
			return "NULL"
		}
		if s, ok := e.val.(string); ok {
			return quoteText(s)
		}
		if f, ok := e.val.(float64); ok {
			return strconv.FormatFloat(f, 'f', -1, 64)
		}
		return fmt.Sprint(e.val)
	case *colRefExpr:
		if e.qualifier != "" {
			return quoteID(e.qualifier) + "." + quoteID(e.name)
		}
		return quoteID(e.name)
	case *unaryExpr:
		return "(" + [...]string{opNot: "NOT ", opNeg: "- ", opPos: "+ "}[e.op] + printExpr(e.arg) + ")"
	case *binaryExpr:
		if (e.op == opAdd || e.op == opSub) && e.leftType == TypeTimestamp {
			fn := "DATE_ADD"
			if e.op == opSub {
				fn = "DATE_SUB"
				if e.rightType == TypeTimestamp {
					fn = "ax_diff"
				}
			}
			return fn + "(" + printExpr(e.left) + "," + printExpr(e.right) + ")"
		}
		return "(" + printExpr(e.left) + " " + [...]string{opAnd: "AND", opOr: "OR", opEq: "=", opNeq: "!=", opLt: "<", opLte: "<=", opGt: ">", opGte: ">=", opAdd: "+", opSub: "-"}[e.op] + " " + printExpr(e.right) + ")"
	case *callExpr:
		return e.name + "(" + list(e.args) + ")"
	case *isExpr:
		return "(" + printExpr(e.arg) + " IS" + not(e.negated) + " " + [...]string{isNull: "NULL", isTrue: "TRUE", isFalse: "FALSE"}[e.test] + ")"
	case *inExpr:
		return "(" + printExpr(e.arg) + not(e.negated) + " IN (" + list(e.items) + "))"
	case *betweenExpr:
		return "(" + printExpr(e.arg) + not(e.negated) + " BETWEEN " + printExpr(e.low) + " AND " + printExpr(e.high) + ")"
	case *likeExpr:
		op := " LIKE "
		if e.caseInsensitive {
			op = " ILIKE "
		}
		pat := printExpr(e.pattern)
		if e.barePattern {
			pat += ` ESCAPE '\'`
		} else if e.escape != nil {
			pat += " ESCAPE " + printExpr(e.escape)
		}
		return "(" + printExpr(e.arg) + not(e.negated) + op + pat + ")"
	}
	panic("unvalidated AXQL expression")
}
func selectionSQL(where exprNode, orders []orderItem, hasLimit bool, limit int) string {
	var text string
	if where != nil {
		text = " WHERE " + printExpr(where)
	}
	if len(orders) > 0 {
		terms := make([]string, len(orders))
		for i, o := range orders {
			terms[i] = printExpr(o.expr)
			if o.desc {
				terms[i] += " DESC"
			}
			if o.nullsFirst {
				terms[i] += " NULLS FIRST"
			}
		}
		text += " ORDER BY " + strings.Join(terms, ",")
	}
	if hasLimit {
		text += " LIMIT " + itoa(limit)
	}
	return text
}
func commandPlan(kind StatementKind, es *entitySchema, alias *identNode, where exprNode, orders []orderItem, hasLimit bool, limit int, limits Limits) (*compiledPlan, error) {
	text := "SELECT 1 FROM " + quoteID(es.spec.Name)
	if alias != nil {
		text += " AS " + quoteID(alias.name)
	}
	q, err := ParseWithOptions(text+selectionSQL(where, orders, hasLimit, limit), ParseOptions{Limits: limits})
	if err != nil {
		return nil, err
	}
	p := q.plan
	if !p.identity || p.entity != es || len(p.sources) != 1 || p.requiresTranscript {
		return nil, singleDiagError(DiagSemantic, "ERR_UNSAFE_TARGETS", "cannot prove command targets", Span{}, "")
	}
	p.kind = kind
	p.columns = nil
	return p, nil
}
func evalConstant(node exprNode, te typedExpr) (any, error) {
	if lit, ok := te.(*tLiteral); ok {
		return lit.val, nil
	}
	snap, err := NewSnapshot(SnapshotInput{})
	if err != nil {
		return nil, err
	}
	res, err := Eval(context.Background(), snap, "SELECT "+printExpr(node), RunOptions{})
	if err != nil {
		return nil, err
	}
	return res.Rows[0].Values[0], nil
}
