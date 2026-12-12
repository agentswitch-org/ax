package session

import (
	"cmp"
	"encoding/json"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/remap"
)

type Details struct {
	Harness         string    `json:"harness"`
	Store           string    `json:"store,omitempty"`
	ID              string    `json:"id"`
	Dir             string    `json:"dir"`
	Model           string    `json:"model"`
	Title           string    `json:"title"`
	Last            time.Time `json:"last"`
	InTok           int       `json:"in_tok"`
	OutTok          int       `json:"out_tok"`
	CacheReadT      int       `json:"cache_read_tok"`
	CacheWriteT     int       `json:"cache_write_tok"`
	CtxTok          int       `json:"ctx_tok"`
	CtxWindow       int       `json:"ctx_window"`
	Cost            float64   `json:"cost"`
	HasCost         bool      `json:"has_cost"`
	UsageIncomplete bool      `json:"usage_incomplete,omitempty"`
	Name            string    `json:"name,omitempty"`
	Group           string    `json:"group,omitempty"`
	Parent          string    `json:"parent,omitempty"`
	Subagent        bool      `json:"subagent,omitempty"`
	Mode            string    `json:"mode,omitempty"`
	Labels          []string  `json:"labels,omitempty"`
	Archived        bool      `json:"archived,omitempty"`
	ArchivedAt      time.Time `json:"archived_at,omitempty,omitzero"`
}

type Session struct {
	Details
	Host       string
	Database   string
	Isolated   bool
	File       string
	LivePane   string `json:"-"`
	LastOpened time.Time
	Created    time.Time
	Effort     string
	TurnState  string    `json:",omitempty"` // last explicit harness turn signal, not process liveness
	TurnAt     time.Time `json:",omitzero"`
}

func (s *Session) recordTurn(value string, at time.Time) {
	if !at.IsZero() && !at.Before(s.TurnAt) {
		s.TurnState, s.TurnAt = value, at
	}
}

func Key(s Session) string {
	if s.Host == "" {
		return s.ID
	}
	return s.Host + "/" + s.ID
}

func titleText(txt string) string {
	t := strings.TrimSpace(txt)
	if t == "/clear" || t == "/new" || strings.HasPrefix(t, "# AGENTS.md instructions") && strings.Contains(t, "<INSTRUCTIONS>") {
		return ""
	}
	for _, skip := range []string{
		"<local-command-", "Caveat:", "<command-name>", "<command-message>",
		"<system-reminder>", "<task-notification>", "<environment_context>",
	} {
		if strings.HasPrefix(t, skip) {
			return ""
		}
	}
	return t
}

func Index(cfg config.Config) []Session {
	cache := loadIndexCache()
	seenPaths := make(map[string]struct{}, len(cache))
	var changed map[string]cacheEntry
	out := make([]Session, 0, len(cache))
	for _, h := range cfg.Harnesses {
		start := len(out)
		var parents map[string]string
		if h.Format == "pi" {
			parents = make(map[string]string)
		}
		seenID := map[string]struct{ row, store int }{}
		remember := func(file transcriptFile) *Session {
			if file.sess == nil {
				return nil
			}
			seenPaths[file.path] = struct{}{}
			if parents != nil {
				parents[filepath.Clean(file.path)] = file.sess.ID
			}
			if !file.cached {
				if changed == nil {
					changed = make(map[string]cacheEntry, len(cache)+1)
				}
				changed[file.path] = cacheEntry{MTime: file.info.ModTime().UnixNano(), Size: file.info.Size(), Format: h.Format, IDRe: h.IDRe, Sess: *file.sess}
			} else {
				delete(changed, file.path)
			}
			return file.sess
		}
		re, err := regexp.Compile(h.IDRe)
		reOK := err == nil
		var idIdx int
		if reOK {
			idIdx = re.SubexpIndex("id")
		}
		for priority, store := range h.EffectiveStores() {
			add := func(s Session) {
				if axdir.ValidateSessionID(s.ID) != nil {
					return
				}
				if prev, found := seenID[s.ID]; found {
					if prev.store == priority && s.Last.After(out[prev.row].Last) {
						out[prev.row] = inStore(s, h, store)
					}
					return
				}
				seenID[s.ID] = struct{ row, store int }{len(out), priority}
				out = append(out, inStore(s, h, store))
			}
			if store.DB != "" {
				var sessions []Session
				if h.Format == "antigravity" {
					sessions = indexAntigravity(store.DB, func(path string) *Session { return remember(readTranscript(h, path, cache)) })
				} else {
					sessions = indexOpencode(store.DB)
				}
				for _, s := range sessions {
					add(s)
				}
				continue
			}
			if !reOK {
				continue
			}
			for _, file := range transcriptFiles(h, store.Glob, re, idIdx, cache) {
				if s := remember(file); s != nil {
					add(*s)
				}
			}
		}
		if h.Format == "pi" {
			markPiSubagents(out[start:], parents)
		}
	}

	if len(changed) > 0 || len(seenPaths) != len(cache) {
		fresh := changed
		if fresh == nil {
			fresh = make(map[string]cacheEntry, len(seenPaths))
		}
		for path := range seenPaths {
			if _, updated := fresh[path]; !updated {
				fresh[path] = cache[path]
			}
		}
		saveIndexCache(fresh)
	}

	ApplyMetadata(out)

	rm, err := remap.Load()
	if err != nil {
		axlog.Printf("load directory map: %v", err)
	}
	for i := range out {
		if nd, ok := rm[out[i].Dir]; ok {
			out[i].Dir = nd
		}
		out[i].LastOpened = meta.OpenedAt(Key(out[i]))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Last.After(out[j].Last) })
	return out
}

func markPiSubagents(sessions []Session, parents map[string]string) {
	for i := range sessions {
		s := &sessions[i]
		run := filepath.Dir(s.File)
		index, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(run), "run-"))
		if filepath.Base(s.File) != "session.jsonl" || !strings.HasPrefix(filepath.Base(run), "run-") || err != nil || index < 0 {
			continue
		}
		parent := filepath.Dir(filepath.Dir(run)) + ".jsonl"
		if id := parents[parent]; id != "" && id != s.ID {
			s.Parent, s.Subagent = id, true
		}
	}
}

func ApplyMetadata(sessions []Session) {
	md := meta.LoadAll()
	for i := range sessions {
		s := &sessions[i]
		if m, ok := md[s.ID]; ok && s.Host == "" {
			s.ApplyMeta(m)
		}
	}
}

func (s *Session) ApplyMeta(m meta.Meta) {
	s.Name, s.Group, s.Mode = cmp.Or(m.Name, s.Name), m.Group, m.Mode
	s.Effort, s.Labels = m.Effort, m.Labels
	s.Archived, s.ArchivedAt = m.Archived, m.ArchivedAt
}

func inStore(s Session, h config.Harness, store config.Store) Session {
	s.Harness, s.Store = h.Name, store.Label
	s.Dir = config.TranslateCwd(store, s.Dir)
	return s
}

func (s *Session) recordTime(timestamp string) time.Time {
	t := parseTime(timestamp)
	if !t.IsZero() {
		if t.After(s.Last) {
			s.Last = t
		}
		if s.Created.IsZero() || t.Before(s.Created) {
			s.Created = t
		}
	}
	return t
}

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

func extractText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var str string
	if json.Unmarshal(raw, &str) == nil {
		return strings.TrimSpace(str)
	}
	var blocks []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		var text strings.Builder
		for _, b := range blocks {
			if part := strings.TrimSpace(b.Text); part != "" {
				if text.Len() > 0 {
					text.WriteByte('\n')
				}
				text.WriteString(part)
			}
		}
		return text.String()
	}
	return ""
}

type conversionRecord struct {
	Imported struct {
		UsageUnknown bool `json:"usageUnknown"`
	} `json:"axConversion"`
}

type messageRecord struct {
	conversionRecord
	Type      string      `json:"type"`
	ID        string      `json:"id"`
	SessionID string      `json:"sessionId"`
	AgentID   string      `json:"agentId"`
	Sidechain bool        `json:"isSidechain"`
	Cwd       string      `json:"cwd"`
	Name      string      `json:"name"`
	AiTitle   string      `json:"aiTitle"`
	Timestamp string      `json:"timestamp"`
	ModelID   string      `json:"modelId"`
	Message   messageBody `json:"message"`
}

type messageBody struct {
	ID      string          `json:"id"`
	Role    string          `json:"role"`
	Model   string          `json:"model"`
	Content json.RawMessage `json:"content"`
	Usage   struct {
		Input        int `json:"input_tokens"`
		Output       int `json:"output_tokens"`
		CacheRead    int `json:"cache_read_input_tokens"`
		CacheWrite   int `json:"cache_creation_input_tokens"`
		PiInput      int `json:"input"`
		PiOutput     int `json:"output"`
		PiCacheRead  int `json:"cacheRead"`
		PiCacheWrite int `json:"cacheWrite"`
		Cost         struct {
			Total *float64 `json:"total"`
		} `json:"cost"`
	} `json:"usage"`
}

func (m messageBody) tokens(claude bool) NormTokens {
	u := m.Usage
	if claude {
		return NormTokens{In: u.Input, Out: u.Output, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite}
	}
	return NormTokens{In: u.PiInput, Out: u.PiOutput, CacheRead: u.PiCacheRead, CacheWrite: u.PiCacheWrite}
}

func (r messageRecord) role(claude bool) string {
	if claude {
		if r.Type == "user" || r.Type == "assistant" {
			return r.Type
		}
	} else if r.Type == "message" {
		return r.Message.Role
	}
	return ""
}

func parseMessages(path string, claude bool) *Session {
	unknownCost := false
	seen := map[string]bool{}
	var activity time.Time
	s := parseRecords(path, func(s *Session, r *messageRecord) {
		s.UsageIncomplete = s.UsageIncomplete || r.Imported.UsageUnknown
		stamp := s.recordTime(r.Timestamp)
		if claude || r.Type == "session" {
			id := r.SessionID
			if !claude {
				id = r.ID
			}
			if id != "" && !s.Subagent {
				s.ID = id
			}
			s.Dir = cmp.Or(s.Dir, r.Cwd)
		}
		if claude && r.Sidechain {
			s.Subagent, s.Parent = true, cmp.Or(s.Parent, r.SessionID)
			s.ID = cmp.Or(r.AgentID, s.ID)
		}
		if !claude && r.Type == "session_info" {
			s.Name = strings.TrimSpace(strings.Join(strings.FieldsFunc(r.Name, unicode.IsControl), " "))
		}
		if claude && r.AiTitle != "" {
			s.Title = r.AiTitle
		}
		if !claude && r.Type == "model_change" && r.ModelID != "" {
			s.Model = r.ModelID
		}
		m, role := r.Message, r.role(claude)
		text := ""
		if role == "user" {
			text = extractText(m.Content)
		}
		if role != "" && role != "system" && (role != "user" || text == "" || titleText(text) != "") && stamp.After(activity) {
			activity = stamp
		}
		if role == "user" && s.Title == "" {
			s.Title = titleText(text)
		}
		if claude && role != "assistant" || !claude && r.Type != "message" {
			return
		}
		if m.Model != "" && (!claude || !strings.HasPrefix(m.Model, "<")) {
			s.Model = m.Model
		}
		u := m.tokens(claude)
		ctx := u.In + u.CacheRead
		if claude {
			ctx += u.CacheWrite
		}
		if ctx > 0 {
			s.CtxTok = ctx
		}
		if claude && m.ID != "" && seen[m.ID] {
			return
		}
		if claude {
			seen[m.ID] = true
		}
		s.InTok += u.In
		s.OutTok += u.Out
		s.CacheReadT += u.CacheRead
		s.CacheWriteT += u.CacheWrite
		if !claude && role == "assistant" {
			if r.Imported.UsageUnknown || m.Usage.Cost.Total == nil {
				unknownCost = true
			} else {
				s.Cost += *m.Usage.Cost.Total
				s.HasCost = true
			}
		}
	})
	if s != nil {
		if !activity.IsZero() {
			s.Last = activity
		}
		if s.Dir == "" {
			s.Dir = dirFromMangled(path)
		}
		s.HasCost = s.HasCost && !unknownCost
	}
	return s
}

type codexRec struct {
	conversionRecord
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	Payload   struct {
		ID, Cwd, Model, Type, Role string
		ParentThreadID             string          `json:"parent_thread_id"`
		ThreadSource               string          `json:"thread_source"`
		Source                     json.RawMessage `json:"source"`
		Content                    json.RawMessage `json:"content"`
		CtxWindow                  int             `json:"model_context_window"`
		Info                       *struct {
			Total *codexTokUsage `json:"total_token_usage"`
			Last  *codexTokUsage `json:"last_token_usage"`
		} `json:"info"`
	} `json:"payload"`
}

type codexTokUsage struct {
	Input  int `json:"input_tokens"`
	Cached int `json:"cached_input_tokens"`
	Output int `json:"output_tokens"`
}

func parseCodex(path string) *Session {
	var activity time.Time
	s := parseRecords(path, func(s *Session, r *codexRec) {
		s.UsageIncomplete = s.UsageIncomplete || r.Imported.UsageUnknown
		stamp := s.recordTime(r.Timestamp)
		p := r.Payload
		switch r.Type {
		case "session_meta", "turn_context":
			if r.Type == "session_meta" && p.ID != "" {
				s.ID = p.ID
				var source struct {
					Subagent json.RawMessage `json:"subagent"`
				}
				var agent struct {
					ThreadSpawn struct {
						Parent string `json:"parent_thread_id"`
					} `json:"thread_spawn"`
				}
				if json.Unmarshal(p.Source, &source) == nil {
					json.Unmarshal(source.Subagent, &agent)
				}
				s.Parent = cmp.Or(p.ParentThreadID, agent.ThreadSpawn.Parent)
				s.Subagent = s.Parent != "" || p.ThreadSource == "subagent" || len(source.Subagent) > 0 && string(source.Subagent) != "null"
			}
			if r.Type == "turn_context" && p.Model != "" {
				s.Model = p.Model
			}
			s.Dir = cmp.Or(s.Dir, p.Cwd)
		case "event_msg":
			if p.Type == "task_started" && p.CtxWindow > 0 {
				s.CtxWindow = p.CtxWindow
			}
			if p.Type == "token_count" && p.Info != nil {
				if total := p.Info.Total; total != nil {
					s.InTok = max(0, total.Input-total.Cached)
					s.CacheReadT = total.Cached
					s.OutTok = total.Output
				}
				if p.Info.Last != nil {
					s.CtxTok = p.Info.Last.Input
				}
			}
		case "response_item":
			txt := ""
			if p.Type == "message" && p.Role == "user" {
				txt = titleText(extractText(p.Content))
			}
			conversation := p.Type == "message" && (p.Role == "assistant" || p.Role == "user" && txt != "")
			switch p.Type {
			case "function_call", "function_call_output", "custom_tool_call", "custom_tool_call_output", "reasoning":
				conversation = true
			}
			if conversation && stamp.After(activity) {
				activity = stamp
			}
			if s.Title != "" {
				return
			}
			if p.Type == "message" && p.Role == "user" {
				if txt != "" && !strings.HasPrefix(txt, "<") {
					s.Title = txt
				}
			}
		}
	})
	if s != nil && !activity.IsZero() {
		s.Last = activity
	}
	return s
}

func ParseByFormat(format, path string) *Session {
	switch format {
	case "claude", "pi":
		return parseMessages(path, format == "claude")
	case "codex":
		return parseCodex(path)
	case "antigravity":
		return parseAntigravity(path)
	}
	return nil
}

type Turn struct {
	Role string
	Text string
	Time time.Time
}

func RecentText(format, path string, n int, includeTools ...bool) []Turn {
	if n <= 0 {
		return nil
	}
	var turns []Turn
	next := 0
	walkNormTurns(format, path, 0, true, func(record NormTurn) {
		t := Turn{Role: record.Role, Text: record.Text, Time: parseTime(record.Ts)}
		if len(turns) < n {
			turns = append(turns, t)
			return
		}
		turns[next] = t
		next = (next + 1) % n
	}, includeTools...)
	if next == 0 {
		return turns
	}
	ordered := append(make([]Turn, 0, len(turns)), turns[next:]...)
	return append(ordered, turns[:next]...)
}

func FullText(format, path string) string {
	var b strings.Builder
	walkTurns(format, path, func(t Turn) {
		b.WriteString(t.Text)
		b.WriteByte('\n')
	})
	return b.String()
}

func walkTurns(format, path string, emit func(Turn)) {
	walkNormTurns(format, path, 0, true, func(t NormTurn) {
		emit(Turn{Role: t.Role, Text: t.Text, Time: parseTime(t.Ts)})
	})
}

func dirFromMangled(path string) string {
	name := filepath.Base(filepath.Dir(path))
	if !strings.HasPrefix(name, "-") {
		return ""
	}
	return strings.ReplaceAll(name, "-", "/")
}
