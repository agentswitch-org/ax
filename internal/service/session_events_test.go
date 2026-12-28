package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/agentswitch-org/ax/internal/agentfeed"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
)

func TestSessionStreamsSharedIdleClose(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "fixture.jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	appendTurn := func(text string) {
		if _, err := fmt.Fprintf(f, `{"type":"message","message":{"role":"user","content":%q}}`+"\n", text); err != nil {
			t.Fatal(err)
		}
	}
	appendTurn("start")
	synctest.Test(t, func(t *testing.T) {
		var scans, reads atomic.Int32
		svc := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
			IndexSessions: func(config.Config) []session.Session {
				scans.Add(1)
				return []session.Session{{Details: session.Details{ID: "saved", Harness: "omp"}, File: path}, {Details: session.Details{ID: "active", Harness: "omp"}, Managed: true, ManagedRunID: "live", File: path}}
			}})
		streams := NewSessionStreams(svc)
		streams.feed = func(_ context.Context, id string) (agentfeed.Snapshot, bool, error) {
			if id != "active" {
				t.Errorf("polled unmanaged Session %q", id)
			}
			reads.Add(1)
			return agentfeed.Snapshot{}, false, nil
		}
		time.Sleep(time.Second)
		if scans.Load()+reads.Load() != 0 {
			t.Fatal("started without subscribers")
		}
		ctx, cancel := context.WithCancel(t.Context())
		slow, _ := streams.Subscribe(ctx, "saved")
		ctx2, cancel2 := context.WithCancel(t.Context())
		fast, _ := streams.Subscribe(ctx2, "saved")
		first := <-fast
		if first.Err != nil || len(first.History.Turns) != 1 {
			t.Fatal(first.Err)
		}
		wait := 405 * time.Millisecond
		if hasTrustedFileStamp(t, path) {
			// A write just after a read should reach both viewers well
			// before the next normal owner/status poll.
			wait = 100 * time.Millisecond
		}
		for i := range 4 {
			appendTurn("again")
			time.Sleep(wait)
			synctest.Wait()
			select {
			case next := <-fast:
				if len(next.History.Turns) != i+2 || next.History.Cursor == first.History.Cursor {
					t.Fatal("lost identical prompt")
				}
			default:
				t.Fatal("slow client blocked active subscriber")
			}
		}
		if got := <-slow; len(got.History.Turns) != 5 || !got.History.Covers(first.History.Cursor) {
			t.Fatal("stalled viewer failed to reconcile")
		}
		if scans.Load() != 1 || reads.Load() != 0 {
			t.Fatalf("%d indexes, %d feeds for two saved viewers", scans.Load(), reads.Load())
		}
		a, _ := streams.Subscribe(ctx, "active")
		b, _ := streams.Subscribe(ctx2, "active")
		<-a
		<-b
		synctest.Wait()
		if reads.Load() != 1 || scans.Load() != 2 || len(streams.active) != 2 {
			t.Fatalf("combined viewers: %d reads, %d scans, %d producers", reads.Load(), scans.Load(), len(streams.active))
		}
		cancel()
		synctest.Wait()
		if len(streams.active) != 2 {
			t.Fatal("first close canceled shared readers")
		}
		cancel2()
		synctest.Wait()
		time.Sleep(time.Minute)
		if len(streams.active) != 0 || reads.Load() != 1 || scans.Load() != 2 {
			t.Fatalf("leaked idle work: %+v %d %d", streams.active, reads.Load(), scans.Load())
		}
	})
}

func TestSessionStreamsLiveReconciliation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "journal.jsonl")
	write := func(rows string) {
		if err := os.WriteFile(path, []byte(rows), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const user = `{"type":"message","message":{"role":"user","content":"repeat"}}` + "\n"
	const answer = `{"type":"message","message":{"role":"assistant","content":"same"}}` + "\n"
	write(user + answer + user)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var source atomic.Value
		v := agentfeed.Snapshot{SessionID: "fixture", RunID: "a", Phase: "working", Revision: "1", Text: "s", Time: time.Now()}
		source.Store(v)
		svc := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil }, IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: "fixture", Harness: "omp"}, File: path, Managed: true, ManagedRunID: source.Load().(agentfeed.Snapshot).RunID}}
		}})
		streams := NewSessionStreams(svc)
		streams.feed = func(context.Context, string) (agentfeed.Snapshot, bool, error) {
			current := source.Load().(agentfeed.Snapshot)
			return current, current.Revision != "", nil
		}
		ch, stop := streams.Subscribe(ctx, "fixture")
		defer stop()
		read := func() SessionUpdate {
			t.Helper()
			synctest.Wait()
			select {
			case u := <-ch:
				if u.Err != nil {
					t.Fatal(u.Err)
				}
				return u
			default:
				t.Fatal("missing event")
			}
			return SessionUpdate{}
		}
		if first := read(); first.Live == nil || first.Live.Text != "s" {
			t.Fatalf("initial live: %+v", first)
		}
		v.Revision, v.Text = "2", "same"
		source.Store(v)
		start := time.Now()
		time.Sleep(100 * time.Millisecond)
		if next := read(); next.Live == nil || next.Live.Text != "same" {
			t.Fatal("repeated answer after new user suppressed")
		}
		t.Logf("simulated active delivery after feed change: %v", time.Since(start))
		source.Store(agentfeed.Snapshot{RunID: "a"})
		time.Sleep(200 * time.Millisecond)
		synctest.Wait()
		if len(ch) != 0 {
			t.Fatal("brief feed miss flickered")
		}
		source.Store(v)
		write(user + answer + user + answer)
		time.Sleep(300 * time.Millisecond)
		if next := read(); next.Live != nil || len(next.History.Turns) != 4 {
			t.Fatalf("transient survived durable answer: %+v", next)
		}
		v.Revision, v.Phase, v.Error, v.Text = "3", "error", "quota", ""
		source.Store(v)
		time.Sleep(800 * time.Millisecond)
		if next := read(); next.Status.Error != "quota" {
			t.Fatalf("missed transient failure: %+v", next)
		}
		v.Revision, v.Phase, v.Error = "4", "idle", ""
		source.Store(v)
		time.Sleep(800 * time.Millisecond)
		synctest.Wait()
		if len(ch) != 0 {
			t.Fatal("idle hid an unpersisted error")
		}
		v.RunID, v.Revision, v.Phase = "b", "5", "waiting"
		source.Store(v)
		time.Sleep(time.Second)
		if next := read(); next.Status.RunID != "b" || next.Status.Phase != "waiting" || next.Status.Error != "" {
			t.Fatalf("run switch: %+v", next)
		}
	})
}

func TestSessionEventsNativeSafety(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	rows := []session.Turn{{Role: "user", Text: "\x1b[31mhello\x00"}, {Role: "trace", Trace: []session.TraceItem{
		{Kind: "thought", Summary: "private"}, {Kind: "tool", Name: "Read", Input: "private", Output: "private", Summary: "private", Status: "running"},
	}}}
	h, err := projectHistory("local", "a", rows, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(h)
	if strings.Contains(string(data), "private") || h.Turns[0].Text != "hello" {
		t.Fatalf("unsafe history: %s", data)
	}
	r := eventReader{id: "local"}
	if st := r.nativeStatus(h); st.Phase != "tool" || st.Tool != "Read" {
		t.Fatal(st)
	}
	if err := state.WriteHook("local", "input"); err != nil {
		t.Fatal(err)
	}
	if st := r.nativeStatus(h); st.Phase != "waiting" {
		t.Fatal(st)
	}
	h2, err := projectHistory("local", "b", append(rows, session.Turn{Role: "error", Text: "quota", Time: time.Now()}), h, nil)
	if err != nil || h2.Covers(h.Cursor) || r.nativeStatus(h2).Error != "quota" {
		t.Fatal("run switch or failure suppressed")
	}
	for _, v := range []agentfeed.Snapshot{{SessionID: "peer/local", RunID: "b"}, {SessionID: "local", RunID: "a"}, {SessionID: "local", RunID: "b", Time: time.Now().Add(-time.Minute)}} {
		u := SessionUpdate{History: h2, Status: r.nativeStatus(h2)}
		u.mergeFeed(v, nil)
		if u.Live != nil || u.Status.Phase != "error" {
			t.Fatalf("accepted stale feed %+v", v)
		}
	}
	if _, err := projectHistory("local", "", []session.Turn{{Role: "screen", Text: "fake"}}, nil, nil); !errors.Is(err, ErrNotFound) {
		t.Fatal("accepted screen capture")
	}
}

func TestSessionHistoryCursorIsolation(t *testing.T) {
	rows := []session.Turn{{Role: "user", Text: "same"}, {Role: "assistant", Text: "answer"}}
	req := peerlink.HistoryReq{SessionID: "a", After: "0", Limit: 1}
	first, err := forwardPage(t.Context(), req, rows, "run")
	if err != nil || !first.More {
		t.Fatal(first, err)
	}
	req.After = first.Cursor
	for _, tc := range []struct{ host, id, run string }{
		{"peer", "a", "run"}, {"", "b", "run"}, {"", "a", "new"}, {"", "a", ""},
	} {
		req.Host, req.SessionID = tc.host, tc.id
		got, err := forwardPage(t.Context(), req, rows, tc.run)
		if err != nil || !got.Reset || got.Cursor != "" || got.More || len(got.Turns) != 0 {
			t.Fatalf("page escaped identity %+v: %+v %v", tc, got, err)
		}
	}
	req.Host, req.SessionID = "", "a"
	for _, changed := range [][]session.Turn{nil, {{Role: "user", Text: "edit"}, rows[1]}} {
		got, err := forwardPage(t.Context(), req, changed, "run")
		if err != nil || !got.Reset || got.Cursor != "" || len(got.Turns) != 0 {
			t.Fatalf("stale cursor accepted: %+v %v", got, err)
		}
	}
	old, err := projectHistory("a", "run", rows, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := historyPosition(old.Cursor); err == nil || old.Covers(first.Cursor) {
		t.Fatal("interchanged page and SSE cursors")
	}
	for _, key := range []string{"peer/a", "b"} {
		next, err := projectHistory(key, "run", rows, old, nil)
		if err != nil || next.Covers(old.Cursor) {
			t.Fatalf("SSE crossed Session %q: %+v %v", key, next, err)
		}
	}
}

func TestSessionHistoryProjectionCollisions(t *testing.T) {
	project := func(turn session.Turn, prev *SessionHistory) *SessionHistory {
		t.Helper()
		h, err := projectHistory("s", "run", []session.Turn{turn}, prev, nil)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	text := strings.Repeat("a", 16<<10)
	old := project(session.Turn{Role: "assistant", Text: text + "old"}, nil)
	next := project(session.Turn{Role: "assistant", Text: text + "new"}, old)
	if !next.Truncated || next.Turns[0].Text != text || next.Covers(old.Cursor) {
		t.Fatal("equal clipped snippets hid a saved rewrite")
	}
	trace := func(id, status string) session.Turn {
		return session.Turn{Role: "trace", Trace: []session.TraceItem{{Kind: "tool", Name: "read", ID: id, Status: status}}}
	}
	old = project(trace("one", "running"), nil)
	if !project(trace("one", "done"), old).Covers(old.Cursor) || project(trace("two", "done"), old).Covers(old.Cursor) {
		t.Fatal("trace update conflated with a replacement tool call")
	}
}

func TestSessionHistoryRejectsMissingOrAmbiguousSource(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "journal.jsonl")
	if err := os.WriteFile(path, []byte(`{"type":"message","message":{"role":"user","content":"only"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	row := session.Session{Details: session.Details{ID: "s", Harness: "pi"}, File: path}
	rows := []session.Session{row}
	svc := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil }, IndexSessions: func(config.Config) []session.Session { return rows }})
	ctx := t.Context()
	reader := eventReader{svc: svc, id: "s", key: "s"}
	first, err := reader.readLocal(ctx, nil)
	if err != nil || len(first.Turns) != 1 {
		t.Fatalf("initial source: %+v %v", first, err)
	}
	reject := func(reason string) {
		t.Helper()
		page, err := svc.ReadHistoryPage(ctx, "s", "0", 5)
		if err == nil || page.Cursor != "" || len(page.Turns) != 0 {
			t.Fatalf("%s returned a page: %+v %v", reason, page, err)
		}
		r := eventReader{svc: svc, id: "s", key: "s"}
		if h, err := r.readLocal(ctx, nil); err == nil || h != nil {
			t.Fatalf("%s returned a snapshot: %+v %v", reason, h, err)
		}
	}
	rows = append(rows, row)
	reject("duplicate")
	rows = rows[:1]
	rows[0].File = ""
	reject("missing")
	rows[0].Managed, rows[0].ManagedRunID = true, "unverified"
	reject("unverified managed row")
	rows[0] = row
	if err := os.WriteFile(path, []byte("not a journal"), 0600); err != nil {
		t.Fatal(err)
	}
	reject("malformed")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	reject("removed")
	if got, err := reader.readLocal(ctx, first); err == nil || got != nil {
		t.Fatalf("removed journal became an empty update: %+v %v", got, err)
	}
	rows[0].File = filepath.Dir(path)
	reject("directory")
	rows[0] = row
	rows[0].Format = "opencode"
	rows[0].Database = path
	reject("missing database")
	rows[0] = row
	svc.recordLocalLaunchAlias("s", "replacement")
	if _, err := svc.localEventSession(ctx, "s"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("followed launch alias: %v", err)
	}
}

func TestSessionHistoryRejectsDeduplicatedStores(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const id = "20000000-0000-4000-8000-000000000001"
	h := config.Harness{Name: "claude", Format: "claude", IDRe: `/(?P<id>[^/]+)\.jsonl$`}
	for _, text := range []string{"original", "different"} {
		dir := t.TempDir()
		path := filepath.Join(dir, id+".jsonl")
		if err := os.WriteFile(path, fmt.Appendf(nil, "{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":%q}}\n", text), 0600); err != nil {
			t.Fatal(err)
		}
		h.Stores = append(h.Stores, config.Store{Glob: filepath.Join(dir, "*.jsonl")})
	}
	cfg := config.Config{Mux: "none", Harnesses: []config.Harness{h}}
	cfg.Harnesses[0].Stores = h.Stores[:1]
	svc := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return cfg, nil }})
	ctx := t.Context()
	first, err := svc.ReadHistoryPage(ctx, id, "0", 5)
	if err != nil || len(first.Turns) != 1 || first.Turns[0].Text != "original" {
		t.Fatalf("initial history: %+v %v", first, err)
	}
	if out, err := svc.Inspect(ctx, id, InspectOptions{HistoryPages: true, Events: true}); err != nil || !out.Capabilities.HistoryPages {
		t.Fatalf("initial inspection: %+v %v", out, err)
	}
	cfg.Harnesses[0] = h
	rows := session.Index(cfg)
	if len(rows) != 1 || !rows[0].AmbiguousHistory {
		t.Fatalf("expected store collision, got %+v", rows)
	}
	for _, cursor := range []string{"0", first.Cursor} {
		page, err := svc.ReadHistoryPage(ctx, id, cursor, 5)
		if !errors.Is(err, ErrAmbiguousID) || page.Cursor != "" || len(page.Turns) != 0 {
			t.Fatalf("ambiguous recovery: %+v %v", page, err)
		}
	}
	r := eventReader{svc: svc, id: id, key: id}
	if got, err := r.readLocal(ctx, nil); !errors.Is(err, ErrAmbiguousID) || got != nil {
		t.Fatalf("ambiguous event history: %+v %v", got, err)
	}
	if got, _, _, err := svc.ReadRecentTurns(ctx, id, TurnOptions{Limit: 5}); !errors.Is(err, ErrAmbiguousID) || len(got) != 0 {
		t.Fatalf("ambiguous recent turns: %+v %v", got, err)
	}
	// First use the previously cached display row, then a fresh inventory
	// on a transport which offers events without forward pages.
	for _, pages := range []bool{true, false} {
		if !pages {
			svc = New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return cfg, nil }})
		}
		out, err := svc.Inspect(ctx, id, InspectOptions{HistoryPages: pages, Events: true})
		if err != nil || out.Capabilities.HistoryPages || out.Capabilities.Events || out.Capabilities.Turns {
			t.Fatalf("advertised ambiguous history: %+v %v", out, err)
		}
	}
}

func TestSessionEventsPeerGenerationChangedDuringRead(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	host := config.Host{Name: "worker", Transport: "ssh worker"}
	cfg := config.Config{Mux: "none", Hosts: []config.Host{host}}
	svc := New(Options{
		Mux:           mux.New("none"),
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session { t.Fatal("used local namesake"); return nil },
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			return feedReport("worker-node", "first"), nil
		},
	})
	replaced := false
	t.Cleanup(setRemoteHostExec(func(context.Context, []string) ([]byte, error) {
		if replaced {
			svc.peers.mu.Lock()
			applyPeerReportLocked(svc.peers.entries[host.Name], host.Name, feedReport("worker-node", "next"), nil, time.Now())
			svc.peers.mu.Unlock()
		}
		return []byte(`{"id":"same","turns":[{"role":"assistant","text":"first run"}]}`), nil
	}))
	r := eventReader{svc: svc, host: host.Name, id: "same", key: "worker/same", remote: true}
	first, err := r.readRemote(t.Context(), nil)
	if err != nil || first.RunID != "first" || first.SessionID != r.key || len(first.Turns) != 1 {
		t.Fatalf("owner history: %+v %v", first, err)
	}
	replaced = true
	if next, err := r.readRemote(t.Context(), first); !errors.Is(err, ErrNotFound) || next != nil {
		t.Fatalf("old transcript labelled with new run: %+v %v", next, err)
	}
}

func TestSessionHistoryRejectsMalformedRelayPages(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	svc := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return config.Config{NodeID: "gateway"}, nil }})
	base, err := forwardPage(t.Context(), peerlink.HistoryReq{SessionID: "same", Host: "worker", After: "0", Limit: 1}, []session.Turn{{Role: "user", Text: "one"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		host  string
		reply map[string]any
	}{
		{"missing", map[string]any{"turns": base.Turns, "cursor": base.Cursor}},
		{"null", map[string]any{"turns": nil, "more": false, "cursor": base.Cursor}},
		{"skip", map[string]any{"turns": base.Turns, "more": true, "cursor": "2" + base.Cursor[1:]}},
		{"foreign", map[string]any{"session_id": "other/same", "turns": base.Turns, "more": false, "cursor": base.Cursor}},
		{"replay", map[string]any{"turns": base.Turns, "more": true, "cursor": base.Cursor}},
	} {
		key := tc.host + "/same"
		if tc.reply["session_id"] == nil {
			tc.reply["session_id"] = key
		}
		attachFeedPeer(t, svc, tc.host, func(context.Context, string, json.RawMessage) (any, error) { return tc.reply, nil })
		after := "0"
		if tc.host == "replay" {
			after = base.Cursor
		}
		if got, err := svc.ReadHistoryPage(t.Context(), key, after, 1); err == nil || got.Cursor != "" || len(got.Turns) != 0 {
			t.Fatalf("accepted malformed %s page: %+v %v", key, got, err)
		}
	}
}

func TestSessionHistoryPageSSHAndLimits(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := config.Config{Mux: "none", Hosts: []config.Host{{Name: "worker", Transport: "ssh worker"}}}
	svc := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session { t.Fatal("remote request indexed locally"); return nil }})
	rows := make([]session.Turn, 611)
	for i := range rows {
		rows[i] = session.Turn{Role: "user", Text: fmt.Sprint(i)}
	}
	remoteHostExecMu.Lock()
	old := remoteHostExecStdin
	remoteHostExecStdin = func(ctx context.Context, argv []string, stdin []byte) ([]byte, error) {
		var req peerlink.HistoryReq
		if !strings.Contains(strings.Join(argv, " "), "--history-page") || len(stdin) > 4096 || json.Unmarshal(stdin, &req) != nil || req.SessionID != "s" || req.Host != "worker" {
			t.Fatalf("invalid SSH command %q", argv)
		}
		page, err := forwardPage(ctx, req, rows, "")
		if err != nil {
			return nil, err
		}
		return json.Marshal(page)
	}
	remoteHostExecMu.Unlock()
	t.Cleanup(func() { remoteHostExecMu.Lock(); remoteHostExecStdin = old; remoteHostExecMu.Unlock() })
	first, err := svc.ReadHistoryPage(t.Context(), "worker/s", "0", 500)
	if err != nil || !first.More || len(first.Turns) != 500 || first.Turns[0].Text != "0" {
		t.Fatalf("first page %v %d", err, len(first.Turns))
	}
	rows = append(rows, session.Turn{Role: "assistant", Text: "late"})
	second, err := svc.ReadHistoryPage(t.Context(), "worker/s", first.Cursor, 500)
	if err != nil || second.More || len(second.Turns) != 112 || second.Turns[0].Text != "500" || second.Turns[111].Text != "late" {
		t.Fatalf("second page %v %d", err, len(second.Turns))
	}
	remoteHostExecMu.Lock()
	remoteHostExecStdin = func(context.Context, []string, []byte) ([]byte, error) { return []byte(`{"id":"s","turns":[]}`), nil }
	remoteHostExecMu.Unlock()
	if _, err := svc.ReadHistoryPage(t.Context(), "worker/s", "0", 10); err == nil {
		t.Fatal("accepted legacy tail as a forward page")
	}
	if err := ServeHistoryPage(t.Context(), strings.NewReader(strings.Repeat(" ", 4097)), io.Discard); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("oversize SSH request: %v", err)
	}
	big := session.Turn{Role: "assistant", Text: strings.Repeat("x", peerlink.MaxFrameBytes/2+1)}
	page, err := forwardPage(t.Context(), peerlink.HistoryReq{SessionID: "s", After: "0", Limit: 1}, []session.Turn{big}, "")
	if !errors.Is(err, ErrInvalidInput) || page.Cursor != "" {
		t.Fatalf("oversize single turn: %v cursor %q", err, page.Cursor)
	}
}
