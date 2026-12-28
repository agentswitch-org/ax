package axql

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"time"
)

const (
	defaultMaxJoinRows    = 200000
	defaultMaxGroups      = 100000
	defaultMaxWorkUnits   = 2000000
	defaultMaxMemoryBytes = 64 << 20 // 64 MiB
)

const (
	keyKindNull uint8 = iota
	keyKindString
	keyKindInt
	keyKindBool
	keyKindTime
	keyKindFloat
	keyKindDuration
)

type scalarKey struct {
	kind uint8
	s    string
	i    int64
	n    int32
}

func makeScalarKey(v any) scalarKey {
	if v == nil {
		return scalarKey{kind: keyKindNull}
	}
	switch x := v.(type) {
	case string:
		return scalarKey{kind: keyKindString, s: x}
	case int64:
		return scalarKey{kind: keyKindInt, i: x}
	case bool:
		if x {
			return scalarKey{kind: keyKindBool, i: 1}
		}
		return scalarKey{kind: keyKindBool, i: 0}
	case time.Time:
		u := x.UTC()
		return scalarKey{kind: keyKindTime, i: u.Unix(), n: int32(u.Nanosecond())}
	case float64:
		if x == 0 {
			x = 0
		}
		return scalarKey{kind: keyKindFloat, i: int64(math.Float64bits(x))}
	case time.Duration:
		return scalarKey{kind: keyKindDuration, i: int64(x)}
	default:
		return scalarKey{kind: keyKindNull}
	}
}

func appendEncodedScalarKey(dst []byte, k scalarKey) []byte {
	dst = append(dst, k.kind)
	switch k.kind {
	case keyKindNull:
		return dst
	case keyKindString:
		var lenBuf [8]byte
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(k.s)))
		dst = append(dst, lenBuf[:]...)
		return append(dst, k.s...)
	case keyKindTime:
		var buf [12]byte
		binary.LittleEndian.PutUint64(buf[:8], uint64(k.i))
		binary.LittleEndian.PutUint32(buf[8:], uint32(k.n))
		return append(dst, buf[:]...)
	default:
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], uint64(k.i))
		return append(dst, buf[:]...)
	}
}

type execBudget struct {
	maxJoinRows    int
	maxGroups      int
	maxWorkUnits   int
	maxMemoryBytes int64
	maxResultRows  int

	workUnits    int
	nextCtxCheck int
	memBytes     int64
}

func newExecBudget(opts RunOptions) *execBudget {
	maxJoin := opts.MaxJoinRows
	if maxJoin <= 0 {
		maxJoin = defaultMaxJoinRows
	}
	maxGroups := opts.MaxGroups
	if maxGroups <= 0 {
		maxGroups = defaultMaxGroups
	}
	maxWork := opts.MaxWorkUnits
	if maxWork <= 0 {
		maxWork = defaultMaxWorkUnits
	}
	maxMem := int64(opts.MaxMemoryBytes)
	if maxMem <= 0 {
		maxMem = defaultMaxMemoryBytes
	}
	return &execBudget{
		maxJoinRows:    maxJoin,
		maxGroups:      maxGroups,
		maxWorkUnits:   maxWork,
		maxMemoryBytes: maxMem,
		maxResultRows:  opts.MaxResultRows,
		nextCtxCheck:   1024,
	}
}

func (b *execBudget) chargeWork(ctx context.Context, units int) error {
	b.workUnits += units
	if b.workUnits >= b.nextCtxCheck {
		b.nextCtxCheck = b.workUnits + 1024
		if err := ctx.Err(); err != nil {
			return wrapCauseError(DiagRuntime, "ERR_CANCELED", "query execution canceled", Span{}, err)
		}
	}
	if b.workUnits > b.maxWorkUnits {
		return singleDiagError(
			DiagLimit,
			"ERR_WORK_BUDGET_EXCEEDED",
			fmt.Sprintf("query exceeded execution work budget of %d units", b.maxWorkUnits),
			Span{},
			"narrow the WHERE clause, add selective join predicates, or reduce LIMIT",
		)
	}
	return nil
}

func (b *execBudget) checkMemory(delta int64) error {
	if delta <= 0 {
		return nil
	}
	if delta > b.maxMemoryBytes-b.memBytes {
		return singleDiagError(
			DiagLimit,
			"ERR_MEMORY_BUDGET_EXCEEDED",
			fmt.Sprintf("query exceeded execution memory budget of %d bytes", b.maxMemoryBytes),
			Span{},
			"narrow the WHERE clause or reduce intermediate join/group cardinality",
		)
	}
	return nil
}

func (b *execBudget) chargeMemory(delta int64) error {
	if delta <= 0 {
		return nil
	}
	if err := b.checkMemory(delta); err != nil {
		return err
	}
	b.memBytes += delta
	return nil
}

func (b *execBudget) checkJoinRows(count int) error {
	if count > b.maxJoinRows {
		return singleDiagError(
			DiagLimit,
			"ERR_JOIN_ROW_BUDGET_EXCEEDED",
			fmt.Sprintf("join produced more than %d intermediate rows", b.maxJoinRows),
			Span{},
			"add more selective WHERE or ON predicates",
		)
	}
	return nil
}

func (b *execBudget) checkGroups(count int) error {
	if count > b.maxGroups {
		return singleDiagError(
			DiagLimit,
			"ERR_GROUP_BUDGET_EXCEEDED",
			fmt.Sprintf("GROUP BY exceeded maximum of %d distinct groups", b.maxGroups),
			Span{},
			"narrow the WHERE clause or group by a lower-cardinality expression",
		)
	}
	return nil
}

func (b *execBudget) checkResultRows(count int) error {
	if b.maxResultRows > 0 && count > b.maxResultRows {
		return singleDiagError(
			DiagLimit,
			"ERR_MAX_RESULT_ROWS",
			fmt.Sprintf("query matched more than maximum bounded result of %d rows; narrow the WHERE clause or add LIMIT", b.maxResultRows),
			Span{},
			"narrow the WHERE clause or add an explicit LIMIT",
		)
	}
	return nil
}

func computeGroupSourceKey(baseEntity string, hasGroupBy bool, keys []any) string {
	h := sha256.New()
	h.Write([]byte("ax-axql-grp-v1\x00"))
	var lenBuf [8]byte
	binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(baseEntity)))
	h.Write(lenBuf[:])
	h.Write([]byte(baseEntity))
	if !hasGroupBy {
		h.Write([]byte{0})
	} else {
		h.Write([]byte{1})
		var buf []byte
		for _, k := range keys {
			buf = appendEncodedScalarKey(buf[:0], makeScalarKey(k))
			h.Write(buf)
		}
	}
	sum := h.Sum(nil)
	return "grp:" + hex.EncodeToString(sum[:16])
}
