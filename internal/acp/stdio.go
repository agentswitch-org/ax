// Package acp bridges one existing local managed AX Session to a narrow ACP v1 subset.
package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/build"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/state"
)

type backend interface {
	Inspect(context.Context, string, service.InspectOptions) (service.SessionInspection, error)
	ACPReadiness(context.Context, string, string) (service.ACPReadiness, error)
	ReadHistoryPage(context.Context, string, string, int) (peerlink.HistoryPage, error)
	SendACPReady(context.Context, string, string, string, uint64) (uint64, error)
	InterruptACPReady(context.Context, string, string, uint64) (uint64, error)
}

type request struct {
	JSONRPC string
	ID      json.RawMessage
	Method  string
	Params  json.RawMessage
}

type bridge struct {
	svc              backend
	out              *json.Encoder
	id, run, cwd     string
	initialized      bool
	loadSupported    bool
	closed           bool
	cursor           string
	lastConfirmedSeq uint64
	hasConfirmedSeq  bool
	active           *prompt
}

// Serve owns the input pipe. Only the dispatch loop writes responses or acts
// on the Session. EOF and process shutdown do not imply session/cancel.
func Serve(ctx context.Context, svc backend, id string, in io.ReadCloser, out io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer in.Close()
	defer cancel()
	lines := make(chan []byte)
	scanner := bufio.NewScanner(in)
	scanner.Buffer(nil, 1<<20)
	go func() {
		defer close(lines)
		for scanner.Scan() {
			select {
			case lines <- bytes.Clone(scanner.Bytes()):
			case <-ctx.Done():
				return
			}
		}
	}()
	b := bridge{svc: svc, id: id, out: json.NewEncoder(out)}
	var tick <-chan time.Time
	for !b.closed {
		var err error
		select {
		case <-ctx.Done():
			return ctx.Err()
		case line, ok := <-lines:
			if !ok {
				return scanner.Err()
			}
			err = b.dispatch(ctx, line)
		case <-tick:
			tick = nil
			err = b.poll(ctx)
		}
		if err != nil {
			return err
		}
		if b.active == nil {
			tick = nil
		} else if tick == nil {
			tick = time.After(500 * time.Millisecond)
		}
	}
	return nil
}

func (b *bridge) result(id json.RawMessage, result any) error {
	return b.out.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (b *bridge) reject(id json.RawMessage, code int, message string) error {
	return b.out.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": message}})
}

func (b *bridge) fail(id json.RawMessage, message string) error {
	b.closed = true
	b.active = nil
	return b.reject(id, -32000, message+"; inspect and read the Session before reconnecting")
}

func (b *bridge) update(m message) error {
	kind := "agent_message_chunk"
	if m.role == "user" {
		kind = "user_message_chunk"
	}
	return b.out.Encode(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
		"sessionId": b.id, "update": map[string]any{"sessionUpdate": kind, "content": map[string]string{"type": "text", "text": m.text}},
	}})
}

func (b *bridge) dispatch(ctx context.Context, line []byte) error {
	r, hasID, code, msg := decodeRequest(line)
	if code != 0 {
		return b.reject(nil, code, msg)
	}
	if !hasID {
		if r.Method == "session/cancel" && b.active != nil && !b.active.cancelling && !b.active.awaitComplete && validCancelParams(r.Params, b.id) {
			return b.cancel(ctx)
		}
		return nil
	}
	if r.Method == "initialize" {
		if b.initialized || !validInitializeParams(r.Params) {
			return b.reject(r.ID, -32602, "Expected one initialize with supported protocolVersion and no unsupported options")
		}
		b.initialized = true
		b.loadSupported = b.canLoad(ctx)
		return b.result(r.ID, map[string]any{
			"protocolVersion": 1, "agentCapabilities": map[string]bool{"loadSession": b.loadSupported},
			"agentInfo": map[string]string{"name": "ax", "version": build.Display()}, "authMethods": []string{},
		})
	}
	if !b.initialized {
		return b.reject(r.ID, -32002, "Initialize first")
	}
	switch r.Method {
	case "session/new", "session/load":
		if r.Method == "session/load" && !b.loadSupported {
			return b.reject(r.ID, -32601, "session/load is not supported for this Session")
		}
		cwd, errMsg := parseSessionParams(r.Method, r.Params, b.id)
		if errMsg != "" {
			return b.reject(r.ID, -32602, errMsg)
		}
		if b.run != "" {
			return b.reject(r.ID, -32600, "Already connected to the bound Session")
		}
		return b.connect(ctx, r, cwd)
	case "session/prompt":
		if b.run == "" {
			return b.reject(r.ID, -32602, "Expected the connected Session ID")
		}
		text, errMsg := parsePromptParams(r.Params, b.id)
		if errMsg != "" {
			return b.reject(r.ID, -32602, errMsg)
		}
		if b.active != nil {
			return b.reject(r.ID, -32600, "Another prompt is active")
		}
		return b.submit(ctx, r.ID, text)
	default:
		return b.reject(r.ID, -32601, "Method not found")
	}
}

func unknownKey(fields map[string]json.RawMessage, allowed ...string) string {
	for k := range fields {
		if !slices.Contains(allowed, k) {
			return k
		}
	}
	return ""
}

func strictStringField(fields map[string]json.RawMessage, key string) (string, bool) {
	raw, ok := fields[key]
	if !ok {
		return "", false
	}
	s, err := decodeStrictString(raw)
	return s, err == nil
}

func hasNonEmptyMeta(fields map[string]json.RawMessage) bool {
	meta, ok := fields["_meta"]
	return ok && decodeEmptyMeta(meta) != nil
}

func decodeRequest(line []byte) (request, bool, int, string) {
	if !utf8.Valid(line) || !json.Valid(line) {
		return request{}, false, -32700, "Parse error"
	}
	fields, err := decodeStrictObject(line)
	if err != nil || unknownKey(fields, "jsonrpc", "id", "method", "params") != "" {
		return request{}, false, -32600, "Invalid request"
	}
	ver, okV := strictStringField(fields, "jsonrpc")
	method, okM := strictStringField(fields, "method")
	if !okV || ver != "2.0" || !okM || method == "" {
		return request{}, false, -32600, "Invalid request"
	}
	var id json.RawMessage
	hasID := false
	if rawID, ok := fields["id"]; ok {
		trimmed := bytes.TrimSpace(rawID)
		if len(trimmed) == 0 || !strings.ContainsRune(`"-0123456789`, rune(trimmed[0])) {
			return request{}, false, -32600, "Invalid request"
		}
		id, hasID = trimmed, true
	}
	return request{JSONRPC: ver, ID: id, Method: method, Params: fields["params"]}, hasID, 0, ""
}

func validInitializeParams(raw json.RawMessage) bool {
	fields, err := decodeStrictObject(raw)
	if err != nil || unknownKey(fields, "protocolVersion", "clientCapabilities", "clientInfo", "_meta") != "" || hasNonEmptyMeta(fields) {
		return false
	}
	verRaw, ok := fields["protocolVersion"]
	if !ok {
		return false
	}
	if ver, err := decodeStrictInt(verRaw); err != nil || ver < 1 {
		return false
	}
	for _, opt := range []string{"clientCapabilities", "clientInfo"} {
		if v, ok := fields[opt]; ok && !isJSONNull(v) {
			if _, err := decodeStrictObject(v); err != nil {
				return false
			}
		}
	}
	return true
}

func parseSessionParams(method string, raw json.RawMessage, boundID string) (string, string) {
	fields, err := decodeStrictObject(raw)
	if err != nil {
		return "", "Expected a valid JSON object for session parameters"
	}
	if k := unknownKey(fields, "cwd", "mcpServers", "_meta", "sessionId"); k != "" {
		return "", "Unsupported session setup option: " + k
	}
	if _, hasSID := fields["sessionId"]; hasSID && method != "session/load" {
		return "", "sessionId is only accepted for session/load"
	}
	if hasNonEmptyMeta(fields) {
		return "", "Session _meta overrides are not supported"
	}
	if mcp, ok := fields["mcpServers"]; ok {
		if elems, err := decodeRawArray(mcp); err != nil || len(elems) != 0 {
			return "", "Forwarded MCP servers are not supported; mcpServers must be empty"
		}
	}
	if method == "session/load" {
		if sid, ok := strictStringField(fields, "sessionId"); !ok || sid != boundID {
			return "", "Expected the bound Session ID for session/load"
		}
	}
	cwd, ok := strictStringField(fields, "cwd")
	if !ok || !filepath.IsAbs(cwd) {
		return "", "Expected absolute cwd matching the active Session project directory"
	}
	return cwd, ""
}

func parsePromptParams(raw json.RawMessage, boundID string) (string, string) {
	fields, err := decodeStrictObject(raw)
	if err != nil {
		return "", "Expected a valid JSON object for session/prompt params"
	}
	if k := unknownKey(fields, "sessionId", "prompt", "_meta"); k != "" {
		return "", "Unsupported prompt option: " + k
	}
	if hasNonEmptyMeta(fields) {
		return "", "Prompt _meta overrides are not supported"
	}
	if sid, ok := strictStringField(fields, "sessionId"); !ok || sid != boundID {
		return "", "Expected the connected Session ID"
	}
	promptRaw, ok := fields["prompt"]
	if !ok {
		return "", "Expected a single plain-text prompt block"
	}
	blocks, err := decodeRawArray(promptRaw)
	if err != nil {
		return "", "Expected prompt to be an array of content blocks"
	}
	if len(blocks) == 0 {
		return "", "Empty prompt"
	}
	if len(blocks) != 1 {
		return "", "Only a single plain-text prompt block is supported"
	}
	block, err := decodeStrictObject(blocks[0])
	if err != nil {
		return "", "Expected a plain-text prompt content block"
	}
	if k := unknownKey(block, "type", "text", "_meta"); k != "" {
		return "", "Unsupported prompt block field: " + k
	}
	if hasNonEmptyMeta(block) {
		return "", "Prompt block _meta overrides are not supported"
	}
	kind, okType := strictStringField(block, "type")
	rawText, okText := strictStringField(block, "text")
	if !okType || kind != "text" || !okText {
		return "", "Only plain text prompts are supported"
	}
	return normalizePromptText(rawText)
}

func validCancelParams(raw json.RawMessage, boundID string) bool {
	fields, err := decodeStrictObject(raw)
	if err != nil || unknownKey(fields, "sessionId", "_meta") != "" || hasNonEmptyMeta(fields) {
		return false
	}
	sid, ok := strictStringField(fields, "sessionId")
	return ok && sid == boundID
}

// normalizePromptText validates single-line plain text and trims leading and
// trailing whitespace to match trace storage so echoes cannot falsely conflict.
func normalizePromptText(raw string) (string, string) {
	if !utf8.ValidString(raw) {
		return "", "Invalid UTF-8 prompt"
	}
	if len(raw) > service.MaxDraftBytes {
		return "", "Prompt exceeds size limit"
	}
	for _, r := range raw {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return "", "Multiline and control characters are not supported"
		}
		if unicode.Is(unicode.Cf, r) {
			return "", "Unsupported control or format characters in prompt"
		}
	}
	text := strings.TrimSpace(raw)
	if text == "" {
		return "", "Empty prompt"
	}
	if text[0] == '/' || text[0] == '!' {
		return "", "Slash and shell commands are not supported over ACP"
	}
	if text[len(text)-1] == '\\' {
		return "", "Trailing backslash line continuation is not supported"
	}
	return text, ""
}

func decodeStrictObject(raw json.RawMessage) (map[string]json.RawMessage, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, errors.New("empty JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, errors.New("expected JSON object")
	}
	fields := make(map[string]json.RawMessage)
	for dec.More() {
		kTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := kTok.(string)
		if !ok {
			return nil, errors.New("expected string key")
		}
		if _, dup := fields[key]; dup {
			return nil, errors.New("duplicate JSON key")
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, err
		}
		fields[key] = val
	}
	tok, err = dec.Token()
	if err != nil || tok != json.Delim('}') {
		return nil, errors.New("expected end of JSON object")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing JSON data")
	}
	return fields, nil
}

func decodeRawArray(raw json.RawMessage) ([]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('[') {
		return nil, errors.New("expected JSON array")
	}
	var out []json.RawMessage
	for dec.More() {
		var elem json.RawMessage
		if err := dec.Decode(&elem); err != nil {
			return nil, err
		}
		out = append(out, elem)
	}
	tok, err = dec.Token()
	if err != nil || tok != json.Delim(']') {
		return nil, errors.New("expected end of JSON array")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing JSON data")
	}
	return out, nil
}

func decodeStrictString(raw json.RawMessage) (string, error) {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || b[0] != '"' {
		return "", errors.New("expected JSON string")
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return "", err
	}
	return s, nil
}

func decodeStrictInt(raw json.RawMessage) (int, error) {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 {
		return 0, errors.New("expected integer")
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return 0, err
	}
	num, ok := tok.(json.Number)
	if !ok {
		return 0, errors.New("expected integer")
	}
	if _, err := dec.Token(); err != io.EOF {
		return 0, errors.New("trailing data")
	}
	return strconv.Atoi(string(num))
}

func decodeEmptyMeta(raw json.RawMessage) error {
	if isJSONNull(raw) {
		return nil
	}
	m, err := decodeStrictObject(raw)
	if err != nil || len(m) != 0 {
		return errors.New("non-empty _meta")
	}
	return nil
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func canonicalExistingDir(raw string) (string, os.FileInfo, bool) {
	if raw == "" || !filepath.IsAbs(raw) {
		return "", nil, false
	}
	resolved, err := filepath.EvalSymlinks(raw)
	if err != nil {
		return "", nil, false
	}
	abs, err := filepath.Abs(resolved)
	if err != nil {
		return "", nil, false
	}
	st, err := os.Stat(abs)
	if err != nil || !st.IsDir() {
		return "", nil, false
	}
	return abs, st, true
}

func sameCanonicalDir(raw, want string) bool {
	if want == "" {
		return false
	}
	a, aSt, aOK := canonicalExistingDir(raw)
	b, bSt, bOK := canonicalExistingDir(want)
	return aOK && bOK && a == b && os.SameFile(aSt, bSt)
}

func (b *bridge) inspect(ctx context.Context) (service.SessionInspection, bool) {
	v, err := b.svc.Inspect(ctx, b.id, service.InspectOptions{HistoryPages: true})
	return v, err == nil && v.ID == b.id && v.Host == "" && v.Managed && !v.ObservedOnly &&
		v.State == state.Live && v.RunID != "" && v.Capabilities.Send && v.Capabilities.Turns && v.Capabilities.HistoryPages
}

func (b *bridge) canLoad(ctx context.Context) bool {
	v, ok := b.inspect(ctx)
	if !ok {
		return false
	}
	ready, err := b.svc.ACPReadiness(ctx, b.id, v.RunID)
	if err != nil || ready.RunID != v.RunID || !ready.HistoryReady {
		return false
	}
	if _, _, dirOK := canonicalExistingDir(ready.Dir); !dirOK {
		return false
	}
	if _, err := b.history(ctx, "0"); err != nil {
		return false
	}
	again, err := b.svc.ACPReadiness(ctx, b.id, v.RunID)
	return err == nil && again.RunID == v.RunID && again.HistoryReady && sameCanonicalDir(again.Dir, ready.Dir)
}

func (b *bridge) connect(ctx context.Context, r request, cwd string) error {
	reqDir, reqSt, reqOK := canonicalExistingDir(cwd)
	if !reqOK {
		return b.reject(r.ID, -32602, "Expected existing absolute cwd matching the active Session project directory")
	}
	v, ok := b.inspect(ctx)
	if !ok {
		return b.fail(r.ID, "Expected a live local managed Session")
	}
	ready, err := b.svc.ACPReadiness(ctx, b.id, v.RunID)
	if err != nil || ready.RunID != v.RunID {
		return b.fail(r.ID, "Expected a live local managed Session")
	}
	sessDir, sessSt, sessOK := canonicalExistingDir(ready.Dir)
	if !sessOK {
		return b.fail(r.ID, "Session active project directory could not be verified")
	}
	if reqDir != sessDir || !os.SameFile(reqSt, sessSt) {
		return b.reject(r.ID, -32602, "Client cwd does not match the active Session project directory")
	}
	if r.Method == "session/new" {
		b.run = v.RunID
		b.cwd = sessDir
		return b.result(r.ID, map[string]string{"sessionId": b.id})
	}
	if !ready.HistoryReady {
		return b.fail(r.ID, "Session history replay unavailable")
	}
	// Validate the entire replay and recheck the owner before disclosing any
	// text. A reset midway through a load is not a partial success.
	h, err := b.history(ctx, "0")
	if err != nil {
		return b.fail(r.ID, err.Error())
	}
	again, err := b.svc.ACPReadiness(ctx, b.id, v.RunID)
	if err != nil || again.RunID != v.RunID || !again.HistoryReady || !sameCanonicalDir(again.Dir, sessDir) {
		return b.fail(r.ID, "Session changed during load")
	}
	b.run = v.RunID
	b.cwd = sessDir
	for _, m := range h.messages {
		if m.role == "user" || m.role == "assistant" {
			if err := b.update(m); err != nil {
				return err
			}
		}
	}
	b.cursor = h.cursor
	return b.result(r.ID, struct{}{})
}
