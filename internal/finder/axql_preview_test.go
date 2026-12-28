package finder

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/messageindex"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

func writeClaudeTranscriptFixture(t *testing.T, path string, turns [][2]string) {
	t.Helper()
	var b strings.Builder
	base := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	for i, turn := range turns {
		rec := map[string]any{
			"type":      turn[0],
			"timestamp": base.Add(time.Duration(i) * time.Minute).Format(time.RFC3339),
			"message": map[string]any{
				"role":    turn[0],
				"content": turn[1],
			},
		}
		raw, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(raw)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(b.String()), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestAXQLLazyPreviewSessionTranscriptLocalAndPeerMatchesLivePicker(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))

	f1 := filepath.Join(dir, "s1.jsonl")
	writeClaudeTranscriptFixture(t, f1, [][2]string{
		{"user", "check deployment checklist"},
		{"assistant", "LOCAL_TRANSCRIPT_WITNESS_ALPHA"},
	})

	now := time.Now().UTC()
	s1 := session.Session{
		Details: session.Details{ID: "s1", Name: "alpha-local", Harness: "claude", Dir: dir, Last: now},
		File:    f1,
	}
	s2 := session.Session{
		Details: session.Details{ID: "s2", Name: "bravo-peer", Harness: "codex", Dir: "/srv/b", Last: now.Add(-time.Minute)},
		Host:    "peer1",
	}

	var remoteCalls atomic.Int32
	var resp service.AXQLResponse
	p := newIsolatedMessagePicker(t, []session.Session{s1, s2}, func(_ context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		return resp, nil
	})
	p.Config = config.Default()
	p.Config.Hosts = []config.Host{{Name: "peer1", Transport: "ssh peer1.example"}}
	p.RemotePreview = func(s session.Session) []string {
		remoteCalls.Add(1)
		if s.Host != "peer1" || s.ID != "s2" {
			t.Errorf("unexpected RemotePreview target: host=%q id=%q", s.Host, s.ID)
		}
		return []string{"PEER_REMOTE_TRANSCRIPT_BRAVO"}
	}
	p.sc.cols, p.sc.rows = 100, 32

	wantLocal := previewLines(p.View, p.mx, nil, s1, "")
	if wantLocal.unavailable || !strings.Contains(view.StripANSI(strings.Join(wantLocal.lines, "\n")), "LOCAL_TRANSCRIPT_WITNESS_ALPHA") {
		t.Fatalf("live picker baseline transcript failed: unavailable=%v lines=%q", wantLocal.unavailable, wantLocal.lines)
	}

	// 1. Session-bearing results (sessions, session_activity, join) show exact same local & peer transcripts.
	for _, tc := range []struct {
		name string
		sql  string
		resp service.AXQLResponse
	}{
		{
			name: "sessions",
			sql:  "SELECT id, name FROM sessions",
			resp: service.AXQLResponse{
				Kind:        string(axql.StmtSelect),
				Entity:      axql.EntitySessions,
				Columns:     []string{"id", "name"},
				Rows:        [][]any{{"s1", "alpha-local"}, {"s2", "bravo-peer"}},
				Keys:        []string{"s1", "peer1/s2"},
				SessionKeys: []string{"s1", "peer1/s2"},
				Total:       2,
			},
		},
		{
			name: "session_activity",
			sql:  "SELECT id, last_user_message FROM session_activity",
			resp: service.AXQLResponse{
				Kind:        string(axql.StmtSelect),
				Entity:      axql.EntitySessionActivity,
				Columns:     []string{"id", "last_user_message"},
				Rows:        [][]any{{"s1", "check deployment checklist"}, {"peer1/s2", "peer prompt"}},
				Keys:        []string{"s1", "peer1/s2"},
				SessionKeys: []string{"s1", "peer1/s2"},
				Total:       2,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp = tc.resp
			openInlineAXQL(p, tc.sql)
			p.runAXQLQuery()
			gotLocal := view.StripANSI(strings.Join(p.preview, "\n"))
			if gotLocal != view.StripANSI(strings.Join(wantLocal.lines, "\n")) {
				t.Fatalf("%s local transcript mismatch:\ngot:\n%s\nwant:\n%s", tc.name, gotLocal, view.StripANSI(strings.Join(wantLocal.lines, "\n")))
			}
			// Move to peer row -> loads peer transcript via authorized RemotePreview.
			p.handle(ev{t: evRune, r: 'j'})
			if gotPeer := strings.Join(p.preview, "\n"); !strings.Contains(gotPeer, "PEER_REMOTE_TRANSCRIPT_BRAVO") {
				t.Fatalf("%s peer transcript missing: %q", tc.name, gotPeer)
			}
		})
	}

	// Shared cache reused across queries and renders: RemotePreview called ONCE total!
	for range 15 {
		_ = p.frameLines()
	}
	if calls := remoteCalls.Load(); calls != 1 {
		t.Fatalf("expected RemotePreview cached after 1 fetch across queries/renders, got %d", calls)
	}

	// 2. Updated local transcript file is picked up on markPreviewDirty (mtime change).
	p.handle(ev{t: evRune, r: 'k'}) // back to s1
	writeClaudeTranscriptFixture(t, f1, [][2]string{
		{"user", "check deployment checklist"},
		{"assistant", "LOCAL_TRANSCRIPT_WITNESS_ALPHA"},
		{"assistant", "UPDATED_TURN_WITNESS_GAMMA"},
	})
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(f1, future, future); err != nil {
		t.Fatal(err)
	}
	p.markPreviewDirty()
	if !strings.Contains(view.StripANSI(strings.Join(p.preview, "\n")), "UPDATED_TURN_WITNESS_GAMMA") {
		t.Fatalf("updated transcript was not refreshed: %q", view.StripANSI(strings.Join(p.preview, "\n")))
	}

	// 3. Unauthorized / unavailable RemotePreview falls back safely to row detail without panicking.
	p.RemotePreview = nil
	delete(p.previewCache, previewID{key: "peer1/s2"})
	p.handle(ev{t: evRune, r: 'j'})
	gotFallback := view.StripANSI(strings.Join(p.preview, "\n"))
	if !strings.Contains(gotFallback, "Session: peer1/s2") || !strings.Contains(gotFallback, "peer prompt") {
		t.Fatalf("expected row detail fallback when RemotePreview is nil, got:\n%s", gotFallback)
	}
}

func TestAXQLLazyPreviewVerifiedLocalMessageExactKeyNoOverfetchAndRemoteDenied(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))

	f1 := filepath.Join(dir, "s1.jsonl")
	writeClaudeTranscriptFixture(t, f1, [][2]string{
		{"user", "FIRST_MSG_SECRET_ONE"},
		{"assistant", "EXACT_TARGET_MESSAGE_CONTENT_WITH_MULTILINE\nSECOND_PARAGRAPH_WITNESS"},
		{"user", "THIRD_MSG_SECRET_THREE"},
	})

	now := time.Now().UTC()
	s1 := session.Session{
		Details: session.Details{ID: "s1", Name: "alpha-local", Harness: "claude", Dir: dir, Last: now},
		File:    f1,
	}
	sRemote := session.Session{
		Details: session.Details{ID: "s2", Name: "remote-peer", Harness: "codex", Dir: "/srv/b", Last: now},
		Host:    "peer1",
	}
	sObs := session.Session{
		Details:      session.Details{ID: "s3", Name: "observed-only", Harness: "omp", Dir: dir, Last: now},
		File:         f1,
		ObservedOnly: true,
	}

	// Compute the exact canonical msg:<hex> key from the real local messageindex.
	var msgs []messageindex.Message
	if err := messageindex.Scan(context.Background(), config.Default(), []session.Session{s1}, messageindex.Options{}, func(m messageindex.Message) error {
		msgs = append(msgs, m)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 3 {
		t.Fatalf("expected 3 scanned messages, got %d", len(msgs))
	}
	exactKey2 := service.AXQLMessageKey("s1", msgs[1])
	tamperedKey := "msg:" + strings.Repeat("a", 32)

	var remoteCalls atomic.Int32
	var resp service.AXQLResponse
	p := newIsolatedMessagePicker(t, []session.Session{s1, sRemote, sObs}, func(_ context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		return resp, nil
	})
	p.Config = config.Default()
	p.RemotePreview = func(session.Session) []string {
		remoteCalls.Add(1)
		return []string{"UNAUTHORIZED_REMOTE_HISTORY"}
	}
	p.sc.cols, p.sc.rows = 100, 32

	// 1. Project ONLY session_id, role, timestamp (NO content column!): verified local source loads exact message #2.
	resp = service.AXQLResponse{
		Kind:        string(axql.StmtSelect),
		Entity:      axql.EntityMessages,
		Columns:     []string{"session_id", "role", "timestamp"},
		Rows:        [][]any{{"s1", "assistant", "2026-12-20T10:01:00Z"}, {"s1", "assistant", "2026-12-20T10:01:00Z"}, {"s2", "user", "2026-12-20T10:02:00Z"}, {"s3", "user", "2026-12-20T10:02:00Z"}},
		Keys:        []string{exactKey2, tamperedKey, exactKey2, exactKey2},
		SessionKeys: []string{"s1", "s1", "peer1/s2", "s3"},
		Total:       4,
	}
	openInlineAXQL(p, "SELECT session_id, role, timestamp FROM messages")
	p.runAXQLQuery()

	plain0 := view.StripANSI(strings.Join(p.preview, "\n"))
	if !strings.Contains(plain0, "EXACT_TARGET_MESSAGE_CONTENT_WITH_MULTILINE") ||
		!strings.Contains(plain0, "SECOND_PARAGRAPH_WITNESS") ||
		strings.Contains(plain0, "FIRST_MSG_SECRET_ONE") ||
		strings.Contains(plain0, "THIRD_MSG_SECRET_THREE") {
		t.Fatalf("verified message preview showed wrong content:\n%s", plain0)
	}
	footer0 := view.StripANSI(strings.Join(p.previewFooter(p.geometry().preview), "\n"))
	if !strings.Contains(footer0, "verified message") {
		t.Fatalf("expected verified message footer, got %q", footer0)
	}

	// Repeated 900ms markPreviewDirty at identical width must not re-render; resize re-wraps from cache without re-scanning.
	st := p.axqlPreviewState(false)
	if st == nil || st.messageRuns != 1 {
		t.Fatalf("expected 1 verified message render run, got %+v", st)
	}
	for range 8 {
		p.markPreviewDirty()
	}
	if st.messageRuns != 1 {
		t.Fatalf("900ms markPreviewDirty re-rendered unchanged verified message: runs=%d", st.messageRuns)
	}
	p.sc.cols = 52
	p.syncAXQLPreview()
	if st.messageRuns != 2 {
		t.Fatalf("width change did not re-wrap cached verified message: runs=%d", st.messageRuns)
	}

	// 2. Tampered/mismatched msg:<hex> key NEVER guesses another message; falls back cleanly to row detail.
	p.handle(ev{t: evRune, r: 'j'})
	plain1 := view.StripANSI(strings.Join(p.preview, "\n"))
	if strings.Contains(plain1, "FIRST_MSG_SECRET_ONE") || strings.Contains(plain1, "EXACT_TARGET_MESSAGE_CONTENT") || !strings.Contains(plain1, "Message: "+tamperedKey) {
		t.Fatalf("tampered message key must fall back to row detail without substituting another message:\n%s", plain1)
	}

	// 3. Remote messages row NEVER calls RemotePreview (no unauthorized remote history); falls back to row detail.
	p.handle(ev{t: evRune, r: 'j'})
	plain2 := view.StripANSI(strings.Join(p.preview, "\n"))
	if remoteCalls.Load() != 0 || strings.Contains(plain2, "UNAUTHORIZED_REMOTE_HISTORY") || !strings.Contains(plain2, "Session: peer1/s2") {
		t.Fatalf("remote messages row must never call RemotePreview: calls=%d preview=%q", remoteCalls.Load(), plain2)
	}

	// 4. ObservedOnly session is unauthorized for local transcript indexing; falls back safely to row detail.
	p.handle(ev{t: evRune, r: 'j'})
	plain3 := view.StripANSI(strings.Join(p.preview, "\n"))
	if strings.Contains(plain3, "EXACT_TARGET_MESSAGE_CONTENT") || !strings.Contains(plain3, "Session: s3") {
		t.Fatalf("observed-only session leaked verified message content:\n%s", plain3)
	}

	// 5. Rotating/replacing the transcript so exactKey2 no longer exists invalidates cache and falls back cleanly.
	p.handle(ev{t: evRune, r: 'g'}) // back to row 0 (exactKey2)
	writeClaudeTranscriptFixture(t, f1, [][2]string{
		{"user", "ROTATED_UNRELATED_MESSAGE"},
	})
	future := time.Now().Add(3 * time.Second)
	if err := os.Chtimes(f1, future, future); err != nil {
		t.Fatal(err)
	}
	p.markPreviewDirty()
	plainRotated := view.StripANSI(strings.Join(p.preview, "\n"))
	if strings.Contains(plainRotated, "ROTATED_UNRELATED_MESSAGE") || strings.Contains(plainRotated, "EXACT_TARGET_MESSAGE_CONTENT") || !strings.Contains(plainRotated, "Message: "+exactKey2) {
		t.Fatalf("rotated transcript substituted wrong message instead of falling back to row detail:\n%s", plainRotated)
	}
}

func TestAXQLLazyPreviewAsyncStaleCrossRowCrossHostCancellationAndFallback(t *testing.T) {
	now := time.Now().UTC()
	sLocal := session.Session{
		Details: session.Details{ID: "s1", Name: "local-one", Harness: "claude", Dir: "/src/l", Last: now},
		File:    filepath.Join(t.TempDir(), "missing.jsonl"),
	}
	sPeer1 := session.Session{
		Details: session.Details{ID: "p1", Name: "peer-one", Harness: "codex", Dir: "/srv/p1", Last: now},
		Host:    "peer1",
	}
	sPeer2 := session.Session{
		Details: session.Details{ID: "p2", Name: "peer-two", Harness: "pi", Dir: "/srv/p2", Last: now},
		Host:    "peer2",
	}

	peer1Gate := make(chan struct{})
	peer1Started := make(chan struct{}, 1)

	var resp service.AXQLResponse
	p := newIsolatedMessagePicker(t, []session.Session{sLocal, sPeer1, sPeer2}, func(_ context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		return resp, nil
	})
	p.Config = config.Default()
	p.Config.Hosts = []config.Host{
		{Name: "peer1", Transport: "ssh peer1.example"},
		{Name: "peer2", Transport: "ssh peer2.example"},
	}
	p.done = make(chan struct{})
	defer close(p.done)
	p.previewReady = make(chan previewResult, 8)
	p.RemotePreview = func(s session.Session) []string {
		if s.Host == "peer1" {
			select {
			case peer1Started <- struct{}{}:
			default:
			}
			<-peer1Gate
			return []string{"STALE_PEER1_TRANSCRIPT"}
		}
		return []string{"FRESH_PEER2_TRANSCRIPT"}
	}
	p.sc.cols, p.sc.rows = 100, 30

	// 1. Start async fetch on row 0 (peer1/p1), switch to row 1 (peer2/p2), let peer1 finish late.
	resp = service.AXQLResponse{
		Kind:        string(axql.StmtSelect),
		Entity:      axql.EntitySessions,
		Columns:     []string{"id", "name"},
		Rows:        [][]any{{"p1", "peer-one"}, {"p2", "peer-two"}, {"s1", "local-one"}},
		Keys:        []string{"peer1/p1", "peer2/p2", "s1"},
		SessionKeys: []string{"peer1/p1", "peer2/p2", "s1"},
		Total:       3,
	}
	openInlineAXQL(p, "SELECT id, name FROM sessions")
	p.runAXQLQuery()
	p.buildPreview() // fire debounce for peer1/p1
	<-peer1Started

	// Move cursor to row 1 (peer2/p2) BEFORE peer1 returns.
	p.handle(ev{t: evRune, r: 'j'})
	p.buildPreview()
	resPeer2 := <-p.previewReady
	p.applyPreview(resPeer2)
	if !strings.Contains(strings.Join(p.preview, "\n"), "FRESH_PEER2_TRANSCRIPT") {
		t.Fatalf("peer2 preview did not apply: %q", p.preview)
	}

	// Unblock stale peer1 response and feed it through applyPreview: MUST NOT overwrite peer2!
	close(peer1Gate)
	resPeer1 := <-p.previewReady
	p.applyPreview(resPeer1)
	if got := strings.Join(p.preview, "\n"); strings.Contains(got, "STALE_PEER1_TRANSCRIPT") || !strings.Contains(got, "FRESH_PEER2_TRANSCRIPT") {
		t.Fatalf("stale cross-row/cross-host preview overwrote active preview: %q", got)
	}

	// Canceled async message preview clears p.fetching without caching or clobbering active preview.
	canceledID := previewID{key: "s1", query: axqlMessagePreviewPref + "msg:" + strings.Repeat("b", 32)}
	p.fetching[canceledID] = true
	p.applyPreview(previewResult{previewID: canceledID, canceled: true})
	if p.fetching[canceledID] {
		t.Fatal("canceled preview did not clear fetching slot")
	}
	if _, cached := p.previewCache[canceledID]; cached {
		t.Fatal("canceled preview unexpectedly cached an entry")
	}

	// 2. Unavailable local transcript (missing file) falls back cleanly to row detail via async feed.
	p.handle(ev{t: evRune, r: 'j'}) // row 2: s1 (missing.jsonl)
	p.buildPreview()
	resLocal := <-p.previewReady
	p.applyPreview(resLocal)
	if !resLocal.unavailable {
		t.Fatalf("expected missing transcript file to mark unavailable=true")
	}
	if got := view.StripANSI(strings.Join(p.preview, "\n")); !strings.Contains(got, "Session: s1 (local-one)") || !strings.Contains(got, "name: local-one") {
		t.Fatalf("missing local transcript did not fall back to row detail:\n%s", got)
	}

	// 3. Forged cross-host SessionKey inside a host-scoped query fails closed (never authorizes wrong host).
	p.hostFilter = "peer1"
	resp = service.AXQLResponse{
		Kind:        string(axql.StmtSelect),
		Entity:      axql.EntitySessions,
		Host:        "peer1",
		Columns:     []string{"id", "name"},
		Rows:        [][]any{{"p2", "forged-cross-host"}},
		Keys:        []string{"peer2/p2"},
		SessionKeys: []string{"peer2/p2"},
		Total:       1,
	}
	openInlineAXQL(p, "SELECT id, name FROM sessions")
	p.runAXQLQuery()
	subj := p.currentPreviewSubject()
	if subj.hasSession {
		t.Fatalf("forged cross-host SessionKey must not authorize Session preview: %+v", subj)
	}
	if got := view.StripANSI(strings.Join(p.preview, "\n")); strings.Contains(got, "FRESH_PEER2_TRANSCRIPT") || !strings.Contains(got, "forged-cross-host") {
		t.Fatalf("forged cross-host query leaked peer2 preview:\n%s", got)
	}
}

func TestAXQLPreviewFinding4NoStaleFlashFinding7No900msRewrapAnd40x12Usable(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))

	f1 := filepath.Join(dir, "s1.jsonl")
	writeClaudeTranscriptFixture(t, f1, [][2]string{
		{"user", "hello native"},
		{"assistant", "NATIVE_CACHED_TRANSCRIPT_WITNESS"},
	})

	now := time.Now().UTC()
	s1 := session.Session{
		Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: dir, Last: now},
		File:    f1,
	}

	var resp service.AXQLResponse
	p := newIsolatedMessagePicker(t, []session.Session{s1}, func(_ context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		return resp, nil
	})
	p.Config = config.Default()
	p.previewReady = make(chan previewResult, 4) // interactive async mode
	p.sc.cols, p.sc.rows = 100, 30

	// Prime native LRU cache for s1.
	nativeCached := previewLines(p.View, p.mx, nil, s1, "")
	p.cachePreview(nativeCached)
	p.usePreview(nativeCached)

	// Run non-Session locations query -> renders row detail.
	resp = service.AXQLResponse{
		Kind:    string(axql.StmtSelect),
		Entity:  axql.EntityLocations,
		Columns: []string{"path", "mux"},
		Rows:    [][]any{{"work / api", "tmux"}},
		Keys:    []string{"loc1"},
		Total:   1,
	}
	openInlineAXQL(p, "SELECT path, mux FROM locations")
	p.runAXQLQuery()
	if !strings.Contains(view.StripANSI(strings.Join(p.preview, "\n")), "work / api") {
		t.Fatalf("expected locations row detail, got %q", p.preview)
	}

	// Finding #7: 10 simulated 900ms reindex ticks at unchanged row/width must NOT re-wrap row detail.
	st := p.axqlPreviewState(false)
	if st == nil || st.detailRuns != 1 {
		t.Fatalf("expected 1 row detail render run, got %+v", st)
	}
	for range 10 {
		p.markPreviewDirty()
	}
	if st.detailRuns != 1 {
		t.Fatalf("900ms markPreviewDirty unconditionally re-wrapped row detail: runs=%d", st.detailRuns)
	}
	// Changing width DOES re-wrap cleanly.
	p.sc.cols = 60
	p.syncAXQLPreview()
	if st.detailRuns != 2 {
		t.Fatalf("width change did not re-wrap row detail: runs=%d", st.detailRuns)
	}

	// Same-row refresh with changed projected values (identical rowKey, rowIdx, len(Rows), width) MUST invalidate detail cache!
	resp = service.AXQLResponse{
		Kind:    string(axql.StmtSelect),
		Entity:  axql.EntityLocations,
		Columns: []string{"path", "mux"},
		Rows:    [][]any{{"work / api-renamed", "tern"}},
		Keys:    []string{"loc1"},
		Total:   1,
	}
	p.refreshActiveAXQLResult()
	if st.detailRuns != 3 {
		t.Fatalf("same-row refresh with changed projected values did not invalidate detail cache: runs=%d", st.detailRuns)
	}
	if got := view.StripANSI(strings.Join(p.preview, "\n")); !strings.Contains(got, "work / api-renamed") || !strings.Contains(got, "tern") {
		t.Fatalf("same-row refresh left stale projected values in preview:\n%s", got)
	}
	// Restore original locations detail before Esc flash checks.
	resp = service.AXQLResponse{
		Kind:    string(axql.StmtSelect),
		Entity:  axql.EntityLocations,
		Columns: []string{"path", "mux"},
		Rows:    [][]any{{"work / api", "tmux"}},
		Keys:    []string{"loc1"},
		Total:   1,
	}
	p.refreshActiveAXQLResult()

	// Finding #4: Dismissing AXQL results back to native Sessions MUST NOT flash stale AXQL preview for 60ms.
	p.handle(ev{t: evEsc})
	if got := view.StripANSI(strings.Join(p.preview, "\n")); strings.Contains(got, "work / api") || !strings.Contains(got, "NATIVE_CACHED_TRANSCRIPT_WITNESS") {
		t.Fatalf("stale AXQL preview flashed after Esc with cached native preview:\n%s", got)
	}

	// Repeat when native Session is NOT cached -> immediately shows loadingPreview, never stale AXQL lines.
	delete(p.previewCache, previewID{key: "s1"})
	openInlineAXQL(p, "SELECT path, mux FROM locations")
	p.runAXQLQuery()
	p.handle(ev{t: evEsc})
	if got := view.StripANSI(strings.Join(p.preview, "\n")); strings.Contains(got, "work / api") || !strings.Contains(got, "loading preview") {
		t.Fatalf("stale AXQL preview flashed after Esc without cached native preview:\n%s", got)
	}

	// 40x12 usability: with editor open (table >= 2 rows) and editor hidden via AXQL (results + preview + footer all fit 40x12).
	p.previewReady = nil // sync for deterministic rendering check
	p.sc.cols, p.sc.rows = 40, 12
	for _, tc := range []struct {
		name string
		sql  string
		resp service.AXQLResponse
	}{
		{
			name: "sessions_transcript_40x12",
			sql:  "SELECT id, name FROM sessions",
			resp: service.AXQLResponse{
				Kind:        string(axql.StmtSelect),
				Entity:      axql.EntitySessions,
				Columns:     []string{"id", "name"},
				Rows:        [][]any{{"s1", "alpha"}},
				Keys:        []string{"s1"},
				SessionKeys: []string{"s1"},
				Total:       1,
			},
		},
		{
			name: "locations_detail_40x12",
			sql:  "SELECT path, mux FROM locations",
			resp: service.AXQLResponse{
				Kind:    string(axql.StmtSelect),
				Entity:  axql.EntityLocations,
				Columns: []string{"path", "mux"},
				Rows:    [][]any{{"work / api", "tmux"}},
				Keys:    []string{"loc1"},
				Total:   1,
			},
		},
		{
			name: "update_preview_40x12",
			sql:  "UPDATE sessions SET status = 'archived' WHERE id = 's1'",
			resp: service.AXQLResponse{
				Kind:            string(axql.StmtUpdate),
				Entity:          axql.EntitySessions,
				Action:          "archive",
				Columns:         []string{"id", "status"},
				Rows:            [][]any{{"s1", "stopped"}},
				Keys:            []string{"s1"},
				Total:           1,
				RequiresConfirm: true,
				Confirm:         "tok-1",
				Preview:         "Will archive 1 stopped local session",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp = tc.resp
			openInlineAXQL(p, tc.sql)
			p.runAXQLQuery()
			// Editor open at 40x12: fits cleanly.
			frameEd := p.frameLines()
			if len(frameEd) > 12 {
				t.Fatalf("editor open 40x12 height %d > 12", len(frameEd))
			}
			for i, ln := range frameEd {
				if w := view.Width(ln); w > 40 {
					t.Fatalf("editor open 40x12 line %d width %d > 40", i, w)
				}
			}
			// Toggle editor hidden with AXQL: results + preview + footer all visible and fit 40x12.
			p.handle(ev{t: evRune, r: 'e'})
			g := p.geometry()
			if g.list.h < 2 || g.preview.h < 2 {
				t.Fatalf("40x12 with AXQL hidden lost table or preview: %+v", g)
			}
			framePrev := p.frameLines()
			if len(framePrev) > 12 {
				t.Fatalf("AXQL hidden 40x12 height %d > 12", len(framePrev))
			}
			for i, ln := range framePrev {
				if w := view.Width(ln); w > 40 {
					t.Fatalf("AXQL hidden 40x12 line %d width %d > 40", i, w)
				}
			}
		})
	}
}

func TestAXQLPreviewFinding1MutationReexecutionInvalidatesDifferentTokenAndValues(t *testing.T) {
	now := time.Now().UTC()
	s1 := session.Session{
		Details: session.Details{ID: "s1", Name: "alpha-sess", Harness: "codex", Dir: "/src/a", Last: now},
	}

	var resp service.AXQLResponse
	p := newIsolatedMessagePicker(t, []session.Session{s1}, func(_ context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		return resp, nil
	})
	p.sc.cols, p.sc.rows = 100, 30

	// 1. Preview UPDATE setting group='alpha'.
	resp = service.AXQLResponse{
		Kind:            string(axql.StmtUpdate),
		Entity:          axql.EntitySessions,
		Action:          "metadata",
		Columns:         []string{"id", "status", "action", "name", "group", "labels", "archived"},
		Rows:            [][]any{{"s1", "stopped", "update", "alpha-sess", "alpha", "", false}},
		Keys:            []string{"s1"},
		Total:           1,
		RequiresConfirm: true,
		Confirm:         "tok-alpha",
		Preview:         "Will update metadata on 1 local session (group='alpha')",
	}
	openInlineAXQL(p, "UPDATE sessions SET group = 'alpha' WHERE id = 's1'")
	p.runAXQLQuery()
	st := p.axqlPreviewState(false)
	if st == nil || st.detailRuns != 1 {
		t.Fatalf("expected 1 initial write preview render, got %+v", st)
	}
	if got := view.StripANSI(strings.Join(p.preview, "\n")); !strings.Contains(got, "alpha") {
		t.Fatalf("expected alpha write preview:\n%s", got)
	}

	// 2. Edit and re-run with group='beta' and new token tok-beta -> MUST invalidate and show beta!
	resp = service.AXQLResponse{
		Kind:            string(axql.StmtUpdate),
		Entity:          axql.EntitySessions,
		Action:          "metadata",
		Columns:         []string{"id", "status", "action", "name", "group", "labels", "archived"},
		Rows:            [][]any{{"s1", "stopped", "update", "alpha-sess", "beta", "", false}},
		Keys:            []string{"s1"},
		Total:           1,
		RequiresConfirm: true,
		Confirm:         "tok-beta",
		Preview:         "Will update metadata on 1 local session (group='beta')",
	}
	openInlineAXQL(p, "UPDATE sessions SET group = 'beta' WHERE id = 's1'")
	p.runAXQLQuery()
	if st.detailRuns != 2 {
		t.Fatalf("new write preview execution did not invalidate detail cache: runs=%d", st.detailRuns)
	}
	if got := view.StripANSI(strings.Join(p.preview, "\n")); !strings.Contains(got, "group: beta") || strings.Contains(got, "group: alpha") {
		t.Fatalf("write preview showed stale alpha instead of beta:\n%s", got)
	}

	// 3. Re-execute same text/values with a fresh confirmation token -> still invalidates render signature!
	resp.Confirm = "tok-beta-2"
	p.runAXQLQuery()
	if st.detailRuns != 3 {
		t.Fatalf("changed confirmation token did not invalidate detail cache: runs=%d", st.detailRuns)
	}
}

func TestAXQLPreviewFinding2VerifiedMessageRevisionChangeNeverFlashesStalePrivateContent(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))

	f1 := filepath.Join(dir, "s1.jsonl")
	writeClaudeTranscriptFixture(t, f1, [][2]string{
		{"user", "PRIVATE_MSG_OLD_CONTENT"},
	})
	now := time.Now().UTC()
	s1 := session.Session{
		Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: dir, Last: now},
		File:    f1,
	}

	var msgs []messageindex.Message
	if err := messageindex.Scan(context.Background(), config.Default(), []session.Session{s1}, messageindex.Options{}, func(m messageindex.Message) error {
		msgs = append(msgs, m)
		return nil
	}); err != nil || len(msgs) != 1 {
		t.Fatalf("scan setup failed: len=%d err=%v", len(msgs), err)
	}
	oldKey := service.AXQLMessageKey("s1", msgs[0])

	var resp service.AXQLResponse
	p := newIsolatedMessagePicker(t, []session.Session{s1}, func(_ context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		return resp, nil
	})
	p.Config = config.Default()
	p.done = make(chan struct{})
	defer close(p.done)
	p.previewReady = make(chan previewResult, 8) // async interactive mode
	p.sc.cols, p.sc.rows = 100, 30

	resp = service.AXQLResponse{
		Kind:        string(axql.StmtSelect),
		Entity:      axql.EntityMessages,
		Columns:     []string{"session_id", "role"},
		Rows:        [][]any{{"s1", "user"}, {"other", "assistant"}},
		Keys:        []string{oldKey, "non-canonical-row"},
		SessionKeys: []string{"s1", ""},
		Total:       2,
	}
	openInlineAXQL(p, "SELECT session_id, role FROM messages")
	p.runAXQLQuery()
	p.buildPreview()
	res1 := <-p.previewReady
	p.applyPreview(res1)
	if !strings.Contains(view.StripANSI(strings.Join(p.preview, "\n")), "PRIVATE_MSG_OLD_CONTENT") {
		t.Fatalf("initial verified message failed to render: %q", p.preview)
	}

	// Move away to row 1 (row detail).
	p.handle(ev{t: evRune, r: 'j'})

	// Replace transcript at the exact same file path and advance mtime.
	writeClaudeTranscriptFixture(t, f1, [][2]string{
		{"user", "REPLACED_TRANSCRIPT_OTHER"},
	})
	future := time.Now().Add(3 * time.Second)
	if err := os.Chtimes(f1, future, future); err != nil {
		t.Fatal(err)
	}

	// Return to row 0 in async mode: MUST NOT flash stale PRIVATE_MSG_OLD_CONTENT before revision check!
	p.handle(ev{t: evRune, r: 'k'})
	immediate := view.StripANSI(strings.Join(p.preview, "\n"))
	if strings.Contains(immediate, "PRIVATE_MSG_OLD_CONTENT") {
		t.Fatalf("stale private message flashed before revision verification:\n%s", immediate)
	}
	if !strings.Contains(immediate, "loading message") {
		t.Fatalf("expected loading state while re-verifying changed transcript, got:\n%s", immediate)
	}

	// Complete fresh async scan -> oldKey no longer exists, falls back safely to row detail.
	p.buildPreview()
	res2 := <-p.previewReady
	p.applyPreview(res2)
	after := view.StripANSI(strings.Join(p.preview, "\n"))
	if !res2.unavailable || strings.Contains(after, "PRIVATE_MSG_OLD_CONTENT") || strings.Contains(after, "REPLACED_TRANSCRIPT_OTHER") || !strings.Contains(after, "Message: "+oldKey) {
		t.Fatalf("expected safe row detail fallback after transcript replacement (unavailable=%v):\n%s", res2.unavailable, after)
	}

	// Also verify applyPreview rejects an in-flight verified message result whose rev is older than current file mtime.
	staleRes := res1
	staleRes.rev.mtime = future.Add(-10 * time.Second)
	p.applyPreview(staleRes)
	if strings.Contains(view.StripANSI(strings.Join(p.preview, "\n")), "PRIVATE_MSG_OLD_CONTENT") {
		t.Fatalf("applyPreview displayed verified message with stale revision")
	}
}

func TestAXQLPreviewFinding3ABACanceledFetchRearmsAndCachedTransitionCancels(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))

	f1 := filepath.Join(dir, "s1.jsonl")
	writeClaudeTranscriptFixture(t, f1, [][2]string{
		{"user", "MSG_A_VERIFIED_BODY"},
		{"assistant", "MSG_B_CACHED_BODY"},
	})
	now := time.Now().UTC()
	s1 := session.Session{
		Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: dir, Last: now},
		File:    f1,
	}

	var msgs []messageindex.Message
	if err := messageindex.Scan(context.Background(), config.Default(), []session.Session{s1}, messageindex.Options{}, func(m messageindex.Message) error {
		msgs = append(msgs, m)
		return nil
	}); err != nil || len(msgs) != 2 {
		t.Fatalf("scan setup failed: len=%d err=%v", len(msgs), err)
	}
	keyA := service.AXQLMessageKey("s1", msgs[0])
	keyB := service.AXQLMessageKey("s1", msgs[1])

	p := newIsolatedMessagePicker(t, []session.Session{s1}, func(_ context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		return service.AXQLResponse{
			Kind:        string(axql.StmtSelect),
			Entity:      axql.EntityMessages,
			Columns:     []string{"session_id", "role"},
			Rows:        [][]any{{"s1", "user"}, {"s1", "assistant"}},
			Keys:        []string{keyA, keyB},
			SessionKeys: []string{"s1", "s1"},
			Total:       2,
		}, nil
	})
	p.Config = config.Default()
	p.done = make(chan struct{})
	defer close(p.done)
	p.previewReady = make(chan previewResult, 8)
	p.sc.cols, p.sc.rows = 100, 30

	// Pre-populate row B in previewCache so B is a cache hit.
	idA := previewID{key: "s1", query: axqlMessagePreviewPref + keyA}
	idB := previewID{key: "s1", query: axqlMessagePreviewPref + keyB}
	msgB := msgs[1]
	rev := previewRevisionFor(s1)
	rev.identity = previewSource(p.View, s1)
	p.cachePreview(previewResult{previewID: idB, rev: rev, msg: &msgB})

	// 1. Cached-row transition (A -> cached B) cancels A's outstanding scan context!
	openInlineAXQL(p, "SELECT session_id, role FROM messages")
	p.runAXQLQuery()
	var canceledA atomic.Bool
	st := p.axqlPreviewState(true)
	st.cancel = func() { canceledA.Store(true) }
	st.loadingID = idA
	if p.fetching == nil {
		p.fetching = map[previewID]bool{}
	}
	p.fetching[idA] = true // simulate A's slow unwinding canceled goroutine still occupying slot

	p.handle(ev{t: evRune, r: 'j'}) // move A -> cached B
	if !canceledA.Load() {
		t.Fatal("transition from A to cached B did not cancel A's in-flight scan")
	}
	if !strings.Contains(view.StripANSI(strings.Join(p.preview, "\n")), "MSG_B_CACHED_BODY") {
		t.Fatalf("cached row B did not display: %q", p.preview)
	}

	// 2. Move back B -> A while A's canceled fetch is still in p.fetching[idA], fire debounce, then deliver canceled A1.
	p.handle(ev{t: evRune, r: 'k'}) // B -> A
	p.buildPreview()                // debounce fires while p.fetching[idA] is still true (suppressed)
	p.applyPreview(previewResult{previewID: idA, canceled: true})
	if !p.fetching[idA] {
		t.Fatal("canceled A1 did not rearm/kick replacement fetch for currently selected A")
	}

	// Replacement fetch A2 completes and delivers verified MSG_A_VERIFIED_BODY.
	select {
	case resA2 := <-p.previewReady:
		p.applyPreview(resA2)
	case <-time.After(2 * time.Second):
		t.Fatal("replacement fetch A2 never delivered after A->B->A cancellation")
	}
	if got := view.StripANSI(strings.Join(p.preview, "\n")); !strings.Contains(got, "MSG_A_VERIFIED_BODY") {
		t.Fatalf("replacement fetch A2 did not display verified message A:\n%s", got)
	}
}

func TestAXQLPreviewFinding4UnreachablePeerDiagnosticFallsBackAndRetries(t *testing.T) {
	now := time.Now().UTC()
	s1 := session.Session{
		Details: session.Details{ID: "s1", Name: "local-one", Harness: "claude", Dir: "/src/l", Last: now},
	}
	sPeer := session.Session{
		Details: session.Details{ID: "p1", Name: "peer-one", Harness: "codex", Dir: "/srv/p1", Last: now},
		Host:    "peer1",
	}

	var calls atomic.Int32
	var peerReachable atomic.Bool
	p := newIsolatedMessagePicker(t, []session.Session{s1, sPeer}, func(_ context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		return service.AXQLResponse{
			Kind:        string(axql.StmtSelect),
			Entity:      axql.EntitySessions,
			Columns:     []string{"id", "name"},
			Rows:        [][]any{{"p1", "peer-one"}, {"s1", "local-one"}},
			Keys:        []string{"peer1/p1", "s1"},
			SessionKeys: []string{"peer1/p1", "s1"},
			Total:       2,
		}, nil
	})
	p.Config = config.Default()
	p.Config.Hosts = []config.Host{{Name: "peer1", Transport: "ssh peer1.example"}}
	p.RemotePreview = func(s session.Session) []string {
		calls.Add(1)
		if !peerReachable.Load() {
			return UnavailablePreview("", "  preview unavailable from "+s.Host+" (see ax log)")
		}
		return []string{"PEER1_RECOVERED_TRANSCRIPT"}
	}
	p.sc.cols, p.sc.rows = 100, 30

	// 1. Unreachable peer returns diagnostic lines tagged via UnavailablePreview:
	// AXQL must fall back to row detail and NOT cache the failure in previewCache.
	openInlineAXQL(p, "SELECT id, name FROM sessions")
	p.runAXQLQuery()
	gotFallback := view.StripANSI(strings.Join(p.preview, "\n"))
	if strings.Contains(gotFallback, "preview unavailable from") || strings.Contains(gotFallback, unavailablePreviewMarker) || !strings.Contains(gotFallback, "name: peer-one") {
		t.Fatalf("unreachable peer did not fall back cleanly to row detail:\n%s", gotFallback)
	}
	if _, cached := p.previewCache[previewID{key: "peer1/p1"}]; cached {
		t.Fatal("transient unreachable peer diagnostic was cached in previewCache")
	}

	// 900ms reindex tick while staying on the same failed peer row does not spam RemotePreview.
	p.markPreviewDirty()
	if calls.Load() != 1 {
		t.Fatalf("expected 1 RemotePreview attempt while staying on failed peer row, got %d", calls.Load())
	}

	// 2. Peer recovers; moving away and back retries and displays actual remote transcript!
	peerReachable.Store(true)
	p.handle(ev{t: evRune, r: 'j'}) // move to s1
	p.handle(ev{t: evRune, r: 'k'}) // move back to peer1/p1
	if calls.Load() != 2 {
		t.Fatalf("expected retry after moving away and back to recovered peer, got %d calls", calls.Load())
	}
	if got := strings.Join(p.preview, "\n"); !strings.Contains(got, "PEER1_RECOVERED_TRANSCRIPT") {
		t.Fatalf("recovered peer transcript not displayed:\n%s", got)
	}

	// 3. Native picker mode strips the marker cleanly and still shows the human diagnostic without caching it.
	peerReachable.Store(false)
	p.dismissAXQLResults()
	delete(p.previewCache, previewID{key: "peer1/p1"})
	p.cursor = 1 // sPeer in native picker
	p.buildPreview()
	nativeOut := strings.Join(p.preview, "\n")
	if strings.Contains(nativeOut, unavailablePreviewMarker) || !strings.Contains(nativeOut, "preview unavailable from peer1 (see ax log)") {
		t.Fatalf("native picker diagnostic mismatch: %q", nativeOut)
	}
	if _, cached := p.previewCache[previewID{key: "peer1/p1"}]; cached {
		t.Fatal("native picker cached transient unreachable peer diagnostic")
	}
}
