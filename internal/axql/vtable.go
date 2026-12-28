package axql

import (
	"context"
	"iter"
	"strings"
	"time"
	"unsafe"

	"modernc.org/libc"
	sql "modernc.org/sqlite/lib"
)

func (c *connection) registerTables() error {
	*native[sql.Sqlite3_module](c.module) = sql.Sqlite3_module{FiVersion: 1,
		FxCreate: callback(connect), FxConnect: callback(connect), FxDisconnect: callback(disconnect), FxDestroy: callback(disconnect),
		FxBestIndex: callback(bestIndex), FxOpen: callback(openCursor), FxClose: callback(closeCursor), FxFilter: callback(filter), FxNext: callback(next), FxEof: callback(eof), FxColumn: callback(column), FxRowid: callback(rowID)}
	name, err := libc.CString("ax_snapshot")
	if err != nil {
		return err
	}
	defer libc.Xfree(c.tls, name)
	if sql.Xsqlite3_create_module(c.tls, c.db, name, c.module, 0) != sql.SQLITE_OK {
		return c.failure()
	}
	for _, es := range builtinRegistry.entities {
		if err := c.setup("CREATE VIRTUAL TABLE " + quoteID(es.spec.Name) + " USING ax_snapshot"); err != nil {
			return err
		}
	}
	return c.setup("CREATE VIRTUAL TABLE panes USING ax_snapshot")
}
func connect(t *libc.TLS, db, _ uintptr, argc int32, argv, out, _ uintptr) int32 {
	name := libc.GoString(nativeSlice[uintptr](argv, argc)[2])
	es := builtinRegistry.entities[name]
	if name == EntityPanes {
		es = builtinRegistry.localPanes
	}
	if es == nil {
		return sql.SQLITE_ERROR
	}
	var columns []string
	for _, f := range es.spec.Fields {
		typ := "TEXT"
		switch f.Type {
		case TypeBool:
			typ = "BOOLEAN"
		case TypeTimestamp:
			typ = "AX_TIME_TEXT"
		case TypeInt:
			typ = "INTEGER"
		case TypeFloat:
			typ = "REAL"
		}
		if f.ExplicitOnly {
			typ += " HIDDEN"
		}
		columns = append(columns, quoteID(f.Name)+" "+typ)
	}
	decl, err := libc.CString("CREATE TABLE x(" + strings.Join(columns, ",") + ", __ax_index INTEGER HIDDEN)")
	if err != nil {
		return sql.SQLITE_NOMEM
	}
	defer libc.Xfree(t, decl)
	if rc := sql.Xsqlite3_declare_vtab(t, db, decl); rc != sql.SQLITE_OK {
		return rc
	}
	p := sql.Xsqlite3_malloc(t, int32(unsafe.Sizeof(sql.Sqlite3_vtab{})))
	if p == 0 {
		return sql.SQLITE_NOMEM
	}
	*native[sql.Sqlite3_vtab](p) = sql.Sqlite3_vtab{}
	*native[uintptr](out) = p
	owner(t).tables[p] = es
	return sql.SQLITE_OK
}
func disconnect(t *libc.TLS, p uintptr) int32 {
	delete(owner(t).tables, p)
	sql.Xsqlite3_free(t, p)
	return sql.SQLITE_OK
}

type scanTerm struct {
	field int
	op    string
}

var constraintOps = map[uint8]string{sql.SQLITE_INDEX_CONSTRAINT_EQ: "=", sql.SQLITE_INDEX_CONSTRAINT_GE: ">=", sql.SQLITE_INDEX_CONSTRAINT_GT: ">", sql.SQLITE_INDEX_CONSTRAINT_LE: "<=", sql.SQLITE_INDEX_CONSTRAINT_LT: "<", sql.SQLITE_INDEX_CONSTRAINT_ISNULL: "IS NULL"}

// SQLite supplies usable conjuncts (including one lookup per IN member).
// Never claim omit: SQLite must apply affinity, NULL and comparison semantics.
func bestIndex(t *libc.TLS, p, ptr uintptr) int32 {
	c := owner(t)
	es := c.tables[p]
	info := native[sql.Tsqlite3_index_info](ptr)
	constraints := nativeSlice[sql.Tsqlite3_index_constraint](info.FaConstraint, info.FnConstraint)
	usage := nativeSlice[sql.Tsqlite3_index_constraint_usage](info.FaConstraintUsage, info.FnConstraint)
	var terms []scanTerm
	best, rank := -1, 0
	info.FestimatedCost = 10000
	info.FestimatedRows = 10000
	for i, k := range constraints {
		j := int(k.FiColumn)
		op := constraintOps[k.Fop]
		if k.Fusable == 0 || op == "" || j < 0 || j >= len(es.spec.Fields) {
			continue
		}
		f := es.spec.Fields[j]
		if !strings.EqualFold(libc.GoString(sql.Xsqlite3_vtab_collation(t, ptr, int32(i))), "BINARY") {
			continue
		}
		if es.spec.Name == EntityMessages && op != "IS NULL" {
			terms = append(terms, scanTerm{j, op})
			usage[i].FargvIndex = int32(len(terms))
		}
		if f.Indexed && (op == "=" || op == "IS NULL") && fieldBaseRank(f) > rank {
			best = i
			rank = fieldBaseRank(f)
		}
	}
	if best >= 0 {
		k := constraints[best]
		j := int(k.FiColumn)
		if usage[best].FargvIndex == 0 {
			terms = append(terms, scanTerm{j, constraintOps[k.Fop]})
			usage[best].FargvIndex = int32(len(terms))
		}
		info.FestimatedCost = float64(101 - rank)
		info.FestimatedRows = int64(101 - rank)
		if c.snap == nil && c.plan.entity == es {
			c.plan.info.Strategy = "index"
			c.plan.info.IndexField = es.spec.Fields[j].Name
		}
	} else if es.spec.Name == EntityMessages {
		info.FestimatedCost = 1000000
		info.FestimatedRows = 1000000
	}
	if len(terms) > 0 {
		c.indexes = append(c.indexes, terms)
		info.FidxNum = int32(len(c.indexes))
	}
	return sql.SQLITE_OK
}

type cursor struct {
	c          *connection
	td         *tableData
	pos, index int
	bucket     []int
	indexed    bool
	pull       func() (Row, error, bool)
	stop       func()
	row        Row
	done       bool
}

func openCursor(t *libc.TLS, p, out uintptr) int32 {
	c := owner(t)
	td := c.snap.tables[c.tables[p].spec.Name]
	if td == nil {
		return sql.SQLITE_ERROR
	}
	mem := sql.Xsqlite3_malloc(t, int32(unsafe.Sizeof(sql.Sqlite3_vtab_cursor{})))
	if mem == 0 {
		return sql.SQLITE_NOMEM
	}
	*native[sql.Sqlite3_vtab_cursor](mem) = sql.Sqlite3_vtab_cursor{}
	*native[uintptr](out) = mem
	c.cursors[mem] = &cursor{c: c, td: td}
	return sql.SQLITE_OK
}
func closeCursor(t *libc.TLS, p uintptr) int32 {
	c := owner(t)
	cur := c.cursors[p]
	if cur.stop != nil {
		cur.stop()
	}
	delete(c.cursors, p)
	sql.Xsqlite3_free(t, p)
	return sql.SQLITE_OK
}
func filter(t *libc.TLS, p uintptr, num int32, _ uintptr, n int32, argv uintptr) int32 {
	c := owner(t)
	cur := c.cursors[p]
	if cur.stop != nil {
		cur.stop()
	}
	td := cur.td
	*cur = cursor{c: c, td: td, pos: -1}
	if err := c.check(); err != nil {
		return c.fail(err)
	}
	var hints []MessageConstraint
	best := -1
	rank := 0
	var value any
	if num > 0 {
		args := nativeSlice[uintptr](argv, n)
		for i, term := range c.indexes[num-1] {
			f := td.schema.spec.Fields[term.field]
			v, ok := constraintValue(t, args[i], f.Type)
			if term.op == "IS NULL" {
				ok = true
				v = nil
			}
			if !ok {
				continue
			}
			if td.scanMessages != nil {
				if v != nil {
					hints = append(hints, MessageConstraint{Field: f.Name, Op: term.op, Value: v})
				}
			} else if f.Indexed && (term.op == "=" || term.op == "IS NULL") && fieldBaseRank(f) > rank {
				best = term.field
				rank = fieldBaseRank(f)
				value = v
				if v == nil && term.op == "=" {
					cur.done = true
				}
			}
		}
	}
	if td.scanMessages != nil {
		if lit := c.plan.exactContentHint; lit != "" {
			hints = append(hints, MessageConstraint{Field: MessageFieldContent, Op: "contains", Value: lit})
		}
		cur.pull, cur.stop = iter.Pull2(func(yield func(Row, error) bool) {
			stopped := false
			ctx, cancel := context.WithDeadline(c.ctx, c.deadline)
			defer cancel()
			err := td.scanMessages(ctx, hints, func(row Row) error {
				if stopped || !yield(row, nil) {
					stopped = true
					return context.Canceled
				}
				return nil
			})
			if err != nil && !stopped {
				yield(nil, err)
			}
		})
	} else if best >= 0 {
		idx, built, err := td.getOrBuildIndex(c.ctx, best)
		if err != nil {
			return c.fail(err)
		}
		c.stats.Strategy = "index"
		c.stats.IndexField = td.schema.spec.Fields[best].Name
		c.stats.IndexBuilt = c.stats.IndexBuilt || built
		cur.indexed = true
		if !cur.done {
			if value == nil {
				cur.bucket = idx.nulls
			} else {
				cur.bucket = idx.byVal[value]
			}
		}
	}
	return cur.advance()
}

// Only push values already in the field's domain. Coercions, noncanonical
// date strings and nonbinary collations must be evaluated by SQLite alone.
func constraintValue(t *libc.TLS, arg uintptr, typ ValueType) (any, bool) {
	if sql.Xsqlite3_value_type(t, arg) == sql.SQLITE_BLOB {
		return nil, false
	}
	v := sqlValue(t, arg)
	if v == nil {
		return nil, true
	}
	switch typ {
	case TypeString:
		_, ok := v.(string)
		return v, ok
	case TypeInt:
		_, ok := v.(int64)
		return v, ok
	case TypeBool:
		i, ok := v.(int64)
		return i != 0, ok && (i == 0 || i == 1)
	case TypeTimestamp:
		s, ok := v.(string)
		if ok {
			ts, err := time.Parse(sqlTime, s)
			return ts, err == nil && s == ts.Format(sqlTime)
		}
	}
	return nil, false
}
func next(t *libc.TLS, p uintptr) int32 { return owner(t).cursors[p].advance() }
func (cur *cursor) advance() int32 {
	cur.pos++
	cur.index = cur.pos
	c := cur.c
	switch {
	case cur.pull != nil:
		var err error
		var ok bool
		cur.row, err, ok = cur.pull()
		if err != nil {
			if ctxErr := c.check(); ctxErr != nil {
				return c.fail(ctxErr)
			}
			return c.fail(err)
		}
		cur.done = !ok
	case cur.indexed:
		cur.done = cur.pos >= len(cur.bucket)
		if !cur.done {
			cur.index = cur.bucket[cur.pos]
		}
	default:
		cur.done = cur.pos >= len(cur.td.rows)
	}
	if !cur.done {
		c.stats.RowsExamined++
		if c.plan.materializes && (!c.plan.topK || c.stats.RowsExamined <= c.plan.limit+c.plan.offset) {
			if err := c.budget.chargeMemory(64); err != nil {
				return c.fail(err)
			}
		}
		if err := c.budget.chargeWork(c.ctx, 1); err != nil {
			return c.fail(err)
		}
	}
	return sql.SQLITE_OK
}
func eof(t *libc.TLS, p uintptr) int32 {
	if owner(t).cursors[p].done {
		return 1
	}
	return 0
}
func rowID(t *libc.TLS, p, out uintptr) int32 {
	c := owner(t)
	cur := c.cursors[p]
	id := int64(cur.index + 1)
	if cur.pull != nil {
		// Multi-index OR opens the virtual table more than once, possibly
		// with disjoint hints. A scan-local ordinal is not a SQLite rowid.
		key, _ := cur.row[MessageFieldID].(string)
		if key == "" {
			return c.fail(singleDiagError(DiagRuntime, "ERR_INVALID_SOURCE", "message source omitted key", Span{}, ""))
		}
		var ok bool
		id, ok = c.messageRows[key]
		if !ok {
			if err := c.budget.chargeMemory(int64(len(key)) + 64); err != nil {
				return c.fail(err)
			}
			if c.messageRows == nil {
				c.messageRows = make(map[string]int64)
			}
			id = int64(len(c.messageRows) + 1)
			c.messageRows[key] = id
		}
	}
	*native[int64](out) = id
	return sql.SQLITE_OK
}
func column(t *libc.TLS, p, ctx uintptr, col int32) int32 {
	cur := owner(t).cursors[p]
	j := int(col)
	fields := cur.td.schema.spec.Fields
	if j == len(fields) {
		sql.Xsqlite3_result_int64(t, ctx, int64(cur.index))
		return sql.SQLITE_OK
	}
	var v any
	if cur.pull != nil {
		f := fields[j]
		v = cur.row[f.Name]
		if v != nil {
			var err error
			v, err = normalizeFieldValue(EntityMessages, cur.index, f, v)
			if err != nil {
				return cur.c.fail(err)
			}
		}
	} else {
		v = cur.td.rows[cur.index][j]
	}
	if text, ok := v.(string); ok && len(text) >= 4096 {
		if err := cur.c.check(); err != nil {
			return cur.c.fail(err)
		}
		if err := cur.c.budget.chargeWork(cur.c.ctx, len(text)/4096); err != nil {
			return cur.c.fail(err)
		}
	}
	return resultValue(t, ctx, v)
}
