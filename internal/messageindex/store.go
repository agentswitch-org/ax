package messageindex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/fnv"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/session"
	_ "modernc.org/sqlite"
)

const (
	writeBatchMaxRows      = 256
	writeBatchMaxBytes     = 4 << 20
	sqlChunkSize           = 256
	canonicalParserVersion = "2"
)

// ErrConcurrentUpdate indicates another reader/indexer advanced the cache for
// a live transcript while this scan was updating it, and retries were
// exhausted without confirming the winning checkpoint covers the current file.
// Callers may safely retry Scan; the live cached source is never pruned.
var ErrConcurrentUpdate = errors.New("messageindex: concurrent cache update conflict; retry")

var (
	// SQLite can delete WAL sidecars on last close. On Windows, even Lstat
	// can fail with access denied during deletion. Keep validation and open
	// mutually exclusive with close, independent of long-running writers.
	lifecycleMuStripes   mutexStripes
	writeMuStripes       mutexStripes
	errRebuildDB         = errors.New("messageindex: cache schema rebuild required")
	errConcurrentAdvance = ErrConcurrentUpdate
)

type mutexStripes [64]sync.Mutex

func (m *mutexStripes) forPath(path string) *sync.Mutex {
	h := fnv.New64a()
	_, _ = h.Write([]byte(filepath.Clean(path)))
	return &m[h.Sum64()%uint64(len(m))]
}

type store struct {
	db         *sql.DB
	dbPath     string
	hasFTS5    bool
	deletedAny bool
}

type sourceRecord struct {
	SourceKey      string
	SessionID      string
	Format         string
	SourcePath     string
	Isolated       bool
	Stamp          axdir.FileStamp
	StampSettled   bool
	DBStampBlob    []byte
	CommittedBytes int64
	CommittedHash  []byte
	RawBytes       int64
	RawHash        []byte
	PartialTail    bool
	CanAppend      bool
	LastSeq        int
	CheckpointJSON string
	UpdatedAtNs    int64
}

type latestRow struct {
	role     string
	seq      int
	tsValid  int
	tsSec    int64
	tsNsec   int64
	content  string
	origin   string
	senderID string
}

func isNewerLatest(a, b latestRow) bool {
	if a.tsValid != b.tsValid {
		return a.tsValid > b.tsValid
	}
	if a.tsValid == 1 {
		if a.tsSec != b.tsSec {
			return a.tsSec > b.tsSec
		}
		if a.tsNsec != b.tsNsec {
			return a.tsNsec > b.tsNsec
		}
	}
	return a.seq > b.seq
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func isBusySQLiteErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "sqlite_busy") ||
		strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked") ||
		strings.Contains(msg, "sqlite_locked")
}

func isCorruptSQLiteErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errRebuildDB) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "sqlite_corrupt") ||
		strings.Contains(msg, "sqlite_notadb") ||
		strings.Contains(msg, "file is not a database") ||
		strings.Contains(msg, "database disk image is malformed") ||
		strings.Contains(msg, "malformed")
}

func sqliteCacheURI(dbPath string) string {
	abs := dbPath
	if p, err := filepath.Abs(dbPath); err == nil {
		abs = p
	}
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(10000)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_pragma", "secure_delete(ON)")
	q.Add("_pragma", "foreign_keys(ON)")
	q.Add("_pragma", "temp_store(MEMORY)")
	u := url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(abs),
		RawQuery: q.Encode(),
		OmitHost: true,
	}
	return u.String()
}

func openStore(ctx context.Context, dbPath string, create bool) (*store, error) {
	mu := lifecycleMuStripes.forPath(dbPath)
	mu.Lock()
	defer mu.Unlock()

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := checkSafeDBFiles(dbPath); err != nil {
		return nil, err
	}
	fi, statErr := os.Lstat(dbPath)
	exists := statErr == nil
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return nil, fmt.Errorf("messageindex: stat cache db: %w", statErr)
	}
	if !exists && !create {
		return nil, os.ErrNotExist
	}

	// Fast path: existing non-empty DB with valid schema opens with zero file lock.
	if exists && fi.Size() > 0 {
		st, err := openExistingStore(ctx, dbPath)
		if err == nil {
			return st, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !isCorruptSQLiteErr(err) && !isMissingSchemaErr(err) {
			return nil, err
		}
	}

	// Slow path: initialize new DB or rebuild corrupt/incompatible DB under lock.
	return initOrRebuildStore(ctx, dbPath)
}

func isMissingSchemaErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such table") || strings.Contains(msg, "no such column")
}

func openExistingStore(ctx context.Context, dbPath string) (*store, error) {
	db, err := sql.Open("sqlite", sqliteCacheURI(dbPath))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)

	st := &store{db: db, dbPath: dbPath}
	if err := st.verifySchema(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := hardenDBFilePermissions(dbPath); err != nil {
		_ = db.Close()
		return nil, err
	}
	return st, nil
}

func (s *store) verifySchema(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT key, value FROM meta WHERE key IN ('schema_version', 'has_fts5', 'canonical_version')`)
	if err != nil {
		return err
	}
	var verStr, ftsStr, canonicalVer string
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			rows.Close()
			return err
		}
		switch k {
		case "schema_version":
			verStr = v
		case "has_fts5":
			ftsStr = v
		case "canonical_version":
			canonicalVer = v
		}
	}
	rErr := rows.Err()
	_ = rows.Close()
	if rErr != nil {
		return rErr
	}
	if verStr != strconv.Itoa(schemaVersion) || (ftsStr != "0" && ftsStr != "1") {
		return errRebuildDB
	}
	s.hasFTS5 = ftsStr == "1"

	wantTables := 3
	tableQuery := `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN ('sources', 'messages', 'session_latest')`
	if s.hasFTS5 {
		wantTables = 4
		tableQuery = `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN ('sources', 'messages', 'session_latest', 'messages_fts')`
	}
	var count int
	if err := s.db.QueryRowContext(ctx, tableQuery).Scan(&count); err != nil {
		return err
	}
	if count != wantTables {
		return errRebuildDB
	}
	var idxCount int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_messages_source_role_ts'`).Scan(&idxCount); err != nil {
		return err
	}
	if idxCount == 0 || canonicalVer != canonicalParserVersion {
		if err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
			if idxCount == 0 {
				if _, err := conn.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_messages_source_role_ts ON messages(source_key, role, ts_valid, ts_sec, ts_nsec, seq)`); err != nil {
					return err
				}
			}
			// Re-check canonical_version atomically under exclusive write tx so
			// concurrent upgrades never invalidate newly re-indexed sources.
			var curVer string
			if err := conn.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'canonical_version'`).Scan(&curVer); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if curVer != canonicalParserVersion {
				aRows, err := conn.QueryContext(ctx, `SELECT source_key FROM sources WHERE format IN ('claude', 'codex')`)
				if err != nil {
					return err
				}
				var affected []string
				for aRows.Next() {
					var sk string
					if err := aRows.Scan(&sk); err != nil {
						aRows.Close()
						return err
					}
					affected = append(affected, sk)
				}
				aErr := aRows.Err()
				_ = aRows.Close()
				if aErr != nil {
					return aErr
				}
				for start := 0; start < len(affected); start += sqlChunkSize {
					chunk := affected[start:min(start+sqlChunkSize, len(affected))]
					if err := s.deleteSourceKeysConn(ctx, conn, chunk); err != nil {
						return err
					}
				}
				if _, err := conn.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES ('canonical_version', ?)`, canonicalParserVersion); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func initOrRebuildStore(ctx context.Context, dbPath string) (*store, error) {
	mu := writeMuStripes.forPath(dbPath)
	mu.Lock()
	defer mu.Unlock()

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lockPath := dbPath + ".lock"
	if err := ensurePrivateRegularFile(lockPath); err != nil {
		return nil, err
	}

	var result *store
	err := axdir.WithLock(lockPath, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := checkSafeDBFiles(dbPath); err != nil {
			return err
		}
		// Another process may have already initialized or rebuilt it.
		if fi, sErr := os.Lstat(dbPath); sErr == nil && fi.Size() > 0 {
			if st, oErr := openExistingStore(ctx, dbPath); oErr == nil {
				result = st
				return nil
			} else if ctx.Err() != nil {
				return ctx.Err()
			} else if !isCorruptSQLiteErr(oErr) && !isMissingSchemaErr(oErr) {
				return oErr
			}
			// Corrupt or incompatible schema: remove DB and sidecars safely.
			for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm", dbPath + "-journal"} {
				if err := checkSafeFile(p); err != nil {
					return err
				}
				if rErr := os.Remove(p); rErr != nil && !errors.Is(rErr, os.ErrNotExist) {
					return fmt.Errorf("messageindex: remove stale cache file %q: %w", p, rErr)
				}
			}
		}

		if err := ensurePrivateRegularFile(dbPath); err != nil {
			return err
		}
		db, err := sql.Open("sqlite", sqliteCacheURI(dbPath))
		if err != nil {
			return fmt.Errorf("messageindex: open cache db: %w", err)
		}
		db.SetMaxOpenConns(4)
		db.SetMaxIdleConns(2)

		st, initErr := initializeSchema(ctx, db, dbPath)
		if initErr != nil {
			_ = db.Close()
			return initErr
		}
		if err := hardenDBFilePermissions(dbPath); err != nil {
			_ = db.Close()
			return err
		}
		result = st
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func initializeSchema(ctx context.Context, db *sql.DB, dbPath string) (*store, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	// auto_vacuum must be configured before any tables are created.
	if _, err := conn.ExecContext(ctx, `PRAGMA auto_vacuum = INCREMENTAL`); err != nil {
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA journal_mode = WAL`); err != nil {
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA secure_delete = ON`); err != nil {
		return nil, err
	}

	if err := beginImmediate(ctx, conn); err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		}
	}()

	const ddl = `
		CREATE TABLE IF NOT EXISTS meta (
			key   TEXT PRIMARY KEY,
			value TEXT NOT NULL
		) WITHOUT ROWID;

		CREATE TABLE IF NOT EXISTS sources (
			source_key        TEXT PRIMARY KEY,
			session_id        TEXT NOT NULL,
			format            TEXT NOT NULL,
			source_path       TEXT NOT NULL,
			isolated          INTEGER NOT NULL DEFAULT 0,
			stamp_valid       INTEGER NOT NULL DEFAULT 0,
			stamp_dev         INTEGER NOT NULL DEFAULT 0,
			stamp_ino         INTEGER NOT NULL DEFAULT 0,
			stamp_size        INTEGER NOT NULL DEFAULT 0,
			stamp_mtime_sec   INTEGER NOT NULL DEFAULT 0,
			stamp_mtime_nsec  INTEGER NOT NULL DEFAULT 0,
			stamp_ctime_sec   INTEGER NOT NULL DEFAULT 0,
			stamp_ctime_nsec  INTEGER NOT NULL DEFAULT 0,
			stamp_has_ctime   INTEGER NOT NULL DEFAULT 0,
			stamp_settled     INTEGER NOT NULL DEFAULT 0,
			db_stamp_blob     BLOB,
			committed_bytes   INTEGER NOT NULL DEFAULT 0,
			committed_hash    BLOB,
			raw_bytes         INTEGER NOT NULL DEFAULT 0,
			raw_hash          BLOB,
			partial_tail      INTEGER NOT NULL DEFAULT 0,
			can_append        INTEGER NOT NULL DEFAULT 0,
			last_seq          INTEGER NOT NULL DEFAULT 0,
			checkpoint_json   TEXT NOT NULL DEFAULT '',
			updated_at_ns     INTEGER NOT NULL DEFAULT 0
		);

		CREATE INDEX IF NOT EXISTS idx_sources_session_id ON sources(session_id);

		CREATE TABLE IF NOT EXISTS messages (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			source_key TEXT NOT NULL,
			session_id TEXT NOT NULL,
			seq        INTEGER NOT NULL,
			ts_valid   INTEGER NOT NULL,
			ts_sec     INTEGER NOT NULL,
			ts_nsec    INTEGER NOT NULL,
			role       TEXT NOT NULL,
			content    TEXT NOT NULL,
			origin     TEXT NOT NULL,
			sender_id  TEXT NOT NULL,
			UNIQUE (source_key, seq)
		);

		CREATE INDEX IF NOT EXISTS idx_messages_source_seq ON messages(source_key, seq);
		CREATE INDEX IF NOT EXISTS idx_messages_source_role_ts ON messages(source_key, role, ts_valid, ts_sec, ts_nsec, seq);

		CREATE TABLE IF NOT EXISTS session_latest (
			source_key TEXT NOT NULL,
			role       TEXT NOT NULL,
			seq        INTEGER NOT NULL,
			ts_valid   INTEGER NOT NULL,
			ts_sec     INTEGER NOT NULL,
			ts_nsec    INTEGER NOT NULL,
			content    TEXT NOT NULL,
			origin     TEXT NOT NULL,
			sender_id  TEXT NOT NULL,
			PRIMARY KEY (source_key, role)
		) WITHOUT ROWID;
	`
	if _, err := conn.ExecContext(ctx, ddl); err != nil {
		return nil, fmt.Errorf("messageindex: create schema: %w", err)
	}

	hasFTS5 := true
	if _, err := conn.ExecContext(ctx, `CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(content_lower, tokenize='trigram case_sensitive 1')`); err != nil {
		hasFTS5 = false
	}

	ftsVal := "0"
	if hasFTS5 {
		ftsVal = "1"
	}
	if _, err := conn.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES ('schema_version', ?), ('has_fts5', ?), ('canonical_version', ?)`,
		strconv.Itoa(schemaVersion), ftsVal, canonicalParserVersion); err != nil {
		return nil, fmt.Errorf("messageindex: write schema metadata: %w", err)
	}

	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return nil, fmt.Errorf("messageindex: commit schema: %w", err)
	}
	committed = true
	return &store{db: db, dbPath: dbPath, hasFTS5: hasFTS5}, nil
}

func beginImmediate(ctx context.Context, conn *sql.Conn) error {
	backoff := 2 * time.Millisecond
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`)
		if err == nil {
			return nil
		}
		if !isBusySQLiteErr(err) || attempt >= 50 {
			return err
		}
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
		if backoff < 50*time.Millisecond {
			backoff *= 2
		}
	}
}

func (s *store) withWriteTx(ctx context.Context, fn func(conn *sql.Conn) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	mu := writeMuStripes.forPath(s.dbPath)
	mu.Lock()
	defer mu.Unlock()

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	if err := beginImmediate(ctx, conn); err != nil {
		return err
	}
	if err := fn(conn); err != nil {
		_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		return err
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		return err
	}
	return nil
}

func (s *store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	mu := lifecycleMuStripes.forPath(s.dbPath)
	mu.Lock()
	defer mu.Unlock()

	err := s.db.Close()
	s.db = nil
	_ = hardenDBFilePermissions(s.dbPath)
	return err
}

func (s *store) loadSources(ctx context.Context) (map[string]sourceRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT source_key, session_id, format, source_path, isolated,
		       stamp_valid, stamp_dev, stamp_ino, stamp_size,
		       stamp_mtime_sec, stamp_mtime_nsec, stamp_ctime_sec, stamp_ctime_nsec,
		       stamp_has_ctime, stamp_settled,
		       db_stamp_blob, committed_bytes, committed_hash, raw_bytes, raw_hash,
		       partial_tail, can_append, last_seq, checkpoint_json, updated_at_ns
		FROM sources`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[string]sourceRecord{}
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var (
			r                                                               sourceRecord
			isolated, stampValid, hasCTime, settled, partialTail, canAppend int
			dev, ino                                                        int64
		)
		if err := rows.Scan(
			&r.SourceKey, &r.SessionID, &r.Format, &r.SourcePath, &isolated,
			&stampValid, &dev, &ino, &r.Stamp.Size,
			&r.Stamp.MTimeSec, &r.Stamp.MTimeNsec, &r.Stamp.CTimeSec, &r.Stamp.CTimeNsec,
			&hasCTime, &settled,
			&r.DBStampBlob, &r.CommittedBytes, &r.CommittedHash, &r.RawBytes, &r.RawHash,
			&partialTail, &canAppend, &r.LastSeq, &r.CheckpointJSON, &r.UpdatedAtNs,
		); err != nil {
			return nil, err
		}
		r.Isolated = isolated != 0
		r.Stamp.Valid = stampValid != 0
		r.Stamp.Dev = uint64(dev)
		r.Stamp.Ino = uint64(ino)
		r.Stamp.HasCTime = hasCTime != 0
		r.Stamp.IsReg = r.Stamp.Valid
		r.StampSettled = settled != 0 && (!r.Stamp.Valid || r.Stamp.HasCTime)
		r.PartialTail = partialTail != 0
		r.CanAppend = canAppend != 0
		out[r.SourceKey] = r
	}
	return out, rows.Err()
}

func (s *store) loadSource(ctx context.Context, sourceKey string) (sourceRecord, bool, error) {
	var (
		r                                                               sourceRecord
		isolated, stampValid, hasCTime, settled, partialTail, canAppend int
		dev, ino                                                        int64
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT source_key, session_id, format, source_path, isolated,
		       stamp_valid, stamp_dev, stamp_ino, stamp_size,
		       stamp_mtime_sec, stamp_mtime_nsec, stamp_ctime_sec, stamp_ctime_nsec,
		       stamp_has_ctime, stamp_settled,
		       db_stamp_blob, committed_bytes, committed_hash, raw_bytes, raw_hash,
		       partial_tail, can_append, last_seq, checkpoint_json, updated_at_ns
		FROM sources
		WHERE source_key = ?`, sourceKey).Scan(
		&r.SourceKey, &r.SessionID, &r.Format, &r.SourcePath, &isolated,
		&stampValid, &dev, &ino, &r.Stamp.Size,
		&r.Stamp.MTimeSec, &r.Stamp.MTimeNsec, &r.Stamp.CTimeSec, &r.Stamp.CTimeNsec,
		&hasCTime, &settled,
		&r.DBStampBlob, &r.CommittedBytes, &r.CommittedHash, &r.RawBytes, &r.RawHash,
		&partialTail, &canAppend, &r.LastSeq, &r.CheckpointJSON, &r.UpdatedAtNs,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return sourceRecord{}, false, nil
	}
	if err != nil {
		return sourceRecord{}, false, err
	}
	r.Isolated = isolated != 0
	r.Stamp.Valid = stampValid != 0
	r.Stamp.Dev = uint64(dev)
	r.Stamp.Ino = uint64(ino)
	r.Stamp.HasCTime = hasCTime != 0
	r.Stamp.IsReg = r.Stamp.Valid
	r.StampSettled = settled != 0 && (!r.Stamp.Valid || r.Stamp.HasCTime)
	r.PartialTail = partialTail != 0
	r.CanAppend = canAppend != 0
	return r, true, nil
}

func (s *store) deleteSourceKeys(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		for start := 0; start < len(keys); start += sqlChunkSize {
			if err := ctx.Err(); err != nil {
				return err
			}
			chunk := keys[start:min(start+sqlChunkSize, len(keys))]
			if err := s.deleteSourceKeysConn(ctx, conn, chunk); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *store) deleteSourceKeysConn(ctx context.Context, conn *sql.Conn, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	ph := placeholders(len(keys))
	args := make([]any, len(keys))
	for i, k := range keys {
		args[i] = k
	}
	if s.hasFTS5 {
		if _, err := conn.ExecContext(ctx, `DELETE FROM messages_fts WHERE rowid IN (SELECT id FROM messages WHERE source_key IN (`+ph+`))`, args...); err != nil {
			return err
		}
	}
	res, err := conn.ExecContext(ctx, `DELETE FROM messages WHERE source_key IN (`+ph+`)`, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		s.deletedAny = true
	}
	if _, err := conn.ExecContext(ctx, `DELETE FROM session_latest WHERE source_key IN (`+ph+`)`, args...); err != nil {
		return err
	}
	res2, err := conn.ExecContext(ctx, `DELETE FROM sources WHERE source_key IN (`+ph+`)`, args...)
	if err != nil {
		return err
	}
	if n, _ := res2.RowsAffected(); n > 0 {
		s.deletedAny = true
	}
	return nil
}

func (s *store) markSourceSettled(ctx context.Context, sourceKey string, st axdir.FileStamp) error {
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `
			UPDATE sources SET stamp_settled = 1, updated_at_ns = ?
			WHERE source_key = ? AND stamp_size = ? AND stamp_mtime_sec = ? AND stamp_mtime_nsec = ? AND stamp_ctime_sec = ? AND stamp_ctime_nsec = ?`,
			time.Now().UTC().UnixNano(), sourceKey, st.Size, st.MTimeSec, st.MTimeNsec, st.CTimeSec, st.CTimeNsec)
		return err
	})
}

func (s *store) updateOpenCodeDBStamp(ctx context.Context, sourceKey string, expectedCommittedHash, dbStampBlob []byte) error {
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `
			UPDATE sources
			SET db_stamp_blob = ?, stamp_settled = 1, updated_at_ns = ?
			WHERE source_key = ? AND committed_hash = ?`,
			dbStampBlob, time.Now().UTC().UnixNano(), sourceKey, expectedCommittedHash)
		return err
	})
}

func (s *store) scrubIfDeleted(ctx context.Context) error {
	if !s.deletedAny {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	mu := writeMuStripes.forPath(s.dbPath)
	mu.Lock()
	defer mu.Unlock()

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	if s.hasFTS5 {
		// Merge away deleted FTS5 b-tree tombstones so deleted tokens are not retained.
		if err := beginImmediate(ctx, conn); err == nil {
			_, optErr := conn.ExecContext(ctx, `INSERT INTO messages_fts(messages_fts) VALUES('optimize')`)
			if optErr == nil {
				_, _ = conn.ExecContext(ctx, `COMMIT`)
			} else {
				_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
			}
		}
	}
	_, _ = conn.ExecContext(ctx, `PRAGMA incremental_vacuum`)
	_, _ = conn.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	_ = hardenDBFilePermissions(s.dbPath)
	s.deletedAny = false
	return nil
}

type pendingMessage struct {
	seq      int
	tsValid  int
	tsSec    int64
	tsNsec   int64
	role     string
	content  string
	origin   string
	senderID string
}

type boundedSourceWriter struct {
	st                     *store
	ctx                    context.Context
	sourceKey              string
	sessionID              string
	appendMode             bool
	baseSeq                int
	expectedCommittedBytes int64

	nextSeq         int
	buf             []pendingMessage
	bufBytes        int
	latestUser      *latestRow
	latestAssistant *latestRow

	mu      *sync.Mutex
	conn    *sql.Conn
	inTx    bool
	stmtMsg *sql.Stmt
	stmtFTS *sql.Stmt
}

func (s *store) newSourceWriter(ctx context.Context, sourceKey, sessionID string, appendMode bool, baseSeq int, expectedCommittedBytes int64) *boundedSourceWriter {
	return &boundedSourceWriter{
		st:                     s,
		ctx:                    ctx,
		sourceKey:              sourceKey,
		sessionID:              sessionID,
		appendMode:             appendMode,
		baseSeq:                baseSeq,
		expectedCommittedBytes: expectedCommittedBytes,
		nextSeq:                baseSeq,
	}
}

func (w *boundedSourceWriter) Add(m session.CanonicalMessage) error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	w.nextSeq++
	var tsValid int
	var tsSec, tsNsec int64
	if !m.Timestamp.IsZero() && m.Timestamp.Year() > 1 {
		u := m.Timestamp.UTC()
		tsValid = 1
		tsSec = u.Unix()
		tsNsec = int64(u.Nanosecond())
	}
	origin := defaultOrigin(m.Role)
	pm := pendingMessage{
		seq:      w.nextSeq,
		tsValid:  tsValid,
		tsSec:    tsSec,
		tsNsec:   tsNsec,
		role:     m.Role,
		content:  m.Text,
		origin:   origin,
		senderID: "",
	}
	if m.Role == "user" || m.Role == "assistant" {
		cand := latestRow{
			role:     m.Role,
			seq:      pm.seq,
			tsValid:  pm.tsValid,
			tsSec:    pm.tsSec,
			tsNsec:   pm.tsNsec,
			content:  pm.content,
			origin:   pm.origin,
			senderID: pm.senderID,
		}
		if m.Role == "user" {
			if w.latestUser == nil || isNewerLatest(cand, *w.latestUser) {
				cp := cand
				w.latestUser = &cp
			}
		} else {
			if w.latestAssistant == nil || isNewerLatest(cand, *w.latestAssistant) {
				cp := cand
				w.latestAssistant = &cp
			}
		}
	}
	w.buf = append(w.buf, pm)
	w.bufBytes += len(pm.content)
	if len(w.buf) >= writeBatchMaxRows || w.bufBytes >= writeBatchMaxBytes {
		return w.flush()
	}
	return nil
}

func (w *boundedSourceWriter) ensureTx() error {
	if w.inTx {
		return nil
	}
	if err := w.ctx.Err(); err != nil {
		return err
	}
	mu := writeMuStripes.forPath(w.st.dbPath)
	mu.Lock()
	conn, err := w.st.db.Conn(w.ctx)
	if err != nil {
		mu.Unlock()
		return err
	}
	if err := beginImmediate(w.ctx, conn); err != nil {
		_ = conn.Close()
		mu.Unlock()
		return err
	}
	w.mu = mu
	w.conn = conn
	w.inTx = true

	if w.appendMode {
		var curCommitted int64
		var curLastSeq int
		err := conn.QueryRowContext(w.ctx, `SELECT committed_bytes, last_seq FROM sources WHERE source_key = ?`, w.sourceKey).Scan(&curCommitted, &curLastSeq)
		if err != nil || curCommitted != w.expectedCommittedBytes || curLastSeq != w.baseSeq {
			w.Abort()
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			return errConcurrentAdvance
		}
	} else {
		// Remove previous data for this source AND any obsolete source_key for the same session.
		obsolete, err := w.findSessionSourceKeys(w.ctx, conn, w.sessionID)
		if err != nil {
			w.Abort()
			return err
		}
		if err := w.st.deleteSourceKeysConn(w.ctx, conn, obsolete); err != nil {
			w.Abort()
			return err
		}
	}

	stmtMsg, err := conn.PrepareContext(w.ctx, `
		INSERT INTO messages(source_key, session_id, seq, ts_valid, ts_sec, ts_nsec, role, content, origin, sender_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		w.Abort()
		return err
	}
	w.stmtMsg = stmtMsg

	if w.st.hasFTS5 {
		stmtFTS, err := conn.PrepareContext(w.ctx, `INSERT INTO messages_fts(rowid, content_lower) VALUES (?, ?)`)
		if err != nil {
			w.Abort()
			return err
		}
		w.stmtFTS = stmtFTS
	}
	return nil
}

func (w *boundedSourceWriter) findSessionSourceKeys(ctx context.Context, conn *sql.Conn, sessionID string) ([]string, error) {
	rows, err := conn.QueryContext(ctx, `SELECT source_key FROM sources WHERE session_id = ?`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := []string{w.sourceKey}
	seen := map[string]bool{w.sourceKey: true}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	return keys, rows.Err()
}

func (w *boundedSourceWriter) flush() error {
	if len(w.buf) == 0 {
		return nil
	}
	if err := w.ensureTx(); err != nil {
		return err
	}
	for i := range w.buf {
		if err := w.ctx.Err(); err != nil {
			return err
		}
		pm := &w.buf[i]
		res, err := w.stmtMsg.ExecContext(w.ctx,
			w.sourceKey, w.sessionID, pm.seq,
			pm.tsValid, pm.tsSec, pm.tsNsec,
			pm.role, pm.content, pm.origin, pm.senderID,
		)
		if err != nil {
			return err
		}
		if w.stmtFTS != nil {
			id, err := res.LastInsertId()
			if err != nil {
				return err
			}
			if _, err := w.stmtFTS.ExecContext(w.ctx, id, ftsIndexText(pm.content)); err != nil {
				return err
			}
		}
	}
	clear(w.buf)
	w.buf = w.buf[:0]
	w.bufBytes = 0
	return nil
}

func (w *boundedSourceWriter) Finish(meta sourceRecord) error {
	if err := w.ensureTx(); err != nil {
		return err
	}
	if err := w.flush(); err != nil {
		w.Abort()
		return err
	}

	// Update session_latest rows for user and assistant.
	for _, cand := range []*latestRow{w.latestUser, w.latestAssistant} {
		if cand == nil {
			continue
		}
		if w.appendMode {
			var cur latestRow
			err := w.conn.QueryRowContext(w.ctx,
				`SELECT role, seq, ts_valid, ts_sec, ts_nsec, content, origin, sender_id FROM session_latest WHERE source_key = ? AND role = ?`,
				w.sourceKey, cand.role,
			).Scan(&cur.role, &cur.seq, &cur.tsValid, &cur.tsSec, &cur.tsNsec, &cur.content, &cur.origin, &cur.senderID)
			if err == nil && !isNewerLatest(*cand, cur) {
				continue
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				w.Abort()
				return err
			}
		}
		if _, err := w.conn.ExecContext(w.ctx, `
			INSERT OR REPLACE INTO session_latest(source_key, role, seq, ts_valid, ts_sec, ts_nsec, content, origin, sender_id)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			w.sourceKey, cand.role, cand.seq,
			cand.tsValid, cand.tsSec, cand.tsNsec,
			cand.content, cand.origin, cand.senderID,
		); err != nil {
			w.Abort()
			return err
		}
	}

	meta.SourceKey = w.sourceKey
	meta.SessionID = w.sessionID
	meta.LastSeq = w.nextSeq
	meta.UpdatedAtNs = time.Now().UTC().UnixNano()

	if _, err := w.conn.ExecContext(w.ctx, `
		INSERT OR REPLACE INTO sources(
			source_key, session_id, format, source_path, isolated,
			stamp_valid, stamp_dev, stamp_ino, stamp_size,
			stamp_mtime_sec, stamp_mtime_nsec, stamp_ctime_sec, stamp_ctime_nsec,
			stamp_has_ctime, stamp_settled,
			db_stamp_blob, committed_bytes, committed_hash, raw_bytes, raw_hash,
			partial_tail, can_append, last_seq, checkpoint_json, updated_at_ns
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		meta.SourceKey, meta.SessionID, meta.Format, meta.SourcePath, boolToInt(meta.Isolated),
		boolToInt(meta.Stamp.Valid), int64(meta.Stamp.Dev), int64(meta.Stamp.Ino), meta.Stamp.Size,
		meta.Stamp.MTimeSec, meta.Stamp.MTimeNsec, meta.Stamp.CTimeSec, meta.Stamp.CTimeNsec,
		boolToInt(meta.Stamp.HasCTime), boolToInt(meta.StampSettled),
		meta.DBStampBlob, meta.CommittedBytes, meta.CommittedHash, meta.RawBytes, meta.RawHash,
		boolToInt(meta.PartialTail), boolToInt(meta.CanAppend), meta.LastSeq, meta.CheckpointJSON, meta.UpdatedAtNs,
	); err != nil {
		w.Abort()
		return err
	}

	w.closeStmts()
	if _, err := w.conn.ExecContext(w.ctx, `COMMIT`); err != nil {
		_, _ = w.conn.ExecContext(context.Background(), `ROLLBACK`)
		w.release()
		return err
	}
	w.release()
	return nil
}

func (w *boundedSourceWriter) closeStmts() {
	if w.stmtMsg != nil {
		_ = w.stmtMsg.Close()
		w.stmtMsg = nil
	}
	if w.stmtFTS != nil {
		_ = w.stmtFTS.Close()
		w.stmtFTS = nil
	}
}

func (w *boundedSourceWriter) release() {
	if w.conn != nil {
		_ = w.conn.Close()
		w.conn = nil
	}
	w.inTx = false
	if w.mu != nil {
		w.mu.Unlock()
		w.mu = nil
	}
}

func (w *boundedSourceWriter) Abort() {
	w.closeStmts()
	if w.inTx && w.conn != nil {
		_, _ = w.conn.ExecContext(context.Background(), `ROLLBACK`)
	}
	w.release()
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(n*2 - 1)
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('?')
	}
	return b.String()
}
