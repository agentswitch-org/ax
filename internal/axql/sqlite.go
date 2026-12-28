package axql

// The database/sql driver has no per-connection authorizer, progress handler
// or statement metadata API. Use the same modernc SQLite build directly. Each
// leased connection has one TLS and one statement at a time. Only schema and
// code survive release; no SQLite table ever contains snapshot data.
import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unsafe"

	"modernc.org/libc"
	sql "modernc.org/sqlite/lib"
)

// Only declared functions (never closures) may cross the ccgo callback ABI.
func callback[T any](f T) uintptr { return *(*uintptr)(unsafe.Pointer(&struct{ f T }{f})) }

// native addresses always point into live SQLite/libc allocations, never Go
// objects. The generated SQLite types supply the target platform's layout.
func native[T any](addr uintptr) *T {
	var v T
	return (*T)(unsafe.Pointer(unsafe.SliceData(libc.GoBytes(addr, int(unsafe.Sizeof(v))))))
}
func nativeSlice[T any](addr uintptr, n int32) []T {
	if n == 0 {
		return nil
	}
	return unsafe.Slice(native[T](addr), n)
}

type connection struct {
	tls                 *libc.TLS
	db, scratch, module uintptr
	tables              map[uintptr]*entitySchema
	cursors             map[uintptr]*cursor
	runState
}
type runState struct {
	ctx           context.Context
	snap          *Snapshot
	now           time.Time
	plan          *compiledPlan
	budget        *execBudget
	stats         ExecutionStats
	sources       []string
	indexes       [][]scanTerm
	err           error
	allowPanes    bool
	preparing     bool
	deadline      time.Time
	tally         int
	joinedRows    int
	likePattern   string
	likeEscape    rune
	likeHasEsc    bool
	likeCompiled  *compiledLikePattern
	avg           map[uintptr]*integerAverage
	partitions    map[string]int64
	messageRows   map[string]int64
	progressTicks int
	progressStep  int
	stmt          uintptr
}

var connections sync.Map // *libc.TLS -> *connection, including during close
var idleConnections = make(chan *connection, 8)

func owner(t *libc.TLS) *connection { v, _ := connections.Load(t); return v.(*connection) }

func acquire(ctx context.Context, plan *compiledPlan, snap *Snapshot, now time.Time, opts RunOptions) (*connection, error) {
	var c *connection
	select {
	case c = <-idleConnections:
	default:
		var err error
		c, err = openConnection()
		if err != nil {
			return nil, err
		}
	}
	c.runState = runState{ctx: ctx, plan: plan, snap: snap, now: now, budget: newExecBudget(opts), allowPanes: plan.allowPanes, preparing: true, deadline: time.Now().Add(10 * time.Second), stats: ExecutionStats{Strategy: "scan"}, progressStep: 256}
	sql.Xsqlite3_limit(c.tls, c.db, sql.SQLITE_LIMIT_LENGTH, int32(min(8<<20, max(1024, c.budget.maxMemoryBytes))))
	sql.Xsqlite3_limit(c.tls, c.db, sql.SQLITE_LIMIT_LIKE_PATTERN_LENGTH, int32(min(4096, plan.limits.MaxLikePatternLen)))
	if plan.materializes {
		c.progressStep = 32
	}
	if plan.indirectJoin {
		c.progressStep = min(c.progressStep, max(1, c.budget.maxJoinRows))
	}
	sql.Xsqlite3_progress_handler(c.tls, c.db, int32(c.progressStep), callback(progress), 0)
	return c, nil
}
func (c *connection) release() {
	c.runState = runState{}
	select {
	case idleConnections <- c:
	default:
		c.close()
	}
}
func (c *connection) close() {
	t := c.tls
	if c.db != 0 {
		sql.Xsqlite3_close(t, c.db)
	}
	sql.Xsqlite3_free(t, c.module)
	sql.Xsqlite3_free(t, c.scratch)
	connections.Delete(t)
	t.Close()
}
func openConnection() (*connection, error) {
	t := libc.NewTLS()
	c := &connection{tls: t, tables: make(map[uintptr]*entitySchema), cursors: make(map[uintptr]*cursor)}
	connections.Store(t, c)
	ok := false
	defer func() {
		if !ok {
			c.close()
		}
	}()
	c.scratch = sql.Xsqlite3_malloc(t, 32)
	c.module = sql.Xsqlite3_malloc(t, int32(unsafe.Sizeof(sql.Sqlite3_module{})))
	if c.scratch == 0 || c.module == 0 {
		return nil, fmt.Errorf("SQLite allocation failed")
	}
	name, err := libc.CString(":memory:")
	if err != nil {
		return nil, err
	}
	defer libc.Xfree(t, name)
	rc := sql.Xsqlite3_open_v2(t, name, c.scratch, sql.SQLITE_OPEN_READWRITE|sql.SQLITE_OPEN_CREATE|sql.SQLITE_OPEN_MEMORY|sql.SQLITE_OPEN_NOMUTEX, 0)
	c.db = *native[uintptr](c.scratch)
	if rc != sql.SQLITE_OK {
		return nil, fmt.Errorf("open in-memory SQLite: %d", rc)
	}
	for op, v := range map[int32]int32{sql.SQLITE_DBCONFIG_DQS_DML: 0, sql.SQLITE_DBCONFIG_DQS_DDL: 0, sql.SQLITE_DBCONFIG_DEFENSIVE: 1, sql.SQLITE_DBCONFIG_TRUSTED_SCHEMA: 0} {
		libc.VaList(c.scratch, v, uintptr(0))
		if sql.Xsqlite3_db_config(t, c.db, op, c.scratch) != sql.SQLITE_OK {
			return nil, c.failure()
		}
	}
	if err := c.registerTables(); err != nil {
		return nil, err
	}
	if err := c.registerFunctions(); err != nil {
		return nil, err
	}
	if err := c.setup("PRAGMA temp_store=MEMORY; PRAGMA query_only=ON"); err != nil {
		return nil, err
	}
	for limit, n := range map[int32]int32{sql.SQLITE_LIMIT_SQL_LENGTH: 64 << 10, sql.SQLITE_LIMIT_COLUMN: 256, sql.SQLITE_LIMIT_EXPR_DEPTH: 128, sql.SQLITE_LIMIT_COMPOUND_SELECT: 16, sql.SQLITE_LIMIT_VDBE_OP: 32000, sql.SQLITE_LIMIT_FUNCTION_ARG: 64, sql.SQLITE_LIMIT_ATTACHED: 0, sql.SQLITE_LIMIT_VARIABLE_NUMBER: 0, sql.SQLITE_LIMIT_WORKER_THREADS: 0} {
		sql.Xsqlite3_limit(t, c.db, limit, n)
	}
	if sql.Xsqlite3_set_authorizer(t, c.db, callback(authorize), 0) != sql.SQLITE_OK {
		return nil, c.failure()
	}
	ok = true
	return c, nil
}

// setup is exclusively for fixed initialization SQL, before the authorizer.
func (c *connection) setup(s string) error {
	p, err := libc.CString(s)
	if err != nil {
		return err
	}
	defer libc.Xfree(c.tls, p)
	if sql.Xsqlite3_exec(c.tls, c.db, p, 0, 0, 0) != sql.SQLITE_OK {
		return c.failure()
	}
	return nil
}

func authorize(t *libc.TLS, _ uintptr, action int32, a, b, db, _ uintptr) int32 {
	c := owner(t)
	switch action {
	case sql.SQLITE_SELECT, sql.SQLITE_RECURSIVE:
		return sql.SQLITE_OK
	case sql.SQLITE_READ:
		name := canonicalIdent(libc.GoString(a))
		if db == 0 && libc.GoString(b) == "" && slices.Contains(c.plan.ctes, name) {
			return sql.SQLITE_OK
		}
		if name == EntityPanes && !c.allowPanes {
			c.fail(singleDiagError(DiagSchema, "ERR_UNKNOWN_ENTITY", "unknown entity panes", Span{}, ""))
			return sql.SQLITE_DENY
		}
		if name == "json_each" || name == "json_tree" {
			return sql.SQLITE_OK
		}
		es := builtinRegistry.entities[name]
		if name == EntityPanes && c.allowPanes {
			es = builtinRegistry.localPanes
		}
		if es == nil || db != 0 && libc.GoString(db) != "main" {
			break
		}
		col := libc.GoString(b)
		if _, ok := es.fieldIndex[col]; !ok && col != "" && col != "__ax_index" {
			break
		}
		if !slices.Contains(c.sources, name) {
			c.sources = append(c.sources, name)
		}
		return sql.SQLITE_OK
	case sql.SQLITE_FUNCTION:
		if allowedFunctions[strings.ToLower(libc.GoString(b))] {
			return sql.SQLITE_OK
		}
	}
	return sql.SQLITE_DENY
}

func (c *connection) prepare(text string) (uintptr, error) {
	if strings.IndexByte(text, 0) >= 0 {
		return 0, singleDiagError(DiagSyntax, "ERR_NUL_BYTE", "NUL in SQL", Span{}, "")
	}
	p, err := libc.CString(text)
	if err != nil {
		return 0, err
	}
	defer libc.Xfree(c.tls, p)
	tail := c.scratch + unsafe.Sizeof(uintptr(0))
	if sql.Xsqlite3_prepare_v3(c.tls, c.db, p, int32(len(text)), 0, c.scratch, tail) != sql.SQLITE_OK {
		return 0, c.failure()
	}
	stmt := *native[uintptr](c.scratch)
	if stmt == 0 || *native[uintptr](tail) != p+uintptr(len(text)) || sql.Xsqlite3_stmt_readonly(c.tls, stmt) == 0 || sql.Xsqlite3_column_count(c.tls, stmt) == 0 {
		sql.Xsqlite3_finalize(c.tls, stmt)
		return 0, singleDiagError(DiagSyntax, "ERR_EXPECTED_STATEMENT", "expected one read-only SELECT", Span{}, "")
	}
	c.stmt = stmt
	c.preparing = false
	return stmt, nil
}
func (c *connection) fail(err error) int32 {
	if c.err == nil {
		c.err = err
	}
	return sql.SQLITE_ERROR
}
func (c *connection) failure() error {
	if c.err != nil {
		return c.err
	}
	msg := libc.GoString(sql.Xsqlite3_errmsg(c.tls, c.db))
	kind, code := DiagSyntax, "ERR_SQLITE"
	switch {
	case strings.Contains(msg, "integer overflow"):
		kind, code = DiagRuntime, "ERR_INT_OVERFLOW"
	case strings.Contains(msg, "too big"):
		kind, code = DiagLimit, "ERR_MEMORY_BUDGET_EXCEEDED"
	case strings.Contains(msg, "no such table"):
		kind, code = DiagSchema, "ERR_UNKNOWN_ENTITY"
	case strings.Contains(msg, "no such column"):
		kind, code = DiagSchema, "ERR_UNKNOWN_FIELD"
		if strings.Contains(msg, ".") {
			code = "ERR_UNKNOWN_QUALIFIER"
		}
	case strings.Contains(msg, "ambiguous column"):
		kind, code = DiagSchema, "ERR_AMBIGUOUS_FIELD"
	case strings.Contains(msg, "no such function"):
		kind, code = DiagSchema, "ERR_UNKNOWN_FUNCTION"
	case strings.Contains(msg, "not authorized") || strings.Contains(msg, "prohibited"):
		kind, code = DiagSemantic, "ERR_SQL_DENIED"
	case !c.preparing:
		kind = DiagRuntime
	}
	pos := max(0, int(sql.Xsqlite3_error_offset(c.tls, c.db)))
	return singleDiagError(kind, code, msg, Span{Start: pos, End: pos + 1}, "")
}
func (c *connection) check() error {
	if err := c.ctx.Err(); err != nil {
		return wrapCauseError(DiagRuntime, "ERR_CANCELED", "query canceled", Span{}, err)
	}
	if time.Now().After(c.deadline) {
		return wrapCauseError(DiagRuntime, "ERR_CANCELED", "query time limit exceeded", Span{}, context.DeadlineExceeded)
	}
	return nil
}
func progress(t *libc.TLS, _ uintptr) int32 {
	c := owner(t)
	c.progressTicks += c.progressStep
	if c.progressTicks >= 256 {
		c.progressTicks = 0
		if err := c.check(); err != nil {
			return c.fail(err)
		}
	}
	if !c.preparing {
		if err := c.checkIntermediates(); err != nil {
			return c.fail(err)
		}
		// For derived, nested or compound joins SQLite may materialize
		// transient sources with no AX cursor. Each nested-loop tuple needs
		// at least one VM instruction. Bound these conservatively, separately
		// from the normal VM budget, even for a one-row COUNT(*) result.
		if c.plan.indirectJoin {
			c.joinedRows += c.progressStep
			if err := c.budget.checkJoinRows(c.joinedRows); err != nil {
				return c.fail(err)
			}
		}
		if err := c.budget.chargeWork(c.ctx, max(1, c.progressStep/5)); err != nil {
			return c.fail(err)
		}
	}
	return 0
}
