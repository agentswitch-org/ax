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
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/convert"
	"github.com/agentswitch-org/ax/internal/session"
	_ "modernc.org/sqlite"
)

func openSQLite(path, mode string) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(abs), OmitHost: true}
	u.RawQuery = url.Values{"mode": {mode}, "_pragma": {"busy_timeout(5000)"}}.Encode()
	return sql.Open("sqlite", u.String())
}

func withReadTx(dbPath string, fn func(*sql.Tx) error) error {
	db, err := openSQLite(dbPath, "ro")
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return fn(tx)
}

func encodeNativeFile(name string, raw []byte) NativeFile {
	return NativeFile{Path: name, ContentBase64: base64.StdEncoding.EncodeToString(raw)}
}

func writeAtomicFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return axdir.WriteFileAtomic(path, data, 0o600)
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
		name := filepath.Base(s.File)
		if format == "pi" && s.Subagent {
			run := filepath.Dir(s.File)
			name = filepath.ToSlash(filepath.Join(filepath.Base(filepath.Dir(run)), filepath.Base(run), name))
		}
		return &NativePayload{Format: format, Version: 1, Encoding: "files", Files: []NativeFile{encodeNativeFile(name, raw)}}, nil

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
			files = append(files, encodeNativeFile(name, raw))
		}
		return &NativePayload{Format: "grok", Version: 1, Encoding: "files", Files: files}, nil

	case "opencode":
		if s.Database == "" {
			return nil, nil
		}
		var out *NativePayload
		err := withReadTx(s.Database, func(tx *sql.Tx) error {
			var e error
			out, e = captureOpenCodeRows(tx, s)
			return e
		})
		return out, err

	case "antigravity":
		if s.Database == "" {
			return nil, nil
		}
		return captureAntigravityNative(s)

	default:
		return nil, nil
	}
}

func captureOpenCodeRows(tx *sql.Tx, s session.Session) (*NativePayload, error) {
	variant := "opencode-v1"
	specs := []struct{ name, where string }{
		{"session", "id = ?"}, {"message", "session_id = ?"}, {"part", "session_id = ?"},
	}
	if s.Isolated {
		variant = "opencode-v2"
		specs = []struct{ name, where string }{
			{"session_v2", "id = ?"}, {"session_message", "session_id = ?"}, {"session_part", "session_id = ?"},
		}
	}
	tables, err := dumpSQLiteTables(tx, specs, s.ID)
	if err != nil {
		return nil, err
	}
	return &NativePayload{Format: "opencode", Version: 1, Encoding: "sqlite", SQLite: &NativeSQLite{Variant: variant, Tables: tables}}, nil
}

func captureAntigravityNative(s session.Session) (*NativePayload, error) {
	var tables []NativeTable
	if err := withReadTx(s.Database, func(tx *sql.Tx) error {
		var err error
		tables, err = dumpSQLiteTables(tx, []struct{ name, where string }{{"conversation_summaries", "conversation_id = ?"}}, s.ID)
		return err
	}); err != nil {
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
		files = append(files, encodeNativeFile("conversation.db", raw))
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	// Capture brain transcript log if present.
	for _, name := range []string{"transcript_full.jsonl", "transcript.jsonl"} {
		if raw, err := os.ReadFile(filepath.Join(root, "brain", s.ID, ".system_generated", "logs", name)); err == nil {
			files = append(files, encodeNativeFile(name, raw))
		} else if !os.IsNotExist(err) {
			return nil, err
		}
	}
	return &NativePayload{
		Format: "antigravity", Version: 1, Encoding: "sqlite+files", Files: files,
		SQLite: &NativeSQLite{Variant: "antigravity", Tables: tables},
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
		return nil, fmt.Errorf("snapshot SQLite: %w", vacErr)
	}
	return os.ReadFile(dst)
}

func dumpSQLiteTables(db *sql.Tx, specs []struct{ name, where string }, id string) ([]NativeTable, error) {
	var out []NativeTable
	for _, spec := range specs {
		rows, err := db.Query("SELECT * FROM "+spec.name+" WHERE "+spec.where, id)
		if err != nil {
			return nil, err
		}
		cols, err := rows.Columns()
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		tbl := NativeTable{Name: spec.name, Columns: cols}
		for rowIdx := 0; rows.Next(); rowIdx++ {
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
				} else {
					row[i] = v
				}
			}
			tbl.Rows = append(tbl.Rows, row)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
		if len(out) == 0 && len(tbl.Rows) != 1 {
			return nil, fmt.Errorf("expected one %s row for Session %s, got %d", spec.name, id, len(tbl.Rows))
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
	now := cmp.Or(rec.Summary.Last.UTC(), time.Now().UTC())

	switch format {
	case "claude", "codex", "pi", "omp":
		if len(rec.Native.Files) == 0 {
			return "", fmt.Errorf("empty native files for %s", format)
		}
		raw, err := base64.StdEncoding.DecodeString(rec.Native.Files[0].ContentBase64)
		if err != nil {
			return "", fmt.Errorf("decode native payload: %w", err)
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			return "", fmt.Errorf("empty %s native transcript", format)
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
		return fullPath, writeAtomicFile(fullPath, rewritten)

	case "grok":
		return restoreGrokNative(h, rec, targetID, targetDir)

	case "antigravity":
		return restoreAntigravityNative(h, rec, targetID, targetDir)

	default:
		return "", fmt.Errorf("native restore unsupported for format %q", format)
	}
}

func harnessStoreRoot(format string, h config.Harness) (string, error) {
	for _, st := range h.EffectiveStores() {
		if st.Xlate != "" {
			continue
		}
		switch format {
		case "opencode":
			if st.DB != "" {
				return filepath.Abs(st.DB)
			}
		case "antigravity":
			if st.DB != "" {
				return filepath.Abs(filepath.Dir(st.DB))
			}
		default:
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

func rewriteJSONLLines(raw []byte, rewrite func(lineIdx int, trimmed []byte) ([]byte, bool)) ([]byte, error) {
	var out bytes.Buffer
	rd := bufio.NewReader(bytes.NewReader(raw))
	for lineIdx := 0; ; lineIdx++ {
		line, err := rd.ReadBytes('\n')
		if len(line) > 0 {
			if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 && trimmed[0] == '{' {
				if rewritten, changed := rewrite(lineIdx, trimmed); changed {
					out.Write(rewritten)
					if !bytes.HasSuffix(rewritten, []byte("\n")) {
						out.WriteByte('\n')
					}
					goto next
				}
			}
			out.Write(line)
		}
	next:
		if err == io.EOF {
			return out.Bytes(), nil
		}
		if err != nil {
			return nil, err
		}
	}
}

func rewriteJSONObject(trimmed []byte, useNumber bool, mutate func(map[string]any) bool) ([]byte, bool) {
	var obj map[string]any
	if useNumber {
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.UseNumber()
		if dec.Decode(&obj) != nil {
			return nil, false
		}
	} else if json.Unmarshal(trimmed, &obj) != nil {
		return nil, false
	}
	if !mutate(obj) {
		return nil, false
	}
	b, err := marshalNoEscape(obj)
	return b, err == nil
}

func rewriteJSONLNative(format string, raw []byte, oldID, newID, oldDir, newDir string) ([]byte, error) {
	idChanged := oldID != "" && newID != "" && oldID != newID
	dirChanged := newDir != "" && oldDir != newDir
	if !idChanged && !dirChanged {
		return raw, nil
	}
	return rewriteJSONLLines(raw, func(lineIdx int, trimmed []byte) ([]byte, bool) {
		switch format {
		case "claude":
			if !bytes.Contains(trimmed, []byte(`"sessionId"`)) && !bytes.Contains(trimmed, []byte(`"cwd"`)) {
				return nil, false
			}
			return rewriteJSONObject(trimmed, false, func(obj map[string]any) bool {
				changed := false
				if idChanged {
					if _, ok := obj["sessionId"]; ok {
						obj["sessionId"], changed = newID, true
					}
				}
				if dirChanged {
					if _, ok := obj["cwd"]; ok {
						obj["cwd"], changed = newDir, true
					}
				}
				return changed
			})
		case "codex":
			if lineIdx > 2 && !bytes.Contains(trimmed, []byte(`"session_meta"`)) && !(idChanged && bytes.Contains(trimmed, []byte(`"thread_id"`))) {
				return nil, false
			}
			return rewriteJSONObject(trimmed, true, func(obj map[string]any) bool {
				payload, ok := obj["payload"].(map[string]any)
				if !ok {
					return false
				}
				if obj["type"] != "session_meta" {
					if !idChanged || payload["thread_id"] != oldID {
						return false
					}
					payload["thread_id"] = newID
					return true
				}
				if idChanged {
					payload["id"] = newID
				}
				if dirChanged {
					payload["cwd"] = newDir
				}
				return idChanged || dirChanged
			})
		case "pi", "omp":
			// For OMP, line 0 can be the 256-byte padded title header (leave byte-exact!),
			// and the v3 session header is line 0 or line 1.
			if lineIdx > 2 {
				return nil, false
			}
			return rewriteJSONObject(trimmed, false, func(obj map[string]any) bool {
				if obj["type"] != "session" {
					return false
				}
				if idChanged {
					obj["id"] = newID
				}
				if dirChanged {
					obj["cwd"] = newDir
				}
				return idChanged || dirChanged
			})
		}
		return nil, false
	})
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

func rewriteIndentedJSON(raw []byte, mutate func(map[string]any) bool) []byte {
	var obj map[string]any
	if json.Unmarshal(raw, &obj) == nil && mutate(obj) {
		if updated, err := json.MarshalIndent(obj, "", "  "); err == nil {
			return append(updated, '\n')
		}
	}
	return raw
}

func restoreGrokNative(h config.Harness, rec SessionRecord, targetID, targetDir string) (string, error) {
	root, err := harnessStoreRoot("grok", h)
	if err != nil {
		return "", err
	}
	project := strings.Trim(strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, targetDir), "-")
	sessDir := filepath.Join(root, "sessions", cmp.Or(project, "session"), targetID)
	if err := os.MkdirAll(sessDir, 0o700); err != nil {
		return "", err
	}

	idChanged := rec.Origin.SessionID != "" && targetID != rec.Origin.SessionID
	dirChanged := targetDir != "" && targetDir != rec.Origin.Dir

	for _, nf := range rec.Native.Files {
		raw, err := base64.StdEncoding.DecodeString(nf.ContentBase64)
		if err != nil {
			return "", err
		}
		switch nf.Path {
		case "summary.json":
			var summary struct {
				Info struct {
					ID  string `json:"id"`
					Cwd string `json:"cwd"`
				} `json:"info"`
			}
			if json.Unmarshal(raw, &summary) != nil || summary.Info.ID != rec.Origin.SessionID || summary.Info.Cwd == "" {
				return "", fmt.Errorf("invalid Grok summary")
			}
			if idChanged || dirChanged {
				raw = rewriteIndentedJSON(raw, func(obj map[string]any) bool {
					info, ok := obj["info"].(map[string]any)
					if !ok {
						return false
					}
					if idChanged {
						info["id"] = targetID
					}
					if dirChanged {
						info["cwd"] = targetDir
					}
					return true
				})
			}
		case "usage.json":
			if idChanged {
				raw = rewriteIndentedJSON(raw, func(obj map[string]any) bool {
					obj["sessionId"] = targetID
					return true
				})
			}
		case "updates.jsonl":
			if idChanged {
				raw, err = rewriteJSONLLines(raw, func(_ int, trimmed []byte) ([]byte, bool) {
					return rewriteJSONObject(trimmed, false, func(obj map[string]any) bool {
						params, ok := obj["params"].(map[string]any)
						if !ok {
							return false
						}
						if sid, _ := params["sessionId"].(string); sid != "" {
							params["sessionId"] = targetID
							return true
						}
						return false
					})
				})
				if err != nil {
					return "", err
				}
			}
		default:
			continue
		}
		if err := axdir.WriteFileAtomic(filepath.Join(sessDir, nf.Path), raw, 0o600); err != nil {
			return "", err
		}
	}
	for _, required := range []string{"summary.json", "updates.jsonl"} {
		if _, err := os.Stat(filepath.Join(sessDir, required)); err != nil {
			return "", err
		}
	}
	return filepath.Join(sessDir, "summary.json"), nil
}

func mergeOpenCode(tx *sql.Tx, rec SessionRecord, targetID, targetDir string, overwrite bool) error {
	data := rec.Native.SQLite
	if data == nil || len(data.Tables) != 3 {
		return fmt.Errorf("incomplete OpenCode snapshot")
	}
	names := []string{"session_v2", "session_message", "session_part"}
	switch data.Variant {
	case "opencode-v1":
		names = []string{"session", "message", "part"}
		if err := ensureOpenCodeV1Tables(tx); err != nil {
			return err
		}
	case "opencode-v2":
		if err := convert.EnsureOpenCodeV2Schema(tx); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown OpenCode variant %q", data.Variant)
	}
	for i, tbl := range data.Tables {
		if tbl.Name != names[i] || i == 0 && (len(tbl.Rows) != 1 || !slices.Contains(tbl.Columns, "id")) {
			return fmt.Errorf("invalid OpenCode table %s", tbl.Name)
		}
	}
	if overwrite {
		for _, table := range []string{names[2], names[1]} {
			if _, err := tx.Exec("DELETE FROM "+table+" WHERE session_id=?", targetID); err != nil {
				return err
			}
		}
		if err := deleteOwner(tx, names[0], "id", targetID); err != nil {
			return err
		}
	}
	// The first table holds the source of these rows. Canonical staging
	// already used targetID; the archive origin still names the original.
	var idChanged bool
	msgIDMap := map[string]string{}
	partSeq := 0

	for _, tbl := range data.Tables {
		if err := insertSQLiteRows(tx, tbl, func(col string, val any) any {
			switch tbl.Name {
			case "session_v2", "session":
				if col == "id" {
					idChanged = val != targetID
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
			return fmt.Errorf("restore opencode table %s: %w", tbl.Name, err)
		}
	}
	return nil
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
		switch base := filepath.Base(nf.Path); base {
		case "conversation.db":
			convPath = filepath.Join(root, "conversations", targetID+".db")
			if err := writeAtomicFile(convPath, raw); err != nil {
				return "", err
			}
			cdb, err := openSQLite(convPath, "rw")
			if err != nil {
				return "", err
			}
			var count int
			err = cdb.QueryRow("SELECT count(*) FROM steps").Scan(&count)
			if err == nil && targetID != rec.Origin.SessionID {
				_, err = cdb.Exec("UPDATE trajectory_meta SET cascade_id = ?", targetID)
			}
			_ = cdb.Close()
			if err != nil {
				return "", err
			}
		case "transcript_full.jsonl", "transcript.jsonl":
			if err := writeAtomicFile(filepath.Join(root, "brain", targetID, ".system_generated", "logs", base), raw); err != nil {
				return "", err
			}
		}
	}
	return cmp.Or(convPath, filepath.Join(root, "conversation_summaries.db")), nil
}

func mergeAntigravity(tx *sql.Tx, rec SessionRecord, targetID, targetDir string, overwrite bool) error {
	if rec.Native.SQLite == nil || len(rec.Native.SQLite.Tables) != 1 {
		return fmt.Errorf("missing Antigravity summary")
	}
	tbl := rec.Native.SQLite.Tables[0]
	if tbl.Name != "conversation_summaries" || len(tbl.Rows) != 1 || !slices.Contains(tbl.Columns, "conversation_id") {
		return fmt.Errorf("invalid Antigravity summary")
	}
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS conversation_summaries (
conversation_id TEXT PRIMARY KEY, title TEXT NOT NULL DEFAULT '', preview TEXT NOT NULL DEFAULT '', step_count INTEGER NOT NULL DEFAULT 0,
last_modified_time DATETIME NOT NULL DEFAULT '', workspace_uris TEXT NOT NULL DEFAULT '[]', status TEXT NOT NULL DEFAULT '', source TEXT NOT NULL DEFAULT '',
project_id TEXT NOT NULL DEFAULT '', agent_name TEXT NOT NULL DEFAULT '', parent_conversation_id TEXT NOT NULL DEFAULT '', nesting_depth INTEGER NOT NULL DEFAULT 0,
battle_id TEXT NOT NULL DEFAULT '', winning_conversation_id TEXT NOT NULL DEFAULT '', not_fully_idle NUMERIC NOT NULL DEFAULT false, killed NUMERIC NOT NULL DEFAULT false,
last_user_input_time DATETIME NOT NULL DEFAULT '', last_user_input_step_index INTEGER NOT NULL DEFAULT -1, app_data_dir TEXT NOT NULL DEFAULT '', raw_summary BLOB, group_id TEXT NOT NULL DEFAULT '')`)
	if err != nil {
		return err
	}
	if overwrite {
		if err := deleteOwner(tx, "conversation_summaries", "conversation_id", targetID); err != nil {
			return err
		}
	}
	uri := (&url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(targetDir), "/")}).String()
	workspacesJSON, _ := json.Marshal([]string{uri})
	return insertSQLiteRows(tx, tbl, func(col string, val any) any {
		switch col {
		case "conversation_id":
			return targetID
		case "workspace_uris":
			if targetDir != rec.Origin.Dir {
				return string(workspacesJSON)
			}
		}
		return val
	})
}

func insertSQLiteRows(tx *sql.Tx, tbl NativeTable, transform func(col string, val any) any) error {
	if len(tbl.Rows) == 0 {
		return nil
	}
	// Discover columns present in the destination table so older/newer schemas merge cleanly.
	destCols := map[string]bool{}
	cRows, err := tx.Query("PRAGMA table_info(" + tbl.Name + ")")
	if err != nil {
		return err
	}
	for cRows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt any
		if err := cRows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			_ = cRows.Close()
			return err
		}
		destCols[name] = true
	}
	rowsErr := cRows.Err()
	_ = cRows.Close()
	if rowsErr != nil {
		return rowsErr
	}

	var keepIdx []int
	var keepCols, placeholders []string
	for i, col := range tbl.Columns {
		if isSafeIdentifier(col) && destCols[col] {
			keepIdx, keepCols, placeholders = append(keepIdx, i), append(keepCols, col), append(placeholders, "?")
		}
	}
	if len(keepCols) == 0 {
		return fmt.Errorf("no compatible columns in %s", tbl.Name)
	}

	stmt, err := tx.Prepare(fmt.Sprintf("INSERT INTO %s(%s) VALUES(%s)",
		tbl.Name, strings.Join(keepCols, ","), strings.Join(placeholders, ",")))
	if err != nil {
		return err
	}
	defer stmt.Close()

	for rIdx, row := range tbl.Rows {
		if len(row) != len(tbl.Columns) {
			return fmt.Errorf("invalid row in %s", tbl.Name)
		}
		args := make([]any, len(keepIdx))
		for pos, cIdx := range keepIdx {
			v := row[cIdx]
			if b64, ok := tbl.Blobs[strconv.Itoa(rIdx)+":"+strconv.Itoa(cIdx)]; ok {
				raw, err := base64.StdEncoding.DecodeString(b64)
				if err != nil {
					return err
				}
				v = raw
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

func deleteOwner(tx *sql.Tx, table, col, id string) error {
	res, err := tx.Exec("DELETE FROM "+table+" WHERE "+col+"=?", id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("expected exactly one existing %s row for %s", table, id)
	}
	return nil
}
