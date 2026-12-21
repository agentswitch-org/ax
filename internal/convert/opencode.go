package convert

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/google/uuid"
)

type openCodePartRow struct {
	Type      string `json:"type"`
	Text      string `json:"text"`
	MIME      string `json:"mime"`
	URL       string `json:"url"`
	Filename  string `json:"filename"`
	Tool      string `json:"tool"`
	CallID    string `json:"callID"`
	Synthetic bool   `json:"synthetic"`
	State     struct {
		Status      string            `json:"status"`
		Title       string            `json:"title"`
		Input       json.RawMessage   `json:"input"`
		Output      string            `json:"output"`
		Error       string            `json:"error"`
		Attachments []openCodePartRow `json:"attachments"`
		Time        struct {
			Start int64 `json:"start"`
			End   int64 `json:"end"`
		} `json:"time"`
	} `json:"state"`
}

type openCodeMsgData struct {
	Role    string            `json:"role,omitempty"`
	Text    string            `json:"text,omitempty"`
	ModelID string            `json:"modelID,omitempty"`
	Model   json.RawMessage   `json:"model,omitempty"`
	Finish  string            `json:"finish,omitempty"`
	Content []openCodePartRow `json:"content,omitempty"`
	Time    struct {
		Created   int64 `json:"created,omitempty"`
		Completed int64 `json:"completed,omitempty"`
	} `json:"time,omitempty"`
	Error *struct {
		Message string `json:"message,omitempty"`
	} `json:"error,omitempty"`
	Tokens struct {
		Total  int `json:"total,omitempty"`
		Input  int `json:"input,omitempty"`
		Output int `json:"output,omitempty"`
		Cache  struct {
			Read  int `json:"read,omitempty"`
			Write int `json:"write,omitempty"`
		} `json:"cache,omitempty"`
	} `json:"tokens,omitempty"`
}

func openCodeModelID(raw json.RawMessage) string {
	var m struct {
		ID      string `json:"id"`
		ModelID string `json:"modelID"`
	}
	if json.Unmarshal(raw, &m) == nil {
		if m.ID != "" {
			return m.ID
		}
		if m.ModelID != "" {
			return m.ModelID
		}
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return ""
}

func (c *Conversation) readOpenCode() error {
	if c.Source.Database == "" {
		return fmt.Errorf("OpenCode session has no source database")
	}
	if axdir.ValidateSessionID(c.Source.ID) != nil {
		return fmt.Errorf("invalid OpenCode session ID")
	}
	db, err := database(c.Source.Database, "ro")
	if err != nil {
		return err
	}
	defer db.Close()

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	loaded, err := ReadOpenCodeSnapshot(tx, c.Source)
	if err == nil {
		*c = loaded
	}
	return err
}

// ReadOpenCodeSnapshot lets backup read both projections in one transaction.
func ReadOpenCodeSnapshot(db *sql.Tx, source session.Session) (Conversation, error) {
	c := Conversation{Source: source, Losses: map[string]int{}, Notes: map[string]int{}}
	for _, v2 := range []bool{source.Isolated, !source.Isolated} {
		table := "session"
		if v2 {
			table = "session_v2"
		}
		var one int
		err := db.QueryRow("SELECT 1 FROM "+table+" WHERE id=?", source.ID).Scan(&one)
		if err == sql.ErrNoRows || err != nil && strings.Contains(err.Error(), "no such table") {
			continue
		}
		if err != nil {
			return c, err
		}
		c.Source.Isolated = v2
		err = c.readOpenCodeTable(db, v2)
		return c, err
	}
	return c, fmt.Errorf("missing OpenCode Session %s", source.ID)
}

func (c *Conversation) readOpenCodeTable(db *sql.Tx, v2 bool) error {
	msgQuery := `SELECT m.id, json_extract(m.data,'$.role'), m.time_created, m.data FROM message m WHERE m.session_id=? AND json_extract(m.data,'$.role') IN ('user','assistant') ORDER BY m.rowid`
	partQuery := `SELECT p.message_id, '', p.data FROM part p WHERE p.session_id=? ORDER BY p.time_created, p.id`
	if v2 {
		msgQuery = `SELECT m.id, m.type, m.time_created, m.data FROM session_message m WHERE m.session_id=? AND m.type IN ('user','assistant') ORDER BY m.seq`
		partQuery = `SELECT p.message_id, p.type, p.data FROM session_part p WHERE p.session_id=? ORDER BY p.ordinal`
	}

	rows, err := db.Query(msgQuery, c.Source.ID)
	if err != nil {
		return err
	}
	defer rows.Close()

	type msgRow struct {
		id      string
		role    string
		created int64
		data    []byte
	}
	var msgs []msgRow
	for rows.Next() {
		var r msgRow
		if err := rows.Scan(&r.id, &r.role, &r.created, &r.data); err != nil {
			return err
		}
		msgs = append(msgs, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	partsByMsg := map[string][]openCodePartRow{}
	pRows, err := db.Query(partQuery, c.Source.ID)
	if err != nil {
		return err
	}
	defer pRows.Close()
	for pRows.Next() {
		var mid, pType string
		var pData []byte
		if err := pRows.Scan(&mid, &pType, &pData); err != nil {
			return err
		}
		var p openCodePartRow
		if err := json.Unmarshal(pData, &p); err != nil {
			return fmt.Errorf("decode part of %s: %w", mid, err)
		}
		if p.Type == "" {
			p.Type = pType
		}
		partsByMsg[mid] = append(partsByMsg[mid], p)
	}
	if err := pRows.Err(); err != nil {
		return err
	}

	for _, mr := range msgs {
		var md openCodeMsgData
		if err := json.Unmarshal(mr.data, &md); err != nil {
			return fmt.Errorf("decode message %s: %w", mr.id, err)
		}
		var at time.Time
		if mr.created > 0 {
			at = time.UnixMilli(mr.created).UTC()
		} else if md.Time.Created > 0 {
			at = time.UnixMilli(md.Time.Created).UTC()
		}
		parts := partsByMsg[mr.id]
		if len(parts) == 0 {
			parts = md.Content
		}
		msg := Message{Role: mr.role, Time: at}
		if mr.role == "assistant" {
			msg.Model = cmp.Or(md.ModelID, openCodeModelID(md.Model))
		}
		var toolResults []Message
		hasText := false
		for idx := range parts {
			p := &parts[idx]
			if p.Synthetic {
				c.Losses["OpenCode synthetic content: "+p.Type]++
				continue
			}
			switch {
			case p.Type == "text":
				if p.Text != "" {
					msg.Parts = append(msg.Parts, Part{Kind: "text", Text: p.Text})
					hasText = true
				}
			case p.Type == "tool" && mr.role == "assistant":
				callID := cmp.Or(strings.TrimSpace(p.CallID), fmt.Sprintf("oc_%s_%d", mr.id, idx))
				toolName := cmp.Or(strings.TrimSpace(p.Tool), "tool")
				args := normalizeJSONObject(p.State.Input)
				msg.Parts = append(msg.Parts, Part{
					Kind:      "call",
					ID:        callID,
					Name:      toolName,
					Arguments: args,
				})
				status := strings.ToLower(strings.TrimSpace(p.State.Status))
				isErr := status == "error" || status == "failed" || (p.State.Error != "" && p.State.Output == "")
				outText := p.State.Output
				if outText == "" {
					outText = p.State.Error
				}
				// Always pair completed/errored tool calls (or any call with output) with a tool result.
				if status != "pending" && status != "running" || outText != "" || len(p.State.Attachments) != 0 {
					resAt := at
					if p.State.Time.End > 0 {
						resAt = time.UnixMilli(p.State.Time.End).UTC()
					}
					result := Message{Role: "tool", CallID: callID, Tool: toolName, Error: isErr, Time: resAt, Parts: []Part{{Kind: "text", Text: outText}}}
					for i := range p.State.Attachments {
						c.appendOpenCodeAttachment(&result, &p.State.Attachments[i])
					}
					toolResults = append(toolResults, result)
				}
			default:
				c.appendOpenCodeAttachment(&msg, p)
			}
		}
		if mr.role == "user" && !hasText && md.Text != "" {
			msg.Parts = append(msg.Parts, Part{Kind: "text", Text: md.Text})
		}
		if mr.role == "assistant" && len(msg.Parts) == 0 && md.Error != nil && md.Error.Message != "" {
			msg.Parts = append(msg.Parts, Part{Kind: "text", Text: "OpenCode error: " + md.Error.Message})
		}
		if len(msg.Parts) > 0 {
			c.Messages = append(c.Messages, msg)
		}
		c.Messages = append(c.Messages, toolResults...)
	}
	return nil
}

// Keep embedded bytes and portable URLs. Never read a file:// reference
// from the exporting host or silently discard an unrepresentable part.
func (c *Conversation) appendOpenCodeAttachment(msg *Message, p *openCodePartRow) {
	if p.Type == "file" || p.Type == "image" {
		image := Part{Kind: "image", Name: p.Filename, MIME: p.MIME, URL: p.URL}
		if raw, inline := strings.CutPrefix(p.URL, "data:"); inline {
			if mime, data, ok := strings.Cut(raw, ";base64,"); ok {
				image.MIME, image.Data, image.URL = mime, data, ""
			}
		}
		if strings.HasPrefix(image.MIME, "image/") && validateImage(image) == nil {
			msg.Parts = append(msg.Parts, image)
			return
		}
	}
	c.Losses["OpenCode content: "+p.Type]++
}

func openCodeImage(p Part) map[string]string {
	url := p.URL
	if url == "" {
		url = "data:" + p.MIME + ";base64," + p.Data
	}
	file := map[string]string{"type": "file", "mime": cmp.Or(p.MIME, "image/*"), "url": url}
	if p.Name != "" {
		file["filename"] = p.Name
	}
	return file
}

func normalizeJSONObject(raw json.RawMessage) json.RawMessage {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed != "" && json.Valid([]byte(trimmed)) && strings.HasPrefix(trimmed, "{") {
		return json.RawMessage(trimmed)
	}
	if trimmed == "" || trimmed == "null" {
		return json.RawMessage(`{}`)
	}
	wrapped, err := json.Marshal(map[string]any{"input": json.RawMessage(trimmed)})
	if err != nil || !json.Valid(wrapped) {
		wrapped, _ = json.Marshal(map[string]string{"input": trimmed})
	}
	return json.RawMessage(wrapped)
}

func (c Conversation) writeOpenCode(dbPath string, result Result, now time.Time, allowLoss bool) (Result, error) {
	if result.ID == "" {
		id, err := uuid.NewRandom()
		if err != nil {
			return result, err
		}
		result.ID = id.String()
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return result, err
	}
	f, err := os.OpenFile(dbPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err == nil {
		_ = f.Close()
	} else if !os.IsExist(err) {
		return result, err
	}

	// Collect tool results by CallID so assistant tool calls embed their paired result in OpenCode session_part.
	toolByCall := map[string]Message{}
	for _, m := range c.Messages {
		if m.Role == "tool" && m.CallID != "" {
			toolByCall[m.CallID] = m
		}
	}

	type encodedPart struct {
		pType string
		data  []byte
	}
	type encodedMsg struct {
		id      string
		seq     int
		role    string
		created int64
		data    []byte
		parts   []encodedPart
	}

	var encoded []encodedMsg
	var lastModel string
	var firstAt, lastAt time.Time
	seq := 0

	for _, m := range c.Messages {
		if m.Role == "tool" {
			continue
		}
		at := m.Time
		if at.IsZero() {
			at = now
			c.Notes["missing message timestamp replaced with conversion time"]++
		}
		if firstAt.IsZero() || at.Before(firstAt) {
			firstAt = at
		}
		if at.After(lastAt) {
			lastAt = at
		}
		if m.Model != "" {
			lastModel = m.Model
		}
		seq++
		msgID := fmt.Sprintf("msg_%s_%04d", result.ID, seq)
		ms := at.UnixMilli()

		var parts []encodedPart
		var userTexts []string
		hasCalls := false
		for _, p := range m.Parts {
			switch p.Kind {
			case "text":
				if m.Role == "user" {
					userTexts = append(userTexts, p.Text)
				}
				raw, err := json.Marshal(map[string]any{"type": "text", "text": p.Text})
				if err != nil {
					return result, err
				}
				parts = append(parts, encodedPart{pType: "text", data: raw})
			case "image":
				raw, err := json.Marshal(openCodeImage(p))
				if err != nil {
					return result, err
				}
				parts = append(parts, encodedPart{pType: "file", data: raw})
			case "call":
				hasCalls = true
				tr, hasRes := toolByCall[p.ID]
				status := "completed"
				var outText, errText string
				var attachments []map[string]string
				endMS := ms
				if hasRes {
					var resTexts []string
					for _, rp := range tr.Parts {
						if rp.Kind == "text" {
							resTexts = append(resTexts, rp.Text)
						} else if rp.Kind == "image" && !tr.Error {
							attachments = append(attachments, openCodeImage(rp))
						} else {
							c.Losses["OpenCode tool content: "+rp.Kind]++
						}
					}
					joined := strings.Join(resTexts, "\n")
					if tr.Error {
						status = "error"
						errText = joined
					} else {
						outText = joined
					}
					if !tr.Time.IsZero() {
						endMS = tr.Time.UnixMilli()
					}
				}
				state := map[string]any{
					"status": status,
					"title":  p.Name,
					"input":  normalizeJSONObject(p.Arguments),
					"output": outText,
					"error":  errText,
					"time":   map[string]int64{"start": ms, "end": endMS},
				}
				if len(attachments) > 0 {
					state["attachments"] = attachments
				}
				partObj := map[string]any{"type": "tool", "tool": p.Name, "callID": p.ID, "state": state}
				raw, err := json.Marshal(partObj)
				if err != nil {
					return result, err
				}
				parts = append(parts, encodedPart{pType: "tool", data: raw})
			default:
				c.Losses["OpenCode content: "+strings.TrimSpace(p.Kind)]++
			}
		}
		if len(parts) == 0 {
			continue
		}

		msgObj := map[string]any{
			"role": m.Role,
			"time": map[string]int64{"created": ms, "completed": ms},
		}
		if m.Role == "user" {
			msgObj["text"] = strings.Join(userTexts, "\n")
		} else {
			msgObj["modelID"] = cmp.Or(m.Model, lastModel, "unknown")
			if hasCalls {
				msgObj["finish"] = "tool-calls"
			} else {
				msgObj["finish"] = "stop"
			}
			msgObj["tokens"] = map[string]any{
				"total":  0,
				"input":  0,
				"output": 0,
				"cache":  map[string]int{"read": 0, "write": 0},
			}
		}
		msgRaw, err := json.Marshal(msgObj)
		if err != nil {
			return result, err
		}
		encoded = append(encoded, encodedMsg{
			id:      msgID,
			seq:     seq,
			role:    m.Role,
			created: ms,
			data:    msgRaw,
			parts:   parts,
		})
	}

	result.Messages = len(encoded)
	if len(c.Losses) > 0 && !allowLoss {
		return result, fmt.Errorf("conversion would omit or change unsupported content; inspect losses and use --allow-loss to accept them")
	}
	if len(encoded) == 0 {
		return result, fmt.Errorf("no portable messages remain for OpenCode")
	}

	if firstAt.IsZero() {
		firstAt = now
	}
	if lastAt.IsZero() {
		lastAt = now
	}
	title := cmp.Or(c.Source.Name, c.Source.Title)
	if title == "" {
		for _, m := range c.Messages {
			if m.Role == "user" && len(m.Parts) > 0 && m.Parts[0].Kind == "text" {
				title = m.Parts[0].Text
				break
			}
		}
	}
	model := cmp.Or(c.Source.Model, lastModel)
	modelJSON, _ := json.Marshal(model)

	db, err := database(dbPath, "rw")
	if err != nil {
		return result, err
	}
	defer db.Close()

	tx, err := db.Begin()
	if err != nil {
		return result, err
	}
	defer tx.Rollback()

	if err := ensureOpenCodeV2Schema(tx); err != nil {
		return result, err
	}

	var cost any
	if c.Source.HasCost {
		cost = c.Source.Cost
	}
	sessionInsert, err := openCodeInsert(tx, "session_v2", []string{"id", "directory", "title", "model", "cost", "tokens_input", "tokens_output", "tokens_cache_read", "tokens_cache_write", "time_updated", "time_created", "time_busy", "time_idle", "parent_id"}, 10)
	if err != nil {
		return result, err
	}
	if err := sessionInsert(result.ID, c.Source.Dir, title, string(modelJSON), cost, c.Source.InTok, c.Source.OutTok, c.Source.CacheReadT, c.Source.CacheWriteT, lastAt.UnixMilli(), firstAt.UnixMilli(), 0, lastAt.UnixMilli(), c.Source.Parent); err != nil {
		return result, err
	}
	partInsert, err := openCodeInsert(tx, "session_part", []string{"session_id", "message_id", "ordinal", "type", "data", "id"}, 5)
	if err != nil {
		return result, err
	}
	for _, em := range encoded {
		if _, err := tx.Exec(`INSERT INTO session_message(id, session_id, seq, type, time_created, data) VALUES(?,?,?,?,?,?)`,
			em.id, result.ID, em.seq, em.role, em.created, string(em.data),
		); err != nil {
			return result, err
		}
		for ord, p := range em.parts {
			partID := fmt.Sprintf("%s_p%03d", em.id, ord)
			if err := partInsert(result.ID, em.id, ord, p.pType, string(p.data), partID); err != nil {
				return result, err
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return result, err
	}
	result.Path = dbPath
	return result, nil
}

// Provider versions vary in the optional columns after the required prefix.
func openCodeInsert(tx *sql.Tx, table string, cols []string, required int) (func(...any) error, error) {
	rows, err := tx.Query("SELECT name FROM pragma_table_info(?)", table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	have := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		have[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var names []string
	var indexes []int
	for i, col := range cols {
		if have[col] {
			names = append(names, col)
			indexes = append(indexes, i)
		} else if i < required {
			return nil, fmt.Errorf("missing %s.%s", table, col)
		}
	}
	query := "INSERT INTO " + table + "(" + strings.Join(names, ",") + ") VALUES(?" + strings.Repeat(",?", len(names)-1) + ")"
	return func(values ...any) error {
		for i, j := range indexes {
			values[i] = values[j]
		}
		_, err := tx.Exec(query, values[:len(indexes)]...)
		return err
	}, nil
}

func ensureOpenCodeV2Schema(tx *sql.Tx) error {
	_, err := tx.Exec(`
CREATE TABLE IF NOT EXISTS session_v2 (
	id TEXT PRIMARY KEY,
	directory TEXT NOT NULL DEFAULT '',
	title TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	cost REAL,
	tokens_input INTEGER NOT NULL DEFAULT 0,
	tokens_output INTEGER NOT NULL DEFAULT 0,
	tokens_cache_read INTEGER NOT NULL DEFAULT 0,
	tokens_cache_write INTEGER NOT NULL DEFAULT 0,
	time_created INTEGER NOT NULL DEFAULT 0,
	time_updated INTEGER NOT NULL DEFAULT 0,
	time_busy INTEGER NOT NULL DEFAULT 0,
	time_idle INTEGER NOT NULL DEFAULT 0,
	parent_id TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS session_message (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	seq INTEGER NOT NULL DEFAULT 0,
	type TEXT NOT NULL DEFAULT '',
	time_created INTEGER NOT NULL DEFAULT 0,
	data TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX IF NOT EXISTS idx_session_message_session_seq ON session_message(session_id, seq);
CREATE TABLE IF NOT EXISTS session_part (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	message_id TEXT NOT NULL,
	ordinal INTEGER NOT NULL DEFAULT 0,
	type TEXT NOT NULL DEFAULT '',
	data TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX IF NOT EXISTS idx_session_part_msg ON session_part(session_id, message_id, ordinal);`)
	return err
}

// LoadOpenCodeReadOnly reads an OpenCode session into canonical Conversation
// messages preserving tool calls and tool outputs.
func LoadOpenCodeReadOnly(source session.Session) (Conversation, error) {
	c := Conversation{Source: source, Losses: map[string]int{}, Notes: map[string]int{}}
	if err := c.readOpenCode(); err != nil {
		return c, err
	}
	return c, nil
}
