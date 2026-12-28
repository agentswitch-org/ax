package axql

import (
	"fmt"
	"math"
	"math/big"
	"strings"
	"time"

	"modernc.org/libc"
	sql "modernc.org/sqlite/lib"
)

// Fixed width, UTC: binary comparison retains nanosecond precision, while
// SQLite's own date functions can still consume the value as ISO 8601.
const sqlTime = "2006-01-02T15:04:05.000000000Z"

var scalarFunctions = []struct {
	name  string
	arity int32
}{
	{"now", 0}, {"current_datetime", 0}, {"ax_today", 0}, {"timestamp", 1}, {"duration", 1}, {"weeks", 1}, {"days", 1}, {"hours", 1}, {"minutes", 1}, {"seconds", 1}, {"ago", 1}, {"date_add", 2}, {"date_add", 3}, {"date_sub", 2}, {"date_sub", 3}, {"ax_diff", 2},
	{"contains", 2}, {"starts_with", 2}, {"ends_with", 2},
	{"ax_ilike", 2}, {"ax_ilike", 3},
	{"__ax_tally", 0}, {"__ax_join", -1}, {"__ax_keep", 1}, {"__ax_partition", 1},
}
var allowedFunctions = func() map[string]bool {
	m := map[string]bool{}
	m["__ax_avg_int"] = true
	m["like"], m["lower"], m["upper"] = true, true, true
	for _, f := range scalarFunctions {
		m[f.name] = true
	}
	for _, name := range strings.Fields(`abs char coalesce concat concat_ws format glob hex if ifnull iif instr length likelihood likely ltrim max min nullif octet_length printf quote replace round rtrim sign substr substring trim typeof unhex unicode unlikely unistr unistr_quote
 date time datetime julianday unixepoch strftime timediff current_time current_timestamp current_date
 avg count group_concat string_agg sum total min_by max_by median percentile percentile_cont percentile_disc
 row_number rank dense_rank percent_rank cume_dist ntile lag lead first_value last_value nth_value
 json json_array json_array_length json_error_position json_extract json_insert json_object json_patch json_pretty json_quote json_remove json_replace json_set json_type json_valid json_group_array json_group_object -> ->>
 acos acosh asin asinh atan atan2 atanh ceil ceiling cos cosh degrees exp floor ln log log10 log2 mod pi pow power radians sin sinh sqrt tan tanh trunc`) {
		m[name] = true
	}
	return m
}()

func (c *connection) registerFunctions() error {
	register := func(name string, n int32, id int, fn, step, final uintptr) error {
		s, err := libc.CString(name)
		if err != nil {
			return err
		}
		defer libc.Xfree(c.tls, s)
		flags := int32(sql.SQLITE_UTF8)
		if !strings.HasPrefix(name, "__ax_") {
			flags |= sql.SQLITE_DETERMINISTIC
		}
		rc := sql.Xsqlite3_create_function_v2(c.tls, c.db, s, n, flags, uintptr(id), fn, step, final, 0)
		if rc != sql.SQLITE_OK {
			return c.failure()
		}
		return nil
	}
	for i, f := range scalarFunctions {
		if err := register(f.name, f.arity, i, callback(scalar), 0, 0); err != nil {
			return err
		}
	}
	if err := register("__ax_avg_int", 1, 0, 0, callback(avgStep), callback(avgFinal)); err != nil {
		return err
	}
	for _, name := range []string{"min_by", "max_by"} {
		if err := register(name, 2, 0, 0, callback(firstStep), callback(firstFinal)); err != nil {
			return err
		}
	}
	return nil
}

// ORDER BY in the aggregate invocation does the comparison and tie breaking.
func firstStep(t *libc.TLS, ctx uintptr, n int32, args uintptr) {
	a := nativeSlice[uintptr](args, n)
	if sql.Xsqlite3_value_type(t, a[1]) == sql.SQLITE_NULL {
		return
	}
	p := sql.Xsqlite3_aggregate_context(t, ctx, 8)
	if p == 0 {
		sql.Xsqlite3_result_error_nomem(t, ctx)
		return
	}
	v := native[uintptr](p)
	if *v == 0 {
		*v = sql.Xsqlite3_value_dup(t, a[0])
		if *v == 0 {
			sql.Xsqlite3_result_error_nomem(t, ctx)
		}
	}
}
func firstFinal(t *libc.TLS, ctx uintptr) {
	p := sql.Xsqlite3_aggregate_context(t, ctx, 0)
	if p == 0 {
		return
	}
	v := *native[uintptr](p)
	if v != 0 {
		sql.Xsqlite3_result_value(t, ctx, v)
		sql.Xsqlite3_value_free(t, v)
	}
}

// SQLite's binary64 AVG can lose an entire unit on cancelling int64
// extremes. Preserve AX's exact integer-column average, rounding only once.
type integerAverage struct {
	sum   big.Int
	count int64
}

func avgStep(t *libc.TLS, ctx uintptr, n int32, args uintptr) {
	arg := nativeSlice[uintptr](args, n)[0]
	if sql.Xsqlite3_value_type(t, arg) == sql.SQLITE_NULL {
		return
	}
	key := sql.Xsqlite3_aggregate_context(t, ctx, 1)
	if key == 0 {
		sql.Xsqlite3_result_error_nomem(t, ctx)
		return
	}
	c := owner(t)
	if c.avg == nil {
		c.avg = make(map[uintptr]*integerAverage)
	}
	acc := c.avg[key]
	if acc == nil {
		acc = &integerAverage{}
		c.avg[key] = acc
	}
	acc.sum.Add(&acc.sum, big.NewInt(sql.Xsqlite3_value_int64(t, arg)))
	acc.count++
}
func avgFinal(t *libc.TLS, ctx uintptr) {
	key := sql.Xsqlite3_aggregate_context(t, ctx, 0)
	c := owner(t)
	if acc := c.avg[key]; acc != nil {
		delete(c.avg, key)
		v, _ := new(big.Rat).SetFrac(&acc.sum, big.NewInt(acc.count)).Float64()
		sql.Xsqlite3_result_double(t, ctx, v)
	}
}

func sqlValue(t *libc.TLS, arg uintptr) any {
	switch sql.Xsqlite3_value_type(t, arg) {
	case sql.SQLITE_NULL:
		return nil
	case sql.SQLITE_INTEGER:
		return sql.Xsqlite3_value_int64(t, arg)
	case sql.SQLITE_FLOAT:
		return sql.Xsqlite3_value_double(t, arg)
	default:
		return sqlText(t, arg)
	}
}
func sqlText(t *libc.TLS, arg uintptr) string {
	p := sql.Xsqlite3_value_text(t, arg)
	return string(libc.GoBytes(p, int(sql.Xsqlite3_value_bytes(t, arg))))
}
func resultValue(t *libc.TLS, ctx uintptr, v any) int32 {
	switch x := v.(type) {
	case nil:
		sql.Xsqlite3_result_null(t, ctx)
	case bool:
		var i int64
		if x {
			i = 1
		}
		sql.Xsqlite3_result_int64(t, ctx, i)
	case int64:
		sql.Xsqlite3_result_int64(t, ctx, x)
	case float64:
		sql.Xsqlite3_result_double(t, ctx, x)
	case time.Duration:
		sql.Xsqlite3_result_int64(t, ctx, int64(x))
		sql.Xsqlite3_result_subtype(t, ctx, 1)
	case time.Time:
		// Format directly into SQLite-owned storage. Extended years can
		// exceed the fixed-width timestamp; keep the general path for them.
		x = x.UTC()
		if year := x.Year(); year < 0 || year > 9999 {
			return resultText(t, ctx, x.Format(sqlTime))
		}
		p := sql.Xsqlite3_malloc(t, int32(len(sqlTime)+1))
		if p == 0 {
			return sql.SQLITE_NOMEM
		}
		buf := libc.GoBytes(p, len(sqlTime)+1)
		x.AppendFormat(buf[:0], sqlTime)
		buf[len(sqlTime)] = 0
		sql.Xsqlite3_result_text(t, ctx, p, int32(len(sqlTime)), callback(sql.Xsqlite3_free))
	case string:
		return resultText(t, ctx, x)
	default:
		return sql.SQLITE_MISMATCH
	}
	return sql.SQLITE_OK
}
func resultText(t *libc.TLS, ctx uintptr, s string) int32 {
	if len(s) > 8<<20 {
		return sql.SQLITE_TOOBIG
	}
	p := sql.Xsqlite3_malloc(t, int32(len(s)+1))
	if p == 0 {
		return sql.SQLITE_NOMEM
	}
	b := libc.GoBytes(p, len(s)+1)
	copy(b, s)
	b[len(s)] = 0
	sql.Xsqlite3_result_text(t, ctx, p, int32(len(s)), callback(sql.Xsqlite3_free))
	return sql.SQLITE_OK
}
func scalar(t *libc.TLS, ctx uintptr, n int32, args uintptr) {
	c := owner(t)
	name := scalarFunctions[sql.Xsqlite3_user_data(t, ctx)].name
	a := nativeSlice[uintptr](args, n)
	if name == "__ax_join" {
		c.joinedRows++
		if err := c.budget.checkJoinRows(c.joinedRows); err != nil {
			sql.Xsqlite3_result_error_code(t, ctx, c.fail(err))
			return
		}
		sql.Xsqlite3_result_int(t, ctx, 1)
		return
	}
	if name == "__ax_partition" && sql.Xsqlite3_value_type(t, a[0]) == sql.SQLITE_TEXT {
		// A partition only compares BINARY text for equality. Intern it once
		// instead of repeating the full key in every temporary sorter record.
		value := sqlText(t, a[0])
		id, found := c.partitions[value]
		if !found {
			if err := c.budget.chargeMemory(int64(len(value)) + 64); err != nil {
				sql.Xsqlite3_result_error_code(t, ctx, c.fail(err))
				return
			}
			if c.partitions == nil {
				c.partitions = make(map[string]int64)
			}
			id = int64(len(c.partitions) + 1)
			c.partitions[value] = id
		}
		sql.Xsqlite3_result_int64(t, ctx, id)
		return
	}
	if name == "__ax_keep" {
		if err := c.budget.chargeMemory(int64(sql.Xsqlite3_value_bytes(t, a[0])) + 64); err != nil {
			sql.Xsqlite3_result_error_code(t, ctx, c.fail(err))
			return
		}
		sql.Xsqlite3_result_value(t, ctx, a[0])
		return
	}
	for _, arg := range a {
		if sql.Xsqlite3_value_type(t, arg) == sql.SQLITE_NULL {
			sql.Xsqlite3_result_null(t, ctx)
			return
		}
	}
	v, err := c.call(name, a)
	if err != nil {
		sql.Xsqlite3_result_error_code(t, ctx, c.fail(err))
		return
	}
	if rc := resultValue(t, ctx, v); rc != sql.SQLITE_OK {
		sql.Xsqlite3_result_error_code(t, ctx, rc)
	}
}
func (c *connection) call(name string, a []uintptr) (any, error) {
	t := c.tls
	text := func(i int) string { return sqlText(t, a[i]) }
	stamp := func(i int) (time.Time, error) { return parseTimestampString(text(i), Span{}) }
	mismatch := func() error {
		return singleDiagError(DiagType, "ERR_TYPE_MISMATCH", fmt.Sprintf("invalid argument to %s", name), Span{}, "")
	}
	amount := func(i int, unit time.Duration) (time.Duration, error) {
		if sql.Xsqlite3_value_type(t, a[i]) == sql.SQLITE_TEXT {
			return parseDurationString(text(i), Span{})
		}
		if sql.Xsqlite3_value_type(t, a[i]) != sql.SQLITE_INTEGER {
			return 0, mismatch()
		}
		v := sql.Xsqlite3_value_int64(t, a[i])
		if sql.Xsqlite3_value_subtype(t, a[i]) == 1 {
			return time.Duration(v), nil
		}
		return scaleDuration(v, unit, Span{})
	}
	switch name {
	case "__ax_tally":
		c.tally++
		return int64(0), nil
	case "now", "current_datetime":
		return c.now, nil
	case "ax_today":
		return truncateUTCDate(c.now), nil
	case "timestamp":
		return stamp(0)
	case "duration":
		return parseDurationString(text(0), Span{})
	case "weeks", "days", "hours", "minutes", "seconds":
		return amount(0, durationUnitForFunc(strings.ToUpper(name)))
	case "ax_diff":
		x, err := stamp(0)
		if err != nil {
			return nil, err
		}
		y, err := stamp(1)
		return x.Sub(y), err
	case "date_add", "date_sub", "ago":
		ts := c.now
		i := 0
		unit := 24 * time.Hour
		if name != "ago" {
			var err error
			ts, err = stamp(0)
			if err != nil {
				return nil, err
			}
			i = 1
		}
		if len(a) == 3 {
			var ok bool
			unit, ok = parseUnitName(text(2))
			if !ok {
				return nil, mismatch()
			}
		}
		d, err := amount(i, unit)
		if err != nil {
			return nil, err
		}
		if name != "date_add" {
			if d == math.MinInt64 {
				return nil, singleDiagError(DiagRuntime, "ERR_DURATION_OVERFLOW", "duration overflow", Span{}, "")
			}
			d = -d
		}
		return ts.Add(d), nil
	case "contains", "starts_with", "ends_with":
		s := text(0)
		if err := c.check(); err != nil {
			return nil, err
		}
		switch name {
		case "contains":
			return strings.Contains(s, text(1)), nil
		case "starts_with":
			return strings.HasPrefix(s, text(1)), nil
		default:
			return strings.HasSuffix(s, text(1)), nil
		}
	case "ax_ilike":
		var esc rune
		var err error
		if len(a) == 3 {
			esc, err = parseEscapeRune(text(2), Span{})
			if err != nil {
				return nil, err
			}
		}
		pattern, hasEsc := text(0), len(a) == 3
		if c.likeCompiled == nil || c.likePattern != pattern || c.likeEscape != esc || c.likeHasEsc != hasEsc {
			c.likeCompiled, err = compileLike(pattern, hasEsc, esc, true, c.plan.limits, Span{})
			if err != nil {
				return nil, err
			}
			c.likePattern, c.likeEscape, c.likeHasEsc = pattern, esc, hasEsc
		}
		return matchLike(text(1), c.likeCompiled, c)
	}
	return nil, mismatch()
}
