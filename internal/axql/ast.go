package axql

type stmtNode interface {
	stmtSpan() Span
}

type selectItem struct {
	star      bool
	qualifier string // non-empty for alias.* or entity.*
	qualSpan  Span
	expr      exprNode
	alias     string
	aliasSpan Span
	span      Span
}

type orderItem struct {
	expr       exprNode
	desc       bool
	nullsFirst bool // default false => NULLS LAST
	span       Span
}

type deleteStmt struct {
	entity identNode
	alias  *identNode
	where  exprNode
	span   Span
}

func (d *deleteStmt) stmtSpan() Span { return d.span }

type updateStmt struct {
	entity      identNode
	alias       *identNode
	assignments []setItem
	onHost      exprNode
	onSpan      Span
	where       exprNode
	orderBy     []orderItem
	orderSpan   Span
	hasLimit    bool
	limit       int
	limitSpan   Span
	span        Span
}

func (u *updateStmt) stmtSpan() Span { return u.span }

type createLocationStmt struct {
	name   exprNode
	onHost exprNode
	onSpan Span
	span   Span
}

func (c *createLocationStmt) stmtSpan() Span { return c.span }

type setItem struct {
	field identNode
	value exprNode
	span  Span
}

type identNode struct {
	name string
	span Span
}

type exprNode interface {
	exprSpan() Span
}

type literalExpr struct {
	valType ValueType
	val     any // nil, string, bool, int64
	span    Span
}

func (e *literalExpr) exprSpan() Span { return e.span }

type colRefExpr struct {
	qualifier string // optional table name or alias
	qualSpan  Span
	name      string
	span      Span
}

func (e *colRefExpr) exprSpan() Span { return e.span }

type unaryOp uint8

const (
	opNot unaryOp = iota + 1
	opNeg
	opPos
)

type unaryExpr struct {
	op   unaryOp
	arg  exprNode
	span Span
}

func (e *unaryExpr) exprSpan() Span { return e.span }

type binaryOp uint8

const (
	opOr binaryOp = iota + 1
	opAnd
	opEq
	opNeq
	opLt
	opLte
	opGt
	opGte
	opAdd
	opSub
)

type binaryExpr struct {
	// Set by strict fragment validation. Guarded commands must never let
	// SQLite coerce ISO timestamps to numeric years for arithmetic.
	leftType, rightType ValueType
	op                  binaryOp
	left                exprNode
	right               exprNode
	span                Span
}

func (e *binaryExpr) exprSpan() Span { return e.span }

type isTestKind uint8

const (
	isNull isTestKind = iota + 1
	isTrue
	isFalse
)

type isExpr struct {
	arg     exprNode
	test    isTestKind
	negated bool
	span    Span
}

func (e *isExpr) exprSpan() Span { return e.span }

type likeExpr struct {
	arg             exprNode
	pattern         exprNode
	escape          exprNode // optional
	barePattern     bool     // true for unquoted wildcard pattern (uses '\' escape)
	caseInsensitive bool
	negated         bool
	span            Span
}

func (e *likeExpr) exprSpan() Span { return e.span }

type inExpr struct {
	arg     exprNode
	items   []exprNode
	negated bool
	span    Span
}

func (e *inExpr) exprSpan() Span { return e.span }

type betweenExpr struct {
	arg     exprNode
	low     exprNode
	high    exprNode
	negated bool
	span    Span
}

func (e *betweenExpr) exprSpan() Span { return e.span }

type callExpr struct {
	name     string // canonical uppercase function name
	nameSpan Span
	star     bool // COUNT(*)
	distinct bool // COUNT(DISTINCT expr)
	args     []exprNode
	span     Span
}

func (e *callExpr) exprSpan() Span { return e.span }

type windowExpr struct {
	fn          *callExpr
	partitionBy []exprNode
	orderBy     []orderItem
	span        Span
}

func (e *windowExpr) exprSpan() Span { return e.span }
