package messageindex

import (
	"context"
	"database/sql"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/messageorigin"
)

// ftsIndexText normalizes message text for FTS5 trigram indexing: Go Unicode
// lowercase so case-insensitive lookups match AXQL's strings.ToLower semantics,
// with NUL bytes replaced so FTS5 never truncates content containing '\x00'.
func ftsIndexText(content string) string {
	lower := strings.ToLower(content)
	if strings.IndexByte(lower, 0) >= 0 {
		lower = strings.ReplaceAll(lower, "\x00", "\uFFFD")
	}
	return lower
}

// buildFTSTrigramQuery builds a safely parameterized FTS5 trigram phrase literal
// from needleLower. Returns ("", false) when the literal is too short (<3 runes)
// or invalid UTF-8 and must fall back to a scoped table scan.
func buildFTSTrigramQuery(needleLower string) (string, bool) {
	if needleLower == "" || !utf8.ValidString(needleLower) {
		return "", false
	}
	best := needleLower
	if strings.IndexByte(needleLower, 0) >= 0 {
		// Pick the longest NUL-free segment with >= 3 runes as a conservative
		// FTS5 prefilter; callers still verify the full needleLower in Go.
		best = ""
		bestRunes := 0
		for seg := range strings.SplitSeq(needleLower, "\x00") {
			if n := utf8.RuneCountInString(seg); n > bestRunes {
				best = seg
				bestRunes = n
			}
		}
	}
	if utf8.RuneCountInString(best) < 3 {
		return "", false
	}
	// Quote as a single FTS5 literal phrase with internal double quotes doubled.
	// Always bound via SQL '?' parameter, never interpolated into SQL text.
	return `"` + strings.ReplaceAll(best, `"`, `""`) + `"`, true
}

func reconstructTimestamp(tsValid int, tsSec, tsNsec int64) time.Time {
	if tsValid == 0 {
		return time.Time{}
	}
	return time.Unix(tsSec, tsNsec).UTC()
}

// queryWindowUserTurns loads only saved user turns for one source whose
// timestamp lies inside the inclusive UTC evidence window win, ordered
// canonically by (ts_sec, ts_nsec, seq) using idx_messages_source_role_ts.
// Returns truncated=true when the window exceeds MaxWindowCandidateTurns so
// callers can fail closed without reading unbounded rows.
func queryWindowUserTurns(ctx context.Context, tx *sql.Tx, sourceKey string, win messageorigin.Window) ([]messageorigin.CandidateTurn, bool, error) {
	startU := win.Start.UTC()
	endU := win.End.UTC()
	startSec, startNsec := startU.Unix(), int64(startU.Nanosecond())
	endSec, endNsec := endU.Unix(), int64(endU.Nanosecond())

	limit := messageorigin.MaxWindowCandidateTurns + 1
	rows, err := tx.QueryContext(ctx, `
		SELECT seq, ts_sec, ts_nsec, content
		FROM messages
		WHERE source_key = ?
		  AND role = 'user'
		  AND ts_valid = 1
		  AND ts_sec >= ?
		  AND ts_sec <= ?
		  AND (ts_sec > ? OR ts_nsec >= ?)
		  AND (ts_sec < ? OR ts_nsec <= ?)
		ORDER BY ts_sec, ts_nsec, seq
		LIMIT ?`,
		sourceKey, startSec, endSec, startSec, startNsec, endSec, endNsec, limit,
	)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	var out []messageorigin.CandidateTurn
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		var (
			seq           int
			tsSec, tsNsec int64
			content       string
		)
		if err := rows.Scan(&seq, &tsSec, &tsNsec, &content); err != nil {
			return nil, false, err
		}
		out = append(out, messageorigin.CandidateTurn{
			Seq:       seq,
			Timestamp: time.Unix(tsSec, tsNsec).UTC(),
			Text:      content,
		})
		if len(out) > messageorigin.MaxWindowCandidateTurns {
			return nil, true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	return out, false, ctx.Err()
}

// emitLatestOnly reads strictly from the materialized session_latest table,
// avoiding scanning the full messages table.
func emitLatestOnly(ctx context.Context, tx *sql.Tx, targets []scanTarget, emit func(Message) error) error {
	keyToSession := make(map[string]string, len(targets))
	for _, t := range targets {
		keyToSession[t.sourceKey] = t.sessionID
	}

	for start := 0; start < len(targets); start += sqlChunkSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		chunk := targets[start:min(start+sqlChunkSize, len(targets))]
		args := make([]any, len(chunk))
		for i, t := range chunk {
			args[i] = t.sourceKey
		}
		query := `
			SELECT l.source_key, l.role, l.seq, l.ts_valid, l.ts_sec, l.ts_nsec, l.content, l.origin, l.sender_id
			FROM session_latest l
			WHERE l.source_key IN (` + placeholders(len(chunk)) + `)
			ORDER BY l.source_key, l.seq`

		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		// Source keys start with format, not Session ID. Restore canonical
		// order across harnesses within each bounded chunk.
		var batch []Message
		for rows.Next() {
			if err := ctx.Err(); err != nil {
				rows.Close()
				return err
			}
			var (
				sk, role, content, origin, senderID string
				seq, tsValid                        int
				tsSec, tsNsec                       int64
			)
			if err := rows.Scan(&sk, &role, &seq, &tsValid, &tsSec, &tsNsec, &content, &origin, &senderID); err != nil {
				rows.Close()
				return err
			}
			sid, ok := keyToSession[sk]
			if !ok {
				continue
			}
			batch = append(batch, Message{
				SessionID:       sid,
				Seq:             seq,
				Timestamp:       reconstructTimestamp(tsValid, tsSec, tsNsec),
				Role:            role,
				Content:         content,
				Origin:          origin,
				SenderSessionID: senderID,
			})
		}
		rErr := rows.Err()
		_ = rows.Close()
		if rErr != nil {
			return rErr
		}
		sortMessagesDeterministic(batch)
		for _, m := range batch {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := emit(m); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

func sortMessagesDeterministic(msgs []Message) {
	if len(msgs) <= 1 {
		return
	}
	for i := 1; i < len(msgs); i++ {
		cur := msgs[i]
		j := i - 1
		for j >= 0 && (msgs[j].SessionID > cur.SessionID || (msgs[j].SessionID == cur.SessionID && msgs[j].Seq > cur.Seq)) {
			msgs[j+1] = msgs[j]
			j--
		}
		msgs[j+1] = cur
	}
}

func (s *Snapshot) emitMessages(ctx context.Context, targets []scanTarget, opts Options, emit func(Message) error) (string, error) {
	path := "full_scan"
	needleLower := strings.ToLower(opts.Contains)
	var phrase string
	if needleLower != "" {
		path = "scan_fallback"
		if s.store.hasFTS5 {
			if p, ok := buildFTSTrigramQuery(needleLower); ok {
				phrase, path = p, "fts5_trigram"
			}
		}
	}

	// FTS and role/time lookups can require a sort. Bound the sorter even
	// for broad matches, then stream the tail directly in source/seq order
	// instead of replaying MATCH or sorting the entire history again.
	var page scanPage
	if phrase != "" || (len(targets) <= sqlChunkSize && opts.Role != "" && (opts.MinTime != nil || opts.MaxTime != nil)) {
		var allowed map[string]bool
		if len(targets) > sqlChunkSize {
			allowed = make(map[string]bool, len(targets))
			for _, t := range targets {
				allowed[t.sourceKey] = true
			}
		}
		query, args := messageQuery(targets, opts, phrase, allowed != nil, false)
		rows, err := s.tx.QueryContext(ctx, query+" LIMIT ?", append(args, sqlChunkSize)...)
		if err != nil {
			return path, err
		}
		err = streamMessageRows(ctx, rows, allowed, needleLower, opts.OmitAttribution, &page, emit)
		_ = rows.Close()
		if err != nil || page.count < sqlChunkSize {
			return path, err
		}
	}
	for i, t := range targets {
		if err := ctx.Err(); err != nil {
			return path, err
		}
		if t.sessionID < page.sessionID {
			continue
		}
		scan := opts
		if t.sessionID == page.sessionID {
			scan.MinSeq = new(int64(page.seq) + 1)
		}
		query, args := messageQuery(targets[i:i+1], scan, "", false, true)
		rows, err := s.tx.QueryContext(ctx, query, args...)
		if err != nil {
			return path, err
		}
		err = streamMessageRows(ctx, rows, nil, needleLower, opts.OmitAttribution, nil, emit)
		_ = rows.Close()
		if err != nil {
			return path, err
		}
	}
	return path, ctx.Err()
}

func messageQuery(chunk []scanTarget, opts Options, phrase string, checkSource, ordered bool) (string, []any) {
	var q strings.Builder
	q.WriteString(`SELECT m.session_id, m.seq, m.ts_valid, m.ts_sec, m.ts_nsec, m.role, m.content`)
	if !opts.OmitAttribution {
		q.WriteString(`, m.origin, m.sender_id`)
	}
	if checkSource {
		q.WriteString(`, m.source_key`)
	}
	argCount := 8
	if !checkSource {
		argCount += len(chunk)
	}
	args := make([]any, 0, argCount)
	if phrase != "" {
		// SQLite keeps CROSS JOIN in loop order. Drive the join with one
		// MATCH, not a fresh FTS probe for every row in a role/time range.
		q.WriteString(` FROM messages_fts f CROSS JOIN messages m ON m.id = f.rowid WHERE messages_fts MATCH ?`)
		args = append(args, phrase)
	} else if ordered {
		q.WriteString(` FROM messages m INDEXED BY idx_messages_source_seq WHERE`)
	} else {
		q.WriteString(` FROM messages m WHERE`)
	}
	if !checkSource {
		if phrase != "" {
			q.WriteString(` AND`)
		}
		q.WriteString(` m.source_key IN (`)
		q.WriteString(placeholders(len(chunk)))
		q.WriteByte(')')
		for _, t := range chunk {
			args = append(args, t.sourceKey)
		}
	}
	if opts.Role != "" {
		q.WriteString(` AND m.role = ?`)
		args = append(args, opts.Role)
	}
	if opts.MinSeq != nil {
		q.WriteString(` AND m.seq >= ?`)
		args = append(args, *opts.MinSeq)
	}
	if opts.MaxSeq != nil {
		q.WriteString(` AND m.seq <= ?`)
		args = append(args, *opts.MaxSeq)
	}
	if opts.MinTime != nil || opts.MaxTime != nil {
		q.WriteString(` AND m.ts_valid = 1`)
	}
	if t := opts.MinTime; t != nil {
		q.WriteString(` AND (m.ts_sec, m.ts_nsec) >= (?, ?)`)
		args = append(args, t.Unix(), t.Nanosecond())
	}
	if t := opts.MaxTime; t != nil {
		q.WriteString(` AND (m.ts_sec, m.ts_nsec) <= (?, ?)`)
		args = append(args, t.Unix(), t.Nanosecond())
	}
	if ordered {
		// A source belongs to one Session. Let the source/seq index stream
		// in order without sorting the entire transcript before an early stop.
		q.WriteString(` ORDER BY m.seq`)
	} else {
		q.WriteString(` ORDER BY m.session_id, m.seq`)
	}
	return q.String(), args
}

type scanPage struct {
	count, seq int
	sessionID  string
}

func streamMessageRows(ctx context.Context, rows *sql.Rows, allowed map[string]bool, needleLower string, omitAttribution bool, page *scanPage, emit func(Message) error) error {
	var m Message
	var sk string
	var tsValid int
	var tsSec, tsNsec int64
	dest := []any{&m.SessionID, &m.Seq, &tsValid, &tsSec, &tsNsec, &m.Role, &m.Content}
	if !omitAttribution {
		dest = append(dest, &m.Origin, &m.SenderSessionID)
	}
	if allowed != nil {
		dest = append(dest, &sk)
	}
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		if page != nil {
			page.count++
			page.sessionID, page.seq = m.SessionID, m.Seq
		}
		if allowed != nil && !allowed[sk] {
			continue
		}
		if needleLower != "" && !strings.Contains(strings.ToLower(m.Content), needleLower) {
			continue
		}
		m.Timestamp = reconstructTimestamp(tsValid, tsSec, tsNsec)
		if err := emit(m); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return ctx.Err()
}
