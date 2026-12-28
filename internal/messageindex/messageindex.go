package messageindex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/messageorigin"
	"github.com/agentswitch-org/ax/internal/session"
)

// Message represents one canonical local saved conversational message.
type Message struct {
	SessionID       string
	Seq             int
	Timestamp       time.Time
	Role            string
	Content         string
	Origin          string
	SenderSessionID string
}

// Options configures a Scan invocation.
type Options struct {
	// LatestOnly emits at most one most recent nonempty user message and one
	// most recent nonempty assistant message per authorized Session, ordered by
	// UTC timestamp (missing/zero timestamps sorted last) with deterministic
	// highest-Seq tiebreak. Contains is ignored when LatestOnly is true.
	LatestOnly bool

	// Contains is a conservative literal substring optimization for
	// LIKE %literal% (or quoted LIKE '%literal%' ESCAPE '\'). It is ignored
	// when LatestOnly is true, returns a superset of case-insensitive literal
	// matches with zero false negatives, and never treats SQL/FTS syntax
	// characters as wildcards or operators.
	Contains string

	// Optional exact Session ID, role and inclusive bounds. A time
	// bound excludes missing timestamps. LatestOnly ignores these filters.
	SessionID        string
	Role             string
	MinSeq, MaxSeq   *int64
	MinTime, MaxTime *time.Time

	// OmitAttribution skips origin/sender columns and late evidence lookup
	// when neither field is used. Ignored for LatestOnly.
	OmitAttribution bool
}

type scanMetrics struct {
	CacheHits           int
	DeltaReads          int
	FullReads           int
	OriginWindowQueries int
	QueryPath           string
}

var (
	metricsHookMu        sync.RWMutex
	metricsHook          func(scanMetrics)
	maxJSONLSyncAttempts = 4
	deltaFlushHookMu     sync.RWMutex
	beforeDeltaFlushHook func()
)

func runBeforeDeltaFlushHook() {
	deltaFlushHookMu.RLock()
	fn := beforeDeltaFlushHook
	deltaFlushHookMu.RUnlock()
	if fn != nil {
		fn()
	}
}

func recordScanMetrics(m scanMetrics) {
	metricsHookMu.RLock()
	fn := metricsHook
	metricsHookMu.RUnlock()
	if fn != nil {
		fn(m)
	}
}

func defaultOrigin(role string) string {
	switch role {
	case "assistant":
		return "agent"
	case "tool", "system":
		return "automation"
	default:
		// Never infer human from user role; future sender receipts are handled separately.
		return "unknown"
	}
}

type sourceKind uint8

const (
	kindJSONL sourceKind = iota + 1
	kindOpenCode
	kindAdapter
)

type scanTarget struct {
	sessionID   string
	format      string
	kind        sourceKind
	sourcePath  string
	rawFile     string
	adapterName string
	isolated    bool
	sourceKey   string
}

func makeSourceKey(format, sourcePath string, isolated bool, sessionID string) string {
	iso := "0"
	if isolated {
		iso = "1"
	}
	return format + "\x00" + sourcePath + "\x00" + iso + "\x00" + sessionID
}

func cleanAbsPath(p string) string {
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(p)
}

func buildScanTargets(sessions []session.Session) (targets []scanTarget, ambiguousIDs map[string]bool) {
	byID := make(map[string]scanTarget, len(sessions))
	ambiguousIDs = map[string]bool{}

	for _, s := range sessions {
		if s.Host != "" || s.NonAgent || s.LivePane != "" {
			continue
		}
		if s.ID == "" || axdir.ValidateSessionID(s.ID) != nil {
			continue
		}
		if s.AmbiguousHistory {
			ambiguousIDs[s.ID] = true
			continue
		}
		format := session.FormatForSession(s)
		var t scanTarget
		t.sessionID = s.ID
		t.format = format

		switch {
		case format == "opencode":
			if s.Database == "" {
				continue
			}
			t.kind = kindOpenCode
			t.sourcePath = cleanAbsPath(s.Database)
			t.isolated = s.Isolated
		case format == "antigravity" || format == "claude" || format == "pi" || format == "omp" || format == "codex" || format == "grok":
			if s.File == "" {
				continue
			}
			t.kind = kindJSONL
			t.sourcePath = cleanAbsPath(s.File)
		case strings.HasPrefix(format, "adapter:"):
			adapterName := strings.TrimPrefix(format, "adapter:")
			if adapterName == "" {
				continue
			}
			t.kind = kindAdapter
			t.adapterName = adapterName
			t.rawFile = s.File
			if s.File != "" {
				t.sourcePath = cleanAbsPath(s.File)
			}
		default:
			continue
		}
		t.sourceKey = makeSourceKey(t.format, t.sourcePath, t.isolated, t.sessionID)

		if prev, exists := byID[t.sessionID]; exists {
			if prev.sourceKey != t.sourceKey {
				ambiguousIDs[t.sessionID] = true
			}
			continue
		}
		byID[t.sessionID] = t
	}

	targets = make([]scanTarget, 0, len(byID))
	for id, t := range byID {
		if ambiguousIDs[id] {
			continue
		}
		targets = append(targets, t)
	}
	slices.SortFunc(targets, func(a, b scanTarget) int {
		return strings.Compare(a.sessionID, b.sessionID)
	})
	return targets, ambiguousIDs
}

type openCodeDBState struct {
	stamp     openCodeStamp
	stampBlob []byte
	cacheable bool
	missing   bool
	err       error
	reader    *session.OpenCodeCanonicalReader
}

type openCodeDBPool struct {
	byPath map[string]*openCodeDBState
}

func newOpenCodeDBPool() *openCodeDBPool {
	return &openCodeDBPool{byPath: map[string]*openCodeDBState{}}
}

func (p *openCodeDBPool) get(dbPath string) *openCodeDBState {
	if st, ok := p.byPath[dbPath]; ok {
		return st
	}
	stamp, cacheable, err := readOpenCodeStamp(dbPath)
	st := &openCodeDBState{
		stamp:     stamp,
		cacheable: cacheable,
		err:       err,
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			st.missing = true
		}
	} else if cacheable {
		st.stampBlob = stamp.encode()
	}
	p.byPath[dbPath] = st
	return st
}

func (p *openCodeDBPool) readerFor(dbPath string) (*session.OpenCodeCanonicalReader, error) {
	st := p.get(dbPath)
	if st.err != nil {
		return nil, st.err
	}
	if st.reader != nil {
		return st.reader, nil
	}
	r, err := session.NewOpenCodeCanonicalReader(dbPath)
	if err != nil {
		return nil, err
	}
	st.reader = r
	return r, nil
}

func (p *openCodeDBPool) closeAll() {
	for _, st := range p.byPath {
		if st.reader != nil {
			_ = st.reader.Close()
			st.reader = nil
		}
	}
}

// Scan synchronizes the local private message cache for the authorized local
// sessions and streams canonical saved conversational messages to emit.
//
// Only sessions present in sessions are scanned or emitted; directories are
// never searched to discover additional sessions. Individual unavailable,
// unreadable, unsupported, or corrupt histories are logged and excluded
// without poisoning the rest of the inventory, while cache security/storage
// errors, context cancellation, and emit errors are returned directly.
func Scan(ctx context.Context, cfg config.Config, sessions []session.Session, opts Options, emit func(Message) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if emit == nil {
		return errors.New("messageindex: emit callback must not be nil")
	}

	snap, err := OpenSnapshot(ctx, cfg, sessions)
	if err != nil {
		return err
	}
	defer snap.Close()
	return snap.Scan(ctx, opts, emit)
}

// Snapshot holds one read transaction on the authorized, synchronized index.
// Its cursors share a WAL snapshot and attribution overlay, not scan position.
type Snapshot struct {
	store   *store
	tx      *sql.Tx
	targets []scanTarget
	origins *messageorigin.Overlay
	metrics scanMetrics
}

// OpenSnapshot synchronizes only the supplied histories. The context must
// remain valid until Close; individual scans may use shorter-lived contexts.
func OpenSnapshot(ctx context.Context, cfg config.Config, sessions []session.Session) (*Snapshot, error) {
	s := &Snapshot{}
	if err := s.prepare(ctx, cfg, sessions); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// Close releases the pinned index after all scans have stopped.
func (s *Snapshot) Close() {
	if s.tx != nil {
		_ = s.tx.Rollback()
	}
	if s.store != nil {
		_ = s.store.Close()
	}
}

func (s *Snapshot) prepare(ctx context.Context, cfg config.Config, sessions []session.Session) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	targets, ambiguousIDs := buildScanTargets(sessions)
	if len(targets) == 0 {
		dbPath, err := resolveCacheDBPath(cfg, false)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		st, err := openStore(ctx, dbPath, false)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		defer st.Close()
		ocPool := newOpenCodeDBPool()
		defer ocPool.closeAll()
		if err := pruneDeadSources(ctx, st, nil, nil, ambiguousIDs, nil, ocPool); err != nil {
			return err
		}
		if err := st.scrubIfDeleted(ctx); err != nil {
			return err
		}
		return nil
	}

	dbPath, err := resolveCacheDBPath(cfg, true)
	if err != nil {
		return err
	}
	st, err := openStore(ctx, dbPath, true)
	if err != nil {
		return err
	}
	s.store = st

	cachedSources, err := st.loadSources(ctx)
	if err != nil {
		return fmt.Errorf("messageindex: load cached sources: %w", err)
	}

	readStart := time.Now()
	ocPool := newOpenCodeDBPool()
	defer ocPool.closeAll()

	var metrics scanMetrics
	activeTargets := make([]scanTarget, 0, len(targets))
	deadKeys := make([]string, 0)

	for _, t := range targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		cached, hasCached := cachedSources[t.sourceKey]
		var (
			ok  bool
			err error
		)
		switch t.kind {
		case kindJSONL:
			ok, err = syncJSONLTarget(ctx, st, t, cached, hasCached, readStart, &metrics)
		case kindOpenCode:
			ok, err = syncOpenCodeTarget(ctx, st, ocPool, t, cached, hasCached, &metrics)
		case kindAdapter:
			ok, err = syncAdapterTarget(ctx, st, cfg, t, cached, hasCached, readStart, &metrics)
		}
		if err != nil {
			return err
		}
		if ok {
			activeTargets = append(activeTargets, t)
		} else {
			if hasCached {
				deadKeys = append(deadKeys, t.sourceKey)
			}
		}
	}

	if err := pruneDeadSources(ctx, st, cachedSources, targets, ambiguousIDs, deadKeys, ocPool); err != nil {
		return err
	}
	if err := st.scrubIfDeleted(ctx); err != nil {
		return err
	}

	s.metrics = metrics
	s.targets = activeTargets
	if len(activeTargets) == 0 {
		return nil
	}
	s.tx, err = st.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	// BEGIN is deferred: actually read a page now, before a concurrent
	// refresher can change what the first (or only) cursor observes.
	var version string
	if err := s.tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&version); err != nil {
		return err
	}
	s.origins = messageorigin.Load()
	return nil
}

// Scan iterates in Session ID and sequence order, independently of previous
// scans. A SessionID filter can only narrow the original authorization set.
func (s *Snapshot) Scan(ctx context.Context, opts Options, emit func(Message) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	metrics := s.metrics
	defer func() { recordScanMetrics(metrics) }()
	targets := s.targets
	if opts.SessionID != "" && !opts.LatestOnly {
		i, ok := slices.BinarySearchFunc(targets, opts.SessionID, compareTargetID)
		if !ok {
			return nil
		}
		targets = targets[i : i+1]
	}
	if len(targets) == 0 {
		return nil
	}
	var err error
	if opts.OmitAttribution && !opts.LatestOnly {
		metrics.QueryPath, err = s.emitMessages(ctx, targets, opts, emit)
		return err
	}

	// Evidence can arrive after the harness writes a turn. Resolve each
	// self-contained session evidence window chronologically on read so
	// attribution is deterministic independent of query filters (full scan,
	// Contains, or LatestOnly) without rebuilding cached transcripts.
	origins := s.origins
	yield := func(m Message) error {
		if m.Role == "user" && !m.Timestamp.IsZero() {
			if win, resolved, ok := origins.EvidenceWindowFor(m.SessionID, m.Timestamp); ok {
				if !resolved {
					if i, found := slices.BinarySearchFunc(targets, m.SessionID, compareTargetID); found {
						metrics.OriginWindowQueries++
						cands, truncated, qErr := queryWindowUserTurns(ctx, s.tx, targets[i].sourceKey, win)
						if qErr != nil {
							return qErr
						}
						origins.ResolveWindow(m.SessionID, win, cands, truncated)
					}
				}
				if origin, sender := origins.Lookup(m.SessionID, m.Seq, m.Timestamp, m.Content); origin != "" {
					m.Origin, m.SenderSessionID = origin, sender
				}
			}
		}
		return emit(m)
	}
	if opts.LatestOnly {
		metrics.QueryPath = "latest_only"
		err = emitLatestOnly(ctx, s.tx, targets, yield)
	} else {
		metrics.QueryPath, err = s.emitMessages(ctx, targets, opts, yield)
	}
	return err
}

func compareTargetID(t scanTarget, id string) int {
	return strings.Compare(t.sessionID, id)
}

func pruneDeadSources(
	ctx context.Context,
	st *store,
	cachedSources map[string]sourceRecord,
	targets []scanTarget,
	ambiguousIDs map[string]bool,
	extraDead []string,
	ocPool *openCodeDBPool,
) error {
	if cachedSources == nil {
		var err error
		cachedSources, err = st.loadSources(ctx)
		if err != nil {
			return err
		}
	}
	if len(cachedSources) == 0 && len(extraDead) == 0 {
		return nil
	}

	activeKeys := make(map[string]bool, len(targets))
	activeSessionIDs := make(map[string]bool, len(targets))
	for _, t := range targets {
		activeKeys[t.sourceKey] = true
		activeSessionIDs[t.sessionID] = true
	}

	toDeleteSet := make(map[string]bool, len(extraDead))
	for _, k := range extraDead {
		toDeleteSet[k] = true
	}

	checked := 0
	for k, src := range cachedSources {
		checked++
		if checked&63 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if activeKeys[k] || toDeleteSet[k] {
			continue
		}
		if activeSessionIDs[src.SessionID] || ambiguousIDs[src.SessionID] {
			toDeleteSet[k] = true
			continue
		}
		switch {
		case src.Format == "opencode":
			if src.SourcePath == "" {
				toDeleteSet[k] = true
				continue
			}
			oc := ocPool.get(src.SourcePath)
			if oc.missing {
				toDeleteSet[k] = true
				continue
			}
			if oc.err != nil {
				continue
			}
			// If the DB stamp is unchanged, the session still exists (filtered call).
			if oc.cacheable && len(src.DBStampBlob) > 0 && bytes.Equal(oc.stampBlob, src.DBStampBlob) {
				continue
			}
			reader, rErr := ocPool.readerFor(src.SourcePath)
			if rErr != nil {
				continue
			}
			exists, eErr := reader.SessionExists(ctx, src.SessionID, src.Isolated)
			if eErr != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				continue
			}
			if !exists {
				toDeleteSet[k] = true
			}
		case strings.HasPrefix(src.Format, "adapter:") && src.SourcePath == "":
			// File-less external adapter records have no local stamp; never retain outside scope.
			toDeleteSet[k] = true
		default:
			if src.SourcePath == "" {
				toDeleteSet[k] = true
				continue
			}
			fs, sErr := axdir.StatPath(src.SourcePath)
			if errors.Is(sErr, os.ErrNotExist) || (sErr == nil && !fs.IsReg) {
				toDeleteSet[k] = true
			}
		}
	}

	if len(toDeleteSet) == 0 {
		return nil
	}
	pruneKeys := make([]string, 0, len(toDeleteSet))
	for k := range toDeleteSet {
		pruneKeys = append(pruneKeys, k)
	}
	slices.Sort(pruneKeys)
	return st.deleteSourceKeys(ctx, pruneKeys)
}

func syncJSONLTarget(
	ctx context.Context,
	st *store,
	t scanTarget,
	cached sourceRecord,
	hasCached bool,
	readStart time.Time,
	metrics *scanMetrics,
) (bool, error) {
	attempts := max(1, maxJSONLSyncAttempts)
	lastConflict := false
	for attempt := range attempts {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if attempt > 0 {
			reloaded, found, err := st.loadSource(ctx, t.sourceKey)
			if err != nil {
				return false, err
			}
			cached, hasCached = reloaded, found
		}

		// A settled, identical stamp needs no transcript data read.
		if hasCached && cached.StampSettled && cached.Stamp.Valid {
			stNow, err := axdir.StatPath(t.sourcePath)
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					axlog.Printf("messageindex: stat %s: %v", t.sourcePath, err)
				}
				return false, nil
			}
			if !stNow.IsReg {
				return false, nil
			}
			if sameFileStamp(stNow, cached.Stamp) {
				metrics.CacheHits++
				return true, nil
			}
		}

		f, err := os.Open(t.sourcePath)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				axlog.Printf("messageindex: open %s: %v", t.sourcePath, err)
			}
			return false, nil
		}
		ok, retry, err := syncOpenJSONLFile(ctx, st, f, t, cached, hasCached, readStart, metrics)
		_ = f.Close()
		if err != nil {
			return false, err
		}
		if !retry {
			return ok, nil
		}
		lastConflict = true
	}
	if !lastConflict {
		return false, nil
	}
	// Concurrent-advance retries exhausted: never classify a valid live source
	// as dead/prunable. Revalidate against the winning checkpoint or return a
	// retryable conflict error.
	return revalidateWinningJSONLCheckpoint(ctx, st, t, metrics)
}

func revalidateWinningJSONLCheckpoint(
	ctx context.Context,
	st *store,
	t scanTarget,
	metrics *scanMetrics,
) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	cached, hasCached, err := st.loadSource(ctx, t.sourceKey)
	if err != nil {
		return false, err
	}
	if !hasCached {
		return false, fmt.Errorf("%w: %s", ErrConcurrentUpdate, t.sessionID)
	}
	f, err := os.Open(t.sourcePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("%w: %s", ErrConcurrentUpdate, t.sessionID)
	}
	defer f.Close()
	cur, err := axdir.StatOpenFile(f)
	if err != nil {
		return false, fmt.Errorf("%w: %s", ErrConcurrentUpdate, t.sessionID)
	}
	if !cur.IsReg {
		return false, nil
	}
	if cached.StampSettled && cached.Stamp.Valid && sameFileStamp(cur, cached.Stamp) {
		metrics.CacheHits++
		return true, nil
	}
	if len(cached.RawHash) == sha256.Size && cur.Size == cached.RawBytes {
		h, readN, hErr := hashFilePrefix(ctx, f, cur.Size)
		if hErr != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return false, fmt.Errorf("%w: %s", ErrConcurrentUpdate, t.sessionID)
		}
		if readN == cur.Size && bytes.Equal(h.Sum(nil), cached.RawHash) {
			metrics.CacheHits++
			return true, nil
		}
	}
	return false, fmt.Errorf("%w: %s", ErrConcurrentUpdate, t.sessionID)
}

func syncOpenJSONLFile(
	ctx context.Context,
	st *store,
	f *os.File,
	t scanTarget,
	cached sourceRecord,
	hasCached bool,
	readStart time.Time,
	metrics *scanMetrics,
) (ok bool, retry bool, err error) {
	before, err := axdir.StatOpenFile(f)
	if err != nil || !before.IsReg {
		return false, false, nil
	}

	// Unsettled same-stamp (or same-size raw-hash after a concurrent advance)
	// check: verify raw SHA-256 without re-parsing JSONL or rewriting SQLite.
	sameStamp := hasCached && cached.Stamp.Valid && sameFileStamp(before, cached.Stamp)
	if sameStamp || (hasCached && !cached.Stamp.Valid && len(cached.RawHash) == sha256.Size && before.Size == cached.RawBytes) {
		if sameStamp && cached.StampSettled {
			metrics.CacheHits++
			return true, false, nil
		}
		if len(cached.RawHash) == sha256.Size && before.Size == cached.RawBytes {
			h, readN, hErr := hashFilePrefix(ctx, f, before.Size)
			if hErr != nil {
				if ctx.Err() != nil {
					return false, false, ctx.Err()
				}
				axlog.Printf("messageindex: hash %s: %v", t.sourcePath, hErr)
				return false, false, nil
			}
			if readN == before.Size && bytes.Equal(h.Sum(nil), cached.RawHash) {
				if sameStamp {
					if after, aErr := axdir.StatOpenFile(f); aErr == nil && sameFileStamp(after, before) && before.SettledAt(readStart) {
						_ = st.markSourceSettled(ctx, t.sourceKey, before)
					}
				}
				metrics.CacheHits++
				return true, false, nil
			}
			if _, sErr := f.Seek(0, io.SeekStart); sErr != nil {
				axlog.Printf("messageindex: seek %s: %v", t.sourcePath, sErr)
				return false, false, nil
			}
		}
	}

	// Append-only delta path using verified strict checkpoint.
	if hasCached && cached.CanAppend && cached.CommittedBytes > 0 && len(cached.CommittedHash) == sha256.Size &&
		before.Size > cached.CommittedBytes && (!before.HasCTime || (before.Dev == cached.Stamp.Dev && before.Ino == cached.Stamp.Ino)) {
		var cp session.MessageCheckpoint
		if json.Unmarshal([]byte(cached.CheckpointJSON), &cp) == nil && cp.CanAppend && cp.Format == t.format {
			prefixH, readN, hErr := hashFilePrefix(ctx, f, cached.CommittedBytes)
			if hErr != nil {
				if ctx.Err() != nil {
					return false, false, ctx.Err()
				}
				axlog.Printf("messageindex: hash prefix %s: %v", t.sourcePath, hErr)
				return false, false, nil
			}
			if readN == cached.CommittedBytes && bytes.Equal(prefixH.Sum(nil), cached.CommittedHash) {
				committedH, cErr1 := cloneSHA256(prefixH)
				rawH, cErr2 := cloneSHA256(prefixH)
				if cErr1 == nil && cErr2 == nil {
					w := st.newSourceWriter(ctx, t.sourceKey, t.sessionID, true, cached.LastSeq, cached.CommittedBytes)
					res, dErr := session.ReadCanonicalMessagesDeltaStrict(ctx, t.format, t.sessionID, f, t.sourcePath, committedH, rawH, cp, w.Add)
					if dErr != nil {
						w.Abort()
						if ctx.Err() != nil {
							return false, false, ctx.Err()
						}
						if errors.Is(dErr, errConcurrentAdvance) {
							return false, true, nil
						}
						if errors.Is(dErr, session.ErrMalformedRecord) || isSourceIOErr(dErr) {
							axlog.Printf("messageindex: delta read %s: %v", t.sourcePath, dErr)
							return false, false, nil
						}
						return false, false, dErr
					}

					runBeforeDeltaFlushHook()
					totalCommitted := cached.CommittedBytes + res.CommittedBytes
					totalRaw := cached.CommittedBytes + res.RawBytes
					meta := buildJSONLSourceMeta(t, f, before, readStart, totalCommitted, totalRaw, res)
					if fErr := w.Finish(meta); fErr != nil {
						if errors.Is(fErr, errConcurrentAdvance) {
							return false, true, nil
						}
						return false, false, fErr
					}
					metrics.DeltaReads++
					return true, false, nil
				}
			}
			if _, sErr := f.Seek(0, io.SeekStart); sErr != nil {
				axlog.Printf("messageindex: seek %s: %v", t.sourcePath, sErr)
				return false, false, nil
			}
		}
	}

	// Full strict parse from byte 0.
	w := st.newSourceWriter(ctx, t.sourceKey, t.sessionID, false, 0, 0)
	res, rErr := session.ReadCanonicalMessagesStrict(ctx, t.format, t.sessionID, f, t.sourcePath, w.Add)
	if rErr != nil {
		w.Abort()
		if ctx.Err() != nil {
			return false, false, ctx.Err()
		}
		if errors.Is(rErr, session.ErrMalformedRecord) {
			axlog.Printf("messageindex: malformed transcript %s: %v", t.sourcePath, rErr)
			return false, false, nil
		}
		// Treat non-store I/O failures on individual source files as unavailable history.
		if isSourceIOErr(rErr) {
			axlog.Printf("messageindex: read transcript %s: %v", t.sourcePath, rErr)
			return false, false, nil
		}
		return false, false, rErr
	}

	meta := buildJSONLSourceMeta(t, f, before, readStart, res.CommittedBytes, res.RawBytes, res)
	if fErr := w.Finish(meta); fErr != nil {
		return false, false, fErr
	}
	metrics.FullReads++
	return true, false, nil
}

func buildJSONLSourceMeta(
	t scanTarget,
	f *os.File,
	before axdir.FileStamp,
	readStart time.Time,
	totalCommitted, totalRaw int64,
	res session.MessageReadResult,
) sourceRecord {
	var stamp axdir.FileStamp
	var settled bool
	if after, err := axdir.StatOpenFile(f); err == nil && sameFileStamp(after, before) && totalRaw == after.Size {
		stamp = after
		settled = after.SettledAt(readStart)
	}
	cpBytes, _ := json.Marshal(res.Checkpoint)
	return sourceRecord{
		SourceKey:      t.sourceKey,
		SessionID:      t.sessionID,
		Format:         t.format,
		SourcePath:     t.sourcePath,
		Isolated:       t.isolated,
		Stamp:          stamp,
		StampSettled:   settled,
		CommittedBytes: totalCommitted,
		CommittedHash:  append([]byte(nil), res.CommittedHash[:]...),
		RawBytes:       totalRaw,
		RawHash:        append([]byte(nil), res.RawHash[:]...),
		PartialTail:    res.PartialTail,
		CanAppend:      res.Checkpoint.CanAppend,
		CheckpointJSON: string(cpBytes),
	}
}

func syncOpenCodeTarget(
	ctx context.Context,
	st *store,
	ocPool *openCodeDBPool,
	t scanTarget,
	cached sourceRecord,
	hasCached bool,
	metrics *scanMetrics,
) (bool, error) {
	oc := ocPool.get(t.sourcePath)
	if oc.err != nil {
		if !oc.missing {
			axlog.Printf("messageindex: stat opencode db %s: %v", t.sourcePath, oc.err)
		}
		return false, nil
	}

	if hasCached && oc.cacheable && len(cached.DBStampBlob) > 0 && bytes.Equal(oc.stampBlob, cached.DBStampBlob) {
		metrics.CacheHits++
		return true, nil
	}

	reader, err := ocPool.readerFor(t.sourcePath)
	if err != nil {
		axlog.Printf("messageindex: open opencode db %s: %v", t.sourcePath, err)
		return false, nil
	}

	var expectedHash []byte
	if hasCached && len(cached.CommittedHash) == sha256.Size {
		expectedHash = cached.CommittedHash
	}

	w := st.newSourceWriter(ctx, t.sourceKey, t.sessionID, false, 0, 0)
	res, unchanged, rErr := reader.ReadSessionIfChanged(ctx, t.sessionID, t.isolated, expectedHash, w.Add)
	if rErr != nil {
		w.Abort()
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		axlog.Printf("messageindex: read opencode session %s (%s): %v", t.sessionID, t.sourcePath, rErr)
		return false, nil
	}

	var dbStampBlob []byte
	var settled bool
	if oc.cacheable {
		if afterStamp, afterCacheable, aErr := readOpenCodeStamp(t.sourcePath); aErr == nil && afterCacheable {
			afterBlob := afterStamp.encode()
			if bytes.Equal(afterBlob, oc.stampBlob) {
				dbStampBlob = afterBlob
				settled = true
			}
		}
	}

	if unchanged {
		// History is byte-identical: skip DELETE/re-insert/FTS5 rewrite/vacuum
		// and only advance db_stamp_blob guarded by committed_hash.
		if settled && len(dbStampBlob) > 0 {
			if err := st.updateOpenCodeDBStamp(ctx, t.sourceKey, expectedHash, dbStampBlob); err != nil {
				return false, err
			}
		}
		metrics.CacheHits++
		return true, nil
	}

	meta := sourceRecord{
		SourceKey:     t.sourceKey,
		SessionID:     t.sessionID,
		Format:        t.format,
		SourcePath:    t.sourcePath,
		Isolated:      t.isolated,
		StampSettled:  settled,
		DBStampBlob:   dbStampBlob,
		CommittedHash: append([]byte(nil), res.CommittedHash[:]...),
		RawHash:       append([]byte(nil), res.RawHash[:]...),
	}
	if err := w.Finish(meta); err != nil {
		return false, err
	}
	metrics.FullReads++
	return true, nil
}

func syncAdapterTarget(
	ctx context.Context,
	st *store,
	cfg config.Config,
	t scanTarget,
	cached sourceRecord,
	hasCached bool,
	readStart time.Time,
	metrics *scanMetrics,
) (bool, error) {
	var fileBefore axdir.FileStamp
	var hasFileStamp bool
	if t.sourcePath != "" {
		stNow, err := axdir.StatPath(t.sourcePath)
		if err == nil && stNow.IsReg {
			fileBefore = stNow
			hasFileStamp = true
			if hasCached && cached.StampSettled && cached.Stamp.Valid && sameFileStamp(stNow, cached.Stamp) {
				metrics.CacheHits++
				return true, nil
			}
		} else if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
	}

	msgs, handled, err := session.ReadExternalCanonicalMessages(ctx, cfg, t.adapterName, t.sessionID, t.rawFile)
	if err != nil {
		return false, err
	}
	if !handled {
		return false, nil
	}

	digest := hashCanonicalMessages(msgs)
	var stamp axdir.FileStamp
	var settled bool
	if hasFileStamp {
		if after, aErr := axdir.StatPath(t.sourcePath); aErr == nil && sameFileStamp(after, fileBefore) {
			stamp = after
			settled = after.SettledAt(readStart)
		}
	}

	if hasCached && len(cached.RawHash) == sha256.Size && bytes.Equal(digest[:], cached.RawHash) {
		if settled && !cached.StampSettled && stamp.Valid {
			_ = st.markSourceSettled(ctx, t.sourceKey, stamp)
		}
		metrics.CacheHits++
		return true, nil
	}

	w := st.newSourceWriter(ctx, t.sourceKey, t.sessionID, false, 0, 0)
	for _, m := range msgs {
		if err := w.Add(m); err != nil {
			w.Abort()
			return false, err
		}
	}
	meta := sourceRecord{
		SourceKey:     t.sourceKey,
		SessionID:     t.sessionID,
		Format:        t.format,
		SourcePath:    t.sourcePath,
		Stamp:         stamp,
		StampSettled:  settled,
		CommittedHash: append([]byte(nil), digest[:]...),
		RawHash:       append([]byte(nil), digest[:]...),
	}
	if err := w.Finish(meta); err != nil {
		return false, err
	}
	metrics.FullReads++
	return true, nil
}

func hashCanonicalMessages(msgs []session.CanonicalMessage) [32]byte {
	h := sha256.New()
	var buf [8]byte
	writeLen := func(n int) {
		binary.LittleEndian.PutUint64(buf[:], uint64(n))
		_, _ = h.Write(buf[:])
	}
	writeLen(len(msgs))
	for _, m := range msgs {
		writeLen(len(m.Role))
		_, _ = io.WriteString(h, m.Role)
		writeLen(len(m.Text))
		_, _ = io.WriteString(h, m.Text)
		if !m.Timestamp.IsZero() {
			binary.LittleEndian.PutUint64(buf[:], uint64(m.Timestamp.UTC().Unix()))
			_, _ = h.Write(buf[:])
			binary.LittleEndian.PutUint64(buf[:], uint64(m.Timestamp.UTC().Nanosecond()))
			_, _ = h.Write(buf[:])
		} else {
			clear(buf[:])
			_, _ = h.Write(buf[:])
			_, _ = h.Write(buf[:])
		}
	}
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum
}

func hashFilePrefix(ctx context.Context, r io.Reader, n int64) (hash.Hash, int64, error) {
	h := sha256.New()
	if n == 0 {
		return h, 0, ctx.Err()
	}
	buf := make([]byte, 64*1024)
	var total int64
	for total < n {
		if err := ctx.Err(); err != nil {
			return nil, total, err
		}
		want := int64(len(buf))
		if rem := n - total; rem < want {
			want = rem
		}
		k, err := r.Read(buf[:want])
		if k > 0 {
			_, _ = h.Write(buf[:k])
			total += int64(k)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return h, total, nil
			}
			return nil, total, err
		}
	}
	return h, total, nil
}

func cloneSHA256(h hash.Hash) (hash.Hash, error) {
	state, err := h.(encoding.BinaryMarshaler).MarshalBinary()
	if err != nil {
		return nil, err
	}
	cp := sha256.New()
	if err := cp.(encoding.BinaryUnmarshaler).UnmarshalBinary(state); err != nil {
		return nil, err
	}
	return cp, nil
}

func isSourceIOErr(err error) bool {
	if err == nil {
		return false
	}
	var pe *os.PathError
	return errors.As(err, &pe) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, os.ErrPermission)
}
