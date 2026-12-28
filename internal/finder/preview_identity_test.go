package finder

import (
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestPreviewDropsCachedAndDelayedPeerAfterSwitch(t *testing.T) {
	s := session.Session{Details: session.Details{ID: "shared"}, Host: "box"}
	p := newTestPicker([]session.Session{s}, nil)
	p.Config.Hosts = []config.Host{{Name: "box", Transport: "ssh original"}}
	p.RemotePreview = func(session.Session) []string { return []string{"old endpoint"} }
	p.buildPreview()
	old := p.previewCache[p.shownPreview]
	if strings.Join(p.preview, "") != "old endpoint" {
		t.Fatal("initial peer preview missing")
	}
	p.Config.Hosts = []config.Host{{Name: "box", Transport: "ssh replacement"}}
	p.RemotePreview = func(session.Session) []string { return []string{"new endpoint"} }
	p.recompute()
	if strings.Contains(strings.Join(p.preview, ""), "old endpoint") {
		t.Fatal("previous endpoint remained visible during refresh")
	}
	p.buildPreview()
	p.applyPreview(old)
	p.buildPreview()
	if strings.Join(p.preview, "") != "new endpoint" {
		t.Fatalf("delayed preview replaced current endpoint: %q", p.preview)
	}
}

func TestContentSearchDropsPeerHitsOnEndpointSwitch(t *testing.T) {
	s := session.Session{Details: session.Details{ID: "shared"}, Host: "box"}
	p := newTestPicker([]session.Session{s}, nil)
	p.mode, p.query = mContent, "needle"
	p.Config.Hosts = []config.Host{{Name: "box", Transport: "ssh original"}}
	p.RemoteSearch = func(string) map[string]bool { return map[string]bool{"box/shared": true} }
	p.searchReady = make(chan searchResult, 1)
	p.kickSearch(remoteSearch)
	p.applySearchResult(receiveContent(t, p.searchReady))
	if len(p.matches) != 1 {
		t.Fatal("missing initial peer hit")
	}
	p.kickSearch(remoteSearch)
	old := receiveContent(t, p.searchReady)
	p.Config.Hosts = []config.Host{{Name: "box", Transport: "ssh replacement"}}
	p.RemoteSearch = func(string) map[string]bool { return nil }
	p.recompute()
	if len(p.matches) != 0 {
		t.Fatal("previous peer's matches were selectable on its replacement")
	}
	p.applySearchResult(old)
	if len(p.matches) != 0 {
		t.Fatal("delayed peer search crossed endpoints")
	}
	p.applySearchResult(receiveContent(t, p.searchReady))
	if len(p.matches) != 0 || p.searches[remoteSearch].query != "needle" {
		t.Fatal("replacement peer search did not settle")
	}
}

func BenchmarkPreviewCachedSelection(b *testing.B) {
	p := benchmarkPicker(b, 2000, "stacked")
	p.buildPreview()
	b.ReportAllocs()
	for b.Loop() {
		p.buildPreview()
	}
}
