package session

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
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
	abs, err := filepath.Abs(path)
	if err == nil {
		path = abs
	}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "mode=ro&_pragma=busy_timeout(5000)", OmitHost: true}
	return sql.Open("sqlite", uri.String())
}

func indexOpencodeCached(dbPath string, cached dbCacheEntry) ([]Session, dbCacheEntry, bool) {
	dbMTime, dbSize, walMTime, walSize, ok := dbFileStamp(dbPath)
	if !ok {
		return nil, dbCacheEntry{}, false
	}
	if cached.DBMTime == dbMTime && cached.DBSize == dbSize && cached.WALMTime == walMTime && cached.WALSize == walSize && cached.Sessions != nil {
		sidecarsOK := true
		for _, s := range cached.Sessions {
			if s.File != "" {
				if _, err := os.Stat(s.File); err != nil {
					sidecarsOK = false
					break
				}
			}
		}
		if sidecarsOK {
			return slices.Clone(cached.Sessions), cached, false
		}
	}
	sessions := indexOpencode(dbPath)
	if sessions == nil {
		sessions = []Session{}
	}
	entry := dbCacheEntry{
		DBMTime: dbMTime, DBSize: dbSize, WALMTime: walMTime, WALSize: walSize,
		Sessions: slices.Clone(sessions),
	}
	return sessions, entry, true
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
		const columns = `SELECT id, COALESCE(directory,''), COALESCE(title,''), COALESCE(model,''), cost,
			COALESCE(tokens_input,0), COALESCE(tokens_output,0), COALESCE(tokens_cache_read,0), COALESCE(tokens_cache_write,0), `
		from := ` FROM ` + table.session + ` ORDER BY time_updated DESC`
		rows, err := db.Query(columns + `COALESCE(NULLIF(time_updated,0), time_created)` + from)
		if err != nil { // Older stores may not expose time_created.
			rows, err = db.Query(columns + `time_updated` + from)
		}
		if err != nil {
			if !strings.Contains(err.Error(), "no such table") {
				axlog.Printf("index opencode %s (%s): %v", dbPath, table.session, err)
			}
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
			s.Title = clipIndexedTitle(s.Title)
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
		if rows, err := db.Query(`SELECT session_id, used, model, time_created FROM (
			SELECT session_id,
				COALESCE(NULLIF(json_extract(data,'$.tokens.total'),0),
					COALESCE(json_extract(data,'$.tokens.input'),0) + COALESCE(json_extract(data,'$.tokens.output'),0) +
					COALESCE(json_extract(data,'$.tokens.cache.read'),0) + COALESCE(json_extract(data,'$.tokens.cache.write'),0)) AS used,
				COALESCE(json_extract(data,'$.modelID'),json_extract(data,'$.model.id')) AS model,
				time_created,
				ROW_NUMBER() OVER (PARTITION BY session_id ORDER BY time_created DESC, rowid DESC) AS rn
			FROM ` + table.message + `
			WHERE json_extract(data,'$.tokens') IS NOT NULL
		) WHERE rn = 1`); err == nil {
			for rows.Next() {
				var id string
				var used, created sql.NullInt64
				var model sql.NullString
				if err := rows.Scan(&id, &used, &model, &created); err != nil {
					axlog.Printf("opencode context scan: %v", err)
				} else if i, ok := byID[id]; ok {
					if out[i].Model == "" {
						out[i].Model = model.String
					}
					if model.String == "" || model.String == out[i].Model {
						out[i].CtxTok = int(used.Int64)
					}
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
		rows, err = db.Query(`SELECT session_id, speaker, finish, completed, failed, stamp FROM (
			SELECT session_id,
				` + role + ` AS speaker,
				COALESCE(json_extract(data,'$.finish'),'') AS finish,
				json_extract(data,'$.time.completed') AS completed,
				json_extract(data,'$.error') IS NOT NULL AS failed,
				COALESCE(NULLIF(json_extract(data,'$.time.completed'),0), time_created) AS stamp,
				ROW_NUMBER() OVER (PARTITION BY session_id ORDER BY COALESCE(NULLIF(json_extract(data,'$.time.completed'),0), time_created) DESC, rowid DESC) AS rn
			FROM ` + table.message + `
			WHERE ` + role + ` IN ('user','assistant')
		) WHERE rn = 1`)
		if err != nil {
			axlog.Printf("opencode activity: %v", err)
		} else {
			for rows.Next() {
				var id, speaker, finish string
				var completed, stamp sql.NullInt64
				var failed bool
				if err := rows.Scan(&id, &speaker, &finish, &completed, &failed, &stamp); err != nil {
					axlog.Printf("opencode activity: %v", err)
				} else if i, ok := byID[id]; ok && stamp.Valid {
					at := opencodeTime(stamp)
					activity[i-start] = at
					switch {
					case speaker == "assistant" && (failed || finish == "error"):
						out[i].recordTurn("stop", at)
					case speaker == "user" || finish == "tool-calls":
						out[i].recordTurn("working", at)
					case completed.Valid && finish != "":
						out[i].recordTurn("stop", at)
					}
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
			if out[i].TurnState == "stop" && out[i].TurnAt.After(fresh) {
				fresh = out[i].TurnAt
			}
			out[i].File = ensureOpencodeSidecar(db, out[i], fresh)
		}
	}
	return out
}

// A busy/idle transition belongs to a conversation, not to the lifetime of
// the shared server. It must not make a closed Session live or reorder history.
func openCodeExecutionTimes(db *sql.DB, sessions []Session, byID map[string]int) {
	// Some v2 stores record failure only in the idle event, without a
	// completed assistant or session_v2.time_idle.
	if rows, err := db.Query(`SELECT session_id, MAX(time_created) FROM session_message
		WHERE type='idle' AND json_extract(data,'$.outcome')='failed' GROUP BY session_id`); err == nil {
		for rows.Next() {
			var id string
			var at sql.NullInt64
			if err := rows.Scan(&id, &at); err != nil {
				axlog.Printf("opencode failed turn: %v", err)
			} else if i, ok := byID[id]; ok {
				sessions[i].recordTurn("stop", opencodeTime(at))
			}
		}
		rows.Close()
	}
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
	if !value.Valid || value.Int64 <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(value.Int64)
}

func opencodeModel(j string) string {
	var m struct {
		ID      string `json:"id"`
		ModelID string `json:"modelID"`
	}
	if json.Unmarshal([]byte(j), &m) == nil {
		if m.ID != "" {
			return m.ID
		}
		return m.ModelID
	}
	var id string
	if json.Unmarshal([]byte(j), &id) == nil {
		return id
	}
	if !strings.ContainsAny(j, "{}[]\" \t\r\n") {
		return j
	}
	return ""
}

func ensureOpencodeSidecar(db *sql.DB, s Session, fresh time.Time) string {
	key := sha256.Sum256([]byte("messages-v3\x00" + s.Database + "\x00" + s.ID))
	path := filepath.Join(opencodeSidecarDir(), fmt.Sprintf("%x.txt", key))
	if st, err := os.Stat(path); err == nil && !fresh.IsZero() && fresh.Truncate(time.Millisecond).Equal(st.ModTime().Truncate(time.Millisecond)) {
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
			if turn.Role == "error" {
				write("Request failed: " + turn.Text)
			} else {
				write(turn.Text)
			}
		}
	} else {
		// Older v1 stores can have plain text parts without a parent message.
		rows, err := db.Query(`SELECT json_extract(data,'$.text'), NULL, time_created FROM part
			WHERE session_id=? AND json_extract(data,'$.type')='text' AND NOT COALESCE(json_extract(data,'$.synthetic'),0)
			UNION ALL SELECT NULL, data, COALESCE(json_extract(data,'$.time.completed'),time_created) FROM message
			WHERE session_id=? AND json_extract(data,'$.role')='assistant' AND
			(json_extract(data,'$.error') IS NOT NULL OR json_extract(data,'$.finish')='error') ORDER BY 3`, s.ID, s.ID)
		if err != nil {
			return ""
		}
		defer rows.Close()
		for rows.Next() {
			var text sql.NullString
			var data []byte
			var stamp sql.NullInt64
			if err := rows.Scan(&text, &data, &stamp); err != nil {
				axlog.Printf("opencode text: %v", err)
				return ""
			}
			if data == nil {
				write(text.String)
			} else {
				var m openCodeMessage
				if json.Unmarshal(data, &m) == nil {
					if msg := m.failure("assistant"); msg != "" {
						write("Request failed: " + msg)
					}
				}
			}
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
