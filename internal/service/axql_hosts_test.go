package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/wire"
)

const hostsQuery = "SELECT * FROM hosts;"
const recentHostsQuery = "SELECT name,status,first_seen,last_seen FROM hosts ORDER BY last_seen DESC;"

func hostQuery(t *testing.T, s *Service, req AXQLRequest) AXQLResponse {
	t.Helper()
	if req.Query == "" {
		req.Query = hostsQuery
	}
	got, err := s.AXQL(t.Context(), req, false)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestAXQLHostsRestartReconnectAndScopes(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	east := config.Host{Name: "east", Transport: "ssh private-destination"}
	cfg := config.Config{NodeID: "here", Mux: "none", Hosts: []config.Host{east, {Name: "west", Transport: "ssh west"}}}
	var calls atomic.Int32
	makeSvc := func(node string) *Service {
		return New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return cfg, nil }, FetchPeer: func(_ context.Context, h config.Host) (wire.Report, error) {
			calls.Add(1)
			if h == east && node != "" {
				return scopeReport(node), nil
			}
			return wire.Report{}, errors.New("unavailable")
		}})
	}
	owner := AXQLRequest{OwnerHistory: true}
	s := makeSvc("original")
	// Non-AXQL Service polling must be sufficient to establish history.
	if !s.refreshPeer(t.Context(), east, true) {
		t.Fatal("contact failed")
	}
	first := hostQuery(t, makeSvc(""), AXQLRequest{OwnerHistory: true, Peer: "east"})
	if first.Total != 1 || first.Rows[0][0] != "east" || first.Rows[0][1] != "disconnected" || first.Rows[0][2] == nil || first.Rows[0][2] != first.Rows[0][3] || first.Rows[0][4] != true {
		t.Fatalf("disconnected: %+v", first)
	}
	oldKey := first.Keys[0]
	if oldKey == "" || oldKey != first.Rows[0][5] {
		t.Fatal(first)
	}
	calls.Store(0)
	local := hostQuery(t, s, AXQLRequest{OwnerHistory: true, LocalOnly: true})
	if local.Total != 1 || local.Rows[0][1] != "local" || local.Rows[0][2] != nil || local.Rows[0][3] != nil || calls.Load() != 0 {
		t.Fatal(local)
	}
	if _, err := s.AXQL(t.Context(), AXQLRequest{Query: "UPDATE hosts SET status = 'closed' WHERE name = 'east'"}, true); err == nil || !strings.Contains(err.Error(), "read-only") || calls.Load() != 0 {
		t.Fatalf("update: %v", err)
	}
	online := hostQuery(t, makeSvc("original"), owner)
	if first.VerifiedHosts[oldKey] || !online.VerifiedHosts[oldKey] || oldKey != VerifiedAXQLHostKey("original") {
		t.Fatal("only verified online owner rows may transfer to the Host picker")
	}
	if online.Total != 3 || !slices.Equal(online.Columns, []string{"name", "status", "first_seen", "last_seen", "configured", "id"}) {
		t.Fatal(online)
	}
	for i, r := range online.Rows {
		switch r[0] {
		case "east":
			if online.Keys[i] != oldKey || r[1] != "online" || r[2] != first.Rows[0][2] || !r[3].(time.Time).After(r[2].(time.Time)) {
				t.Fatal(r)
			}
		case "west":
			if r[1] != "never_seen" || r[2] != nil || r[3] != nil {
				t.Fatal(r)
			}
		case "local":
		default:
			t.Fatal(r)
		}
	}
	cfg.Hosts = nil
	calls.Store(0)
	restart := makeSvc("original")
	removed := hostQuery(t, restart, owner)
	if removed.Total != 2 || calls.Load() != 0 || len(restart.allPeerHosts(cfg)) != 0 || hostQuery(t, restart, AXQLRequest{}).Total != 1 {
		t.Fatal(removed)
	}
	for _, r := range removed.Rows {
		if r[0] == "east" && (r[1] != "disconnected" || r[4] != false) {
			t.Fatal(r)
		}
	}
	if _, err := restart.AXQL(t.Context(), AXQLRequest{Query: hostsQuery, OwnerHistory: true, Peer: "east"}, true); !errors.Is(err, ErrAXQLPeerUnavailable) || calls.Load() != 0 {
		t.Fatalf("history provided a route: %v", err)
	}
	cfg.Hosts = []config.Host{{Name: "east", Transport: "ssh replaced"}}
	replaced := hostQuery(t, makeSvc(""), AXQLRequest{Peer: "east", OwnerHistory: true})
	if replaced.Total != 1 || replaced.Rows[0][1] != "never_seen" || replaced.Rows[0][2] != nil || replaced.Keys[0] == oldKey {
		t.Fatal(replaced)
	}
	cfg.Hosts = []config.Host{east}
	replacement := hostQuery(t, makeSvc("another"), owner)
	if replacement.Total != 3 || !slices.Contains(replacement.Keys, oldKey) {
		t.Fatal(replacement)
	}
	if got := hostQuery(t, makeSvc(""), AXQLRequest{OwnerHistory: true, Peer: "east"}); got.Total != 1 || got.Keys[0] == oldKey || got.Rows[0][1] != "disconnected" {
		t.Fatal(got)
	}
}

func TestAXQLHostsPrivatePages(t *testing.T) {
	s := scopeService(t, func(_ context.Context, h config.Host) (wire.Report, error) { return scopeReport("node-" + h.Name), nil })
	first := hostQuery(t, s, AXQLRequest{Query: recentHostsQuery, OwnerHistory: true, PageSize: 1})
	if first.NextCursor == "" || first.Total != 3 {
		t.Fatal(first)
	}
	next := AXQLRequest{Query: recentHostsQuery, Cursor: first.NextCursor, OwnerHistory: true}
	same := hostQuery(t, s, next)
	fresh := New(Options{LoadConfig: s.loadCfg, FetchPeer: s.fetchPeerFn, Mux: mux.New("none")})
	other := hostQuery(t, fresh, next)
	if !slices.Equal(same.Rows[0], other.Rows[0]) || same.Keys[0] == first.Keys[0] {
		t.Fatalf("unstable %v / %v", same.Rows, other.Rows)
	}
	for _, r := range []AXQLRequest{{Query: recentHostsQuery, Cursor: first.NextCursor}, {Query: recentHostsQuery, Cursor: first.NextCursor, LocalOnly: true}, {Query: recentHostsQuery, Cursor: first.NextCursor, Peer: "east", OwnerHistory: true}} {
		if _, err := s.AXQL(t.Context(), r, false); !errors.Is(err, ErrAXQLStaleCursor) {
			t.Fatalf("scope accepted: %v", err)
		}
	}
	replaced := New(Options{LoadConfig: s.loadCfg, Mux: mux.New("none"), FetchPeer: func(_ context.Context, h config.Host) (wire.Report, error) {
		return scopeReport("other-" + h.Name), nil
	}})
	if _, err := replaced.AXQL(t.Context(), next, false); !errors.Is(err, ErrAXQLStaleCursor) {
		t.Fatalf("replacement accepted: %v", err)
	}
}

func TestAXQLHostsRegistryExpiryAndAliases(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := config.Config{NodeID: "here", Mux: "none"}
	s := New(Options{LoadConfig: func() (config.Config, error) { return cfg, nil }, Mux: mux.New("none"), FetchPeer: func(_ context.Context, h config.Host) (wire.Report, error) {
		if h.Name == "self" {
			return scopeReport("here"), nil
		}
		return scopeReport("same"), nil
	}})
	reg := hostreg.Record{Name: "transient", Transport: "ssh transient"}
	if err := hostreg.Register(reg); err != nil {
		t.Fatal(err)
	}
	owner := AXQLRequest{OwnerHistory: true}
	one := hostQuery(t, s, owner)
	if one.Total != 2 {
		t.Fatal(one)
	}
	reg.Updated = time.Now().Add(-24 * time.Hour)
	if err := axdir.WriteJSON(axdir.StatePath("hosts", reg.Name+".json"), reg); err != nil {
		t.Fatal(err)
	}
	if got := hostQuery(t, s, owner); got.Total != 2 || !slices.Contains(got.Keys, one.Keys[0]) || len(hostreg.List()) != 0 {
		t.Fatal(got)
	}
	cfg.Hosts = []config.Host{{Name: "new", Transport: "ssh new"}, {Name: "second", Transport: "ssh another"}, {Name: "self", Transport: "ssh self"}}
	got := hostQuery(t, s, owner)
	if got.Total != 2 || !slices.Contains(got.Keys, one.Keys[0]) || !slices.Contains(got.Keys, one.Keys[1]) || !strings.Contains(fmt.Sprint(got.Rows), "new online") {
		t.Fatal(got)
	}
}

func TestAXQLHostsConnectorAuthorization(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := config.Config{NodeID: "here", Mux: "none", Server: config.ServerConfig{Peers: []config.ServerPeer{{Name: "worker"}}}}
	s := New(Options{LoadConfig: func() (config.Config, error) { return cfg, nil }, Mux: mux.New("none")})
	conn := &peerlink.Conn{}
	unregister, err := s.ActivateRelayPeer("worker", "verified", true, conn, wire.Capability{})
	if err != nil {
		t.Fatal(err)
	}
	s.ApplyRelayReport("worker", &peerlink.Conn{}, scopeReport("verified"))
	s.ApplyRelayReport("worker", conn, scopeReport("wrong"))
	s.ApplyRelayReport("worker", conn, wire.Report{NodeID: "verified", SchemaVersion: wire.SchemaVersion + 1})
	owner := AXQLRequest{OwnerHistory: true, Peer: "worker"}
	if got := hostQuery(t, s, owner); got.Rows[0][1] != "never_seen" {
		t.Fatal(got)
	}
	s.ApplyRelayReport("worker", conn, scopeReport("verified"))
	online := hostQuery(t, s, owner)
	if online.Rows[0][1] != "online" || online.Rows[0][2] == nil {
		t.Fatal(online)
	}
	unregister()
	s.ApplyRelayReport("worker", conn, scopeReport("verified"))
	if got := hostQuery(t, s, owner); got.Rows[0][1] != "disconnected" || got.Rows[0][3] != online.Rows[0][3] {
		t.Fatal(got)
	}
	cfg.Server.Peers = nil
	if got := hostQuery(t, s, AXQLRequest{}); got.Total != 1 {
		t.Fatal(got)
	}
	if got := hostQuery(t, s, AXQLRequest{OwnerHistory: true}); got.Total != 2 {
		t.Fatal(got)
	}
}

func TestHostHistoryConcurrentWrites(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := config.Config{NodeID: "here"}
	h := config.Host{Name: "east", Transport: "ssh private-command", Shell: "secret-shell"}
	start := time.Unix(1700000000, 0).UTC()
	var wg sync.WaitGroup
	for i := range 24 {
		wg.Go(func() {
			node := fmt.Sprintf("private-node-%d", i%3)
			if err := RecordHostReport(cfg, h, scopeReport(node), start.Add(time.Duration(i)*time.Minute)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for _, rep := range []wire.Report{scopeReport("here"), scopeReport(""), scopeReport("bad/node"), {SchemaVersion: wire.SchemaVersion + 1, NodeID: "invalid"}} {
		if err := RecordHostReport(cfg, h, rep, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	hist, err := readHostHistory()
	if err != nil || len(hist.Machines) != 3 || hist.Bindings[hostBindingKey(h)].Key != hostMachineKey("private-node-2") {
		t.Fatalf("history %+v %v", hist, err)
	}
	for i := range 3 {
		r := hist.Machines[hostMachineKey(fmt.Sprintf("private-node-%d", i))]
		if !r.First.Equal(start.Add(time.Duration(i)*time.Minute)) || r.Last.Sub(r.First) != 21*time.Minute {
			t.Fatal(r)
		}
	}
	path := axdir.StatePath("host-history.json")
	raw, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(raw), "private-") || strings.Contains(string(raw), "secret-shell") {
		t.Fatalf("unsafe ledger: %v", err)
	}
	wantMode := os.FileMode(0600)
	if runtime.GOOS == "windows" {
		wantMode = 0666 // Go reports only the read-only attribute, not ACLs.
	}
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != wantMode {
		t.Fatalf("contact permissions: %v %v", info, err)
	}
}

func TestAXQLHostsPeerCacheManagedOwnerHistoryPaging(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	cfg := config.Config{
		NodeID: "here-managed",
		Mux:    "none",
		Hosts: []config.Host{
			{Name: "east", Transport: "ssh east"},
			{Name: "west", Transport: "ssh west"},
		},
	}

	const secretTranscript = "PRIVATE_TRANSCRIPT_NEVER_PERSIST_4242"
	trDir := t.TempDir()
	trPath := filepath.Join(trDir, "s1.jsonl")
	if err := os.WriteFile(trPath, []byte(`{"type":"user","timestamp":"2026-12-01T10:00:00Z","message":{"role":"user","content":"`+secretTranscript+`"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var eastNode atomic.Value
	eastNode.Store("node-east")
	var sessions atomic.Pointer[[]session.Session]
	baseSessions := []session.Session{
		{Details: session.Details{ID: "s-01", Harness: "claude", Title: "one", Dir: trDir}, File: trPath, Format: "claude"},
		{Details: session.Details{ID: "s-02", Harness: "claude", Title: "two", Dir: trDir}, File: trPath, Format: "claude"},
	}
	sessions.Store(&baseSessions)

	svc := New(Options{
		PeerCacheManaged: true,
		Mux:              mux.New("none"),
		LoadConfig:       func() (config.Config, error) { return cfg, nil },
		IndexSessions:    func(config.Config) []session.Session { return slices.Clone(*sessions.Load()) },
		FetchPeer: func(_ context.Context, h config.Host) (wire.Report, error) {
			switch h.Name {
			case "east":
				return wire.Report{
					SchemaVersion: wire.SchemaVersion,
					NodeID:        eastNode.Load().(string),
					Hostname:      "east",
					Sessions:      []wire.Session{{Details: session.Details{ID: "e-1", Harness: "codex"}}},
				}, nil
			case "west":
				return scopeReport("node-west"), nil
			default:
				return wire.Report{}, errors.New("unknown")
			}
		},
	})

	// Helper to evict axqlCache completely via real LRU insertions.
	evictCache := func() {
		t.Helper()
		for i := range axqlSnapCacheMaxEntries + 2 {
			q := fmt.Sprintf("SELECT id FROM sessions WHERE id != 'evict-%d' ORDER BY id", i)
			if _, err := svc.AXQL(t.Context(), AXQLRequest{Query: q, PageSize: 1, LocalOnly: true}, false); err != nil {
				t.Fatalf("evict query %d: %v", i, err)
			}
		}
	}

	// 1. PeerCacheManaged + OwnerHistory paging on hosts survives axqlCache eviction
	// while keeping frozen first_seen/last_seen rows and strict cursor checks.
	h1 := hostQuery(t, svc, AXQLRequest{Query: recentHostsQuery, OwnerHistory: true, PageSize: 1})
	if h1.Total != 3 || !h1.HasMore || h1.NextCursor == "" {
		t.Fatalf("hosts page 1 = %+v", h1)
	}
	curH1, err := decodeAXQLCursor(h1.NextCursor)
	if err != nil {
		t.Fatal(err)
	}
	evictCache()
	if svc.axqlCache.has(curH1.SnapID) {
		t.Fatalf("expected hosts snapID %q evicted from axqlCache", curH1.SnapID)
	}
	h2 := hostQuery(t, svc, AXQLRequest{Query: recentHostsQuery, OwnerHistory: true, Cursor: h1.NextCursor})
	if h2.Total != 3 || !h2.HasMore || h2.NextCursor == "" || h2.Keys[0] == h1.Keys[0] {
		t.Fatalf("hosts page 2 after cache miss = %+v", h2)
	}
	h3 := hostQuery(t, svc, AXQLRequest{Query: recentHostsQuery, OwnerHistory: true, Cursor: h2.NextCursor})
	if h3.Total != 3 || h3.HasMore || h3.Keys[0] == h1.Keys[0] || h3.Keys[0] == h2.Keys[0] {
		t.Fatalf("hosts page 3 after cache miss = %+v", h3)
	}

	// 2. PeerCacheManaged + OwnerHistory paging on host_summary survives axqlCache eviction.
	const hostSumQ = "SELECT name, status, session_count, live_session_count, location_count FROM host_summary ORDER BY name"
	hs1 := hostQuery(t, svc, AXQLRequest{Query: hostSumQ, OwnerHistory: true, PageSize: 1})
	if hs1.Total != 3 || !hs1.HasMore || hs1.NextCursor == "" || hs1.Rows[0][0] != "east" || hs1.Rows[0][2] != int64(1) {
		t.Fatalf("host_summary page 1 = %+v", hs1)
	}
	curHS1, err := decodeAXQLCursor(hs1.NextCursor)
	if err != nil {
		t.Fatal(err)
	}
	evictCache()
	if svc.axqlCache.has(curHS1.SnapID) {
		t.Fatalf("expected host_summary snapID %q evicted from axqlCache", curHS1.SnapID)
	}
	hs2 := hostQuery(t, svc, AXQLRequest{Query: hostSumQ, OwnerHistory: true, Cursor: hs1.NextCursor})
	if hs2.Total != 3 || !hs2.HasMore || hs2.Rows[0][0] != "local" || hs2.Rows[0][2] != int64(2) {
		t.Fatalf("host_summary page 2 after cache miss = %+v", hs2)
	}
	hs3 := hostQuery(t, svc, AXQLRequest{Query: hostSumQ, OwnerHistory: true, Cursor: hs2.NextCursor})
	if hs3.Total != 3 || hs3.HasMore || hs3.Rows[0][0] != "west" || hs3.Rows[0][2] != int64(2) || hs3.Rows[0][4] != int64(1) {
		t.Fatalf("host_summary page 3 after cache miss = %+v", hs3)
	}

	// 3. Oversized joined snapshot (> axqlSnapCacheMaxSingle = 4 MiB) is skipped by
	// axqlCache.put; paging hosts JOIN sessions and host_summary JOIN sessions still succeeds.
	bigTitle := strings.Repeat("b", 512<<10)
	bigSessions := make([]session.Session, 10)
	for i := range bigSessions {
		bigSessions[i] = session.Session{
			Details: session.Details{ID: fmt.Sprintf("big-%02d", i), Harness: "claude", Title: bigTitle, Dir: trDir},
		}
	}
	sessions.Store(&bigSessions)

	for _, tc := range []struct {
		name  string
		query string
	}{
		{"hosts_join_sessions", "SELECT h.name, s.id FROM hosts h JOIN sessions s ON h.name = COALESCE(s.host, 'local') WHERE h.status = 'local' ORDER BY s.id"},
		{"host_summary_join_sessions", "SELECT hs.name, hs.session_count, s.id FROM host_summary hs JOIN sessions s ON hs.name = COALESCE(s.host, 'local') WHERE hs.status = 'local' ORDER BY s.id"},
	} {
		t.Run("oversized_"+tc.name, func(t *testing.T) {
			p1 := hostQuery(t, svc, AXQLRequest{Query: tc.query, OwnerHistory: true, PageSize: 3})
			if p1.Total != 10 || len(p1.Rows) != 3 || !p1.HasMore || p1.NextCursor == "" {
				t.Fatalf("%s page 1 = %+v", tc.name, p1)
			}
			cur, err := decodeAXQLCursor(p1.NextCursor)
			if err != nil {
				t.Fatal(err)
			}
			if svc.axqlCache.has(cur.SnapID) {
				t.Fatalf("%s oversized snapshot unexpectedly retained in axqlCache", tc.name)
			}
			p2 := hostQuery(t, svc, AXQLRequest{Query: tc.query, OwnerHistory: true, Cursor: p1.NextCursor})
			if p2.Total != 10 || len(p2.Rows) != 3 || !p2.HasMore || p2.Keys[0] == p1.Keys[0] {
				t.Fatalf("%s page 2 = %+v", tc.name, p2)
			}
			// Cursor checks stay strict on cache miss: dropping OwnerHistory fails closed.
			if _, err := svc.AXQL(t.Context(), AXQLRequest{Query: tc.query, Cursor: p1.NextCursor}, false); !errors.Is(err, ErrAXQLStaleCursor) {
				t.Fatalf("%s without OwnerHistory got %v, want ErrAXQLStaleCursor", tc.name, err)
			}
			// Mutating query-visible joined session data invalidates cursor fail-closed.
			drifted := append(slices.Clone(bigSessions), session.Session{
				Details: session.Details{ID: "big-99", Harness: "claude", Title: "extra", Dir: trDir},
			})
			sessions.Store(&drifted)
			if _, err := svc.AXQL(t.Context(), AXQLRequest{Query: tc.query, OwnerHistory: true, Cursor: p1.NextCursor}, false); !errors.Is(err, ErrAXQLStaleCursor) {
				t.Fatalf("%s after joined data drift got %v, want ErrAXQLStaleCursor", tc.name, err)
			}
			sessions.Store(&bigSessions)

			// Bumping snapshot revision also invalidates cursor fail-closed.
			svc.snapshotRevision.Add(1)
			if _, err := svc.AXQL(t.Context(), AXQLRequest{Query: tc.query, OwnerHistory: true, Cursor: p1.NextCursor}, false); !errors.Is(err, ErrAXQLStaleCursor) {
				t.Fatalf("%s after revision bump got %v, want ErrAXQLStaleCursor", tc.name, err)
			}
		})
	}

	// 4. Cursor check stays strict when peer NodeID changes after cache miss.
	sessions.Store(&baseSessions)
	pSwap := hostQuery(t, svc, AXQLRequest{Query: hostSumQ, OwnerHistory: true, PageSize: 1})
	evictCache()
	eastNode.Store("node-east-replaced")
	if _, err := svc.AXQL(t.Context(), AXQLRequest{Query: hostSumQ, OwnerHistory: true, Cursor: pSwap.NextCursor}, false); !errors.Is(err, ErrAXQLStaleCursor) {
		t.Fatalf("peer swap after cache miss got %v, want ErrAXQLStaleCursor", err)
	}
	eastNode.Store("node-east")

	// 5. Transcript-bearing host join NEVER persists transcript content or host-page files.
	beforeFiles, _ := os.ReadDir(axqlStateDir("host-pages"))
	const trJoinQ = "SELECT h.name, a.last_user_message FROM hosts h JOIN session_activity a ON h.name = COALESCE(a.host, 'local') ORDER BY a.id"
	tr1, err := svc.AXQL(t.Context(), AXQLRequest{Query: trJoinQ, OwnerHistory: true, PageSize: 1}, false)
	if err != nil || tr1.Total != 2 || !tr1.HasMore || tr1.Rows[0][1] != secretTranscript {
		t.Fatalf("transcript+hosts join page 1 = %+v err=%v", tr1, err)
	}
	evictCache()
	tr2, err := svc.AXQL(t.Context(), AXQLRequest{Query: trJoinQ, OwnerHistory: true, Cursor: tr1.NextCursor}, false)
	if err != nil || tr2.Total != 2 || tr2.HasMore || tr2.Rows[0][1] != secretTranscript {
		t.Fatalf("transcript+hosts join page 2 after cache miss = %+v err=%v", tr2, err)
	}
	afterFiles, _ := os.ReadDir(axqlStateDir("host-pages"))
	if len(afterFiles) != len(beforeFiles) {
		t.Fatalf("transcript query wrote host-pages file: before=%d after=%d", len(beforeFiles), len(afterFiles))
	}
	for _, entry := range afterFiles {
		raw, err := os.ReadFile(filepath.Join(axqlStateDir("host-pages"), entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), secretTranscript) || strings.Contains(string(raw), "bbbbbbbb") {
			t.Fatalf("host-pages/%s leaked transcript or session content", entry.Name())
		}
	}
}
