package axql

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"math"
	"slices"
	"strings"
	"time"

	"modernc.org/libc"
	sql "modernc.org/sqlite/lib"
)

func runQuery(ctx context.Context, snap *Snapshot, q *Query, opts RunOptions) (*Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, wrapCauseError(DiagRuntime, "ERR_CANCELED", "query execution canceled", Span{}, err)
	}
	if snap == nil {
		return nil, singleDiagError(DiagRuntime, "ERR_NIL_SNAPSHOT", "snapshot must not be nil", Span{}, "")
	}
	if q == nil || q.plan == nil {
		return nil, singleDiagError(DiagRuntime, "ERR_NIL_QUERY", "query must not be nil", Span{}, "")
	}
	if opts.PageLimit < 0 || opts.PageOffset < 0 {
		return nil, singleDiagError(DiagSemantic, "ERR_INVALID_PAGE", "PageLimit and PageOffset must be non-negative", Span{}, "")
	}
	if opts.MaxJoinRows < 0 || opts.MaxGroups < 0 || opts.MaxWorkUnits < 0 || opts.MaxMemoryBytes < 0 || opts.MaxResultRows < 0 {
		return nil, singleDiagError(DiagSemantic, "ERR_INVALID_LIMIT", "execution budget bounds must be non-negative", Span{}, "")
	}

	plan := q.plan
	if plan.kind == StmtCreate {
		if opts.PageLimit != 0 || opts.PageOffset != 0 {
			return nil, singleDiagError(
				DiagSemantic,
				"ERR_CREATE_NO_LIMIT",
				"CREATE statements cannot be paged or limited via RunOptions",
				Span{},
				"leave PageLimit and PageOffset at 0 for CREATE previews",
			)
		}
		now := snap.now
		if !opts.Now.IsZero() {
			now = opts.Now.UTC()
		}
		return &Result{
			Kind:   StmtCreate,
			Entity: plan.entity.spec.Name,
			Now:    now,
			Create: &CreatePreview{
				Entity: plan.entity.spec.Name,
				Name:   plan.createName,
			},
			Stats: ExecutionStats{
				Strategy: "create",
			},
		}, nil
	}
	if plan.kind == StmtDelete && (opts.PageLimit != 0 || opts.PageOffset != 0) {
		return nil, singleDiagError(DiagSemantic, "ERR_DELETE_NO_LIMIT", "DELETE previews cannot be paged", Span{}, "")
	}
	if plan.kind == StmtUpdate && (opts.PageLimit != 0 || opts.PageOffset != 0) {
		return nil, singleDiagError(
			DiagSemantic,
			"ERR_UPDATE_NO_LIMIT",
			"UPDATE statements cannot be paged or limited via RunOptions",
			Span{},
			"leave PageLimit and PageOffset at 0 for UPDATE previews",
		)
	}

	now := snap.now
	if !opts.Now.IsZero() {
		now = opts.Now.UTC()
	}

	if plan.kind == StmtSelect && opts.MaxResultRows > 0 && plan.hasLimit && plan.limit > opts.MaxResultRows {
		return nil, singleDiagError(
			DiagLimit,
			"ERR_MAX_RESULT_ROWS",
			fmt.Sprintf("LIMIT %d exceeds maximum of %d", plan.limit, opts.MaxResultRows),
			Span{},
			"reduce LIMIT",
		)
	}

	c, err := acquire(ctx, plan, snap, now, opts)
	if err != nil {
		return nil, err
	}
	defer c.release()
	stmt, err := c.prepare(plan.sql)
	if err != nil {
		return nil, err
	}
	defer sql.Xsqlite3_finalize(c.tls, stmt)
	if err = c.check(); err != nil {
		return nil, err
	}
	var matched []int
	res := &Result{Kind: plan.kind, Entity: q.Entity(), Now: now, Aggregated: q.Aggregated(), Columns: q.Columns()}
	start := plan.offset + min(opts.PageOffset, math.MaxInt-plan.offset)
	for {
		rc := sql.Xsqlite3_step(c.tls, stmt)
		if rc == sql.SQLITE_DONE {
			break
		}
		if rc != sql.SQLITE_ROW {
			return nil, c.failure()
		}
		i := res.TotalMatched
		res.TotalMatched++
		if err := c.check(); err != nil {
			return nil, err
		}
		if len(plan.tableSources) > 1 {
			if err := c.budget.checkJoinRows(i + 1); err != nil {
				return nil, err
			}
		}
		if res.Aggregated {
			if err := c.budget.checkGroups(i + 1); err != nil {
				return nil, err
			}
		}
		if plan.kind != StmtSelect {
			if plan.hasLimit && i >= plan.limit {
				continue
			}
			if err := c.budget.chargeMemory(160); err != nil {
				return nil, err
			}
			idx := int(sql.Xsqlite3_column_int64(c.tls, stmt, 1))
			if sql.Xsqlite3_column_type(c.tls, stmt, 1) != sql.SQLITE_INTEGER || idx < 0 || idx >= snap.Count(q.Entity()) {
				return nil, singleDiagError(DiagRuntime, "ERR_UNSAFE_TARGETS", "invalid source identity", Span{}, "")
			}
			matched = append(matched, idx)
			continue
		}
		if plan.hasLimit && i-plan.offset >= plan.limit {
			continue
		}
		if err := c.budget.checkResultRows(i + 1 - plan.offset); err != nil {
			return nil, err
		}
		if i < start || opts.PageLimit > 0 && len(res.Rows) >= opts.PageLimit {
			continue
		}
		row, err := c.readRow(stmt)
		if err != nil {
			return nil, err
		}
		if plan.entity == genericEntity {
			row.SourceKey = "query:" + itoa(i)
		}
		// Wait for evidence of a dense scan before reserving a bounded
		// result slice. Point lookups and short pages need no extra capacity.
		if len(res.Rows) == 256 && c.stats.RowsExamined <= 512 && plan.identity && len(plan.tableSources) == 1 {
			n := min(snap.Count(res.Entity)-start, 8192, int(c.budget.maxMemoryBytes/int64(96+16*len(plan.columns))))
			for _, bound := range []int{opts.PageLimit, plan.limit, opts.MaxResultRows} {
				if bound > 0 {
					n = min(n, bound)
				}
			}
			if n > cap(res.Rows) {
				res.Rows = slices.Grow(res.Rows, n-len(res.Rows))
			}
		}
		res.Rows = append(res.Rows, row)
	}
	if err := c.check(); err != nil {
		return nil, err
	}
	if plan.topK {
		res.TotalMatched = c.tally
	}
	res.Stats = c.stats
	res.Stats.RowsMatched = res.TotalMatched
	if len(plan.tableSources) > 1 {
		res.Stats.Strategy = "sqlite_join"
	}
	if plan.kind != StmtSelect {
		return buildUpdateResult(ctx, plan, snap.tables[q.Entity()], matched, now, res.Stats)
	}
	end := res.TotalMatched
	if plan.hasLimit {
		end = min(end, plan.offset+plan.limit)
	}
	res.Offset = min(start, end)
	if opts.PageLimit == 0 && opts.PageOffset == 0 {
		end = res.TotalMatched
	}
	res.HasMore = res.Offset+len(res.Rows) < end
	return res, nil
}

func (c *connection) cell(stmt uintptr, i int, typ ValueType) (any, error) {
	t, j := c.tls, int32(i)
	switch sql.Xsqlite3_column_type(t, stmt, j) {
	case sql.SQLITE_NULL:
		return nil, nil
	case sql.SQLITE_INTEGER:
		v := sql.Xsqlite3_column_int64(t, stmt, j)
		switch typ {
		case TypeBool:
			return v != 0, nil
		case TypeFloat:
			return float64(v), nil
		}
		return v, nil
	case sql.SQLITE_FLOAT:
		v := sql.Xsqlite3_column_double(t, stmt, j)
		if v == 0 {
			v = 0
		}
		if typ == TypeInt && (v >= 9223372036854775808.0 || v < -9223372036854775808.0) {
			return nil, singleDiagError(DiagRuntime, "ERR_INT_OVERFLOW", "integer expression overflow", Span{}, "")
		}
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, singleDiagError(DiagRuntime, "ERR_FLOAT_OVERFLOW", "non-finite SQL number", Span{}, "")
		}
		return v, nil
	case sql.SQLITE_TEXT:
		ptr := sql.Xsqlite3_column_text(t, stmt, j)
		n := int(sql.Xsqlite3_column_bytes(t, stmt, j))
		if err := c.budget.chargeMemory(int64(n)); err != nil {
			return nil, err
		}
		s := string(libc.GoBytes(ptr, n))
		if typ == TypeTimestamp {
			return parseTimestampString(s, Span{})
		}
		return s, nil
	}
	return nil, singleDiagError(DiagType, "ERR_UNPROJECTABLE_TYPE", "BLOB results are not JSON scalar cells; use hex()", Span{}, "")
}

func (c *connection) readRow(stmt uintptr) (ResultRow, error) {
	p := c.plan
	row := ResultRow{SourceIndex: -1}
	if err := c.budget.chargeMemory(int64(96 + len(p.columns)*16)); err != nil {
		return row, err
	}
	row.Values = make([]any, len(p.columns))
	direct := len(p.directFields) > 0 && c.snap.tables[p.entity.spec.Name].scanMessages == nil
	if !direct {
		for i, col := range p.columns {
			v, err := c.cell(stmt, i, col.Type)
			if err != nil {
				return row, err
			}
			row.Values[i] = v
		}
	}
	j := len(p.columns)
	if !p.identity {
		if p.aggregated || p.distinct {
			keys := row.Values
			if len(p.groupKeys) > 0 {
				keys = make([]any, len(p.groupKeys))
				for i, pos := range p.groupKeys {
					if pos > 0 {
						keys[i] = row.Values[pos-1]
						continue
					}
					v, err := c.cell(stmt, j, TypeUnknown)
					j++
					if err != nil {
						return row, err
					}
					keys[i] = v
				}
			}
			row.SourceKey = computeGroupSourceKey(p.entity.spec.Name, true, keys)
		}
		return row, nil
	}
	var h hash.Hash
	if len(p.tableSources) > 1 {
		h = sha256.New()
	}
	for i, s := range p.tableSources {
		td := c.snap.tables[s.entity.spec.Name]
		idx := -1
		if sql.Xsqlite3_column_type(c.tls, stmt, int32(j)) == sql.SQLITE_INTEGER {
			idx = int(sql.Xsqlite3_column_int64(c.tls, stmt, int32(j)))
		}
		j++
		var key, session string
		if s.entity.spec.Name == EntityMessages {
			if idx >= 0 && td.scanMessages != nil {
				k, err := c.cell(stmt, j, TypeString)
				if err != nil {
					return row, err
				}
				key, _ = k.(string)
				sk, err := c.cell(stmt, j+1, TypeString)
				if err != nil {
					return row, err
				}
				session, _ = sk.(string)
				if key == "" || session == "" {
					return row, singleDiagError(DiagRuntime, "ERR_INVALID_SOURCE", "message source omitted a required key", Span{}, "")
				}
			}
			j += 2
		}
		if idx >= 0 && td.scanMessages == nil {
			if idx >= len(td.rows) {
				return row, singleDiagError(DiagRuntime, "ERR_INVALID_SOURCE", "invalid result source", Span{}, "")
			}
			if direct {
				// SQLite selected the row. Reuse immutable typed scalars instead
				// of copying strings and parsing the timestamps we just encoded.
				var size int64
				for k, field := range p.directFields {
					value := td.rows[idx][field]
					row.Values[k] = value
					switch v := value.(type) {
					case string:
						size += int64(len(v))
					case time.Time:
						size += int64(len(sqlTime))
					}
				}
				if err := c.budget.chargeMemory(size); err != nil {
					return row, err
				}
			}
			key = td.sourceKey(idx)
			session = td.owningSessionKey(idx)
			if i == 0 {
				row.SourceRef = td.refAt(idx)
			}
		}
		if i == 0 {
			row.SourceIndex = idx
			row.SourceKey = key
			row.SessionKey = session
		}
		if len(p.tableSources) > 1 {
			writeLenPrefixed(h, s.alias)
			writeLenPrefixed(h, s.entity.spec.Name)
			writeLenPrefixed(h, key)
			if key == "" || td.isDuplicateSourceKey(key) {
				writeLenPrefixed(h, itoa(idx))
			}
		}
	}
	if len(p.tableSources) > 1 {
		row.SourceKey = "join:" + hex.EncodeToString(h.Sum(nil)[:16])
	}
	return row, nil
}

func buildUpdateResult(ctx context.Context, plan *compiledPlan, td *tableData, matched []int, now time.Time, stats ExecutionStats) (*Result, error) {
	desiredStatus := ""
	desiredLocation := ""
	for _, a := range plan.assignments {
		switch a.Field {
		case SessionFieldStatus:
			desiredStatus, _ = a.Value.(string)
		case SessionFieldLocation:
			desiredLocation, _ = a.Value.(string)
		}
	}

	es := plan.entity
	targets := make([]UpdateTarget, len(matched))
	for i, srcIdx := range matched {
		if i&1023 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, wrapCauseError(DiagRuntime, "ERR_CANCELED", "query execution canceled", Span{}, err)
			}
		}
		targets[i] = UpdateTarget{
			SourceIndex:     srcIdx,
			SourceKey:       td.sourceKey(srcIdx),
			SessionID:       td.stringField(srcIdx, es.idFieldIdx),
			SourceRef:       td.refAt(srcIdx),
			CurrentStatus:   td.stringField(srcIdx, es.statusFieldIdx),
			DesiredStatus:   desiredStatus,
			DesiredLocation: desiredLocation,
			Description:     td.stringField(srcIdx, es.descFieldIdx),
			Target:          td.stringField(srcIdx, es.locationFieldIdx),
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, wrapCauseError(DiagRuntime, "ERR_CANCELED", "query execution canceled", Span{}, err)
	}

	return &Result{
		Kind:         plan.kind,
		Entity:       es.spec.Name,
		Now:          now,
		TotalMatched: len(targets),
		Update: &UpdatePreview{
			Entity:      es.spec.Name,
			Assignments: slices.Clone(plan.assignments),
			Targets:     targets,
		},
		Stats: stats,
	}, nil
}

// The LIKE scalar uses bounded wildcard matching rather than recursive
// backtracking. SQLite supplies the operands, NULLs and ESCAPE clause.
func matchLike(s string, pat *compiledLikePattern, c *connection) (bool, error) {
	if err := c.check(); err != nil {
		return false, err
	}
	if pat.caseInsensitive {
		s = strings.ToLower(s)
	}
	text := []rune(s)
	toks := pat.tokens
	ti, pi := 0, 0
	starIdx := -1
	matchIdx := 0
	steps := 0

	for ti < len(text) {
		steps++
		if steps&4095 == 0 {
			if err := c.budget.chargeWork(c.ctx, 4); err != nil {
				return false, err
			}
			if err := c.check(); err != nil {
				return false, err
			}
		}
		if pi < len(toks) && (toks[pi].anyOne || (!toks[pi].anyMany && toks[pi].ch == text[ti])) {
			ti++
			pi++
		} else if pi < len(toks) && toks[pi].anyMany {
			starIdx = pi
			matchIdx = ti
			pi++
		} else if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			ti = matchIdx
		} else {
			return false, nil
		}
	}
	for pi < len(toks) && toks[pi].anyMany {
		pi++
	}
	return pi == len(toks), nil
}
