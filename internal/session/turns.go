package session

import (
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

func walkNormTurns(format, path string, since int, textOnly bool, emit func(NormTurn)) int {
	f, err := os.Open(path)
	if err != nil {
		return since
	}
	defer f.Close()
	switch format {
	case "antigravity":
		return decodeTurns(f, since, textOnly, emit, func(r antigravityRecord) NormTurn { return r.turn() })
	case "claude", "pi":
		return decodeTurns(f, since, textOnly, emit, func(r messageRecord) NormTurn {
			claude := format == "claude"
			if role := r.role(claude); role != "" {
				return NormTurn{Role: role, Model: r.Message.Model, Ts: r.Timestamp, Text: extractText(r.Message.Content), Tokens: r.Message.tokens(claude)}
			}
			return NormTurn{}
		})
	case "codex":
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
	return dec.Cursor
}
