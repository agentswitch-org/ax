package session

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"strings"
)

// HistoryCheckpoint captures validated JSONL parser state at a committed byte
// boundary so append-only updates can parse only newly appended bytes without
// re-parsing earlier records.
type HistoryCheckpoint struct {
	Format       string
	CanAppend    bool
	NextCallSeq  int
	CodexModel   string
	CodexThought string
	PriorToolIDs map[string]struct{}
}

// HistoryReadResult holds the validated output of a strict history read.
type HistoryReadResult struct {
	Turns          []Turn
	CommittedBytes int64
	RawBytes       int64
	CommittedHash  [32]byte
	RawHash        [32]byte
	PartialTail    bool
	Checkpoint     HistoryCheckpoint
	TouchedPrior   bool
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

func decodeBlocksStrict(raw json.RawMessage) ([]contentBlock, string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, "", nil
	}
	switch trimmed[0] {
	case '"':
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return nil, "", fmt.Errorf("%w: %v", ErrMalformedRecord, err)
		}
		return nil, strings.TrimSpace(s), nil
	case '[':
		var blocks []contentBlock
		if err := json.Unmarshal(trimmed, &blocks); err != nil {
			return nil, "", fmt.Errorf("%w: %v", ErrMalformedRecord, err)
		}
		return blocks, "", nil
	default:
		return nil, "", fmt.Errorf("%w: unexpected message content", ErrMalformedRecord)
	}
}

func mergeToolIDs(prior map[string]struct{}, refs map[string]traceLoc) map[string]struct{} {
	if len(prior) == 0 && len(refs) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(prior)+len(refs))
	for id := range prior {
		out[id] = struct{}{}
	}
	for id := range refs {
		out[id] = struct{}{}
	}
	return out
}

func lastTurnRole(turns []Turn) string {
	if len(turns) == 0 {
		return ""
	}
	return turns[len(turns)-1].Role
}

func finalizeStrictHash(h hash.Hash) [32]byte {
	var sum [32]byte
	if h != nil {
		copy(sum[:], h.Sum(nil))
	}
	return sum
}

// ReadHistoryStrict parses a full JSONL transcript from byte 0 for forward
// history recovery. It fails on interior malformed records, malformed tails,
// and non-EOF I/O errors, while distinguishing an append-pending partial JSON
// object at EOF without advancing CommittedBytes past it.
func ReadHistoryStrict(ctx context.Context, format, id string, r io.Reader, path string) (HistoryReadResult, error) {
	return readHistoryJSONLStrict(ctx, format, id, r, path, sha256.New(), sha256.New(), nil)
}

// ReadHistoryDeltaStrict parses newly appended JSONL bytes starting at a
// cryptographically verified checkpoint boundary. committedHash and rawHash
// must already contain the SHA-256 state of the verified prefix. If any new
// record updates a prior tool call, TouchedPrior is reported so the caller can
// fall back to a full read from byte 0.
func ReadHistoryDeltaStrict(ctx context.Context, format, id string, r io.Reader, path string, committedHash, rawHash hash.Hash, cp HistoryCheckpoint) (HistoryReadResult, error) {
	if !cp.CanAppend || cp.Format != format {
		return HistoryReadResult{TouchedPrior: true}, nil
	}
	return readHistoryJSONLStrict(ctx, format, id, r, path, committedHash, rawHash, &cp)
}

func runStrictJSONL[T any](
	ctx context.Context,
	r io.Reader,
	committedHash, rawHash hash.Hash,
	format string,
	priorIDs map[string]struct{},
	ts *traceStream,
	consume func(*T) error,
	finish func() ([]Turn, bool, func(*HistoryCheckpoint)),
) (HistoryReadResult, error) {
	dec := newStrictRecordDecoder[T](r, committedHash, rawHash)
	for dec.Next() {
		if err := consume(&dec.Record); err != nil {
			return HistoryReadResult{}, err
		}
		if ts.touchedPrior {
			return HistoryReadResult{TouchedPrior: true}, nil
		}
	}
	if err := strictDecoderErr(ctx, dec.Err); err != nil {
		return HistoryReadResult{}, err
	}
	turns, canAppendExtra, fillCP := finish()
	cp := HistoryCheckpoint{
		Format:       format,
		CanAppend:    dec.EndsWithNewline && canAppendExtra && lastTurnRole(turns) != "trace",
		PriorToolIDs: mergeToolIDs(priorIDs, ts.refs),
	}
	if fillCP != nil {
		fillCP(&cp)
	}
	return HistoryReadResult{
		Turns:          turns,
		CommittedBytes: dec.Bytes,
		RawBytes:       dec.RawBytes,
		CommittedHash:  finalizeStrictHash(committedHash),
		RawHash:        finalizeStrictHash(rawHash),
		PartialTail:    dec.PartialTail,
		Checkpoint:     cp,
	}, nil
}

func readHistoryJSONLStrict(ctx context.Context, format, id string, r io.Reader, path string, committedHash, rawHash hash.Hash, cp *HistoryCheckpoint) (HistoryReadResult, error) {
	if err := ctx.Err(); err != nil {
		return HistoryReadResult{}, err
	}
	cr := contextReader{ctx: ctx, r: r}
	var priorIDs map[string]struct{}
	if cp != nil {
		priorIDs = cp.PriorToolIDs
	}

	switch format {
	case "antigravity", "agy":
		nextSeq := 0
		if cp != nil {
			nextSeq = cp.NextCallSeq
		}
		p := newAgyTraceParser(priorIDs, nextSeq)
		return runStrictJSONL[agyTraceRec](ctx, cr, committedHash, rawHash, format, priorIDs, p.ts,
			func(rec *agyTraceRec) error { p.add(*rec); return nil },
			func() ([]Turn, bool, func(*HistoryCheckpoint)) {
				return p.finish(), !p.hasOpenBatch(), func(c *HistoryCheckpoint) { c.NextCallSeq = p.nextCallSeq }
			})

	case "claude", "pi":
		p := newMessageBlockTraceParser(format == "claude", priorIDs)
		return runStrictJSONL[messageRecord](ctx, cr, committedHash, rawHash, format, priorIDs, p.ts,
			func(rec *messageRecord) error { return p.add(*rec, decodeBlocksStrict) },
			func() ([]Turn, bool, func(*HistoryCheckpoint)) { return p.ts.finish(), true, nil })

	case "omp":
		s := ompActivity{traceStream: newTraceStreamWithPrior(priorIDs), summary: true}
		return runStrictJSONL[ompRecord](ctx, cr, committedHash, rawHash, format, priorIDs, s.traceStream,
			func(rec *ompRecord) error { return s.addRecord(rec, true) },
			func() ([]Turn, bool, func(*HistoryCheckpoint)) { return s.finish(), len(s.jobs) == 0, nil })

	case "codex":
		model, thought := "", ""
		if cp != nil {
			model, thought = cp.CodexModel, cp.CodexThought
		}
		p := newCodexTraceParser(priorIDs, model, thought)
		return runStrictJSONL[codexTraceRec](ctx, cr, committedHash, rawHash, format, priorIDs, p.ts,
			func(rec *codexTraceRec) error { p.add(*rec); return nil },
			func() ([]Turn, bool, func(*HistoryCheckpoint)) {
				return p.ts.finish(), true, func(c *HistoryCheckpoint) { c.CodexModel, c.CodexThought = p.model, p.lastThought }
			})

	case "grok":
		p := newGrokTraceParser(path, id, priorIDs)
		return runStrictJSONL[grokTraceUpdate](ctx, cr, committedHash, rawHash, format, priorIDs, p.ts,
			func(rec *grokTraceUpdate) error { p.add(*rec); return nil },
			func() ([]Turn, bool, func(*HistoryCheckpoint)) {
				done := p.endedWithCompleted && p.buf.Len() == 0
				return p.finish(), done, nil
			})

	default:
		return HistoryReadResult{}, fmt.Errorf("%w: unsupported strict history format %q", ErrMalformedRecord, format)
	}
}

func strictDecoderErr(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

func writeUint64Hash(h hash.Hash, v uint64) {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], v)
	_, _ = h.Write(buf[:])
}

func writeLenPrefixed(h hash.Hash, b []byte) {
	writeUint64Hash(h, uint64(len(b)))
	_, _ = h.Write(b)
}

func writeLenPrefixedString(h hash.Hash, s string) {
	writeUint64Hash(h, uint64(len(s)))
	_, _ = io.WriteString(h, s)
}

func openCodeHistoryQueries(v2 bool) (msgQuery, partQuery string) {
	if v2 {
		return `SELECT m.id, m.type, m.time_created, m.data FROM session_message m WHERE m.session_id=? AND ` + openCodeV2Conversation + ` ORDER BY m.seq`,
			`SELECT p.message_id, p.type, p.data FROM session_part p WHERE p.session_id=? ORDER BY p.ordinal`
	}
	return `SELECT m.id, json_extract(m.data,'$.role'), m.time_created, m.data FROM message m WHERE m.session_id=? AND json_extract(m.data,'$.role') IN ('user','assistant') ORDER BY m.rowid`,
		`SELECT p.message_id, p.data FROM part p WHERE p.session_id=? ORDER BY p.time_created, p.id`
}

// ReadOpenCodeHistoryStrict reads a Session's complete OpenCode history inside
// a single read-only SQLite snapshot transaction, failing on any SQL, scan,
// row iteration, or JSON unmarshal error in either messages or parts.
func ReadOpenCodeHistoryStrict(ctx context.Context, database, id string, v2 bool) (HistoryReadResult, error) {
	if err := ctx.Err(); err != nil {
		return HistoryReadResult{}, err
	}
	db, err := openDatabase(database)
	if err != nil {
		return HistoryReadResult{}, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return HistoryReadResult{}, err
	}
	defer tx.Rollback()

	h := sha256.New()
	turns, err := loadOpenCodeHistory(ctx, tx, id, v2, true, h)
	if err != nil {
		return HistoryReadResult{}, err
	}
	digest := finalizeStrictHash(h)
	return HistoryReadResult{Turns: turns, CommittedHash: digest, RawHash: digest}, ctx.Err()
}
