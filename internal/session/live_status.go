package session

import (
	"bufio"
	"bytes"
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
	StartedAt time.Time    `json:"started_at,omitzero"`
	Steps     []StatusStep `json:"steps,omitempty"`
	Queued    []string     `json:"queued,omitempty"`
	Source    string       `json:"source,omitempty"`
}

func (ls LiveStatus) Empty() bool {
	return ls.Phase == "" && ls.Summary == "" && ls.Tool == "" && len(ls.Steps) == 0 && len(ls.Queued) == 0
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
		return parseClaudeLiveStatus(lines)
	case "pi":
		return parsePiLiveStatus(lines)
	case "codex":
		return parseCodexLiveStatus(lines)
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
		if nl := bytes.IndexByte(raw, '\n'); nl >= 0 {
			raw = raw[nl+1:]
		} else {
			return nil
		}
	}
	var out [][]byte
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		ln := bytes.TrimSpace(sc.Bytes())
		if len(ln) > 0 && ln[0] == '{' {
			cp := make([]byte, len(ln))
			copy(cp, ln)
			out = append(out, cp)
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
		t := strings.TrimSpace(ln)
		if t == "" {
			continue
		}
		t = strings.Trim(t, "*#_` ")
		if t != "" {
			return clipStatusText(t, maxLen)
		}
	}
	return ""
}

func jsonStringArg(args map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := args[k]; ok {
			if s, ok := v.(string); ok {
				s = strings.TrimSpace(s)
				if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
					var unq string
					if json.Unmarshal([]byte(s), &unq) == nil {
						s = strings.TrimSpace(unq)
					}
				}
				if s != "" {
					return s
				}
			}
		}
	}
	return ""
}

func summarizeToolCall(name string, args map[string]any, rawInput string) string {
	low := strings.ToLower(strings.TrimSpace(name))
	if summary := jsonStringArg(args, "toolSummary", "description"); summary != "" {
		return clipStatusText(summary, 92)
	}
	pathVal := jsonStringArg(args, "file_path", "path", "Path", "target_file", "TargetFile", "DirectoryPath", "SearchPath")
	base := ""
	if pathVal != "" {
		base = filepath.Base(pathVal)
		if base == "." || base == "/" || base == "" {
			base = pathVal
		}
	}
	cmdVal := jsonStringArg(args, "command", "CommandLine", "cmd")
	if cmdVal == "" && rawInput != "" {
		cmdVal = extractInlineCmd(rawInput)
	}
	switch {
	case low == "bash" || low == "run_command" || low == "exec" || low == "exec_command" || low == "shell" || low == "shell_command":
		if cmdVal != "" {
			return "Running: " + clipStatusText(cmdVal, 80)
		}
		return "Running command"
	case low == "read" || low == "read_file" || low == "view_file" || low == "view_file_outline":
		if base != "" {
			return "Reading " + clipStatusText(base, 72)
		}
		return "Reading file"
	case low == "edit" || low == "multiedit" || low == "edit_file" || low == "replace_file_content" || low == "multi_replace_file_content":
		if base != "" {
			return "Editing " + clipStatusText(base, 72)
		}
		return "Editing file"
	case low == "write" || low == "write_file" || low == "write_to_file":
		if base != "" {
			return "Writing " + clipStatusText(base, 72)
		}
		return "Writing file"
	case low == "apply_patch":
		return "Applying patch"
	case low == "grep" || low == "grep_search" || low == "ripgrep":
		if q := jsonStringArg(args, "pattern", "Query", "query"); q != "" {
			return "Searching: " + clipStatusText(q, 72)
		}
		return "Searching files"
	case low == "glob" || low == "find_by_name" || low == "list_dir":
		if q := jsonStringArg(args, "pattern", "Pattern"); q != "" {
			return "Finding " + clipStatusText(q, 72)
		}
		if base != "" {
			return "Exploring " + clipStatusText(base, 72)
		}
		return "Exploring files"
	case low == "search_web" || low == "websearch" || low == "web_search":
		if q := jsonStringArg(args, "query", "q"); q != "" {
			return "Searching web: " + clipStatusText(q, 72)
		}
		return "Searching web"
	case low == "webfetch" || low == "read_url_content":
		return "Fetching URL"
	case low == "agent" || low == "task" || low == "invoke_subagent":
		if r := jsonStringArg(args, "Role", "subagent_type", "prompt"); r != "" {
			return "Subagent: " + clipStatusText(r, 72)
		}
		return "Running subagent"
	case low == "update_steps" || low == "todowrite" || low == "update_plan":
		return "Updating plan"
	case low == "schedule":
		return "Waiting on timer"
	default:
		if base != "" {
			return clipStatusText(name+" "+base, 88)
		}
		if name != "" {
			return "Using " + clipStatusText(name, 72)
		}
		return "Working…"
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
		for i := 0; i < len(rest); i++ {
			ch := rest[i]
			if escaped {
				buf.WriteByte(ch)
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				break
			}
			buf.WriteByte(ch)
			if buf.Len() >= 120 {
				break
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

type agyStatusRec struct {
	Source    string `json:"source"`
	Type      string `json:"type"`
	Status    string `json:"status"`
	CreatedAt string `json:"created_at"`
	Content   string `json:"content"`
	Thinking  string `json:"thinking"`
	ToolCalls []struct {
		Name string         `json:"name"`
		Args map[string]any `json:"args"`
	} `json:"tool_calls"`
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
		st := strings.ToLower(jsonStringArg(m, "status"))
		switch st {
		case "done", "completed":
			st = "done"
		case "in_progress", "running", "working":
			st = "in_progress"
		case "failed", "error":
			st = "failed"
		default:
			st = "pending"
		}
		out = append(out, StatusStep{Title: clipStatusText(title, 84), Status: st})
		if len(out) >= 8 {
			break
		}
	}
	return out
}

func parseAntigravityLiveStatus(lines [][]byte) LiveStatus {
	var recs []agyStatusRec
	lastUserIdx := -1
	for _, ln := range lines {
		var r agyStatusRec
		if json.Unmarshal(ln, &r) != nil {
			continue
		}
		if r.Type == "USER_INPUT" {
			lastUserIdx = len(recs)
		}
		recs = append(recs, r)
	}
	if len(recs) == 0 {
		return LiveStatus{}
	}
	startIdx := 0
	if lastUserIdx >= 0 {
		startIdx = lastUserIdx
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

	slice := recs[startIdx:]
	var turnStart time.Time
	if len(slice) > 0 {
		turnStart = parseTime(slice[0].CreatedAt)
	}
	type callInfo struct {
		name    string
		summary string
		done    bool
		hidden  bool
	}
	var activeBatch []callInfo
	var recentSteps []StatusStep
	var lastThinking string
	lastCompletedReply := false

	for _, r := range slice {
		switch r.Type {
		case "USER_INPUT":
			lastCompletedReply = false
			activeBatch = nil
		case "PLANNER_RESPONSE":
			if r.Thinking != "" {
				lastThinking = firstHeadingOrLine(r.Thinking, 96)
			}
			if len(r.ToolCalls) > 0 {
				lastCompletedReply = false
				activeBatch = nil
				for _, tc := range r.ToolCalls {
					hidden := tc.Name == "update_steps"
					sum := summarizeToolCall(tc.Name, tc.Args, "")
					activeBatch = append(activeBatch, callInfo{name: tc.Name, summary: sum, hidden: hidden})
				}
			} else if strings.TrimSpace(r.Content) != "" && strings.EqualFold(r.Status, "DONE") {
				lastCompletedReply = true
				activeBatch = nil
			}
		case "GENERIC":
			for i := range activeBatch {
				if !activeBatch[i].done {
					activeBatch[i].done = true
					if !activeBatch[i].hidden {
						recentSteps = appendStepCapped(recentSteps, StatusStep{Title: activeBatch[i].summary, Status: "done"}, 6)
					}
					break
				}
			}
		}
	}

	if lastCompletedReply {
		return LiveStatus{}
	}

	var pending *callInfo
	for i := range activeBatch {
		if !activeBatch[i].done && !activeBatch[i].hidden {
			pending = &activeBatch[i]
			recentSteps = appendStepCapped(recentSteps, StatusStep{Title: activeBatch[i].summary, Status: "in_progress"}, 6)
		}
	}
	steps := recentSteps
	if len(checklist) > 0 {
		steps = checklist
	}
	if pending != nil {
		return LiveStatus{
			Phase:     "working",
			Tool:      pending.name,
			Summary:   pending.summary,
			StartedAt: turnStart,
			Steps:     steps,
			Source:    "transcript",
		}
	}
	if lastThinking != "" || len(activeBatch) > 0 || (len(slice) == 1 && slice[0].Type == "USER_INPUT") {
		sum := lastThinking
		if sum == "" {
			if len(recentSteps) > 0 {
				sum = recentSteps[len(recentSteps)-1].Title
			} else {
				sum = "Thinking…"
			}
		}
		return LiveStatus{
			Phase:     "thinking",
			Summary:   sum,
			StartedAt: turnStart,
			Steps:     steps,
			Source:    "transcript",
		}
	}
	return LiveStatus{}
}

type claudePiRec struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	Message   struct {
		Role       string          `json:"role"`
		ToolCallID string          `json:"toolCallId"`
		ToolName   string          `json:"toolName"`
		Content    json.RawMessage `json:"content"`
	} `json:"message"`
}

type contentBlock struct {
	Type      string         `json:"type"`
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	ToolUseID string         `json:"tool_use_id"`
	Text      string         `json:"text"`
	Thinking  string         `json:"thinking"`
	Input     map[string]any `json:"input"`
	Arguments map[string]any `json:"arguments"`
}

func decodeBlocks(raw json.RawMessage) ([]contentBlock, string) {
	if len(raw) == 0 {
		return nil, ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return nil, strings.TrimSpace(s)
	}
	var blocks []contentBlock
	if json.Unmarshal(raw, &blocks) == nil {
		return blocks, ""
	}
	return nil, ""
}

func isClaudeUserPrompt(r claudePiRec) bool {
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

func parseClaudeLiveStatus(lines [][]byte) LiveStatus {
	var recs []claudePiRec
	lastUserIdx := -1
	for _, ln := range lines {
		var r claudePiRec
		if json.Unmarshal(ln, &r) != nil {
			continue
		}
		if r.Type == "user" || r.Type == "assistant" {
			if isClaudeUserPrompt(r) {
				lastUserIdx = len(recs)
			}
			recs = append(recs, r)
		}
	}
	if len(recs) == 0 {
		return LiveStatus{}
	}
	var checklist []StatusStep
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
	startIdx := 0
	if lastUserIdx >= 0 {
		startIdx = lastUserIdx
	}
	return evaluateBlockTurn(recs[startIdx:], checklist)
}

func parsePiLiveStatus(lines [][]byte) LiveStatus {
	var recs []claudePiRec
	lastUserIdx := -1
	for _, ln := range lines {
		var r claudePiRec
		if json.Unmarshal(ln, &r) != nil {
			continue
		}
		if r.Type != "message" {
			continue
		}
		if r.Message.Role == "user" {
			lastUserIdx = len(recs)
		}
		recs = append(recs, r)
	}
	if len(recs) == 0 {
		return LiveStatus{}
	}
	startIdx := 0
	if lastUserIdx >= 0 {
		startIdx = lastUserIdx
	}
	return evaluateBlockTurn(recs[startIdx:], nil)
}

func evaluateBlockTurn(slice []claudePiRec, checklist []StatusStep) LiveStatus {
	if len(slice) == 0 {
		return LiveStatus{}
	}
	turnStart := parseTime(slice[0].Timestamp)
	type pendingTool struct {
		id      string
		name    string
		summary string
		done    bool
	}
	var calls []pendingTool
	byID := map[string]int{}
	var lastThinking string
	endedWithText := false

	for _, r := range slice {
		role := r.Message.Role
		if role == "" {
			role = r.Type
		}
		switch role {
		case "user":
			blocks, plain := decodeBlocks(r.Message.Content)
			hasResult := false
			for _, b := range blocks {
				if b.Type == "tool_result" && b.ToolUseID != "" {
					hasResult = true
					if idx, ok := byID[b.ToolUseID]; ok {
						calls[idx].done = true
					}
				}
			}
			if !hasResult && (plain != "" || len(blocks) > 0) {
				endedWithText = false
			}
		case "toolResult":
			if r.Message.ToolCallID != "" {
				if idx, ok := byID[r.Message.ToolCallID]; ok {
					calls[idx].done = true
				}
			}
		case "assistant":
			blocks, plain := decodeBlocks(r.Message.Content)
			hasTool := false
			hasText := plain != ""
			for _, b := range blocks {
				switch b.Type {
				case "thinking":
					if h := firstHeadingOrLine(b.Thinking, 96); h != "" {
						lastThinking = h
					}
				case "tool_use", "toolCall":
					hasTool = true
					args := b.Input
					if len(args) == 0 {
						args = b.Arguments
					}
					sum := summarizeToolCall(b.Name, args, "")
					idx := len(calls)
					calls = append(calls, pendingTool{id: b.ID, name: b.Name, summary: sum})
					if b.ID != "" {
						byID[b.ID] = idx
					}
				case "text":
					if strings.TrimSpace(b.Text) != "" {
						hasText = true
					}
				}
			}
			endedWithText = hasText && !hasTool
		}
	}

	var active *pendingTool
	var recentSteps []StatusStep
	for i := range calls {
		st := "done"
		if !calls[i].done {
			st = "in_progress"
			active = &calls[i]
		}
		recentSteps = appendStepCapped(recentSteps, StatusStep{Title: calls[i].summary, Status: st}, 6)
	}
	if active == nil && endedWithText {
		return LiveStatus{}
	}
	steps := recentSteps
	if len(checklist) > 0 {
		steps = checklist
	}
	if active != nil {
		return LiveStatus{
			Phase:     "working",
			Tool:      active.name,
			Summary:   active.summary,
			StartedAt: turnStart,
			Steps:     steps,
			Source:    "transcript",
		}
	}
	sum := lastThinking
	if sum == "" {
		if len(recentSteps) > 0 {
			sum = recentSteps[len(recentSteps)-1].Title
		} else {
			sum = "Thinking…"
		}
	}
	return LiveStatus{
		Phase:     "thinking",
		Summary:   sum,
		StartedAt: turnStart,
		Steps:     steps,
		Source:    "transcript",
	}
}

type codexStatusRec struct {
	Timestamp string `json:"timestamp"`
	Type      string `json:"type"`
	Payload   struct {
		Type      string          `json:"type"`
		Role      string          `json:"role"`
		CallID    string          `json:"call_id"`
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Input     string          `json:"input"`
		Text      string          `json:"text"`
		Status    string          `json:"status"`
		Summary   []struct {
			Text string `json:"text"`
		} `json:"summary"`
	} `json:"payload"`
}

func parseCodexLiveStatus(lines [][]byte) LiveStatus {
	var recs []codexStatusRec
	startIdx := 0
	for _, ln := range lines {
		var r codexStatusRec
		if json.Unmarshal(ln, &r) != nil {
			continue
		}
		if r.Type == "event_msg" && r.Payload.Type == "task_started" {
			startIdx = len(recs)
		} else if r.Type == "response_item" && r.Payload.Type == "message" && r.Payload.Role == "user" {
			startIdx = len(recs)
		}
		recs = append(recs, r)
	}
	if len(recs) == 0 {
		return LiveStatus{}
	}
	slice := recs[startIdx:]
	turnStart := parseTime(slice[0].Timestamp)

	type callEntry struct {
		id      string
		name    string
		summary string
		done    bool
	}
	var calls []callEntry
	byID := map[string]int{}
	var checklist []StatusStep
	var lastReasoning string
	completed := false

	for _, r := range slice {
		p := r.Payload
		if r.Type == "event_msg" {
			switch p.Type {
			case "task_started":
				completed = false
			case "task_complete", "turn_aborted":
				completed = true
			case "agent_reasoning":
				if h := firstHeadingOrLine(p.Text, 96); h != "" {
					lastReasoning = h
				}
			}
			continue
		}
		if r.Type != "response_item" {
			continue
		}
		switch p.Type {
		case "function_call", "custom_tool_call":
			completed = false
			var args map[string]any
			if len(p.Arguments) > 0 {
				var argStr string
				if json.Unmarshal(p.Arguments, &argStr) == nil {
					_ = json.Unmarshal([]byte(argStr), &args)
				} else {
					_ = json.Unmarshal(p.Arguments, &args)
				}
			}
			if strings.EqualFold(p.Name, "update_plan") && args != nil {
				if parsed := parseAgyChecklist(args["plan"]); len(parsed) > 0 {
					checklist = parsed
				}
			}
			sum := summarizeToolCall(p.Name, args, p.Input)
			idx := len(calls)
			calls = append(calls, callEntry{id: p.CallID, name: p.Name, summary: sum})
			if p.CallID != "" {
				byID[p.CallID] = idx
			}
		case "function_call_output", "custom_tool_call_output":
			if idx, ok := byID[p.CallID]; ok {
				calls[idx].done = true
			}
		case "reasoning":
			for _, sm := range p.Summary {
				if h := firstHeadingOrLine(sm.Text, 96); h != "" {
					lastReasoning = h
				}
			}
		case "message":
			if p.Role == "assistant" {
				completed = true
			}
		}
	}

	if completed {
		return LiveStatus{}
	}
	var active *callEntry
	var recentSteps []StatusStep
	for i := range calls {
		st := "done"
		if !calls[i].done {
			st = "in_progress"
			active = &calls[i]
		}
		recentSteps = appendStepCapped(recentSteps, StatusStep{Title: calls[i].summary, Status: st}, 6)
	}
	steps := recentSteps
	if len(checklist) > 0 {
		steps = checklist
	}
	if active != nil {
		return LiveStatus{
			Phase:     "working",
			Tool:      active.name,
			Summary:   active.summary,
			StartedAt: turnStart,
			Steps:     steps,
			Source:    "transcript",
		}
	}
	sum := lastReasoning
	if sum == "" {
		if len(recentSteps) > 0 {
			sum = recentSteps[len(recentSteps)-1].Title
		} else {
			sum = "Thinking…"
		}
	}
	return LiveStatus{
		Phase:     "thinking",
		Summary:   sum,
		StartedAt: turnStart,
		Steps:     steps,
		Source:    "transcript",
	}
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
	var created int64
	var data []byte
	row := db.QueryRow(`SELECT m.time_created, m.data FROM message m WHERE m.session_id=? AND json_extract(m.data,'$.role')='assistant' ORDER BY m.rowid DESC LIMIT 1`, id)
	if err := row.Scan(&created, &data); err != nil {
		row = db.QueryRow(`SELECT m.time_created, m.data FROM session_message m WHERE m.session_id=? AND m.type='assistant' ORDER BY m.seq DESC LIMIT 1`, id)
		if err := row.Scan(&created, &data); err != nil {
			return LiveStatus{}
		}
	}
	var m openCodeMessage
	if json.Unmarshal(data, &m) != nil {
		return LiveStatus{}
	}
	if m.Time.Completed != 0 || m.Finish != "" || m.Error != nil {
		return LiveStatus{}
	}
	var started time.Time
	if created > 0 {
		started = time.UnixMilli(created).UTC()
	}
	return LiveStatus{
		Phase:     "working",
		Summary:   "Working…",
		StartedAt: started,
		Source:    "transcript",
	}
}
