package session

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type StatusStep struct {
	Title  string `json:"title"`
	Status string `json:"status,omitempty"`
}

type LiveStatus struct {
	Phase     string       `json:"phase,omitempty"`
	Summary   string       `json:"summary,omitempty"`
	Tool      string       `json:"tool,omitempty"`
	Detail    string       `json:"detail,omitempty"`
	Thinking  string       `json:"thinking,omitempty"`
	Active    []TraceItem  `json:"active,omitempty"`
	StartedAt time.Time    `json:"started_at,omitzero"`
	Steps     []StatusStep `json:"steps,omitempty"`
	Queued    []string     `json:"queued,omitempty"`
	Source    string       `json:"source,omitempty"`
}

func (ls LiveStatus) Empty() bool {
	return ls.Phase == "" && ls.Summary == "" && ls.Tool == "" && ls.Thinking == "" && len(ls.Active) == 0 && len(ls.Steps) == 0 && len(ls.Queued) == 0
}

const liveStatusTailBytes = 256 * 1024

func ReadLiveStatus(format, id, filePath, database string) LiveStatus {
	if format == "opencode" && database != "" {
		return readOpenCodeLiveStatus(database, id)
	}
	if filePath == "" {
		return LiveStatus{}
	}
	lines := readTailJSONLines(filePath, liveStatusTailBytes)
	if len(lines) == 0 {
		return LiveStatus{}
	}
	switch format {
	case "antigravity", "agy":
		return parseAntigravityLiveStatus(lines)
	case "claude":
		return parseBlockLiveStatus(lines, true)
	case "pi":
		return parseBlockLiveStatus(lines, false)
	case "omp":
		return parseOMPLiveStatus(lines)
	case "codex":
		return parseCodexLiveStatus(lines)
	case "grok":
		return parseGrokLiveStatus(lines, id)
	default:
		return LiveStatus{}
	}
}

func readTailJSONLines(path string, maxBytes int64) [][]byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return nil
	}
	var start int64
	if info.Size() > maxBytes {
		start = info.Size() - maxBytes
		if _, err := f.Seek(start, io.SeekStart); err != nil {
			return nil
		}
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1024))
	if err != nil || len(raw) == 0 {
		return nil
	}
	if start > 0 {
		nl := bytes.IndexByte(raw, '\n')
		if nl < 0 {
			return nil
		}
		raw = raw[nl+1:]
	}
	var out [][]byte
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		if ln := bytes.TrimSpace(sc.Bytes()); len(ln) > 0 && ln[0] == '{' {
			out = append(out, bytes.Clone(ln))
		}
	}
	return out
}

func clipStatusText(s string, maxLen int) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if maxLen <= 0 || len(s) <= maxLen {
		return s
	}
	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}
	return strings.TrimSpace(string(r[:maxLen-1])) + "…"
}

func firstHeadingOrLine(raw string, maxLen int) string {
	for _, ln := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		if t := strings.Trim(strings.TrimSpace(ln), "*#_` "); t != "" {
			return clipStatusText(t, maxLen)
		}
	}
	return ""
}

func jsonStringArg(args map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := args[k].(string); ok {
			if s = unquoteJSONString(s); s != "" {
				return s
			}
		}
	}
	return ""
}

func toolSummaryWithArg(prefix, val, fallback string, limit int) string {
	if val != "" {
		return prefix + clipStatusText(val, limit)
	}
	return fallback
}

func summarizeToolCall(name string, args map[string]any, rawInput string) string {
	low := strings.ToLower(strings.TrimSpace(name))
	if summary := jsonStringArg(args, "toolSummary", "description"); summary != "" {
		return clipStatusText(summary, 92)
	}
	pathVal := jsonStringArg(args, "file_path", "path", "Path", "target_file", "TargetFile", "DirectoryPath", "SearchPath")
	base := ""
	if pathVal != "" {
		if base = filepath.Base(pathVal); base == "." || base == "/" || base == "" {
			base = pathVal
		}
	}
	cmdVal := jsonStringArg(args, "command", "CommandLine", "cmd")
	if cmdVal == "" && rawInput != "" {
		cmdVal = extractInlineCmd(rawInput)
	}
	switch low {
	case "bash", "run_command", "exec", "exec_command", "shell", "shell_command":
		return toolSummaryWithArg("Running: ", cmdVal, "Running command", 80)
	case "read", "read_file", "view_file", "view_file_outline":
		return toolSummaryWithArg("Reading ", base, "Reading file", 72)
	case "edit", "multiedit", "edit_file", "replace_file_content", "multi_replace_file_content":
		return toolSummaryWithArg("Editing ", base, "Editing file", 72)
	case "write", "write_file", "write_to_file":
		return toolSummaryWithArg("Writing ", base, "Writing file", 72)
	case "apply_patch":
		return "Applying patch"
	case "grep", "grep_search", "ripgrep":
		return toolSummaryWithArg("Searching: ", jsonStringArg(args, "pattern", "Query", "query"), "Searching files", 72)
	case "glob", "find_by_name", "list_dir":
		if q := jsonStringArg(args, "pattern", "Pattern"); q != "" {
			return "Finding " + clipStatusText(q, 72)
		}
		return toolSummaryWithArg("Exploring ", base, "Exploring files", 72)
	case "search_web", "websearch", "web_search":
		return toolSummaryWithArg("Searching web: ", jsonStringArg(args, "query", "q"), "Searching web", 72)
	case "webfetch", "read_url_content":
		return "Fetching URL"
	case "agent", "task", "invoke_subagent":
		return toolSummaryWithArg("Subagent: ", jsonStringArg(args, "Role", "subagent_type", "prompt"), "Running subagent", 72)
	case "update_steps", "todowrite", "update_plan":
		return "Updating plan"
	case "schedule":
		return "Waiting on timer"
	default:
		if base != "" {
			return clipStatusText(name+" "+base, 88)
		}
		return toolSummaryWithArg("Using ", name, "Working…", 72)
	}
}

func extractInlineCmd(raw string) string {
	for _, marker := range []string{`cmd:"`, `command":"`, `cmd":"`} {
		idx := strings.Index(raw, marker)
		if idx < 0 {
			continue
		}
		rest := raw[idx+len(marker):]
		var buf strings.Builder
		escaped := false
		for i := 0; i < len(rest) && buf.Len() < 120; i++ {
			ch := rest[i]
			if escaped {
				buf.WriteByte(ch)
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				break
			} else {
				buf.WriteByte(ch)
			}
		}
		if s := strings.TrimSpace(buf.String()); s != "" {
			return s
		}
	}
	return ""
}

func appendStepCapped(steps []StatusStep, step StatusStep, capN int) []StatusStep {
	if step.Title == "" {
		return steps
	}
	steps = append(steps, step)
	if len(steps) > capN {
		steps = steps[len(steps)-capN:]
	}
	return steps
}

func parseAgyChecklist(raw any) []StatusStep {
	arr, ok := raw.([]any)
	if !ok {
		if s, ok := raw.(string); ok {
			_ = json.Unmarshal([]byte(s), &arr)
		}
	}
	var out []StatusStep
	for _, it := range arr {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		title := jsonStringArg(m, "title", "content", "step")
		if title == "" {
			continue
		}
		st := "pending"
		switch strings.ToLower(jsonStringArg(m, "status")) {
		case "done", "completed":
			st = "done"
		case "in_progress", "running", "working":
			st = "in_progress"
		case "failed", "error":
			st = "failed"
		}
		out = append(out, StatusStep{Title: clipStatusText(title, 84), Status: st})
		if len(out) >= 8 {
			break
		}
	}
	return out
}

type liveStatusOpts struct {
	checklist             []StatusStep
	recentSteps           []StatusStep // optional override (e.g. Antigravity batch steps)
	pending               *TraceItem   // optional override
	usePending            bool
	turnStart             time.Time
	defaultPhase          string
	defaultSummary        string
	errAsFailed           bool
	fallbackRecent        bool
	overwriteEmptyThought bool
}

func buildLiveStatus(items []TraceItem, opts liveStatusOpts) LiveStatus {
	var pending *TraceItem
	var recentSteps []StatusStep
	lastThought, lastThoughtFull := "", ""
	for i := range items {
		it := &items[i]
		if it.Kind == "thought" {
			if opts.overwriteEmptyThought || it.Summary != "" {
				lastThought = it.Summary
			}
			lastThoughtFull = it.Text
			continue
		}
		if opts.usePending {
			continue
		}
		st := "done"
		if it.Status == "running" {
			st = "in_progress"
			pending = it
		} else if opts.errAsFailed && it.Status == "error" {
			st = "failed"
		}
		recentSteps = appendStepCapped(recentSteps, StatusStep{Title: it.Summary, Status: st}, 6)
	}
	if opts.usePending {
		pending = opts.pending
		recentSteps = opts.recentSteps
	}
	steps := recentSteps
	if len(opts.checklist) > 0 {
		steps = opts.checklist
	}
	ls := LiveStatus{
		Thinking:  clipTraceBody(lastThoughtFull, maxLiveThinkingBytes),
		Active:    capTraceItems(items, maxLiveActiveItems),
		StartedAt: opts.turnStart,
		Steps:     steps,
		Source:    "transcript",
	}
	if pending != nil {
		ls.Phase, ls.Tool, ls.Summary = "working", pending.Name, pending.Summary
		return ls
	}
	if lastThought != "" {
		ls.Phase, ls.Summary = "thinking", lastThought
		return ls
	}
	if opts.fallbackRecent && len(recentSteps) > 0 {
		ls.Phase, ls.Summary = "thinking", recentSteps[len(recentSteps)-1].Title
		return ls
	}
	ls.Phase = cmp.Or(opts.defaultPhase, "thinking")
	ls.Summary = cmp.Or(opts.defaultSummary, "Thinking…")
	return ls
}

type contentBlock struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	ToolUseID string          `json:"tool_use_id"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	Input     map[string]any  `json:"input"`
	Arguments map[string]any  `json:"arguments"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

func decodeBlocks(raw json.RawMessage) ([]contentBlock, string) {
	blocks, plain, _ := decodeBlocksStrict(raw)
	return blocks, plain
}

func decodeTail[T any](lines [][]byte, handle func(T, *[]T)) []T {
	var recs []T
	for _, ln := range lines {
		var r T
		if json.Unmarshal(ln, &r) == nil {
			handle(r, &recs)
		}
	}
	return recs
}

func isClaudeUserPrompt(r messageRecord) bool {
	if r.Type != "user" && r.Message.Role != "user" {
		return false
	}
	blocks, plain := decodeBlocks(r.Message.Content)
	if plain != "" {
		return true
	}
	for _, b := range blocks {
		if b.Type != "tool_result" {
			return true
		}
	}
	return false
}

func parseAntigravityLiveStatus(lines [][]byte) LiveStatus {
	lastUserIdx := -1
	recs := decodeTail(lines, func(r agyTraceRec, out *[]agyTraceRec) {
		if r.failed() {
			*out, lastUserIdx = (*out)[:0], -1
			return
		}
		if r.Type == "USER_INPUT" {
			lastUserIdx = len(*out)
		}
		*out = append(*out, r)
	})
	if len(recs) == 0 {
		return LiveStatus{}
	}
	var checklist []StatusStep
	for _, r := range recs {
		if r.Type == "PLANNER_RESPONSE" {
			for _, tc := range r.ToolCalls {
				if tc.Name == "update_steps" {
					if parsed := parseAgyChecklist(tc.Args["steps"]); len(parsed) > 0 {
						checklist = parsed
					}
				}
			}
		}
	}
	slice := recs[max(0, lastUserIdx):]
	p := newAgyTraceParser(nil, 0)
	p.live, p.bodyLimit = true, maxLiveThinkingBytes
	for _, r := range slice {
		p.add(r)
	}
	if p.completedReply {
		return LiveStatus{}
	}
	var pending *TraceItem
	recentSteps := p.liveSteps
	for i := range p.batch {
		if !p.batch[i].done && p.batch[i].hasItem && !p.batch[i].isPlan {
			if it := p.ts.itemPtr(p.ts.refs[p.batch[i].callID]); it != nil {
				pending = it
				recentSteps = appendStepCapped(recentSteps, StatusStep{Title: it.Summary, Status: "in_progress"}, 6)
			}
		}
	}
	if pending == nil && p.lastThinking == "" && len(p.batch) == 0 && !(len(slice) == 1 && slice[0].Type == "USER_INPUT") {
		return LiveStatus{}
	}
	for i := range p.ts.pending {
		p.ts.pending[i].ID = ""
	}
	return buildLiveStatus(p.ts.pending, liveStatusOpts{
		checklist:             checklist,
		recentSteps:           recentSteps,
		pending:               pending,
		usePending:            true,
		turnStart:             parseTime(slice[0].CreatedAt),
		fallbackRecent:        true,
		overwriteEmptyThought: true,
	})
}

func parseBlockLiveStatus(lines [][]byte, claude bool) LiveStatus {
	lastUserIdx := -1
	recs := decodeTail(lines, func(r messageRecord, out *[]messageRecord) {
		if claude {
			if r.Type == "assistant" && r.failed(true) {
				*out, lastUserIdx = (*out)[:0], -1
				return
			}
			if r.Type != "user" && r.Type != "assistant" {
				return
			}
			if isClaudeUserPrompt(r) {
				lastUserIdx = len(*out)
			}
		} else {
			if r.Type != "message" {
				return
			}
			if r.Message.Role == "assistant" && (r.failed(false) || r.Message.PiStop == "aborted") {
				*out, lastUserIdx = (*out)[:0], -1
				return
			}
			if r.Message.Role == "user" {
				lastUserIdx = len(*out)
			}
		}
		*out = append(*out, r)
	})
	if len(recs) == 0 {
		return LiveStatus{}
	}
	var checklist []StatusStep
	if claude {
		for _, r := range recs {
			if r.Type != "assistant" {
				continue
			}
			blocks, _ := decodeBlocks(r.Message.Content)
			for _, b := range blocks {
				if b.Type == "tool_use" && strings.EqualFold(b.Name, "TodoWrite") {
					if parsed := parseAgyChecklist(b.Input["todos"]); len(parsed) > 0 {
						checklist = parsed
					}
				}
			}
		}
	}
	slice := recs[max(0, lastUserIdx):]
	p := newMessageBlockTraceParser(claude, nil)
	p.live, p.bodyLimit = true, maxLiveThinkingBytes
	for _, r := range slice {
		_ = p.add(r, decodeBlocksTolerant)
	}
	hasRunning := false
	for i := range p.ts.pending {
		if p.ts.pending[i].Kind != "thought" && p.ts.pending[i].Status == "running" {
			hasRunning = true
			break
		}
	}
	if !hasRunning && p.endedWithText {
		return LiveStatus{}
	}
	return buildLiveStatus(p.ts.pending, liveStatusOpts{
		checklist:      checklist,
		turnStart:      parseTime(slice[0].Timestamp),
		fallbackRecent: true,
	})
}

func parseCodexLiveStatus(lines [][]byte) LiveStatus {
	startIdx := 0
	recs := decodeTail(lines, func(r codexTraceRec, out *[]codexTraceRec) {
		if (r.Type == "event_msg" && r.Payload.Type == "task_started") ||
			(r.Type == "response_item" && r.Payload.Type == "message" && r.Payload.Role == "user") {
			startIdx = len(*out)
		}
		*out = append(*out, r)
	})
	if len(recs) == 0 {
		return LiveStatus{}
	}
	slice := recs[startIdx:]
	p := newCodexTraceParser(nil, "", "")
	p.live, p.bodyLimit = true, maxLiveThinkingBytes
	for _, r := range slice {
		p.add(r)
	}
	if p.completed {
		return LiveStatus{}
	}
	return buildLiveStatus(p.ts.pending, liveStatusOpts{
		checklist:      p.checklist,
		turnStart:      parseTime(slice[0].Timestamp),
		fallbackRecent: true,
	})
}

func parseGrokLiveStatus(lines [][]byte, id string) LiveStatus {
	startIdx := 0
	recs := decodeTail(lines, func(r grokTraceUpdate, out *[]grokTraceUpdate) {
		if r.Params.SessionID != "" && id != "" && r.Params.SessionID != id {
			return
		}
		if r.Method == "_x.ai/session/update" && r.Params.Update.SessionUpdate == "turn_completed" {
			startIdx = len(*out) + 1
		}
		*out = append(*out, r)
	})
	if startIdx >= len(recs) {
		return LiveStatus{}
	}
	p := newGrokTraceParser("", id, nil)
	p.live, p.bodyLimit = true, maxLiveThinkingBytes
	for _, r := range recs[startIdx:] {
		p.add(r)
	}
	p.flushBufAt(p.turnStart)
	if len(p.ts.pending) == 0 {
		return LiveStatus{}
	}
	return buildLiveStatus(p.ts.pending, liveStatusOpts{
		turnStart:             p.turnStart,
		errAsFailed:           true,
		overwriteEmptyThought: true,
	})
}

func readOpenCodeLiveStatus(database, id string) LiveStatus {
	if database == "" || id == "" {
		return LiveStatus{}
	}
	db, err := openDatabase(database)
	if err != nil {
		return LiveStatus{}
	}
	defer db.Close()
	var msgID string
	var created int64
	var data []byte
	v2 := false
	row := db.QueryRow(`SELECT m.id, m.time_created, m.data FROM message m WHERE m.session_id=? AND json_extract(m.data,'$.role')='assistant' ORDER BY m.rowid DESC LIMIT 1`, id)
	if err := row.Scan(&msgID, &created, &data); err != nil {
		var role string
		row = db.QueryRow(`SELECT m.id, m.time_created, m.data, m.type FROM session_message m WHERE m.session_id=? AND m.type IN ('assistant','idle') ORDER BY m.seq DESC LIMIT 1`, id)
		if err := row.Scan(&msgID, &created, &data, &role); err != nil || role == "idle" {
			return LiveStatus{}
		}
		v2 = true
	}
	var m openCodeMessage
	if json.Unmarshal(data, &m) != nil || m.Time.Completed != 0 || m.Finish != "" || m.Error != nil {
		return LiveStatus{}
	}
	var started time.Time
	if created > 0 {
		started = time.UnixMilli(created).UTC()
	}
	var activeItems []TraceItem
	pQuery := `SELECT p.data FROM part p WHERE p.session_id=? AND p.message_id=? ORDER BY p.time_created, p.id`
	if v2 {
		pQuery = `SELECT p.type, p.data FROM session_part p WHERE p.session_id=? AND p.message_id=? ORDER BY p.ordinal`
	}
	if pRows, err := db.Query(pQuery, id, msgID); err == nil {
		defer pRows.Close()
		for pRows.Next() {
			if _, _, _, p, err := scanOpenCodePart(pRows, v2, false); err == nil && !p.Synthetic {
				if it, ok := openCodePartToTrace(p, started); ok {
					activeItems = append(activeItems, it)
				}
			}
		}
	}
	return buildLiveStatus(activeItems, liveStatusOpts{
		turnStart:             started,
		defaultPhase:          "working",
		defaultSummary:        "Working…",
		errAsFailed:           true,
		overwriteEmptyThought: true,
	})
}
