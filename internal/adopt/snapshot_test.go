package adopt

import (
	"slices"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

type snapshotMux struct {
	mux.Multiplexer
	reads int
}

func (m *snapshotMux) Active() bool { return true }

func (m *snapshotMux) Panes() []mux.Pane {
	m.reads++
	return []mux.Pane{{ID: "%1", SessionID: "chat", Tag: "chat", Locator: "work:0.1"}}
}

func TestLocatorsUsesOnePaneSnapshot(t *testing.T) {
	m := &snapshotMux{}
	got := Locators(m, nil, nil)
	if m.reads != 1 || got["chat"] != "work:0.1" {
		t.Fatalf("pane discovery: reads=%d locators=%v", m.reads, got)
	}
}

type inventoryMux struct {
	snapshotMux
	inv     mux.Inventory
	focused string
}

func (m *inventoryMux) Inventory() (mux.Inventory, error) { return m.inv, nil }
func (m *inventoryMux) Focus(target string) error         { m.focused = target; return nil }

func TestNativeSessionDiscovery(t *testing.T) {
	names := map[string]bool{"codex": true}
	for _, backend := range []string{"tmux", "zellij", "herdr", "herdr-app"} {
		t.Run(backend, func(t *testing.T) {
			location := mux.Location{Instance: "server", SessionID: "space", WindowID: "tab", Window: "Work"}
			p := mux.Pane{ID: "target", Locator: "address", Cmd: "codex", Location: location, PID: 100}
			if backend == "herdr" || backend == "herdr-app" {
				p.Agent, p.Cmd = "codex", ""
			}
			m := &inventoryMux{inv: mux.Inventory{Scope: backend + ":fixture", Panes: []mux.Pane{p, {Cmd: "zsh", ID: "shell", Locator: "shell", Location: location}}}}
			rows, loc, inv, err := Discover(m, nil, names)
			if err != nil || len(rows) != 1 || rows[0].LivePane != p.ID || !IsNativeID(rows[0].ID) || loc[rows[0].ID] != p.Locator || inv.LiveSessions[rows[0].ID] != p {
				t.Fatalf("discovery: %+v %+v %v", rows, loc, err)
			}
			key := rows[0].ID
			if err := FocusNative(m, key, names); err != nil || m.focused != p.ID {
				t.Fatalf("focus: %q %v", m.focused, err)
			}
			refreshed, _, _, _ := Discover(m, rows, names)
			if !slices.EqualFunc(refreshed, rows, func(a, b session.Session) bool { return a.ID == b.ID }) {
				t.Fatalf("repeat: %+v", refreshed)
			}
			m.inv.Panes[0].SessionID = "saved"
			rows = append(rows, session.Session{Details: session.Details{ID: "saved", Harness: "codex"}})
			merged, _, mergedInv, _ := Discover(m, rows, names)
			if len(merged) != 1 || merged[0].ID != "saved" || merged[0].LivePane != "" || mergedInv.LiveSessions["saved"].ID != p.ID {
				t.Fatalf("indexed: %+v", merged)
			}
			m.inv.Scope += "other"
			if err := FocusNative(m, key, names); err == nil {
				t.Fatal("focused a different mux instance")
			}
			m.inv.Panes = nil
			after, _, _, _ := Discover(m, rows, names)
			if len(after) != 1 || after[0].ID != "saved" {
				t.Fatalf("closed: %+v", after)
			}
			if err := FocusNative(m, key, names); err == nil {
				t.Fatal("closed Session remained focusable")
			}
		})
	}
}

func TestLiveOnlyUpdatedUsesOwnOutputUntilIndexed(t *testing.T) {
	stamp := time.Unix(1700000000, 0)
	for _, name := range []string{"pi", "claude", "codex", "opencode", "agy", "grok"} {
		p := mux.Pane{ID: "p", Locator: "p", Agent: name, OutputAt: stamp, ScreenAt: time.Now(), Location: mux.Location{SessionID: "s", WindowID: "w"}}
		m := &inventoryMux{inv: mux.Inventory{Scope: "test", Panes: []mux.Pane{p}}}
		names := map[string]bool{name: true}
		rows, _, inv, err := Discover(m, nil, names)
		if err != nil || len(rows) != 1 || !rows[0].Last.Equal(stamp) {
			t.Fatalf("%s output clock: %+v %v", name, rows, err)
		}
		rows, _, _ = ReconcileHostRows(rows, names, *inv)
		if len(rows) != 1 || !rows[0].Last.Equal(stamp) {
			t.Fatalf("%s poll changed the timestamp: %+v", name, rows)
		}
		m.inv.Panes[0].SessionID = "saved"
		prior := stamp.Add(-time.Hour)
		rows, _, _, _ = Discover(m, []session.Session{{Details: session.Details{ID: "saved", Harness: name, Last: prior}}}, names)
		if len(rows) != 1 || !rows[0].Last.Equal(prior) {
			t.Fatalf("%s redraw displaced the saved turn: %+v", name, rows)
		}
	}
}

func TestNamedPiBeforeAndAfterIndexing(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const id = "orchard-pi"
	if err := meta.Save(id, meta.Meta{Group: "Garden"}); err != nil {
		t.Fatal(err)
	}
	p := mux.Pane{ID: "t1", Locator: "t1", SessionID: id, Agent: "pi", AgentName: "Aster", Location: mux.Location{SessionID: "s", WindowID: "t"}}
	m := &inventoryMux{inv: mux.Inventory{Scope: "herdr-app:fixture", Panes: []mux.Pane{p}}}
	rows, _, inv, err := Discover(m, nil, map[string]bool{"pi": true})
	if err != nil || len(rows) != 1 || rows[0].Name != "Aster" || rows[0].Group != "Garden" || rows[0].LivePane != "t1" || inv.LiveSessions[rows[0].ID] != p {
		t.Fatal("unnamed, ungrouped or unlocated live Pi")
	}
	indexed := session.Session{Details: session.Details{ID: id, Name: "Renamed"}}
	rows, _, inv, err = Discover(m, append(rows, indexed), map[string]bool{"pi": true})
	if err != nil || len(rows) != 1 || rows[0].ID != id || rows[0].Name != "Renamed" || inv.LiveSessions[id] != p {
		t.Fatal("indexed Pi duplicated or detached from live tab")
	}
}

func TestNativePaneRedrawDoesNotBumpUpdatedWhenScreenUnchanged(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	first := time.Unix(1700000000, 0).UTC()
	later := first.Add(5 * time.Minute)
	p := mux.Pane{
		ID:       "%9",
		PID:      4242,
		Cmd:      "muse",
		Locator:  "muse:1.1",
		OutputAt: first,
		Location: mux.Location{SessionID: "$1", WindowID: "@1", Window: "muse"},
	}
	m := &modelScreenMux{
		inventoryMux: inventoryMux{inv: mux.Inventory{Scope: "tmux:redraw-test", Panes: []mux.Pane{p}}},
		screen:       "Muse v1.4.28\nSubscription required",
	}
	names := map[string]bool{"muse": true}

	rows, _, _, err := Discover(m, nil, names)
	if err != nil || len(rows) != 1 || !rows[0].Last.Equal(first) {
		t.Fatalf("initial discovery = %+v, err=%v", rows, err)
	}

	// Simulate an idle TUI redraw bumping PTY mtime without changing visible text.
	screenSamples.Lock()
	clear(screenSamples.byPane)
	screenSamples.Unlock()
	m.inv.Panes[0].OutputAt = later
	rows, _, _, err = Discover(m, nil, names)
	if err != nil || len(rows) != 1 || !rows[0].Last.Equal(first) {
		t.Fatalf("identical-screen redraw bumped Last from %v to %v", first, rows[0].Last)
	}

	// When visible screen content actually changes, Last advances.
	screenSamples.Lock()
	clear(screenSamples.byPane)
	screenSamples.Unlock()
	m.screen = "Muse v1.4.28\nNew response arrived"
	m.inv.Panes[0].OutputAt = later
	rows, _, _, err = Discover(m, nil, names)
	if err != nil || len(rows) != 1 || !rows[0].Last.Equal(later) {
		t.Fatalf("changed screen should advance Last to %v, got %+v", later, rows)
	}
}
