package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
	"github.com/gorilla/websocket"
	_ "modernc.org/sqlite"
)

type pipeListener struct {
	ch   chan net.Conn
	once sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	c, ok := <-l.ch
	if !ok {
		return nil, net.ErrClosed
	}
	return c, nil
}
func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.ch) })
	return nil
}
func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

// pipeRelayConn creates an in-memory WebSocket peerlink pair over net.Pipe
// without opening loopback TCP sockets.
func pipeRelayConn(t *testing.T, onRPC peerlink.RPCHandler) *peerlink.Conn {
	t.Helper()
	ln := &pipeListener{ch: make(chan net.Conn, 1)}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		peerConn := peerlink.NewConn(ws, peerlink.Handlers{OnRPC: onRPC})
		defer peerConn.Close()
		_ = peerConn.Run(r.Context())
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	dialer := websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			client, server := net.Pipe()
			ln.ch <- server
			return client, nil
		},
	}
	ws, _, err := dialer.Dial("ws://pipe.local/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	conn := peerlink.NewConn(ws, peerlink.Handlers{})
	t.Cleanup(func() { _ = conn.Close() })
	go func() { _ = conn.Run(t.Context()) }()
	return conn
}

func cachedSnapshotFor(svc *Service, key historySnapshotKey) *historySnapshot {
	svc.historyCache.mu.Lock()
	defer svc.historyCache.mu.Unlock()
	if el, ok := svc.historyCache.entries[key]; ok {
		return el.Value.(*historySnapshot)
	}
	return nil
}

func hasTrustedFileStamp(t *testing.T, path string) bool {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	_, ok := fileChangeStamp(info)
	return ok
}

func TestSessionHistoryStrictRecoveryAndPartialTail(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "chat.jsonl")
	const (
		line1   = `{"type":"message","timestamp":"2026-12-16T05:00:00Z","message":{"role":"user","content":"one"}}` + "\n"
		line2   = `{"type":"message","timestamp":"2026-12-16T05:00:01Z","message":{"role":"assistant","content":"two"}}` + "\n"
		partial = `{"type":"message","timestamp":"2026-12-16T05:00:02Z","message":{"role":"user","content":"thr`
		line3   = `{"type":"message","timestamp":"2026-12-16T05:00:02Z","message":{"role":"user","content":"three"}}` + "\n"
	)
	if err := os.WriteFile(path, []byte(line1+line2+partial), 0o600); err != nil {
		t.Fatal(err)
	}
	svc := New(Options{
		Mux:        mux.New("none"),
		LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: "s1", Harness: "pi"}, Format: "pi", File: path}}
		},
	})
	ctx := t.Context()
	key := historySnapshotKey{sessionID: "s1", format: "pi", source: path}
	trustedStamp := hasTrustedFileStamp(t, path)

	// Append-pending partial tail at EOF must not fail recovery, and must not
	// advance past the committed prefix.
	p1, err := svc.ReadHistoryPage(ctx, "s1", "0", 10)
	if err != nil || p1.Reset || p1.More || len(p1.Turns) != 2 || p1.Turns[0].Text != "one" || p1.Turns[1].Text != "two" {
		t.Fatalf("partial tail page: %+v %v", p1, err)
	}
	snap1 := cachedSnapshotFor(svc, key)
	if trustedStamp {
		if snap1 == nil || !snap1.partialTail || snap1.committedOffset != int64(len(line1+line2)) {
			t.Fatalf("unexpected cached partial-tail snapshot: %+v", snap1)
		}
	} else if snap1 != nil {
		t.Fatal("cached snapshot on platform without trusted file stamp")
	}

	// Repeating read while partial tail is unchanged hits the exact same snapshot pointer.
	p1Again, err := svc.ReadHistoryPage(ctx, "s1", p1.Cursor, 10)
	if err != nil || p1Again.Reset || p1Again.More || len(p1Again.Turns) != 0 || p1Again.Cursor != p1.Cursor {
		t.Fatalf("unchanged partial tail poll: %+v %v", p1Again, err)
	}
	if trustedStamp && cachedSnapshotFor(svc, key) != snap1 {
		t.Fatal("unchanged partial-tail poll rebuilt snapshot instead of O(1) stamp hit")
	}

	// Completing the append-pending partial line resumes cleanly from p1.Cursor.
	if err := os.WriteFile(path, []byte(line1+line2+line3), 0o600); err != nil {
		t.Fatal(err)
	}
	p2, err := svc.ReadHistoryPage(ctx, "s1", p1.Cursor, 10)
	if err != nil || p2.Reset || p2.More || len(p2.Turns) != 1 || p2.Turns[0].Text != "three" {
		t.Fatalf("completed partial tail page: %+v %v", p2, err)
	}
	if trustedStamp {
		snap2 := cachedSnapshotFor(svc, key)
		if snap2 == nil || snap2 == snap1 || snap2.partialTail || snap2.committedOffset != int64(len(line1+line2+line3)) {
			t.Fatalf("unexpected completed snapshot: %+v", snap2)
		}
	}

	// Interior malformed record amid valid rows must fail strictly with no cursor
	// and evict the cached snapshot.
	if err := os.WriteFile(path, []byte(line1+"{corrupt}\n"+line2+line3), 0o600); err != nil {
		t.Fatal(err)
	}
	badPage, err := svc.ReadHistoryPage(ctx, "s1", "0", 10)
	if !errors.Is(err, session.ErrMalformedRecord) || badPage.Cursor != "" || len(badPage.Turns) != 0 {
		t.Fatalf("interior malformed returned cursor: page=%+v err=%v", badPage, err)
	}
	if cachedSnapshotFor(svc, key) != nil {
		t.Fatal("failed strict read left stale snapshot in cache")
	}
	reader := eventReader{svc: svc, id: "s1", key: "s1"}
	if h, err := reader.readLocal(ctx, nil); !errors.Is(err, session.ErrMalformedRecord) || h != nil {
		t.Fatalf("eventReader accepted interior malformed record: %+v %v", h, err)
	}
	// Tolerant preview (/turns) still survives the interior malformed line.
	preview, _, err := svc.ReadTurnsWithOptions(ctx, "s1", TurnOptions{Limit: 10, IncludeTools: true})
	if err != nil || len(preview) != 3 {
		t.Fatalf("tolerant preview regressed: %+v %v", preview, err)
	}

	// Newline-terminated malformed tail must fail strictly.
	if err := os.WriteFile(path, []byte(line1+partial+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if badTail, err := svc.ReadHistoryPage(ctx, "s1", "0", 10); !errors.Is(err, session.ErrMalformedRecord) || badTail.Cursor != "" {
		t.Fatalf("terminated malformed tail accepted: %+v %v", badTail, err)
	}

	// Re-cache a valid snapshot, then verify deleting the file or replacing it
	// with a directory returns ErrNotFound and evicts the cache.
	if err := os.WriteFile(path, []byte(line1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ReadHistoryPage(ctx, "s1", "0", 10); err != nil {
		t.Fatal(err)
	}
	if trustedStamp && cachedSnapshotFor(svc, key) == nil {
		t.Fatal("expected valid snapshot cached before removal")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ReadHistoryPage(ctx, "s1", "0", 10); !errors.Is(err, ErrNotFound) {
		t.Fatalf("removed file error = %v, want ErrNotFound", err)
	}
	if cachedSnapshotFor(svc, key) != nil {
		t.Fatal("removed file left stale snapshot in cache")
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ReadHistoryPage(ctx, "s1", "0", 10); !errors.Is(err, ErrNotFound) {
		t.Fatalf("directory replacement error = %v, want ErrNotFound", err)
	}
}

func TestSessionHistorySameSizeRewriteCursorAndOwnershipSafety(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "same-size.jsonl")
	makeFile := func(mid, tail string) string {
		var b strings.Builder
		b.WriteString(`{"type":"message","timestamp":"2026-12-16T05:00:00Z","message":{"role":"user","content":"head-unchanged-padding-00000000000000000000000000000000000000000000000000000000000000000000000000000000"}}` + "\n")
		fmt.Fprintf(&b, `{"type":"message","timestamp":"2026-12-16T05:00:01Z","message":{"role":"assistant","content":%q}}`+"\n", mid)
		fmt.Fprintf(&b, `{"type":"message","timestamp":"2026-12-16T05:00:02Z","message":{"role":"user","content":%q}}`+"\n", tail)
		b.WriteString(`{"type":"message","timestamp":"2026-12-16T05:00:03Z","message":{"role":"assistant","content":"tail-unchanged-padding-00000000000000000000000000000000000000000000000000000000000000000000000000000000"}}` + "\n")
		return b.String()
	}
	fixedTime := time.Date(2026, 12, 16, 6, 0, 0, 0, time.UTC)
	writeSameMeta := func(content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, fixedTime, fixedTime); err != nil {
			t.Fatal(err)
		}
	}
	v1 := makeFile("aaaa", "bbbb")
	writeSameMeta(v1)
	runID := "run-1"
	svc := New(Options{
		Mux:        mux.New("none"),
		LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{
				Details:      session.Details{ID: "s1", Harness: "pi"},
				Format:       "pi",
				File:         path,
				Managed:      runID != "",
				ManagedRunID: runID,
			}}
		},
	})
	ctx := t.Context()

	p1, err := svc.ReadHistoryPage(ctx, "s1", "0", 2)
	if err != nil || !p1.More || len(p1.Turns) != 2 || p1.Turns[1].Text != "aaaa" {
		t.Fatalf("page 1: %+v %v", p1, err)
	}
	// Same-size rewrite AFTER cursor with identical mtime & head/tail bytes:
	// ctime advances so stamp misses, cursor prefix still matches, and page 2 returns new text.
	v2 := makeFile("aaaa", "yyyy")
	if len(v2) != len(v1) {
		t.Fatalf("fixture sizes differ: %d vs %d", len(v1), len(v2))
	}
	writeSameMeta(v2)
	p2, err := svc.ReadHistoryPage(ctx, "s1", p1.Cursor, 2)
	if err != nil || p2.Reset || p2.More || len(p2.Turns) != 2 || p2.Turns[0].Text != "yyyy" {
		t.Fatalf("page 2 after tail same-size rewrite: %+v %v", p2, err)
	}

	// Same-size rewrite BEFORE cursor (in the middle of the file, identical head,
	// tail, size, inode, and mtime) MUST trigger Reset.
	v3 := makeFile("xxxx", "yyyy")
	writeSameMeta(v3)
	resetPage, err := svc.ReadHistoryPage(ctx, "s1", p1.Cursor, 2)
	if err != nil || !resetPage.Reset || resetPage.Cursor != "" || len(resetPage.Turns) != 0 {
		t.Fatalf("same-size interior rewrite escaped cursor check: %+v %v", resetPage, err)
	}

	// Untrusted cached stamp (simulating non-Unix / conservative fallback) must
	// re-read rather than blindly serving stale cached turns.
	fresh1, err := svc.ReadHistoryPage(ctx, "s1", "0", 2)
	if err != nil || fresh1.Reset {
		t.Fatalf("fresh page: %+v %v", fresh1, err)
	}
	key1 := historySnapshotKey{sessionID: "s1", runID: runID, format: "pi", source: path}
	if snap := cachedSnapshotFor(svc, key1); snap != nil {
		svc.historyCache.mu.Lock()
		snap.hasStamp = false
		svc.historyCache.mu.Unlock()
		if _, err := svc.ReadHistoryPage(ctx, "s1", "0", 2); err != nil {
			t.Fatal(err)
		}
		if cachedSnapshotFor(svc, key1) == snap {
			t.Fatal("untrusted stamp entry was served without conservative re-read")
		}
	}

	// Run change on the exact same file path must invalidate cursor and cache ownership.
	runID = "run-2"
	runChanged, err := svc.ReadHistoryPage(ctx, "s1", fresh1.Cursor, 2)
	if err != nil || !runChanged.Reset || runChanged.Cursor != "" {
		t.Fatalf("run change accepted old cursor: %+v %v", runChanged, err)
	}

	// Host-scoped LocalHistoryPage must not cross-contaminate local cache/cursors.
	remote1, err := svc.LocalHistoryPage(ctx, peerlink.HistoryReq{Host: "worker", SessionID: "s1", After: "0", Limit: 2})
	if err != nil || remote1.SessionID != "worker/s1" || remote1.Cursor == fresh1.Cursor {
		t.Fatalf("host cursor collision: remote=%+v local=%+v err=%v", remote1, fresh1, err)
	}
	localCheck, err := svc.LocalHistoryPage(ctx, peerlink.HistoryReq{SessionID: "s1", After: remote1.Cursor, Limit: 2})
	if err != nil || !localCheck.Reset {
		t.Fatalf("local accepted host-scoped cursor: %+v %v", localCheck, err)
	}

	// SSE eventReader must also detect same-size rewrite with identical mtime
	// even when >32 turns leave the visible tail identical.
	var many strings.Builder
	fmt.Fprintf(&many, `{"type":"message","message":{"role":"user","content":"%s"}}`+"\n", "early-aaaa")
	for i := range 35 {
		fmt.Fprintf(&many, `{"type":"message","message":{"role":"user","content":"tail-%02d"}}`+"\n", i)
	}
	sse1 := many.String()
	sse2 := strings.Replace(sse1, "early-aaaa", "early-xxxx", 1)
	if len(sse1) != len(sse2) {
		t.Fatal("sse fixture sizes differ")
	}
	writeSameMeta(sse1)
	r := eventReader{svc: svc, id: "s1", key: "s1"}
	h1, err := r.readLocal(ctx, nil)
	if err != nil || !h1.Truncated || len(h1.Turns) != eventTail {
		t.Fatalf("initial truncated sse: %+v %v", h1, err)
	}
	// Growing an uncommitted append-pending partial tail on a truncated journal
	// must not churn the SSE cursor or cause a false reset.
	writeSameMeta(sse1 + `{"type":"message","message":{"role":"user","content":"pend`)
	hPartial, err := r.readLocal(ctx, h1)
	if err != nil || hPartial != h1 || hPartial.Cursor != h1.Cursor {
		t.Fatalf("uncommitted partial tail churned sse cursor: h1=%s hPartial=%+v err=%v", h1.Cursor, hPartial, err)
	}
	writeSameMeta(sse2)
	h2, err := r.readLocal(ctx, h1)
	if err != nil || h2 == h1 || h2.Cursor == h1.Cursor || h2.Covers(h1.Cursor) {
		t.Fatalf("sse missed same-size rewrite before window: h1=%s h2=%s err=%v", h1.Cursor, h2.Cursor, err)
	}
}

func TestSessionHistoryOpenCodeSameSizeUpdateWALAndStrictRecovery(t *testing.T) {
	for _, journalMode := range []string{"DELETE", "WAL"} {
		t.Run(journalMode, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			dbPath := filepath.Join(t.TempDir(), "opencode.db")
			db, err := sql.Open("sqlite", dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec(`PRAGMA journal_mode=` + journalMode + `;
				CREATE TABLE session_message (id TEXT, session_id TEXT, type TEXT, seq INT, time_created INT, data TEXT);
				CREATE TABLE session_part (message_id TEXT, session_id TEXT, ordinal INT, type TEXT, data TEXT);
				INSERT INTO session_message VALUES
					('m1','oc1','user',1,1000,'{"text":"aaaa"}'),
					('m2','oc1','assistant',2,2000,'{"time":{"created":2000,"completed":2100}}');
				INSERT INTO session_part VALUES ('m2','oc1',0,'text','{"type":"text","text":"bbbb"}');
			`); err != nil {
				t.Fatal(err)
			}
			svc := New(Options{
				Mux:        mux.New("none"),
				LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
				IndexSessions: func(config.Config) []session.Session {
					return []session.Session{{Details: session.Details{ID: "oc1", Harness: "opencode"}, Format: "opencode", Database: dbPath, Isolated: true}}
				},
			})
			ctx := t.Context()
			key := historySnapshotKey{sessionID: "oc1", format: "opencode", source: dbPath, isolated: true}
			trustedStamp := hasTrustedFileStamp(t, dbPath)

			p1, err := svc.ReadHistoryPage(ctx, "oc1", "0", 1)
			if err != nil || !p1.More || len(p1.Turns) != 1 || p1.Turns[0].Text != "aaaa" {
				t.Fatalf("opencode page 1: %+v %v", p1, err)
			}
			snap1 := cachedSnapshotFor(svc, key)
			if trustedStamp {
				if snap1 == nil {
					t.Fatal("expected opencode snapshot cached")
				}
			} else if snap1 != nil {
				t.Fatal("cached opencode snapshot without trusted file stamp")
			}

			// Page 2 over unchanged DB reuses exact same snapshot pointer (zero SQLite queries).
			p2, err := svc.ReadHistoryPage(ctx, "oc1", p1.Cursor, 1)
			if err != nil || p2.More || len(p2.Turns) != 1 || p2.Turns[0].Text != "bbbb" {
				t.Fatalf("opencode page 2: %+v %v", p2, err)
			}
			if trustedStamp && cachedSnapshotFor(svc, key) != snap1 {
				t.Fatal("opencode page 2 rebuilt snapshot instead of O(1) stamp hit")
			}

			// Same-size SQLite UPDATE (in rollback or WAL mode) must invalidate cache and cursor.
			if _, err := db.Exec(`UPDATE session_message SET data='{"text":"xxxx"}' WHERE id='m1'`); err != nil {
				t.Fatal(err)
			}
			reset, err := svc.ReadHistoryPage(ctx, "oc1", p1.Cursor, 1)
			if err != nil || !reset.Reset {
				t.Fatalf("same-size opencode rewrite did not reset: %+v %v", reset, err)
			}

			if journalMode == "WAL" {
				// PASSIVE checkpoint + in-place WAL frame reuse (same -wal size) and
				// TRUNCATE checkpoint + same-size WAL rewrite must both invalidate.
				fresh, err := svc.ReadHistoryPage(ctx, "oc1", "0", 1)
				if err != nil || fresh.Turns[0].Text != "xxxx" {
					t.Fatalf("fresh WAL page: %+v %v", fresh, err)
				}
				if _, err := db.Exec(`PRAGMA wal_checkpoint(RESTART); UPDATE session_message SET data='{"text":"yyyy"}' WHERE id='m1'`); err != nil {
					t.Fatal(err)
				}
				resetRestart, err := svc.ReadHistoryPage(ctx, "oc1", fresh.Cursor, 1)
				if err != nil || !resetRestart.Reset {
					t.Fatalf("post-RESTART same-size WAL reuse did not reset: %+v %v", resetRestart, err)
				}
				fresh2, err := svc.ReadHistoryPage(ctx, "oc1", "0", 1)
				if err != nil || fresh2.Turns[0].Text != "yyyy" {
					t.Fatalf("post-RESTART fresh WAL page: %+v %v", fresh2, err)
				}
				if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE); UPDATE session_message SET data='{"text":"zzzz"}' WHERE id='m1'`); err != nil {
					t.Fatal(err)
				}
				reset2, err := svc.ReadHistoryPage(ctx, "oc1", fresh2.Cursor, 1)
				if err != nil || !reset2.Reset {
					t.Fatalf("post-checkpoint same-size WAL rewrite did not reset: %+v %v", reset2, err)
				}
			}

			// Corrupt part JSON must fail strictly with no cursor and evict cache.
			if _, err := db.Exec(`INSERT INTO session_part VALUES ('m2','oc1',1,'text','{bad')`); err != nil {
				t.Fatal(err)
			}
			if bad, err := svc.ReadHistoryPage(ctx, "oc1", "0", 10); !errors.Is(err, session.ErrMalformedRecord) || bad.Cursor != "" {
				t.Fatalf("corrupt opencode part returned page: %+v %v", bad, err)
			}
			if cachedSnapshotFor(svc, key) != nil {
				t.Fatal("corrupt opencode read left stale snapshot cached")
			}

			// Deleted database file must return ErrNotFound.
			_ = db.Close()
			if err := os.Remove(dbPath); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.ReadHistoryPage(ctx, "oc1", "0", 10); !errors.Is(err, ErrNotFound) {
				t.Fatalf("removed opencode db error = %v, want ErrNotFound", err)
			}
		})
	}
}

func TestSessionHistorySnapshotCacheEvictionAndCancellation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	files := make(map[string]string)
	for _, id := range []string{"a", "b", "c", "huge"} {
		p := filepath.Join(dir, id+".jsonl")
		payload := strings.Repeat(id, 40)
		if id == "huge" {
			payload = strings.Repeat("h", 4096)
		}
		if err := os.WriteFile(p, []byte(fmt.Sprintf(`{"type":"message","message":{"role":"user","content":%q}}`+"\n", payload)), 0o600); err != nil {
			t.Fatal(err)
		}
		files[id] = p
	}
	svc := New(Options{
		Mux:        mux.New("none"),
		LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				{Details: session.Details{ID: "a", Harness: "pi"}, Format: "pi", File: files["a"]},
				{Details: session.Details{ID: "b", Harness: "pi"}, Format: "pi", File: files["b"]},
				{Details: session.Details{ID: "c", Harness: "pi"}, Format: "pi", File: files["c"]},
				{Details: session.Details{ID: "huge", Harness: "pi"}, Format: "pi", File: files["huge"]},
			}
		},
	})
	now := time.Date(2026, 12, 16, 7, 0, 0, 0, time.UTC)
	svc.historyCache.maxEntries = 2
	svc.historyCache.maxEntry = 2048
	svc.historyCache.maxBytes = 4096
	svc.historyCache.ttl = 30 * time.Second
	svc.historyCache.nowFn = func() time.Time { return now }

	ctx := t.Context()
	keyFor := func(id string) historySnapshotKey {
		return historySnapshotKey{sessionID: id, format: "pi", source: files[id]}
	}
	trustedStamp := hasTrustedFileStamp(t, files["a"])

	// Verify bounded cache mechanics directly (platform-independent: LRU, maxEntry, TTL).
	var directCache historySnapshotCache
	directNow := now
	directCache.maxEntries = 2
	directCache.maxEntry = 2048
	directCache.maxBytes = 4096
	directCache.ttl = 30 * time.Second
	directCache.nowFn = func() time.Time { return directNow }
	sa := &historySnapshot{key: keyFor("a"), memBytes: 512}
	sb := &historySnapshot{key: keyFor("b"), memBytes: 512}
	sc := &historySnapshot{key: keyFor("c"), memBytes: 512}
	shuge := &historySnapshot{key: keyFor("huge"), memBytes: 4096}
	directCache.put(sa)
	directCache.put(sb)
	if directCache.get(keyFor("a")) != sa {
		t.Fatal("direct cache miss on MRU touch")
	}
	directCache.put(sc)
	if directCache.get(keyFor("b")) != nil || directCache.get(keyFor("a")) != sa || directCache.get(keyFor("c")) != sc {
		t.Fatal("direct cache LRU eviction failed")
	}
	directCache.put(shuge)
	if directCache.get(keyFor("huge")) != nil || len(directCache.entries) > 2 || directCache.totalBytes > directCache.maxBytes {
		t.Fatal("direct cache retained oversized entry or exceeded bounds")
	}
	directNow = directNow.Add(31 * time.Second)
	if directCache.get(keyFor("a")) != nil {
		t.Fatal("direct cache did not evict expired entry")
	}

	// End-to-end reads: when trusted file stamps are supported, verify LRU,
	// oversize rejection, and TTL eviction via ReadHistoryPage.
	for _, id := range []string{"a", "b", "a"} {
		if _, err := svc.ReadHistoryPage(ctx, id, "0", 10); err != nil {
			t.Fatalf("read %s: %v", id, err)
		}
	}
	snapA := cachedSnapshotFor(svc, keyFor("a"))
	if trustedStamp {
		if snapA == nil || cachedSnapshotFor(svc, keyFor("b")) == nil {
			t.Fatal("expected a and b cached before eviction")
		}
	} else if snapA != nil {
		t.Fatal("populated cache without trusted file stamp")
	}
	if _, err := svc.ReadHistoryPage(ctx, "c", "0", 10); err != nil {
		t.Fatal(err)
	}
	if trustedStamp {
		if cachedSnapshotFor(svc, keyFor("b")) != nil || cachedSnapshotFor(svc, keyFor("a")) != snapA || cachedSnapshotFor(svc, keyFor("c")) == nil {
			t.Fatal("LRU eviction did not evict b while retaining MRU a and new c")
		}
	}

	// Oversized entry (> maxEntry) is served cleanly without being retained in cache.
	if p, err := svc.ReadHistoryPage(ctx, "huge", "0", 10); err != nil || len(p.Turns) != 1 {
		t.Fatalf("oversized entry read failed: %+v %v", p, err)
	}
	svc.historyCache.mu.Lock()
	totalBytes := svc.historyCache.totalBytes
	entryCount := len(svc.historyCache.entries)
	svc.historyCache.mu.Unlock()
	if entryCount > 2 || totalBytes > svc.historyCache.maxBytes || cachedSnapshotFor(svc, keyFor("huge")) != nil {
		t.Fatalf("cache exceeded bounds: entries=%d bytes=%d", entryCount, totalBytes)
	}

	// Advancing fake clock past TTL evicts idle entries.
	now = now.Add(31 * time.Second)
	if _, err := svc.ReadHistoryPage(ctx, "a", "0", 10); err != nil {
		t.Fatal(err)
	}
	if trustedStamp && cachedSnapshotFor(svc, keyFor("a")) == snapA {
		t.Fatal("expired entry was not evicted after TTL")
	}

	// Canceled context fails promptly without populating cache.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := svc.ReadHistoryPage(canceled, "b", "0", 10); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if cachedSnapshotFor(svc, keyFor("b")) != nil {
		t.Fatal("canceled read populated cache")
	}
}

func TestSessionHistoryPaginationScaleCheck(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "scale.jsonl")
	const (
		initialTurns = 2400
		appended     = 100
		pageSize     = 100
	)
	var b strings.Builder
	for i := range initialTurns {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		fmt.Fprintf(&b, `{"type":"message","timestamp":"2026-12-16T08:00:00Z","message":{"role":%q,"content":"turn-%04d %s"}}`+"\n",
			role, i, strings.Repeat("x", 120))
	}
	initialRaw := b.String()
	if err := os.WriteFile(path, []byte(initialRaw), 0o600); err != nil {
		t.Fatal(err)
	}
	svc := New(Options{
		Mux:        mux.New("none"),
		LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: "scale", Harness: "pi"}, Format: "pi", File: path}}
		},
	})
	ctx := t.Context()
	key := historySnapshotKey{sessionID: "scale", format: "pi", source: path}
	trustedStamp := hasTrustedFileStamp(t, path)

	// Page 1 builds the validated snapshot once.
	first, err := svc.ReadHistoryPage(ctx, "scale", "0", pageSize)
	if err != nil || first.Reset || !first.More || len(first.Turns) != pageSize {
		t.Fatalf("page 0: %+v %v", first, err)
	}
	snap1 := cachedSnapshotFor(svc, key)
	if trustedStamp {
		if snap1 == nil || len(snap1.turns) != initialTurns {
			t.Fatalf("expected cached snapshot of %d turns, got %+v", initialTurns, snap1)
		}
	} else if snap1 != nil {
		t.Fatal("cached snapshot without trusted file stamp")
	}

	// Pages 2..24 deliver every turn deterministically and reuse the exact same
	// validated snapshot pointer on platforms with trusted file stamps.
	after := first.Cursor
	seen := len(first.Turns)
	pages := 1
	for {
		page, err := svc.ReadHistoryPage(ctx, "scale", after, pageSize)
		if err != nil || page.Reset || len(page.Turns) == 0 {
			t.Fatalf("page %d: %+v %v", pages, page, err)
		}
		if trustedStamp && cachedSnapshotFor(svc, key) != snap1 {
			t.Fatalf("page %d rebuilt cached snapshot", pages)
		}
		for _, turn := range page.Turns {
			wantPrefix := fmt.Sprintf("turn-%04d ", seen)
			if !strings.HasPrefix(turn.Text, wantPrefix) {
				t.Fatalf("turn %d text=%q, want prefix %q", seen, turn.Text, wantPrefix)
			}
			seen++
		}
		pages++
		after = page.Cursor
		if !page.More {
			break
		}
	}
	if seen != initialTurns || pages != initialTurns/pageSize {
		t.Fatalf("recovered %d turns in %d pages", seen, pages)
	}

	// Appending new turns invalidates the previous stamp, advances to a new
	// validated snapshot, and returns only the newly appended tail.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	for i := initialTurns; i < initialTurns+appended; i++ {
		fmt.Fprintf(f, `{"type":"message","timestamp":"2026-12-16T08:01:00Z","message":{"role":"user","content":"turn-%04d"}}`+"\n", i)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	tailPage, err := svc.ReadHistoryPage(ctx, "scale", after, pageSize)
	if err != nil || tailPage.Reset || tailPage.More || len(tailPage.Turns) != appended {
		t.Fatalf("appended page: %+v %v", tailPage, err)
	}
	if tailPage.Turns[0].Text != fmt.Sprintf("turn-%04d", initialTurns) || tailPage.Turns[appended-1].Text != fmt.Sprintf("turn-%04d", initialTurns+appended-1) {
		t.Fatalf("appended page boundaries wrong: first=%q last=%q", tailPage.Turns[0].Text, tailPage.Turns[appended-1].Text)
	}
	snap2 := cachedSnapshotFor(svc, key)
	if trustedStamp {
		if snap2 == nil || snap2 == snap1 || len(snap2.turns) != initialTurns+appended {
			t.Fatalf("unexpected post-append snapshot: %+v", snap2)
		}
	} else if snap2 != nil {
		t.Fatal("cached post-append snapshot without trusted file stamp")
	}

	// Steady-state poll at latest cursor hits snap2 directly with zero rebuild.
	idle, err := svc.ReadHistoryPage(ctx, "scale", tailPage.Cursor, pageSize)
	if err != nil || idle.Reset || idle.More || len(idle.Turns) != 0 || idle.Cursor != tailPage.Cursor {
		t.Fatalf("idle poll: %+v %v", idle, err)
	}
	if trustedStamp && cachedSnapshotFor(svc, key) != snap2 {
		t.Fatal("steady-state poll rebuilt snapshot")
	}

	// Rewriting turn 0 (same length) invalidates the cached snapshot and resets prior cursors.
	rewritten := strings.Replace(initialRaw, "turn-0000 ", "edit-0000 ", 1)
	if err := os.WriteFile(path, []byte(rewritten), 0o600); err != nil {
		t.Fatal(err)
	}
	resetPage, err := svc.ReadHistoryPage(ctx, "scale", first.Cursor, pageSize)
	if err != nil || !resetPage.Reset || resetPage.Cursor != "" || len(resetPage.Turns) != 0 {
		t.Fatalf("rewritten scale transcript did not reset cursor: %+v %v", resetPage, err)
	}
	if trustedStamp && cachedSnapshotFor(svc, key) == snap2 {
		t.Fatal("rewritten scale transcript reused stale snapshot")
	}
}

func TestReadTurnsExactIdentityLocalAndPeer(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	writeTurn := func(name, text string) string {
		p := filepath.Join(dir, name+".jsonl")
		if err := os.WriteFile(p, []byte(fmt.Sprintf(`{"type":"user","message":{"role":"user","content":%q}}`+"\n", text)), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	p1 := writeTurn("s1", "turn-s1")
	p10 := writeTurn("s10", "turn-s10")
	p2 := writeTurn("s2", "turn-s2")

	var localRows []session.Session
	var peerRows []wire.Session
	host := config.Host{Name: "worker", Transport: "ssh worker"}
	cfg := config.Config{Mux: "none", Hosts: []config.Host{host}}
	svc := New(Options{
		Mux:           mux.New("none"),
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session { return localRows },
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			return wire.Report{SchemaVersion: wire.SchemaVersion, Sessions: peerRows}, nil
		},
	})

	var remoteCalls []string
	var remoteResponder func(argv []string) ([]byte, error)
	t.Cleanup(setRemoteHostExec(func(_ context.Context, argv []string) ([]byte, error) {
		remoteCalls = append(remoteCalls, strings.Join(argv, " "))
		return remoteResponder(argv)
	}))
	ctx := t.Context()

	// 1. Local: exact, unique prefix, multiple, stale, launch alias (exact-only vs ReadRecentTurns),
	// while retaining CLI/MCP prefix ergonomics on Turns/ReadTurns.
	localRows = []session.Session{{Details: session.Details{ID: "s1", Harness: "claude"}, Format: "claude", File: p1}}
	if turns, _, err := svc.ReadTurnsWithOptions(ctx, "s1", TurnOptions{Limit: 10}); err != nil || len(turns) != 1 || turns[0].Text != "turn-s1" {
		t.Fatalf("local exact failed: %+v %v", turns, err)
	}
	if _, _, err := svc.ReadTurnsWithOptions(ctx, "s", TurnOptions{Limit: 10}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("local unique prefix accepted in exact mode: %v", err)
	}
	if turns, err := svc.Turns(ctx, "s", 10, false); err != nil || len(turns) != 1 || turns[0].Text != "turn-s1" {
		t.Fatalf("local prefix ergonomics broken: %+v %v", turns, err)
	}
	// Local launch alias: exact-only ReadTurnsWithOptions rejects it (never silently resolves);
	// ReadRecentTurns surfaces resolvedID="s1" atomically for the API alias contract.
	svc.recordLocalLaunchAlias("synth-local", "s1")
	if _, _, err := svc.ReadTurnsWithOptions(ctx, "synth-local", TurnOptions{Limit: 10}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("exact-only ReadTurnsWithOptions silently resolved local launch alias: %v", err)
	}
	if turns, _, resolved, err := svc.ReadRecentTurns(ctx, "synth-local", TurnOptions{Limit: 10}); err != nil || resolved != "s1" || len(turns) != 1 || turns[0].Text != "turn-s1" {
		t.Fatalf("ReadRecentTurns local launch alias: resolved=%q turns=%+v err=%v", resolved, turns, err)
	}
	// Multiple prefix -> ErrNotFound; duplicate exact -> ErrAmbiguousID.
	localRows = []session.Session{
		{Details: session.Details{ID: "s1", Harness: "claude"}, Format: "claude", File: p1},
		{Details: session.Details{ID: "s2", Harness: "claude"}, Format: "claude", File: p2},
	}
	if _, _, err := svc.ReadTurnsWithOptions(ctx, "s", TurnOptions{Limit: 10}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("local multiple prefix: %v, want ErrNotFound", err)
	}
	localRows = []session.Session{
		{Details: session.Details{ID: "s1", Harness: "claude"}, Format: "claude", File: p1},
		{Details: session.Details{ID: "s1", Harness: "claude"}, Format: "claude", File: p2},
	}
	if _, _, err := svc.ReadTurnsWithOptions(ctx, "s1", TurnOptions{Limit: 10}); !errors.Is(err, ErrAmbiguousID) {
		t.Fatalf("local duplicate exact: %v, want ErrAmbiguousID", err)
	}
	// Stale local ID & stale local launch alias whose deleted target s1 is a prefix of s10.
	localRows = []session.Session{{Details: session.Details{ID: "s10", Harness: "claude"}, Format: "claude", File: p10}}
	if _, _, err := svc.ReadTurnsWithOptions(ctx, "s1", TurnOptions{Limit: 10}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stale local ID matched s10: %v", err)
	}
	if _, _, _, err := svc.ReadRecentTurns(ctx, "synth-local", TurnOptions{Limit: 10}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stale local launch alias matched prefix s10: %v", err)
	}

	// 2. Peer (SSH): exact, unique prefix, launch alias (exact-only vs ReadRecentTurns),
	// multiple, stale (both before and after report refresh).
	peerRows = []wire.Session{{Details: session.Details{ID: "s1", Harness: "claude"}}}
	svc.refreshPeerAsync(host)
	remoteResponder = func(argv []string) ([]byte, error) {
		return []byte(`{"id":"s1","turns":[{"role":"user","text":"peer-s1"}]}`), nil
	}
	if turns, _, err := svc.ReadTurnsWithOptions(ctx, "worker/s1", TurnOptions{Limit: 10}); err != nil || len(turns) != 1 || turns[0].Text != "peer-s1" {
		t.Fatalf("peer exact failed: %+v %v", turns, err)
	}
	// Peer launch alias: exact-only ReadTurnsWithOptions rejects it; ReadRecentTurns returns
	// resolvedID="worker/s1" atomically so HTTP never echoes "worker/synth-peer" as exact.
	svc.recordPeerLaunchAlias("worker", "synth-peer", "s1", "ssh", nil, sshTargetKey(host))
	callsBefore := len(remoteCalls)
	if _, _, err := svc.ReadTurnsWithOptions(ctx, "worker/synth-peer", TurnOptions{Limit: 10}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("exact-only ReadTurnsWithOptions silently resolved peer launch alias: %v", err)
	}
	if len(remoteCalls) != callsBefore {
		t.Fatalf("rejected peer launch alias issued SSH call: %v", remoteCalls[callsBefore:])
	}
	if turns, _, resolved, err := svc.ReadRecentTurns(ctx, "worker/synth-peer", TurnOptions{Limit: 10}); err != nil || resolved != "worker/s1" || len(turns) != 1 || turns[0].Text != "peer-s1" {
		t.Fatalf("ReadRecentTurns peer launch alias: resolved=%q turns=%+v err=%v", resolved, turns, err)
	}
	// Unique prefix on peer fails without issuing SSH read.
	callsBefore = len(remoteCalls)
	if _, _, err := svc.ReadTurnsWithOptions(ctx, "worker/s", TurnOptions{Limit: 10}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("peer unique prefix accepted in exact mode: %v", err)
	}
	if len(remoteCalls) != callsBefore {
		t.Fatalf("peer unique prefix triggered SSH command: %v", remoteCalls[callsBefore:])
	}
	if turns, err := svc.Turns(ctx, "worker/s", 10, false); err != nil || len(turns) != 1 || turns[0].Text != "peer-s1" {
		t.Fatalf("peer prefix ergonomics broken: %+v %v", turns, err)
	}
	// Multiple prefix -> ErrNotFound; duplicate exact -> ErrAmbiguousID.
	peerRows = []wire.Session{
		{Details: session.Details{ID: "s1", Harness: "claude"}},
		{Details: session.Details{ID: "s2", Harness: "claude"}},
	}
	svc.refreshPeerAsync(host)
	if _, _, err := svc.ReadTurnsWithOptions(ctx, "worker/s", TurnOptions{Limit: 10}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("peer multiple prefix: %v, want ErrNotFound", err)
	}
	peerRows = []wire.Session{
		{Details: session.Details{ID: "s1", Harness: "claude"}},
		{Details: session.Details{ID: "s1", Harness: "claude"}},
	}
	svc.refreshPeerAsync(host)
	if _, _, err := svc.ReadTurnsWithOptions(ctx, "worker/s1", TurnOptions{Limit: 10}); !errors.Is(err, ErrAmbiguousID) {
		t.Fatalf("peer duplicate exact: %v, want ErrAmbiguousID", err)
	}
	// Stale peer ID before refresh: remote returns id:"s10" -> ErrNotFound.
	peerRows = []wire.Session{{Details: session.Details{ID: "s1", Harness: "claude"}}}
	svc.refreshPeerAsync(host)
	remoteResponder = func(argv []string) ([]byte, error) {
		return []byte(`{"id":"s10","turns":[{"role":"user","text":"peer-s10"}]}`), nil
	}
	if _, _, err := svc.ReadTurnsWithOptions(ctx, "worker/s1", TurnOptions{Limit: 10}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stale peer ID masqueraded as s10 before refresh: %v", err)
	}
	// Stale peer ID & stale peer launch alias after refresh (only s10 remains).
	peerRows = []wire.Session{{Details: session.Details{ID: "s10", Harness: "claude"}}}
	svc.refreshPeerAsync(host)
	svc.recordPeerLaunchAlias("worker", "synth-stale", "s1", "ssh", nil, sshTargetKey(host))
	callsBefore = len(remoteCalls)
	for _, key := range []string{"worker/s1", "worker/synth-stale"} {
		if _, _, _, err := svc.ReadRecentTurns(ctx, key, TurnOptions{Limit: 10}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("stale peer key %q matched s10 after refresh: %v", key, err)
		}
	}
	if len(remoteCalls) != callsBefore {
		t.Fatalf("stale peer keys triggered SSH after refresh: %v", remoteCalls[callsBefore:])
	}

	// 3. Peer (Relay) end-to-end exact lookup over in-memory WebSocket pipe:
	// exact, unique prefix, launch alias, multiple, duplicate exact, stale before/after refresh.
	var relayMu sync.Mutex
	var relayLocalRows []session.Session
	var relayReportRows []wire.Session
	var relayTurnsCalls int
	relayPeerSvc := New(Options{
		LocalOnly:  true,
		Mux:        mux.New("none"),
		LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
		IndexSessions: func(config.Config) []session.Session {
			relayMu.Lock()
			defer relayMu.Unlock()
			return append([]session.Session(nil), relayLocalRows...)
		},
	})
	relayConn := pipeRelayConn(t, func(ctx context.Context, method string, payload json.RawMessage) (any, error) {
		switch method {
		case peerlink.MethodReport:
			relayMu.Lock()
			rows := append([]wire.Session(nil), relayReportRows...)
			relayMu.Unlock()
			return wire.Report{SchemaVersion: wire.SchemaVersion, NodeID: "node-mac", Sessions: rows}, nil
		case peerlink.MethodTurns:
			var req peerlink.TurnsReq
			if err := json.Unmarshal(payload, &req); err != nil {
				return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
			}
			relayMu.Lock()
			relayTurnsCalls++
			relayMu.Unlock()
			turns, ls, err := relayPeerSvc.ReadTurnsWithOptions(ctx, req.SessionID, TurnOptions{
				Limit: req.Limit, IncludeTools: req.IncludeTools, IncludeStatus: !req.HistoryOnly, TraceSummary: req.TraceSummary,
			})
			if err != nil {
				code, msg := ClassifyServiceErr(err)
				return nil, &peerlink.RPCError{Code: code, Message: msg}
			}
			return peerlink.TurnsRes{Turns: turns, LiveStatus: ls}, nil
		default:
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInternal, Message: method}
		}
	})
	unregister, err := svc.ActivateRelayPeer("mac", "node-mac", true, relayConn, wire.Capability{})
	if err != nil {
		t.Fatal(err)
	}
	defer unregister()

	setRelayState := func(local []session.Session, reported []wire.Session) {
		relayMu.Lock()
		relayLocalRows = local
		relayReportRows = reported
		relayMu.Unlock()
		svc.ApplyRelayReport("mac", relayConn, wire.Report{
			SchemaVersion: wire.SchemaVersion,
			NodeID:        "node-mac",
			Sessions:      reported,
		})
	}

	setRelayState(
		[]session.Session{{Details: session.Details{ID: "s1", Harness: "claude"}, Format: "claude", File: p1}},
		[]wire.Session{{Details: session.Details{ID: "s1", Harness: "claude"}, Runtime: state.Runtime{State: state.Live}}},
	)
	if turns, _, err := svc.ReadTurnsWithOptions(ctx, "mac/s1", TurnOptions{Limit: 10}); err != nil || len(turns) != 1 || turns[0].Text != "turn-s1" {
		t.Fatalf("relay exact failed: %+v %v", turns, err)
	}
	// Relay launch alias: rejected on exact-only ReadTurnsWithOptions; resolvedID surfaced on ReadRecentTurns.
	svc.recordPeerLaunchAlias("mac", "synth-mac", "s1", "relay", relayConn, "")
	if _, _, err := svc.ReadTurnsWithOptions(ctx, "mac/synth-mac", TurnOptions{Limit: 10}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("exact-only ReadTurnsWithOptions silently resolved relay launch alias: %v", err)
	}
	if turns, _, resolved, err := svc.ReadRecentTurns(ctx, "mac/synth-mac", TurnOptions{Limit: 10}); err != nil || resolved != "mac/s1" || len(turns) != 1 || turns[0].Text != "turn-s1" {
		t.Fatalf("ReadRecentTurns relay launch alias: resolved=%q turns=%+v err=%v", resolved, turns, err)
	}

	// Unique prefix on relay fails without invoking MethodTurns.
	relayMu.Lock()
	turnsCallsBefore := relayTurnsCalls
	relayMu.Unlock()
	if _, _, err := svc.ReadTurnsWithOptions(ctx, "mac/s", TurnOptions{Limit: 10}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("relay unique prefix accepted: %v", err)
	}
	relayMu.Lock()
	if relayTurnsCalls != turnsCallsBefore {
		t.Fatalf("relay unique prefix invoked MethodTurns %d times", relayTurnsCalls-turnsCallsBefore)
	}
	relayMu.Unlock()

	// Multiple prefix -> ErrNotFound; duplicate exact -> ErrAmbiguousID.
	setRelayState(
		[]session.Session{
			{Details: session.Details{ID: "s1", Harness: "claude"}, Format: "claude", File: p1},
			{Details: session.Details{ID: "s2", Harness: "claude"}, Format: "claude", File: p2},
		},
		[]wire.Session{
			{Details: session.Details{ID: "s1", Harness: "claude"}, Runtime: state.Runtime{State: state.Live}},
			{Details: session.Details{ID: "s2", Harness: "claude"}, Runtime: state.Runtime{State: state.Live}},
		},
	)
	if _, _, err := svc.ReadTurnsWithOptions(ctx, "mac/s", TurnOptions{Limit: 10}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("relay multiple prefix: %v, want ErrNotFound", err)
	}
	setRelayState(
		relayLocalRows,
		[]wire.Session{
			{Details: session.Details{ID: "s1", Harness: "claude"}, Runtime: state.Runtime{State: state.Live}},
			{Details: session.Details{ID: "s1", Harness: "claude"}, Runtime: state.Runtime{State: state.Live}},
		},
	)
	if _, _, err := svc.ReadTurnsWithOptions(ctx, "mac/s1", TurnOptions{Limit: 10}); !errors.Is(err, ErrAmbiguousID) {
		t.Fatalf("relay duplicate exact: %v, want ErrAmbiguousID", err)
	}

	// Stale relay ID BEFORE refresh: peer deleted s1 and only has s10.
	setRelayState(
		[]session.Session{{Details: session.Details{ID: "s10", Harness: "claude"}, Format: "claude", File: p10}},
		[]wire.Session{{Details: session.Details{ID: "s1", Harness: "claude"}, Runtime: state.Runtime{State: state.Live}}},
	)
	if _, _, err := svc.ReadTurnsWithOptions(ctx, "mac/s1", TurnOptions{Limit: 10}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stale relay ID before refresh matched s10: %v", err)
	}

	// Stale relay ID AFTER refresh: gateway rejects without invoking MethodTurns.
	setRelayState(
		[]session.Session{{Details: session.Details{ID: "s10", Harness: "claude"}, Format: "claude", File: p10}},
		[]wire.Session{{Details: session.Details{ID: "s10", Harness: "claude"}, Runtime: state.Runtime{State: state.Live}}},
	)
	relayMu.Lock()
	turnsCallsBefore = relayTurnsCalls
	relayMu.Unlock()
	if _, _, err := svc.ReadTurnsWithOptions(ctx, "mac/s1", TurnOptions{Limit: 10}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stale relay ID after refresh matched s10: %v", err)
	}
	relayMu.Lock()
	if relayTurnsCalls != turnsCallsBefore {
		t.Fatalf("stale relay ID after refresh invoked MethodTurns %d times", relayTurnsCalls-turnsCallsBefore)
	}
	relayMu.Unlock()
}
