package convert

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

type object = map[string]any

// OMP updates the first 256 bytes (including LF) in place. Never let a
// long or escaped title move the beginning of the Session header.
func ompTitle(title string, now time.Time) []byte {
	stamp := now.Format("2006-01-02T15:04:05.000Z")
	quoted, _ := json.Marshal(title)
	line := fmt.Sprintf(`{"type":"title","v":1,"title":%s,"updatedAt":"%s","pad":"`, quoted, stamp)
	if len(line) > 253 {
		return ompTitle("", now)
	}
	return []byte(line + strings.Repeat(" ", 253-len(line)) + "\"}\n")
}

func (c Conversation) encode(format, id string, now time.Time) ([]byte, int, error) {
	var records []object
	count := 0
	custom := map[string]bool{}
	stamp := now.Format(time.RFC3339Nano)
	if format == "pi" || format == "omp" {
		records = append(records, object{"type": "session", "version": 3, "id": id, "timestamp": stamp, "cwd": c.Source.Dir})
	}
	if format == "codex" {
		records = append(records, object{"type": "session_meta", "timestamp": stamp, "payload": object{
			"id": id, "timestamp": stamp, "cwd": c.Source.Dir, "originator": "ax", "source": "cli", "cli_version": "", "history_mode": "legacy",
		}})
	}
	var parent any
	var firstKept string
	for i, m := range c.Messages {
		at := m.Time
		if at.IsZero() {
			at = now
			c.Notes["missing message timestamp replaced with conversion time"]++
		}
		stamp = at.Format(time.RFC3339Nano)
		parts := c.encodeParts(format, m)
		if len(parts) == 0 && m.Role != "tool" {
			continue
		}
		count++
		if format == "codex" {
			emit := func(payload object) {
				records = append(records, object{"timestamp": stamp, "type": "response_item", "payload": payload, "axConversion": importMetadata{UsageUnknown: m.Role == "assistant"}})
			}
			if m.Role == "tool" {
				kind := "function_call_output"
				if custom[m.CallID] {
					kind = "custom_tool_call_output"
				}
				emit(object{"type": kind, "call_id": m.CallID, "output": parts})
				if m.Error {
					c.Losses["tool error flag unavailable in Codex output records"]++
				}
				continue
			}
			var content []object
			flush := func() {
				if len(content) > 0 {
					emit(object{"type": "message", "role": m.Role, "content": content})
					content = nil
				}
			}
			for _, part := range parts {
				if part["type"] == "function_call" || part["type"] == "custom_tool_call" {
					flush()
					custom[part["call_id"].(string)] = part["type"] == "custom_tool_call"
					emit(part)
				} else {
					content = append(content, part)
				}
			}
			flush()
			continue
		}
		entry, err := uuid.NewRandom()
		if err != nil {
			return nil, 0, err
		}
		message := object{"role": m.Role, "content": parts}
		record := object{"timestamp": stamp, "message": message}
		imported := importMetadata{Calls: map[string]importedCall{}, UsageUnknown: m.Role == "assistant"}
		for _, p := range m.Parts {
			if p.Kind == "call" && (p.Custom || p.Namespace != "") {
				imported.Calls[p.ID] = importedCall{Custom: p.Custom, Namespace: p.Namespace}
			}
		}
		switch format {
		case "claude":
			record["type"], record["uuid"], record["parentUuid"] = m.Role, entry.String(), parent
			record["sessionId"], record["cwd"], record["isSidechain"], record["userType"] = id, c.Source.Dir, false, "external"
			if m.Role == "assistant" {
				message["id"], message["type"], message["model"] = "msg_"+entry.String(), "message", cmp.Or(m.Model, "unknown")
				message["stop_reason"] = "end_turn"
				for _, p := range m.Parts {
					if p.Kind == "call" {
						message["stop_reason"] = "tool_use"
					}
				}
			}
			if m.Role == "tool" {
				record["type"], message["role"] = "user", "user"
				message["content"] = []object{{"type": "tool_result", "tool_use_id": m.CallID, "content": parts, "is_error": m.Error}}
			}
		case "pi", "omp":
			record["type"], record["id"], record["parentId"] = "message", entry.String(), parent
			message["timestamp"] = at.UnixMilli()
			if m.Role == "assistant" {
				message["api"], message["provider"], message["model"] = "ax-import", "ax-import", cmp.Or(m.Model, "unknown")
				message["stopReason"] = "stop"
				message["usage"] = object{"input": 0, "output": 0, "cacheRead": 0, "cacheWrite": 0, "totalTokens": 0, "cost": object{"input": 0, "output": 0, "cacheRead": 0, "cacheWrite": 0, "total": 0}}
				c.Notes["Pi requires numeric usage; imported counters are placeholders, not measured usage"]++
				for _, p := range m.Parts {
					if p.Kind == "call" {
						message["stopReason"] = "toolUse"
					}
				}
			}
			if m.Role == "tool" {
				message["role"], message["toolCallId"], message["toolName"], message["isError"] = "toolResult", m.CallID, m.Tool, m.Error
			}
		default:
			return nil, 0, fmt.Errorf("unsupported destination format %q", format)
		}
		if len(imported.Calls) > 0 || imported.UsageUnknown {
			record["axConversion"] = imported
		}
		records = append(records, record)
		parent = entry.String()
		if cp := c.Compaction; format == "omp" && cp != nil && cp.FirstKept >= 0 && i >= cp.FirstKept && i < cp.End {
			if firstKept == "" {
				firstKept = entry.String()
			}
			if i+1 == cp.End && cp.Summary != "" {
				compactID, err := uuid.NewRandom()
				if err != nil {
					return nil, 0, err
				}
				records = append(records, object{"type": "compaction", "id": compactID.String(), "parentId": parent, "timestamp": stamp,
					"firstKeptEntryId": firstKept, "summary": cp.Summary, "tokensBefore": cp.TokensBefore})
				parent = compactID.String()
			}
		}
	}
	var out bytes.Buffer
	if format == "omp" {
		out.Write(ompTitle(cmp.Or(c.Source.Name, c.Source.Title), now))
	}
	if count == 0 {
		return nil, 0, fmt.Errorf("no portable messages remain for %s", format)
	}
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	for _, record := range records {
		if err := encoder.Encode(record); err != nil {
			return nil, 0, err
		}
	}
	return out.Bytes(), count, nil
}

func (c Conversation) encodeParts(format string, m Message) []object {
	out := []object{}
	for _, p := range m.Parts {
		switch p.Kind {
		case "text":
			kind := "text"
			if format == "codex" {
				kind = "input_text"
				if m.Role == "assistant" {
					kind = "output_text"
				}
			}
			out = append(out, object{"type": kind, "text": p.Text})
		case "call":
			var call object
			switch format {
			case "codex":
				call = object{"type": "function_call", "call_id": p.ID, "name": p.Name, "arguments": string(p.Arguments)}
				if p.Custom {
					call = object{"type": "custom_tool_call", "call_id": p.ID, "name": p.Name, "input": p.Text}
				}
				if p.Namespace != "" {
					call["namespace"] = p.Namespace
				}
			case "claude":
				call = object{"type": "tool_use", "id": p.ID, "name": p.Name, "input": p.Arguments}
			case "pi", "omp":
				call = object{"type": "toolCall", "id": p.ID, "name": p.Name, "arguments": p.Arguments}
			}
			out = append(out, call)
		case "image":
			switch format {
			case "codex":
				url := p.URL
				if p.Data != "" {
					url = "data:" + p.MIME + ";base64," + p.Data
				}
				out = append(out, object{"type": "input_image", "image_url": url})
			case "claude":
				source := object{"type": "base64", "media_type": p.MIME, "data": p.Data}
				if p.URL != "" {
					source = object{"type": "url", "url": p.URL}
				}
				out = append(out, object{"type": "image", "source": source})
			case "pi", "omp":
				if p.URL != "" {
					c.Losses["remote image URL unsupported by Pi; no network fetch performed"]++
				} else {
					out = append(out, object{"type": "image", "mimeType": p.MIME, "data": p.Data})
				}
			}
		default:
			c.Losses[format+" content: "+strings.TrimSpace(p.Kind)]++
		}
	}
	return out
}
