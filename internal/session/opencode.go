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
			if rows.Scan(&s.ID, &s.Dir, &s.Title, &model, &cost, &s.InTok, &s.OutTok, &s.CacheReadT, &s.CacheWriteT, &updated) != nil || seen[s.ID] {
				continue
			}
			s.Model, s.Cost, s.HasCost, s.Last = opencodeModel(model), cost.Float64, cost.Valid, opencodeTime(updated)
			seen[s.ID], byID[s.ID] = true, len(out)
			out = append(out, s)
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
				if rows.Scan(&id, &input, &cache, &created) == nil {
					if i, ok := byID[id]; ok {
						out[i].CtxTok = int(input.Int64 + cache.Int64)
					}
				}
			}
			rows.Close()
		}
		for i := start; i < len(out); i++ {
			out[i].File = ensureOpencodeSidecar(db, out[i])
		}
		role := "json_extract(data,'$.role')"
		if table.message == "session_message" {
			role = "type"
		}
		rows, err = db.Query(`SELECT session_id, MAX(COALESCE(json_extract(data,'$.time.completed'), time_created))
			FROM ` + table.message + ` WHERE ` + role + ` IN ('user','assistant') GROUP BY session_id`)
		if err != nil {
			axlog.Printf("opencode activity: %v", err)
			continue
		}
		for rows.Next() {
			var id string
			var stamp sql.NullInt64
			if err := rows.Scan(&id, &stamp); err != nil {
				axlog.Printf("opencode activity: %v", err)
			} else if i, ok := byID[id]; ok && stamp.Valid {
				out[i].Last = opencodeTime(stamp)
			}
		}
		if err := rows.Err(); err != nil {
			axlog.Printf("opencode activity: %v", err)
		}
		rows.Close()
	}
	return out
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

func ensureOpencodeSidecar(db *sql.DB, s Session) string {
	key := sha256.Sum256([]byte(s.Database + "\x00" + s.ID))
	path := filepath.Join(opencodeSidecarDir(), fmt.Sprintf("%x.txt", key))
	if st, err := os.Stat(path); err == nil && !s.Last.After(st.ModTime()) {
		return path
	}
	query := `SELECT json_extract(data,'$.text') FROM part WHERE session_id=? AND json_extract(data,'$.type')='text' ORDER BY time_created`
	if s.Isolated {
		query = `SELECT text FROM (
			SELECT json_extract(data,'$.text') AS text, seq, -1 AS ordinal FROM session_message WHERE session_id=?1 AND type='user'
			UNION ALL SELECT json_extract(p.data,'$.text'), m.seq, p.ordinal FROM session_part p JOIN session_message m ON m.id=p.message_id
			WHERE p.session_id=?1 AND p.type='text') ORDER BY seq, ordinal`
	}
	rows, err := db.Query(query, s.ID)
	if err != nil {
		return ""
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var text sql.NullString
		if rows.Scan(&text) == nil && strings.TrimSpace(text.String) != "" {
			b.WriteString(strings.TrimSpace(text.String))
			b.WriteString("\n\n")
		}
	}
	if rows.Err() != nil || os.MkdirAll(opencodeSidecarDir(), 0o700) != nil {
		return ""
	}
	if axdir.WriteFileAtomic(path, []byte(b.String()), 0o600) != nil {
		return ""
	}
	return path
}
