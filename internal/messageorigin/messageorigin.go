// Package messageorigin persists and resolves informational sender-origin
// evidence for future user messages submitted through AX or a managed
// interactive terminal.
//
// Attribution is strictly informational, never an authorization signal.
// Raw message text is never stored on disk or logged; exact AX sends are
// correlated only by a domain-separated SHA-256 digest of normalized text
// combined with tight delivery timestamps and optional turn sequence bounds.
// Read-only lookups never create directories, acquire locks, or write files.
package messageorigin

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
)

const (
	// OriginHuman indicates reliable direct interactive terminal entry only.
	OriginHuman = "human"
	// OriginAgent indicates a verified AX session sender with sender_session_id.
	OriginAgent = "agent"
	// OriginAutomation indicates structured automation (for example MCP or ACP).
	OriginAutomation = "automation"
	// OriginUnknown indicates no reliable evidence (including historic messages).
	OriginUnknown = "unknown"

	// MaxWindowCandidateTurns bounds the number of saved user turns inspected
	// within a single merged evidence window. Larger bursts fail closed so
	// read-side resolution stays strictly bounded.
	MaxWindowCandidateTurns = 1024
)

const (
	stateSubdir          = "message-origin"
	fileVersion          = 1
	digestDomain         = "ax-message-origin-v1\x00"
	sessionKeyDomain     = "ax-message-origin-session-v1\x00"
	maxSessionFileBytes  = 256 << 10
	maxOverlaySessions   = 512
	exactSendMaxDelay    = 30 * time.Second
	nativeSubmitMaxDelay = 5 * time.Second
	subSecondLowerSlack  = 250 * time.Millisecond
	wholeSecLowerSlack   = 1500 * time.Millisecond
	nativeContestBefore  = 2 * time.Second
	nativeContestAfter   = 5 * time.Second
)

// Package-level bounds (var so focused unit tests can exercise rotation cleanly).
var (
	maxSendsPerSession   = 256
	maxSubmitsPerSession = 128
	maxTrackedSessions   = 1024
)

// SendEvent describes a confirmed local AX message submission.
// Either Text or Digest must be supplied; Text is immediately hashed and never
// persisted or logged.
type SendEvent struct {
	SessionID       string
	Origin          string // OriginAgent, OriginAutomation, or OriginUnknown
	SenderSessionID string // required and valid only when Origin == OriginAgent
	Text            string
	Digest          string // optional precomputed Digest(text)
	SentAt          time.Time
	DeliveredAt     time.Time
	MinSeq          int // optional turn sequence floor known before delivery
}

// Window represents one self-contained, inclusive UTC timestamp range covering
// one or more overlapping evidence entries for a single session.
type Window struct {
	Start time.Time
	End   time.Time
}

// CandidateTurn describes one saved user turn inside a session evidence window
// for deterministic chronological pre-resolution independent of query filters.
type CandidateTurn struct {
	Seq       int
	Timestamp time.Time
	Text      string
}

type sessionFile struct {
	Version int           `json:"version"`
	Session string        `json:"session_id"`
	NextID  uint64        `json:"next_id,omitempty"`
	Sends   []sendEntry   `json:"sends,omitempty"`
	Submits []submitEntry `json:"submits,omitempty"`
}

type sendEntry struct {
	ID          uint64 `json:"id"`
	Origin      string `json:"origin"`
	SenderID    string `json:"sender_session_id,omitempty"`
	Digest      string `json:"digest"`
	SentAtNS    int64  `json:"sent_at_ns"`
	DeliveredNS int64  `json:"delivered_ns"`
	MinSeq      int    `json:"min_seq,omitempty"`
}

type submitEntry struct {
	ID    uint64 `json:"id"`
	RunID string `json:"run_id,omitempty"`
	AtNS  int64  `json:"at_ns"`
}

// NormalizeText canonicalizes line endings and trims surrounding whitespace
// to match normalized visible transcript turns without modifying content.
func NormalizeText(text string) string {
	if text == "" {
		return ""
	}
	if strings.ContainsRune(text, '\r') {
		text = strings.ReplaceAll(text, "\r\n", "\n")
		text = strings.ReplaceAll(text, "\r", "\n")
	}
	return strings.TrimSpace(text)
}

// Digest returns a domain-separated SHA-256 hex digest of the normalized
// message text, or an empty string if the normalized text is empty.
func Digest(text string) string {
	norm := NormalizeText(text)
	if norm == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(digestDomain + norm))
	return hex.EncodeToString(sum[:])
}

func validDigestHex(d string) bool {
	if len(d) != 64 {
		return false
	}
	for i := 0; i < len(d); i++ {
		c := d[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func validSessionID(id string) bool {
	return id != "" && axdir.ValidateSessionID(id) == nil
}

func sessionStorageKey(sessionID string) string {
	sum := sha256.Sum256([]byte(sessionKeyDomain + sessionID))
	return hex.EncodeToString(sum[:])
}

func sessionFilePath(dir, sessionID string) string {
	return filepath.Join(dir, sessionStorageKey(sessionID)+".json")
}

func sessionLockPath(dir, sessionID string) string {
	return filepath.Join(dir, sessionStorageKey(sessionID)+".lock")
}

// RecordSend persists bounded evidence for one confirmed local AX send under
// the current AX state directory. It never writes raw message text.
func RecordSend(ev SendEvent) error {
	return RecordSendInDir(axdir.State(stateSubdir), ev)
}

// RecordSendInDir persists bounded evidence for one confirmed local AX send
// under dir.
func RecordSendInDir(dir string, ev SendEvent) error {
	if dir == "" || !validSessionID(ev.SessionID) {
		return errors.New("invalid session ID")
	}
	origin := ev.Origin
	if origin == "" {
		origin = OriginUnknown
	}
	switch origin {
	case OriginAgent:
		if !validSessionID(ev.SenderSessionID) {
			return errors.New("agent send requires valid sender session ID")
		}
	case OriginAutomation, OriginUnknown:
		ev.SenderSessionID = ""
	default:
		// OriginHuman is never accepted on programmatic send paths.
		return errors.New("unsupported send origin")
	}
	digest := ev.Digest
	if digest == "" {
		digest = Digest(ev.Text)
	}
	if !validDigestHex(digest) {
		return errors.New("empty or invalid message digest")
	}
	sentAt := ev.SentAt.UTC()
	deliveredAt := ev.DeliveredAt.UTC()
	if sentAt.IsZero() && deliveredAt.IsZero() {
		now := time.Now().UTC()
		sentAt, deliveredAt = now, now
	} else if sentAt.IsZero() {
		sentAt = deliveredAt
	} else if deliveredAt.IsZero() || deliveredAt.Before(sentAt) {
		deliveredAt = sentAt
	}
	minSeq := max(0, ev.MinSeq)
	return mutateSessionFile(dir, ev.SessionID, func(doc *sessionFile) {
		doc.NextID++
		doc.Sends = append(doc.Sends, sendEntry{
			ID:          doc.NextID,
			Origin:      origin,
			SenderID:    ev.SenderSessionID,
			Digest:      digest,
			SentAtNS:    sentAt.UnixNano(),
			DeliveredNS: deliveredAt.UnixNano(),
			MinSeq:      minSeq,
		})
		if limit := maxSendsPerSession; limit > 0 && len(doc.Sends) > limit {
			doc.Sends = append([]sendEntry(nil), doc.Sends[len(doc.Sends)-limit:]...)
		}
	})
}

// RecordNativeSubmit persists a bounded interactive terminal submit marker
// (timestamp only, never keystrokes or text) under the current AX state dir.
func RecordNativeSubmit(sessionID, runID string, at time.Time) error {
	return RecordNativeSubmitInDir(axdir.State(stateSubdir), sessionID, runID, at)
}

// RecordNativeSubmitInDir persists a bounded interactive terminal submit
// marker under dir.
func RecordNativeSubmitInDir(dir, sessionID, runID string, at time.Time) error {
	if dir == "" || !validSessionID(sessionID) {
		return errors.New("invalid session ID")
	}
	if at.IsZero() {
		at = time.Now().UTC()
	} else {
		at = at.UTC()
	}
	// Keep runID strictly sanitized and bounded (diagnostic/dedup only).
	if len(runID) > 64 || strings.IndexFunc(runID, func(r rune) bool {
		return !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F') || r == '-' || r == '_')
	}) >= 0 {
		runID = ""
	}
	return mutateSessionFile(dir, sessionID, func(doc *sessionFile) {
		doc.NextID++
		doc.Submits = append(doc.Submits, submitEntry{
			ID:    doc.NextID,
			RunID: runID,
			AtNS:  at.UnixNano(),
		})
		if limit := maxSubmitsPerSession; limit > 0 && len(doc.Submits) > limit {
			doc.Submits = append([]submitEntry(nil), doc.Submits[len(doc.Submits)-limit:]...)
		}
	})
}

func mutateSessionFile(dir, sessionID string, fn func(*sessionFile)) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(dir, 0o700)
	path := sessionFilePath(dir, sessionID)
	lockPath := sessionLockPath(dir, sessionID)
	var created bool
	err := axdir.WithLock(lockPath, func() error {
		if _, stErr := os.Stat(path); os.IsNotExist(stErr) {
			created = true
		}
		doc, ok := readSessionFileStrict(path, sessionID)
		if !ok {
			doc = sessionFile{Version: fileVersion, Session: sessionID}
		}
		fn(&doc)
		return axdir.WriteJSON(path, &doc)
	})
	if err == nil && created {
		pruneExcessSessionFiles(dir, filepath.Base(path))
	}
	return err
}

func pruneExcessSessionFiles(dir, keepBase string) {
	limit := maxTrackedSessions
	if limit <= 0 {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type fileMeta struct {
		name  string
		mtime time.Time
	}
	var files []fileMeta
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".json") || !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, fileMeta{name: name, mtime: info.ModTime()})
	}
	if len(files) <= limit {
		return
	}
	sort.Slice(files, func(i, j int) bool {
		if !files[i].mtime.Equal(files[j].mtime) {
			return files[i].mtime.Before(files[j].mtime)
		}
		return files[i].name < files[j].name
	})
	toRemove := len(files) - limit
	for _, fm := range files {
		if toRemove <= 0 {
			break
		}
		if fm.name == keepBase {
			continue
		}
		base := strings.TrimSuffix(fm.name, ".json")
		_ = os.Remove(filepath.Join(dir, fm.name))
		_ = os.Remove(filepath.Join(dir, base+".lock"))
		toRemove--
	}
}

func readSessionFileStrict(path, sessionID string) (sessionFile, bool) {
	f, err := os.Open(path)
	if err != nil {
		return sessionFile{}, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() <= 0 || st.Size() > maxSessionFileBytes {
		return sessionFile{}, false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxSessionFileBytes+1))
	if err != nil || len(data) == 0 || len(data) > maxSessionFileBytes {
		return sessionFile{}, false
	}
	var doc sessionFile
	if err := json.Unmarshal(data, &doc); err != nil {
		return sessionFile{}, false
	}
	if doc.Version != fileVersion || doc.Session != sessionID {
		return sessionFile{}, false
	}
	var nextID uint64
	sends := make([]sendEntry, 0, len(doc.Sends))
	for _, s := range doc.Sends {
		if !validSendEntry(s) {
			continue
		}
		if s.DeliveredNS < s.SentAtNS {
			s.DeliveredNS = s.SentAtNS
		}
		if s.ID > nextID {
			nextID = s.ID
		}
		sends = append(sends, s)
	}
	submits := make([]submitEntry, 0, len(doc.Submits))
	for _, sub := range doc.Submits {
		if sub.AtNS <= 0 {
			continue
		}
		if sub.ID > nextID {
			nextID = sub.ID
		}
		submits = append(submits, sub)
	}
	if doc.NextID < nextID {
		doc.NextID = nextID
	}
	doc.Sends = sends
	doc.Submits = submits
	return doc, true
}

func validSendEntry(s sendEntry) bool {
	if s.SentAtNS <= 0 || !validDigestHex(s.Digest) {
		return false
	}
	switch s.Origin {
	case OriginAgent:
		return validSessionID(s.SenderID)
	case OriginAutomation, OriginUnknown:
		return s.SenderID == ""
	default:
		return false
	}
}

// Overlay provides concurrency-safe, read-only sender-origin lookup over
// persisted per-session evidence. It lazily loads at most one small file per
// queried session and never performs disk writes or directory creation.
type Overlay struct {
	dir string

	mu       sync.Mutex
	sessions map[string]*sessionOverlay
	order    []string
}

type resolvedTurn struct {
	tsNS     int64
	digest   string // populated only when verified against an exact-send digest
	origin   string
	senderID string
}

type evidenceWindow struct {
	startNS       int64
	endNS         int64
	sendIdxs      []int
	submitIdxs    []int
	sendsByDigest map[string][]int
	preResolved   bool
	bySeq         map[int]resolvedTurn
}

type sessionOverlay struct {
	empty      bool
	minTimeNS  int64
	maxTimeNS  int64
	sends      []sendEntry
	submits    []submitEntry
	windows    []evidenceWindow
	usedSend   []bool
	usedSubmit []bool
	resolved   map[int]resolvedTurn
}

// Load returns a read-only Overlay backed by the current AX state directory.
// It performs no disk I/O and creates no directories.
func Load() *Overlay {
	return LoadDir(axdir.StatePath(stateSubdir))
}

// LoadDir returns a read-only Overlay backed by dir.
// It performs no disk I/O and creates no directories.
func LoadDir(dir string) *Overlay {
	return &Overlay{
		dir:      dir,
		sessions: make(map[string]*sessionOverlay),
	}
}

// EvidenceWindowFor reports whether timestamp falls within one self-contained
// merged evidence window for sessionID, returning that inclusive UTC window
// and whether it has already been pre-resolved via ResolveWindow.
//
// Returns (Window{}, false, false) for sessions with no evidence or timestamps
// outside every evidence window, without hashing message text or performing
// any writes.
func (o *Overlay) EvidenceWindowFor(sessionID string, timestamp time.Time) (win Window, resolved bool, ok bool) {
	if o == nil || o.dir == "" || !validSessionID(sessionID) || timestamp.IsZero() {
		return Window{}, false, false
	}
	tsNS := timestamp.UTC().UnixNano()

	o.mu.Lock()
	defer o.mu.Unlock()

	so := o.loadSessionLocked(sessionID)
	if so == nil || so.empty || tsNS < so.minTimeNS || tsNS > so.maxTimeNS {
		return Window{}, false, false
	}
	w := so.findWindowLocked(tsNS)
	if w == nil {
		return Window{}, false, false
	}
	return Window{
		Start: time.Unix(0, w.startNS).UTC(),
		End:   time.Unix(0, w.endNS).UTC(),
	}, w.preResolved, true
}

// ResolveWindow deterministically pre-resolves every candidate saved user turn
// inside one self-contained evidence window for sessionID, independent of
// query filters or emission order.
//
// Subsequent Lookup calls for turns inside win read purely from the
// pre-resolved map without consuming evidence on demand. If truncated is true
// (the window exceeded MaxWindowCandidateTurns), ResolveWindow fails closed
// for the entire window.
func (o *Overlay) ResolveWindow(sessionID string, win Window, turns []CandidateTurn, truncated bool) {
	if o == nil || o.dir == "" || !validSessionID(sessionID) || win.Start.IsZero() || win.End.IsZero() {
		return
	}
	startNS := win.Start.UTC().UnixNano()
	endNS := win.End.UTC().UnixNano()

	o.mu.Lock()
	defer o.mu.Unlock()

	so := o.loadSessionLocked(sessionID)
	if so == nil || so.empty {
		return
	}
	w := so.findWindowExactLocked(startNS, endNS)
	if w == nil || w.preResolved {
		return
	}
	w.preResolved = true
	w.bySeq = nil
	if truncated || len(turns) == 0 || len(turns) > MaxWindowCandidateTurns {
		return
	}
	so.resolveWindowLocked(w, turns)
}

// Lookup resolves reliable sender attribution for one normalized visible user
// turn identified by (sessionID, seq, timestamp, text).
//
// It returns ("", "") whenever no reliable evidence exists (including historic
// turns, untimestamped turns, ambiguous windows, or missing/corrupt files).
// Callers may treat empty origin as OriginUnknown.
//
// Digest computation happens strictly after empty-session and evidence-window
// bounds checks so historic and out-of-window turns incur zero hashing cost.
func (o *Overlay) Lookup(sessionID string, seq int, timestamp time.Time, text string) (origin, senderID string) {
	if o == nil || o.dir == "" || !validSessionID(sessionID) || timestamp.IsZero() || text == "" {
		return "", ""
	}
	ts := timestamp.UTC()
	tsNS := ts.UnixNano()

	o.mu.Lock()
	defer o.mu.Unlock()

	so := o.loadSessionLocked(sessionID)
	if so == nil || so.empty {
		return "", ""
	}
	// Fast O(1) bounds and disjoint-window reject BEFORE hashing text.
	if tsNS < so.minTimeNS || tsNS > so.maxTimeNS {
		return "", ""
	}
	w := so.findWindowLocked(tsNS)
	if w == nil {
		return "", ""
	}

	// Pre-resolved window: purely read-only, query-independent resolution.
	if w.preResolved {
		if seq <= 0 || len(w.bySeq) == 0 {
			return "", ""
		}
		prev, ok := w.bySeq[seq]
		if !ok || prev.tsNS != tsNS {
			return "", ""
		}
		if prev.digest != "" && prev.digest != Digest(text) {
			return "", ""
		}
		return prev.origin, prev.senderID
	}

	// Direct Lookup fallback (when caller did not pre-resolve the window).
	var digest string
	if len(w.sendIdxs) > 0 {
		digest = Digest(text)
		if digest == "" {
			return "", ""
		}
	} else if NormalizeText(text) == "" {
		return "", ""
	}
	if seq > 0 {
		if prev, ok := so.resolved[seq]; ok && prev.tsNS == tsNS && (prev.digest == "" || prev.digest == digest) {
			return prev.origin, prev.senderID
		}
	}

	var consumed bool
	origin, senderID, consumed = so.resolveSingleLocked(w, seq, ts, digest)
	if seq > 0 && consumed {
		if so.resolved == nil {
			so.resolved = make(map[int]resolvedTurn)
		}
		so.resolved[seq] = resolvedTurn{
			tsNS:     tsNS,
			digest:   digest,
			origin:   origin,
			senderID: senderID,
		}
	}
	return origin, senderID
}

func (o *Overlay) loadSessionLocked(sessionID string) *sessionOverlay {
	if so, ok := o.sessions[sessionID]; ok {
		return so
	}
	if len(o.sessions) >= maxOverlaySessions && len(o.order) > 0 {
		evict := o.order[0]
		o.order = o.order[1:]
		delete(o.sessions, evict)
	}
	doc, ok := readSessionFileStrict(sessionFilePath(o.dir, sessionID), sessionID)
	var so *sessionOverlay
	if !ok || (len(doc.Sends) == 0 && len(doc.Submits) == 0) {
		so = &sessionOverlay{empty: true}
	} else {
		windows := buildEvidenceWindows(doc.Sends, doc.Submits)
		so = &sessionOverlay{
			minTimeNS:  windows[0].startNS,
			maxTimeNS:  windows[len(windows)-1].endNS,
			sends:      doc.Sends,
			submits:    doc.Submits,
			windows:    windows,
			usedSend:   make([]bool, len(doc.Sends)),
			usedSubmit: make([]bool, len(doc.Submits)),
		}
	}
	o.sessions[sessionID] = so
	o.order = append(o.order, sessionID)
	return so
}

func buildEvidenceWindows(sends []sendEntry, submits []submitEntry) []evidenceWindow {
	type rawSpan struct {
		startNS int64
		endNS   int64
	}
	spans := make([]rawSpan, 0, len(sends)+len(submits))
	for _, s := range sends {
		spans = append(spans, rawSpan{
			startNS: s.SentAtNS - int64(wholeSecLowerSlack),
			endNS:   s.DeliveredNS + int64(exactSendMaxDelay),
		})
	}
	for _, sub := range submits {
		spans = append(spans, rawSpan{
			startNS: sub.AtNS - int64(wholeSecLowerSlack),
			endNS:   sub.AtNS + int64(nativeSubmitMaxDelay),
		})
	}
	slices.SortFunc(spans, func(a, b rawSpan) int {
		if a.startNS != b.startNS {
			if a.startNS < b.startNS {
				return -1
			}
			return 1
		}
		if a.endNS < b.endNS {
			return -1
		}
		if a.endNS > b.endNS {
			return 1
		}
		return 0
	})
	merged := make([]evidenceWindow, 0, len(spans))
	for _, sp := range spans {
		if len(merged) == 0 || sp.startNS > merged[len(merged)-1].endNS {
			merged = append(merged, evidenceWindow{startNS: sp.startNS, endNS: sp.endNS})
			continue
		}
		if sp.endNS > merged[len(merged)-1].endNS {
			merged[len(merged)-1].endNS = sp.endNS
		}
	}
	findIdx := func(atNS int64) int {
		lo, hi := 0, len(merged)-1
		for lo <= hi {
			mid := (lo + hi) / 2
			if atNS < merged[mid].startNS {
				hi = mid - 1
			} else if atNS > merged[mid].endNS {
				lo = mid + 1
			} else {
				return mid
			}
		}
		return -1
	}
	for i, s := range sends {
		if idx := findIdx(s.SentAtNS); idx >= 0 {
			w := &merged[idx]
			w.sendIdxs = append(w.sendIdxs, i)
			if w.sendsByDigest == nil {
				w.sendsByDigest = make(map[string][]int)
			}
			w.sendsByDigest[s.Digest] = append(w.sendsByDigest[s.Digest], i)
		}
	}
	for i, sub := range submits {
		if idx := findIdx(sub.AtNS); idx >= 0 {
			merged[idx].submitIdxs = append(merged[idx].submitIdxs, i)
		}
	}
	return merged
}

func (so *sessionOverlay) findWindowLocked(tsNS int64) *evidenceWindow {
	lo, hi := 0, len(so.windows)-1
	for lo <= hi {
		mid := (lo + hi) / 2
		w := &so.windows[mid]
		if tsNS < w.startNS {
			hi = mid - 1
		} else if tsNS > w.endNS {
			lo = mid + 1
		} else {
			return w
		}
	}
	return nil
}

func (so *sessionOverlay) findWindowExactLocked(startNS, endNS int64) *evidenceWindow {
	w := so.findWindowLocked(startNS)
	if w != nil && w.startNS == startNS && w.endNS == endNS {
		return w
	}
	return nil
}

func lowerSlackFor(ts time.Time) time.Duration {
	if ts.Nanosecond() == 0 {
		return wholeSecLowerSlack
	}
	return subSecondLowerSlack
}

func isPriorOrTruncated(ref, ts time.Time) bool {
	if !ref.After(ts) {
		return true
	}
	if ts.Nanosecond() == 0 && !ref.Truncate(time.Second).After(ts) {
		return true
	}
	return false
}

type windowCandidate struct {
	seq     int
	ts      time.Time
	tsNS    int64
	digest  string
	settled bool
}

// resolveWindowLocked runs a deterministic 2-pass resolution across all saved
// user turns inside w, ordered chronologically by (Timestamp ASC, Seq ASC).
func (so *sessionOverlay) resolveWindowLocked(w *evidenceWindow, turns []CandidateTurn) {
	hasSends := len(w.sendIdxs) > 0
	cands := make([]windowCandidate, 0, len(turns))
	for _, t := range turns {
		if t.Seq <= 0 || t.Timestamp.IsZero() || t.Text == "" {
			continue
		}
		ts := t.Timestamp.UTC()
		tsNS := ts.UnixNano()
		if tsNS < w.startNS || tsNS > w.endNS {
			continue
		}
		var digest string
		if hasSends {
			digest = Digest(t.Text)
			if digest == "" {
				continue
			}
		} else if NormalizeText(t.Text) == "" {
			continue
		}
		cands = append(cands, windowCandidate{
			seq:    t.Seq,
			ts:     ts,
			tsNS:   tsNS,
			digest: digest,
		})
	}
	if len(cands) == 0 {
		return
	}
	// Canonical chronological order independent of input slice ordering.
	slices.SortFunc(cands, func(a, b windowCandidate) int {
		if a.tsNS != b.tsNS {
			if a.tsNS < b.tsNS {
				return -1
			}
			return 1
		}
		return a.seq - b.seq
	})
	// Deduplicate identical Seq entries defensively.
	dedup := cands[:0]
	for _, c := range cands {
		if len(dedup) > 0 && dedup[len(dedup)-1].seq == c.seq {
			continue
		}
		dedup = append(dedup, c)
	}
	cands = dedup

	usedSend := make([]bool, len(so.sends))
	usedSubmit := make([]bool, len(so.submits))
	record := func(seq int, rt resolvedTurn) {
		if w.bySeq == nil {
			w.bySeq = make(map[int]resolvedTurn)
		}
		w.bySeq[seq] = rt
	}

	// Pass 1: Exact AX sends (digest + timestamp + MinSeq).
	if hasSends {
		for i := 0; i < len(cands); i++ {
			if cands[i].settled {
				continue
			}
			c := &cands[i]
			idxs := w.sendsByDigest[c.digest]
			if len(idxs) == 0 {
				continue
			}
			matches := matchSendsForTurn(so.sends, usedSend, idxs, c.seq, c.ts)
			if len(matches) == 0 {
				continue
			}

			// Collect all unsettled candidates at the exact same timestamp and digest.
			tied := []int{i}
			for j := i + 1; j < len(cands) && cands[j].tsNS == c.tsNS; j++ {
				if !cands[j].settled && cands[j].digest == c.digest {
					tied = append(tied, j)
				}
			}
			if len(tied) > 1 {
				// Multiple identical-timestamp, identical-digest turns competing:
				// only allow attribution if enough matching sends exist and all
				// matching sends agree on the exact same origin/sender.
				if len(matches) < len(tied) || !allSendsAgree(so.sends, matches) {
					for _, ci := range tied {
						cands[ci].settled = true
					}
					for _, si := range matches {
						usedSend[si] = true
					}
					continue
				}
				for _, ci := range tied {
					tc := &cands[ci]
					m2 := matchSendsForTurn(so.sends, usedSend, idxs, tc.seq, tc.ts)
					if len(m2) == 0 {
						tc.settled = true
						continue
					}
					best := pickClosestSend(so.sends, m2, tc.ts)
					usedSend[best] = true
					tc.settled = true
					rec := so.sends[best]
					if rec.Origin == OriginAgent {
						record(tc.seq, resolvedTurn{tsNS: tc.tsNS, digest: tc.digest, origin: OriginAgent, senderID: rec.SenderID})
					} else if rec.Origin == OriginAutomation {
						record(tc.seq, resolvedTurn{tsNS: tc.tsNS, digest: tc.digest, origin: OriginAutomation})
					}
				}
				continue
			}

			best, ok := pickSendMatch(so.sends, matches, c.ts)
			c.settled = true
			if !ok {
				// Conflicting concurrent origins: fail closed and retire conflicting sends.
				for _, si := range matches {
					usedSend[si] = true
				}
				continue
			}
			usedSend[best] = true
			rec := so.sends[best]
			switch rec.Origin {
			case OriginAgent:
				record(c.seq, resolvedTurn{tsNS: c.tsNS, digest: c.digest, origin: OriginAgent, senderID: rec.SenderID})
			case OriginAutomation:
				record(c.seq, resolvedTurn{tsNS: c.tsNS, digest: c.digest, origin: OriginAutomation})
			}
		}
	}

	// Pass 2: Native interactive terminal submits (strictly conservative).
	if len(w.submitIdxs) == 0 {
		return
	}
	uncontested := make([]int, 0, len(w.submitIdxs))
	for _, si := range w.submitIdxs {
		subAt := time.Unix(0, so.submits[si].AtNS).UTC()
		if !so.hasCompetingSendInWindowLocked(w, subAt) {
			uncontested = append(uncontested, si)
		}
	}
	if len(uncontested) == 0 {
		return
	}
	slices.SortFunc(uncontested, func(a, b int) int {
		sa, sb := so.submits[a], so.submits[b]
		if sa.AtNS != sb.AtNS {
			if sa.AtNS < sb.AtNS {
				return -1
			}
			return 1
		}
		if sa.ID < sb.ID {
			return -1
		}
		if sa.ID > sb.ID {
			return 1
		}
		return 0
	})

	for _, si := range uncontested {
		if usedSubmit[si] {
			continue
		}
		subAt := time.Unix(0, so.submits[si].AtNS).UTC()
		bestIdx := -1
		bestPrior := false
		var bestDist time.Duration
		for ci := range cands {
			if cands[ci].settled {
				continue
			}
			c := &cands[ci]
			if !submitCoversTurn(subAt, c.ts) {
				continue
			}
			prior := isPriorOrTruncated(subAt, c.ts)
			dist := absDuration(c.ts.Sub(subAt))
			if bestIdx == -1 ||
				(prior && !bestPrior) ||
				(prior == bestPrior && dist < bestDist) {
				bestIdx = ci
				bestPrior = prior
				bestDist = dist
			}
		}
		if bestIdx < 0 {
			continue
		}
		bestTS := cands[bestIdx].tsNS
		// Check whether multiple unsettled turns share bestTS.
		var tied []int
		for ci := range cands {
			if !cands[ci].settled && cands[ci].tsNS == bestTS && submitCoversTurn(subAt, cands[ci].ts) {
				tied = append(tied, ci)
			}
		}
		if len(tied) > 1 {
			// Count remaining unused uncontested submits covering bestTS.
			var coveringSubs []int
			ts := cands[bestIdx].ts
			for _, osi := range uncontested {
				if usedSubmit[osi] {
					continue
				}
				if submitCoversTurn(time.Unix(0, so.submits[osi].AtNS).UTC(), ts) {
					coveringSubs = append(coveringSubs, osi)
				}
			}
			if len(tied) > len(coveringSubs) {
				// More identical-timestamp user turns than native submits:
				// fail closed for every tied turn and retire covering submits so
				// later turns cannot steal them.
				for _, ci := range tied {
					cands[ci].settled = true
				}
				for _, osi := range coveringSubs {
					usedSubmit[osi] = true
				}
				continue
			}
		}
		usedSubmit[si] = true
		cands[bestIdx].settled = true
		record(cands[bestIdx].seq, resolvedTurn{
			tsNS:   cands[bestIdx].tsNS,
			origin: OriginHuman,
		})
	}
}

func submitCoversTurn(subAt, ts time.Time) bool {
	lowerSlack := lowerSlackFor(ts)
	return !ts.Before(subAt.Add(-lowerSlack)) && !ts.After(subAt.Add(nativeSubmitMaxDelay))
}

func matchSendsForTurn(sends []sendEntry, usedSend []bool, idxs []int, seq int, ts time.Time) []int {
	lowerSlack := lowerSlackFor(ts)
	var matches []int
	for _, idx := range idxs {
		if usedSend[idx] {
			continue
		}
		rec := sends[idx]
		if rec.MinSeq > 0 && seq > 0 && seq <= rec.MinSeq {
			continue
		}
		sent := time.Unix(0, rec.SentAtNS).UTC()
		delivered := time.Unix(0, rec.DeliveredNS).UTC()
		if ts.Before(sent.Add(-lowerSlack)) || ts.After(delivered.Add(exactSendMaxDelay)) {
			continue
		}
		matches = append(matches, idx)
	}
	return matches
}

func allSendsAgree(sends []sendEntry, matches []int) bool {
	if len(matches) <= 1 {
		return true
	}
	first := sends[matches[0]]
	for _, idx := range matches[1:] {
		r := sends[idx]
		if r.Origin != first.Origin || r.SenderID != first.SenderID {
			return false
		}
	}
	return true
}

func (so *sessionOverlay) resolveSingleLocked(w *evidenceWindow, seq int, ts time.Time, digest string) (string, string, bool) {
	// 1. Exact AX send correlation by normalized text digest + time + cursor.
	if digest != "" {
		if idxs := w.sendsByDigest[digest]; len(idxs) > 0 {
			matches := matchSendsForTurn(so.sends, so.usedSend, idxs, seq, ts)
			if len(matches) > 0 {
				best, ok := pickSendMatch(so.sends, matches, ts)
				if !ok {
					// Conflicting concurrent origins for the same digest in the same
					// window: fail closed without falling through to native submit.
					return "", "", false
				}
				so.usedSend[best] = true
				rec := so.sends[best]
				switch rec.Origin {
				case OriginAgent:
					return OriginAgent, rec.SenderID, true
				case OriginAutomation:
					return OriginAutomation, "", true
				default:
					// Explicit known AX send of uncertain origin (e.g. HTTP/SSH/CLI):
					// conservatively return empty and block native-submit fallback.
					return "", "", true
				}
			}
		}
	}

	// 2. Native interactive terminal submit correlation (strictly conservative).
	if len(w.submitIdxs) == 0 {
		return "", "", false
	}
	bestIdx := -1
	bestPrior := false
	var bestDist time.Duration
	for _, si := range w.submitIdxs {
		if so.usedSubmit[si] {
			continue
		}
		subAt := time.Unix(0, so.submits[si].AtNS).UTC()
		if !submitCoversTurn(subAt, ts) {
			continue
		}
		// Never attribute human if any AX send occurred around this submit window.
		if so.hasCompetingSendInWindowLocked(w, subAt) {
			continue
		}
		prior := isPriorOrTruncated(subAt, ts)
		dist := absDuration(ts.Sub(subAt))
		if bestIdx == -1 ||
			(prior && !bestPrior) ||
			(prior == bestPrior && dist < bestDist) {
			bestIdx = si
			bestPrior = prior
			bestDist = dist
		}
	}
	if bestIdx < 0 {
		return "", "", false
	}
	so.usedSubmit[bestIdx] = true
	return OriginHuman, "", true
}

func (so *sessionOverlay) hasCompetingSendInWindowLocked(w *evidenceWindow, subAt time.Time) bool {
	winStart := subAt.Add(-nativeContestBefore).UnixNano()
	winEnd := subAt.Add(nativeContestAfter).UnixNano()
	for _, si := range w.sendIdxs {
		s := so.sends[si]
		if s.DeliveredNS >= winStart && s.SentAtNS <= winEnd {
			return true
		}
	}
	return false
}

func pickSendMatch(sends []sendEntry, matches []int, ts time.Time) (int, bool) {
	if len(matches) == 1 {
		return matches[0], true
	}
	if allSendsAgree(sends, matches) {
		return pickClosestSend(sends, matches, ts), true
	}
	// Conflicting origins: allow disambiguation only if every strictly-prior
	// record agrees and every disagreeing record was sent strictly after ts.
	var prior []int
	for _, idx := range matches {
		sent := time.Unix(0, sends[idx].SentAtNS).UTC()
		if isPriorOrTruncated(sent, ts) {
			prior = append(prior, idx)
		}
	}
	if len(prior) == 0 || !allSendsAgree(sends, prior) {
		return -1, false
	}
	return pickClosestSend(sends, prior, ts), true
}

func pickClosestSend(sends []sendEntry, idxs []int, ts time.Time) int {
	best := idxs[0]
	bestPrior := isPriorOrTruncated(time.Unix(0, sends[best].SentAtNS).UTC(), ts)
	bestDist := absDuration(ts.Sub(time.Unix(0, sends[best].SentAtNS).UTC()))
	for _, idx := range idxs[1:] {
		sent := time.Unix(0, sends[idx].SentAtNS).UTC()
		prior := isPriorOrTruncated(sent, ts)
		dist := absDuration(ts.Sub(sent))
		if (prior && !bestPrior) ||
			(prior == bestPrior && dist < bestDist) ||
			(prior == bestPrior && dist == bestDist && sends[idx].ID < sends[best].ID) {
			best = idx
			bestPrior = prior
			bestDist = dist
		}
	}
	return best
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}
