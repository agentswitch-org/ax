package finder

import (
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestReindexHoldsCachedRemotePreview(t *testing.T) {
	remote := session.Session{Details: session.Details{ID: "r1", Title: "remote", Last: time.Unix(100, 0)}, Host: "box01"}
	p := newTestPicker([]session.Session{remote}, map[string]view.RowMeta{})
	p.previewCache = map[previewID]previewResult{}
	p.fetching = map[previewID]bool{}
	p.RemotePreview = func(s session.Session) []string { return []string{"fresh remote body"} }

	key := previewID{key: session.Key(remote)}
	cached := []string{"cached remote line"}
	p.previewCache[key] = previewResult{previewID: key, lines: cached, rev: previewRevisionFor(remote)}

	p.applyReindex(HostUpdate{Sessions: []session.Session{remote}, Config: p.Config})

	if _, ok := p.previewCache[key]; !ok {
		t.Fatalf("remote preview cache must survive a refresh, but it was cleared")
	}
	if p.fetching[key] {
		t.Fatalf("an unchanged remote session must not trigger a background re-fetch")
	}

	p.buildPreview()
	joined := strings.Join(p.preview, "\n")
	if strings.Contains(joined, "loading preview") {
		t.Fatalf("cached remote preview flashed the loading placeholder: %q", joined)
	}
	if len(p.preview) != 1 || p.preview[0] != "cached remote line" {
		t.Fatalf("cached remote lines should still be shown, got %v", p.preview)
	}
}

func TestReindexAdvancedRemoteKicksBackgroundFetch(t *testing.T) {
	old := session.Session{Details: session.Details{ID: "r1", Title: "remote", Last: time.Unix(100, 0)}, Host: "box01"}
	p := newTestPicker([]session.Session{old}, map[string]view.RowMeta{})
	p.previewCache = map[previewID]previewResult{}
	p.fetching = map[previewID]bool{}
	p.previewReady = make(chan previewResult, 4)
	p.RemotePreview = func(s session.Session) []string { return []string{"fresh remote body"} }

	key := previewID{key: session.Key(old)}
	p.previewCache[key] = previewResult{previewID: key, lines: []string{"cached remote line"}, rev: previewRevisionFor(old)}

	advanced := old
	advanced.Last = time.Unix(200, 0)
	p.applyReindex(HostUpdate{Sessions: []session.Session{advanced}, Config: p.Config})

	if _, ok := p.previewCache[key]; !ok {
		t.Fatalf("advanced remote refresh must keep the cache until the fetch lands")
	}
	if !p.fetching[key] {
		t.Fatalf("an advanced remote session should kick a background re-fetch")
	}

	select {
	case pr := <-p.previewReady:
		p.applyPreview(pr)
		if len(pr.lines) != 1 || pr.lines[0] != "fresh remote body" {
			t.Fatalf("background fetch should deliver the fresh body, got %v", pr.lines)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("background re-fetch never delivered on previewReady")
	}
}
