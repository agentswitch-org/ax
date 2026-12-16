package convert

import (
	"bytes"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

const (
	agyUser      = 14
	agyAssistant = 15
	agyResult    = 132
)

func database(path, mode string) (*sql.DB, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path), OmitHost: true}
	q := url.Values{"mode": {mode}, "_pragma": {"busy_timeout(5000)"}}
	u.RawQuery = q.Encode()
	return sql.Open("sqlite", u.String())
}

func (c *Conversation) readAntigravity() error {
	if err := c.readAntigravitySteps(); err != nil {
		return err
	}
	return c.validate()
}

func (c *Conversation) readAntigravitySteps() error {
	if c.Source.Database == "" {
		return fmt.Errorf("Antigravity session has no source database")
	}
	if axdir.ValidateSessionID(c.Source.ID) != nil {
		return fmt.Errorf("invalid Antigravity conversation ID")
	}
	path := filepath.Join(filepath.Dir(c.Source.Database), "conversations", c.Source.ID+".db")
	db, err := database(path, "ro")
	if err != nil {
		return err
	}
	defer db.Close()
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version != 1 {
		return fmt.Errorf("unsupported Antigravity database version %d", version)
	}
	rows, err := db.Query("SELECT idx, step_type, step_format, step_payload FROM steps ORDER BY idx")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var index, kind, format int
		var payload []byte
		if err := rows.Scan(&index, &kind, &format, &payload); err != nil {
			return err
		}
		if format != 0 {
			return fmt.Errorf("Antigravity step %d uses unsupported encoding %d", index, format)
		}
		if err := c.readAntigravityStep(kind, payload); err != nil {
			return fmt.Errorf("Antigravity step %d: %w", index, err)
		}
	}
	return rows.Err()
}

func (c *Conversation) readAntigravityStep(kind int, payload []byte) error {
	var parseErr error
	get := func(path ...int) []byte {
		value, err := protoAt(payload, path...)
		if err != nil {
			parseErr = err
		}
		return value
	}
	check := func(data []byte, name string, known ...int) {
		fields, err := protoFields(data)
		if err != nil {
			parseErr = err
		}
		for field := range fields {
			if !slices.Contains(known, field) {
				c.Losses[fmt.Sprintf("Antigravity %s field %d", name, field)]++
			}
		}
	}
	check(payload, "step", 1, 4, 5, 19, 20, 31, 114, 140)
	m := Message{}
	seconds, _ := binary.Uvarint(get(5, 1, 1))
	nanos, _ := binary.Uvarint(get(5, 1, 2))
	if seconds > 0 {
		m.Time = time.Unix(int64(seconds), int64(nanos)).UTC()
	}
	switch kind {
	case agyUser:
		check(get(19), "user", 2, 3, 4, 12, 18)
		parts, err := protoValues(get(19), 3)
		if err != nil {
			return err
		}
		for _, part := range parts {
			check(part, "user content", 1)
		}
		m.Role, m.Parts = "user", []Part{{Kind: "text", Text: string(get(19, 2))}}
		if len(get(19, 12)) > 0 {
			c.Notes["source runtime instructions replaced by destination harness"]++
		}
	case agyAssistant:
		check(get(20), "assistant", 1, 3, 6, 7, 8, 11, 12)
		m.Role = "assistant"
		if len(get(20, 3)) > 0 {
			c.Losses["Antigravity reasoning"]++
		}
		if text := string(get(20, 1)); text != "" {
			m.Parts = append(m.Parts, Part{Kind: "text", Text: text})
		}
		calls, err := protoValues(get(20), 7)
		if err != nil {
			return err
		}
		for _, call := range calls {
			check(call, "tool call", 1, 2, 3)
			id, err1 := protoAt(call, 1)
			name, err2 := protoAt(call, 2)
			args, err3 := protoAt(call, 3)
			if err1 != nil || err2 != nil || err3 != nil {
				return fmt.Errorf("malformed Antigravity tool call")
			}
			m.Parts = append(m.Parts, Part{Kind: "call", ID: string(id), Name: string(name), Arguments: args})
		}
	case agyResult:
		check(get(140), "tool result", 1, 2)
		check(get(140, 2), "tool output", 1, 3, 6, 7)
		m.Role, m.CallID = "tool", string(get(5, 4, 1))
		text := string(get(140, 2, 1))
		m.Error = len(get(31)) > 0
		if m.Error && text == "" {
			text = string(get(31, 2))
		}
		m.Parts = []Part{{Kind: "text", Text: text}}
	default:
		c.Losses[fmt.Sprintf("Antigravity step type %d", kind)]++
	}
	if parseErr != nil {
		return parseErr
	}
	if len(m.Parts) > 0 {
		c.Messages = append(c.Messages, m)
	}
	return nil
}

func protoTimestamp(at time.Time) []byte {
	return protoJoin(protoNumber(1, uint64(at.Unix())), protoNumber(2, uint64(at.Nanosecond())))
}

func (c Conversation) writeAntigravity(root string, result Result, now time.Time, allowLoss bool) (Result, error) {
	trajectory, err := uuid.NewRandom()
	if err != nil {
		return result, err
	}
	type step struct {
		kind, status      int
		metadata, payload []byte
		error             []byte
	}
	var steps []step
	var transcript bytes.Buffer
	encoder := json.NewEncoder(&transcript)
	lastUser := -1
	calls := map[string]Part{}
	for _, m := range c.Messages {
		at := m.Time
		if at.IsZero() {
			at = now
		}
		metadata := protoJoin(protoBytes(1, protoTimestamp(at)), protoBytes(20, protoJoin(protoText(1, trajectory.String()), protoNumber(2, uint64(len(steps))), protoText(4, result.ID))))
		var text []string
		var toolCalls []byte
		var loggedCalls []object
		for _, p := range m.Parts {
			switch p.Kind {
			case "text":
				text = append(text, p.Text)
			case "call":
				calls[p.ID] = p
				if p.Custom || p.Namespace != "" {
					c.Losses["Antigravity cannot retain raw-input tool type or namespace"]++
				}
				toolCalls = append(toolCalls, protoBytes(7, protoJoin(protoText(1, p.ID), protoText(2, p.Name), protoBytes(3, p.Arguments)))...)
				loggedCalls = append(loggedCalls, object{"name": p.Name, "args": p.Arguments})
			default:
				c.Losses["Antigravity content: "+p.Kind]++
			}
		}
		if len(text) == 0 && len(toolCalls) == 0 && m.Role != "tool" {
			continue
		}
		kind, field := agyUser, 19
		status := 3
		var failure []byte
		body := protoText(2, strings.Join(text, "\n"))
		switch m.Role {
		case "user":
			lastUser = len(steps)
		case "assistant":
			kind, field = agyAssistant, 20
			body = protoJoin(protoText(1, strings.Join(text, "\n")), protoText(6, "ax-"+result.ID), toolCalls)
		case "tool":
			kind, field = agyResult, 140
			call := calls[m.CallID]
			metadata = append(metadata, protoBytes(4, protoJoin(protoText(1, m.CallID), protoText(2, call.Name), protoBytes(3, call.Arguments)))...)
			body = protoBytes(2, protoText(1, strings.Join(text, "\n")))
			if m.Error {
				status = 7
				failure = protoJoin(protoText(2, strings.Join(text, "\n")), protoText(3, strings.Join(text, "\n")))
			}
		}
		payload := protoJoin(protoNumber(1, uint64(kind)), protoNumber(4, uint64(status)), protoBytes(5, metadata), protoBytes(field, body))
		if len(failure) > 0 {
			payload = append(payload, protoBytes(31, failure)...)
		}
		steps = append(steps, step{kind, status, metadata, payload, failure})
		record := object{"step_index": len(steps) - 1, "type": map[int]string{agyUser: "USER_INPUT", agyAssistant: "PLANNER_RESPONSE", agyResult: "GENERIC"}[kind], "created_at": at.Format(time.RFC3339Nano), "content": strings.Join(text, "\n")}
		if m.Role == "assistant" {
			record["axConversion"] = importMetadata{UsageUnknown: true}
		}
		if len(loggedCalls) > 0 {
			record["tool_calls"] = loggedCalls
		}
		if m.Model != "" {
			record["model"] = m.Model
		}
		if err := encoder.Encode(record); err != nil {
			return result, err
		}
	}
	result.Messages = len(steps)
	if len(c.Losses) > 0 && !allowLoss {
		return result, fmt.Errorf("conversion would omit or change unsupported content; inspect losses and use --allow-loss to accept them")
	}
	if len(steps) == 0 {
		return result, fmt.Errorf("no portable messages remain for Antigravity")
	}
	dir := filepath.Join(root, "conversations")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return result, err
	}
	f, err := os.CreateTemp(dir, ".ax-convert-*.db")
	if err != nil {
		return result, err
	}
	defer os.Remove(f.Name())
	if err := f.Close(); err != nil {
		return result, err
	}
	db, err := database(f.Name(), "rw")
	if err != nil {
		return result, err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`PRAGMA user_version=1;
CREATE TABLE trajectory_meta (trajectory_id TEXT PRIMARY KEY, cascade_id TEXT, trajectory_type INTEGER, source INTEGER);
CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_type INTEGER NOT NULL DEFAULT 0, status INTEGER NOT NULL DEFAULT 0, has_subtrajectory NUMERIC NOT NULL DEFAULT false, metadata BLOB, error_details BLOB, permissions BLOB, task_details BLOB, render_info BLOB, step_payload BLOB, step_format INTEGER NOT NULL DEFAULT 0);
CREATE INDEX idx_steps_status ON steps(status);
CREATE INDEX idx_steps_step_type ON steps(step_type);
CREATE TABLE gen_metadata (idx INTEGER PRIMARY KEY, data BLOB, size INTEGER NOT NULL DEFAULT 0);
CREATE TABLE executor_metadata (idx INTEGER PRIMARY KEY, data BLOB);
CREATE TABLE parent_references (idx INTEGER PRIMARY KEY, data BLOB);
CREATE TABLE trajectory_metadata_blob (id TEXT PRIMARY KEY DEFAULT 'main', data BLOB);
CREATE TABLE battle_mode_infos (idx INTEGER PRIMARY KEY, data BLOB);`)
	if err != nil {
		return result, err
	}
	uri := (&url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(c.Source.Dir), "/")}).String()
	meta := protoJoin(protoBytes(1, protoText(1, uri)), protoBytes(2, protoTimestamp(now)), protoText(6, result.ID), protoText(7, uri), protoText(18, "default-cli-project"))
	if _, err := tx.Exec("INSERT INTO trajectory_meta VALUES(?,?,4,17)", trajectory.String(), result.ID); err != nil {
		return result, err
	}
	if _, err := tx.Exec("INSERT INTO trajectory_metadata_blob(id,data) VALUES('main',?)", meta); err != nil {
		return result, err
	}
	for i, s := range steps {
		if _, err := tx.Exec("INSERT INTO steps(idx,step_type,status,metadata,step_payload,error_details) VALUES(?,?,?,?,?,?)", i, s.kind, s.status, s.metadata, s.payload, s.error); err != nil {
			return result, err
		}
	}
	if err := tx.Commit(); err != nil {
		return result, err
	}
	if err := db.Close(); err != nil {
		return result, err
	}
	result.Path = filepath.Join(dir, result.ID+".db")
	if err := os.Link(f.Name(), result.Path); err != nil {
		return result, err
	}
	brain := filepath.Join(root, "brain", result.ID)
	owned := false
	err = func() error {
		if err := os.MkdirAll(filepath.Dir(brain), 0700); err != nil {
			return err
		}
		if err := os.Mkdir(brain, 0700); err != nil {
			return err
		}
		owned = true
		logs := filepath.Join(brain, ".system_generated", "logs")
		if err := os.MkdirAll(logs, 0700); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(logs, "transcript_full.jsonl"), transcript.Bytes(), 0600); err != nil {
			return err
		}
		return c.registerAntigravity(root, result.ID, trajectory.String(), len(steps), lastUser, now, meta, uri)
	}()
	if err != nil {
		err = errors.Join(err, os.Remove(result.Path))
		if owned {
			err = errors.Join(err, os.RemoveAll(brain))
		}
	}
	return result, err
}

func (c Conversation) registerAntigravity(root, id, trajectory string, count, lastUser int, at time.Time, metadata []byte, uri string) error {
	path := filepath.Join(root, "conversation_summaries.db")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		err = f.Close()
	}
	if err != nil && !os.IsExist(err) {
		return err
	}
	db, err := database(path, "rw")
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS conversation_summaries (
conversation_id TEXT PRIMARY KEY, title TEXT NOT NULL DEFAULT '', preview TEXT NOT NULL DEFAULT '', step_count INTEGER NOT NULL DEFAULT 0,
last_modified_time DATETIME NOT NULL, workspace_uris TEXT NOT NULL, status TEXT NOT NULL DEFAULT '', source TEXT NOT NULL DEFAULT '',
project_id TEXT NOT NULL DEFAULT '', agent_name TEXT NOT NULL DEFAULT '', parent_conversation_id TEXT NOT NULL DEFAULT '', nesting_depth INTEGER NOT NULL DEFAULT 0,
battle_id TEXT NOT NULL DEFAULT '', winning_conversation_id TEXT NOT NULL DEFAULT '', not_fully_idle NUMERIC NOT NULL DEFAULT false, killed NUMERIC NOT NULL DEFAULT false,
last_user_input_time DATETIME NOT NULL, last_user_input_step_index INTEGER NOT NULL DEFAULT -1, app_data_dir TEXT NOT NULL DEFAULT '', raw_summary BLOB, group_id TEXT NOT NULL DEFAULT '')`)
	if err != nil {
		return err
	}
	title := c.Source.Title
	if title == "" {
		for _, m := range c.Messages {
			if m.Role == "user" && len(m.Parts) > 0 && m.Parts[0].Kind == "text" {
				title = m.Parts[0].Text
				break
			}
		}
	}
	stamp := protoTimestamp(at)
	summary := protoJoin(protoText(1, title), protoNumber(2, uint64(count)), protoBytes(3, stamp), protoText(4, trajectory), protoNumber(5, 1), protoBytes(7, stamp), protoBytes(9, protoText(1, uri)), protoBytes(10, stamp), protoText(15, title), protoNumber(16, uint64(lastUser)), protoBytes(17, metadata))
	workspaces, err := json.Marshal([]string{uri})
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO conversation_summaries(conversation_id,title,preview,step_count,last_modified_time,workspace_uris,status,project_id,last_user_input_time,last_user_input_step_index,app_data_dir,raw_summary)
VALUES(?,?,?,?,?,?,'CASCADE_RUN_STATUS_IDLE','default-cli-project',?,?,'antigravity-cli',?)`, id, title, title, count, at.Format(time.RFC3339Nano), string(workspaces), at.Format(time.RFC3339Nano), lastUser, summary)
	return err
}
