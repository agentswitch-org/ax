package finder

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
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

type screenPreviewMux struct {
	fakeMux
	inventory   mux.Inventory
	reads       []string
	screen      string
	err         error
	inventories int
}

func (*screenPreviewMux) Active() bool { return true }
func (m *screenPreviewMux) Inventory() (mux.Inventory, error) {
	m.inventories++
	return m.inventory, nil
}
func (m *screenPreviewMux) ReadScreen(target string) (string, error) {
	m.reads = append(m.reads, target)
	return m.screen, m.err
}

func TestLiveSessionPreviewRefreshesAtItsMuxTarget(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	target := mux.Pane{ID: "t7", Agent: "codex", Locator: "t7", PID: 10, Location: mux.Location{Instance: "fixture", SessionID: "space", WindowID: "tab"}}
	mx := &screenPreviewMux{inventory: mux.Inventory{Scope: "herdr-app:fixture", Panes: []mux.Pane{target}}}
	rows, _, inv, err := adopt.Discover(mx, nil, nil)
	if err != nil || len(rows) != 1 {
		t.Fatalf("discover: %v %v", rows, err)
	}
	s := rows[0]
	discoveryReads := len(mx.reads) // live status sampling is independent of preview refreshes
	p := localPreviewPicker(t, s)
	p.mx = mx
	receive := func(want string) {
		t.Helper()
		select {
		case result := <-p.previewReady:
			p.applyPreview(result)
			if got := strings.Join(p.preview, "\n"); got != want {
				t.Fatalf("preview %q, want %q", got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("preview did not load")
		}
	}
	mx.screen = "  first\n\x1b[32msecond\x1b[0m\a\n    \n"
	p.buildPreview()
	receive("  first\nsecond")
	calls := mx.inventories
	refresh := func() { p.applyReindex(HostUpdate{Sessions: rows, Config: p.Config, Inventory: inv}) }
	mx.screen = "more output"
	refresh()
	receive("more output")
	if mx.inventories != calls {
		t.Fatal("preview re-read the inventory during refresh")
	}
	mx.screen = "   \n"
	refresh()
	receive("No terminal output")
	mx.err = errors.New("fixture read failed")
	refresh()
	receive("Cannot read Session preview: fixture read failed")
	if len(mx.reads) != discoveryReads+4 {
		t.Fatalf("screen reads: %v", mx.reads)
	}
	for _, id := range mx.reads {
		if id != target.ID {
			t.Fatalf("read wrong target %q", id)
		}
	}
	mx.inventory.Panes[0].PID++
	result := previewLines(p.View, mx, nil, s, "")
	if !strings.Contains(strings.Join(result.lines, "\n"), "no longer running") || len(mx.reads) != discoveryReads+4 {
		t.Fatalf("read a replacement Session: %+v", result.lines)
	}
}
