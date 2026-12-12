package session

import (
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
	Type      string `json:"type"`
	CreatedAt string `json:"created_at"`
	Content   string `json:"content"`
	Model     string `json:"model"`
	Input     int    `json:"input_tokens"`
	Output    int    `json:"output_tokens"`
	CacheRead int    `json:"cache_read_tokens"`
}

func (r antigravityRecord) turn() NormTurn {
	role := ""
	switch r.Type {
	case "USER_INPUT":
		role = "user"
	case "PLANNER_RESPONSE":
		role = "assistant"
	default:
		return NormTurn{}
	}
	return NormTurn{Role: role, Model: r.Model, Ts: r.CreatedAt, Text: strings.TrimSpace(r.Content),
		Tokens: NormTokens{In: r.Input, Out: r.Output, CacheRead: r.CacheRead}}
}

func parseAntigravity(path string) *Session {
	return parseRecords(path, func(s *Session, r *antigravityRecord) {
		s.UsageIncomplete = s.UsageIncomplete || r.Imported.UsageUnknown
		s.recordTime(r.CreatedAt)
		if r.Type == "USER_INPUT" && s.Title == "" {
			s.Title = strings.TrimSpace(r.Content)
		}
		if r.Type == "PLANNER_RESPONSE" {
			if r.Model != "" {
				s.Model = r.Model
			}
			s.InTok += r.Input
			s.OutTok += r.Output
			s.CacheReadT += r.CacheRead
			if r.Input+r.CacheRead > 0 {
				s.CtxTok = r.Input + r.CacheRead
			}
		}
	})
}

func indexAntigravity(path string, transcript func(string) *Session) []Session {
	if _, err := os.Stat(path); err != nil {
		return nil
	}
	db, err := openDatabase(path)
	if err != nil {
		axlog.Printf("antigravity index: %v", err)
		return nil
	}
	defer db.Close()
	rows, err := db.Query(`SELECT conversation_id, title, preview, workspace_uris, last_modified_time, parent_conversation_id
		FROM conversation_summaries ORDER BY last_modified_time DESC`)
	if err != nil {
		axlog.Printf("antigravity index: %v", err)
		return nil
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		var id, title, preview, workspaces, modified, parent string
		if err := rows.Scan(&id, &title, &preview, &workspaces, &modified, &parent); err != nil {
			axlog.Printf("antigravity summary: %v", err)
			continue
		}
		if axdir.ValidateSessionID(id) != nil {
			continue
		}
		s := Session{}
		for _, name := range []string{"transcript_full.jsonl", "transcript.jsonl"} {
			file := filepath.Join(filepath.Dir(path), "brain", id, ".system_generated", "logs", name)
			if parsed := transcript(file); parsed != nil {
				s = *parsed
				break
			}
		}
		s.ID, s.Parent, s.Dir, s.Database = id, parent, antigravityWorkspace(workspaces), path
		if title != "" {
			s.Title = title
		} else if s.Title == "" {
			s.Title = preview
		}
		if s.Last.IsZero() {
			for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999-07:00"} {
				if t, err := time.Parse(layout, modified); err == nil {
					s.Last = t
					break
				}
			}
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		axlog.Printf("antigravity summaries: %v", err)
	}
	byID := make(map[string]*Session, len(out))
	for i := range out {
		byID[out[i].ID] = &out[i]
	}
	if rows, err := db.Query(`SELECT conversation_id FROM conversation_summaries WHERE nesting_depth > 0`); err == nil {
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				axlog.Printf("antigravity subagent: %v", err)
			} else if s := byID[id]; s != nil {
				s.Subagent = true
			}
		}
		if err := rows.Err(); err != nil {
			axlog.Printf("antigravity subagents: %v", err)
		}
		rows.Close()
	} else {
		axlog.Printf("antigravity subagent metadata unavailable: %v", err)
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
	return out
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
