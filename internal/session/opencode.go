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

func opencodeSidecarDir() string { return axdir.StatePath("opencode") }

func openDatabase(path string) (*sql.DB, error) {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "mode=ro&_pragma=busy_timeout(5000)", OmitHost: true}
	return sql.Open("sqlite", uri.String())
}

func querySQLRows(db *sql.DB, query, logLabel string, scan func(*sql.Rows) error, args ...any) error {
	rows, err := db.Query(query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil && logLabel != "" {
			axlog.Printf("%s: %v", logLabel, err)
		}
	}
	if err := rows.Err(); err != nil {
		if logLabel != "" {
			axlog.Printf("%s: %v", logLabel, err)
		}
		return err
	}
	return nil
}

func scanOpenCodePart(rows *sql.Rows, v2, withMsgID bool) (mid, pType string, pData []byte, p openCodePartPayload, err error) {
	switch {
	case withMsgID && v2:
		err = rows.Scan(&mid, &pType, &pData)
	case withMsgID:
		err = rows.Scan(&mid, &pData)
	case v2:
		err = rows.Scan(&pType, &pData)
	default:
		err = rows.Scan(&pData)
	}
	if err != nil {
		return
	}
	if err = json.Unmarshal(pData, &p); err != nil {
		err = fmt.Errorf("%w: opencode part: %v", ErrMalformedRecord, err)
		return
	}
	if p.Type == "" {
		p.Type = pType
	}
	return
}

func indexOpencodeCached(dbPath string, cached dbCacheEntry) ([]Session, dbCacheEntry, bool) {
	stamp := dbFileStamp(dbPath)
	if !stamp.DB.Valid {
		return nil, dbCacheEntry{}, false
	}
	if stamp.Settled && cached.Stamp == stamp && cached.Sessions != nil && len(cached.OpenCodeUpdated) == len(cached.Sessions) {
		sidecarsOK := true
		for _, s := range cached.Sessions {
			if s.File != "" {
				if st, err := axdir.StatPath(s.File); err != nil || !st.HasCTime || st != cached.OpenCodeSidecars[s.File] {
					sidecarsOK = false
					break
				}
			}
		}
		if sidecarsOK {
			sessions := slices.Clone(cached.Sessions)
			for i, updated := range cached.OpenCodeUpdated {
				sessions[i].openCodeUpdated = updated
			}
			return sessions, cached, false
		}
	}
	// A rewrite can preserve both the database mtime and the Session clock.
	// Only reuse previews by logical clock on ordinary database advances.
	previous := cached.OpenCodeSidecars
	if stamp.DB.MTimeNano() == cached.Stamp.DB.MTimeNano() && stamp.WAL.MTimeNano() == cached.Stamp.WAL.MTimeNano() &&
		(stamp.DB != cached.Stamp.DB || stamp.WAL != cached.Stamp.WAL || !stamp.DB.HasCTime) {
		previous = nil
	}
	sessions := readOpencodeIndex(dbPath, previous)
	if sessions == nil {
		sessions = []Session{}
	}
	entry := dbCacheEntry{Stamp: stamp, Sessions: slices.Clone(sessions)}
	entry.OpenCodeUpdated = make([]int64, len(sessions))
	entry.OpenCodeSidecars = make(map[string]axdir.FileStamp, len(sessions))
	for i := range sessions {
		entry.OpenCodeUpdated[i] = sessions[i].openCodeUpdated
		if path := sessions[i].File; path != "" {
			if st, err := axdir.StatPath(path); err == nil {
				entry.OpenCodeSidecars[path] = st
			}
		}
	}
	return sessions, entry, true
}

func indexOpencode(dbPath string) []Session {
	return readOpencodeIndex(dbPath, nil)
}

func readOpencodeIndex(dbPath string, previous map[string]axdir.FileStamp) []Session {
	db, err := openDatabase(dbPath)
	if err != nil {
		return nil
	}
	defer db.Close()

	var out []Session
	seen := map[string]bool{}
	for _, table := range []struct{ session, message string }{{"session_v2", "session_message"}, {"session", "message"}} {
		const columns = `SELECT id, COALESCE(directory,''), COALESCE(title,''), COALESCE(model,''), cost,
			COALESCE(tokens_input,0), COALESCE(tokens_output,0), COALESCE(tokens_cache_read,0), COALESCE(tokens_cache_write,0), COALESCE(time_updated,0), `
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
			if err := rows.Scan(&s.ID, &s.Dir, &s.Title, &model, &cost, &s.InTok, &s.OutTok, &s.CacheReadT, &s.CacheWriteT, &s.openCodeUpdated, &updated); err != nil {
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
		rowsErr := rows.Err()
		rows.Close()
		if rowsErr != nil {
			axlog.Printf("opencode index: %v", rowsErr)
			for id := range byID {
				delete(seen, id)
			}
			out = out[:start]
			continue
		}
		if err := querySQLRows(db, `SELECT id, parent_id FROM `+table.session+` WHERE parent_id IS NOT NULL AND parent_id != ''`, "opencode parent", func(r *sql.Rows) error {
			var id, parent string
			if err := r.Scan(&id, &parent); err != nil {
				return err
			}
			if i, ok := byID[id]; ok {
				out[i].Parent, out[i].Subagent = parent, true
			}
			return nil
		}); err != nil {
			axlog.Printf("opencode parent metadata unavailable: %v", err)
		}
		_ = querySQLRows(db, `SELECT session_id, used, model, time_created FROM (
			SELECT session_id,
				COALESCE(NULLIF(json_extract(data,'$.tokens.total'),0),
					COALESCE(json_extract(data,'$.tokens.input'),0) + COALESCE(json_extract(data,'$.tokens.output'),0) +
					COALESCE(json_extract(data,'$.tokens.cache.read'),0) + COALESCE(json_extract(data,'$.tokens.cache.write'),0)) AS used,
				COALESCE(json_extract(data,'$.modelID'),json_extract(data,'$.model.id')) AS model,
				time_created,
				ROW_NUMBER() OVER (PARTITION BY session_id ORDER BY time_created DESC, rowid DESC) AS rn
			FROM `+table.message+`
			WHERE json_extract(data,'$.tokens') IS NOT NULL
		) WHERE rn = 1`, "opencode context", func(r *sql.Rows) error {
			var id string
			var used, created sql.NullInt64
			var model sql.NullString
			if err := r.Scan(&id, &used, &model, &created); err != nil {
				return err
			}
			if i, ok := byID[id]; ok {
				if out[i].Model == "" {
					out[i].Model = model.String
				}
				if model.String == "" || model.String == out[i].Model {
					out[i].CtxTok = int(used.Int64)
				}
			}
			return nil
		})
		activity := make([]time.Time, len(out)-start)
		role := "json_extract(data,'$.role')"
		if table.message == "session_message" {
			role = "type"
		}
		if err := querySQLRows(db, `SELECT session_id, speaker, finish, completed, failed, stamp FROM (
			SELECT session_id,
				`+role+` AS speaker,
				COALESCE(json_extract(data,'$.finish'),'') AS finish,
				json_extract(data,'$.time.completed') AS completed,
				json_extract(data,'$.error') IS NOT NULL AS failed,
				COALESCE(NULLIF(json_extract(data,'$.time.completed'),0), time_created) AS stamp,
				ROW_NUMBER() OVER (PARTITION BY session_id ORDER BY COALESCE(NULLIF(json_extract(data,'$.time.completed'),0), time_created) DESC, rowid DESC) AS rn
			FROM `+table.message+`
			WHERE `+role+` IN ('user','assistant')
		) WHERE rn = 1`, "opencode activity", func(r *sql.Rows) error {
			var id, speaker, finish string
			var completed, stamp sql.NullInt64
			var failed bool
			if err := r.Scan(&id, &speaker, &finish, &completed, &failed, &stamp); err != nil {
				return err
			}
			if i, ok := byID[id]; ok && stamp.Valid {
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
			return nil
		}); err != nil {
			axlog.Printf("opencode activity: %v", err)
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
			out[i].File = ensureOpencodeSidecar(db, out[i], fresh, previous)
		}
	}
	return out
}

// A busy/idle transition belongs to a conversation, not to the lifetime of
// the shared server. It must not make a closed Session live or reorder history.
func openCodeExecutionTimes(db *sql.DB, sessions []Session, byID map[string]int) {
	// Some v2 stores record failure only in the idle event, without a
	// completed assistant or session_v2.time_idle.
	_ = querySQLRows(db, `SELECT session_id, MAX(time_created) FROM session_message
		WHERE type='idle' AND json_extract(data,'$.outcome')='failed' GROUP BY session_id`, "opencode failed turn", func(r *sql.Rows) error {
		var id string
		var at sql.NullInt64
		if err := r.Scan(&id, &at); err != nil {
			return err
		}
		if i, ok := byID[id]; ok {
			sessions[i].recordTurn("stop", opencodeTime(at))
		}
		return nil
	})
	_ = querySQLRows(db, `SELECT id, time_busy, time_idle FROM session_v2`, "opencode execution", func(r *sql.Rows) error {
		var id string
		var busy, idle sql.NullInt64
		if err := r.Scan(&id, &busy, &idle); err != nil {
			return err
		}
		if i, ok := byID[id]; ok {
			sessions[i].recordTurn("working", opencodeTime(busy))
			sessions[i].recordTurn("stop", opencodeTime(idle))
		}
		return nil
	})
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

func ensureOpencodeSidecar(db *sql.DB, s Session, fresh time.Time, previous map[string]axdir.FileStamp) string {
	key := sha256.Sum256([]byte("messages-v3\x00" + s.Database + "\x00" + s.ID))
	path := filepath.Join(opencodeSidecarDir(), fmt.Sprintf("%x.txt", key))
	if old := previous[path]; old.HasCTime && !fresh.IsZero() && fresh.Truncate(time.Millisecond).Equal(old.MTime().Truncate(time.Millisecond)) {
		if st, err := axdir.StatPath(path); err == nil && st == old {
			return path
		}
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
	if os.MkdirAll(opencodeSidecarDir(), 0o700) != nil || axdir.WriteFileAtomic(path, []byte(b.String()), 0o600) != nil {
		return ""
	}
	if !fresh.IsZero() {
		if err := os.Chtimes(path, fresh, fresh); err != nil {
			axlog.Printf("opencode cache timestamp: %v", err)
		}
	}
	return path
}
