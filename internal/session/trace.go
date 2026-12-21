package session

import (
	"bufio"
	"bytes"
	"cmp"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxTraceBodyBytes    = 16 * 1024
	maxLiveThinkingBytes = 8 * 1024
	maxLiveActiveItems   = 12
	traceTailBytes       = 4 << 20
)

type TraceItem struct {
	Kind     string       `json:"kind"`
	ID       string       `json:"id,omitempty"`
	Name     string       `json:"name,omitempty"`
	Category string       `json:"category,omitempty"`
	Summary  string       `json:"summary,omitempty"`
	Text     string       `json:"text,omitempty"`
	Input    string       `json:"input,omitempty"`
	Output   string       `json:"output,omitempty"`
	Status   string       `json:"status,omitempty"`
	Steps    []StatusStep `json:"steps,omitempty"`
	Time     time.Time    `json:"time,omitzero"`
	Duration int64        `json:"duration_ms,omitempty"`
}

func RecentTurnsWithTrace(format, id, filePath, database string, isolated bool, limit int) []Turn {
	if limit <= 0 {
		return nil
	}
	switch format {
	case "antigravity", "agy":
		return readTailOrFullTrace(filePath, limit, readAntigravityTrace)
	case "claude":
		return readTailOrFullTrace(filePath, limit, readClaudeTrace)
	case "pi", "omp":
		return readTailOrFullTrace(filePath, limit, readPiTrace)
	case "codex":
		return readTailOrFullTrace(filePath, limit, readCodexTrace)
	case "grok":
		return readTailOrFullTrace(filePath, limit, func(r io.Reader) []Turn {
			return readGrokTrace(r, filePath, id)
		})
	case "opencode":
		if database != "" && id != "" {
			if turns := readOpenCodeTrace(database, id, isolated, limit); len(turns) > 0 {
				return turns
			}
		}
		return RecentTextForSession(format, id, filePath, limit, true)
	default:
		return RecentTextForSession(format, id, filePath, limit, true)
	}
}

func readTailOrFullTrace(path string, limit int, parse func(io.Reader) []Turn) []Turn {
	if path == "" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return nil
	}
	if info.Size() > traceTailBytes {
		start := info.Size() - traceTailBytes
		if _, err := f.Seek(start, io.SeekStart); err == nil {
			br := bufio.NewReaderSize(f, 64*1024)
			for {
				_, rErr := br.ReadSlice('\n')
				if rErr != bufio.ErrBufferFull {
					break
				}
			}
			turns := parse(br)
			if len(turns) >= limit {
				return turns[len(turns)-limit:]
			}
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil
		}
	}
	turns := parse(bufio.NewReaderSize(f, 64*1024))
	if limit > 0 && len(turns) > limit {
		return turns[len(turns)-limit:]
	}
	return turns
}

type traceLoc struct {
	turnIdx int
	itemIdx int
}

type traceStream struct {
	turns     []Turn
	pending   []TraceItem
	pendingAt time.Time
	refs      map[string]traceLoc
	pendingID []string
}

func newTraceStream() *traceStream {
	return &traceStream{refs: map[string]traceLoc{}}
}

func (ts *traceStream) addTrace(it TraceItem) traceLoc {
	if len(ts.pending) == 0 {
		ts.pendingAt = it.Time
	}
	loc := traceLoc{turnIdx: -1, itemIdx: len(ts.pending)}
	ts.pending = append(ts.pending, it)
	if it.ID != "" {
		ts.refs[it.ID] = loc
		ts.pendingID = append(ts.pendingID, it.ID)
	}
	return loc
}

func (ts *traceStream) itemPtr(loc traceLoc) *TraceItem {
	if loc.turnIdx == -1 {
		if loc.itemIdx >= 0 && loc.itemIdx < len(ts.pending) {
			return &ts.pending[loc.itemIdx]
		}
		return nil
	}
	if loc.turnIdx >= 0 && loc.turnIdx < len(ts.turns) {
		tr := ts.turns[loc.turnIdx].Trace
		if loc.itemIdx >= 0 && loc.itemIdx < len(tr) {
			return &tr[loc.itemIdx]
		}
	}
	return nil
}

func (ts *traceStream) updateByID(id string, fn func(*TraceItem)) bool {
	if id == "" {
		return false
	}
	loc, ok := ts.refs[id]
	if !ok {
		return false
	}
	ptr := ts.itemPtr(loc)
	if ptr == nil {
		return false
	}
	fn(ptr)
	return true
}

func (ts *traceStream) updateAt(loc traceLoc, fn func(*TraceItem)) {
	if ptr := ts.itemPtr(loc); ptr != nil {
		fn(ptr)
	}
}

func (ts *traceStream) settleRunning() {
	for i := range ts.pending {
		if ts.pending[i].Status == "running" {
			ts.pending[i].Status = "done"
		}
	}
}

func (ts *traceStream) flushTrace() {
	if len(ts.pending) == 0 {
		return
	}
	tIdx := len(ts.turns)
	ts.turns = append(ts.turns, Turn{
		Role:  "trace",
		Time:  ts.pendingAt,
		Trace: ts.pending,
	})
	for _, id := range ts.pendingID {
		if loc, ok := ts.refs[id]; ok && loc.turnIdx == -1 {
			loc.turnIdx = tIdx
			ts.refs[id] = loc
		}
	}
	ts.pending = nil
	ts.pendingAt = time.Time{}
	ts.pendingID = nil
}

func (ts *traceStream) addMessage(role, text string, at time.Time, model string, tok *NormTokens) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	ts.flushTrace()
	ts.turns = append(ts.turns, Turn{
		Role:   role,
		Text:   text,
		Time:   at,
		Model:  model,
		Tokens: tok,
	})
}

func (ts *traceStream) finish() []Turn {
	ts.flushTrace()
	for i := 0; i < len(ts.turns)-1; i++ {
		if ts.turns[i].Role != "trace" {
			continue
		}
		for j := range ts.turns[i].Trace {
			if ts.turns[i].Trace[j].Status == "running" {
				ts.turns[i].Trace[j].Status = "done"
			}
		}
	}
	return ts.turns
}

func clipTraceBody(s string, maxBytes int) string {
	s = strings.TrimRight(strings.ReplaceAll(s, "\r\n", "\n"), " \t\n")
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimRight(s[:cut], " \t\n") + "\n… (truncated)"
}

func toolCategory(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "bash", "run_command", "exec", "exec_command", "shell", "shell_command", "command_status", "send_command_input":
		return "cmd"
	case "read", "read_file", "view_file", "view_file_outline", "view_code_item":
		return "read"
	case "edit", "multiedit", "edit_file", "replace_file_content", "multi_replace_file_content", "apply_patch":
		return "edit"
	case "write", "write_file", "write_to_file":
		return "write"
	case "grep", "grep_search", "ripgrep", "glob", "find_by_name", "list_dir", "ls":
		return "search"
	case "search_web", "websearch", "web_search", "webfetch", "read_url_content", "browser", "fetch":
		return "web"
	case "agent", "task", "invoke_subagent", "send_message", "define_subagent", "manage_subagents", "swarm":
		return "subagent"
	case "update_steps", "todowrite", "update_plan":
		return "plan"
	default:
		return "tool"
	}
}

func unquoteJSONString(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		var unq string
		if json.Unmarshal([]byte(s), &unq) == nil {
			return strings.TrimSpace(unq)
		}
	}
	return s
}

func cleanAnyValue(v any) any {
	switch x := v.(type) {
	case string:
		t := strings.TrimSpace(x)
		if len(t) >= 2 && ((t[0] == '"' && t[len(t)-1] == '"') || (t[0] == '{' && t[len(t)-1] == '}') || (t[0] == '[' && t[len(t)-1] == ']')) {
			var parsed any
			if json.Unmarshal([]byte(t), &parsed) == nil {
				return cleanAnyValue(parsed)
			}
		}
		return x
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = cleanAnyValue(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = cleanAnyValue(val)
		}
		return out
	default:
		return v
	}
}

func jsonIntArg(args map[string]any, keys ...string) (int, bool) {
	for _, k := range keys {
		v, ok := args[k]
		if !ok {
			continue
		}
		switch x := v.(type) {
		case float64:
			return int(x), true
		case int:
			return x, true
		case string:
			if n, err := strconv.Atoi(strings.TrimSpace(unquoteJSONString(x))); err == nil {
				return n, true
			}
		}
	}
	return 0, false
}

func formatDiffLines(oldStr, newStr string) string {
	var b strings.Builder
	for _, ln := range strings.Split(strings.ReplaceAll(oldStr, "\r\n", "\n"), "\n") {
		b.WriteString("- ")
		b.WriteString(ln)
		b.WriteByte('\n')
	}
	for _, ln := range strings.Split(strings.ReplaceAll(newStr, "\r\n", "\n"), "\n") {
		b.WriteString("+ ")
		b.WriteString(ln)
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

func formatToolInput(name string, args map[string]any, rawInput string) string {
	cat := toolCategory(name)
	switch cat {
	case "cmd":
		cmd := jsonStringArg(args, "command", "CommandLine", "cmd")
		if cmd == "" && rawInput != "" {
			if inline := extractInlineCmd(rawInput); inline != "" {
				cmd = inline
			} else {
				cmd = strings.TrimSpace(rawInput)
			}
		}
		cwd := jsonStringArg(args, "cwd", "workdir", "Cwd")
		if cmd != "" {
			if cwd != "" {
				return clipTraceBody("cwd: "+cwd+"\n$ "+cmd, maxTraceBodyBytes)
			}
			return clipTraceBody("$ "+cmd, maxTraceBodyBytes)
		}
	case "read":
		p := jsonStringArg(args, "file_path", "path", "Path", "target_file", "TargetFile")
		if p != "" {
			start, hasStart := jsonIntArg(args, "StartLine", "start_line", "offset")
			end, hasEnd := jsonIntArg(args, "EndLine", "end_line", "limit")
			if hasStart && hasEnd {
				return clipTraceBody(fmt.Sprintf("%s (lines %d-%d)", p, start, end), maxTraceBodyBytes)
			}
			if hasStart {
				return clipTraceBody(fmt.Sprintf("%s (from %d)", p, start), maxTraceBodyBytes)
			}
			return clipTraceBody(p, maxTraceBodyBytes)
		}
	case "edit":
		if strings.TrimSpace(rawInput) != "" && (strings.Contains(rawInput, "*** Begin Patch") || strings.Contains(rawInput, "@@")) {
			return clipTraceBody(rawInput, maxTraceBodyBytes)
		}
		p := jsonStringArg(args, "file_path", "path", "Path", "target_file", "TargetFile")
		oldStr := jsonStringArg(args, "old_string", "Target", "TargetContent", "oldText")
		newStr := jsonStringArg(args, "new_string", "Replacement", "ReplacementContent", "newText")
		if oldStr != "" || newStr != "" {
			var b strings.Builder
			if p != "" {
				b.WriteString(p)
				b.WriteString("\n\n")
			}
			b.WriteString(formatDiffLines(oldStr, newStr))
			return clipTraceBody(b.String(), maxTraceBodyBytes)
		}
		if editsRaw, ok := args["Edits"]; ok {
			if arr, ok := cleanAnyValue(editsRaw).([]any); ok && len(arr) > 0 {
				var b strings.Builder
				if p != "" {
					b.WriteString(p)
					b.WriteByte('\n')
				}
				for i, item := range arr {
					m, ok := item.(map[string]any)
					if !ok {
						continue
					}
					if i > 0 {
						b.WriteString("\n---\n")
					}
					b.WriteString("\n")
					b.WriteString(formatDiffLines(jsonStringArg(m, "Target", "old_string"), jsonStringArg(m, "Replacement", "new_string")))
				}
				return clipTraceBody(b.String(), maxTraceBodyBytes)
			}
		}
	case "write":
		p := jsonStringArg(args, "file_path", "path", "Path", "target_file", "TargetFile")
		content := jsonStringArg(args, "content", "Content", "CodeContent")
		if p != "" && content != "" {
			return clipTraceBody(p+"\n\n"+content, maxTraceBodyBytes)
		}
		if p != "" {
			return clipTraceBody(p, maxTraceBodyBytes)
		}
	case "search":
		q := jsonStringArg(args, "pattern", "Pattern", "Query", "query")
		p := jsonStringArg(args, "path", "Path", "SearchPath", "DirectoryPath")
		if q != "" || p != "" {
			var lines []string
			if q != "" {
				lines = append(lines, "query: "+q)
			}
			if p != "" {
				lines = append(lines, "path: "+p)
			}
			if g := jsonStringArg(args, "glob", "include"); g != "" {
				lines = append(lines, "filter: "+g)
			}
			return clipTraceBody(strings.Join(lines, "\n"), maxTraceBodyBytes)
		}
	case "subagent":
		role := jsonStringArg(args, "Role", "subagent_type", "description")
		prompt := jsonStringArg(args, "Prompt", "prompt")
		if role != "" || prompt != "" {
			var b strings.Builder
			if role != "" {
				b.WriteString("Role: " + role)
				if prompt != "" {
					b.WriteString("\n\n")
				}
			}
			b.WriteString(prompt)
			return clipTraceBody(b.String(), maxTraceBodyBytes)
		}
	}
	if len(args) > 0 {
		cleaned := cleanAnyValue(args)
		if buf, err := json.MarshalIndent(cleaned, "", "  "); err == nil {
			return clipTraceBody(string(buf), maxTraceBodyBytes)
		}
	}
	if strings.TrimSpace(rawInput) != "" {
		return clipTraceBody(rawInput, maxTraceBodyBytes)
	}
	return ""
}

func planSummary(steps []StatusStep) string {
	done := 0
	active := ""
	for _, s := range steps {
		if s.Status == "done" {
			done++
		} else if s.Status == "in_progress" && active == "" {
			active = s.Title
		}
	}
	if active != "" {
		return clipStatusText(fmt.Sprintf("%d/%d · %s", done, len(steps), active), 92)
	}
	return fmt.Sprintf("%d/%d steps done", done, len(steps))
}

func stripAgyGenericHeader(raw string) (string, int64) {
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	var created, completed time.Time
	lines := strings.Split(s, "\n")
	idx := 0
	for idx < len(lines) && idx < 4 {
		ln := strings.TrimSpace(lines[idx])
		if v, ok := strings.CutPrefix(ln, "Created At:"); ok {
			created = parseTime(strings.TrimSpace(v))
			idx++
			continue
		}
		if v, ok := strings.CutPrefix(ln, "Completed At:"); ok {
			completed = parseTime(strings.TrimSpace(v))
			idx++
			continue
		}
		break
	}
	var durMs int64
	if !created.IsZero() && !completed.IsZero() && !completed.Before(created) {
		durMs = completed.Sub(created).Milliseconds()
	}
	return strings.TrimSpace(strings.Join(lines[idx:], "\n")), durMs
}

func durationBetween(start, end time.Time) int64 {
	if start.IsZero() || end.IsZero() || end.Before(start) {
		return 0
	}
	return end.Sub(start).Milliseconds()
}

func tokensPtr(t NormTokens) *NormTokens {
	if t.In == 0 && t.Out == 0 && t.CacheRead == 0 && t.CacheWrite == 0 {
		return nil
	}
	cp := t
	return &cp
}

type agyTraceRec struct {
	Source    string `json:"source"`
	Type      string `json:"type"`
	Status    string `json:"status"`
	CreatedAt string `json:"created_at"`
	Content   string `json:"content"`
	Thinking  string `json:"thinking"`
	Model     string `json:"model"`
	Input     int    `json:"input_tokens"`
	Output    int    `json:"output_tokens"`
	CacheRead int    `json:"cache_read_tokens"`
	ExitCode  *int   `json:"exit_code"`
	ToolCalls []struct {
		Name string         `json:"name"`
		Args map[string]any `json:"args"`
	} `json:"tool_calls"`
}

func extractAgyBackgroundTaskID(raw string) string {
	const marker = "with task id:"
	idx := strings.Index(raw, marker)
	if idx < 0 {
		return ""
	}
	rest := strings.TrimSpace(raw[idx+len(marker):])
	if fields := strings.Fields(rest); len(fields) > 0 {
		return strings.Trim(fields[0], `"'.,;`)
	}
	return ""
}

func parseAgyTaskCompletion(raw string) (taskID, status, output string, durMs int64, ok bool) {
	const pref = `Task id "`
	idx := strings.Index(raw, pref)
	if idx < 0 {
		return "", "", "", 0, false
	}
	rest := raw[idx+len(pref):]
	endQ := strings.IndexByte(rest, '"')
	if endQ <= 0 {
		return "", "", "", 0, false
	}
	taskID = rest[:endQ]
	after := rest[endQ+1:]
	if !strings.Contains(after, "finished with result:") {
		return "", "", "", 0, false
	}
	status = "done"
	for _, ln := range strings.Split(strings.ReplaceAll(after, "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(ln)
		if v, found := strings.CutPrefix(t, "Duration:"); found {
			if d, err := time.ParseDuration(strings.TrimSpace(v)); err == nil && d > 0 {
				durMs = d.Milliseconds()
			}
		}
		if v, found := strings.CutPrefix(t, "Command exited with code "); found {
			codeStr := strings.TrimSuffix(strings.TrimSpace(v), ".")
			if code, err := strconv.Atoi(codeStr); err == nil && code != 0 {
				status = "error"
			}
		}
	}
	if oIdx := strings.Index(after, "Command output:\n"); oIdx >= 0 {
		body := after[oIdx+len("Command output:\n"):]
		if endTag := strings.Index(body, "\nLog:"); endTag >= 0 {
			body = body[:endTag]
		}
		if endSys := strings.Index(body, "\n</SYSTEM_MESSAGE>"); endSys >= 0 {
			body = body[:endSys]
		}
		output = strings.TrimSpace(body)
	}
	return taskID, status, output, durMs, true
}

func readAntigravityTrace(r io.Reader) []Turn {
	dec := newRecordDecoder[agyTraceRec](r)
	ts := newTraceStream()
	type batchEntry struct {
		callID    string
		hasItem   bool
		isPlan    bool
		done      bool
		startedAt time.Time
	}
	var batch []batchEntry
	bgTasks := map[string]string{}
	bgCallIDs := map[string]bool{}
	nextCallSeq := 0
	settleBatch := func() {
		for i := range batch {
			if !batch[i].done && batch[i].hasItem && !bgCallIDs[batch[i].callID] {
				ts.updateByID(batch[i].callID, func(it *TraceItem) {
					if it.Status == "running" {
						it.Status = "done"
					}
				})
				batch[i].done = true
			}
		}
		batch = nil
	}
	for dec.Next() {
		rec := dec.Record
		at := parseTime(rec.CreatedAt)
		switch rec.Type {
		case "USER_INPUT":
			settleBatch()
			text := antigravityRecord{Source: rec.Source, Type: rec.Type, Content: rec.Content}.text()
			ts.addMessage("user", text, at, "", nil)
		case "SYSTEM_MESSAGE":
			if taskID, st, out, durMs, ok := parseAgyTaskCompletion(rec.Content); ok {
				if callID, exists := bgTasks[taskID]; exists {
					delete(bgTasks, taskID)
					delete(bgCallIDs, callID)
					ts.updateByID(callID, func(it *TraceItem) {
						it.Status = st
						if out != "" {
							it.Output = clipTraceBody(out, maxTraceBodyBytes)
						}
						if durMs > 0 {
							it.Duration = durMs
						}
					})
				}
			}
		case "PLANNER_RESPONSE":
			if think := strings.TrimSpace(rec.Thinking); think != "" {
				ts.addTrace(TraceItem{
					Kind:    "thought",
					Summary: firstHeadingOrLine(think, 96),
					Text:    clipTraceBody(think, maxTraceBodyBytes),
					Time:    at,
				})
			}
			if len(rec.ToolCalls) > 0 {
				settleBatch()
				for _, tc := range rec.ToolCalls {
					if tc.Name == "update_steps" {
						steps := parseAgyChecklist(tc.Args["steps"])
						if len(steps) > 0 {
							nextCallSeq++
							cid := "agy-call-" + strconv.Itoa(nextCallSeq)
							ts.addTrace(TraceItem{
								Kind:     "plan",
								ID:       cid,
								Name:     tc.Name,
								Category: "plan",
								Summary:  planSummary(steps),
								Steps:    steps,
								Status:   "done",
								Time:     at,
							})
							batch = append(batch, batchEntry{callID: cid, hasItem: true, isPlan: true, startedAt: at})
						} else {
							batch = append(batch, batchEntry{isPlan: true, startedAt: at})
						}
						continue
					}
					cat := toolCategory(tc.Name)
					kind := "tool"
					if cat == "subagent" {
						kind = "subagent"
					}
					nextCallSeq++
					cid := "agy-call-" + strconv.Itoa(nextCallSeq)
					ts.addTrace(TraceItem{
						Kind:     kind,
						ID:       cid,
						Name:     tc.Name,
						Category: cat,
						Summary:  summarizeToolCall(tc.Name, tc.Args, ""),
						Input:    formatToolInput(tc.Name, tc.Args, ""),
						Status:   "running",
						Time:     at,
					})
					batch = append(batch, batchEntry{callID: cid, hasItem: true, startedAt: at})
				}
			}
			if body := strings.TrimSpace(rec.Content); body != "" {
				if len(rec.ToolCalls) == 0 {
					settleBatch()
				}
				tok := tokensPtr(NormTokens{In: rec.Input, Out: rec.Output, CacheRead: rec.CacheRead})
				ts.addMessage("assistant", body, at, rec.Model, tok)
			}
		case "GENERIC":
			for i := range batch {
				if batch[i].done {
					continue
				}
				batch[i].done = true
				if batch[i].hasItem && !batch[i].isPlan {
					outBody, hdrDur := stripAgyGenericHeader(rec.Content)
					dur := hdrDur
					if dur == 0 {
						dur = durationBetween(batch[i].startedAt, at)
					}
					status := "done"
					if (rec.ExitCode != nil && *rec.ExitCode != 0) || strings.EqualFold(rec.Status, "ERROR") || strings.EqualFold(rec.Status, "FAILED") {
						status = "error"
					} else if strings.EqualFold(rec.Status, "RUNNING") {
						status = "running"
						if tid := extractAgyBackgroundTaskID(rec.Content); tid != "" {
							bgTasks[tid] = batch[i].callID
							bgCallIDs[batch[i].callID] = true
						}
					}
					ts.updateByID(batch[i].callID, func(it *TraceItem) {
						it.Output = clipTraceBody(outBody, maxTraceBodyBytes)
						it.Status = status
						if dur > 0 {
							it.Duration = dur
						}
					})
				}
				break
			}
		}
	}
	turns := ts.finish()
	for _, cid := range bgTasks {
		ts.updateByID(cid, func(it *TraceItem) {
			it.Status = "running"
		})
	}
	return turns
}

type blockTraceContent struct {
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

type blockTraceRec struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	Message   struct {
		Role       string          `json:"role"`
		Model      string          `json:"model"`
		ToolCallID string          `json:"toolCallId"`
		ToolName   string          `json:"toolName"`
		IsError    bool            `json:"isError"`
		Content    json.RawMessage `json:"content"`
		Usage      struct {
			Input        int `json:"input_tokens"`
			Output       int `json:"output_tokens"`
			CacheRead    int `json:"cache_read_input_tokens"`
			CacheWrite   int `json:"cache_creation_input_tokens"`
			PiInput      int `json:"input"`
			PiOutput     int `json:"output"`
			PiCacheRead  int `json:"cacheRead"`
			PiCacheWrite int `json:"cacheWrite"`
		} `json:"usage"`
	} `json:"message"`
}

func decodeTraceBlocks(raw json.RawMessage) ([]blockTraceContent, string) {
	if len(raw) == 0 {
		return nil, ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return nil, strings.TrimSpace(s)
	}
	var blocks []blockTraceContent
	if json.Unmarshal(raw, &blocks) == nil {
		return blocks, ""
	}
	return nil, ""
}

func readClaudeTrace(r io.Reader) []Turn {
	return readMessageBlockTrace(r, true)
}

func readPiTrace(r io.Reader) []Turn {
	return readMessageBlockTrace(r, false)
}

func readMessageBlockTrace(r io.Reader, claude bool) []Turn {
	dec := newRecordDecoder[blockTraceRec](r)
	ts := newTraceStream()
	for dec.Next() {
		rec := dec.Record
		at := parseTime(rec.Timestamp)
		role := ""
		if claude {
			if rec.Type == "user" || rec.Type == "assistant" {
				role = rec.Type
			}
		} else if rec.Type == "message" {
			role = rec.Message.Role
		}
		if role == "" {
			continue
		}
		switch role {
		case "user":
			blocks, plain := decodeTraceBlocks(rec.Message.Content)
			var userParts []string
			if plain != "" {
				userParts = append(userParts, plain)
			}
			for _, b := range blocks {
				if b.Type == "tool_result" {
					outText := extractText(b.Content)
					st := "done"
					if b.IsError {
						st = "error"
					}
					ts.updateByID(b.ToolUseID, func(it *TraceItem) {
						it.Output = clipTraceBody(outText, maxTraceBodyBytes)
						it.Status = st
						if dur := durationBetween(it.Time, at); dur > 0 {
							it.Duration = dur
						}
					})
					continue
				}
				if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
					userParts = append(userParts, strings.TrimSpace(b.Text))
				}
			}
			if len(userParts) > 0 {
				ts.settleRunning()
				ts.addMessage("user", strings.Join(userParts, "\n"), at, "", nil)
			}
		case "toolResult":
			outText := extractText(rec.Message.Content)
			st := "done"
			if rec.Message.IsError {
				st = "error"
			}
			ts.updateByID(rec.Message.ToolCallID, func(it *TraceItem) {
				it.Output = clipTraceBody(outText, maxTraceBodyBytes)
				it.Status = st
				if dur := durationBetween(it.Time, at); dur > 0 {
					it.Duration = dur
				}
			})
		case "assistant":
			u := rec.Message.Usage
			var tok *NormTokens
			if claude {
				tok = tokensPtr(NormTokens{In: u.Input, Out: u.Output, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite})
			} else {
				tok = tokensPtr(NormTokens{In: u.PiInput, Out: u.PiOutput, CacheRead: u.PiCacheRead, CacheWrite: u.PiCacheWrite})
			}
			model := rec.Message.Model
			if claude && strings.HasPrefix(model, "<") {
				model = ""
			}
			blocks, plain := decodeTraceBlocks(rec.Message.Content)
			if plain != "" {
				ts.addMessage("assistant", plain, at, model, tok)
				continue
			}
			var textParts []string
			flushText := func() {
				if len(textParts) == 0 {
					return
				}
				ts.addMessage("assistant", strings.Join(textParts, "\n"), at, model, tok)
				textParts = nil
				tok = nil
			}
			for _, b := range blocks {
				switch b.Type {
				case "thinking":
					if think := strings.TrimSpace(b.Thinking); think != "" {
						flushText()
						ts.addTrace(TraceItem{
							Kind:    "thought",
							Summary: firstHeadingOrLine(think, 96),
							Text:    clipTraceBody(think, maxTraceBodyBytes),
							Time:    at,
						})
					}
				case "tool_use", "toolCall":
					flushText()
					args := b.Input
					if len(args) == 0 {
						args = b.Arguments
					}
					if strings.EqualFold(b.Name, "TodoWrite") {
						if steps := parseAgyChecklist(args["todos"]); len(steps) > 0 {
							ts.addTrace(TraceItem{
								Kind:     "plan",
								ID:       b.ID,
								Name:     b.Name,
								Category: "plan",
								Summary:  planSummary(steps),
								Steps:    steps,
								Status:   "done",
								Time:     at,
							})
							continue
						}
					}
					cat := toolCategory(b.Name)
					kind := "tool"
					if cat == "subagent" {
						kind = "subagent"
					}
					ts.addTrace(TraceItem{
						Kind:     kind,
						ID:       b.ID,
						Name:     b.Name,
						Category: cat,
						Summary:  summarizeToolCall(b.Name, args, ""),
						Input:    formatToolInput(b.Name, args, ""),
						Status:   "running",
						Time:     at,
					})
				case "text":
					if t := strings.TrimSpace(b.Text); t != "" {
						textParts = append(textParts, t)
					}
				}
			}
			flushText()
		}
	}
	return ts.finish()
}

type codexTraceRec struct {
	Timestamp string `json:"timestamp"`
	Type      string `json:"type"`
	Payload   struct {
		Type      string          `json:"type"`
		Role      string          `json:"role"`
		Model     string          `json:"model"`
		CallID    string          `json:"call_id"`
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Input     string          `json:"input"`
		Output    json.RawMessage `json:"output"`
		Text      string          `json:"text"`
		Content   json.RawMessage `json:"content"`
		Summary   []struct {
			Text string `json:"text"`
		} `json:"summary"`
		Settings struct {
			Model string `json:"model"`
		} `json:"settings"`
	} `json:"payload"`
}

func parseCodexArgs(raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var args map[string]any
	var argStr string
	if json.Unmarshal(raw, &argStr) == nil {
		_ = json.Unmarshal([]byte(argStr), &args)
		return args
	}
	_ = json.Unmarshal(raw, &args)
	return args
}

func codexOutputIsError(out string) bool {
	head := out
	if len(head) > 200 {
		head = head[:200]
	}
	low := strings.ToLower(head)
	if idx := strings.Index(low, "exit code:"); idx >= 0 {
		rest := strings.TrimSpace(low[idx+len("exit code:"):])
		if fields := strings.Fields(rest); len(fields) > 0 && fields[0] != "0" {
			return true
		}
	}
	if strings.HasPrefix(low, "error:") || strings.HasPrefix(low, "failed:") {
		return true
	}
	return false
}

func readCodexTrace(r io.Reader) []Turn {
	dec := newRecordDecoder[codexTraceRec](r)
	ts := newTraceStream()
	model := ""
	lastThought := ""
	for dec.Next() {
		rec := dec.Record
		at := parseTime(rec.Timestamp)
		p := rec.Payload
		switch rec.Type {
		case "turn_context":
			if p.Model != "" {
				model = p.Model
			}
		case "event_msg":
			switch p.Type {
			case "thread_settings_applied":
				if p.Settings.Model != "" {
					model = p.Settings.Model
				}
			case "agent_reasoning":
				if think := strings.TrimSpace(p.Text); think != "" && think != lastThought {
					lastThought = think
					ts.addTrace(TraceItem{
						Kind:    "thought",
						Summary: firstHeadingOrLine(think, 96),
						Text:    clipTraceBody(think, maxTraceBodyBytes),
						Time:    at,
					})
				}
			case "task_complete", "turn_aborted":
				ts.settleRunning()
				lastThought = ""
			}
		case "response_item":
			switch p.Type {
			case "reasoning":
				var parts []string
				for _, sm := range p.Summary {
					if t := strings.TrimSpace(sm.Text); t != "" {
						parts = append(parts, t)
					}
				}
				if extra := strings.TrimSpace(extractText(p.Content)); extra != "" {
					parts = append(parts, extra)
				}
				if think := strings.TrimSpace(strings.Join(parts, "\n\n")); think != "" && think != lastThought {
					lastThought = think
					ts.addTrace(TraceItem{
						Kind:    "thought",
						Summary: firstHeadingOrLine(think, 96),
						Text:    clipTraceBody(think, maxTraceBodyBytes),
						Time:    at,
					})
				}
			case "function_call", "custom_tool_call":
				args := parseCodexArgs(p.Arguments)
				if strings.EqualFold(p.Name, "update_plan") && args != nil {
					if steps := parseAgyChecklist(args["plan"]); len(steps) > 0 {
						ts.addTrace(TraceItem{
							Kind:     "plan",
							ID:       p.CallID,
							Name:     p.Name,
							Category: "plan",
							Summary:  planSummary(steps),
							Steps:    steps,
							Status:   "done",
							Time:     at,
						})
						continue
					}
				}
				cat := toolCategory(p.Name)
				kind := "tool"
				if cat == "subagent" {
					kind = "subagent"
				}
				ts.addTrace(TraceItem{
					Kind:     kind,
					ID:       p.CallID,
					Name:     p.Name,
					Category: cat,
					Summary:  summarizeToolCall(p.Name, args, p.Input),
					Input:    formatToolInput(p.Name, args, p.Input),
					Status:   "running",
					Time:     at,
				})
			case "function_call_output", "custom_tool_call_output":
				outText := extractText(p.Output)
				if outText == "" && len(p.Output) > 0 {
					outText = strings.TrimSpace(string(p.Output))
				}
				st := "done"
				if codexOutputIsError(outText) {
					st = "error"
				}
				ts.updateByID(p.CallID, func(it *TraceItem) {
					it.Output = clipTraceBody(outText, maxTraceBodyBytes)
					it.Status = st
					if dur := durationBetween(it.Time, at); dur > 0 {
						it.Duration = dur
					}
				})
			case "message":
				if p.Role == "user" || p.Role == "assistant" {
					text := extractText(p.Content)
					if p.Role == "user" {
						ts.settleRunning()
						lastThought = ""
						ts.addMessage("user", text, at, "", nil)
					} else {
						ts.settleRunning()
						lastThought = ""
						ts.addMessage("assistant", text, at, model, nil)
					}
				}
			}
		}
	}
	return ts.finish()
}

type grokTraceUpdate struct {
	Method    string `json:"method"`
	Timestamp int64  `json:"timestamp"`
	Micros    int64  `json:"timestamp_us"`
	Params    struct {
		SessionID string `json:"sessionId"`
		Update    struct {
			grokCompletion
			SessionUpdate string          `json:"sessionUpdate"`
			ToolCallID    string          `json:"toolCallId"`
			Title         string          `json:"title"`
			Name          string          `json:"name"`
			Kind          string          `json:"kind"`
			Status        string          `json:"status"`
			RawInput      json.RawMessage `json:"rawInput"`
			Input         json.RawMessage `json:"input"`
			RawOutput     json.RawMessage `json:"rawOutput"`
			Output        json.RawMessage `json:"output"`
			Content       json.RawMessage `json:"content"`
		} `json:"update"`
	} `json:"params"`
}

func grokRawText(raw json.RawMessage) string {
	if len(raw) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return ""
	}
	if s := extractText(raw); s != "" {
		return s
	}
	var obj struct {
		Type    string          `json:"type"`
		Text    string          `json:"text"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		if obj.Text != "" {
			return obj.Text
		}
		if len(obj.Content) > 0 {
			if s := extractText(obj.Content); s != "" {
				return s
			}
		}
	}
	var anyVal any
	if json.Unmarshal(raw, &anyVal) == nil {
		if buf, err := json.MarshalIndent(anyVal, "", "  "); err == nil {
			return string(buf)
		}
	}
	return strings.TrimSpace(string(raw))
}

func grokStamp(micros, secs int64) time.Time {
	if micros > 0 {
		return time.UnixMicro(micros).UTC()
	}
	if secs > 0 {
		return time.Unix(secs, 0).UTC()
	}
	return time.Time{}
}

func grokStatus(raw string, hasOut bool) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "failed", "error":
		return "error"
	case "completed", "done", "succeeded":
		return "done"
	case "pending", "in_progress", "running":
		return "running"
	default:
		if hasOut {
			return "done"
		}
		return "running"
	}
}

func readGrokTrace(r io.Reader, path, id string) []Turn {
	if id == "" {
		id = filepath.Base(filepath.Dir(path))
	}
	dec := newRecordDecoder[grokTraceUpdate](r)
	ts := newTraceStream()
	var bufRole string
	var bufAt time.Time
	var buf strings.Builder
	flushBuf := func() {
		if buf.Len() == 0 {
			bufRole = ""
			bufAt = time.Time{}
			return
		}
		text := buf.String()
		switch bufRole {
		case "thought":
			if t := strings.TrimSpace(text); t != "" {
				ts.addTrace(TraceItem{
					Kind:    "thought",
					Summary: firstHeadingOrLine(t, 96),
					Text:    clipTraceBody(t, maxTraceBodyBytes),
					Time:    bufAt,
				})
			}
		case "user":
			ts.settleRunning()
			ts.addMessage("user", text, bufAt, "", nil)
		case "assistant":
			ts.settleRunning()
			ts.addMessage("assistant", text, bufAt, "", nil)
		}
		buf.Reset()
		bufRole = ""
		bufAt = time.Time{}
	}
	for dec.Next() {
		rec := dec.Record
		if rec.Params.SessionID != "" && id != "" && rec.Params.SessionID != id {
			continue
		}
		at := grokStamp(rec.Micros, rec.Timestamp)
		u := rec.Params.Update
		if rec.Method == "_x.ai/session/update" && u.SessionUpdate == "turn_completed" {
			flushBuf()
			ts.settleRunning()
			if msg := u.failure(); rec.Params.SessionID == id && msg != "" {
				ts.addMessage("error", msg, at, "", nil)
			}
			continue
		}
		if rec.Method != "session/update" {
			continue
		}
		switch u.SessionUpdate {
		case "user_message_chunk", "agent_message_chunk", "agent_thought_chunk":
			nextRole := "assistant"
			if u.SessionUpdate == "user_message_chunk" {
				nextRole = "user"
			} else if u.SessionUpdate == "agent_thought_chunk" {
				nextRole = "thought"
			}
			var chunk struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			if json.Unmarshal(u.Content, &chunk) != nil || chunk.Type != "text" || chunk.Text == "" {
				continue
			}
			if bufRole != nextRole {
				flushBuf()
				bufRole = nextRole
				bufAt = at
			}
			buf.WriteString(chunk.Text)
		case "tool_call", "tool_call_update":
			flushBuf()
			name := cmp.Or(u.Name, u.Kind, u.Title)
			inRaw := u.RawInput
			if len(inRaw) == 0 {
				inRaw = u.Input
			}
			var args map[string]any
			if len(inRaw) > 0 {
				_ = json.Unmarshal(inRaw, &args)
			}
			outRaw := u.RawOutput
			if len(outRaw) == 0 {
				outRaw = u.Output
			}
			outText := grokRawText(outRaw)
			if outText == "" && len(u.Content) > 0 {
				outText = grokRawText(u.Content)
			}
			summary := cmp.Or(strings.TrimSpace(u.Title), summarizeToolCall(name, args, string(inRaw)))
			inText := formatToolInput(name, args, grokRawText(inRaw))
			st := grokStatus(u.Status, outText != "")
			updated := ts.updateByID(u.ToolCallID, func(it *TraceItem) {
				if summary != "" && it.Summary == "" {
					it.Summary = summary
				}
				if inText != "" && it.Input == "" {
					it.Input = inText
				}
				if outText != "" {
					it.Output = clipTraceBody(outText, maxTraceBodyBytes)
				}
				it.Status = st
				if dur := durationBetween(it.Time, at); dur > 0 {
					it.Duration = dur
				}
			})
			if !updated {
				cat := toolCategory(name)
				kind := "tool"
				if cat == "subagent" {
					kind = "subagent"
				}
				ts.addTrace(TraceItem{
					Kind:     kind,
					ID:       u.ToolCallID,
					Name:     name,
					Category: cat,
					Summary:  summary,
					Input:    inText,
					Output:   clipTraceBody(outText, maxTraceBodyBytes),
					Status:   st,
					Time:     at,
				})
			}
		}
	}
	flushBuf()
	return ts.finish()
}

type openCodePartPayload struct {
	Type      string `json:"type"`
	Text      string `json:"text"`
	Tool      string `json:"tool"`
	CallID    string `json:"callID"`
	Synthetic bool   `json:"synthetic"`
	State     struct {
		Status string          `json:"status"`
		Title  string          `json:"title"`
		Input  json.RawMessage `json:"input"`
		Output string          `json:"output"`
		Error  string          `json:"error"`
		Time   struct {
			Start int64 `json:"start"`
			End   int64 `json:"end"`
		} `json:"time"`
	} `json:"state"`
}

func openCodePartToTrace(p openCodePartPayload, fallbackAt time.Time) (TraceItem, bool) {
	switch p.Type {
	case "reasoning":
		if think := strings.TrimSpace(p.Text); think != "" {
			return TraceItem{
				Kind:    "thought",
				Summary: firstHeadingOrLine(think, 96),
				Text:    clipTraceBody(think, maxTraceBodyBytes),
				Time:    fallbackAt,
			}, true
		}
	case "tool":
		name := cmp.Or(p.Tool, "tool")
		var args map[string]any
		if len(p.State.Input) > 0 {
			_ = json.Unmarshal(p.State.Input, &args)
		}
		summary := cmp.Or(strings.TrimSpace(p.State.Title), summarizeToolCall(name, args, string(p.State.Input)))
		st := "done"
		switch strings.ToLower(p.State.Status) {
		case "error", "failed":
			st = "error"
		case "pending", "running":
			st = "running"
		}
		out := p.State.Output
		if out == "" && p.State.Error != "" {
			out = p.State.Error
		}
		at := fallbackAt
		var dur int64
		if p.State.Time.Start > 0 {
			at = time.UnixMilli(p.State.Time.Start).UTC()
			if p.State.Time.End >= p.State.Time.Start {
				dur = p.State.Time.End - p.State.Time.Start
			}
		}
		cat := toolCategory(name)
		kind := "tool"
		if cat == "subagent" {
			kind = "subagent"
		}
		return TraceItem{
			Kind:     kind,
			ID:       p.CallID,
			Name:     name,
			Category: cat,
			Summary:  summary,
			Input:    formatToolInput(name, args, string(p.State.Input)),
			Output:   clipTraceBody(out, maxTraceBodyBytes),
			Status:   st,
			Time:     at,
			Duration: dur,
		}, true
	}
	return TraceItem{}, false
}

func readOpenCodeTrace(database, id string, v2 bool, limit int) []Turn {
	db, err := openDatabase(database)
	if err != nil {
		return nil
	}
	defer db.Close()
	turns, ok := queryOpenCodeTrace(db, id, v2)
	if !ok {
		turns, _ = queryOpenCodeTrace(db, id, !v2)
	}
	if limit > 0 && len(turns) > limit {
		return turns[len(turns)-limit:]
	}
	return turns
}

func queryOpenCodeTrace(db *sql.DB, id string, v2 bool) ([]Turn, bool) {
	msgQuery := `SELECT m.id, json_extract(m.data,'$.role'), m.time_created, m.data FROM message m WHERE m.session_id=? AND json_extract(m.data,'$.role') IN ('user','assistant') ORDER BY m.rowid`
	partQuery := `SELECT p.message_id, p.data FROM part p WHERE p.session_id=? ORDER BY p.time_created, p.id`
	if v2 {
		msgQuery = `SELECT m.id, m.type, m.time_created, m.data FROM session_message m WHERE m.session_id=? AND m.type IN ('user','assistant') ORDER BY m.seq`
		partQuery = `SELECT p.message_id, p.type, p.data FROM session_part p WHERE p.session_id=? ORDER BY p.ordinal`
	}
	rows, err := db.Query(msgQuery, id)
	if err != nil {
		return nil, false
	}
	defer rows.Close()
	type msgRow struct {
		id      string
		role    string
		created int64
		data    []byte
	}
	var msgs []msgRow
	for rows.Next() {
		var r msgRow
		if err := rows.Scan(&r.id, &r.role, &r.created, &r.data); err != nil {
			return nil, false
		}
		msgs = append(msgs, r)
	}
	if err := rows.Err(); err != nil {
		return nil, false
	}
	partsByMsg := map[string][]openCodePartPayload{}
	pRows, err := db.Query(partQuery, id)
	if err == nil {
		defer pRows.Close()
		for pRows.Next() {
			var mid, pType string
			var pData []byte
			if v2 {
				if err := pRows.Scan(&mid, &pType, &pData); err != nil {
					continue
				}
			} else {
				if err := pRows.Scan(&mid, &pData); err != nil {
					continue
				}
			}
			var p openCodePartPayload
			if json.Unmarshal(pData, &p) != nil {
				continue
			}
			if p.Type == "" {
				p.Type = pType
			}
			if p.Synthetic {
				continue
			}
			partsByMsg[mid] = append(partsByMsg[mid], p)
		}
	}
	ts := newTraceStream()
	for _, mr := range msgs {
		var m openCodeMessage
		if json.Unmarshal(mr.data, &m) != nil {
			continue
		}
		var at time.Time
		if mr.created > 0 {
			at = time.UnixMilli(mr.created).UTC()
		}
		parts := partsByMsg[mr.id]
		if mr.role == "user" {
			var textParts []string
			for _, p := range parts {
				if p.Type == "text" && strings.TrimSpace(p.Text) != "" {
					textParts = append(textParts, strings.TrimSpace(p.Text))
				}
			}
			text := strings.Join(textParts, "\n")
			if text == "" {
				text = strings.TrimSpace(m.Text)
			}
			ts.addMessage("user", text, at, "", nil)
			continue
		}
		model := m.ModelID
		if model == "" {
			model = opencodeModel(string(m.Model))
		}
		tok := tokensPtr(NormTokens{In: m.Tokens.Input, Out: m.Tokens.Output, CacheRead: m.Tokens.Cache.Read, CacheWrite: m.Tokens.Cache.Write})
		var textParts []string
		flushText := func() {
			if len(textParts) == 0 {
				return
			}
			ts.addMessage("assistant", strings.Join(textParts, "\n"), at, model, tok)
			textParts = nil
			tok = nil
		}
		for _, p := range parts {
			if p.Type == "text" {
				if t := strings.TrimSpace(p.Text); t != "" {
					textParts = append(textParts, t)
				}
				continue
			}
			if it, ok := openCodePartToTrace(p, at); ok {
				flushText()
				ts.addTrace(it)
			}
		}
		flushText()
		if len(parts) == 0 {
			var inline []string
			for _, c := range m.Content {
				if c.Type == "text" && strings.TrimSpace(c.Text) != "" {
					inline = append(inline, strings.TrimSpace(c.Text))
				}
			}
			text := strings.Join(inline, "\n")
			if text == "" && m.Error != nil && m.Error.Message != "" {
				text = "OpenCode error: " + m.Error.Message
			}
			ts.addMessage("assistant", text, at, model, tok)
		}
	}
	return ts.finish(), true
}

func capTraceItems(items []TraceItem, maxN int) []TraceItem {
	if len(items) <= maxN {
		return items
	}
	return append([]TraceItem(nil), items[len(items)-maxN:]...)
}
