package convert

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/session"
)

type grokRawUpdate struct {
	Method    string `json:"method"`
	Timestamp int64  `json:"timestamp,omitempty"`
	Micros    int64  `json:"timestamp_us,omitempty"`
	Params    struct {
		SessionID string `json:"sessionId"`
		Update    struct {
			SessionUpdate string          `json:"sessionUpdate"`
			Content       json.RawMessage `json:"content,omitempty"`
			ToolCallID    string          `json:"toolCallId,omitempty"`
			Name          string          `json:"name,omitempty"`
			Kind          string          `json:"kind,omitempty"`
			Title         string          `json:"title,omitempty"`
			Status        string          `json:"status,omitempty"`
			RawInput      json.RawMessage `json:"rawInput,omitempty"`
			Input         json.RawMessage `json:"input,omitempty"`
			RawOutput     json.RawMessage `json:"rawOutput,omitempty"`
			Output        json.RawMessage `json:"output,omitempty"`
		} `json:"update"`
	} `json:"params"`
}

func grokEventTime(micros, sec int64) time.Time {
	if micros > 0 {
		return time.UnixMicro(micros).UTC()
	}
	if sec > 0 {
		return time.Unix(sec, 0).UTC()
	}
	return time.Time{}
}

func grokExtractText(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var obj struct {
		Text, Content, Output string
	}
	if json.Unmarshal(raw, &obj) == nil {
		if text := cmp.Or(obj.Text, obj.Content, obj.Output); text != "" {
			return text
		}
	}
	return trimmed
}

func (c *Conversation) readGrok() error {
	path := c.Source.File
	if path == "" {
		return fmt.Errorf("Grok session has no updates transcript path")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	id := c.Source.ID
	if id == "" {
		id = filepath.Base(filepath.Dir(path))
	}

	var curRole string
	var curAt time.Time
	var curBuf strings.Builder
	flushText := func() {
		if curBuf.Len() == 0 {
			curRole = ""
			curAt = time.Time{}
			return
		}
		c.Messages = append(c.Messages, Message{
			Role:  curRole,
			Model: c.Source.Model,
			Time:  curAt,
			Parts: []Part{{Kind: "text", Text: curBuf.String()}},
		})
		curBuf.Reset()
		curRole = ""
		curAt = time.Time{}
	}

	type pendingTool struct {
		id      string
		name    string
		args    json.RawMessage
		output  string
		isErr   bool
		done    bool
		at      time.Time
		resAt   time.Time
		emitted bool
	}
	toolOrder := []string{}
	tools := map[string]*pendingTool{}

	flushTools := func(final bool) {
		pending := toolOrder[:0]
		var callParts []Part
		var results []Message
		var callAt time.Time
		for _, tid := range toolOrder {
			pt := tools[tid]
			if pt.emitted {
				continue
			}
			if !final && !pt.done {
				pending = append(pending, tid)
				continue
			}
			pt.emitted = true
			if callAt.IsZero() {
				callAt = pt.at
			}
			callParts = append(callParts, Part{
				Kind:      "call",
				ID:        pt.id,
				Name:      pt.name,
				Arguments: normalizeJSONObject(pt.args),
			})
			if pt.done || pt.output != "" {
				results = append(results, Message{
					Role:   "tool",
					CallID: pt.id,
					Tool:   pt.name,
					Error:  pt.isErr,
					Time:   cmp.Or(pt.resAt, pt.at),
					Parts:  []Part{{Kind: "text", Text: pt.output}},
				})
			}
		}
		if len(callParts) > 0 {
			// Attach tool calls to immediately preceding assistant message if present.
			if n := len(c.Messages); n > 0 && c.Messages[n-1].Role == "assistant" {
				c.Messages[n-1].Parts = append(c.Messages[n-1].Parts, callParts...)
			} else {
				c.Messages = append(c.Messages, Message{
					Role:  "assistant",
					Model: c.Source.Model,
					Time:  callAt,
					Parts: callParts,
				})
			}
			c.Messages = append(c.Messages, results...)
		}
		toolOrder = pending
	}

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 16<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var rec grokRawUpdate
		if err := json.Unmarshal(line, &rec); err != nil {
			return fmt.Errorf("decode Grok update: %w", err)
		}
		if rec.Params.SessionID != "" && id != "" && rec.Params.SessionID != id {
			continue
		}
		at := grokEventTime(rec.Micros, rec.Timestamp)
		u := rec.Params.Update
		if rec.Method == "_x.ai/session/update" && u.SessionUpdate == "turn_completed" {
			flushText()
			flushTools(true)
			continue
		}
		if rec.Method != "session/update" {
			continue
		}
		switch u.SessionUpdate {
		case "user_message_chunk", "agent_message_chunk":
			nextRole := "assistant"
			if u.SessionUpdate == "user_message_chunk" {
				nextRole = "user"
			}
			var chunk struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			if json.Unmarshal(u.Content, &chunk) != nil || chunk.Type != "text" || chunk.Text == "" {
				continue
			}
			if curRole != nextRole {
				flushText()
				flushTools(nextRole == "user")
				curRole = nextRole
				curAt = at
			}
			curBuf.WriteString(chunk.Text)
		case "tool_call", "tool_call_update":
			flushText()
			callID := cmp.Or(strings.TrimSpace(u.ToolCallID), fmt.Sprintf("grok_call_%d", len(tools)+1))
			pt, ok := tools[callID]
			if !ok {
				pt = &pendingTool{
					id:   callID,
					name: cmp.Or(strings.TrimSpace(u.Name), strings.TrimSpace(u.Kind), strings.TrimSpace(u.Title), "tool"),
					at:   at,
				}
				tools[callID] = pt
				toolOrder = append(toolOrder, callID)
			}
			if name := cmp.Or(strings.TrimSpace(u.Name), strings.TrimSpace(u.Kind)); name != "" {
				pt.name = name
			}
			if inRaw := cmp.Or(string(u.RawInput), string(u.Input)); inRaw != "" {
				pt.args = json.RawMessage(inRaw)
			}
			outText := grokExtractText(u.RawOutput)
			if outText == "" {
				outText = grokExtractText(u.Output)
			}
			if outText == "" && u.SessionUpdate == "tool_call_update" {
				outText = grokExtractText(u.Content)
			}
			if outText != "" {
				pt.output, pt.done, pt.resAt = outText, true, at
			}
			switch strings.ToLower(strings.TrimSpace(u.Status)) {
			case "completed", "done", "succeeded", "success":
				pt.done, pt.resAt = true, at
			case "failed", "error":
				pt.done, pt.isErr, pt.resAt = true, true, at
			}
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	flushText()
	flushTools(true)
	return nil
}

func (c Conversation) writeGrok(root string, result Result, now time.Time, allowLoss bool) (Result, error) {
	var updates bytes.Buffer
	enc := json.NewEncoder(&updates)
	enc.SetEscapeHTML(false)
	emit := func(method string, us int64, update object) error {
		return enc.Encode(object{"method": method, "timestamp_us": us, "params": object{"sessionId": result.ID, "update": update}})
	}
	collectTexts := func(parts []Part, lossPrefix string) []string {
		var texts []string
		for _, p := range parts {
			if p.Kind == "text" {
				texts = append(texts, p.Text)
			} else {
				c.Losses[lossPrefix+strings.TrimSpace(p.Kind)]++
			}
		}
		return texts
	}

	var firstAt, lastAt time.Time
	var lastModel string
	count := 0

	for _, m := range c.Messages {
		at := c.messageTime(m, now, &firstAt, &lastAt)
		if m.Model != "" {
			lastModel = m.Model
		}
		us := at.UnixMicro()

		switch m.Role {
		case "user":
			texts := collectTexts(m.Parts, "Grok content: ")
			if len(texts) == 0 {
				continue
			}
			count++
			if err := emit("session/update", us, object{
				"sessionUpdate": "user_message_chunk",
				"content":       map[string]string{"type": "text", "text": strings.Join(texts, "\n")},
			}); err != nil {
				return result, err
			}
		case "assistant":
			emitted := false
			for _, p := range m.Parts {
				switch p.Kind {
				case "text":
					emitted = true
					if err := emit("session/update", us, object{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]string{"type": "text", "text": p.Text},
					}); err != nil {
						return result, err
					}
				case "call":
					emitted = true
					if err := emit("session/update", us, object{
						"sessionUpdate": "tool_call",
						"toolCallId":    p.ID,
						"name":          p.Name,
						"title":         p.Name,
						"status":        "running",
						"rawInput":      normalizeJSONObject(p.Arguments),
					}); err != nil {
						return result, err
					}
				default:
					c.Losses["Grok content: "+strings.TrimSpace(p.Kind)]++
				}
			}
			if emitted {
				count++
			}
		case "tool":
			texts := collectTexts(m.Parts, "Grok tool content: ")
			status := "completed"
			if m.Error {
				status = "failed"
			}
			count++
			if err := emit("session/update", us, object{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    m.CallID,
				"name":          cmp.Or(m.Tool, "tool"),
				"status":        status,
				"rawOutput":     strings.Join(texts, "\n"),
			}); err != nil {
				return result, err
			}
		}
	}

	result.Messages = count
	if err := c.checkOutput("Grok", count, allowLoss); err != nil {
		return result, err
	}
	firstAt, lastAt = cmp.Or(firstAt, now), cmp.Or(lastAt, now)
	if err := emit("_x.ai/session/update", lastAt.UnixMicro(), object{"sessionUpdate": "turn_completed", "stop_reason": "end_turn"}); err != nil {
		return result, err
	}

	title := cmp.Or(c.Source.Name, c.Source.Title, c.firstUserText())
	project := strings.Trim(strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, c.Source.Dir), "-")
	if project == "" {
		project = "session"
	}

	summary := object{
		"info":              map[string]string{"id": result.ID, "cwd": c.Source.Dir},
		"generated_title":   title,
		"title_is_manual":   c.Source.Name != "",
		"parent_session_id": c.Source.Parent,
		"session_summary":   title,
		"current_model_id":  cmp.Or(c.Source.Model, lastModel),
		"reasoning_effort":  c.Source.Effort,
		"context_window":    c.Source.CtxWindow,
		"created_at":        firstAt.UTC().Format(time.RFC3339Nano),
		"updated_at":        lastAt.UTC().Format(time.RFC3339Nano),
		"last_active_at":    lastAt.UTC().Format(time.RFC3339Nano),
	}
	usageSession := object{
		"inputTokens":         c.Source.InTok + c.Source.CacheReadT + c.Source.CacheWriteT,
		"outputTokens":        c.Source.OutTok,
		"cachedReadTokens":    c.Source.CacheReadT,
		"cacheCreationTokens": c.Source.CacheWriteT,
	}
	if c.Source.HasCost {
		usageSession["costUSDTicks"] = int64(c.Source.Cost * 1e10)
	}
	relDir := filepath.Join("sessions", project, result.ID)
	writeJSON := func(name string, v any) error {
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return err
		}
		return writeFileExclusiveInRoot(root, filepath.Join(relDir, name), append(b, '\n'), 0o600)
	}
	if err := writeFileExclusiveInRoot(root, filepath.Join(relDir, "updates.jsonl"), updates.Bytes(), 0o600); err != nil {
		return result, err
	}
	if err := writeJSON("usage.json", object{"sessionId": result.ID, "session": usageSession}); err != nil {
		return result, err
	}
	if err := writeJSON("summary.json", summary); err != nil {
		return result, err
	}
	result.Path = filepath.Join(root, relDir, "summary.json")
	return result, nil
}

// LoadGrokReadOnly reads a Grok session into canonical Conversation messages
// preserving tool calls and tool outputs.
func LoadGrokReadOnly(source session.Session) (Conversation, error) {
	c := newConversation(source)
	return c, c.readGrok()
}
