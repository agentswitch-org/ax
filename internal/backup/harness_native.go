package backup

import (
	"bufio"
	"bytes"
	"cmp"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
	_ "modernc.org/sqlite"
)

func openSQLite(path, mode string) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(abs), OmitHost: true}
	q := url.Values{"mode": {mode}, "_pragma": {"busy_timeout(5000)"}}
	u.RawQuery = q.Encode()
	return sql.Open("sqlite", u.String())
}

// captureNative extracts the lossless native artifact(s) for any built-in
// harness so same-harness restore preserves branches, exact usage, and native state.
func captureNative(format string, s session.Session) (*NativePayload, error) {
	switch format {
	case "claude", "codex", "pi", "omp":
		if s.File == "" {
			return nil, nil
		}
		raw, err := os.ReadFile(s.File)
		if err != nil {
			return nil, err
		}
		return &NativePayload{
			Format:   format,
			Version:  1,
			Encoding: "files",
			Files: []NativeFile{{
				Path:          filepath.Base(s.File),
				ContentBase64: base64.StdEncoding.EncodeToString(raw),
			}},
		}, nil

	case "grok":
		if s.File == "" {
			return nil, nil
		}
		dir := filepath.Dir(s.File)
		var files []NativeFile
		for _, name := range []string{"summary.json", "updates.jsonl", "usage.json"} {
			raw, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				if os.IsNotExist(err) && name == "usage.json" {
					continue
				}
				return nil, err
			}
			files = append(files, NativeFile{
				Path:          name,
				ContentBase64: base64.StdEncoding.EncodeToString(raw),
			})
		}
		return &NativePayload{
			Format:   "grok",
			Version:  1,
			Encoding: "files",
			Files:    files,
		}, nil

	case "opencode":
		if s.Database == "" {
			return nil, nil
		}
		return captureOpenCodeNative(s)

	case "antigravity":
		if s.Database == "" {
			return nil, nil
		}
		return captureAntigravityNative(s)

	default:
		return nil, nil
	}
}

func captureOpenCodeNative(s session.Session) (*NativePayload, error) {
	db, err := openSQLite(s.Database, "ro")
	if err != nil {
		return nil, err
	}
	defer db.Close()

	// Try v2 schema first when isolated or present, then fall back to v1.
	variant := "opencode-v2"
	tableSpecs := []struct{ name, where string }{
		{"session_v2", "id = ?"},
		{"session_message", "session_id = ?"},
		{"session_part", "session_id = ?"},
	}
	if !s.Isolated {
		variant = "opencode-v1"
		tableSpecs = []struct{ name, where string }{
			{"session", "id = ?"},
			{"message", "session_id = ?"},
			{"part", "session_id = ?"},
		}
	}

	tables, err := dumpSQLiteTables(db, tableSpecs, s.ID)
	if err != nil || len(tables) == 0 || len(tables[0].Rows) == 0 {
		// Try the alternate schema version.
		if variant == "opencode-v2" {
			variant = "opencode-v1"
			tableSpecs = []struct{ name, where string }{
				{"session", "id = ?"},
				{"message", "session_id = ?"},
				{"part", "session_id = ?"},
			}
		} else {
			variant = "opencode-v2"
			tableSpecs = []struct{ name, where string }{
				{"session_v2", "id = ?"},
				{"session_message", "session_id = ?"},
				{"session_part", "session_id = ?"},
			}
		}
		tables, err = dumpSQLiteTables(db, tableSpecs, s.ID)
		if err != nil {
			return nil, err
		}
	}

	return &NativePayload{
		Format:   "opencode",
		Version:  1,
		Encoding: "sqlite",
		SQLite: &NativeSQLite{
			Variant: variant,
			Tables:  tables,
		},
	}, nil
}

func captureAntigravityNative(s session.Session) (*NativePayload, error) {
	db, err := openSQLite(s.Database, "ro")
	if err != nil {
		return nil, err
	}
	tables, err := dumpSQLiteTables(db, []struct{ name, where string }{
		{"conversation_summaries", "conversation_id = ?"},
	}, s.ID)
	_ = db.Close()
	if err != nil {
		return nil, err
	}

	root := filepath.Dir(s.Database)
	var files []NativeFile

	// Capture per-conversation steps DB via SQLite VACUUM INTO for WAL safety.
	convDB := filepath.Join(root, "conversations", s.ID+".db")
	if _, err := os.Stat(convDB); err == nil {
		raw, err := snapshotSQLiteFile(convDB)
		if err != nil {
			return nil, err
		}
		files = append(files, NativeFile{
			Path:          "conversation.db",
			ContentBase64: base64.StdEncoding.EncodeToString(raw),
		})
	}

	// Capture brain transcript log if present.
	for _, name := range []string{"transcript_full.jsonl", "transcript.jsonl"} {
		p := filepath.Join(root, "brain", s.ID, ".system_generated", "logs", name)
		if raw, err := os.ReadFile(p); err == nil {
			files = append(files, NativeFile{
				Path:          name,
				ContentBase64: base64.StdEncoding.EncodeToString(raw),
			})
			break
		}
	}

	return &NativePayload{
		Format:   "antigravity",
		Version:  1,
		Encoding: "sqlite+files",
		Files:    files,
		SQLite: &NativeSQLite{
			Variant: "antigravity",
			Tables:  tables,
		},
	}, nil
}

func snapshotSQLiteFile(srcPath string) ([]byte, error) {
	tmpDir, err := os.MkdirTemp("", "ax-sqlite-snap-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)
	dst := filepath.Join(tmpDir, "snap.db")

	db, err := openSQLite(srcPath, "ro")
	if err != nil {
		return nil, err
	}
	escaped := strings.ReplaceAll(filepath.ToSlash(dst), "'", "''")
	_, vacErr := db.Exec("VACUUM INTO '" + escaped + "'")
	_ = db.Close()
	if vacErr != nil {
		// Fall back to direct read if VACUUM INTO isn't permitted on a read-only FS.
		return os.ReadFile(srcPath)
	}
	return os.ReadFile(dst)
}

func dumpSQLiteTables(db *sql.DB, specs []struct{ name, where string }, id string) ([]NativeTable, error) {
	var out []NativeTable
	for _, spec := range specs {
		rows, err := db.Query("SELECT * FROM "+spec.name+" WHERE "+spec.where, id)
		if err != nil {
			if strings.Contains(err.Error(), "no such table") {
				continue
			}
			return nil, err
		}
		cols, err := rows.Columns()
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		tbl := NativeTable{Name: spec.name, Columns: cols}
		rowIdx := 0
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				_ = rows.Close()
				return nil, err
			}
			row := make([]any, len(cols))
			for i, v := range vals {
				if b, ok := v.([]byte); ok {
					if tbl.Blobs == nil {
						tbl.Blobs = map[string]string{}
					}
					tbl.Blobs[strconv.Itoa(rowIdx)+":"+strconv.Itoa(i)] = base64.StdEncoding.EncodeToString(b)
					row[i] = nil
				} else {
					row[i] = v
				}
			}
			tbl.Rows = append(tbl.Rows, row)
			rowIdx++
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
		out = append(out, tbl)
	}
	return out, nil
}

// restoreNative writes a lossless NativePayload back into the destination
// harness store, applying targetID and targetDir remappings where needed.
func restoreNative(format string, h config.Harness, rec SessionRecord, targetID, targetDir string) (string, error) {
	if rec.Native == nil {
		return "", fmt.Errorf("missing native payload for %s", format)
	}
	now := time.Now().UTC()
	if !rec.Summary.Last.IsZero() {
		now = rec.Summary.Last.UTC()
	}

	switch format {
	case "claude", "codex", "pi", "omp":
		if len(rec.Native.Files) == 0 {
			return "", fmt.Errorf("empty native files for %s", format)
		}
		raw, err := base64.StdEncoding.DecodeString(rec.Native.Files[0].ContentBase64)
		if err != nil {
			return "", fmt.Errorf("decode native payload: %w", err)
		}
		rewritten, err := rewriteJSONLNative(format, raw, rec.Origin.SessionID, targetID, rec.Origin.Dir, targetDir)
		if err != nil {
			return "", err
		}
		root, err := harnessStoreRoot(format, h)
		if err != nil {
			return "", err
		}
		relPath, err := nativeRelPath(format, targetID, targetDir, now)
		if err != nil {
			return "", err
		}
		fullPath := filepath.Join(root, relPath)
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o700); err != nil {
			return "", err
		}
		if err := axdir.WriteFileAtomic(fullPath, rewritten, 0o600); err != nil {
			return "", err
		}
		return fullPath, nil

	case "grok":
		return restoreGrokNative(h, rec, targetID, targetDir)

	case "opencode":
		return restoreOpenCodeNative(h, rec, targetID, targetDir)

	case "antigravity":
		return restoreAntigravityNative(h, rec, targetID, targetDir)

	default:
		return "", fmt.Errorf("native restore unsupported for format %q", format)
	}
}

func harnessStoreRoot(format string, h config.Harness) (string, error) {
	switch format {
	case "opencode":
		for _, st := range h.EffectiveStores() {
			if st.Xlate != "" || st.DB == "" {
				continue
			}
			return filepath.Abs(st.DB)
		}
	case "antigravity":
		for _, st := range h.EffectiveStores() {
			if st.Xlate != "" || st.DB == "" {
				continue
			}
			return filepath.Abs(filepath.Dir(st.DB))
		}
	default:
		for _, st := range h.EffectiveStores() {
			if st.Xlate != "" {
				continue
			}
			if root, ok := config.StoreRoot(format, st); ok && root != "" {
				return filepath.Abs(root)
			}
		}
	}
	return "", fmt.Errorf("%s has no configured local native store", h.Name)
}

func nativeRelPath(format, id, dir string, stamp time.Time) (string, error) {
	project := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			return r
		}
		return '-'
	}, dir)
	switch format {
	case "claude":
		return filepath.Join("projects", project, id+".jsonl"), nil
	case "pi", "omp":
		clean := strings.NewReplacer("/", "-", "\\", "-", ":", "-")
		proj := "--" + clean.Replace(strings.TrimLeft(dir, "/\\")) + "--"
		if format == "omp" {
			if home, err := os.UserHomeDir(); err == nil {
				if rel, err := filepath.Rel(home, dir); err == nil && filepath.IsLocal(rel) && rel != "." {
					proj = "-" + clean.Replace(rel)
				}
			}
		}
		return filepath.Join("sessions", proj, stamp.Format("2006-01-02T15-04-05.000Z")+"_"+id+".jsonl"), nil
	case "codex":
		return filepath.Join("sessions", stamp.Format("2006/01/02"), "rollout-"+stamp.Format("2006-01-02T15-04-05")+"-"+id+".jsonl"), nil
	default:
		return "", fmt.Errorf("unsupported path format %q", format)
	}
}

func rewriteJSONLNative(format string, raw []byte, oldID, newID, oldDir, newDir string) ([]byte, error) {
	idChanged := oldID != "" && newID != "" && oldID != newID
	dirChanged := newDir != "" && oldDir != newDir
	if !idChanged && !dirChanged {
		return raw, nil
	}

	var out bytes.Buffer
	rd := bufio.NewReader(bytes.NewReader(raw))
	lineIdx := 0
	for {
		line, err := rd.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 && trimmed[0] == '{' {
				rewritten, changed := rewriteJSONLLine(format, lineIdx, trimmed, newID, newDir, idChanged, dirChanged)
				if changed {
					out.Write(rewritten)
					if !bytes.HasSuffix(rewritten, []byte("\n")) {
						out.WriteByte('\n')
					}
				} else {
					out.Write(line)
				}
			} else {
				out.Write(line)
			}
			lineIdx++
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	return out.Bytes(), nil
}

func rewriteJSONLLine(format string, lineIdx int, trimmed []byte, newID, newDir string, idChanged, dirChanged bool) ([]byte, bool) {
	switch format {
	case "claude":
		if !bytes.Contains(trimmed, []byte(`"sessionId"`)) && !bytes.Contains(trimmed, []byte(`"cwd"`)) {
			return nil, false
		}
		var obj map[string]any
		if json.Unmarshal(trimmed, &obj) != nil {
			return nil, false
		}
		changed := false
		if idChanged {
			if _, ok := obj["sessionId"]; ok {
				obj["sessionId"] = newID
				changed = true
			}
		}
		if dirChanged {
			if _, ok := obj["cwd"]; ok {
				obj["cwd"] = newDir
				changed = true
			}
		}
		if !changed {
			return nil, false
		}
		b, err := marshalNoEscape(obj)
		if err != nil {
			return nil, false
		}
		return b, true

	case "codex":
		if lineIdx > 2 && !bytes.Contains(trimmed, []byte(`"session_meta"`)) {
			return nil, false
		}
		var obj map[string]any
		if json.Unmarshal(trimmed, &obj) != nil || obj["type"] != "session_meta" {
			return nil, false
		}
		payload, ok := obj["payload"].(map[string]any)
		if !ok {
			return nil, false
		}
		changed := false
		if idChanged {
			payload["id"] = newID
			changed = true
		}
		if dirChanged {
			payload["cwd"] = newDir
			changed = true
		}
		if !changed {
			return nil, false
		}
		b, err := marshalNoEscape(obj)
		if err != nil {
			return nil, false
		}
		return b, true

	case "pi", "omp":
		// For OMP, line 0 can be the 256-byte padded title header (leave byte-exact!),
		// and the v3 session header is line 0 or line 1.
		if lineIdx > 2 {
			return nil, false
		}
		var obj map[string]any
		if json.Unmarshal(trimmed, &obj) != nil || obj["type"] != "session" {
			return nil, false
		}
		changed := false
		if idChanged {
			obj["id"] = newID
			changed = true
		}
		if dirChanged {
			obj["cwd"] = newDir
			changed = true
		}
		if !changed {
			return nil, false
		}
		b, err := marshalNoEscape(obj)
		if err != nil {
			return nil, false
		}
		return b, true
	}
	return nil, false
}

func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func restoreGrokNative(h config.Harness, rec SessionRecord, targetID, targetDir string) (string, error) {
	root, err := harnessStoreRoot("grok", h)
	if err != nil {
		return "", err
	}
	project := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, targetDir)
	project = strings.Trim(project, "-")
	if project == "" {
		project = "session"
	}
	sessDir := filepath.Join(root, "sessions", project, targetID)
	if err := os.MkdirAll(sessDir, 0o700); err != nil {
		return "", err
	}

	idChanged := rec.Origin.SessionID != "" && targetID != rec.Origin.SessionID
	dirChanged := targetDir != "" && targetDir != rec.Origin.Dir

	for _, nf := range rec.Native.Files {
		name := filepath.Base(nf.Path)
		raw, err := base64.StdEncoding.DecodeString(nf.ContentBase64)
		if err != nil {
			return "", err
		}
		switch name {
		case "summary.json":
			if idChanged || dirChanged {
				var obj map[string]any
				if json.Unmarshal(raw, &obj) == nil {
					if info, ok := obj["info"].(map[string]any); ok {
						if idChanged {
							info["id"] = targetID
						}
						if dirChanged {
							info["cwd"] = targetDir
						}
						if updated, err := json.MarshalIndent(obj, "", "  "); err == nil {
							raw = append(updated, '\n')
						}
					}
				}
			}
		case "usage.json":
			if idChanged {
				var obj map[string]any
				if json.Unmarshal(raw, &obj) == nil {
					obj["sessionId"] = targetID
					if updated, err := json.MarshalIndent(obj, "", "  "); err == nil {
						raw = append(updated, '\n')
					}
				}
			}
		case "updates.jsonl":
			if idChanged {
				raw, err = rewriteGrokUpdatesSessionID(raw, rec.Origin.SessionID, targetID)
				if err != nil {
					return "", err
				}
			}
		default:
			continue
		}
		if err := axdir.WriteFileAtomic(filepath.Join(sessDir, name), raw, 0o600); err != nil {
			return "", err
		}
	}
	return filepath.Join(sessDir, "summary.json"), nil
}

func rewriteGrokUpdatesSessionID(raw []byte, oldID, newID string) ([]byte, error) {
	var out bytes.Buffer
	rd := bufio.NewReader(bytes.NewReader(raw))
	for {
		line, err := rd.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 && trimmed[0] == '{' {
				var obj map[string]any
				if json.Unmarshal(trimmed, &obj) == nil {
					if params, ok := obj["params"].(map[string]any); ok {
						if sid, _ := params["sessionId"].(string); sid == oldID || sid != "" {
							params["sessionId"] = newID
							if b, mErr := marshalNoEscape(obj); mErr == nil {
								out.Write(b)
								goto nextLine
							}
						}
					}
				}
			}
			out.Write(line)
		}
	nextLine:
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	return out.Bytes(), nil
}

func restoreOpenCodeNative(h config.Harness, rec SessionRecord, targetID, targetDir string) (string, error) {
	if rec.Native.SQLite == nil || len(rec.Native.SQLite.Tables) == 0 {
		return "", fmt.Errorf("missing OpenCode SQLite native rows")
	}
	dbPath, err := harnessStoreRoot("opencode", h)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return "", err
	}
	if f, err := os.OpenFile(dbPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600); err == nil {
		_ = f.Close()
	} else if !os.IsExist(err) {
		return "", err
	}

	db, err := openSQLite(dbPath, "rw")
	if err != nil {
		return "", err
	}
	defer db.Close()

	tx, err := db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	if rec.Native.SQLite.Variant == "opencode-v1" {
		if err := ensureOpenCodeV1Tables(tx); err != nil {
			return "", err
		}
	} else {
		if err := ensureOpenCodeV2Tables(tx); err != nil {
			return "", err
		}
	}

	idChanged := rec.Origin.SessionID != "" && targetID != rec.Origin.SessionID
	msgIDMap := map[string]string{}
	partSeq := 0

	for _, tbl := range rec.Native.SQLite.Tables {
		if !isAllowedOpenCodeTable(tbl.Name) {
			continue
		}
		if err := insertSQLiteRows(tx, tbl, func(col string, val any) any {
			switch tbl.Name {
			case "session_v2", "session":
				if col == "id" {
					return targetID
				}
				if col == "directory" && targetDir != "" {
					return targetDir
				}
			case "session_message", "message":
				if col == "session_id" {
					return targetID
				}
				if col == "id" && idChanged {
					if old, ok := val.(string); ok {
						mapped, exists := msgIDMap[old]
						if !exists {
							mapped = fmt.Sprintf("msg_%s_%d", targetID, len(msgIDMap)+1)
							msgIDMap[old] = mapped
						}
						return mapped
					}
				}
			case "session_part", "part":
				if col == "session_id" {
					return targetID
				}
				if col == "message_id" && idChanged {
					if old, ok := val.(string); ok {
						if mapped, exists := msgIDMap[old]; exists {
							return mapped
						}
					}
				}
				if col == "id" && idChanged {
					partSeq++
					return fmt.Sprintf("part_%s_%d", targetID, partSeq)
				}
			}
			return val
		}); err != nil {
			return "", fmt.Errorf("restore opencode table %s: %w", tbl.Name, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return "", err
	}
	return dbPath, nil
}

func isAllowedOpenCodeTable(name string) bool {
	switch name {
	case "session_v2", "session_message", "session_part", "session", "message", "part":
		return true
	default:
		return false
	}
}

func ensureOpenCodeV2Tables(tx *sql.Tx) error {
	_, err := tx.Exec(`
CREATE TABLE IF NOT EXISTS session_v2 (
	id TEXT PRIMARY KEY,
	directory TEXT NOT NULL DEFAULT '',
	title TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	cost REAL,
	tokens_input INTEGER NOT NULL DEFAULT 0,
	tokens_output INTEGER NOT NULL DEFAULT 0,
	tokens_cache_read INTEGER NOT NULL DEFAULT 0,
	tokens_cache_write INTEGER NOT NULL DEFAULT 0,
	time_created INTEGER NOT NULL DEFAULT 0,
	time_updated INTEGER NOT NULL DEFAULT 0,
	time_busy INTEGER NOT NULL DEFAULT 0,
	time_idle INTEGER NOT NULL DEFAULT 0,
	parent_id TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS session_message (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	seq INTEGER NOT NULL DEFAULT 0,
	type TEXT NOT NULL DEFAULT '',
	time_created INTEGER NOT NULL DEFAULT 0,
	data TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX IF NOT EXISTS idx_session_message_session_seq ON session_message(session_id, seq);
CREATE TABLE IF NOT EXISTS session_part (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	message_id TEXT NOT NULL,
	ordinal INTEGER NOT NULL DEFAULT 0,
	type TEXT NOT NULL DEFAULT '',
	data TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX IF NOT EXISTS idx_session_part_msg ON session_part(session_id, message_id, ordinal);`)
	return err
}

func ensureOpenCodeV1Tables(tx *sql.Tx) error {
	_, err := tx.Exec(`
CREATE TABLE IF NOT EXISTS session (
	id TEXT PRIMARY KEY,
	directory TEXT NOT NULL DEFAULT '',
	title TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	cost REAL,
	tokens_input INTEGER NOT NULL DEFAULT 0,
	tokens_output INTEGER NOT NULL DEFAULT 0,
	tokens_cache_read INTEGER NOT NULL DEFAULT 0,
	tokens_cache_write INTEGER NOT NULL DEFAULT 0,
	time_created INTEGER NOT NULL DEFAULT 0,
	time_updated INTEGER NOT NULL DEFAULT 0,
	parent_id TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS message (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	time_created INTEGER NOT NULL DEFAULT 0,
	data TEXT NOT NULL DEFAULT '{}'
);
CREATE TABLE IF NOT EXISTS part (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	message_id TEXT NOT NULL,
	time_created INTEGER NOT NULL DEFAULT 0,
	data TEXT NOT NULL DEFAULT '{}'
);`)
	return err
}

func restoreAntigravityNative(h config.Harness, rec SessionRecord, targetID, targetDir string) (string, error) {
	root, err := harnessStoreRoot("antigravity", h)
	if err != nil {
		return "", err
	}
	var convPath string
	for _, nf := range rec.Native.Files {
		raw, err := base64.StdEncoding.DecodeString(nf.ContentBase64)
		if err != nil {
			return "", err
		}
		switch filepath.Base(nf.Path) {
		case "conversation.db":
			convDir := filepath.Join(root, "conversations")
			if err := os.MkdirAll(convDir, 0o700); err != nil {
				return "", err
			}
			convPath = filepath.Join(convDir, targetID+".db")
			if err := axdir.WriteFileAtomic(convPath, raw, 0o600); err != nil {
				return "", err
			}
			if rec.Origin.SessionID != "" && targetID != rec.Origin.SessionID {
				if cdb, err := openSQLite(convPath, "rw"); err == nil {
					_, _ = cdb.Exec("UPDATE trajectory_meta SET cascade_id = ?", targetID)
					_ = cdb.Close()
				}
			}
		case "transcript_full.jsonl", "transcript.jsonl":
			logsDir := filepath.Join(root, "brain", targetID, ".system_generated", "logs")
			if err := os.MkdirAll(logsDir, 0o700); err != nil {
				return "", err
			}
			if err := axdir.WriteFileAtomic(filepath.Join(logsDir, filepath.Base(nf.Path)), raw, 0o600); err != nil {
				return "", err
			}
		}
	}

	sumPath := filepath.Join(root, "conversation_summaries.db")
	if err := os.MkdirAll(filepath.Dir(sumPath), 0o700); err != nil {
		return "", err
	}
	if f, err := os.OpenFile(sumPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600); err == nil {
		_ = f.Close()
	} else if !os.IsExist(err) {
		return "", err
	}
	db, err := openSQLite(sumPath, "rw")
	if err != nil {
		return "", err
	}
	defer db.Close()

	tx, err := db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	_, err = tx.Exec(`CREATE TABLE IF NOT EXISTS conversation_summaries (
conversation_id TEXT PRIMARY KEY, title TEXT NOT NULL DEFAULT '', preview TEXT NOT NULL DEFAULT '', step_count INTEGER NOT NULL DEFAULT 0,
last_modified_time DATETIME NOT NULL DEFAULT '', workspace_uris TEXT NOT NULL DEFAULT '[]', status TEXT NOT NULL DEFAULT '', source TEXT NOT NULL DEFAULT '',
project_id TEXT NOT NULL DEFAULT '', agent_name TEXT NOT NULL DEFAULT '', parent_conversation_id TEXT NOT NULL DEFAULT '', nesting_depth INTEGER NOT NULL DEFAULT 0,
battle_id TEXT NOT NULL DEFAULT '', winning_conversation_id TEXT NOT NULL DEFAULT '', not_fully_idle NUMERIC NOT NULL DEFAULT false, killed NUMERIC NOT NULL DEFAULT false,
last_user_input_time DATETIME NOT NULL DEFAULT '', last_user_input_step_index INTEGER NOT NULL DEFAULT -1, app_data_dir TEXT NOT NULL DEFAULT '', raw_summary BLOB, group_id TEXT NOT NULL DEFAULT '')`)
	if err != nil {
		return "", err
	}

	uri := (&url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(targetDir), "/")}).String()
	workspacesJSON, _ := json.Marshal([]string{uri})

	if rec.Native.SQLite != nil && len(rec.Native.SQLite.Tables) > 0 {
		for _, tbl := range rec.Native.SQLite.Tables {
			if tbl.Name != "conversation_summaries" {
				continue
			}
			if err := insertSQLiteRows(tx, tbl, func(col string, val any) any {
				switch col {
				case "conversation_id":
					return targetID
				case "workspace_uris":
					if targetDir != "" {
						return string(workspacesJSON)
					}
				}
				return val
			}); err != nil {
				return "", err
			}
		}
	} else {
		now := time.Now().UTC().Format(time.RFC3339Nano)
		title := cmp.Or(rec.Meta.Name, rec.Summary.Title)
		_, err = tx.Exec(`INSERT OR REPLACE INTO conversation_summaries(conversation_id, title, preview, last_modified_time, workspace_uris, status, last_user_input_time)
VALUES(?,?,?,?,?,'CASCADE_RUN_STATUS_IDLE',?)`, targetID, title, title, now, string(workspacesJSON), now)
		if err != nil {
			return "", err
		}
	}

	if err := tx.Commit(); err != nil {
		return "", err
	}
	return cmp.Or(convPath, sumPath), nil
}

func insertSQLiteRows(tx *sql.Tx, tbl NativeTable, transform func(col string, val any) any) error {
	if len(tbl.Columns) == 0 || len(tbl.Rows) == 0 {
		return nil
	}
	// Discover columns present in the destination table so older/newer schemas merge cleanly.
	destCols := map[string]bool{}
	cRows, err := tx.Query("PRAGMA table_info(" + tbl.Name + ")")
	if err != nil {
		return err
	}
	for cRows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt any
		if err := cRows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err == nil {
			destCols[name] = true
		}
	}
	_ = cRows.Close()

	var keepIdx []int
	var keepCols []string
	var placeholders []string
	for i, col := range tbl.Columns {
		if !isSafeIdentifier(col) || !destCols[col] {
			continue
		}
		keepIdx = append(keepIdx, i)
		keepCols = append(keepCols, col)
		placeholders = append(placeholders, "?")
	}
	if len(keepCols) == 0 {
		return nil
	}

	query := fmt.Sprintf("INSERT OR REPLACE INTO %s(%s) VALUES(%s)",
		tbl.Name, strings.Join(keepCols, ","), strings.Join(placeholders, ","))
	stmt, err := tx.Prepare(query)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for rIdx, row := range tbl.Rows {
		args := make([]any, len(keepIdx))
		for pos, cIdx := range keepIdx {
			var v any
			if cIdx < len(row) {
				v = row[cIdx]
			}
			if tbl.Blobs != nil {
				if b64, ok := tbl.Blobs[strconv.Itoa(rIdx)+":"+strconv.Itoa(cIdx)]; ok {
					if raw, err := base64.StdEncoding.DecodeString(b64); err == nil {
						v = raw
					}
				}
			}
			if transform != nil {
				v = transform(keepCols[pos], v)
			}
			args[pos] = v
		}
		if _, err := stmt.Exec(args...); err != nil {
			return err
		}
	}
	return nil
}

func isSafeIdentifier(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_') {
			return false
		}
	}
	return true
}

func removeExistingSession(format string, h config.Harness, ex session.Session) error {
	switch format {
	case "claude", "codex", "pi", "omp":
		if ex.File != "" {
			if err := os.Remove(ex.File); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		return nil
	case "grok":
		if ex.File != "" {
			return os.RemoveAll(filepath.Dir(ex.File))
		}
		return nil
	case "opencode":
		dbPath := ex.Database
		if dbPath == "" {
			var err error
			dbPath, err = harnessStoreRoot("opencode", h)
			if err != nil {
				return err
			}
		}
		db, err := openSQLite(dbPath, "rw")
		if err != nil {
			return err
		}
		defer db.Close()
		for _, q := range []string{
			"DELETE FROM session_part WHERE session_id = ?",
			"DELETE FROM session_message WHERE session_id = ?",
			"DELETE FROM session_v2 WHERE id = ?",
			"DELETE FROM part WHERE session_id = ?",
			"DELETE FROM message WHERE session_id = ?",
			"DELETE FROM session WHERE id = ?",
		} {
			_, _ = db.Exec(q, ex.ID)
		}
		return nil
	case "antigravity":
		root, err := harnessStoreRoot("antigravity", h)
		if err != nil {
			return err
		}
		_ = os.Remove(filepath.Join(root, "conversations", ex.ID+".db"))
		_ = os.RemoveAll(filepath.Join(root, "brain", ex.ID))
		sumPath := filepath.Join(root, "conversation_summaries.db")
		if _, err := os.Stat(sumPath); err == nil {
			if db, err := openSQLite(sumPath, "rw"); err == nil {
				_, _ = db.Exec("DELETE FROM conversation_summaries WHERE conversation_id = ?", ex.ID)
				_ = db.Close()
			}
		}
		return nil
	default:
		return nil
	}
}
