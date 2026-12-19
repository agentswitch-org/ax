package session

import (
	"cmp"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

// summary.json is Grok's index; updates.jsonl is its public ACP conversation
// stream. Do not index chat_history.jsonl (it also contains model inputs).
func parseGrok(path string) *Session {
	var summary struct {
		Info           struct{ ID, Cwd string }
		GeneratedTitle string `json:"generated_title"`
		ManualTitle    bool   `json:"title_is_manual"`
		Parent         string `json:"parent_session_id"`
		Summary        string `json:"session_summary"`
		Model          string `json:"current_model_id"`
		Effort         string `json:"reasoning_effort"`
		ContextWindow  int    `json:"context_window"`
		Created        string `json:"created_at"`
		Updated        string `json:"updated_at"`
		Active         string `json:"last_active_at"`
	}
	dir := filepath.Dir(path)
	if filepath.Base(path) != "summary.json" || !readGrokJSON(path, &summary) {
		return nil
	}
	id := summary.Info.ID
	if len(id) != 36 || uuid.Validate(id) != nil || id != filepath.Base(dir) || summary.Info.Cwd == "" {
		return nil
	}
	s := &Session{
		File: filepath.Join(dir, "updates.jsonl"), Created: parseTime(summary.Created), Effort: summary.Effort,
		Details: Details{ID: id, Dir: summary.Info.Cwd, Model: summary.Model, CtxWindow: summary.ContextWindow,
			Title: cmp.Or(summary.GeneratedTitle, summary.Summary), Last: parseTime(cmp.Or(summary.Active, summary.Updated, summary.Created))},
	}
	readGrokTurnState(s)
	if s.TurnAt.After(s.Last) {
		s.Last = s.TurnAt
	}
	if summary.ManualTitle {
		s.Name = s.Title
	}
	if len(summary.Parent) == 36 && uuid.Validate(summary.Parent) == nil && summary.Parent != id {
		s.Parent = summary.Parent
	}
	var ledger struct {
		SessionID string
		Session   *struct {
			InputTokens, OutputTokens, CachedReadTokens, CacheCreationTokens int
			CostUSDTicks                                                     *int64
		}
	}
	if readGrokJSON(filepath.Join(dir, "usage.json"), &ledger) && ledger.SessionID == id && ledger.Session != nil {
		u := ledger.Session
		s.InTok = max(0, u.InputTokens-u.CachedReadTokens-u.CacheCreationTokens)
		s.OutTok = u.OutputTokens
		s.CacheReadT = u.CachedReadTokens
		s.CacheWriteT = u.CacheCreationTokens
		if u.CostUSDTicks != nil {
			s.HasCost = true
			s.Cost = float64(*u.CostUSDTicks) / 1e10
		}
	} else {
		s.UsageIncomplete = true
	}
	return s
}

// A long-running Session can have a large updates stream. For the index we
// only need recent public ACP event headers, never the message or tool bodies.
func readGrokTurnState(s *Session) {
	f, err := os.Open(s.File)
	if err != nil {
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return
	}
	const (
		initialLimit = 128 << 10
		maxLimit     = 4 << 20
	)
	type header struct {
		Method    string
		Timestamp int64
		Micros    int64 `json:"timestamp_us"`
		Params    struct {
			SessionID string
			Meta      struct {
				TotalTokens          int
				RequestTrimmedTokens *int
			} `json:"_meta"`
			Update struct {
				SessionUpdate string
				Used, Size    int
				ContextWindow int `json:"context_window"`
				TokensUsed    int `json:"tokens_used"`
				TokensAfter   int `json:"tokens_after"`
			}
		}
	}
	for limit := int64(initialLimit); ; limit *= 2 {
		offset := max(int64(0), info.Size()-limit)
		dec := newRecordDecoder[header](io.NewSectionReader(f, offset, info.Size()-offset))
		matched := 0
		for dec.Next() {
			r := dec.Record
			if r.Params.SessionID != s.ID || (offset > 0 && dec.Cursor == 1) {
				continue
			}
			matched++
			var stamp time.Time
			if r.Micros > 0 {
				stamp = time.UnixMicro(r.Micros)
			} else if r.Timestamp > 0 {
				stamp = time.Unix(r.Timestamp, 0)
			}
			u := r.Params.Update
			if r.Method == "session/update" && r.Params.Meta.RequestTrimmedTokens != nil && r.Params.Meta.TotalTokens > 0 {
				s.CtxTok = r.Params.Meta.TotalTokens
			}
			switch r.Method + "/" + u.SessionUpdate {
			case "session/update/usage_update":
				if u.Used > 0 && u.Size > 0 {
					s.CtxTok, s.CtxWindow = u.Used, u.Size
				}
			case "_x.ai/session/update/auto_compact_started":
				if u.TokensUsed > 0 && u.ContextWindow > 0 {
					s.CtxTok, s.CtxWindow = u.TokensUsed, u.ContextWindow
				}
			case "_x.ai/session/update/auto_compact_completed":
				if u.TokensAfter > 0 {
					s.CtxTok = u.TokensAfter
				}
			case "_x.ai/session/update/turn_completed":
				s.recordTurn("stop", stamp)
			case "session/update/user_message_chunk", "session/update/agent_message_chunk", "session/update/tool_call":
				s.recordTurn("working", stamp)
			}
		}
		if matched > 0 || offset == 0 || limit >= maxLimit {
			break
		}
	}
}

// Fill absent limits from the owning store's exact model ID. Decode only
// the model limit, once per store per index; never persist the catalog.
func grokContextWindows(rows []Session) {
	type model struct {
		Info struct {
			Window int `json:"context_window"`
		}
	}
	stores := map[string]map[string]model{}
	for i, s := range rows {
		if s.CtxWindow != 0 || s.Model == "" {
			continue
		}
		root := filepath.Clean(filepath.Join(filepath.Dir(s.File), "..", "..", ".."))
		models, ok := stores[root]
		if !ok {
			var catalog struct{ Models map[string]model }
			if readGrokJSON(filepath.Join(root, "models_cache.json"), &catalog) {
				models = catalog.Models
			}
			stores[root] = models
		}
		rows[i].CtxWindow = max(0, models[s.Model].Info.Window)
	}
}

// Grok stores a child transcript like any other Session. Only the parent's
// native child record proves the relationship; a fork isn't a subagent.
func markGrokSubagents(rows []Session) {
	type key struct{ store, id string }
	store := func(s Session) string { return filepath.Dir(filepath.Dir(filepath.Dir(s.File))) }
	indices := make(map[key]int, len(rows))
	for i, s := range rows {
		indices[key{store(s), s.ID}] = i
	}
	for _, s := range rows {
		dir := filepath.Join(filepath.Dir(s.File), "subagents")
		entries, _ := os.ReadDir(dir)
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			var link struct {
				Parent string `json:"parent_session_id"`
				Child  string `json:"child_session_id"`
			}
			if !readGrokJSON(filepath.Join(dir, entry.Name(), "meta.json"), &link) || link.Parent != s.ID || link.Child == s.ID {
				continue
			}
			if i, ok := indices[key{store(s), link.Child}]; ok {
				rows[i].Subagent, rows[i].Parent = true, s.ID
			}
		}
	}
}

func readGrokJSON(path string, v any) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	return json.NewDecoder(f).Decode(v) == nil
}

// A failed Grok request can end without any agent_message_chunk. Use the
// final turn_completed event, not retry_state (which can recover or repeat).
// Only expose the public error message, never the RPC data or agent_result.
type grokCompletion struct {
	StopReason string          `json:"stop_reason"`
	Error      json.RawMessage `json:"error"`
}

func (c grokCompletion) failure() string {
	if c.StopReason != "error" {
		return ""
	}
	var rpc struct {
		Message string
		Data    struct{ Message string }
	}
	if len(c.Error) > 0 && c.Error[0] == '"' {
		_ = json.Unmarshal(c.Error, &rpc.Message)
	} else {
		_ = json.Unmarshal(c.Error, &rpc)
	}
	// The outer RPC message is often just "Internal error".
	msg := cmp.Or(strings.TrimSpace(rpc.Data.Message), strings.TrimSpace(rpc.Message))
	msg = strings.TrimSpace(strings.Join(strings.FieldsFunc(msg, unicode.IsControl), " "))
	return cmp.Or(clipTraceBody(msg, 2048), "Grok ended the turn with an unspecified error.")
}

type grokUpdate struct {
	Method    string
	Timestamp int64
	Micros    int64 `json:"timestamp_us"`
	Params    struct {
		SessionID string
		Update    struct {
			grokCompletion
			SessionUpdate string
			Content       struct{ Type, Text string }
		}
	}
}

func (r *grokUpdate) stamp() string {
	if at := grokStamp(r.Micros, r.Timestamp); !at.IsZero() {
		return at.Format(time.RFC3339Nano)
	}
	return ""
}

// Join streamed text deltas. Seq stays a physical record cursor so --since
// and --follow never replay an already returned chunk. Thoughts, system
// inputs, hooks and tool payloads are not conversation text.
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
			if msg := u.failure(); msg != "" {
				emit(NormTurn{Seq: dec.Cursor, Role: "error", Text: msg, Ts: rec.stamp()})
			}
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
			current.Ts = rec.stamp()
		}
		current.Seq = dec.Cursor
		text.WriteString(u.Content.Text)
	}
	flush()
	return dec.resumeCursor()
}
