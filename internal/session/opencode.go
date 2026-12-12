package session

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axlog"
	_ "modernc.org/sqlite"
)

func opencodeSidecarDir() string {
	return axdir.StatePath("opencode")
}

func openDatabase(path string) (*sql.DB, error) {
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "mode=ro", OmitHost: true}
	return sql.Open("sqlite", uri.String())
}

func indexOpencode(dbPath string) []Session {
	db, err := openDatabase(dbPath)
	if err != nil {
		return nil
	}
	defer db.Close()

	var out []Session
	seen := map[string]bool{}
	for _, table := range []struct{ session, message string }{{"session_v2", "session_message"}, {"session", "message"}} {
		rows, err := db.Query(`SELECT id, COALESCE(directory,''), COALESCE(title,''), COALESCE(model,''), cost,
			COALESCE(tokens_input,0), COALESCE(tokens_output,0), COALESCE(tokens_cache_read,0), COALESCE(tokens_cache_write,0), time_updated
			FROM ` + table.session + ` ORDER BY time_updated DESC`)
		if err != nil {
			continue
		}
		start := len(out)
		byID := map[string]int{}
		for rows.Next() {
			s := Session{Database: dbPath, Isolated: table.session == "session_v2"}
			var model string
			var cost sql.NullFloat64
			var updated sql.NullInt64
			if err := rows.Scan(&s.ID, &s.Dir, &s.Title, &model, &cost, &s.InTok, &s.OutTok, &s.CacheReadT, &s.CacheWriteT, &updated); err != nil {
				axlog.Printf("opencode session scan: %v", err)
				continue
			}
			if seen[s.ID] || axdir.ValidateSessionID(s.ID) != nil {
				continue
			}
			s.Model, s.Cost, s.HasCost, s.Last = opencodeModel(model), cost.Float64, cost.Valid, opencodeTime(updated)
			seen[s.ID], byID[s.ID] = true, len(out)
			out = append(out, s)
		}
		if err := rows.Err(); err != nil {
			axlog.Printf("opencode index: %v", err)
			rows.Close()
			for id := range byID {
				delete(seen, id)
			}
			out = out[:start]
			continue
		}
		rows.Close()
		if rows, err := db.Query(`SELECT id, parent_id FROM ` + table.session + ` WHERE parent_id IS NOT NULL AND parent_id != ''`); err == nil {
			for rows.Next() {
				var id, parent string
				if err := rows.Scan(&id, &parent); err != nil {
					axlog.Printf("opencode parent: %v", err)
				} else if i, ok := byID[id]; ok {
					out[i].Parent, out[i].Subagent = parent, true
				}
			}
			if err := rows.Err(); err != nil {
				axlog.Printf("opencode parents: %v", err)
			}
			rows.Close()
		} else {
			axlog.Printf("opencode parent metadata unavailable: %v", err)
		}
		if rows, err := db.Query(`SELECT session_id, json_extract(data,'$.tokens.input'),
			json_extract(data,'$.tokens.cache.read'), MAX(time_created) FROM ` + table.message + `
			WHERE json_extract(data,'$.tokens') IS NOT NULL GROUP BY session_id`); err == nil {
			for rows.Next() {
				var id string
				var input, cache, created sql.NullInt64
				if err := rows.Scan(&id, &input, &cache, &created); err != nil {
					axlog.Printf("opencode context scan: %v", err)
				} else if i, ok := byID[id]; ok {
					out[i].CtxTok = int(input.Int64 + cache.Int64)
				}
			}
			if err := rows.Err(); err != nil {
				axlog.Printf("opencode context: %v", err)
			}
			rows.Close()
		}
		activity := make([]time.Time, len(out)-start)
		role := "json_extract(data,'$.role')"
		if table.message == "session_message" {
			role = "type"
		}
		rows, err = db.Query(`SELECT session_id, MAX(COALESCE(json_extract(data,'$.time.completed'), time_created))
			FROM ` + table.message + ` WHERE ` + role + ` IN ('user','assistant') GROUP BY session_id`)
		if err != nil {
			axlog.Printf("opencode activity: %v", err)
		} else {
			for rows.Next() {
				var id string
				var stamp sql.NullInt64
				if err := rows.Scan(&id, &stamp); err != nil {
					axlog.Printf("opencode activity: %v", err)
				} else if i, ok := byID[id]; ok && stamp.Valid {
					activity[i-start] = opencodeTime(stamp)
				}
			}
			if err := rows.Err(); err != nil {
				axlog.Printf("opencode activity: %v", err)
			}
			rows.Close()
		}
		if table.session == "session_v2" {
			openCodeExecutionTimes(db, out, byID)
		}
		for i := start; i < len(out); i++ {
			fresh := out[i].Last
			if at := activity[i-start]; !at.IsZero() {
				out[i].Last = at
				if at.After(fresh) {
					fresh = at
				}
			}
			out[i].File = ensureOpencodeSidecar(db, out[i], fresh)
		}
	}
	return out
}

// A busy/idle transition belongs to a conversation, not to the lifetime of
// the shared server. It must not make a closed Session live or reorder history.
func openCodeExecutionTimes(db *sql.DB, sessions []Session, byID map[string]int) {
	rows, err := db.Query(`SELECT id, time_busy, time_idle FROM session_v2`)
	if err != nil {
		return // older v2 databases predate execution timestamps
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var busy, idle sql.NullInt64
		if err := rows.Scan(&id, &busy, &idle); err != nil {
			axlog.Printf("opencode execution: %v", err)
		} else if i, ok := byID[id]; ok {
			sessions[i].recordTurn("working", opencodeTime(busy))
			sessions[i].recordTurn("stop", opencodeTime(idle))
		}
	}
	if err := rows.Err(); err != nil {
		axlog.Printf("opencode execution: %v", err)
	}
}

func opencodeTime(value sql.NullInt64) time.Time {
	if !value.Valid {
		return time.Time{}
	}
	return time.UnixMilli(value.Int64)
}

func opencodeModel(j string) string {
	var m struct {
		ID string `json:"id"`
	}
	json.Unmarshal([]byte(j), &m)
	return m.ID
}

func ensureOpencodeSidecar(db *sql.DB, s Session, fresh time.Time) string {
	key := sha256.Sum256([]byte("messages-v2\x00" + s.Database + "\x00" + s.ID))
	path := filepath.Join(opencodeSidecarDir(), fmt.Sprintf("%x.txt", key))
	if st, err := os.Stat(path); err == nil && !fresh.IsZero() && fresh.Equal(st.ModTime()) {
		return path
	}
	var b strings.Builder
	write := func(text string) {
		if text = strings.TrimSpace(text); text != "" {
			b.WriteString(text)
			b.WriteString("\n\n")
		}
	}
	if s.Isolated {
		turns, _, err := readOpenCodeMessages(db, s.ID, true, 0, true)
		if err != nil {
			axlog.Printf("opencode text: %v", err)
			return ""
		}
		for _, turn := range turns {
			write(turn.Text)
		}
	} else {
		// Older v1 stores can have plain text parts without a parent message.
		rows, err := db.Query(`SELECT json_extract(data,'$.text') FROM part WHERE session_id=? AND json_extract(data,'$.type')='text' AND NOT COALESCE(json_extract(data,'$.synthetic'),0) ORDER BY time_created`, s.ID)
		if err != nil {
			return ""
		}
		defer rows.Close()
		for rows.Next() {
			var text sql.NullString
			if err := rows.Scan(&text); err != nil {
				axlog.Printf("opencode text: %v", err)
				return ""
			}
			write(text.String)
		}
		if err := rows.Err(); err != nil {
			axlog.Printf("opencode text: %v", err)
			return ""
		}
	}
	if os.MkdirAll(opencodeSidecarDir(), 0o700) != nil {
		return ""
	}
	if axdir.WriteFileAtomic(path, []byte(b.String()), 0o600) != nil {
		return ""
	}
	if !fresh.IsZero() {
		if err := os.Chtimes(path, fresh, fresh); err != nil {
			axlog.Printf("opencode cache timestamp: %v", err)
		}
	}
	return path
}
