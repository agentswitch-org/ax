package session

import (
	"cmp"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axlog"
)

type antigravityRecord struct {
	conversionRecord
	Status    string          `json:"status"`
	Error     json.RawMessage `json:"error"`
	Source    string          `json:"source"`
	Type      string          `json:"type"`
	CreatedAt string          `json:"created_at"`
	Content   string          `json:"content"`
	Model     string          `json:"model"`
	Input     int             `json:"input_tokens"`
	Output    int             `json:"output_tokens"`
	CacheRead int             `json:"cache_read_tokens"`
}

// The CLI wraps explicit user messages with local time, editor context and
// settings changes. Strip only the complete native envelope, not literal tags
// in a prompt, a converted transcript or the assistant's response.
func (r antigravityRecord) text() string {
	text := strings.TrimSpace(r.Content)
	if r.Type != "USER_INPUT" || r.Source != "USER_EXPLICIT" {
		return text
	}
	body, ok := strings.CutPrefix(text, "<USER_REQUEST>\n")
	const end = "\n</USER_REQUEST>\n<ADDITIONAL_METADATA>"
	if i := strings.LastIndex(body, end); ok && i >= 0 && strings.Contains(body[i+len(end):], "</ADDITIONAL_METADATA>") {
		return strings.TrimSpace(body[:i])
	}
	return text
}

func (r antigravityRecord) failed() bool {
	switch r.Type {
	case "ERROR_MESSAGE":
		return !strings.EqualFold(r.Status, "ABORTED") && !strings.EqualFold(r.Status, "CANCELLED")
	case "PLANNER_RESPONSE":
		return strings.EqualFold(r.Status, "ERROR") || strings.EqualFold(r.Status, "FAILED")
	}
	return false
}

func (r antigravityRecord) turn() NormTurn {
	role := ""
	switch {
	case r.failed():
		role = "error"
		r.Content = failureText(cmp.Or(decodeRequestError(r.Error).message(), r.Content))
	case r.Type == "USER_INPUT":
		role = "user"
	case r.Type == "PLANNER_RESPONSE":
		role = "assistant"
	default:
		return NormTurn{}
	}
	return NormTurn{Role: role, Model: r.Model, Ts: r.CreatedAt, Text: r.text(),
		Tokens: NormTokens{In: r.Input, Out: r.Output, CacheRead: r.CacheRead}}
}

func parseAntigravity(path string) *Session {
	return parseAntigravityWithState(path, nil).sess
}

func parseAntigravityWithState(path string, prev *cacheEntry) parseResult {
	var offset int64
	var expectedHead uint64
	if prev != nil && prev.ByteOffset > 0 && prev.HeadHash != 0 {
		offset, expectedHead = prev.ByteOffset, prev.HeadHash
	}
	s, endOffset, headHash := parseRecordsWithState(path, offset, expectedHead, func(resumed bool) *Session {
		if resumed && prev != nil {
			base := prev.Sess
			base.File = path
			return &base
		}
		return &Session{File: path}
	}, func(s *Session, r *antigravityRecord) {
		s.UsageIncomplete = s.UsageIncomplete || r.Imported.UsageUnknown
		at := s.recordTime(r.CreatedAt)
		if r.failed() {
			s.recordTurn("stop", at)
		} else if r.Type == "USER_INPUT" || r.Type == "PLANNER_RESPONSE" {
			// A previous failed request must not mask newer summary state.
			s.TurnState, s.TurnAt = "", time.Time{}
		}
		if r.Type == "USER_INPUT" && s.Title == "" {
			s.Title = r.text()
		}
		if r.Type == "PLANNER_RESPONSE" {
			s.setModel(r.Model)
			if r.Model != "" {
				s.Effort = antigravityModelEffort(r.Model)
			}
			s.InTok += r.Input
			s.OutTok += r.Output
			s.CacheReadT += r.CacheRead
			if r.Input+r.CacheRead > 0 {
				s.CtxTok = r.Input + r.CacheRead
			}
		}
	})
	return parseResult{sess: s, byteOffset: endOffset, headHash: headHash}
}

func indexAntigravity(path string, transcript func(string) *Session) []Session {
	sessions, _, _ := indexAntigravityCached(path, dbCacheEntry{}, transcript)
	return sessions
}

func indexAntigravityCached(path string, cached dbCacheEntry, transcript func(string) *Session) ([]Session, dbCacheEntry, bool) {
	dbMTime, dbSize, walMTime, walSize, ok := dbFileStamp(path)
	if !ok {
		return nil, dbCacheEntry{}, false
	}
	var rawRows []agySummaryRow
	var subagents map[string]bool
	updated := false
	if cached.DBMTime == dbMTime && cached.DBSize == dbSize && cached.WALMTime == walMTime && cached.WALSize == walSize && (len(cached.AgyRows) > 0 || cached.AgySubagents != nil) {
		rawRows = cached.AgyRows
		subagents = cached.AgySubagents
	} else {
		db, err := openDatabase(path)
		if err != nil {
			axlog.Printf("antigravity index: %v", err)
			return nil, dbCacheEntry{}, false
		}
		const columns = `SELECT conversation_id, title, preview, workspace_uris, last_modified_time, parent_conversation_id, `
		const summaries = ` FROM conversation_summaries ORDER BY last_modified_time DESC`
		rows, err := db.Query(columns + `COALESCE(status, '')` + summaries)
		if err != nil { // Older stores have no run status.
			rows, err = db.Query(columns + `''` + summaries)
		}
		if err != nil {
			_ = db.Close()
			axlog.Printf("antigravity index: %v", err)
			return nil, dbCacheEntry{}, false
		}
		for rows.Next() {
			var r agySummaryRow
			if err := rows.Scan(&r.ID, &r.Title, &r.Preview, &r.Workspaces, &r.Modified, &r.Parent, &r.Status); err != nil {
				axlog.Printf("antigravity summary: %v", err)
				continue
			}
			if axdir.ValidateSessionID(r.ID) != nil {
				continue
			}
			r.Title = clipIndexedTitle(r.Title)
			r.Preview = clipIndexedTitle(r.Preview)
			rawRows = append(rawRows, r)
		}
		if err := rows.Err(); err != nil {
			axlog.Printf("antigravity summaries: %v", err)
		}
		_ = rows.Close()

		subagents = map[string]bool{}
		if subRows, err := db.Query(`SELECT conversation_id FROM conversation_summaries WHERE nesting_depth > 0`); err == nil {
			for subRows.Next() {
				var id string
				if err := subRows.Scan(&id); err != nil {
					axlog.Printf("antigravity subagent: %v", err)
				} else {
					subagents[id] = true
				}
			}
			if err := subRows.Err(); err != nil {
				axlog.Printf("antigravity subagents: %v", err)
			}
			_ = subRows.Close()
		} else {
			axlog.Printf("antigravity subagent metadata unavailable: %v", err)
		}
		// Release the SQLite handle before walking transcript files on disk.
		_ = db.Close()
		updated = true
	}

	out := make([]Session, 0, len(rawRows))
	for _, r := range rawRows {
		s := Session{}
		for _, name := range []string{"transcript_full.jsonl", "transcript.jsonl"} {
			file := filepath.Join(filepath.Dir(path), "brain", r.ID, ".system_generated", "logs", name)
			if parsed := transcript(file); parsed != nil {
				s = *parsed
				break
			}
		}
		s.ID, s.Parent, s.Dir, s.Database = r.ID, r.Parent, antigravityWorkspace(r.Workspaces), path
		s.Subagent = subagents[r.ID]
		if s.Effort == "" && s.Model != "" {
			s.Effort = antigravityModelEffort(s.Model)
		}
		if r.Title != "" {
			s.Title = r.Title
		} else if s.Title == "" {
			s.Title = r.Preview
		}
		stamp := parseTime(r.Modified)
		if stamp.IsZero() {
			stamp, _ = time.Parse("2006-01-02 15:04:05.999999999-07:00", r.Modified)
		}
		if stamp.Year() <= 1 {
			stamp = time.Time{}
		}
		if s.Last.IsZero() {
			s.Last = stamp
		}
		if s.Last.IsZero() && s.TranscriptAt.IsZero() {
			// A new conversation can have a year-one summary and no log yet.
			// Its own directory is a clock; the shared database is not.
			if dir, err := os.Stat(filepath.Join(filepath.Dir(path), "brain", r.ID)); err == nil && dir.IsDir() {
				s.Last = dir.ModTime()
			}
		}
		// agy writes the new user message before updating the summary,
		// and advances last_modified_time only when the turn finishes.
		switch r.Status {
		case "CASCADE_RUN_STATUS_RUNNING":
			if s.TurnState != "stop" || stamp.After(s.TurnAt) {
				s.recordTurn("working", s.Last)
			}
		case "CASCADE_RUN_STATUS_IDLE":
			if !stamp.Before(s.Last) {
				s.recordTurn("stop", stamp)
			}
		}
		out = append(out, s)
	}
	byID := make(map[string]*Session, len(out))
	for i := range out {
		byID[out[i].ID] = &out[i]
	}
	resolved := make(map[*Session]bool, len(out))
	var chain []*Session
	for i := range out {
		chain = chain[:0]
		s := &out[i]
		for s != nil && s.Dir == "" && !resolved[s] {
			chain = append(chain, s)
			resolved[s] = true
			s = byID[s.Parent]
		}
		if s != nil {
			for _, child := range chain {
				child.Dir = s.Dir
			}
		}
	}
	entry := dbCacheEntry{
		DBMTime: dbMTime, DBSize: dbSize, WALMTime: walMTime, WALSize: walSize,
		AgyRows: rawRows, AgySubagents: subagents,
	}
	return out, entry, updated
}

func antigravityModelEffort(model string) string {
	for _, tier := range []string{"minimal", "low", "medium", "high", "xhigh"} {
		if base, ok := strings.CutSuffix(model, "-"+tier); ok && base != "" {
			return tier
		}
	}
	return ""
}

func antigravityWorkspace(raw string) string {
	var uris []string
	json.Unmarshal([]byte(raw), &uris)
	for _, raw := range uris {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "file" || (u.Host != "" && u.Host != "localhost") {
			continue
		}
		path := u.Path
		if len(path) >= 3 && path[0] == '/' && path[2] == ':' {
			path = path[1:]
		}
		if path != "" {
			return filepath.FromSlash(path)
		}
	}
	return ""
}
