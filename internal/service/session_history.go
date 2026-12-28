package service

import (
	"bytes"
	"cmp"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/charmbracelet/x/ansi"
)

const (
	maxHistoryPageBytes           = peerlink.MaxFrameBytes / 2 // allow RPC framing and encoding
	defaultHistoryCacheMaxEntries = 32
	defaultHistoryCacheMaxBytes   = 32 << 20
	defaultHistoryCacheMaxEntry   = 16 << 20
	defaultHistoryCacheTTL        = 2 * time.Minute
)

// Use exact, indexed Session identities. A prefix can change meaning between
// pages, and a pane-only handle could fall back to terminal capture in /turns.
func eventSessionID(id string) error {
	if !validFeedID(id) || !utf8.ValidString(id) {
		return ErrInvalidInput
	}
	if adopt.IsNativeID(id) || adopt.IsNonAgentID(id) {
		return ErrNotFound
	}
	return nil
}

func eventSessionKey(key string) (host, id string, remote bool, err error) {
	host, id, remote, err = splitPeerKey(key)
	if err != nil || !validSessionHost(host) || strings.TrimSpace(key) != key {
		return "", "", false, ErrInvalidInput
	}
	return host, id, remote, eventSessionID(id)
}

func (s *Service) localEventSession(ctx context.Context, id string) (session.Session, error) {
	_, row, err := s.localEventSessionWithConfig(ctx, id)
	return row, err
}

func (s *Service) localEventSessionWithConfig(ctx context.Context, id string) (config.Config, session.Session, error) {
	if err := eventSessionID(id); err != nil {
		return config.Config{}, session.Session{}, err
	}
	cfg, _, err := s.configAndMux()
	if err != nil {
		return config.Config{}, session.Session{}, err
	}
	rows := s.indexForTurns(ctx, cfg)
	if err := ctx.Err(); err != nil {
		return config.Config{}, session.Session{}, err
	}
	if s.CanonicalSessionKey(id) != id {
		return config.Config{}, session.Session{}, ErrNotFound
	}
	var row *session.Session
	for i := range rows {
		if rows[i].ID == id && rows[i].Host == "" && !rows[i].NonAgent {
			if row != nil || rows[i].AmbiguousHistory {
				return config.Config{}, session.Session{}, ErrAmbiguousID
			}
			row = &rows[i]
		}
	}
	if row == nil || row.Managed != (row.ManagedRunID != "") {
		return config.Config{}, session.Session{}, ErrNotFound
	}
	if run := row.ManagedRun; run != nil && (run.ID != id || run.RunID != row.ManagedRunID || run.Harness != row.Harness) {
		return config.Config{}, session.Session{}, ErrNotFound
	}
	return cfg, *row, nil
}

func historySourcePath(row session.Session) (format, path string, err error) {
	if row.File == "" && row.Database == "" && FreshPiRun(row) {
		return "", "", nil
	}
	if strings.HasPrefix(row.Harness, "adapter:") || strings.HasPrefix(row.Format, "adapter:") {
		return "", "", fmt.Errorf("%w: adapter has no forward history reader", ErrInvalidInput)
	}
	format = cmp.Or(row.Format, row.Harness)
	switch format {
	case "opencode":
		path = row.Database
	case "antigravity", "agy", "claude", "pi", "omp", "codex", "grok":
		path = row.File
	default:
		return "", "", fmt.Errorf("%w: no forward history reader", ErrInvalidInput)
	}
	if path == "" {
		return "", "", ErrNotFound
	}
	return format, path, nil
}

// The preview readers intentionally return no turns on I/O failure. A
// recovery page must not turn an absent journal or a search sidecar into
// evidence that the Session has no saved history.
func historySource(row session.Session) (os.FileInfo, error) {
	_, path, err := historySourcePath(row)
	if err != nil || path == "" {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, ErrNotFound
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, ErrNotFound
	}
	f.Close()
	return info, nil
}

// fileStamp captures Unix identity and change timestamps (including ctime,
// which advances on in-place rewrites and os.Chtimes alike). Non-Unix builds
// return ok=false from fileChangeStamp and fall back to full strict reads.
type fileStamp struct {
	dev       uint64
	ino       uint64
	size      int64
	mtimeSec  int64
	mtimeNsec int64
	ctimeSec  int64
	ctimeNsec int64
}

// openCodeStamp binds a cached SQLite history snapshot to the main database,
// WAL, and SHM files plus their SQLite/WAL headers (change counters and salts).
// shmHeader covers both 48-byte copies of SQLite's WalIndexHdr so mmap-backed
// WAL commits and torn mid-commit headers are both detected reliably.
type openCodeStamp struct {
	db        fileStamp
	dbHeader  [100]byte
	hasWAL    bool
	wal       fileStamp
	walHeader [32]byte
	hasSHM    bool
	shm       fileStamp
	shmHeader [96]byte
}

func readFileStampAndHeader(path string, hdr []byte) (st fileStamp, exists, stampOK bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fileStamp{}, false, false, nil
		}
		return fileStamp{}, false, false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return fileStamp{}, false, false, ErrNotFound
	}
	st, ok := fileChangeStamp(info)
	if !ok {
		return fileStamp{}, true, false, nil
	}
	if len(hdr) > 0 && st.size > 0 {
		if _, rErr := f.ReadAt(hdr[:min(int64(len(hdr)), st.size)], 0); rErr != nil && !errors.Is(rErr, io.EOF) {
			return fileStamp{}, true, false, rErr
		}
	}
	return st, true, true, nil
}

func openCodeChangeStamp(dbPath string) (openCodeStamp, bool, error) {
	var out openCodeStamp
	dbSt, exists, ok, err := readFileStampAndHeader(dbPath, out.dbHeader[:])
	if err != nil || !exists {
		return openCodeStamp{}, false, ErrNotFound
	}
	if !ok {
		return openCodeStamp{}, false, nil
	}
	out.db = dbSt

	walSt, walExists, walOK, err := readFileStampAndHeader(dbPath+"-wal", out.walHeader[:])
	if err != nil || (walExists && !walOK) {
		return openCodeStamp{}, false, nil
	}
	out.hasWAL, out.wal = walExists, walSt

	shmSt, shmExists, shmOK, err := readFileStampAndHeader(dbPath+"-shm", out.shmHeader[:])
	if err != nil || (shmExists && (!shmOK || shmSt.size < int64(len(out.shmHeader)) || !bytes.Equal(out.shmHeader[:48], out.shmHeader[48:]))) {
		return openCodeStamp{}, false, nil
	}
	out.hasSHM, out.shm = shmExists, shmSt

	if jInfo, jErr := os.Stat(dbPath + "-journal"); jErr == nil {
		if jInfo.Size() > 0 {
			return openCodeStamp{}, false, nil
		}
	} else if !errors.Is(jErr, os.ErrNotExist) {
		return openCodeStamp{}, false, nil
	}
	return out, true, nil
}

type historySnapshotKey struct {
	host      string
	sessionID string
	runID     string
	format    string
	source    string
	isolated  bool
}

// historySnapshot is immutable once published into historySnapshotCache.
type historySnapshot struct {
	key              historySnapshotKey
	pageSessionID    string
	turns            []session.Turn // sanitized via eventTurn(raw, false)
	sizes            []int          // marshaled JSON bytes for turns[:firstOversize]
	digests          [][32]byte     // cursor prefix SHA-256 at turn counts 0..len(sizes)
	hashState        []byte         // sha256 state at len(sizes) for incremental appends
	firstOversize    int            // -1 if no turn exceeds maxHistoryPageBytes
	oversizeErr      string
	committedOffset  int64
	committedHash    [32]byte
	rawSize          int64
	rawHash          [32]byte
	partialTail      bool
	checkpoint       session.HistoryCheckpoint
	hasStamp         bool
	stamp            fileStamp
	hasOpenCodeStamp bool
	ocStamp          openCodeStamp
	memBytes         int64
	lastUsed         time.Time
}

type historySnapshotCache struct {
	mu         sync.Mutex
	entries    map[historySnapshotKey]*list.Element
	lru        *list.List
	totalBytes int64
	maxEntries int
	maxBytes   int64
	maxEntry   int64
	ttl        time.Duration
	nowFn      func() time.Time
}

func (c *historySnapshotCache) initLocked() {
	if c.entries == nil {
		c.entries = make(map[historySnapshotKey]*list.Element)
		c.lru = list.New()
	}
	if c.maxEntries <= 0 {
		c.maxEntries = defaultHistoryCacheMaxEntries
	}
	if c.maxBytes <= 0 {
		c.maxBytes = defaultHistoryCacheMaxBytes
	}
	if c.maxEntry <= 0 {
		c.maxEntry = defaultHistoryCacheMaxEntry
	}
	if c.ttl <= 0 {
		c.ttl = defaultHistoryCacheTTL
	}
	if c.nowFn == nil {
		c.nowFn = time.Now
	}
}

func (c *historySnapshotCache) removeElemLocked(el *list.Element) {
	snap := el.Value.(*historySnapshot)
	c.lru.Remove(el)
	delete(c.entries, snap.key)
	c.totalBytes -= snap.memBytes
}

func (c *historySnapshotCache) evictExpiredLocked(now time.Time) {
	for el := c.lru.Back(); el != nil; {
		prev := el.Prev()
		snap := el.Value.(*historySnapshot)
		if now.Sub(snap.lastUsed) <= c.ttl {
			break
		}
		c.removeElemLocked(el)
		el = prev
	}
}

func (c *historySnapshotCache) get(key historySnapshotKey) *historySnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.initLocked()
	now := c.nowFn()
	c.evictExpiredLocked(now)
	el, ok := c.entries[key]
	if !ok {
		return nil
	}
	snap := el.Value.(*historySnapshot)
	snap.lastUsed = now
	c.lru.MoveToFront(el)
	return snap
}

func (c *historySnapshotCache) deleteSessionLocked(host, sessionID string) {
	for k, el := range c.entries {
		if k.host == host && k.sessionID == sessionID {
			c.removeElemLocked(el)
		}
	}
}

func (c *historySnapshotCache) deleteSession(host, sessionID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries != nil {
		c.deleteSessionLocked(host, sessionID)
	}
}

func (c *historySnapshotCache) put(snap *historySnapshot) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.initLocked()
	now := c.nowFn()
	c.evictExpiredLocked(now)
	c.deleteSessionLocked(snap.key.host, snap.key.sessionID)
	if snap.memBytes > c.maxEntry || snap.memBytes > c.maxBytes {
		return
	}
	for (len(c.entries) >= c.maxEntries || c.totalBytes+snap.memBytes > c.maxBytes) && c.lru.Len() > 0 {
		c.removeElemLocked(c.lru.Back())
	}
	snap.lastUsed = now
	c.entries[snap.key] = c.lru.PushFront(snap)
	c.totalBytes += snap.memBytes
}

func estimateSnapshotBytes(turns []session.Turn, sizes []int, digests [][32]byte, cp session.HistoryCheckpoint) int64 {
	total := int64(256 + len(sizes)*8 + len(digests)*32)
	for i := range turns {
		total += 96 + int64(len(turns[i].Role)+len(turns[i].Text)+len(turns[i].Model))
		for _, item := range turns[i].Trace {
			total += 96 + int64(len(item.Kind)+len(item.ID)+len(item.Name)+len(item.Category)+len(item.Status))
		}
	}
	for id := range cp.PriorToolIDs {
		total += 24 + int64(len(id))
	}
	return total
}

func formatHistoryCursor(count int, digest [32]byte) string {
	return strconv.Itoa(count) + "." + base64.RawURLEncoding.EncodeToString(digest[:])
}

func sumSHA256(h hash.Hash) [32]byte {
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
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

func initHistoryCursorHash(pageSessionID, run string) (hash.Hash, error) {
	h := sha256.New()
	enc := json.NewEncoder(h)
	if err := enc.Encode(pageSessionID); err != nil {
		return nil, err
	}
	if run != "" {
		if err := enc.Encode(run); err != nil {
			return nil, err
		}
	}
	return h, nil
}

func pageSessionID(host, id string) string {
	if host != "" {
		return host + "/" + id
	}
	return id
}

func buildHistorySnapshot(ctx context.Context, key historySnapshotKey, res session.HistoryReadResult, base *historySnapshot) (*historySnapshot, error) {
	psid := pageSessionID(key.host, key.sessionID)
	var (
		h             hash.Hash
		turns         []session.Turn
		sizes         []int
		digests       [][32]byte
		firstOversize = -1
		oversizeErr   string
		err           error
	)
	if base != nil {
		h = sha256.New()
		if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(base.hashState); err != nil {
			return nil, err
		}
		turns = make([]session.Turn, len(base.turns), len(base.turns)+len(res.Turns))
		copy(turns, base.turns)
		sizes = make([]int, len(base.sizes), len(base.sizes)+len(res.Turns))
		copy(sizes, base.sizes)
		digests = make([][32]byte, len(base.digests), len(base.digests)+len(res.Turns))
		copy(digests, base.digests)
		firstOversize = base.firstOversize
		oversizeErr = base.oversizeErr
	} else {
		h, err = initHistoryCursorHash(psid, key.runID)
		if err != nil {
			return nil, err
		}
		turns = make([]session.Turn, 0, len(res.Turns))
		sizes = make([]int, 0, len(res.Turns))
		digests = make([][32]byte, 0, len(res.Turns)+1)
		digests = append(digests, sumSHA256(h))
	}

	for _, raw := range res.Turns {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if raw.Role == "screen" {
			return nil, ErrNotFound
		}
		turn, _ := eventTurn(raw, false)
		if turn.Role == "" {
			continue
		}
		if firstOversize < 0 {
			if len(turn.Text) > maxHistoryPageBytes {
				firstOversize = len(turns)
				oversizeErr = fmt.Sprintf("single history turn exceeds %d bytes", maxHistoryPageBytes)
			} else {
				body, mErr := json.Marshal(turn)
				if mErr != nil {
					return nil, mErr
				}
				if len(body) > maxHistoryPageBytes {
					firstOversize = len(turns)
					oversizeErr = fmt.Sprintf("single history turn exceeds %d encoded bytes", maxHistoryPageBytes)
				} else {
					h.Write(body)
					sizes = append(sizes, len(body))
					digests = append(digests, sumSHA256(h))
				}
			}
		}
		turns = append(turns, turn)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	hashState, err := h.(encoding.BinaryMarshaler).MarshalBinary()
	if err != nil {
		return nil, err
	}
	cp := res.Checkpoint
	if firstOversize >= 0 {
		cp.CanAppend = false
	}
	committedOffset := res.CommittedBytes
	rawSize := res.RawBytes
	if base != nil {
		committedOffset += base.committedOffset
		rawSize += base.committedOffset
	}
	snap := &historySnapshot{
		key:             key,
		pageSessionID:   psid,
		turns:           slices.Clip(turns),
		sizes:           slices.Clip(sizes),
		digests:         slices.Clip(digests),
		hashState:       hashState,
		firstOversize:   firstOversize,
		oversizeErr:     oversizeErr,
		committedOffset: committedOffset,
		committedHash:   res.CommittedHash,
		rawSize:         rawSize,
		rawHash:         res.RawHash,
		partialTail:     res.PartialTail,
		checkpoint:      cp,
	}
	snap.memBytes = estimateSnapshotBytes(snap.turns, snap.sizes, snap.digests, snap.checkpoint)
	return snap, nil
}

func cloneEventTurn(t session.Turn) session.Turn {
	if t.Tokens != nil {
		cp := *t.Tokens
		t.Tokens = &cp
	}
	if len(t.Trace) > 0 {
		t.Trace = slices.Clone(t.Trace)
	}
	return t
}

func (snap *historySnapshot) page(ctx context.Context, req peerlink.HistoryReq) (peerlink.HistoryPage, error) {
	page := peerlink.HistoryPage{SessionID: snap.pageSessionID, Turns: []session.Turn{}}
	after, err := historyPosition(req.After)
	if err != nil || req.Limit < 1 || req.Limit > 500 {
		return page, fmt.Errorf("%w: invalid history cursor or limit", ErrInvalidInput)
	}
	if err := ctx.Err(); err != nil {
		return page, err
	}
	if after > len(snap.sizes) {
		page.Reset = true
		return page, nil
	}
	if req.After != "0" && formatHistoryCursor(after, snap.digests[after]) != req.After {
		page.Reset = true
		return page, nil
	}
	total := len(snap.turns)
	size := 0
	for i := after; i < total; i++ {
		if err := ctx.Err(); err != nil {
			return page, err
		}
		if len(page.Turns) == req.Limit {
			page.More = true
			break
		}
		if snap.firstOversize >= 0 && i >= snap.firstOversize {
			return peerlink.HistoryPage{}, fmt.Errorf("%w: %s", ErrInvalidInput, snap.oversizeErr)
		}
		turnSize := snap.sizes[i]
		if size+turnSize > maxHistoryPageBytes {
			page.More = true
			break
		}
		page.Turns = append(page.Turns, cloneEventTurn(snap.turns[i]))
		size += turnSize
	}
	end := after + len(page.Turns)
	page.Cursor = formatHistoryCursor(end, snap.digests[end])
	return page, nil
}

func hashFilePrefix(ctx context.Context, r io.Reader, n int64) (hash.Hash, int64, error) {
	h := sha256.New()
	if n == 0 {
		return h, 0, ctx.Err()
	}
	buf := make([]byte, 64*1024)
	var readTotal int64
	for readTotal < n {
		if err := ctx.Err(); err != nil {
			return nil, readTotal, err
		}
		want := int64(len(buf))
		if rem := n - readTotal; rem < want {
			want = rem
		}
		k, err := r.Read(buf[:want])
		if k > 0 {
			_, _ = h.Write(buf[:k])
			readTotal += int64(k)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return h, readTotal, nil
			}
			return nil, readTotal, err
		}
	}
	return h, readTotal, nil
}

func historyReadErr(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrInvalidInput) || errors.Is(err, ErrAmbiguousID) {
		return err
	}
	return fmt.Errorf("session history unreadable: %w", err)
}

func (s *Service) failHistoryRead(ctx context.Context, key historySnapshotKey, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	s.historyCache.deleteSession(key.host, key.sessionID)
	return historyReadErr(ctx, err)
}

func (s *Service) loadHistorySnapshot(ctx context.Context, host string, row session.Session) (*historySnapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	format, source, err := historySourcePath(row)
	if err != nil {
		return nil, err
	}
	if source == "" {
		// Verified pre-save managed Pi run with no transcript file yet.
		key := historySnapshotKey{host: host, sessionID: row.ID, runID: row.ManagedRunID}
		return buildHistorySnapshot(ctx, key, session.HistoryReadResult{}, nil)
	}
	key := historySnapshotKey{
		host:      host,
		sessionID: row.ID,
		runID:     row.ManagedRunID,
		format:    format,
		source:    source,
		isolated:  row.Isolated,
	}
	if format == "opencode" {
		return s.loadOpenCodeSnapshot(ctx, key, row)
	}
	return s.loadJSONLSnapshot(ctx, key, row)
}

func (s *Service) loadOpenCodeSnapshot(ctx context.Context, key historySnapshotKey, row session.Session) (*historySnapshot, error) {
	before, stampOK, err := openCodeChangeStamp(row.Database)
	if err != nil {
		s.historyCache.deleteSession(key.host, key.sessionID)
		return nil, ErrNotFound
	}
	if stampOK {
		if cached := s.historyCache.get(key); cached != nil && cached.hasOpenCodeStamp && cached.ocStamp == before {
			return cached, nil
		}
	}
	res, err := session.ReadOpenCodeHistoryStrict(ctx, row.Database, row.ID, row.Isolated)
	if err != nil {
		return nil, s.failHistoryRead(ctx, key, err)
	}
	snap, err := buildHistorySnapshot(ctx, key, res, nil)
	if err != nil {
		return nil, err
	}
	if stampOK {
		if after, ok, aErr := openCodeChangeStamp(row.Database); aErr == nil && ok && after == before {
			snap.ocStamp, snap.hasOpenCodeStamp = after, true
			s.historyCache.put(snap)
		} else {
			s.historyCache.deleteSession(key.host, key.sessionID)
		}
	}
	return snap, nil
}

func (s *Service) cacheJSONLSnapshot(f *os.File, key historySnapshotKey, before fileStamp, stampOK bool, snap *historySnapshot) {
	if !stampOK {
		return
	}
	if infoAfter, err := f.Stat(); err == nil {
		if after, ok := fileChangeStamp(infoAfter); ok && after == before && snap.rawSize == after.size {
			snap.stamp, snap.hasStamp = after, true
			s.historyCache.put(snap)
			return
		}
	}
	s.historyCache.deleteSession(key.host, key.sessionID)
}

func (s *Service) tryDeltaJSONLSnapshot(ctx context.Context, f *os.File, key historySnapshotKey, row session.Session, before fileStamp, cached *historySnapshot) (*historySnapshot, bool, error) {
	if before.dev != cached.stamp.dev || before.ino != cached.stamp.ino ||
		before.size <= cached.committedOffset || cached.committedOffset <= 0 ||
		!cached.checkpoint.CanAppend || cached.firstOversize >= 0 {
		return nil, false, nil
	}
	prefixH, readN, err := hashFilePrefix(ctx, f, cached.committedOffset)
	if err != nil {
		return nil, false, s.failHistoryRead(ctx, key, err)
	}
	if readN == cached.committedOffset && sumSHA256(prefixH) == cached.committedHash {
		committedH, cErr1 := cloneSHA256(prefixH)
		rawH, cErr2 := cloneSHA256(prefixH)
		if cErr1 == nil && cErr2 == nil {
			delta, dErr := session.ReadHistoryDeltaStrict(ctx, key.format, row.ID, f, row.File, committedH, rawH, cached.checkpoint)
			if dErr != nil {
				return nil, false, s.failHistoryRead(ctx, key, dErr)
			}
			if !delta.TouchedPrior {
				snap, bErr := buildHistorySnapshot(ctx, key, delta, cached)
				if bErr != nil {
					return nil, false, bErr
				}
				return snap, true, nil
			}
		}
	}
	if _, sErr := f.Seek(0, io.SeekStart); sErr != nil {
		s.historyCache.deleteSession(key.host, key.sessionID)
		return nil, false, historyReadErr(ctx, sErr)
	}
	return nil, false, nil
}

func (s *Service) loadJSONLSnapshot(ctx context.Context, key historySnapshotKey, row session.Session) (*historySnapshot, error) {
	f, err := os.Open(row.File)
	if err != nil {
		s.historyCache.deleteSession(key.host, key.sessionID)
		return nil, ErrNotFound
	}
	defer f.Close()
	infoBefore, err := f.Stat()
	if err != nil || !infoBefore.Mode().IsRegular() {
		s.historyCache.deleteSession(key.host, key.sessionID)
		return nil, ErrNotFound
	}
	before, stampOK := fileChangeStamp(infoBefore)

	if stampOK {
		if cached := s.historyCache.get(key); cached != nil && cached.hasStamp {
			if cached.stamp == before {
				return cached, nil
			}
			snap, ok, dErr := s.tryDeltaJSONLSnapshot(ctx, f, key, row, before, cached)
			if dErr != nil {
				return nil, dErr
			}
			if ok {
				s.cacheJSONLSnapshot(f, key, before, stampOK, snap)
				return snap, nil
			}
		}
	}

	res, err := session.ReadHistoryStrict(ctx, key.format, row.ID, f, row.File)
	if err != nil {
		return nil, s.failHistoryRead(ctx, key, err)
	}
	snap, err := buildHistorySnapshot(ctx, key, res, nil)
	if err != nil {
		return nil, err
	}
	s.cacheJSONLSnapshot(f, key, before, stampOK, snap)
	return snap, nil
}

func eventText(text string, limit int) string {
	if strings.ContainsRune(text, '\x1b') {
		text = ansi.Strip(text)
	}
	text = strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, text)
	if limit > 0 && len(text) > limit {
		for !utf8.RuneStart(text[limit]) {
			limit--
		}
		return text[:limit]
	}
	return text
}

// Trace summaries can contain commands and thought headings. Project only
// public tool identity and completion fields, even for legacy remote replies.
func eventTurn(t session.Turn, bounded bool) (session.Turn, bool) {
	out := session.Turn{Role: t.Role, Time: t.Time, Tokens: t.Tokens, Model: eventText(t.Model, 256)}
	clipped := false
	switch t.Role {
	case "user", "assistant", "error":
		limit := 0
		if bounded {
			limit = 16 << 10
			clipped = len(t.Text) > limit
		}
		out.Text = eventText(t.Text, limit)
	case "trace":
		items := t.Trace
		if bounded && len(items) > 32 {
			items, clipped = items[len(items)-32:], true
		}
		for _, item := range items {
			switch item.Kind {
			case "tool", "subagent", "plan":
				out.Trace = append(out.Trace, session.TraceItem{
					Kind: item.Kind, ID: eventText(item.ID, 256), Name: eventText(item.Name, 128),
					Category: eventText(item.Category, 64), Status: eventText(item.Status, 32),
					Time: item.Time, Duration: item.Duration,
				})
			}
		}
		if len(out.Trace) == 0 {
			return session.Turn{}, clipped
		}
	default:
		return session.Turn{}, false
	}
	return out, clipped
}

// ReadHistoryPage is opt-in. Ordinary /turns and legacy peer turns remain
// newest-N projections. Rebuild from the owner on explicit gap repair only;
// retaining an unbounded replay journal in the gateway would outlive viewers.
func (s *Service) ReadHistoryPage(ctx context.Context, key, after string, limit int) (peerlink.HistoryPage, error) {
	var page peerlink.HistoryPage
	host, id, remote, err := eventSessionKey(key)
	if err != nil {
		return page, err
	}
	start, err := historyPosition(after)
	if err != nil || limit < 1 || limit > 500 {
		return page, ErrInvalidInput
	}
	req := peerlink.HistoryReq{SessionID: id, After: after, Limit: limit}
	if !remote {
		return s.LocalHistoryPage(ctx, req)
	}
	cfg, _, err := s.configAndMux()
	if err != nil {
		return page, err
	}
	r, _, err := s.resolvePeerRouteInfo(cfg, key, nil)
	if err != nil {
		return page, err
	}
	if r.id != id {
		return page, ErrNotFound
	}
	req.Host = host
	// Unlike a bool zero value, omission of more is not an end-of-history
	// signal. Older peers may return an unrelated tail response.
	var response struct {
		peerlink.HistoryPage
		More *bool `json:"more"`
	}
	if r.relay {
		rctx, cancel := context.WithTimeout(ctx, peerActionTimeout)
		defer cancel()
		if err := r.conn.Call(rctx, peerlink.MethodHistoryPage, req, &response); err != nil {
			return page, mapRelayErr("read history page (requires an updated connector)", host, err)
		}
		if _, err := s.requireExpectedRelayConn(host, r.conn); err != nil {
			return page, err
		}
	} else {
		h, _ := findConfiguredHost(cfg, host)
		cmd, err := remoteAXCommand(h, false, "read", "--history-page")
		if err != nil {
			return page, err
		}
		input, err := json.Marshal(req)
		if err != nil {
			return page, err
		}
		if len(input) > 4096 {
			return page, ErrInvalidInput
		}
		out, err := execSSHCommandStdin(ctx, h, cmd, peerActionTimeout, "read history page (requires an updated peer)", input, peerlink.MaxFrameBytes)
		if err != nil {
			return page, err
		}
		if err := json.Unmarshal(out, &response); err != nil {
			return page, fmt.Errorf("history page unavailable; update ax on %s", host)
		}
	}
	if err := s.checkHistoryOwner(cfg, host, id, r.relay, r.conn); err != nil {
		return page, err
	}
	page = response.HistoryPage
	if page.SessionID != key {
		return peerlink.HistoryPage{}, ErrNotFound
	}
	if page.Reset {
		return peerlink.HistoryPage{SessionID: key, Reset: true}, nil
	}
	end, err := historyPosition(page.Cursor)
	if err != nil || page.Cursor == "0" || page.Turns == nil || response.More == nil || len(page.Turns) > limit ||
		end-start != len(page.Turns) || len(page.Turns) == 0 && (*response.More || after != "0" && page.Cursor != after) {
		return peerlink.HistoryPage{}, fmt.Errorf("invalid history page from %s; check peer version", host)
	}
	page.More = *response.More
	for i, turn := range page.Turns {
		safe, _ := eventTurn(turn, false)
		if safe.Role == "" {
			return peerlink.HistoryPage{}, ErrInvalidInput
		}
		page.Turns[i] = safe
	}
	return page, nil
}

// A slow RPC must not return a namesake's history after the host is
// repointed, reconnected, or the requested ID becomes an alias.
func (s *Service) checkHistoryOwner(cfg config.Config, host, id string, relay bool, conn *peerlink.Conn) error {
	current, _, err := s.configAndMux()
	if err != nil {
		return err
	}
	r, _, err := s.resolvePeerRouteInfo(current, host+"/"+id, nil)
	if err != nil || r.host != host || r.id != id || relay != r.relay || r.conn != conn {
		return ErrNotFound
	}
	if !relay {
		before, _ := findConfiguredHost(cfg, host)
		after, ok := findConfiguredHost(current, host)
		if !ok || sshTargetKey(before) != sshTargetKey(after) {
			return ErrNotFound
		}
	}
	return nil
}

// ServeHistoryPage runs on the SSH owner with no picker or mux discovery.
func ServeHistoryPage(ctx context.Context, input io.Reader, output io.Writer) error {
	var req peerlink.HistoryReq
	data, err := io.ReadAll(io.LimitReader(input, 4097))
	if err != nil {
		return err
	}
	if len(data) > 4096 {
		return ErrInvalidInput
	}
	if err := json.Unmarshal(data, &req); err != nil {
		return err
	}
	svc := New(Options{LocalOnly: true, Mux: mux.New("none")})
	page, err := svc.LocalHistoryPage(ctx, req)
	if err != nil {
		return err
	}
	return json.NewEncoder(output).Encode(page)
}

// LocalHistoryPage is also the one-hop relay endpoint. Host scopes the cursor
// but does not select a transport or participate in local Session resolution.
func (s *Service) LocalHistoryPage(ctx context.Context, req peerlink.HistoryReq) (peerlink.HistoryPage, error) {
	if _, err := historyPosition(req.After); err != nil || req.Limit < 1 || req.Limit > 500 || !validSessionHost(req.Host) {
		return peerlink.HistoryPage{}, ErrInvalidInput
	}
	row, err := s.localEventSession(ctx, req.SessionID)
	if err != nil {
		return peerlink.HistoryPage{}, err
	}
	snap, err := s.loadHistorySnapshot(ctx, req.Host, row)
	if err != nil {
		return peerlink.HistoryPage{}, err
	}
	return snap.page(ctx, req)
}

func historyPosition(cursor string) (int, error) {
	if cursor == "0" {
		return 0, nil
	}
	n, digest, ok := strings.Cut(cursor, ".")
	if !ok || len(cursor) > 100 || len(digest) != base64.RawURLEncoding.EncodedLen(sha256.Size) {
		return 0, ErrInvalidInput
	}
	pos, err := strconv.Atoi(n)
	var sum [sha256.Size]byte
	if err != nil || pos < 0 || strconv.Itoa(pos) != n {
		return 0, ErrInvalidInput
	}
	if decoded, err := base64.RawURLEncoding.Strict().Decode(sum[:], []byte(digest)); err != nil || decoded != len(sum) {
		return 0, ErrInvalidInput
	}
	return pos, nil
}

func forwardPage(ctx context.Context, req peerlink.HistoryReq, rows []session.Turn, run string) (peerlink.HistoryPage, error) {
	if _, err := historyPosition(req.After); err != nil || req.Limit < 1 || req.Limit > 500 {
		return peerlink.HistoryPage{SessionID: pageSessionID(req.Host, req.SessionID), Turns: []session.Turn{}}, fmt.Errorf("%w: invalid history cursor or limit", ErrInvalidInput)
	}
	key := historySnapshotKey{host: req.Host, sessionID: req.SessionID, runID: run}
	snap, err := buildHistorySnapshot(ctx, key, session.HistoryReadResult{Turns: rows}, nil)
	if err != nil {
		return peerlink.HistoryPage{}, err
	}
	return snap.page(ctx, req)
}
