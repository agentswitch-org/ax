package pickerview

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
)

// GroupTuple holds one row's ordered per-row scalar grouping values (detail
// rows are never collapsed by GROUP BY).
type GroupTuple struct {
	Values []any    // typed AXQL values in GroupExprs order
	Key    string   // deterministic composite bucket key (collision-free across dimensions)
	Labels []string // display label per dimension
}

// MatchedRow represents one matched row returned by executing a CompiledPlan.
type MatchedRow struct {
	SourceKey  string
	PickerKey  string
	SessionKey string
	RowIndex   int

	Session  *SessionIdentity
	Location *LocationIdentity
	Host     *HostIdentity
	Pane     *PaneIdentity

	Values []any      // projected table columns (excluding internal per-row group projections)
	Group  GroupTuple // non-empty when plan.GroupDimensions > 0
}

// EvalResult is the structured output of executing a CompiledPlan against a LiveSnapshot.
type EvalResult struct {
	Target       string
	Entity       string
	Aggregated   bool
	Now          time.Time
	Columns      []axql.Column
	Rows         []MatchedRow
	MatchedKeys  []string
	MatchedSet   map[string]bool
	TotalMatched int
	Stats        axql.ExecutionStats
}

// Eval executes plan against this immutable LiveSnapshot with zero disk I/O,
// zero transcript pulls, and zero side effects. Exceeding configured AXQL
// limits fails explicitly rather than silently truncating or broadening.
func (s *LiveSnapshot) Eval(ctx context.Context, plan *CompiledPlan) (*EvalResult, error) {
	if s == nil {
		return nil, fmt.Errorf("%w: snapshot is nil", ErrInvalidScope)
	}
	if plan == nil {
		return nil, fmt.Errorf("%w: plan is nil", ErrInvalidPreset)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if plan.Disabled {
		return &EvalResult{
			Target:     plan.Target,
			Entity:     plan.Target,
			Now:        s.now,
			MatchedSet: map[string]bool{},
		}, nil
	}
	if plan.Query == nil {
		return nil, fmt.Errorf("%w: compiled plan has no query", ErrInvalidPreset)
	}
	if plan.Query.RequiresTranscript() {
		return nil, fmt.Errorf("%w: query references transcript history", ErrTranscriptDisallowed)
	}

	maxRows := plan.MaxResultRows
	if maxRows <= 0 {
		maxRows = axql.DefaultLimits().MaxLimit
	}
	if lim, hasLim := plan.Query.Limit(); hasLim && lim > maxRows {
		return nil, fmt.Errorf("%w: LIMIT %d exceeds max_result_rows %d", ErrLimitExceeded, lim, maxRows)
	}

	execSnap := s.axqlSnap
	var postFilterSess map[string]bool
	var postFilterPanes map[string]bool

	if len(plan.LocationKeys) > 0 && (plan.Target == TargetSessions || plan.Target == TargetPanes || plan.Target == axql.EntitySessionLocations || plan.Target == "query") {
		_, hasLimit := plan.Query.Limit()
		_, hasOffset := plan.Query.Offset()
		needsDerived := plan.Target == "query" || plan.Target == axql.EntitySessionLocations ||
			plan.Aggregated ||
			plan.Query.HasWindows() ||
			len(plan.Query.Sources()) > 1 ||
			hasLimit ||
			hasOffset ||
			s.axqlSnap.Count(plan.Target) > maxRows
		if needsDerived {
			var err error
			execSnap, err = s.scopeSnapshotToLocations(plan.LocationKeys, plan.ExtraSessionKeys)
			if err != nil {
				return nil, err
			}
		} else if plan.Target == TargetSessions {
			postFilterSess = s.SessionsAtLocations(plan.LocationKeys, plan.ExtraSessionKeys)
		} else {
			postFilterPanes = s.PanesAtLocations(plan.LocationKeys)
		}
	}

	res, err := axql.Run(ctx, execSnap, plan.Query, axql.RunOptions{
		PageLimit:     maxRows + 1,
		PageOffset:    0,
		Now:           s.now,
		MaxResultRows: maxRows,
	})
	if err != nil {
		return nil, wrapPresetAXQLError(err)
	}

	logicalTotal := logicalSelectTotal(plan.Query, res.TotalMatched)
	if logicalTotal > maxRows || len(res.Rows) > maxRows {
		return nil, fmt.Errorf("%w: query matched %d rows, exceeding max_result_rows %d; narrow filter predicates or add LIMIT", ErrLimitExceeded, max(logicalTotal, len(res.Rows)), maxRows)
	}

	baseCols := plan.BaseColumnCount
	if baseCols < 0 || baseCols > len(res.Columns) {
		baseCols = len(res.Columns)
	}
	viewCols := slices.Clone(res.Columns[:baseCols])

	rows := make([]MatchedRow, 0, len(res.Rows))
	matchedKeys := make([]string, 0, len(res.Rows))
	matchedSet := make(map[string]bool, len(res.Rows)*2)

	for _, r := range res.Rows {
		mr := MatchedRow{SourceKey: r.SourceKey, RowIndex: -1}

		// Generic SQL can project a convincing key but has no AX owner.
		if !res.Aggregated && res.Entity != "query" {
			mr.PickerKey = r.SourceKey
			mr.SessionKey = r.SessionKey
			switch ref := r.SourceRef.(type) {
			case *SessionIdentity:
				mr.Session = ref
				mr.PickerKey = ref.PickerKey
				mr.RowIndex = ref.RowIndex
			case *LocationIdentity:
				mr.Location = ref
				mr.PickerKey = ref.RawKey
				mr.RowIndex = ref.RowIndex
			case *HostIdentity:
				mr.Host = ref
				mr.PickerKey = ref.Name
				mr.RowIndex = ref.RowIndex
			case *PaneIdentity:
				mr.Pane = ref
				mr.PickerKey = ref.PickerKey
				mr.RowIndex = ref.RowIndex
			}
			// Fallback identity correlation for built-in view entities without direct SourceRef.
			if mr.Session == nil && mr.SessionKey != "" {
				if id, ok := s.sessionsByKey[mr.SessionKey]; ok {
					mr.Session = id
					mr.PickerKey = id.PickerKey
					mr.RowIndex = id.RowIndex
				}
			}
			if mr.Location == nil && res.Entity == axql.EntityLocationOccupancy && mr.SourceKey != "" {
				if loc, ok := s.locationsByAXQL[mr.SourceKey]; ok {
					mr.Location = loc
					mr.PickerKey = loc.RawKey
					mr.RowIndex = loc.RowIndex
				}
			}
			if mr.Host == nil && res.Entity == axql.EntityHostSummary && mr.SourceKey != "" {
				if host, ok := s.hostsByAXQL[mr.SourceKey]; ok {
					mr.Host = host
					mr.PickerKey = host.Name
					mr.RowIndex = host.RowIndex
				}
			}
		}

		if postFilterSess != nil {
			if !postFilterSess[mr.PickerKey] && !postFilterSess[mr.SourceKey] && !postFilterSess[mr.SessionKey] {
				continue
			}
		}
		if postFilterPanes != nil {
			if !postFilterPanes[mr.PickerKey] && !postFilterPanes[mr.SourceKey] {
				continue
			}
		}

		if baseCols > 0 && len(r.Values) >= baseCols {
			mr.Values = slices.Clone(r.Values[:baseCols])
		}
		if plan.GroupDimensions > 0 && len(r.Values) >= baseCols+plan.GroupDimensions {
			mr.Group = s.buildGroupTuple(r.Values[baseCols:baseCols+plan.GroupDimensions], plan.GroupPreset, plan.GroupExprs)
		}

		rows = append(rows, mr)
		if mr.PickerKey != "" {
			matchedKeys = append(matchedKeys, mr.PickerKey)
			matchedSet[mr.PickerKey] = true
		}
		if mr.SourceKey != "" && res.Entity != "query" {
			matchedSet[mr.SourceKey] = true
		}
		if mr.Session != nil && mr.Session.AXQLKey != "" {
			matchedSet[mr.Session.AXQLKey] = true
		}
	}

	total := logicalTotal
	if postFilterSess != nil || postFilterPanes != nil {
		total = len(rows)
	}

	return &EvalResult{
		Target:       plan.Target,
		Entity:       res.Entity,
		Aggregated:   res.Aggregated,
		Now:          res.Now,
		Columns:      viewCols,
		Rows:         rows,
		MatchedKeys:  matchedKeys,
		MatchedSet:   matchedSet,
		TotalMatched: total,
		Stats:        res.Stats,
	}, nil
}

func (s *LiveSnapshot) buildGroupTuple(raw []any, gp *GroupPreset, groupExprs []string) GroupTuple {
	vals := slices.Clone(raw)
	labels := make([]string, len(vals))
	var keyBuf strings.Builder
	for i, v := range vals {
		if i > 0 {
			keyBuf.WriteByte('\x1f')
		}
		expr := ""
		if i < len(groupExprs) {
			expr = groupExprs[i]
		}
		labels[i] = s.formatGroupValue(v, gp, expr, i)
		encodeGroupKeyPart(&keyBuf, v)
	}
	return GroupTuple{
		Values: vals,
		Key:    keyBuf.String(),
		Labels: labels,
	}
}

func (s *LiveSnapshot) formatGroupValue(v any, gp *GroupPreset, expr string, dimIdx int) string {
	if v == nil {
		return "(none)"
	}
	if str, ok := v.(string); ok {
		if str == "" {
			return "(none)"
		}
		// Resolve opaque location keys back to display paths when the dimension
		// projects location_id (builtin "location" group, inherited panes
		// group, or user multi-dimension group expressions referencing location_id).
		isLocDim := (gp != nil && gp.NativeID == GroupLocation && dimIdx == 0) ||
			strings.Contains(strings.ToLower(expr), axql.SessionFieldLocationID)
		if isLocDim && strings.HasPrefix(str, "loc:") {
			if loc, ok := s.locationsByAXQL[str]; ok && loc.Path != "" {
				return sanitizeSingleLine(loc.Path)
			}
		}
		return sanitizeSingleLine(str)
	}
	switch x := v.(type) {
	case bool:
		if x {
			return "true"
		}
		return "false"
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return strconv.FormatFloat(x, 'g', -1, 64)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case time.Time:
		if x.IsZero() {
			return "(none)"
		}
		return x.UTC().Format("2006-01-02 15:04:05Z")
	default:
		return sanitizeSingleLine(fmt.Sprint(v))
	}
}

func encodeGroupKeyPart(b *strings.Builder, v any) {
	if v == nil {
		b.WriteString("N:")
		return
	}
	switch x := v.(type) {
	case string:
		b.WriteString("S:")
		b.WriteString(strconv.Itoa(len(x)))
		b.WriteByte(':')
		b.WriteString(x)
	case bool:
		if x {
			b.WriteString("B:1")
		} else {
			b.WriteString("B:0")
		}
	case int64:
		b.WriteString("I:")
		b.WriteString(strconv.FormatInt(x, 10))
	case float64:
		if x == 0 {
			x = 0
		}
		b.WriteString("F:")
		b.WriteString(strconv.FormatUint(math.Float64bits(x), 16))
	case time.Time:
		if x.IsZero() {
			b.WriteString("N:")
			return
		}
		b.WriteString("T:")
		b.WriteString(strconv.FormatInt(x.UTC().UnixNano(), 10))
	default:
		s := fmt.Sprint(v)
		b.WriteString("?:")
		b.WriteString(strconv.Itoa(len(s)))
		b.WriteByte(':')
		b.WriteString(s)
	}
}

func logicalSelectTotal(q *axql.Query, totalMatched int) int {
	start := 0
	if off, hasOff := q.Offset(); hasOff {
		start = min(off, totalMatched)
	}
	end := totalMatched
	if lim, hasLim := q.Limit(); hasLim {
		end = min(start+lim, totalMatched)
	}
	return max(0, end-start)
}
