package service

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/agentfeed"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
)

const eventTail = 32

// SessionHistory replaces the previous tail. A cursor names a projection, not
// a transcript line offset (a running tool may be updated in place).
type SessionHistory struct {
	SessionID    string         `json:"session_id"`
	RunID        string         `json:"run_id,omitempty"`
	Cursor       string         `json:"cursor"`
	Turns        []session.Turn `json:"turns"`
	Truncated    bool           `json:"truncated"`
	previous     string
	fingerprints [][32]byte
}

// Covers rejects unknown, cross-Session and stale-run cursors. A coalesced
// subscriber can always rebuild from the owner's forward pages on reset.
func (h *SessionHistory) Covers(cursor string) bool {
	if cursor == "" || cursor == h.Cursor || cursor == h.previous {
		return true
	}
	if h.Truncated {
		return false
	}
	// A reconnect may be the first reader after a complete disconnect.
	// Rebuild prior prefix IDs from this short, complete history.
	digest := sha256.New()
	fmt.Fprintf(digest, "%s\x00%s\x00", h.SessionID, h.RunID)
	for i := range h.fingerprints {
		if cursor == base64.RawURLEncoding.EncodeToString(digest.Sum(nil)) {
			return true
		}
		digest.Write(h.fingerprints[i][:])
	}
	return false
}

func projectHistory(key, run string, rows []session.Turn, prev *SessionHistory, file os.FileInfo) (*SessionHistory, error) {
	var revision []byte
	if file != nil {
		revision = []byte(fmt.Sprintf("%d:%d", file.Size(), file.ModTime().UnixNano()))
	}
	return projectHistoryWithRevision(key, run, rows, prev, revision)
}

func projectHistoryWithRevision(key, run string, rows []session.Turn, prev *SessionHistory, revision []byte) (*SessionHistory, error) {
	h := &SessionHistory{SessionID: key, RunID: run, Turns: make([]session.Turn, 0, min(len(rows), eventTail))}
	if len(rows) > eventTail {
		rows, h.Truncated = rows[len(rows)-eventTail:], true
	}
	for _, raw := range rows {
		if raw.Role == "screen" {
			return nil, ErrNotFound
		}
		t, clipped := eventTurn(raw, true)
		h.Truncated = h.Truncated || clipped
		if t.Role == "" {
			continue
		}
		// Equal visible snippets need not represent the same saved turn.
		fingerprint := t
		if clipped {
			fingerprint, _ = eventTurn(raw, false)
		}
		b, err := json.Marshal(fingerprint)
		if err != nil {
			return nil, err
		}
		h.fingerprints = append(h.fingerprints, sha256.Sum256(b))
		h.Turns = append(h.Turns, t)
	}
	digest := sha256.New()
	fmt.Fprintf(digest, "%s\x00%s\x00", key, run)
	for i := range h.fingerprints {
		digest.Write(h.fingerprints[i][:])
	}
	if h.Truncated {
		digest.Write([]byte{1})
		// Repeated prompts and rewrites can leave even a dated tail
		// byte-identical. Include the local journal content revision when bounded.
		if len(revision) > 0 {
			digest.Write(revision)
		}
	}
	h.Cursor = base64.RawURLEncoding.EncodeToString(digest.Sum(nil))
	if prev == nil || prev.RunID != run || prev.SessionID != key {
		return h, nil
	}
	if prev.Cursor == h.Cursor {
		return prev, nil
	}
	// Require a unique overlap, not merely equal text. Equal consecutive
	// prompts remain distinct, and a rewrite or a burst beyond the window
	// produces an explicit reset rather than pretending we saw every turn.
	if n := len(prev.Turns) - 1; !prev.Truncated && !h.Truncated && n >= 0 && n < len(h.Turns) &&
		slices.Equal(prev.fingerprints[:n], h.fingerprints[:n]) && sameTrace(prev.Turns[n], h.Turns[n]) {
		h.previous = prev.Cursor
		return h, nil
	}
	if h.Truncated && !slices.Equal(prev.fingerprints, h.fingerprints) {
		for n := 1; n <= min(len(prev.Turns), len(h.Turns)); n++ {
			if slices.Equal(prev.fingerprints[len(prev.Turns)-n:], h.fingerprints[:n]) {
				if h.previous != "" {
					h.previous = ""
					break
				}
				h.previous = prev.Cursor
			}
		}
	}
	return h, nil
}

func sameTrace(old, next session.Turn) bool {
	if old.Role != "trace" || next.Role != "trace" || !old.Time.Equal(next.Time) || len(old.Trace) > len(next.Trace) {
		return false
	}
	for i, item := range old.Trace {
		other := next.Trace[i]
		if item.ID == "" || item.ID != other.ID || item.Kind != other.Kind || item.Name != other.Name {
			return false
		}
	}
	return true
}

type SessionStatus struct {
	SessionID string `json:"session_id"`
	RunID     string `json:"run_id,omitempty"`
	Cursor    string `json:"cursor"`
	Phase     string `json:"phase"`
	Tool      string `json:"tool,omitempty"`
	Error     string `json:"error,omitempty"`
}

// SessionUpdate and all data it references are immutable after publication.
type SessionUpdate struct {
	History *SessionHistory
	Status  SessionStatus
	Live    *agentfeed.Snapshot
	Err     error
}

// SessionStreams owns exactly one reader per active host/Session key. No
// inventory subscription, per-client polling, or retained replay queue.
type SessionStreams struct {
	svc    *Service
	feed   func(context.Context, string) (agentfeed.Snapshot, bool, error)
	mu     sync.Mutex
	active map[string]*sessionProducer
}

type sessionProducer struct {
	cancel     context.CancelFunc
	work       sync.WaitGroup
	clients    map[chan SessionUpdate]struct{}
	base, last SessionUpdate
	stopFeed   context.CancelFunc
	wakeFeed   chan struct{}
	fastUntil  time.Time
	settled    string
	refresh    chan struct{}
}

func NewSessionStreams(svc *Service) *SessionStreams {
	return &SessionStreams{svc: svc, feed: svc.AgentFeed, active: make(map[string]*sessionProducer)}
}

// Subscribe shares a reader for key. The last unsubscribe joins both the
// journal reader and any in-flight feed reads, including replaced runs.
func (ss *SessionStreams) Subscribe(ctx context.Context, key string) (<-chan SessionUpdate, func()) {
	ch := make(chan SessionUpdate, 1)
	ss.mu.Lock()
	defer ss.mu.Unlock()
	p := ss.active[key]
	if p == nil {
		producerCtx, cancel := context.WithCancel(context.Background())
		p = &sessionProducer{cancel: cancel, clients: make(map[chan SessionUpdate]struct{}), refresh: make(chan struct{}, 1)}
		ss.active[key] = p
		p.work.Go(func() { ss.produce(producerCtx, key, p) })
	} else if p.last.History != nil || p.last.Err != nil {
		ch <- p.last
	}
	p.clients[ch] = struct{}{}
	return ch, unsubscribeOnCancel(ctx, func() {
		ss.mu.Lock()
		delete(p.clients, ch)
		if len(p.clients) != 0 {
			ss.mu.Unlock()
			return
		}
		delete(ss.active, key)
		p.cancel()
		ss.mu.Unlock()
		p.work.Wait()
	})
}

// NotifyPrompt only nudges an already observed, exact host/Session key.
// A new Pi Session may have no journal yet, and remote history can lag.
func (ss *SessionStreams) NotifyPrompt(key string) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if p := ss.active[key]; p != nil {
		p.startWork()
	}
}

// Coalesce journal and send hints. The first read can still see an old idle
// revision, so stay responsive briefly without permanently raising idle cost.
func (p *sessionProducer) startWork() {
	if p.wakeFeed == nil {
		return
	}
	now := time.Now()
	if now.Before(p.fastUntil) {
		return
	}
	p.fastUntil = now.Add(600 * time.Millisecond)
	if p.last.Live != nil && p.last.Status.active() {
		return // already polling at streaming cadence
	}
	select {
	case p.wakeFeed <- struct{}{}:
	default:
	}
}

// Called under SessionStreams.mu. No I/O or transcript parsing under this lock.
func (p *sessionProducer) publish(next SessionUpdate) {
	if next == p.last {
		return
	}
	p.last = next
	for ch := range p.clients {
		// Only this producer writes. Replace any unread state; never hold a
		// backlog of assistant text or let a stalled writer hold up its peers.
		select {
		case <-ch:
		default:
		}
		ch <- next
	}
}

func (s SessionStatus) active() bool {
	return s.Phase == "working" || s.Phase == "tool"
}

// A saved prompt can precede the harness's working signal. Look at the
// canonical transition, not a live phase that might still say idle.
func (u SessionUpdate) startsWork(prev SessionUpdate) bool {
	if u.Status.active() && !prev.Status.active() {
		return true
	}
	turns := u.History.Turns
	return u.History != prev.History && len(turns) != 0 && turns[len(turns)-1].Role == "user"
}

func (ss *SessionStreams) produce(ctx context.Context, key string, p *sessionProducer) {
	host, id, remote, err := eventSessionKey(key)
	reader := eventReader{svc: ss.svc, key: key, remote: remote, host: host, id: id}
	var prev *SessionHistory
	for ctx.Err() == nil {
		var next SessionUpdate
		if err == nil {
			next, err = reader.read(ctx, prev)
		}
		if err != nil {
			ss.mu.Lock()
			p.publish(SessionUpdate{Err: err})
			ss.mu.Unlock()
			p.cancel()
			return
		}
		ss.mu.Lock()
		if ctx.Err() != nil {
			ss.mu.Unlock()
			return
		}
		if p.wakeFeed != nil && prev.RunID == next.History.RunID && next.startsWork(p.base) {
			p.startWork()
		}
		p.base = next
		if prev == nil || prev.RunID != next.History.RunID {
			p.wakeFeed = nil
			p.fastUntil = time.Time{}
			p.settled = ""
			if p.stopFeed != nil {
				p.stopFeed()
				p.stopFeed = nil
			}
			if next.History.RunID != "" {
				feedCtx, cancel := context.WithCancel(ctx)
				p.stopFeed = cancel
				p.wakeFeed = make(chan struct{}, 1)
				run, wake := next.History.RunID, p.wakeFeed
				p.work.Go(func() { ss.pollFeed(feedCtx, p, key, run, wake) })
			}
		} else if v := p.last.Live; v != nil {
			// Persisted text may have no timestamp. Only a new durable
			// assistant turn can settle a matching in-flight revision.
			if prev != next.History && (!next.History.Covers(prev.Cursor) || next.History.settles(v)) {
				p.settled = v.Revision
			} else {
				next.mergeFeed(*v, v)
			}
		}
		p.publish(next)
		ss.mu.Unlock()
		prev = next.History
		reader.wait(ctx, p.refresh)
	}
}

// A slow SSH history request must not stall native output, and a slow feed
// transport must not delay the durable journal. Only managed runs get a poller.
func (ss *SessionStreams) pollFeed(ctx context.Context, p *sessionProducer, key, run string, wake <-chan struct{}) {
	var seen time.Time
	var mismatched string
	for ctx.Err() == nil {
		readCtx, cancel := context.WithTimeout(ctx, 900*time.Millisecond)
		v, ok, _ := ss.feed(readCtx, key)
		cancel()
		ss.mu.Lock()
		if ctx.Err() != nil || p.last.Err != nil {
			ss.mu.Unlock()
			return
		}
		next := p.base
		delay := 700 * time.Millisecond
		switch {
		case ok && (v.SessionID != key || v.RunID != run):
			// No grace period across identity changes. Re-resolve once.
			if mismatched != v.RunID {
				mismatched = v.RunID
				select {
				case p.refresh <- struct{}{}:
				default:
				}
			}
		case ok:
			mismatched = ""
			seen = time.Now()
			if v.Revision != p.settled {
				if p.last.Live != nil && p.last.Live.Phase == "error" && v.Phase == "idle" {
					next = p.last
				} else {
					next.mergeFeed(v, p.last.Live)
				}
			}
		case p.last.Live != nil && time.Since(seen) < 1200*time.Millisecond:
			next = p.last
		}
		if next.Live != nil && next.Status.active() {
			delay = 100 * time.Millisecond
			// A live result already covers any concurrent start hint.
			select {
			case <-wake:
			default:
			}
		} else if time.Now().Before(p.fastUntil) {
			delay = 100 * time.Millisecond
		} else if next.Status.active() {
			delay = 250 * time.Millisecond
		}
		p.publish(next)
		ss.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-time.After(delay):
		}
	}
}

type eventReader struct {
	svc           *Service
	cfg           config.Config
	key, host, id string
	remote        bool
	row           session.Session
	sourceHash    [32]byte
	hasSourceHash bool
	journalStamp  fileStamp
	watchJournal  bool
	refresh       time.Time
	nextRead      time.Time
	runtime       state.Runtime
	status        session.LiveStatus
}

// A local OMP write can precede both the feed and the inventory. Between
// regular owner/status checks, only stat the shared reader's journal. Compare
// against the stamp of the bytes we actually read, not a later baseline.
func (r *eventReader) wait(ctx context.Context, refresh <-chan struct{}) {
	const probe = 75 * time.Millisecond
	interval := min(r.svc.pollEvery, 400*time.Millisecond)
	var journal <-chan time.Time
	if r.watchJournal && interval > probe {
		ticker := time.NewTicker(probe)
		defer ticker.Stop()
		journal = ticker.C
	}
	poll := time.After(interval)
	for {
		select {
		case <-ctx.Done():
			return
		case <-refresh:
			r.refresh = time.Time{}
			return
		case <-poll:
			return
		case <-journal:
			info, err := os.Stat(r.row.File)
			if err != nil {
				return
			}
			if stamp, ok := fileChangeStamp(info); !ok || stamp != r.journalStamp {
				return
			}
		}
	}
}

func (r *eventReader) read(ctx context.Context, history *SessionHistory) (SessionUpdate, error) {
	var err error
	if r.remote {
		if time.Now().After(r.refresh) {
			history, err = r.readRemote(ctx, history)
		}
	} else {
		history, err = r.readLocal(ctx, history)
	}
	if err != nil {
		return SessionUpdate{}, err
	}
	return SessionUpdate{History: history, Status: r.nativeStatus(history)}, nil
}

func (r *eventReader) readLocal(ctx context.Context, prev *SessionHistory) (*SessionHistory, error) {
	now := time.Now()
	refresh := now.After(r.refresh)
	if !refresh && r.svc.CanonicalSessionKey(r.id) != r.id {
		return nil, ErrNotFound
	}
	if !refresh && r.row.ManagedRun != nil {
		if r.row.File == "" && r.row.Database == "" {
			// First save and turn end both revoke the pre-save proof.
			refresh = !FreshPiRun(r.row)
		} else {
			// A replacement may have neither a feed nor any new journal bytes.
			info, ok := broker.LookupRouted(r.id)
			refresh = !ok || info.RunID != r.row.ManagedRunID
		}
	}
	if refresh {
		cfg, row, err := r.svc.localEventSessionWithConfig(ctx, r.id)
		if err != nil {
			return nil, err
		}
		if (r.row.File != "" || r.row.Database != "") && row.File == "" && row.Database == "" {
			return nil, ErrNotFound
		}
		r.cfg = cfg
		r.row = row
		r.watchJournal = false
		r.refresh = now.Add(12 * time.Second)
		if row.File == "" && row.Database == "" {
			r.refresh = now.Add(2 * time.Second)
		}
	}
	row := r.row
	run := ""
	if row.Managed {
		run = row.ManagedRunID
	}
	var turns []session.Turn
	var revision []byte
	switch {
	case strings.HasPrefix(row.Format, "adapter:"):
		r.hasSourceHash = false
		if !refresh && now.Before(r.nextRead) {
			return prev, nil
		}
		r.nextRead = now.Add(2 * time.Second)
		// A preview can supply the displayed tail, never forward pages.
		turns = recentSessionTurns(r.cfg, row, TurnOptions{Limit: eventTail + 1, IncludeTools: true, TraceSummary: true})
	case row.File == "" && row.Database == "":
		r.hasSourceHash = false
		if !refresh && prev != nil {
			return prev, nil
		}
		// A new live run may publish a feed before its first save. A
		// managed-only row alone is not evidence that the journal is new.
		if !FreshPiRun(row) {
			return nil, ErrNotFound
		}
	default:
		if row.Database != "" && cmp.Or(row.Format, row.Harness) == "opencode" {
			if !refresh && now.Before(r.nextRead) {
				return prev, nil
			}
			r.nextRead = now.Add(2 * time.Second)
		}
		snap, err := r.svc.loadHistorySnapshot(ctx, "", row)
		if err != nil {
			r.hasSourceHash = false
			return nil, err
		}
		r.watchJournal = snap.hasStamp && snap.key.format == "omp"
		r.journalStamp = snap.stamp
		if !refresh && prev != nil && prev.RunID == run && r.hasSourceHash && r.sourceHash == snap.committedHash {
			return prev, nil
		}
		r.sourceHash = snap.committedHash
		r.hasSourceHash = true
		turns = snap.turns
		revision = snap.committedHash[:]
	}
	status := session.ReadLiveStatus(cmp.Or(row.Format, row.Harness), row.ID, row.File, row.Database)
	r.status = session.LiveStatus{Phase: status.Phase, Tool: status.Tool}
	return projectHistoryWithRevision(r.key, run, turns, prev, revision)
}

func (r *eventReader) readRemote(ctx context.Context, prev *SessionHistory) (*SessionHistory, error) {
	cfg, _, err := r.svc.configAndMux()
	if err != nil {
		return nil, err
	}
	route, err := r.svc.refreshExactPeerRoute(ctx, cfg, r.key, r.host, r.id)
	if err != nil {
		return nil, err
	}
	// The legacy turns RPC accepts prefixes. Require the exact row and
	// stable owner/run evidence on both sides of the read.
	type owner struct {
		node, harness, run string
		generation         uint64
	}
	evidence := func() (owner, state.Runtime, error) {
		r.svc.peers.mu.Lock()
		defer r.svc.peers.mu.Unlock()
		peer := r.svc.peers.entries[route.host]
		row, rt, err := exactPeerSession(peer, cfg, route.host, route.id, route.relay, route.conn)
		if err != nil {
			return owner{}, state.Runtime{}, err
		}
		return owner{peer.nodeID, row.Harness, rt.ManagedRunID, peer.ownerGen}, rt, nil
	}
	before, _, err := evidence()
	if err != nil {
		return nil, err
	}
	var turns []session.Turn
	var resolved string
	if route.relay {
		opts := TurnOptions{Limit: eventTail + 1, IncludeTools: true, TraceSummary: true}
		turns, _, resolved, _, err = r.svc.relayTurns(ctx, route.host, route.id, opts, route.conn)
		if _, checkErr := r.svc.requireExpectedRelayConn(route.host, route.conn); checkErr != nil {
			return nil, checkErr
		}
		r.refresh = time.Now().Add(3 * time.Second)
	} else {
		turns, _, resolved, err = peerTurnsResolved(ctx, cfg, route.host, route.id, eventTail+1, true)
		r.refresh = time.Now().Add(8 * time.Second)
	}
	if err != nil {
		return nil, err
	}
	if resolved != "" && resolved != route.id {
		return nil, ErrNotFound
	}
	if len(turns) == 0 {
		// Legacy tail transports cannot distinguish an empty projection
		// from an unavailable source. Require owner confirmation.
		page, err := r.svc.ReadHistoryPage(ctx, r.key, "0", 1)
		if err != nil || page.Reset || len(page.Turns) != 0 {
			return nil, ErrNotFound
		}
	}
	if err := r.svc.checkHistoryOwner(cfg, route.host, route.id, route.relay, route.conn); err != nil {
		return nil, err
	}
	after, runtime, err := evidence()
	if err != nil || before != after {
		return nil, ErrNotFound
	}
	r.runtime = runtime
	return projectHistory(r.key, after.run, turns, prev, nil)
}

func (r *eventReader) nativeStatus(h *SessionHistory) SessionStatus {
	out := SessionStatus{SessionID: h.SessionID, RunID: h.RunID, Cursor: h.Cursor, Phase: "idle"}
	var tail session.Turn
	if len(h.Turns) != 0 {
		tail = h.Turns[len(h.Turns)-1]
	}
	switch {
	case tail.Role == "error":
		out.Phase, out.Error = "error", tail.Text
	case r.runtime.Failed:
		out.Phase, out.Error = "error", "Session failed"
	case r.runtime.Waiting != "" || !r.remote && (state.Blocked(r.id) || r.row.TurnState == "blocked" && !r.row.TurnAt.Before(tail.Time)):
		out.Phase = "waiting"
	case r.runtime.Done:
	case r.status.Tool != "":
		out.Phase, out.Tool = "tool", eventText(r.status.Tool, 128)
	case tail.Role == "trace":
		for _, item := range tail.Trace {
			if item.Status == "running" {
				out.Phase, out.Tool = "tool", item.Name
				break
			}
		}
	case r.runtime.Activity == state.Working || r.status.Phase != "" || r.row.TurnState == state.Working && !r.row.TurnAt.Before(tail.Time):
		out.Phase = "working"
	}
	return out
}

func (h *SessionHistory) settles(v *agentfeed.Snapshot) bool {
	if len(h.Turns) == 0 {
		return false
	}
	tail := h.Turns[len(h.Turns)-1]
	return tail.Role == "error" || tail.Role == "assistant" && v.Text != "" && strings.HasPrefix(tail.Text, v.Text)
}

func (u *SessionUpdate) mergeFeed(v agentfeed.Snapshot, previous *agentfeed.Snapshot) {
	h := u.History
	if v.SessionID != h.SessionID || v.RunID == "" || v.RunID != h.RunID {
		return
	}
	if len(h.Turns) > 0 {
		tail := h.Turns[len(h.Turns)-1]
		if !tail.Time.IsZero() && !v.Time.After(tail.Time) {
			return
		}
		if tail.Role == "error" && v.Phase == "idle" {
			return
		}
	}
	if previous != nil && previous.SessionID == v.SessionID && previous.RunID == v.RunID && (previous.Revision == v.Revision || previous.Time.After(v.Time)) {
		u.Live = previous
	} else {
		u.Live = &v
	}
	u.Status.Phase, u.Status.Tool, u.Status.Error = u.Live.Phase, u.Live.Tool, u.Live.Error
}
