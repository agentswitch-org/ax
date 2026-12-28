package session

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
)

const maxExternalCanonicalTurns = 100000

// CanonicalMessage represents one visible, saved conversational message in
// native transcript order, excluding terminal screens, raw tool inputs/outputs,
// hidden reasoning, and internal metadata or trace records.
type CanonicalMessage struct {
	Role      string
	Text      string
	Timestamp time.Time
}

// MessageCheckpoint captures validated JSONL parser state at a committed byte
// boundary so append-only updates can parse only newly appended bytes without
// re-parsing earlier records.
type MessageCheckpoint struct {
	Format    string `json:"format"`
	CanAppend bool   `json:"can_append"`
}

// MessageReadResult holds validated metadata for a strict canonical message read.
type MessageReadResult struct {
	CommittedBytes int64
	RawBytes       int64
	CommittedHash  [32]byte
	RawHash        [32]byte
	PartialTail    bool
	Checkpoint     MessageCheckpoint
}

// CanonicalFormat normalizes supported harness format aliases.
func CanonicalFormat(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "agy":
		return "antigravity"
	default:
		return strings.TrimSpace(format)
	}
}

func parseCanonicalTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t, err = time.Parse("2006-01-02 15:04:05.999999999-07:00", s)
		if err != nil {
			return time.Time{}
		}
	}
	if t.IsZero() || t.Year() <= 1 {
		return time.Time{}
	}
	return t.UTC()
}

type codexInternalTag struct {
	open  string
	close string
}

var codexInternalTags = []codexInternalTag{
	{open: "<environment_context>", close: "</environment_context>"},
	{open: "<user_instructions>", close: "</user_instructions>"},
	{open: "<permissions instructions>", close: "</permissions instructions>"},
	{open: "<INSTRUCTIONS>", close: "</INSTRUCTIONS>"},
	{open: "<collaboration_mode>", close: "</collaboration_mode>"},
	{open: "<TURN_ABORTED>", close: "</TURN_ABORTED>"},
	{open: "<turn_aborted>", close: "</turn_aborted>"},
}

// stripCodexInternalUserText removes recognized Codex-injected internal
// environment/instruction envelopes while preserving visible user text in
// mixed records and leaving ordinary user prose mentioning those tags intact.
func stripCodexInternalUserText(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	for {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" {
			return ""
		}
		changed := false
		if strings.HasPrefix(trimmed, "# AGENTS.md instructions") {
			if openIdx := strings.Index(trimmed, "<INSTRUCTIONS>"); openIdx >= 0 {
				if closeIdx := strings.Index(trimmed[openIdx:], "</INSTRUCTIONS>"); closeIdx >= 0 {
					s = trimmed[openIdx+closeIdx+len("</INSTRUCTIONS>"):]
					changed = true
				} else {
					return ""
				}
			}
		}
		if !changed {
			for _, tag := range codexInternalTags {
				if strings.HasPrefix(trimmed, tag.open) {
					if closeIdx := strings.Index(trimmed[len(tag.open):], tag.close); closeIdx >= 0 {
						s = trimmed[len(tag.open)+closeIdx+len(tag.close):]
						changed = true
					} else {
						return ""
					}
					break
				}
			}
		}
		if !changed {
			s = trimmed
			break
		}
	}

	for {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" {
			return ""
		}
		changed := false
		for _, tag := range codexInternalTags {
			if !strings.HasSuffix(trimmed, tag.close) {
				continue
			}
			body := trimmed[:len(trimmed)-len(tag.close)]
			openIdx := strings.LastIndex(body, "\n"+tag.open)
			if openIdx < 0 {
				continue
			}
			cut := openIdx
			if tag.open == "<INSTRUCTIONS>" {
				prefix := strings.TrimRight(body[:openIdx], " \t\r\n")
				lineStart := strings.LastIndexByte(prefix, '\n') + 1
				if strings.HasPrefix(prefix[lineStart:], "# AGENTS.md instructions") {
					cut = lineStart
				}
			}
			s = body[:cut]
			changed = true
			break
		}
		if !changed {
			return trimmed
		}
	}
}

func extractCanonicalTextStrict(raw json.RawMessage, allowCodexTypes, filterCodexUser bool) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil
	}
	clean := func(s string) string {
		if filterCodexUser {
			return stripCodexInternalUserText(s)
		}
		return strings.TrimSpace(s)
	}
	switch trimmed[0] {
	case '"':
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return "", fmt.Errorf("%w: %v", ErrMalformedRecord, err)
		}
		return clean(s), nil
	case '[':
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(trimmed, &blocks); err != nil {
			return "", fmt.Errorf("%w: %v", ErrMalformedRecord, err)
		}
		var b strings.Builder
		for _, blk := range blocks {
			allowed := blk.Type == "text" || (allowCodexTypes && (blk.Type == "input_text" || blk.Type == "output_text"))
			if !allowed {
				continue
			}
			if part := clean(blk.Text); part != "" {
				if b.Len() > 0 {
					b.WriteByte('\n')
				}
				b.WriteString(part)
			}
		}
		return b.String(), nil
	default:
		return "", fmt.Errorf("%w: unexpected message content", ErrMalformedRecord)
	}
}

// ReadCanonicalMessagesStrict streams canonical conversational messages from a
// JSONL transcript starting at byte 0. It fails on interior malformed records,
// non-object records, and non-EOF I/O errors while leaving an append-pending
// partial JSON object at EOF uncommitted.
func ReadCanonicalMessagesStrict(ctx context.Context, format, id string, r io.Reader, path string, emit func(CanonicalMessage) error) (MessageReadResult, error) {
	return readCanonicalMessagesJSONLStrict(ctx, CanonicalFormat(format), id, r, path, sha256.New(), sha256.New(), nil, emit)
}

// ReadCanonicalMessagesDeltaStrict streams newly appended canonical JSONL
// messages starting from a verified checkpoint boundary. committedHash and
// rawHash must already contain the SHA-256 state of the verified prefix.
func ReadCanonicalMessagesDeltaStrict(ctx context.Context, format, id string, r io.Reader, path string, committedHash, rawHash hash.Hash, cp MessageCheckpoint, emit func(CanonicalMessage) error) (MessageReadResult, error) {
	format = CanonicalFormat(format)
	if !cp.CanAppend || cp.Format != format {
		return MessageReadResult{}, fmt.Errorf("%w: incompatible message checkpoint", ErrMalformedRecord)
	}
	return readCanonicalMessagesJSONLStrict(ctx, format, id, r, path, committedHash, rawHash, &cp, emit)
}

func runStrictCanonicalJSONL[T any](
	ctx context.Context,
	r io.Reader,
	committedHash, rawHash hash.Hash,
	format string,
	consume func(*T) error,
	finish func() (bool, error),
) (MessageReadResult, error) {
	dec := newStrictRecordDecoder[T](r, committedHash, rawHash)
	for dec.Next() {
		if err := ctx.Err(); err != nil {
			return MessageReadResult{}, err
		}
		if err := consume(&dec.Record); err != nil {
			return MessageReadResult{}, err
		}
	}
	if err := strictDecoderErr(ctx, dec.Err); err != nil {
		return MessageReadResult{}, err
	}
	canAppendExtra := true
	if finish != nil {
		var err error
		canAppendExtra, err = finish()
		if err != nil {
			return MessageReadResult{}, err
		}
	}
	return MessageReadResult{
		CommittedBytes: dec.Bytes,
		RawBytes:       dec.RawBytes,
		CommittedHash:  finalizeStrictHash(committedHash),
		RawHash:        finalizeStrictHash(rawHash),
		PartialTail:    dec.PartialTail,
		Checkpoint: MessageCheckpoint{
			Format:    format,
			CanAppend: dec.EndsWithNewline && canAppendExtra,
		},
	}, nil
}

type codexCanonicalRec struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	Payload   struct {
		Type    string          `json:"type"`
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"payload"`
}

func readCanonicalMessagesJSONLStrict(
	ctx context.Context,
	format, id string,
	r io.Reader,
	path string,
	committedHash, rawHash hash.Hash,
	_ *MessageCheckpoint,
	emit func(CanonicalMessage) error,
) (MessageReadResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return MessageReadResult{}, err
	}
	if emit == nil {
		return MessageReadResult{}, errors.New("canonical message emit callback must not be nil")
	}
	cr := contextReader{ctx: ctx, r: r}

	switch format {
	case "antigravity":
		return runStrictCanonicalJSONL[antigravityRecord](ctx, cr, committedHash, rawHash, format,
			func(rec *antigravityRecord) error {
				if rec.failed() {
					return nil
				}
				var role, text string
				switch rec.Type {
				case "USER_INPUT":
					role, text = "user", rec.text()
				case "PLANNER_RESPONSE":
					role, text = "assistant", strings.TrimSpace(rec.Content)
				default:
					return nil
				}
				if text == "" {
					return nil
				}
				return emit(CanonicalMessage{Role: role, Text: text, Timestamp: parseCanonicalTime(rec.CreatedAt)})
			},
			nil,
		)

	case "claude":
		return runStrictCanonicalJSONL[messageRecord](ctx, cr, committedHash, rawHash, format,
			func(rec *messageRecord) error {
				if rec.IsMeta {
					return nil
				}
				role := rec.role(true)
				if role == "" {
					return nil
				}
				if role == "assistant" && rec.failed(true) {
					return nil
				}
				text, err := extractCanonicalTextStrict(rec.Message.Content, false, false)
				if err != nil {
					return err
				}
				if text == "" {
					return nil
				}
				return emit(CanonicalMessage{Role: role, Text: text, Timestamp: parseCanonicalTime(rec.Timestamp)})
			},
			nil,
		)

	case "pi", "omp":
		isOMP := format == "omp"
		return runStrictCanonicalJSONL[messageRecord](ctx, cr, committedHash, rawHash, format,
			func(rec *messageRecord) error {
				if rec.Type != "message" {
					return nil
				}
				role := rec.Message.Role
				switch role {
				case "user", "system", "tool":
				case "assistant":
					if rec.failed(false) || (isOMP && rec.Message.PiStop == "aborted") {
						return nil
					}
				default:
					// Explicitly exclude raw toolResult and non-conversational roles.
					return nil
				}
				text, err := extractCanonicalTextStrict(rec.Message.Content, false, false)
				if err != nil {
					return err
				}
				if text == "" {
					return nil
				}
				return emit(CanonicalMessage{Role: role, Text: text, Timestamp: parseCanonicalTime(rec.Timestamp)})
			},
			nil,
		)

	case "codex":
		return runStrictCanonicalJSONL[codexCanonicalRec](ctx, cr, committedHash, rawHash, format,
			func(rec *codexCanonicalRec) error {
				if rec.Type != "response_item" || rec.Payload.Type != "message" {
					return nil
				}
				role := rec.Payload.Role
				if role != "user" && role != "assistant" {
					return nil
				}
				text, err := extractCanonicalTextStrict(rec.Payload.Content, true, role == "user")
				if err != nil {
					return err
				}
				if text == "" {
					return nil
				}
				return emit(CanonicalMessage{Role: role, Text: text, Timestamp: parseCanonicalTime(rec.Timestamp)})
			},
			nil,
		)

	case "grok":
		if id == "" && path != "" {
			id = filepath.Base(filepath.Dir(path))
		}
		var (
			bufRole            string
			bufAt              time.Time
			buf                strings.Builder
			endedWithCompleted bool
		)
		flush := func() error {
			if buf.Len() == 0 {
				bufRole, bufAt = "", time.Time{}
				return nil
			}
			role, at, text := bufRole, bufAt, strings.TrimSpace(buf.String())
			buf.Reset()
			bufRole, bufAt = "", time.Time{}
			if text == "" {
				return nil
			}
			return emit(CanonicalMessage{Role: role, Text: text, Timestamp: at})
		}
		return runStrictCanonicalJSONL[grokUpdate](ctx, cr, committedHash, rawHash, format,
			func(rec *grokUpdate) error {
				if id != "" && rec.Params.SessionID != id {
					return nil
				}
				u := rec.Params.Update
				if rec.Method == "_x.ai/session/update" && u.SessionUpdate == "turn_completed" {
					if err := flush(); err != nil {
						return err
					}
					endedWithCompleted = true
					return nil
				}
				if rec.Method != "session/update" {
					return nil
				}
				endedWithCompleted = false
				var role string
				switch u.SessionUpdate {
				case "user_message_chunk":
					role = "user"
				case "agent_message_chunk":
					role = "assistant"
				default:
					return flush()
				}
				if u.Content.Type != "text" || u.Content.Text == "" {
					return nil
				}
				if bufRole != role {
					if err := flush(); err != nil {
						return err
					}
					bufRole = role
					bufAt = grokStamp(rec.Micros, rec.Timestamp, true)
				}
				buf.WriteString(u.Content.Text)
				return nil
			},
			func() (bool, error) {
				canAppend := endedWithCompleted && buf.Len() == 0
				if err := flush(); err != nil {
					return false, err
				}
				return canAppend, nil
			},
		)

	default:
		return MessageReadResult{}, fmt.Errorf("%w: unsupported canonical message format %q", ErrMalformedRecord, format)
	}
}

// OpenCodeCanonicalReader reuses a single read-only SQLite connection across
// multiple OpenCode sessions sharing the same database file.
type OpenCodeCanonicalReader struct {
	db *sql.DB
}

func NewOpenCodeCanonicalReader(database string) (*OpenCodeCanonicalReader, error) {
	db, err := openDatabase(database)
	if err != nil {
		return nil, err
	}
	return &OpenCodeCanonicalReader{db: db}, nil
}

func (r *OpenCodeCanonicalReader) Close() error {
	if r == nil || r.db == nil {
		return nil
	}
	err := r.db.Close()
	r.db = nil
	return err
}

// SessionExists reports whether id is still present in the OpenCode database
// inside a read-only snapshot transaction.
func (r *OpenCodeCanonicalReader) SessionExists(ctx context.Context, id string, v2 bool) (bool, error) {
	if r == nil || r.db == nil {
		return false, sql.ErrConnDone
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	query := `SELECT 1 FROM session WHERE id=? LIMIT 1`
	if v2 {
		query = `SELECT 1 FROM session_v2 WHERE id=? LIMIT 1`
	}
	var one int
	err := r.db.QueryRowContext(ctx, query, id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		// Some test/legacy stores populate only message/session_message tables.
		msgQuery := `SELECT 1 FROM message WHERE session_id=? LIMIT 1`
		if v2 {
			msgQuery = `SELECT 1 FROM session_message WHERE session_id=? LIMIT 1`
		}
		err = r.db.QueryRowContext(ctx, msgQuery, id).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return true, nil
	}
	if err != nil {
		// Table may be absent when store schema has no session table; check messages table.
		if strings.Contains(err.Error(), "no such table") {
			msgQuery := `SELECT 1 FROM message WHERE session_id=? LIMIT 1`
			if v2 {
				msgQuery = `SELECT 1 FROM session_message WHERE session_id=? LIMIT 1`
			}
			err2 := r.db.QueryRowContext(ctx, msgQuery, id).Scan(&one)
			if errors.Is(err2, sql.ErrNoRows) {
				return false, nil
			}
			if err2 != nil {
				return false, err2
			}
			return true, nil
		}
		return false, err
	}
	return true, nil
}

// ReadSession streams canonical conversational messages for one OpenCode
// session inside a single read-only SQLite snapshot transaction, failing on any
// SQL, scan, row iteration, or JSON unmarshal error.
func (r *OpenCodeCanonicalReader) ReadSession(ctx context.Context, id string, v2 bool, emit func(CanonicalMessage) error) (MessageReadResult, error) {
	res, _, err := r.ReadSessionIfChanged(ctx, id, v2, nil, emit)
	return res, err
}

// ReadSessionIfChanged computes the session's canonical SHA-256 digest inside
// a single read-only SQLite snapshot transaction before invoking emit. When
// expectedHash matches the computed digest, emit is never called and
// unchanged=true is returned without re-reading the database.
func (r *OpenCodeCanonicalReader) ReadSessionIfChanged(
	ctx context.Context,
	id string,
	v2 bool,
	expectedHash []byte,
	emit func(CanonicalMessage) error,
) (MessageReadResult, bool, error) {
	if r == nil || r.db == nil {
		return MessageReadResult{}, false, sql.ErrConnDone
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return MessageReadResult{}, false, err
	}
	if emit == nil {
		return MessageReadResult{}, false, errors.New("canonical message emit callback must not be nil")
	}

	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return MessageReadResult{}, false, err
	}
	defer tx.Rollback()

	msgQuery := `SELECT m.id, json_extract(m.data,'$.role'), m.time_created, m.data FROM message m WHERE m.session_id=? AND json_extract(m.data,'$.role') IN ('user','assistant') ORDER BY m.rowid`
	partQuery := `SELECT p.message_id, p.data FROM part p WHERE p.session_id=? ORDER BY p.time_created, p.id`
	if v2 {
		msgQuery = `SELECT m.id, m.type, m.time_created, m.data FROM session_message m WHERE m.session_id=? AND m.type IN ('user','assistant') ORDER BY m.seq`
		partQuery = `SELECT p.message_id, p.type, p.data FROM session_part p WHERE p.session_id=? ORDER BY p.ordinal`
	}

	h := sha256.New()
	ver := byte(1)
	if v2 {
		ver = 2
	}
	_, _ = h.Write([]byte{ver})

	rows, err := tx.QueryContext(ctx, msgQuery, id)
	if err != nil {
		return MessageReadResult{}, false, err
	}
	var msgs []openCodeMsgRow
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			rows.Close()
			return MessageReadResult{}, false, err
		}
		var mr openCodeMsgRow
		if err := rows.Scan(&mr.id, &mr.role, &mr.created, &mr.data); err != nil {
			rows.Close()
			return MessageReadResult{}, false, err
		}
		writeLenPrefixedString(h, mr.id)
		writeLenPrefixedString(h, mr.role)
		writeUint64Hash(h, uint64(mr.created))
		writeLenPrefixed(h, mr.data)
		mr.data = bytes.Clone(mr.data)
		msgs = append(msgs, mr)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return MessageReadResult{}, false, err
	}
	rows.Close()
	_, _ = h.Write([]byte{0xff})

	textPartsByMsg := map[string][]string{}
	pRows, err := tx.QueryContext(ctx, partQuery, id)
	if err != nil {
		return MessageReadResult{}, false, err
	}
	for pRows.Next() {
		if err := ctx.Err(); err != nil {
			pRows.Close()
			return MessageReadResult{}, false, err
		}
		mid, pType, pData, p, err := scanOpenCodePart(pRows, v2, true)
		if err != nil {
			pRows.Close()
			return MessageReadResult{}, false, err
		}
		writeLenPrefixedString(h, mid)
		writeLenPrefixedString(h, pType)
		writeLenPrefixed(h, pData)
		if p.Type == "text" && !p.Synthetic {
			if t := strings.TrimSpace(p.Text); t != "" {
				textPartsByMsg[mid] = append(textPartsByMsg[mid], t)
			}
		}
	}
	if err := pRows.Err(); err != nil {
		pRows.Close()
		return MessageReadResult{}, false, err
	}
	pRows.Close()

	digest := finalizeStrictHash(h)
	if len(expectedHash) == sha256.Size && bytes.Equal(digest[:], expectedHash) {
		return MessageReadResult{
			CommittedHash: digest,
			RawHash:       digest,
		}, true, ctx.Err()
	}

	for _, mr := range msgs {
		if err := ctx.Err(); err != nil {
			return MessageReadResult{}, false, err
		}
		var m openCodeMessage
		if err := json.Unmarshal(mr.data, &m); err != nil {
			return MessageReadResult{}, false, fmt.Errorf("%w: opencode message: %v", ErrMalformedRecord, err)
		}
		if mr.role == "assistant" && m.failure(mr.role) != "" {
			continue
		}
		var at time.Time
		if mr.created > 0 {
			at = time.UnixMilli(mr.created).UTC()
		}
		var text string
		if parts := textPartsByMsg[mr.id]; len(parts) > 0 {
			text = strings.Join(parts, "\n")
		} else if mr.role == "user" {
			text = strings.TrimSpace(m.Text)
		} else if mr.role == "assistant" {
			text = m.inlineText(true)
		}
		if text == "" {
			continue
		}
		if err := emit(CanonicalMessage{Role: mr.role, Text: text, Timestamp: at}); err != nil {
			return MessageReadResult{}, false, err
		}
	}

	return MessageReadResult{
		CommittedHash: digest,
		RawHash:       digest,
	}, false, ctx.Err()
}

// ReadOpenCodeCanonicalMessagesStrict reads a single OpenCode session's
// canonical messages inside a read-only SQLite snapshot transaction.
func ReadOpenCodeCanonicalMessagesStrict(ctx context.Context, database, id string, v2 bool, emit func(CanonicalMessage) error) (MessageReadResult, error) {
	r, err := NewOpenCodeCanonicalReader(database)
	if err != nil {
		return MessageReadResult{}, err
	}
	defer r.Close()
	return r.ReadSession(ctx, id, v2, emit)
}

// ReadExternalCanonicalMessages reads visible conversational turns from an
// external harness adapter ("adapter:<name>") with raw tool outputs disabled
// and screens/errors/unknown roles excluded.
func ReadExternalCanonicalMessages(ctx context.Context, cfg config.Config, adapterName, id, file string) ([]CanonicalMessage, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	turns, handled := readExternalTurns(cfg, adapterName, id, file, maxExternalCanonicalTurns, false)
	if !handled {
		return nil, false, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	out := make([]CanonicalMessage, 0, len(turns))
	for _, t := range turns {
		role := strings.ToLower(strings.TrimSpace(t.Role))
		switch role {
		case "user", "assistant", "tool", "system":
		default:
			// Never emit screen captures, trace items, raw toolResult, or request errors.
			continue
		}
		text := strings.TrimSpace(t.Text)
		if text == "" {
			continue
		}
		var at time.Time
		if !t.Time.IsZero() && t.Time.Year() > 1 {
			at = t.Time.UTC()
		}
		out = append(out, CanonicalMessage{
			Role:      role,
			Text:      text,
			Timestamp: at,
		})
	}
	return out, true, nil
}

// FormatForSession returns the canonical format name for a Session.
func FormatForSession(s Session) string {
	return CanonicalFormat(cmp.Or(s.Format, s.Harness))
}
