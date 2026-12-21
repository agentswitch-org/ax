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
	"github.com/google/uuid"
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
		Type    string `json:"type"`
		Text    string `json:"text"`
		Content string `json:"content"`
		Output  string `json:"output"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		if obj.Text != "" {
			return obj.Text
		}
		if obj.Content != "" {
			return obj.Content
		}
		if obj.Output != "" {
			return obj.Output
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
			inRaw := u.RawInput
			if len(inRaw) == 0 {
				inRaw = u.Input
			}
			if len(inRaw) > 0 {
				pt.args = inRaw
			}
			outRaw := u.RawOutput
			if len(outRaw) == 0 {
				outRaw = u.Output
			}
			if outText := grokExtractText(outRaw); outText != "" {
				pt.output = outText
				pt.done = true
				pt.resAt = at
			} else if len(u.Content) > 0 && u.SessionUpdate == "tool_call_update" {
				if outText := grokExtractText(u.Content); outText != "" {
					pt.output = outText
					pt.done = true
					pt.resAt = at
				}
			}
			st := strings.ToLower(strings.TrimSpace(u.Status))
			switch st {
			case "completed", "done", "succeeded", "success":
				pt.done = true
				pt.resAt = at
			case "failed", "error":
				pt.done = true
				pt.isErr = true
				pt.resAt = at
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
	if result.ID == "" {
		id, err := uuid.NewRandom()
		if err != nil {
			return result, err
		}
		result.ID = id.String()
	}

	var updates bytes.Buffer
	enc := json.NewEncoder(&updates)
	enc.SetEscapeHTML(false)

	var firstAt, lastAt time.Time
	var lastModel string
	count := 0

	for _, m := range c.Messages {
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
		us := at.UnixMicro()

		switch m.Role {
		case "user":
			var texts []string
			for _, p := range m.Parts {
				if p.Kind == "text" {
					texts = append(texts, p.Text)
				} else {
					c.Losses["Grok content: "+strings.TrimSpace(p.Kind)]++
				}
			}
			if len(texts) == 0 {
				continue
			}
			count++
			if err := enc.Encode(map[string]any{
				"method":       "session/update",
				"timestamp_us": us,
				"params": map[string]any{
					"sessionId": result.ID,
					"update": map[string]any{
						"sessionUpdate": "user_message_chunk",
						"content":       map[string]string{"type": "text", "text": strings.Join(texts, "\n")},
					},
				},
			}); err != nil {
				return result, err
			}
		case "assistant":
			emitted := false
			for _, p := range m.Parts {
				switch p.Kind {
				case "text":
					emitted = true
					if err := enc.Encode(map[string]any{
						"method":       "session/update",
						"timestamp_us": us,
						"params": map[string]any{
							"sessionId": result.ID,
							"update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]string{"type": "text", "text": p.Text},
							},
						},
					}); err != nil {
						return result, err
					}
				case "call":
					emitted = true
					if err := enc.Encode(map[string]any{
						"method":       "session/update",
						"timestamp_us": us,
						"params": map[string]any{
							"sessionId": result.ID,
							"update": map[string]any{
								"sessionUpdate": "tool_call",
								"toolCallId":    p.ID,
								"name":          p.Name,
								"title":         p.Name,
								"status":        "running",
								"rawInput":      normalizeJSONObject(p.Arguments),
							},
						},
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
			var texts []string
			for _, p := range m.Parts {
				if p.Kind == "text" {
					texts = append(texts, p.Text)
				} else {
					c.Losses["Grok tool content: "+strings.TrimSpace(p.Kind)]++
				}
			}
			status := "completed"
			if m.Error {
				status = "failed"
			}
			count++
			if err := enc.Encode(map[string]any{
				"method":       "session/update",
				"timestamp_us": us,
				"params": map[string]any{
					"sessionId": result.ID,
					"update": map[string]any{
						"sessionUpdate": "tool_call_update",
						"toolCallId":    m.CallID,
						"name":          cmp.Or(m.Tool, "tool"),
						"status":        status,
						"rawOutput":     strings.Join(texts, "\n"),
					},
				},
			}); err != nil {
				return result, err
			}
		}
	}

	result.Messages = count
	if len(c.Losses) > 0 && !allowLoss {
		return result, fmt.Errorf("conversion would omit or change unsupported content; inspect losses and use --allow-loss to accept them")
	}
	if count == 0 {
		return result, fmt.Errorf("no portable messages remain for Grok")
	}

	if firstAt.IsZero() {
		firstAt = now
	}
	if lastAt.IsZero() {
		lastAt = now
	}
	if err := enc.Encode(map[string]any{
		"method":       "_x.ai/session/update",
		"timestamp_us": lastAt.UnixMicro(),
		"params": map[string]any{
			"sessionId": result.ID,
			"update": map[string]any{
				"sessionUpdate": "turn_completed",
				"stop_reason":   "end_turn",
			},
		},
	}); err != nil {
		return result, err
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
	project := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, c.Source.Dir)
	project = strings.Trim(project, "-")
	if project == "" {
		project = "session"
	}

	summary := map[string]any{
		"info": map[string]string{
			"id":  result.ID,
			"cwd": c.Source.Dir,
		},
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
	summaryBytes, err := json.MarshalIndent(summary, "", "  ")
	if err != nil {
		return result, err
	}
	summaryBytes = append(summaryBytes, '\n')

	usageObj := map[string]any{
		"sessionId": result.ID,
		"session": map[string]any{
			"inputTokens":         c.Source.InTok + c.Source.CacheReadT + c.Source.CacheWriteT,
			"outputTokens":        c.Source.OutTok,
			"cachedReadTokens":    c.Source.CacheReadT,
			"cacheCreationTokens": c.Source.CacheWriteT,
		},
	}
	if c.Source.HasCost {
		usageObj["session"].(map[string]any)["costUSDTicks"] = int64(c.Source.Cost * 1e10)
	}
	usageBytes, err := json.MarshalIndent(usageObj, "", "  ")
	if err != nil {
		return result, err
	}
	usageBytes = append(usageBytes, '\n')

	relDir := filepath.Join("sessions", project, result.ID)
	if err := writeFileExclusiveInRoot(root, filepath.Join(relDir, "updates.jsonl"), updates.Bytes(), 0o600); err != nil {
		return result, err
	}
	if err := writeFileExclusiveInRoot(root, filepath.Join(relDir, "usage.json"), usageBytes, 0o600); err != nil {
		return result, err
	}
	if err := writeFileExclusiveInRoot(root, filepath.Join(relDir, "summary.json"), summaryBytes, 0o600); err != nil {
		return result, err
	}
	result.Path = filepath.Join(root, relDir, "summary.json")
	return result, nil
}

// LoadGrokReadOnly reads a Grok session into canonical Conversation messages
// preserving tool calls and tool outputs.
func LoadGrokReadOnly(source session.Session) (Conversation, error) {
	c := Conversation{Source: source, Losses: map[string]int{}, Notes: map[string]int{}}
	if err := c.readGrok(); err != nil {
		return c, err
	}
	return c, nil
}
