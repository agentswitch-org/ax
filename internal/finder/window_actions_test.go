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
	if strings.Contains(view.StripANSI(p.hintLine()), "M move to location") {
		t.Fatal("advertised move without a placement backend")
	}
	p.OnPlace = func(config.Config, []session.Session, []session.Session, mux.Location) (mux.Location, map[string]error) {
		return mux.Location{}, nil
	}
	if line := view.StripANSI(p.hintLine()); !strings.Contains(line, "c new session") || !strings.Contains(line, "M move to location") {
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
	if notice := view.StripANSI(p.notice); !strings.Contains(notice, "opened 1 location") {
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
	if notice := view.StripANSI(p.notice); !strings.Contains(notice, "opened 2 locations") {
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
	if got := view.StripANSI(p.notice); got != "opened 1 location; c: fixture failure; retry" {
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

func TestMoveFailureScrollKeepsSelection(t *testing.T) {
	p, _, _ := sessionDropPicker(t, "stacked")
	p.sc.cols, p.sc.rows = 48, 8
	p.cursor = 3
	p.OnPlace = func(_ config.Config, picked, _ []session.Session, _ mux.Location) (mux.Location, map[string]error) {
		if len(picked) != 1 || picked[0].ID != "3" {
			t.Fatalf("moved %v", ids(picked))
		}
		return mux.Location{}, map[string]error{"3": errors.New("destination already exists; select the live parent by ID")}
	}
	frame := runPopupEvs(t, p, ev{t: evRune, r: 'M'}, ev{t: evDown}, ev{t: evEnter}, ev{t: evDown}, ev{t: evCtrlC})
	for _, want := range []string{"↑/↓ scroll", "live parent by ID", "Session: 3"} {
		if !strings.Contains(frame, want) {
			t.Fatalf("missing %q after scrolling:\n%s", want, frame)
		}
	}
	if p.cursorRef().sessionKey != "3" || !p.marks["3"] {
		t.Fatalf("scroll moved the selection: %+v, %v", p.cursorRef(), p.marks)
	}
}

func TestMoveWindowFailuresRemainVisible(t *testing.T) {
	mx := &movePickerMux{}
	p := windowActionPicker(t, mx)
	p.reindexReady = nil
	const id = "12345678-1234-4321-9876-000000000001"
	const cause = "destination already exists; select the live parent by ID"
	p.Config.DefaultLocation = "all"
	p.Sessions[0].ID = id
	p.marks[id], p.marks["c"] = true, true
	p.cursor = 1
	before := p.cursorRef()
	out, err := os.CreateTemp(t.TempDir(), "terminal")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	p.sc = &screen{rows: 40, cols: 147, out: out, events: make(chan ev, 16)}
	calls := 0
	p.OnPlace = func(_ config.Config, sel, _ []session.Session, d mux.Location) (mux.Location, map[string]error) {
		calls++
		if len(sel) != 2 || sel[0].ID != id || sel[1].ID != "c" || d.Session != "test" || d.SessionID != "" {
			t.Fatalf("wrong selection or destination: %v %+v", sel, d)
		}
		return mux.Location{}, map[string]error{id: errors.New(cause), "c": errors.New("pane busy")}
	}
	frame := runPopupEvs(t, p, ev{t: evRune, r: 'M'},
		ev{t: evRune, r: 't'}, ev{t: evRune, r: 'e'}, ev{t: evRune, r: 's'}, ev{t: evRune, r: 't'}, ev{t: evEnter},
		ev{t: evEnter}, ev{t: evRune, r: 'M'}, ev{t: evDown}, ev{t: evEsc})
	if calls != 1 || !p.marks[id] || !p.marks["c"] || p.cursorRef() != before {
		t.Fatalf("calls=%d marks=%v cursor=%+v, want %+v", calls, p.marks, p.cursorRef(), before)
	}
	for _, want := range []string{"Move failed for 2 of 2 Sessions", cause, "Session: " + id, "pane busy", "Session: c", "Esc back"} {
		pos := strings.Index(frame, want)
		if pos < 0 {
			t.Fatalf("missing or out of order %q:\n%s", want, frame)
		}
		frame = frame[pos+len(want):]
	}
}
