package axql

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"
)

type eqIndex struct {
	byVal map[any][]int
	nulls []int
}

type tableData struct {
	schema       *entitySchema
	rows         [][]any             // immutable after NewSnapshot
	refs         []any               // immutable after NewSnapshot
	dupKeys      map[string]struct{} // immutable after NewSnapshot; nil when all non-empty source keys are unique
	scanMessages func(context.Context, []MessageConstraint, func(Row) error) error

	mu      sync.RWMutex
	indexes map[int]*eqIndex
}

func newSnapshot(in SnapshotInput) (*Snapshot, error) {
	if len(in.SessionRefs) > 0 && len(in.SessionRefs) != len(in.Sessions) {
		return nil, singleDiagError(
			DiagRuntime,
			"ERR_SNAPSHOT_REFS_MISMATCH",
			fmt.Sprintf("len(SessionRefs)=%d does not match len(Sessions)=%d", len(in.SessionRefs), len(in.Sessions)),
			Span{},
			"leave SessionRefs empty or match len(Sessions)",
		)
	}
	if len(in.LocationRefs) > 0 && len(in.LocationRefs) != len(in.Locations) {
		return nil, singleDiagError(
			DiagRuntime,
			"ERR_SNAPSHOT_REFS_MISMATCH",
			fmt.Sprintf("len(LocationRefs)=%d does not match len(Locations)=%d", len(in.LocationRefs), len(in.Locations)),
			Span{},
			"leave LocationRefs empty or match len(Locations)",
		)
	}
	if len(in.HostRefs) > 0 && len(in.HostRefs) != len(in.Hosts) {
		return nil, singleDiagError(
			DiagRuntime,
			"ERR_SNAPSHOT_REFS_MISMATCH",
			fmt.Sprintf("len(HostRefs)=%d does not match len(Hosts)=%d", len(in.HostRefs), len(in.Hosts)),
			Span{},
			"leave HostRefs empty or match len(Hosts)",
		)
	}
	if len(in.MessageRefs) > 0 && len(in.MessageRefs) != len(in.Messages) {
		return nil, singleDiagError(
			DiagRuntime,
			"ERR_SNAPSHOT_REFS_MISMATCH",
			fmt.Sprintf("len(MessageRefs)=%d does not match len(Messages)=%d", len(in.MessageRefs), len(in.Messages)),
			Span{},
			"leave MessageRefs empty or match len(Messages)",
		)
	}
	if len(in.PaneRefs) > 0 && len(in.PaneRefs) != len(in.Panes) {
		return nil, singleDiagError(
			DiagRuntime,
			"ERR_SNAPSHOT_REFS_MISMATCH",
			fmt.Sprintf("len(PaneRefs)=%d does not match len(Panes)=%d", len(in.PaneRefs), len(in.Panes)),
			Span{},
			"leave PaneRefs empty or match len(Panes)",
		)
	}

	now := in.Now.UTC()
	if in.Now.IsZero() {
		now = time.Now().UTC()
	}

	sessTable, err := buildTableData(builtinRegistry.entities[EntitySessions], in.Sessions, in.SessionRefs)
	if err != nil {
		return nil, err
	}
	locTable, err := buildTableData(builtinRegistry.entities[EntityLocations], in.Locations, in.LocationRefs)
	if err != nil {
		return nil, err
	}

	hostTable, err := buildTableData(builtinRegistry.entities[EntityHosts], in.Hosts, in.HostRefs)
	if err != nil {
		return nil, err
	}

	msgTable, err := buildTableData(builtinRegistry.entities[EntityMessages], in.Messages, in.MessageRefs)
	if err != nil {
		return nil, err
	}

	if in.ScanMessages != nil && len(in.Messages) != 0 {
		return nil, singleDiagError(DiagRuntime, "ERR_SNAPSHOT_MESSAGES", "supply either Messages or ScanMessages, not both", Span{}, "")
	}
	msgTable.scanMessages = in.ScanMessages

	sessLocTable, err := buildTableData(builtinRegistry.entities[EntitySessionLocations], in.SessionLocations, nil)
	if err != nil {
		return nil, err
	}

	sessActTable, err := buildTableData(builtinRegistry.entities[EntitySessionActivity], in.SessionActivity, nil)
	if err != nil {
		return nil, err
	}

	locOccTable, err := buildTableData(builtinRegistry.entities[EntityLocationOccupancy], in.LocationOccupancy, nil)
	if err != nil {
		return nil, err
	}

	hostSumTable, err := buildTableData(builtinRegistry.entities[EntityHostSummary], in.HostSummary, nil)
	if err != nil {
		return nil, err
	}

	panesTable, err := buildTableData(builtinRegistry.localPanes, in.Panes, in.PaneRefs)
	if err != nil {
		return nil, err
	}

	return &Snapshot{
		now: now,
		tables: map[string]*tableData{
			EntitySessions:          sessTable,
			EntityLocations:         locTable,
			EntityHosts:             hostTable,
			EntityMessages:          msgTable,
			EntitySessionLocations:  sessLocTable,
			EntitySessionActivity:   sessActTable,
			EntityLocationOccupancy: locOccTable,
			EntityHostSummary:       hostSumTable,
			EntityPanes:             panesTable,
		},
	}, nil
}

func buildTableData(es *entitySchema, inputRows []Row, refs []any) (*tableData, error) {
	numFields := len(es.spec.Fields)
	rows := make([][]any, len(inputRows))

	var seen map[string]struct{}
	var dupKeys map[string]struct{}
	if len(inputRows) > 1 {
		seen = make(map[string]struct{}, len(inputRows))
	}

	for rowIdx, r := range inputRows {
		vals := make([]any, numFields)
		for fIdx, f := range es.spec.Fields {
			raw, ok := r[f.Name]
			if !ok || raw == nil {
				continue
			}
			norm, err := normalizeFieldValue(es.spec.Name, rowIdx, f, raw)
			if err != nil {
				return nil, err
			}
			vals[fIdx] = norm
		}
		rows[rowIdx] = vals
		if seen != nil {
			if k := rowSourceKey(es, vals); k != "" {
				if _, exists := seen[k]; exists {
					if dupKeys == nil {
						dupKeys = make(map[string]struct{})
					}
					dupKeys[k] = struct{}{}
				} else {
					seen[k] = struct{}{}
				}
			}
		}
	}

	var clonedRefs []any
	if len(refs) > 0 {
		clonedRefs = slices.Clone(refs)
	}

	return &tableData{
		schema:  es,
		rows:    rows,
		refs:    clonedRefs,
		dupKeys: dupKeys,
		indexes: make(map[int]*eqIndex),
	}, nil
}

func normalizeFieldValue(entity string, rowIdx int, f FieldSpec, raw any) (any, error) {
	switch f.Type {
	case TypeString:
		v, ok := raw.(string)
		if !ok {
			return nil, snapshotTypeError(entity, rowIdx, f, raw)
		}
		return v, nil
	case TypeBool:
		v, ok := raw.(bool)
		if !ok {
			return nil, snapshotTypeError(entity, rowIdx, f, raw)
		}
		return v, nil
	case TypeInt:
		v, ok := raw.(int64)
		if !ok {
			return nil, snapshotTypeError(entity, rowIdx, f, raw)
		}
		return v, nil
	case TypeFloat:
		v, ok := raw.(float64)
		if !ok || math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, snapshotTypeError(entity, rowIdx, f, raw)
		}
		if v == 0 {
			v = 0
		}
		return v, nil
	case TypeTimestamp:
		v, ok := raw.(time.Time)
		if !ok {
			return nil, snapshotTypeError(entity, rowIdx, f, raw)
		}
		if v.IsZero() {
			return nil, nil
		}
		return v.UTC(), nil
	default:
		return nil, snapshotTypeError(entity, rowIdx, f, raw)
	}
}

func snapshotTypeError(entity string, rowIdx int, f FieldSpec, raw any) *Error {
	return singleDiagError(
		DiagType,
		"ERR_SNAPSHOT_ROW_TYPE",
		fmt.Sprintf("%s[%d].%s expects %s, got %T", entity, rowIdx, f.Name, f.Type, raw),
		Span{},
		"Row values must use nil, string, bool, int64, or time.Time matching the schema",
	)
}

func (td *tableData) materializeRow(sourceIdx int) Row {
	vals := td.rows[sourceIdx]
	out := make(Row, len(vals))
	for i, f := range td.schema.spec.Fields {
		if vals[i] != nil {
			out[f.Name] = vals[i]
		}
	}
	return out
}

func (td *tableData) refAt(sourceIdx int) any {
	if len(td.refs) == 0 {
		return nil
	}
	return td.refs[sourceIdx]
}

func (td *tableData) stringField(sourceIdx, fieldIdx int) string {
	if fieldIdx < 0 {
		return ""
	}
	if v, ok := td.rows[sourceIdx][fieldIdx].(string); ok {
		return v
	}
	return ""
}

func rowSourceKey(es *entitySchema, vals []any) string {
	id, _ := vals[es.idFieldIdx].(string)
	return id
}

func (td *tableData) sourceKey(sourceIdx int) string {
	return rowSourceKey(td.schema, td.rows[sourceIdx])
}

func (td *tableData) owningSessionKey(sourceIdx int) string {
	if td == nil || !td.schema.hasSessionOwner {
		return ""
	}
	if td.schema.sessionIDFieldIdx >= 0 {
		return td.stringField(sourceIdx, td.schema.sessionIDFieldIdx)
	}
	return td.sourceKey(sourceIdx)
}

func (td *tableData) isDuplicateSourceKey(key string) bool {
	if td.dupKeys == nil {
		return false
	}
	_, dup := td.dupKeys[key]
	return dup
}

func (td *tableData) getOrBuildIndex(ctx context.Context, fieldIdx int) (*eqIndex, bool, error) {
	td.mu.RLock()
	existing := td.indexes[fieldIdx]
	td.mu.RUnlock()
	if existing != nil {
		return existing, false, nil
	}

	// Build lazily outside lock because td.rows is immutable after NewSnapshot.
	idx := &eqIndex{
		byVal: make(map[any][]int, min(len(td.rows), 64)),
	}
	for i, row := range td.rows {
		if i&1023 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, false, wrapCauseError(DiagRuntime, "ERR_CANCELED", "query canceled while building index", Span{}, err)
			}
		}
		v := row[fieldIdx]
		if v == nil {
			idx.nulls = append(idx.nulls, i)
		} else {
			idx.byVal[v] = append(idx.byVal[v], i)
		}
	}

	td.mu.Lock()
	if raced := td.indexes[fieldIdx]; raced != nil {
		td.mu.Unlock()
		return raced, false, nil
	}
	td.indexes[fieldIdx] = idx
	td.mu.Unlock()
	return idx, true, nil
}
