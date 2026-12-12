package session

import (
	"encoding/json"
	"io"
	"os"
)

type NormTurn struct {
	Seq    int        `json:"seq"`
	Role   string     `json:"role"`
	Model  string     `json:"model,omitempty"`
	Ts     string     `json:"ts,omitempty"`
	Text   string     `json:"text,omitempty"`
	Tokens NormTokens `json:"tokens"`
}

type NormTokens struct {
	In         int `json:"in"`
	Out        int `json:"out"`
	CacheRead  int `json:"cache_read"`
	CacheWrite int `json:"cache_write"`
}

func Turns(format, path string, since int) ([]NormTurn, int) {
	var turns []NormTurn
	cursor := walkNormTurns(format, path, since, false, func(t NormTurn) { turns = append(turns, t) })
	return turns, cursor
}

func walkNormTurns(format, path string, since int, textOnly bool, emit func(NormTurn), includeTools ...bool) int {
	tools := len(includeTools) > 0 && includeTools[0]
	f, err := os.Open(path)
	if err != nil {
		return since
	}
	defer f.Close()
	switch format {
	case "grok":
		return grokTurns(f, path, since, emit)
	case "antigravity":
		return decodeTurns(f, since, textOnly, emit, func(r antigravityRecord) NormTurn { return r.turn() })
	case "claude", "pi":
		return decodeTurns(f, since, textOnly, emit, func(r messageRecord) NormTurn {
			claude := format == "claude"
			if role := r.role(claude); role != "" {
				if tools && claude && role == "user" {
					var blocks []struct {
						Type    string          `json:"type"`
						Content json.RawMessage `json:"content"`
					}
					if json.Unmarshal(r.Message.Content, &blocks) == nil {
						for _, block := range blocks {
							if text := extractText(block.Content); block.Type == "tool_result" && text != "" {
								emit(NormTurn{Role: "tool", Ts: r.Timestamp, Text: text})
							}
						}
					}
				}
				return NormTurn{Role: role, Model: r.Message.Model, Ts: r.Timestamp, Text: extractText(r.Message.Content), Tokens: r.Message.tokens(claude)}
			}
			return NormTurn{}
		})
	case "codex":
		if tools {
			return decodeTurns(f, since, true, emit, func(r struct {
				Type, Timestamp string
				Payload         struct {
					Type, Role      string
					Content, Output json.RawMessage
				}
			}) NormTurn {
				if r.Type != "response_item" {
					return NormTurn{}
				}
				p := r.Payload
				switch p.Type {
				case "function_call_output", "custom_tool_call_output":
					return NormTurn{Role: "tool", Ts: r.Timestamp, Text: extractText(p.Output)}
				case "message":
					if p.Role == "user" || p.Role == "assistant" {
						return NormTurn{Role: p.Role, Ts: r.Timestamp, Text: extractText(p.Content)}
					}
				}
				return NormTurn{}
			})
		}
		return decodeTurns(f, since, textOnly, emit, func(r codexRec) NormTurn {
			if r.Type != "response_item" {
				return NormTurn{}
			}
			p := r.Payload
			if textOnly && (p.Type != "message" || (p.Role != "user" && p.Role != "assistant")) {
				return NormTurn{}
			}
			return NormTurn{Role: p.Role, Ts: r.Timestamp, Text: extractText(p.Content)}
		})
	}
	return 0
}

func decodeTurns[T any](r io.Reader, since int, textOnly bool, emit func(NormTurn), normalize func(T) NormTurn) int {
	dec := newRecordDecoder[T](r)
	for dec.Next() {
		if dec.Cursor <= since {
			continue
		}
		turn := normalize(dec.Record)
		if turn.Text == "" && (textOnly || turn.Tokens.Out <= 0) {
			continue
		}
		turn.Seq = dec.Cursor
		emit(turn)
	}
	return dec.resumeCursor()
}
