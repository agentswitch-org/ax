package session

import (
	"io"
	"path/filepath"
	"strings"
	"time"
)

type grokUpdate struct {
	Method    string
	Timestamp int64
	Micros    int64 `json:"timestamp_us"`
	Params    struct {
		SessionID string
		Update    struct {
			SessionUpdate string
			Content       struct{ Type, Text string }
		}
	}
}

func grokTurns(r io.Reader, path string, since int, emit func(NormTurn)) int {
	id := filepath.Base(filepath.Dir(path))
	dec := newRecordDecoder[grokUpdate](r)
	var current NormTurn
	var text strings.Builder
	flush := func() {
		if text.Len() != 0 {
			current.Text = text.String()
			emit(current)
		}
		current = NormTurn{}
		text.Reset()
	}
	for dec.Next() {
		rec := dec.Record
		if dec.Cursor <= since || rec.Params.SessionID != id {
			continue
		}
		u := rec.Params.Update
		if rec.Method == "_x.ai/session/update" && u.SessionUpdate == "turn_completed" {
			flush()
			continue
		}
		if rec.Method != "session/update" {
			continue
		}
		role := ""
		switch u.SessionUpdate {
		case "user_message_chunk":
			role = "user"
		case "agent_message_chunk":
			role = "assistant"
		default:
			flush()
			continue
		}
		if u.Content.Type != "text" || u.Content.Text == "" {
			continue
		}
		if current.Role != role {
			flush()
			current.Role = role
			if rec.Micros > 0 {
				current.Ts = time.UnixMicro(rec.Micros).UTC().Format(time.RFC3339Nano)
			} else if rec.Timestamp > 0 {
				current.Ts = time.Unix(rec.Timestamp, 0).UTC().Format(time.RFC3339)
			}
		}
		current.Seq = dec.Cursor
		text.WriteString(u.Content.Text)
	}
	flush()
	return dec.resumeCursor()
}
