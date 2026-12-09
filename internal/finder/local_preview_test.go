package finder

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

func localPreviewPicker(t *testing.T, s session.Session) *picker {
	t.Helper()
	p := newTestPicker([]session.Session{s}, map[string]view.RowMeta{})
	p.Config = config.Config{Columns: []string{"status", "name", "title"}, Harnesses: []config.Harness{{Name: s.Harness, Format: "opencode"}}}
	p.previewCache = map[previewID]previewResult{}
	p.fetching = map[previewID]bool{}
	p.previewReady = make(chan previewResult, 4)
	return p
}

func TestReindexHoldsUnchangedLocalPreview(t *testing.T) {
	path := filepath.Join(t.TempDir(), "preview.txt")
	if err := os.WriteFile(path, []byte("cached body"), 0o600); err != nil {
		t.Fatal(err)
	}
	last := time.Unix(100, 0)
	s := session.Session{Details: session.Details{ID: "l1", Harness: "open", Last: last}, File: path}
	p := localPreviewPicker(t, s)

	key := previewID{key: session.Key(s)}
	p.previewCache[key] = previewResult{previewID: key, lines: []string{"cached body"}, rev: previewRevisionFor(s)}

	p.applyReindex(HostUpdate{Sessions: []session.Session{s}, Config: p.Config})

	if p.fetching[key] {
		t.Fatalf("unchanged local session must not kick a background preview render")
	}
	if got := strings.Join(p.previewCache[key].lines, "\n"); got != "cached body" {
		t.Fatalf("unchanged local preview cache = %q, want cached body", got)
	}
}

func TestReindexChangedLocalPreviewRendersAsync(t *testing.T) {
	path := filepath.Join(t.TempDir(), "preview.txt")
	if err := os.WriteFile(path, []byte("old body"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := session.Session{Details: session.Details{ID: "l1", Harness: "open", Last: time.Unix(100, 0)}, File: path}
	p := localPreviewPicker(t, old)

	key := previewID{key: session.Key(old)}
	p.previewCache[key] = previewResult{previewID: key, lines: []string{"old body"}, rev: previewRevisionFor(old)}

	if err := os.WriteFile(path, []byte("fresh body"), 0o600); err != nil {
		t.Fatal(err)
	}
	fresh := old
	fresh.Last = time.Unix(200, 0)
	p.applyReindex(HostUpdate{Sessions: []session.Session{fresh}, Config: p.Config})

	if got := strings.Join(p.previewCache[key].lines, "\n"); got != "old body" {
		t.Fatalf("changed local preview should keep cached body until async render lands, got %q", got)
	}
	if !p.fetching[key] {
		t.Fatalf("changed local session should kick a background preview render")
	}

	select {
	case pr := <-p.previewReady:
		if !pr.rev.mtimeOK {
			t.Fatalf("local preview result should carry its source revision")
		}
		if got := strings.Join(pr.lines, "\n"); got != "fresh body" {
			t.Fatalf("async local preview = %q, want fresh body", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("background local preview render never delivered on previewReady")
	}
}
