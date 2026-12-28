package session

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/config"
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

func newThoughtItem(think string, at time.Time, maxBytes int) TraceItem {
	return TraceItem{
		Kind:    "thought",
		Summary: firstHeadingOrLine(think, 96),
		Text:    clipTraceBody(think, maxBytes),
		Time:    at,
	}
}

func newToolItem(id, name, summary, input, status string, at time.Time) TraceItem {
	cat := toolCategory(name)
	kind := "tool"
	if cat == "subagent" {
		kind = "subagent"
	}
	return TraceItem{
		Kind:     kind,
		ID:       id,
		Name:     name,
		Category: cat,
		Summary:  summary,
		Input:    input,
		Status:   status,
		Time:     at,
	}
}

func newPlanItem(id, name string, steps []StatusStep, at time.Time) TraceItem {
	return TraceItem{
		Kind:     "plan",
		ID:       id,
		Name:     name,
		Category: "plan",
		Summary:  planSummary(steps),
		Steps:    steps,
		Status:   "done",
		Time:     at,
	}
}

func completeToolItem(it *TraceItem, outText string, isErr bool, at time.Time, maxBytes int) {
	it.Output = clipTraceBody(outText, maxBytes)
	if isErr {
		it.Status = "error"
	} else {
		it.Status = "done"
	}
	if dur := durationBetween(it.Time, at); dur > 0 {
		it.Duration = dur
	}
}

func RecentTurnsWithTrace(format, id, filePath, database string, isolated bool, limit int) []Turn {
	return RecentTurnsWithTraceForConfig(config.Config{}, format, id, filePath, database, isolated, limit)
}

func RecentTurnsWithTraceForConfig(cfg config.Config, format, id, filePath, database string, isolated bool, limit int) []Turn {
	if limit <= 0 {
		return nil
	}
	switch format {
	case "antigravity", "agy":
		return readTailOrFullTrace(filePath, limit, readAntigravityTrace)
	case "claude":
		return readTailOrFullTrace(filePath, limit, func(r io.Reader) []Turn { return readMessageBlockTrace(r, true) })
	case "pi":
		return readTailOrFullTrace(filePath, limit, func(r io.Reader) []Turn { return readMessageBlockTrace(r, false) })
	case "omp":
		return RecentOMPTrace(filePath, limit, false)
	case "codex":
		return readTailOrFullTrace(filePath, limit, readCodexTrace)
	case "grok":
		return readTailOrFullTrace(filePath, limit, func(r io.Reader) []Turn { return readGrokTrace(r, filePath, id) })
	case "opencode":
		if database != "" && id != "" {
			if turns := readOpenCodeTrace(database, id, isolated, limit); len(turns) > 0 {
				return turns
			}
		}
		return RecentTextForSessionWithConfig(cfg, format, id, filePath, limit, true)
	default:
		return RecentTextForSessionWithConfig(cfg, format, id, filePath, limit, true)
	}
}

func discardPartialLine(br *bufio.Reader) int64 {
	var skipped int64
	for {
		frag, err := br.ReadSlice('\n')
		skipped += int64(len(frag))
		if err != bufio.ErrBufferFull {
			return skipped
		}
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
		if _, err := f.Seek(info.Size()-traceTailBytes, io.SeekStart); err == nil {
			br := bufio.NewReaderSize(f, 64*1024)
			discardPartialLine(br)
			if turns := parse(br); len(turns) >= limit {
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
	turns        []Turn
	pending      []TraceItem
	pendingAt    time.Time
	refs         map[string]traceLoc
	pendingID    []string
	priorIDs     map[string]struct{}
	touchedPrior bool
}

func newTraceStream() *traceStream { return newTraceStreamWithPrior(nil) }

func newTraceStreamWithPrior(priorIDs map[string]struct{}) *traceStream {
	return &traceStream{refs: map[string]traceLoc{}, priorIDs: priorIDs}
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
		if _, had := ts.priorIDs[id]; had {
			ts.touchedPrior = true
		}
		return false
	}
	ptr := ts.itemPtr(loc)
	if ptr == nil {
		return false
	}
	fn(ptr)
	return true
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
	ts.turns = append(ts.turns, Turn{Role: "trace", Time: ts.pendingAt, Trace: ts.pending})
	for _, id := range ts.pendingID {
		if loc, ok := ts.refs[id]; ok && loc.turnIdx == -1 {
			loc.turnIdx = tIdx
			ts.refs[id] = loc
		}
	}
	ts.pending, ts.pendingAt, ts.pendingID = nil, time.Time{}, nil
}

func (ts *traceStream) addMessage(role, text string, at time.Time, model string, tok *NormTokens) {
	if text = strings.TrimSpace(text); text == "" {
		return
	}
	ts.flushTrace()
	ts.turns = append(ts.turns, Turn{Role: role, Text: text, Time: at, Model: model, Tokens: tok})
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
		switch x := args[k].(type) {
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
	for _, pair := range [][2]string{{"- ", oldStr}, {"+ ", newStr}} {
		for _, ln := range strings.Split(strings.ReplaceAll(pair[1], "\r\n", "\n"), "\n") {
			b.WriteString(pair[0])
			b.WriteString(ln)
			b.WriteByte('\n')
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func formatToolInput(name string, args map[string]any, rawInput string) string {
	pathArg := func() string { return jsonStringArg(args, "file_path", "path", "Path", "target_file", "TargetFile") }
	var out string
	switch toolCategory(name) {
	case "cmd":
		cmd := jsonStringArg(args, "command", "CommandLine", "cmd")
		if cmd == "" && rawInput != "" {
			cmd = cmp.Or(extractInlineCmd(rawInput), strings.TrimSpace(rawInput))
		}
		if cmd != "" {
			if cwd := jsonStringArg(args, "cwd", "workdir", "Cwd"); cwd != "" {
				out = "cwd: " + cwd + "\n$ " + cmd
			} else {
				out = "$ " + cmd
			}
		}
	case "read":
		if p := pathArg(); p != "" {
			start, hasStart := jsonIntArg(args, "StartLine", "start_line", "offset")
			end, hasEnd := jsonIntArg(args, "EndLine", "end_line", "limit")
			switch {
			case hasStart && hasEnd:
				out = fmt.Sprintf("%s (lines %d-%d)", p, start, end)
			case hasStart:
				out = fmt.Sprintf("%s (from %d)", p, start)
			default:
				out = p
			}
		}
	case "edit":
		if strings.TrimSpace(rawInput) != "" && (strings.Contains(rawInput, "*** Begin Patch") || strings.Contains(rawInput, "@@")) {
			out = rawInput
			break
		}
		p := pathArg()
		oldStr := jsonStringArg(args, "old_string", "Target", "TargetContent", "oldText")
		newStr := jsonStringArg(args, "new_string", "Replacement", "ReplacementContent", "newText")
		if oldStr != "" || newStr != "" {
			if p != "" {
				p += "\n\n"
			}
			out = p + formatDiffLines(oldStr, newStr)
		} else if editsRaw, ok := args["Edits"]; ok {
			if arr, ok := cleanAnyValue(editsRaw).([]any); ok && len(arr) > 0 {
				var b strings.Builder
				if p != "" {
					b.WriteString(p + "\n")
				}
				for i, item := range arr {
					m, ok := item.(map[string]any)
					if !ok {
						continue
					}
					if i > 0 {
						b.WriteString("\n---\n")
					}
					b.WriteString("\n" + formatDiffLines(jsonStringArg(m, "Target", "old_string"), jsonStringArg(m, "Replacement", "new_string")))
				}
				out = b.String()
			}
		}
	case "write":
		if p, content := pathArg(), jsonStringArg(args, "content", "Content", "CodeContent"); p != "" && content != "" {
			out = p + "\n\n" + content
		} else if p != "" {
			out = p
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
			out = strings.Join(lines, "\n")
		}
	case "subagent":
		role := jsonStringArg(args, "Role", "subagent_type", "description")
		prompt := jsonStringArg(args, "Prompt", "prompt")
		if role != "" && prompt != "" {
			out = "Role: " + role + "\n\n" + prompt
		} else if role != "" {
			out = "Role: " + role
		} else if prompt != "" {
			out = prompt
		}
	}
	if out == "" && len(args) > 0 {
		if buf, err := json.MarshalIndent(cleanAnyValue(args), "", "  "); err == nil {
			out = string(buf)
		}
	}
	if out == "" && strings.TrimSpace(rawInput) != "" {
		out = rawInput
	}
	if out == "" {
		return ""
	}
	return clipTraceBody(out, maxTraceBodyBytes)
}

func planSummary(steps []StatusStep) string {
	done, active := 0, ""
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
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	var created, completed time.Time
	idx := 0
	for ; idx < len(lines) && idx < 4; idx++ {
		ln := strings.TrimSpace(lines[idx])
		if v, ok := strings.CutPrefix(ln, "Created At:"); ok {
			created = parseTime(strings.TrimSpace(v))
		} else if v, ok := strings.CutPrefix(ln, "Completed At:"); ok {
			completed = parseTime(strings.TrimSpace(v))
		} else {
			break
		}
	}
	return strings.TrimSpace(strings.Join(lines[idx:], "\n")), durationBetween(created, completed)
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
	return &t
}

type agyTraceRec struct {
	antigravityRecord
	Thinking  string `json:"thinking"`
	ExitCode  *int   `json:"exit_code"`
	ToolCalls []struct {
		Name string         `json:"name"`
		Args map[string]any `json:"args"`
	} `json:"tool_calls"`
}

func extractAgyBackgroundTaskID(raw string) string {
	const marker = "with task id:"
	_, rest, ok := strings.Cut(raw, marker)
	if !ok {
		return ""
	}
	if fields := strings.Fields(strings.TrimSpace(rest)); len(fields) > 0 {
		return strings.Trim(fields[0], `"'.,;`)
	}
	return ""
}

func parseAgyTaskCompletion(raw string) (taskID, status, output string, durMs int64, ok bool) {
	_, rest, found := strings.Cut(raw, `Task id "`)
	if !found {
		return "", "", "", 0, false
	}
	taskID, after, found := strings.Cut(rest, `"`)
	if !found || taskID == "" || !strings.Contains(after, "finished with result:") {
		return "", "", "", 0, false
	}
	status = "done"
	for _, ln := range strings.Split(strings.ReplaceAll(after, "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(ln)
		if v, ok := strings.CutPrefix(t, "Duration:"); ok {
			if d, err := time.ParseDuration(strings.TrimSpace(v)); err == nil && d > 0 {
				durMs = d.Milliseconds()
			}
		}
		if v, ok := strings.CutPrefix(t, "Command exited with code "); ok {
			if code, err := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(v), ".")); err == nil && code != 0 {
				status = "error"
			}
		}
	}
	if _, body, ok := strings.Cut(after, "Command output:\n"); ok {
		body, _, _ = strings.Cut(body, "\nLog:")
		body, _, _ = strings.Cut(body, "\n</SYSTEM_MESSAGE>")
		output = strings.TrimSpace(body)
	}
	return taskID, status, output, durMs, true
}

type agyBatchEntry struct {
	callID    string
	summary   string
	hasItem   bool
	isPlan    bool
	done      bool
	startedAt time.Time
}

type agyTraceParser struct {
	ts             *traceStream
	batch          []agyBatchEntry
	bgTasks        map[string]string
	bgCallIDs      map[string]bool
	nextCallSeq    int
	live           bool
	bodyLimit      int
	completedReply bool
	lastThinking   string
	liveSteps      []StatusStep
}

func newAgyTraceParser(priorIDs map[string]struct{}, nextCallSeq int) *agyTraceParser {
	return &agyTraceParser{
		ts:          newTraceStreamWithPrior(priorIDs),
		bgTasks:     map[string]string{},
		bgCallIDs:   map[string]bool{},
		nextCallSeq: nextCallSeq,
		bodyLimit:   maxTraceBodyBytes,
	}
}

func (p *agyTraceParser) settleBatch() {
	for i := range p.batch {
		if !p.batch[i].done && p.batch[i].hasItem && !p.bgCallIDs[p.batch[i].callID] {
			p.ts.updateByID(p.batch[i].callID, func(it *TraceItem) {
				if it.Status == "running" {
					it.Status = "done"
				}
			})
			p.batch[i].done = true
		}
	}
	p.batch = nil
}

func (p *agyTraceParser) add(rec agyTraceRec) {
	at := parseTime(rec.CreatedAt)
	if !p.live && rec.failed() {
		p.settleBatch()
		t := rec.turn()
		p.ts.addMessage(t.Role, t.Text, at, t.Model, tokensPtr(t.Tokens))
		return
	}
	switch rec.Type {
	case "USER_INPUT":
		if p.live {
			p.completedReply, p.batch, p.ts = false, nil, newTraceStream()
			clear(p.bgTasks)
			clear(p.bgCallIDs)
		} else {
			p.settleBatch()
			p.ts.addMessage("user", rec.text(), at, "", nil)
		}
	case "SYSTEM_MESSAGE":
		if taskID, st, out, durMs, ok := parseAgyTaskCompletion(rec.Content); ok {
			if callID, exists := p.bgTasks[taskID]; exists {
				delete(p.bgTasks, taskID)
				delete(p.bgCallIDs, callID)
				p.ts.updateByID(callID, func(it *TraceItem) {
					it.Status = st
					if out != "" {
						it.Output = clipTraceBody(out, p.bodyLimit)
					}
					if durMs > 0 {
						it.Duration = durMs
					}
				})
			}
		}
	case "PLANNER_RESPONSE":
		if think := strings.TrimSpace(rec.Thinking); think != "" {
			it := newThoughtItem(think, at, p.bodyLimit)
			p.lastThinking = it.Summary
			p.ts.addTrace(it)
		}
		if len(rec.ToolCalls) > 0 {
			p.completedReply = false
			if p.live {
				p.batch = nil
			} else {
				p.settleBatch()
			}
			for _, tc := range rec.ToolCalls {
				sum := summarizeToolCall(tc.Name, tc.Args, "")
				if tc.Name == "update_steps" {
					if !p.live {
						if steps := parseAgyChecklist(tc.Args["steps"]); len(steps) > 0 {
							p.nextCallSeq++
							cid := "agy-call-" + strconv.Itoa(p.nextCallSeq)
							p.ts.addTrace(newPlanItem(cid, tc.Name, steps, at))
							p.batch = append(p.batch, agyBatchEntry{callID: cid, summary: sum, hasItem: true, isPlan: true, startedAt: at})
							continue
						}
					}
					p.batch = append(p.batch, agyBatchEntry{summary: sum, isPlan: true, startedAt: at})
					continue
				}
				p.nextCallSeq++
				cid := "agy-call-" + strconv.Itoa(p.nextCallSeq)
				p.ts.addTrace(newToolItem(cid, tc.Name, sum, formatToolInput(tc.Name, tc.Args, ""), "running", at))
				p.batch = append(p.batch, agyBatchEntry{callID: cid, summary: sum, hasItem: true, startedAt: at})
			}
		} else if p.live && strings.TrimSpace(rec.Content) != "" && strings.EqualFold(rec.Status, "DONE") {
			p.completedReply, p.batch = true, nil
		}
		if !p.live {
			if body := strings.TrimSpace(rec.Content); body != "" {
				if len(rec.ToolCalls) == 0 {
					p.settleBatch()
				}
				tok := tokensPtr(NormTokens{In: rec.Input, Out: rec.Output, CacheRead: rec.CacheRead})
				p.ts.addMessage("assistant", body, at, rec.Model, tok)
			}
		}
	case "GENERIC":
		for i := range p.batch {
			if p.batch[i].done {
				continue
			}
			p.batch[i].done = true
			if p.batch[i].hasItem && !p.batch[i].isPlan {
				if p.live {
					p.liveSteps = appendStepCapped(p.liveSteps, StatusStep{Title: p.batch[i].summary, Status: "done"}, 6)
				}
				outBody, dur := stripAgyGenericHeader(rec.Content)
				if dur == 0 {
					dur = durationBetween(p.batch[i].startedAt, at)
				}
				status := "done"
				if (rec.ExitCode != nil && *rec.ExitCode != 0) || strings.EqualFold(rec.Status, "ERROR") || strings.EqualFold(rec.Status, "FAILED") {
					status = "error"
				} else if strings.EqualFold(rec.Status, "RUNNING") {
					status = "running"
					if tid := extractAgyBackgroundTaskID(rec.Content); tid != "" {
						p.bgTasks[tid] = p.batch[i].callID
						p.bgCallIDs[p.batch[i].callID] = true
					}
				}
				p.ts.updateByID(p.batch[i].callID, func(it *TraceItem) {
					it.Output = clipTraceBody(outBody, p.bodyLimit)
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

func (p *agyTraceParser) finish() []Turn {
	turns := p.ts.finish()
	for _, cid := range p.bgTasks {
		p.ts.updateByID(cid, func(it *TraceItem) { it.Status = "running" })
	}
	return turns
}

func (p *agyTraceParser) hasOpenBatch() bool {
	for i := range p.batch {
		if !p.batch[i].done {
			return true
		}
	}
	return len(p.bgTasks) > 0
}

func decodeTrace[T any](r io.Reader, feed func(T), finish func() []Turn) []Turn {
	dec := newRecordDecoder[T](r)
	for dec.Next() {
		feed(dec.Record)
	}
	return finish()
}

func readAntigravityTrace(r io.Reader) []Turn {
	p := newAgyTraceParser(nil, 0)
	return decodeTrace(r, p.add, p.finish)
}

type messageBlockTraceParser struct {
	ts            *traceStream
	claude        bool
	live          bool
	bodyLimit     int
	endedWithText bool
}

func newMessageBlockTraceParser(claude bool, priorIDs map[string]struct{}) *messageBlockTraceParser {
	return &messageBlockTraceParser{ts: newTraceStreamWithPrior(priorIDs), claude: claude, bodyLimit: maxTraceBodyBytes}
}

func (p *messageBlockTraceParser) add(rec messageRecord, decode func(json.RawMessage) ([]contentBlock, string, error)) error {
	at := parseTime(rec.Timestamp)
	role := rec.role(p.claude)
	if p.live {
		role = cmp.Or(rec.Message.Role, rec.Type)
	}
	switch role {
	case "user":
		blocks, plain, err := decode(rec.Message.Content)
		if err != nil {
			return err
		}
		var userParts []string
		if plain != "" {
			userParts = append(userParts, plain)
		}
		hasResult := false
		for _, b := range blocks {
			if b.Type == "tool_result" {
				if b.ToolUseID != "" {
					hasResult = true
				}
				p.ts.updateByID(b.ToolUseID, func(it *TraceItem) {
					completeToolItem(it, extractText(b.Content), b.IsError, at, p.bodyLimit)
				})
				continue
			}
			if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
				userParts = append(userParts, strings.TrimSpace(b.Text))
			}
		}
		if p.live {
			if !hasResult && (plain != "" || len(blocks) > 0) {
				p.endedWithText = false
			}
		} else if len(userParts) > 0 {
			p.ts.settleRunning()
			p.ts.addMessage("user", strings.Join(userParts, "\n"), at, "", nil)
		}
	case "toolResult":
		p.ts.updateByID(rec.Message.ToolCallID, func(it *TraceItem) {
			completeToolItem(it, extractText(rec.Message.Content), rec.Message.IsError, at, p.bodyLimit)
		})
	case "assistant":
		var tok *NormTokens
		var model string
		if !p.live {
			tok = tokensPtr(rec.Message.tokens(p.claude))
			model = rec.Message.Model
			if p.claude && strings.HasPrefix(model, "<") {
				model = ""
			}
			if rec.failed(p.claude) {
				p.ts.settleRunning()
				p.ts.addMessage("error", rec.failure(p.claude), at, model, tok)
				return nil
			}
		}
		blocks, plain, err := decode(rec.Message.Content)
		if err != nil {
			return err
		}
		if plain != "" {
			if p.live {
				p.endedWithText = true
			} else {
				p.ts.addMessage("assistant", plain, at, model, tok)
			}
			return nil
		}
		var textParts []string
		flushText := func() {
			if !p.live && len(textParts) > 0 {
				p.ts.addMessage("assistant", strings.Join(textParts, "\n"), at, model, tok)
				textParts, tok = nil, nil
			}
		}
		hasTool, hasText := false, false
		for _, b := range blocks {
			switch b.Type {
			case "thinking":
				if think := strings.TrimSpace(b.Thinking); think != "" {
					flushText()
					p.ts.addTrace(newThoughtItem(think, at, p.bodyLimit))
				}
			case "tool_use", "toolCall":
				hasTool = true
				flushText()
				args := b.Input
				if len(args) == 0 {
					args = b.Arguments
				}
				if !p.live && strings.EqualFold(b.Name, "TodoWrite") {
					if steps := parseAgyChecklist(args["todos"]); len(steps) > 0 {
						p.ts.addTrace(newPlanItem(b.ID, b.Name, steps, at))
						continue
					}
				}
				p.ts.addTrace(newToolItem(b.ID, b.Name, summarizeToolCall(b.Name, args, ""), formatToolInput(b.Name, args, ""), "running", at))
			case "text":
				if t := strings.TrimSpace(b.Text); t != "" {
					hasText = true
					textParts = append(textParts, t)
				}
			}
		}
		flushText()
		p.endedWithText = hasText && !hasTool
	}
	return nil
}

func decodeBlocksTolerant(raw json.RawMessage) ([]contentBlock, string, error) {
	blocks, plain := decodeBlocks(raw)
	return blocks, plain, nil
}

func readMessageBlockTrace(r io.Reader, claude bool) []Turn {
	p := newMessageBlockTraceParser(claude, nil)
	return decodeTrace(r, func(rec messageRecord) { _ = p.add(rec, decodeBlocksTolerant) }, p.ts.finish)
}

type codexTraceRec struct {
	Timestamp string `json:"timestamp"`
	Type      string `json:"type"`
	Payload   struct {
		codexFailure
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
		Status    string          `json:"status"`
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
	if _, rest, ok := strings.Cut(low, "exit code:"); ok {
		if fields := strings.Fields(strings.TrimSpace(rest)); len(fields) > 0 && fields[0] != "0" {
			return true
		}
	}
	return strings.HasPrefix(low, "error:") || strings.HasPrefix(low, "failed:")
}

type codexTraceParser struct {
	ts          *traceStream
	model       string
	lastThought string
	live        bool
	bodyLimit   int
	completed   bool
	checklist   []StatusStep
}

func newCodexTraceParser(priorIDs map[string]struct{}, model, lastThought string) *codexTraceParser {
	return &codexTraceParser{
		ts:          newTraceStreamWithPrior(priorIDs),
		model:       model,
		lastThought: lastThought,
		bodyLimit:   maxTraceBodyBytes,
	}
}

func (cp *codexTraceParser) addThought(think string, at time.Time) {
	if think = strings.TrimSpace(think); think != "" && think != cp.lastThought {
		cp.lastThought = think
		cp.ts.addTrace(newThoughtItem(think, at, cp.bodyLimit))
	}
}

func (cp *codexTraceParser) add(rec codexTraceRec) {
	at := parseTime(rec.Timestamp)
	p := rec.Payload
	switch rec.Type {
	case "turn_context":
		if p.Model != "" {
			cp.model = p.Model
		}
	case "event_msg":
		switch p.Type {
		case "task_started":
			cp.completed = false
		case "thread_settings_applied":
			if p.Settings.Model != "" {
				cp.model = p.Settings.Model
			}
		case "agent_reasoning":
			cp.addThought(p.Text, at)
		case "error", "turn_failed", "task_failed", "task_complete", "turn_aborted":
			cp.completed = true
			if !cp.live {
				cp.ts.settleRunning()
				cp.lastThought = ""
				if codexFailed(p.Type) {
					cp.ts.addMessage("error", p.message(), at, cp.model, nil)
				}
			}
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
			cp.addThought(strings.Join(parts, "\n\n"), at)
		case "function_call", "custom_tool_call":
			cp.completed = false
			args := parseCodexArgs(p.Arguments)
			if strings.EqualFold(p.Name, "update_plan") && args != nil {
				if steps := parseAgyChecklist(args["plan"]); len(steps) > 0 {
					cp.checklist = steps
					if !cp.live {
						cp.ts.addTrace(newPlanItem(p.CallID, p.Name, steps, at))
						return
					}
				}
			}
			cp.ts.addTrace(newToolItem(p.CallID, p.Name, summarizeToolCall(p.Name, args, p.Input), formatToolInput(p.Name, args, p.Input), "running", at))
		case "function_call_output", "custom_tool_call_output":
			outText := extractText(p.Output)
			if outText == "" && len(p.Output) > 0 {
				outText = strings.TrimSpace(string(p.Output))
			}
			cp.ts.updateByID(p.CallID, func(it *TraceItem) {
				completeToolItem(it, outText, codexOutputIsError(outText), at, cp.bodyLimit)
			})
		case "message":
			if p.Role == "assistant" {
				cp.completed = true
			}
			if !cp.live && (p.Role == "user" || p.Role == "assistant") {
				cp.ts.settleRunning()
				cp.lastThought = ""
				model := ""
				if p.Role == "assistant" {
					model = cp.model
				}
				cp.ts.addMessage(p.Role, extractText(p.Content), at, model, nil)
			}
		}
	}
}

func readCodexTrace(r io.Reader) []Turn {
	p := newCodexTraceParser(nil, "", "")
	return decodeTrace(r, p.add, p.ts.finish)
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
		if s := extractText(obj.Content); s != "" {
			return s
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

func grokStamp(micros, secs int64, utc bool) time.Time {
	var t time.Time
	if micros > 0 {
		t = time.UnixMicro(micros)
	} else if secs > 0 {
		t = time.Unix(secs, 0)
	} else {
		return time.Time{}
	}
	if utc {
		return t.UTC()
	}
	return t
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

type grokTraceParser struct {
	id                 string
	ts                 *traceStream
	bufRole            string
	bufAt              time.Time
	buf                strings.Builder
	endedWithCompleted bool
	live               bool
	bodyLimit          int
	turnStart          time.Time
}

func newGrokTraceParser(path, id string, priorIDs map[string]struct{}) *grokTraceParser {
	if id == "" && path != "" {
		id = filepath.Base(filepath.Dir(path))
	}
	return &grokTraceParser{
		id:        id,
		ts:        newTraceStreamWithPrior(priorIDs),
		bodyLimit: maxTraceBodyBytes,
	}
}

func (gp *grokTraceParser) flushBuf() { gp.flushBufAt(gp.bufAt) }

func (gp *grokTraceParser) flushBufAt(at time.Time) {
	if gp.buf.Len() == 0 {
		gp.bufRole, gp.bufAt = "", time.Time{}
		return
	}
	text := gp.buf.String()
	switch gp.bufRole {
	case "thought":
		if t := strings.TrimSpace(text); t != "" {
			if !gp.live {
				at = gp.bufAt
			}
			gp.ts.addTrace(newThoughtItem(t, at, gp.bodyLimit))
		}
	case "user", "assistant":
		if !gp.live {
			gp.ts.settleRunning()
			gp.ts.addMessage(gp.bufRole, text, gp.bufAt, "", nil)
		}
	}
	gp.buf.Reset()
	gp.bufRole, gp.bufAt = "", time.Time{}
}

var grokChunkRoles = map[string]string{
	"user_message_chunk":  "user",
	"agent_message_chunk": "assistant",
	"agent_thought_chunk": "thought",
}

func (gp *grokTraceParser) add(rec grokTraceUpdate) {
	if rec.Params.SessionID != "" && gp.id != "" && rec.Params.SessionID != gp.id {
		return
	}
	at := grokStamp(rec.Micros, rec.Timestamp, true)
	if gp.turnStart.IsZero() && !at.IsZero() {
		gp.turnStart = at
	}
	u := rec.Params.Update
	if rec.Method == "_x.ai/session/update" && u.SessionUpdate == "turn_completed" {
		gp.flushBufAt(at)
		if !gp.live {
			gp.ts.settleRunning()
			if msg := u.failure(); rec.Params.SessionID == gp.id && msg != "" {
				gp.ts.addMessage("error", msg, at, "", nil)
			}
		}
		gp.endedWithCompleted = true
		return
	}
	if rec.Method != "session/update" {
		return
	}
	gp.endedWithCompleted = false
	switch u.SessionUpdate {
	case "user_message_chunk", "agent_message_chunk", "agent_thought_chunk":
		if gp.live && u.SessionUpdate != "agent_thought_chunk" {
			gp.flushBufAt(at)
			return
		}
		nextRole := grokChunkRoles[u.SessionUpdate]
		var chunk struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(u.Content, &chunk) != nil || chunk.Type != "text" || chunk.Text == "" {
			return
		}
		if gp.bufRole != nextRole {
			gp.flushBufAt(at)
			gp.bufRole, gp.bufAt = nextRole, at
		}
		gp.buf.WriteString(chunk.Text)
	case "tool_call", "tool_call_update":
		gp.flushBufAt(at)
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
		outText := cmp.Or(grokRawText(outRaw), grokRawText(u.Content))
		summary := cmp.Or(strings.TrimSpace(u.Title), summarizeToolCall(name, args, string(inRaw)))
		inText := formatToolInput(name, args, grokRawText(inRaw))
		st := grokStatus(u.Status, outText != "")
		updated := gp.ts.updateByID(u.ToolCallID, func(it *TraceItem) {
			if !gp.live {
				if summary != "" && it.Summary == "" {
					it.Summary = summary
				}
				if inText != "" && it.Input == "" {
					it.Input = inText
				}
			}
			if outText != "" {
				it.Output = clipTraceBody(outText, gp.bodyLimit)
			}
			it.Status = st
			if dur := durationBetween(it.Time, at); dur > 0 {
				it.Duration = dur
			}
		})
		if !updated {
			it := newToolItem(u.ToolCallID, name, summary, inText, st, at)
			it.Output = clipTraceBody(outText, gp.bodyLimit)
			gp.ts.addTrace(it)
		}
	default:
		if gp.live {
			gp.flushBufAt(at)
		}
	}
}

func (gp *grokTraceParser) finish() []Turn {
	gp.flushBuf()
	return gp.ts.finish()
}

func readGrokTrace(r io.Reader, path, id string) []Turn {
	p := newGrokTraceParser(path, id, nil)
	return decodeTrace(r, p.add, p.finish)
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

type openCodeMsgRow struct {
	id      string
	role    string
	created int64
	data    []byte
}

func openCodePartToTrace(p openCodePartPayload, fallbackAt time.Time) (TraceItem, bool) {
	switch p.Type {
	case "reasoning":
		if think := strings.TrimSpace(p.Text); think != "" {
			return newThoughtItem(think, fallbackAt, maxTraceBodyBytes), true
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
		at, dur := fallbackAt, int64(0)
		if p.State.Time.Start > 0 {
			at = time.UnixMilli(p.State.Time.Start).UTC()
			if p.State.Time.End >= p.State.Time.Start {
				dur = p.State.Time.End - p.State.Time.Start
			}
		}
		it := newToolItem(p.CallID, name, summary, formatToolInput(name, args, string(p.State.Input)), st, at)
		it.Output = clipTraceBody(cmp.Or(p.State.Output, p.State.Error), maxTraceBodyBytes)
		it.Duration = dur
		return it, true
	}
	return TraceItem{}, false
}

func buildOpenCodeTurns(ctx context.Context, msgs []openCodeMsgRow, partsByMsg map[string][]openCodePartPayload, strict bool) ([]Turn, error) {
	ts := newTraceStream()
	for _, mr := range msgs {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		var m openCodeMessage
		if err := json.Unmarshal(mr.data, &m); err != nil {
			if strict {
				return nil, fmt.Errorf("%w: opencode message: %v", ErrMalformedRecord, err)
			}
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
				if p.Type == "text" {
					if t := strings.TrimSpace(p.Text); t != "" {
						textParts = append(textParts, t)
					}
				}
			}
			ts.addMessage("user", cmp.Or(strings.Join(textParts, "\n"), strings.TrimSpace(m.Text)), at, "", nil)
			continue
		}
		model := m.modelName()
		tok := tokensPtr(m.normTokens())
		var textParts []string
		flushText := func() {
			if len(textParts) > 0 {
				ts.addMessage("assistant", strings.Join(textParts, "\n"), at, model, tok)
				textParts, tok = nil, nil
			}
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
			if inline := m.inlineText(true); inline != "" {
				ts.addMessage("assistant", inline, at, model, tok)
				tok = nil
			}
		}
		if msg := m.failure(mr.role); msg != "" {
			ts.settleRunning()
			ts.addMessage("error", msg, at, model, tok)
		}
	}
	return ts.finish(), nil
}

type sqlQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func loadOpenCodeHistory(ctx context.Context, q sqlQueryer, id string, v2, strict bool, h hash.Hash) ([]Turn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	msgQuery, partQuery := openCodeHistoryQueries(v2)
	if h != nil {
		ver := byte(1)
		if v2 {
			ver = 2
		}
		_, _ = h.Write([]byte{ver})
	}
	rows, err := q.QueryContext(ctx, msgQuery, id)
	if err != nil {
		return nil, err
	}
	var msgs []openCodeMsgRow
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		var r openCodeMsgRow
		if err := rows.Scan(&r.id, &r.role, &r.created, &r.data); err != nil {
			rows.Close()
			return nil, err
		}
		if h != nil {
			writeLenPrefixedString(h, r.id)
			writeLenPrefixedString(h, r.role)
			writeUint64Hash(h, uint64(r.created))
			writeLenPrefixed(h, r.data)
		}
		r.data = bytes.Clone(r.data)
		msgs = append(msgs, r)
	}
	rowsErr := rows.Err()
	rows.Close()
	if rowsErr != nil {
		return nil, rowsErr
	}
	if h != nil {
		_, _ = h.Write([]byte{0xff})
	}
	partsByMsg := map[string][]openCodePartPayload{}
	pRows, err := q.QueryContext(ctx, partQuery, id)
	if err != nil {
		if strict {
			return nil, err
		}
		return buildOpenCodeTurns(ctx, msgs, partsByMsg, false)
	}
	for pRows.Next() {
		if err := ctx.Err(); err != nil {
			pRows.Close()
			return nil, err
		}
		mid, pType, pData, p, err := scanOpenCodePart(pRows, v2, true)
		if err != nil {
			if strict {
				pRows.Close()
				return nil, err
			}
			continue
		}
		if h != nil {
			writeLenPrefixedString(h, mid)
			writeLenPrefixedString(h, pType)
			writeLenPrefixed(h, pData)
		}
		if !p.Synthetic {
			partsByMsg[mid] = append(partsByMsg[mid], p)
		}
	}
	pErr := pRows.Err()
	pRows.Close()
	if strict && pErr != nil {
		return nil, pErr
	}
	return buildOpenCodeTurns(ctx, msgs, partsByMsg, strict)
}

func readOpenCodeTrace(database, id string, v2 bool, limit int) []Turn {
	db, err := openDatabase(database)
	if err != nil {
		return nil
	}
	defer db.Close()
	turns, err := loadOpenCodeHistory(context.Background(), db, id, v2, false, nil)
	if err != nil {
		turns, _ = loadOpenCodeHistory(context.Background(), db, id, !v2, false, nil)
	}
	if limit > 0 && len(turns) > limit {
		return turns[len(turns)-limit:]
	}
	return turns
}

func capTraceItems(items []TraceItem, maxN int) []TraceItem {
	if len(items) <= maxN {
		return items
	}
	return append([]TraceItem(nil), items[len(items)-maxN:]...)
}
