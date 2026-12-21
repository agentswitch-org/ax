package session

import (
	"cmp"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Read only public message fields. Never stringify a provider response, RPC
// data, request headers or the harness's credential and diagnostic IDs.
type requestError struct {
	Name, Message string
	Data          struct{ Message string }
	Error         struct{ Message string }
}

func decodeRequestError(raw json.RawMessage) requestError {
	var e requestError
	if len(raw) > 0 && raw[0] == '"' {
		_ = json.Unmarshal(raw, &e.Message)
	} else if len(raw) > 0 {
		_ = json.Unmarshal(raw, &e)
	}
	return e
}

func (e requestError) message() string {
	return cmp.Or(strings.TrimSpace(e.Data.Message), strings.TrimSpace(e.Error.Message), strings.TrimSpace(e.Message))
}

func (e requestError) aborted() bool {
	switch strings.ToLower(cmp.Or(e.Name, e.Message)) {
	case "messageabortederror", "aborterror", "aborted", "cancelled", "canceled", "cancelederror", "cancellederror":
		return true
	}
	return false
}

const maxFailureBytes = 2048

var (
	failureEscape = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\|$)`)
	// A credential or dump can contain whitespace, quoted values and more
	// fields. Discard the rest rather than guessing where the value ends.
	failurePrivate = regexp.MustCompile(`(?i)\b(?:bearer|basic)\s+|` +
		`\b(?:[\w-]*authorization|cookie|set-cookie|[\w-]*api[_ -]?key|[\w-]*token|password|[\w-]*secret|` +
		`credential(?:[_ -]?id)?|error[_ -]?id|request[_ -]?id|(?:response|request)?[_ -]?(?:body|headers?))\b["' ]*[:=]|` +
		`\b(?:sk-|xai-|gh[pousr]_|github_pat_|eyJ[\w-]+\.)[\w.-]+|https?://|\{`)
)

func failureText(text string) string {
	// Some APIs put a JSON error envelope inside the message string.
	if i := strings.IndexByte(text, '{'); i >= 0 && len(text)-i <= 64<<10 {
		if msg := decodeRequestError(json.RawMessage(text[i:])).message(); msg != "" {
			text = text[:i] + msg
		}
	}
	// Bound work on arbitrary provider dumps as well as the emitted message.
	if len(text) > 4*maxFailureBytes {
		text = text[:4*maxFailureBytes]
	}
	text = failureEscape.ReplaceAllString(text, "")
	text = strings.Join(strings.FieldsFunc(text, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
	}), " ")
	if loc := failurePrivate.FindStringIndex(text); loc != nil {
		text = text[:loc[0]] + "[redacted]"
	}
	if len(text) > maxFailureBytes {
		n := maxFailureBytes - len("…")
		for !utf8.RuneStart(text[n]) {
			n--
		}
		text = text[:n] + "…"
	}
	return cmp.Or(text, "The harness reported an unspecified error.")
}

func (r *messageRecord) failed(claude bool) bool {
	if !claude {
		return r.Message.PiStop == "error"
	}
	switch r.Message.ClaudeStop {
	case "aborted", "cancelled", "canceled":
		return false
	case "error":
		return true
	}
	if len(r.Error) > 0 && string(r.Error) != "null" && string(r.Error) != "false" {
		return !decodeRequestError(r.Error).aborted()
	}
	return r.APIError
}

// One physical message is one cursor, even when a failed request produced
// partial text. Never treat tool_result.is_error as a request failure.
func (r *messageRecord) failure(claude bool) string {
	m := &r.Message
	text := decodeRequestError(m.ErrorMessage).message()
	if text == "" {
		text = extractText(m.Content)
	}
	if claude && text == "" {
		text = decodeRequestError(r.Error).message()
	}
	if status, err := strconv.Atoi(strings.Trim(string(m.ErrorStatus), `"`)); err == nil && status >= 400 && status < 600 && !strings.Contains(text, strconv.Itoa(status)) {
		text = strings.TrimSpace("HTTP " + strconv.Itoa(status) + " " + text)
	}
	return failureText(text)
}

// Codex persists terminal errors as event_msg, not response_item messages.
// stream_error describes an in-progress retry, not a failed turn.
type codexFailure struct {
	Message json.RawMessage `json:"message"`
	Error   json.RawMessage `json:"error"`
}

func codexFailed(kind string) bool {
	return kind == "error" || kind == "turn_failed" || kind == "task_failed"
}

func (f codexFailure) message() string {
	return failureText(cmp.Or(decodeRequestError(f.Message).message(), decodeRequestError(f.Error).message()))
}
