package session

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axlog"
)

// V2 stores completed assistant content either inline or in ordered parts.
// Never include reasoning, tool payloads or raw provider responses in the text.
const openCodeV2Messages = `SELECT m.seq, m.type, m.time_created, m.data,
	CASE WHEN m.type = 'assistant' THEN (
		SELECT group_concat(json_extract(p.data,'$.text'), char(10) ORDER BY p.ordinal)
		FROM session_part p
		WHERE p.session_id=m.session_id AND p.message_id=m.id AND p.type='text'
	) END
	FROM session_message m WHERE m.session_id=? AND m.seq>? AND ` + openCodeV2Conversation + ` ORDER BY m.seq`

// A failed idle transition can be the only record of a failed request.
// Do not replay a failure already recorded by the preceding assistant, even
// when that row is before the caller's cursor.
const openCodeV2Conversation = `(m.type IN ('user','assistant') OR
	(m.type='idle' AND json_extract(m.data,'$.outcome')='failed' AND NOT COALESCE((
		SELECT prev.type='assistant' AND (json_extract(prev.data,'$.error') IS NOT NULL OR json_extract(prev.data,'$.finish')='error')
		FROM session_message prev WHERE prev.session_id=m.session_id AND prev.seq<m.seq
		AND prev.type IN ('user','assistant','idle') ORDER BY prev.seq DESC LIMIT 1
	),0)))`

const openCodeV1Messages = `SELECT m.rowid, json_extract(m.data,'$.role'), m.time_created, m.data, (
	SELECT group_concat(json_extract(p.data,'$.text'), char(10) ORDER BY p.time_created, p.id)
	FROM part p
	WHERE p.session_id=m.session_id AND p.message_id=m.id AND json_extract(p.data,'$.type')='text'
	AND NOT COALESCE(json_extract(p.data,'$.synthetic'),0)
	) FROM message m WHERE m.session_id=? AND m.rowid>? AND json_extract(m.data,'$.role') IN ('user','assistant') ORDER BY m.rowid`

type openCodeMessage struct {
	Text, ModelID, Finish string
	Model                 json.RawMessage
	Content               []struct{ Type, Text string }
	Time                  struct{ Created, Completed int64 }
	Error                 *json.RawMessage
	Tokens                struct {
		Input, Output int
		Cache         struct{ Read, Write int }
	}
}

func (m openCodeMessage) failure(role string) string {
	if role != "idle" && (role != "assistant" || m.Error == nil && m.Finish != "error") {
		return ""
	}
	var e requestError
	if m.Error != nil {
		e = decodeRequestError(*m.Error)
	}
	if e.aborted() || m.Finish == "aborted" || m.Finish == "cancelled" || m.Finish == "canceled" {
		return ""
	}
	return failureText(e.message())
}

func (m openCodeMessage) modelName() string {
	return cmp.Or(m.ModelID, opencodeModel(string(m.Model)))
}

func (m openCodeMessage) normTokens() NormTokens {
	return NormTokens{In: m.Tokens.Input, Out: m.Tokens.Output, CacheRead: m.Tokens.Cache.Read, CacheWrite: m.Tokens.Cache.Write}
}

func (m openCodeMessage) inlineText(trim bool) string {
	var text []string
	for _, part := range m.Content {
		if part.Type != "text" {
			continue
		}
		if trim {
			if t := strings.TrimSpace(part.Text); t != "" {
				text = append(text, t)
			}
		} else {
			text = append(text, part.Text)
		}
	}
	return strings.Join(text, "\n")
}

func (m openCodeMessage) turn(t NormTurn, created int64, parts string) NormTurn {
	t.Model, t.Tokens = m.modelName(), m.normTokens()
	if created > 0 {
		t.Ts = time.UnixMilli(created).UTC().Format(time.RFC3339Nano)
	}
	if msg := m.failure(t.Role); msg != "" {
		t.Role, t.Text = "error", msg
		return t
	}
	t.Text = parts
	if t.Text == "" && t.Role == "user" {
		t.Text = m.Text
	}
	if t.Text == "" && t.Role == "assistant" {
		t.Text = m.inlineText(false)
	}
	return t
}

// OpenCodeReader holds a reusable read-only SQLite connection for incremental
// turn polling (e.g. ax read --follow) without reopening the database every tick.
type OpenCodeReader struct {
	db *sql.DB
}

func NewOpenCodeReader(database string) (*OpenCodeReader, error) {
	db, err := openDatabase(database)
	if err != nil {
		return nil, err
	}
	return &OpenCodeReader{db: db}, nil
}

func (r *OpenCodeReader) Turns(id string, v2 bool, since int) ([]NormTurn, int, error) {
	if r == nil || r.db == nil {
		return nil, since, sql.ErrConnDone
	}
	return readOpenCodeMessages(r.db, id, v2, since, false)
}

func (r *OpenCodeReader) Close() {
	if r != nil && r.db != nil {
		_ = r.db.Close()
		r.db = nil
	}
}

// OpenCodeTurns reads the owning database, not the picker's plain-text cache.
// A running server can append to its WAL without a picker reindex or DB mtime change.
func OpenCodeTurns(database, id string, v2 bool, since int) ([]NormTurn, int) {
	r, err := NewOpenCodeReader(database)
	if err != nil {
		axlog.Printf("opencode read: %v", err)
		return nil, since
	}
	defer r.Close()
	turns, cursor, err := r.Turns(id, v2, since)
	if err != nil {
		axlog.Printf("opencode read: %v", err)
		return nil, since
	}
	return turns, cursor
}

func readOpenCodeMessages(db *sql.DB, id string, v2 bool, since int, preview bool) ([]NormTurn, int, error) {
	query := openCodeV1Messages
	if v2 {
		query = openCodeV2Messages
	}
	rows, err := db.Query(query, id, since)
	if err != nil {
		return nil, since, err
	}
	defer rows.Close()
	var turns []NormTurn
	cursor := since
	for rows.Next() {
		var t NormTurn
		var created int64
		var data []byte
		var parts sql.NullString
		if err := rows.Scan(&t.Seq, &t.Role, &created, &data, &parts); err != nil {
			return nil, since, err
		}
		var m openCodeMessage
		if err := json.Unmarshal(data, &m); err != nil {
			return nil, since, err
		}
		// A streaming assistant row changes in place. Leave its cursor
		// unconsumed, but don't let an abandoned row hide later turns.
		if !preview && t.Role == "assistant" && m.Time.Created != 0 && m.Time.Completed == 0 && m.Finish == "" && m.Error == nil {
			continue
		}
		cursor = t.Seq
		t = m.turn(t, created, parts.String)
		if t.Text != "" || t.Tokens.Out > 0 {
			turns = append(turns, t)
		}
	}
	return turns, cursor, rows.Err()
}
