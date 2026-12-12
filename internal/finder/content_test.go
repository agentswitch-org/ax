package finder

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

type blockedSearch struct {
	started chan string
	release chan struct{}
}

func (s blockedSearch) Matches(query string, files []string, _ int) map[string][]int {
	s.started <- query
	<-s.release
	return map[string][]int{files[0]: {1}}
}

func receiveContent[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case result := <-ch:
		return result
	case <-time.After(3 * time.Second):
		t.Fatal("background content operation did not complete")
		var zero T
		return zero
	}
}

func TestSlowContentSearchKeepsTypingLiveAndDropsStaleResults(t *testing.T) {
	p := newTestPicker([]session.Session{{Details: session.Details{ID: "a"}, File: "transcript"}}, nil)
	p.mode, p.query = mContent, "old"
	p.done = make(chan struct{})
	defer close(p.done)
	p.searchReady = make(chan searchResult, 1)
	p.searches[localSearch].timer = time.NewTimer(time.Hour)
	defer p.searches[localSearch].timer.Stop()
	s := blockedSearch{started: make(chan string, 2), release: make(chan struct{}, 2)}
	p.searcher = s
	p.kickSearch(localSearch)
	if q := receiveContent(t, s.started); q != "old" {
		t.Fatalf("first query = %q", q)
	}

	p.handle(ev{t: evRune, r: 'x'})
	if p.query != "oldx" || len(p.matches) != 0 {
		t.Fatalf("typing left stale matches: query=%q matches=%v", p.query, p.matches)
	}
	p.kickSearch(localSearch)
	select {
	case q := <-s.started:
		t.Fatalf("started overlapping search %q", q)
	default:
	}
	s.release <- struct{}{}
	p.applySearchResult(receiveContent(t, p.searchReady))
	if len(p.matches) != 0 {
		t.Fatal("stale search result became selectable")
	}
	if q := receiveContent(t, s.started); q != "oldx" {
		t.Fatalf("pending search did not use latest query: %q", q)
	}

	if p.handle(ev{t: evEnter}) {
		t.Fatal("Enter resumed before content search finished")
	}
	s.release <- struct{}{}
	p.applySearchResult(receiveContent(t, p.searchReady))
	if p.searches[localSearch].query != "oldx" || len(p.matches) != 1 || p.searches[localSearch].inFlight {
		t.Fatalf("latest results not applied: query=%q matches=%v inFlight=%v", p.searches[localSearch].query, p.matches, p.searches[localSearch].inFlight)
	}
}

func TestSlowRemoteSearchQueuesLatestQueryWithoutOverlap(t *testing.T) {
	p := newTestPicker([]session.Session{{Details: session.Details{ID: "a"}, Host: "remote"}}, nil)
	p.mode, p.query = mContent, "old"
	p.recompute()
	p.done = make(chan struct{})
	defer close(p.done)
	p.searchReady = make(chan searchResult, 4)
	started, replies := make(chan string, 4), make(chan map[string]bool, 4)
	defer close(replies)
	p.RemoteSearch = func(query string) map[string]bool {
		started <- query
		return <-replies
	}
	p.kickSearch(remoteSearch)
	if q := receiveContent(t, started); q != "old" {
		t.Fatalf("first query = %q", q)
	}
	p.query = "new"
	p.kickSearch(remoteSearch)
	p.query = "latest"
	p.kickSearch(remoteSearch)
	select {
	case q := <-started:
		t.Fatalf("started overlapping remote search %q", q)
	case <-time.After(50 * time.Millisecond):
	}
	replies <- map[string]bool{"remote/a": true}
	p.applySearchResult(receiveContent(t, p.searchReady))
	if len(p.matches) != 0 {
		t.Fatal("stale remote search became selectable")
	}
	if q := receiveContent(t, started); q != "latest" {
		t.Fatalf("queued query = %q, want latest", q)
	}
	replies <- map[string]bool{"remote/a": true}
	p.applySearchResult(receiveContent(t, p.searchReady))
	if len(p.matches) != 1 {
		t.Fatal("latest remote search was not applied")
	}
}

func TestContentSearchSourcesFinishIndependently(t *testing.T) {
	p := newTestPicker([]session.Session{
		{Details: session.Details{ID: "local"}, File: "transcript"},
		{Details: session.Details{ID: "remote"}, Host: "host"},
	}, nil)
	p.mode, p.query = mContent, "needle"
	p.recompute()
	p.done = make(chan struct{})
	defer close(p.done)
	p.searchReady = make(chan searchResult, 2)
	local := blockedSearch{started: make(chan string, 1), release: make(chan struct{}, 1)}
	defer close(local.release)
	p.searcher = local
	p.RemoteSearch = func(string) map[string]bool { return map[string]bool{"host/remote": true} }
	p.kickSearch(localSearch)
	receiveContent(t, local.started)
	p.kickSearch(remoteSearch)
	p.applySearchResult(receiveContent(t, p.searchReady))
	if len(p.matches) != 1 || p.Sessions[p.matches[0]].Host != "host" || !p.searches[localSearch].inFlight {
		t.Fatal("remote results waited for the local search")
	}
	local.release <- struct{}{}
	p.applySearchResult(receiveContent(t, p.searchReady))
	if len(p.matches) != 2 || p.searches[localSearch].inFlight || p.searches[remoteSearch].inFlight {
		t.Fatal("local results replaced remote results or left a worker running")
	}
}

func TestResetViewDiscardsPendingRemoteSearch(t *testing.T) {
	p := newTestPicker([]session.Session{{Details: session.Details{ID: "a"}, Host: "host"}}, nil)
	p.mode, p.query = mContent, "old"
	p.done = make(chan struct{})
	defer close(p.done)
	p.searchReady = make(chan searchResult, 2)
	started, release := make(chan string, 2), make(chan struct{}, 2)
	defer close(release)
	p.RemoteSearch = func(query string) map[string]bool {
		started <- query
		<-release
		return map[string]bool{"host/a": true}
	}
	p.kickSearch(remoteSearch)
	receiveContent(t, started)
	p.query = "queued"
	p.kickSearch(remoteSearch)
	p.resetView()
	release <- struct{}{}
	p.applySearchResult(receiveContent(t, p.searchReady))
	if p.searches[remoteSearch].inFlight || p.searches[remoteSearch].query != "" || len(p.matches) != 1 {
		t.Fatal("stale result changed the reset view or retried a discarded query")
	}
	select {
	case q := <-started:
		t.Fatalf("reset started discarded query %q", q)
	default:
	}
}

func TestSelectionChangeDropsPreviousPreview(t *testing.T) {
	one := session.Session{Details: session.Details{ID: "one"}}
	two := session.Session{Details: session.Details{ID: "two"}}
	p := newTestPicker([]session.Session{one, two}, nil)
	p.preview = []string{"session one body"}
	p.previewKey = session.Key(one)
	p.previewReady = make(chan previewResult, 1)
	p.move(1)
	body := strings.Join(p.preview, "\n")
	if strings.Contains(body, "session one body") || !strings.Contains(body, "loading preview") || !p.previewDirty {
		t.Fatalf("preview = %q dirty=%v", body, p.previewDirty)
	}
	select {
	case <-p.previewReady:
		t.Fatal("selection change started preview IO")
	default:
	}
	p.previewCache = map[previewID]previewResult{
		{key: session.Key(one)}: {previewID: previewID{key: session.Key(one)}, lines: []string{"cached one"}},
	}
	p.move(-1)
	if strings.Join(p.preview, "\n") != "cached one" {
		t.Fatalf("cached preview = %v", p.preview)
	}
	select {
	case <-p.previewReady:
		t.Fatal("cached selection started preview IO")
	default:
	}
	p.preview = []string{"old body"}
	p.markPreviewDirty()
	if !strings.Contains(strings.Join(p.preview, "\n"), "old body") {
		t.Fatal("same session refresh cleared the body")
	}
}

func TestEscLeavesContentSearchWithoutStaleHits(t *testing.T) {
	s := session.Session{Details: session.Details{ID: "one"}, File: "transcript"}
	p := newTestPicker([]session.Session{s}, nil)
	key := session.Key(s)
	p.mode = mContent
	p.query = "needle"
	old := searchResult{generation: p.searches[localSearch].generation, source: localSearch, query: "needle", hits: map[string]bool{key: true}}
	p.searches[localSearch].query = "needle"
	p.searches[localSearch].hits = map[string]bool{key: true}
	p.handle(ev{t: evEnter})
	if p.committed != mContent || p.searches[localSearch].query != "needle" || !p.searches[localSearch].hits[key] {
		t.Fatal("commit dropped the current search")
	}
	p.handle(ev{t: evEsc})
	if p.mode != mNormal || p.searches[localSearch].query != "" || len(p.searches[localSearch].hits) != 0 {
		t.Fatalf("esc kept hits query=%q hits=%v mode=%d", p.searches[localSearch].query, p.searches[localSearch].hits, p.mode)
	}
	p.enter(mContent)
	p.query = "needle"
	p.recompute()
	p.applySearchResult(old)
	if len(p.matches) != 0 {
		t.Fatal("previous search populated a new query")
	}
}

func TestContentPreviewLoadsOffInputLoop(t *testing.T) {
	f := filepath.Join(t.TempDir(), "session.txt")
	if err := os.WriteFile(f, []byte("first\nneedle in a transcript\nlast"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := session.Session{Details: session.Details{ID: "a"}, File: f}
	p := newTestPicker([]session.Session{s}, nil)
	p.mode, p.query = mContent, "needle"
	p.previewReady = make(chan previewResult, 1)
	p.done = make(chan struct{})
	defer close(p.done)
	p.buildPreview()
	if !p.contentInFlight || !strings.Contains(strings.Join(p.preview, ""), "loading") {
		t.Fatal("preview must show a placeholder while its background job runs")
	}
	result := receiveContent(t, p.previewReady)
	p.applyPreview(result)
	p.buildPreview()
	if len(p.matchLines) != 1 || p.matchLines[0] != 1 || len(p.preview) != 3 {
		t.Fatalf("preview lost content or line numbers: %v %v", p.preview, p.matchLines)
	}

	p.query = "last"
	p.buildPreview()
	if !p.contentInFlight || !strings.Contains(strings.Join(p.preview, ""), "loading") {
		t.Fatal("new query reused a stale preview")
	}
	receiveContent(t, p.previewReady)
}

func TestContentPreviewKeepsMatchVisibleAcrossFrames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.txt")
	lines := make([]string, 100)
	for i := range lines {
		lines[i] = "ordinary transcript line"
	}
	lines[5], lines[75] = "needle near start", "needle near end"
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0600); err != nil {
		t.Fatal(err)
	}
	s := session.Session{Details: session.Details{ID: "fixture"}, File: path}
	p := newTestPicker([]session.Session{s}, nil)
	p.sc = &screen{cols: 120, rows: 30}
	p.mode, p.query = mContent, "needle"
	p.previewReady = make(chan previewResult, 1)
	p.buildPreview()
	result := receiveContent(t, p.previewReady)
	p.applyPreview(result)
	p.buildPreview()
	if frame := view.StripANSI(strings.Join(p.frameLines(), "\n")); !strings.Contains(frame, "needle near start") {
		t.Fatalf("first match scrolled out of the rendered preview: top=%d", p.previewTop)
	}
	p.stepMatch(1)
	if frame := view.StripANSI(strings.Join(p.frameLines(), "\n")); !strings.Contains(frame, "needle near end") {
		t.Fatalf("next match scrolled out of the rendered preview: top=%d", p.previewTop)
	}
	top := p.previewTop
	p.buildPreview()
	p.frameLines()
	if p.previewTop != top {
		t.Fatalf("refresh reset the selected match: top=%d, want %d", p.previewTop, top)
	}
}

func TestContentPreviewRefreshesChangedFileWithoutNewSessionTimestamp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.txt")
	if err := os.WriteFile(path, []byte("needle old body"), 0600); err != nil {
		t.Fatal(err)
	}
	s := session.Session{Details: session.Details{ID: "fixture", Last: time.Unix(100, 0)}, File: path}
	p := newTestPicker([]session.Session{s}, nil)
	p.mode, p.query = mContent, "needle"
	p.previewReady = make(chan previewResult, 1)
	p.buildPreview()
	p.applyPreview(receiveContent(t, p.previewReady))
	if err := os.WriteFile(path, []byte("new first line\nneedle new body"), 0600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Minute)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
	p.buildPreview()
	if !p.contentInFlight || !strings.Contains(strings.Join(p.preview, "\n"), "old body") {
		t.Fatal("refresh must keep the previous body visible while loading its replacement")
	}
	p.applyPreview(receiveContent(t, p.previewReady))
	if len(p.matchLines) != 1 || p.matchLines[0] != 1 || !strings.Contains(strings.Join(p.preview, "\n"), "new body") {
		t.Fatalf("changed transcript was not refreshed: lines=%v matches=%v", p.preview, p.matchLines)
	}
}

func TestSlowContentPreviewDoesNotReplaceNewQuery(t *testing.T) {
	s := session.Session{Details: session.Details{ID: "fixture"}, Host: "remote"}
	p := newTestPicker([]session.Session{s}, nil)
	p.mode, p.query = mContent, "old"
	p.previewReady = make(chan previewResult, 1)
	started := make(chan struct{}, 2)
	replies := make(chan []string, 2)
	defer close(replies)
	p.RemotePreview = func(session.Session) []string {
		started <- struct{}{}
		return <-replies
	}
	p.buildPreview()
	receiveContent(t, started)
	p.query = "new"
	p.buildPreview()
	select {
	case <-started:
		t.Fatal("content preview started overlapping work")
	default:
	}
	replies <- []string{"old content"}
	p.applyPreview(receiveContent(t, p.previewReady))
	if !p.previewDirty || strings.Contains(strings.Join(p.preview, "\n"), "old content") {
		t.Fatal("stale preview replaced the current query")
	}
	p.buildPreview()
	receiveContent(t, started)
	replies <- []string{"new content"}
	p.applyPreview(receiveContent(t, p.previewReady))
	if p.contentInFlight || len(p.matchLines) != 1 || !strings.Contains(view.StripANSI(strings.Join(p.preview, "\n")), "new content") {
		t.Fatalf("latest preview not applied: %v", p.preview)
	}
}

func TestMissingContentPreviewShowsReadErrorAndRetries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.txt")
	p := newTestPicker([]session.Session{{Details: session.Details{ID: "fixture"}, File: path}}, nil)
	p.mode, p.query = mContent, "needle"
	p.previewReady = make(chan previewResult, 1)
	p.buildPreview()
	p.applyPreview(receiveContent(t, p.previewReady))
	if !strings.Contains(strings.Join(p.preview, "\n"), "Cannot read transcript") || len(p.matchLines) != 0 {
		t.Fatalf("read failure appeared as a successful preview: %v", p.preview)
	}
	if err := os.WriteFile(path, []byte("needle recovered"), 0600); err != nil {
		t.Fatal(err)
	}
	p.buildPreview()
	p.applyPreview(receiveContent(t, p.previewReady))
	if len(p.matchLines) != 1 || !strings.Contains(strings.Join(p.preview, "\n"), "recovered") {
		t.Fatalf("preview did not recover: %v", p.preview)
	}
}
