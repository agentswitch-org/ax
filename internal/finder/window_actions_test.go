package finder

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

type fakeMux struct{ open map[string]bool }

func (f *fakeMux) Active() bool                            { return false }
func (f *fakeMux) HasWindows() bool                        { return true }
func (f *fakeMux) Open(_, _, _, _, _ string, _ bool) error { return nil }
func (f *fakeMux) Locate(id string) (string, bool) {
	if f.open[id] {
		return "@" + id, true
	}
	return "", false
}
func (f *fakeMux) Live() map[string]string         { return nil }
func (f *fakeMux) Panes() []mux.Pane               { return nil }
func (f *fakeMux) Focus(string) error              { return nil }
func (f *fakeMux) Send(string, string, bool) error { return nil }
func (f *fakeMux) Interrupt(string) error          { return nil }
func (f *fakeMux) PaneTail(string, int) string     { return "" }
func (f *fakeMux) MoveWindow(string, string) error { return nil }
func (f *fakeMux) CloseWindow(string) error        { return nil }
func (f *fakeMux) Retag(string) error              { return nil }

func windowActionPicker(t *testing.T, mx mux.Multiplexer) *picker {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := inputPicker()
	p.mx = mx
	p.Meta = map[string]view.RowMeta{}
	p.reindexReady = make(chan HostUpdate, 1)
	// Opening a Target starts an async reindex. Join it before restoring
	// XDG_STATE_HOME so first-seen markers cannot land in the next test.
	t.Cleanup(func() {
		if p.reindexInFlight {
			select {
			case <-p.reindexReady:
			case <-time.After(3 * time.Second):
				t.Error("window action reindex did not finish")
			}
		}
	})
	p.recompute()
	return p
}

func TestPlacementHints(t *testing.T) {
	p := mousePicker(t, "stacked")
	p.sc.cols = 240 // Check omissions even when there is room for every hint.
	if strings.Contains(view.StripANSI(p.hintLine()), "M move to target") {
		t.Fatal("advertised move without a placement backend")
	}
	p.OnPlace = func(config.Config, []session.Session, []session.Session, mux.Location) (mux.Location, map[string]error) {
		return mux.Location{}, nil
	}
	if line := view.StripANSI(p.hintLine()); !strings.Contains(line, "c new session") || !strings.Contains(line, "M move to target") {
		t.Fatalf("missing placement hints for an unmarked session: %q", line)
	}
	p.locations = locationSidebar{focused: true, scope: "tmux:fixture", visible: []locationRow{{}}}
	line := view.StripANSI(p.hintLine())
	if !strings.Contains(line, "c new session") || !strings.Contains(line, "t new tmux session") || strings.Contains(line, "T new") || strings.Contains(line, "| columns") {
		t.Fatalf("unexpected Locations hints: %q", line)
	}
	help := view.StripANSI(view.Help(p.km, p.sc.rows, p.sc.cols))
	if !strings.Contains(strings.Join(strings.Fields(help), " "), "│ t create an empty Location") {
		t.Fatal("context-aware creation shortcut missing from help")
	}
}

func TestWindowActionsCursorFallback(t *testing.T) {
	mx := &fakeMux{open: map[string]bool{}}
	p := windowActionPicker(t, mx)
	p.cursor = 2

	var openGot []session.Session
	p.OnOpenWindows = func(_ config.Config, sel, _ []session.Session, _ map[string]mux.Location) (int, error) {
		openGot = sel
		for _, s := range sel {
			mx.open[session.Key(s)] = true
		}
		return len(sel), nil
	}

	p.dispatch(keys.OpenWin)
	if len(openGot) != 1 || openGot[0].ID != "c" {
		t.Fatalf("open fallback acted on %v, want just the cursor row c", ids(openGot))
	}
	if notice := view.StripANSI(p.notice); !strings.Contains(notice, "opened 1 target") {
		t.Errorf("open notice = %q, want it to report 1 opened", notice)
	}
}

func TestOpenWindowsMarkedSet(t *testing.T) {
	mx := &fakeMux{open: map[string]bool{}}
	p := windowActionPicker(t, mx)
	p.marks["a"] = true
	p.marks["c"] = true

	var got []session.Session
	p.OnOpenWindows = func(_ config.Config, sel, _ []session.Session, _ map[string]mux.Location) (int, error) {
		got = sel
		for _, s := range sel {
			mx.open[session.Key(s)] = true
		}
		return len(sel), nil
	}
	p.dispatch(keys.OpenWin)

	if len(got) != 2 {
		t.Fatalf("open acted on %v, want the 2 marked sessions", ids(got))
	}
	if notice := view.StripANSI(p.notice); !strings.Contains(notice, "opened 2 targets") {
		t.Errorf("open notice = %q, want 2 opened", notice)
	}
}

func TestWindowActionsNilCallback(t *testing.T) {
	p := windowActionPicker(t, &fakeMux{open: map[string]bool{}})
	p.OnOpenWindows = nil
	p.dispatch(keys.OpenWin)
}

func TestOpenWindowsUsesRefreshedSnapshot(t *testing.T) {
	p := windowActionPicker(t, nil)
	p.reindexReady = nil
	called := false
	p.OnOpenWindows = func(cfg config.Config, picked, sessions []session.Session, _ map[string]mux.Location) (int, error) {
		called = true
		if len(cfg.Harnesses) != 1 || cfg.Harnesses[0].Name != "refreshed" || len(cfg.Hosts) != 1 || cfg.Hosts[0].Name != "peer" {
			t.Fatalf("stale action configuration: %+v", cfg)
		}
		if len(picked) != 1 || picked[0].ID != "fresh" || len(sessions) != 1 || sessions[0].ID != "fresh" {
			t.Fatalf("stale selection or session context: picked=%+v sessions=%+v", picked, sessions)
		}
		return 1, nil
	}
	cfg := p.Config
	cfg.Harnesses = []config.Harness{{Name: "refreshed", ResumeArgv: []string{"fixture", "{id}"}}}
	cfg.Hosts = []config.Host{{Name: "peer", Transport: "fixture-transport"}}
	p.applyReindex(HostUpdate{Config: cfg, Sessions: []session.Session{{Details: session.Details{ID: "fresh", Harness: "refreshed"}}}})
	p.reopenWindows()
	if !called {
		t.Fatal("window action did not receive the refreshed selection")
	}
}

func ids(ss []session.Session) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = s.ID
	}
	return out
}

func TestOpenWindowsReportsPartialFailureWithoutRescanning(t *testing.T) {
	p := windowActionPicker(t, nil)
	p.reindexReady = nil
	p.marks["a"], p.marks["c"] = true, true
	p.OnOpenWindows = func(_ config.Config, sel, _ []session.Session, _ map[string]mux.Location) (int, error) {
		if len(sel) != 2 {
			t.Fatalf("selection: %v", sel)
		}
		return 1, errors.New("c: fixture failure\nretry")
	}
	p.reopenWindows()
	if got := view.StripANSI(p.notice); got != "opened 1 target; c: fixture failure; retry" {
		t.Fatalf("action result: %q", got)
	}
	if len(p.marks) != 0 || p.visual >= 0 {
		t.Fatal("selection was not cleared")
	}
}

type movePickerMux struct{ fakeMux }

func (*movePickerMux) Active() bool { return true }
func (*movePickerMux) Inventory() (mux.Inventory, error) {
	return mux.Inventory{Scope: "tmux:test", Windows: map[string]mux.LocationRecord{}}, nil
}

func TestMoveWindowFailuresRemainVisible(t *testing.T) {
	mx := &movePickerMux{}
	p := windowActionPicker(t, mx)
	p.reindexReady = nil
	p.marks["a"], p.marks["c"] = true, true
	out, err := os.CreateTemp(t.TempDir(), "terminal")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	p.sc = &screen{rows: 24, cols: 100, out: out, events: make(chan ev, 8)}
	for _, r := range "target" {
		p.sc.events <- ev{t: evRune, r: r}
	}
	p.sc.events <- ev{t: evEnter}
	calls := 0
	p.OnPlace = func(_ config.Config, sel, _ []session.Session, d mux.Location) (mux.Location, map[string]error) {
		calls++
		if len(sel) != 2 || sel[0].ID != "a" || sel[1].ID != "c" || d.Session != "target" || d.SessionID != "" {
			t.Fatalf("wrong selection or destination: %v %+v", sel, d)
		}
		return mux.Location{}, map[string]error{"a": errors.New("fixture move failure"), "c": errors.New("fixture move failure")}
	}
	p.moveSelected()
	if calls != 1 || !p.marks["a"] || !p.marks["c"] {
		t.Fatal("failed selections lost")
	}
	if got := view.StripANSI(p.notice); got != "move: a: fixture move failure; c: fixture move failure" {
		t.Fatalf("move failures were hidden: %q", got)
	}
}
