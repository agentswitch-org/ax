package session

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"slices"
)

type NormTurn struct {
	Seq    int         `json:"seq"`
	Role   string      `json:"role"`
	Model  string      `json:"model,omitempty"`
	Ts     string      `json:"ts,omitempty"`
	Text   string      `json:"text,omitempty"`
	Tokens NormTokens  `json:"tokens"`
	Trace  []TraceItem `json:"trace,omitempty"`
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

// TurnsFromOffset incrementally reads newly appended JSONL turns starting at
// byte offset (with cursor already at since), avoiding full-file rescans on
// append-only transcripts. Non-JSONL formats (e.g. grok) fall back to offset 0.
func TurnsFromOffset(format, path string, since int, offset int64) ([]NormTurn, int, int64) {
	if offset <= 0 || format == "grok" {
		var turns []NormTurn
		cursor, nextOff := walkNormTurnsOffset(format, path, since, 0, false, func(t NormTurn) { turns = append(turns, t) })
		return turns, cursor, nextOff
	}
	var turns []NormTurn
	cursor, nextOff := walkNormTurnsOffset(format, path, since, offset, false, func(t NormTurn) { turns = append(turns, t) })
	return turns, cursor, nextOff
}

func walkNormTurns(format, path string, since int, textOnly bool, emit func(NormTurn), includeTools ...bool) int {
	cursor, _ := walkNormTurnsOffset(format, path, since, 0, textOnly, emit, includeTools...)
	return cursor
}

func walkNormTurnsOffset(format, path string, since int, offset int64, textOnly bool, emit func(NormTurn), includeTools ...bool) (int, int64) {
	f, err := os.Open(path)
	if err != nil {
		return since, offset
	}
	defer f.Close()
	if format == "grok" {
		return grokTurns(f, path, since, emit), 0
	}
	startCursor := 0
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			offset = 0
		} else {
			startCursor = since
		}
	}
	return readNormJSONL(f, format, since, startCursor, offset, textOnly, emit, includeTools...)
}

func recentJSONLText(format, path string, limit int, includeTools ...bool) []Turn {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil
	}
	end := info.Size()
	var turns []Turn
	for window := int64(128 << 10); end > 0 && len(turns) < limit; window = min(window*4, info.Size()) {
		start := max(0, end-window)
		offset := max(0, start-1)
		reader := bufio.NewReaderSize(io.NewSectionReader(f, offset, end-offset), 64<<10)
		if start > 0 {
			for {
				fragment, err := reader.ReadSlice('\n')
				offset += int64(len(fragment))
				if err != bufio.ErrBufferFull {
					break
				}
			}
			if offset == end {
				continue
			}
		}
		chunk := recentTextTurns(limit-len(turns), func(emit func(NormTurn)) {
			readNormJSONL(reader, format, 0, 0, 0, true, emit, includeTools...)
		})
		turns = slices.Concat(chunk, turns)
		end = offset
	}
	return turns
}

// Keep potentially large tool outputs out of ordinary reads and searches.
type codexTurnPayload struct {
	codexFailure
	Type, Role string
	Content    json.RawMessage
}

func (p codexTurnPayload) turn(kind, timestamp string) NormTurn {
	if kind == "event_msg" && codexFailed(p.Type) {
		return NormTurn{Role: "error", Ts: timestamp, Text: p.message()}
	}
	if kind == "response_item" && p.Type == "message" && (p.Role == "user" || p.Role == "assistant") {
		return NormTurn{Role: p.Role, Ts: timestamp, Text: extractText(p.Content)}
	}
	return NormTurn{}
}

func readNormJSONL(f io.Reader, format string, since, startCursor int, offset int64, textOnly bool, emit func(NormTurn), includeTools ...bool) (int, int64) {
	tools := len(includeTools) > 0 && includeTools[0]
	switch format {
	case "antigravity", "agy":
		return decodeTurnsOffset(f, since, startCursor, offset, textOnly, emit, func(r antigravityRecord) NormTurn { return r.turn() })
	case "claude", "pi", "omp":
		return decodeTurnsOffset(f, since, startCursor, offset, textOnly, emit, func(r messageRecord) NormTurn {
			claude := format == "claude"
			if role := r.role(claude); role != "" {
				if role == "assistant" && r.failed(claude) {
					return NormTurn{Role: "error", Model: r.Message.Model, Ts: r.Timestamp, Text: r.failure(claude), Tokens: r.Message.tokens(claude)}
				}
				if format == "omp" && role != "user" && role != "assistant" && role != "toolResult" {
					return NormTurn{}
				}
				if !claude && textOnly && role != "user" && role != "assistant" && !(tools && role == "toolResult") {
					return NormTurn{}
				}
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
			return decodeTurnsOffset(f, since, startCursor, offset, textOnly, emit, func(r struct {
				Type, Timestamp string
				Payload         struct {
					codexTurnPayload
					Output json.RawMessage
				}
			}) NormTurn {
				p := r.Payload
				if r.Type == "response_item" && (p.Type == "function_call_output" || p.Type == "custom_tool_call_output") {
					return NormTurn{Role: "tool", Ts: r.Timestamp, Text: extractText(p.Output)}
				}
				return p.turn(r.Type, r.Timestamp)
			})
		}
		return decodeTurnsOffset(f, since, startCursor, offset, textOnly, emit, func(r struct {
			Type, Timestamp string
			Payload         codexTurnPayload
		}) NormTurn {
			return r.Payload.turn(r.Type, r.Timestamp)
		})
	}
	return 0, 0
}

func decodeTurnsOffset[T any](r io.Reader, since, startCursor int, baseOffset int64, textOnly bool, emit func(NormTurn), normalize func(T) NormTurn) (int, int64) {
	dec := newRecordDecoder[T](r)
	dec.Cursor = startCursor
	dec.Bytes = baseOffset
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
	return dec.resumeCursor(), dec.Bytes
}
