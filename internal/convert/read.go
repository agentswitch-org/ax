package convert

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

type nativeRecord struct {
	Type             string          `json:"type"`
	Timestamp        string          `json:"timestamp"`
	ID               string          `json:"id"`
	UUID             string          `json:"uuid"`
	ParentID         string          `json:"parentId"`
	ParentUUID       string          `json:"parentUuid"`
	Cwd              string          `json:"cwd"`
	Payload          json.RawMessage `json:"payload"`
	Message          *nativeMessage  `json:"message"`
	Imported         importMetadata  `json:"axConversion"`
	Summary          json.RawMessage `json:"summary"`
	FirstKeptEntryID string          `json:"firstKeptEntryId"`
	TokensBefore     int             `json:"tokensBefore"`
}

type importMetadata struct {
	Calls        map[string]importedCall `json:"calls,omitempty"`
	UsageUnknown bool                    `json:"usageUnknown,omitempty"`
}

type importedCall struct {
	Custom    bool   `json:"custom,omitempty"`
	Namespace string `json:"namespace,omitempty"`
}

type nativeMessage struct {
	Type       string          `json:"type"`
	Role       string          `json:"role"`
	Model      string          `json:"model"`
	Content    json.RawMessage `json:"content"`
	CallID     string          `json:"call_id"`
	ToolCallID string          `json:"toolCallId"`
	ToolName   string          `json:"toolName"`
	Name       string          `json:"name"`
	Arguments  json.RawMessage `json:"arguments"`
	Output     json.RawMessage `json:"output"`
	Input      string          `json:"input"`
	IsError    bool            `json:"isError"`
	Namespace  string          `json:"namespace"`
	Usage      json.RawMessage `json:"usage"`
}

type nativePart struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	Arguments json.RawMessage `json:"arguments"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
	Data      string          `json:"data"`
	MIME      string          `json:"mimeType"`
	ImageURL  string          `json:"image_url"`
	Source    struct {
		Type string `json:"type"`
		MIME string `json:"media_type"`
		Data string `json:"data"`
		URL  string `json:"url"`
	} `json:"source"`
}

func activeBranch(records []nativeRecord, format string) ([]nativeRecord, error) {
	if format == "codex" {
		var out []nativeRecord
		var turns []int
		for _, r := range records {
			var payload struct {
				Type    string          `json:"type"`
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
				Turns   int             `json:"num_turns"`
			}
			if r.Type == "response_item" || r.Type == "event_msg" {
				if err := json.Unmarshal(r.Payload, &payload); err != nil {
					return nil, err
				}
			}
			if r.Type == "response_item" && payload.Type == "message" && payload.Role == "user" && !isCodexInjectedUserMessage(payload.Content) {
				turns = append(turns, len(out))
			}
			if r.Type == "event_msg" && payload.Type == "thread_rolled_back" {
				if payload.Turns <= 0 || payload.Turns > len(turns) {
					return nil, fmt.Errorf("invalid Codex rollback count %d", payload.Turns)
				}
				cut := len(turns) - payload.Turns
				out, turns = out[:turns[cut]], turns[:cut]
			} else {
				out = append(out, r)
			}
		}
		return out, nil
	}
	piFamily := format == "pi" || format == "omp"
	nodes, active := map[string]int{}, map[int]bool{}
	leaf := ""
	for i, r := range records {
		id := r.UUID
		if piFamily && r.Type != "session" {
			id = r.ID
		}
		if id != "" {
			if _, exists := nodes[id]; exists {
				return nil, fmt.Errorf("duplicate source record %q", id)
			}
			nodes[id] = i
			if r.Message != nil || piFamily {
				leaf = id
			}
		}
	}
	if leaf == "" {
		return records, nil
	}
	for leaf != "" {
		i, ok := nodes[leaf]
		if !ok {
			return nil, fmt.Errorf("source branch references missing record %q", leaf)
		}
		if active[i] {
			return nil, fmt.Errorf("source branch contains a cycle at %q", leaf)
		}
		active[i] = true
		leaf = records[i].ParentUUID
		if piFamily {
			leaf = records[i].ParentID
		}
	}
	var out []nativeRecord
	for i, r := range records {
		if active[i] || r.Message == nil && (!piFamily || r.ID == "" || r.Type == "session") {
			out = append(out, r)
		}
	}
	return out, nil
}

func (c *Conversation) readRecords(format string, records []nativeRecord) error {
	// A long Session can have many compactions. Only the latest active
	// summary is needed to resume; keep all earlier messages for scrollback.
	var keep string
	if format == "pi" || format == "omp" {
		for i := len(records) - 1; i >= 0; i-- {
			if records[i].Type == "compaction" {
				keep = records[i].FirstKeptEntryID
				break
			}
		}
	}
	first := -1
	for i, r := range records {
		if keep != "" && r.ID == keep {
			first = len(c.Messages)
		}
		if first >= 0 && r.Type == "compaction" && r.FirstKeptEntryID == keep {
			var summary string
			if json.Unmarshal(r.Summary, &summary) == nil && summary != "" {
				c.Compaction = &Compaction{FirstKept: first, End: len(c.Messages), Summary: summary, TokensBefore: r.TokensBefore}
			}
		}
		if err := c.readRecord(format, r); err != nil {
			return fmt.Errorf("record %d: %w", i+1, err)
		}
	}
	return nil
}

func (c *Conversation) readRecord(format string, r nativeRecord) error {
	c.Source.Dir = cmp.Or(c.Source.Dir, r.Cwd)
	var at time.Time
	if r.Timestamp != "" {
		var err error
		at, err = time.Parse(time.RFC3339Nano, r.Timestamp)
		if err != nil {
			return fmt.Errorf("timestamp: %w", err)
		}
	}
	if format == "codex" {
		if r.Type == "session_meta" {
			var header struct{ Cwd string }
			if err := json.Unmarshal(r.Payload, &header); err != nil {
				return err
			}
			c.Source.Dir = cmp.Or(c.Source.Dir, header.Cwd)
			return nil
		}
		if r.Type != "response_item" {
			if r.Type == "token_usage_record" || r.Type == "world_state" || r.Type == "turn_context" {
				c.Notes["codex metadata: "+r.Type]++
			} else if r.Type != "event_msg" {
				c.Losses["codex record: "+r.Type]++
			}
			return nil
		}
		var m nativeMessage
		if err := json.Unmarshal(r.Payload, &m); err != nil {
			return err
		}
		switch m.Type {
		case "message":
			return c.readMessage(format, m, at)
		case "function_call", "custom_tool_call":
			var args string
			custom := m.Type == "custom_tool_call"
			if custom {
				data, err := json.Marshal(map[string]string{"input": m.Input})
				if err != nil {
					return err
				}
				args = string(data)
			} else if err := json.Unmarshal(m.Arguments, &args); err != nil || !json.Valid([]byte(args)) {
				return fmt.Errorf("invalid JSON arguments for tool %q", m.CallID)
			}
			c.Messages = append(c.Messages, Message{Role: "assistant", Time: at, Parts: []Part{{Kind: "call", ID: m.CallID, Name: m.Name, Arguments: json.RawMessage(args), Custom: custom, Namespace: m.Namespace}}})
		case "function_call_output", "custom_tool_call_output":
			return c.readMessage(format, nativeMessage{Role: "toolResult", ToolCallID: m.CallID, Content: m.Output}, at)
		default:
			c.Losses["codex response: "+m.Type]++
		}
		return nil
	}
	if r.Message != nil {
		if len(r.Message.Usage) > 0 && !r.Imported.UsageUnknown {
			c.Notes["source token and cost accounting retained only in original session"]++
		}
		start := len(c.Messages)
		if err := c.readMessage(format, *r.Message, at); err != nil {
			return err
		}
		for _, m := range c.Messages[start:] {
			for i := range m.Parts {
				if meta, ok := r.Imported.Calls[m.Parts[i].ID]; ok {
					m.Parts[i].Custom, m.Parts[i].Namespace = meta.Custom, meta.Namespace
				}
			}
		}
		return nil
	}
	if format == "omp" && r.Type == "title" {
		return nil
	}
	switch r.Type {
	case "session":
	case "model_change", "thinking_level_change", "session_info", "label", "compaction", "file-history-snapshot", "progress", "system", "summary", "queue-operation", "last-prompt":
		c.Notes[format+" metadata: "+r.Type]++
	default:
		c.Losses[format+" record: "+r.Type]++
	}
	return nil
}

func (c *Conversation) readMessage(format string, r nativeMessage, at time.Time) error {
	if r.Role == "system" || r.Role == "developer" {
		c.Notes["source runtime instructions replaced by destination harness"]++
		return nil
	}
	if r.Role != "user" && r.Role != "assistant" && r.Role != "toolResult" {
		c.Losses[format+" role: "+r.Role]++
		return nil
	}
	m := Message{Role: r.Role, Time: at, Model: r.Model, CallID: r.ToolCallID, Tool: r.ToolName, Error: r.IsError}
	if m.Role == "toolResult" {
		m.Role = "tool"
	}
	parts, err := decodeParts(r.Content, m.Role == "tool")
	if err != nil {
		return err
	}
	flush := func() {
		if len(m.Parts) > 0 || m.Role == "tool" {
			c.Messages = append(c.Messages, m)
			m.Parts = nil
		}
	}
	for _, p := range parts {
		switch p.Type {
		case "text", "input_text", "output_text":
			m.Parts = append(m.Parts, Part{Kind: "text", Text: p.Text})
		case "tool_use", "toolCall":
			args := p.Input
			if p.Type == "toolCall" {
				args = p.Arguments
			}
			m.Parts = append(m.Parts, Part{Kind: "call", ID: p.ID, Name: p.Name, Arguments: args})
		case "tool_result":
			flush()
			if err := c.readMessage(format, nativeMessage{Role: "toolResult", ToolCallID: p.ToolUseID, Content: p.Content, IsError: p.IsError}, at); err != nil {
				return err
			}
		case "image", "input_image":
			part := Part{Kind: "image", MIME: p.MIME, Data: p.Data, URL: p.ImageURL}
			if p.Source.Type != "" {
				part.MIME, part.Data, part.URL = p.Source.MIME, p.Source.Data, p.Source.URL
			}
			if strings.HasPrefix(part.URL, "data:") {
				header, data, ok := strings.Cut(strings.TrimPrefix(part.URL, "data:"), ";base64,")
				if !ok {
					return fmt.Errorf("unsupported image data URL")
				}
				part.MIME, part.Data, part.URL = header, data, ""
			}
			if part.URL == "" && (part.MIME == "" || part.Data == "") {
				return fmt.Errorf("image has no URL or base64 content")
			}
			m.Parts = append(m.Parts, part)
		default:
			c.Losses[format+" content: "+p.Type]++
		}
	}
	flush()
	return nil
}

func isCodexInjectedUserMessage(raw json.RawMessage) bool {
	parts, err := decodeParts(raw, true)
	if err != nil || len(parts) == 0 {
		return false
	}
	var text string
	for _, p := range parts {
		if p.Type == "text" || p.Type == "input_text" {
			if t := strings.TrimSpace(p.Text); t != "" {
				text = t
				break
			}
		}
	}
	if text == "" {
		return false
	}
	if strings.HasPrefix(text, "# AGENTS.md instructions") && strings.Contains(text, "<INSTRUCTIONS>") {
		return true
	}
	for _, prefix := range []string{"<environment_context>", "<permissions instructions>", "<TURN_ABORTED>"} {
		if strings.HasPrefix(text, prefix) {
			return true
		}
	}
	return false
}

func decodeParts(raw json.RawMessage, allowEmpty bool) ([]nativePart, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		if allowEmpty {
			return nil, nil
		}
		return nil, fmt.Errorf("message content is missing")
	}
	if raw[0] == '"' {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return nil, err
		}
		return []nativePart{{Type: "text", Text: text}}, nil
	}
	var parts []nativePart
	err := json.Unmarshal(raw, &parts)
	return parts, err
}
