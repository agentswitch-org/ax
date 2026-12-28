package finder

import (
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

// Existing rendering fixtures supply already reconciled agent rows and panes.
func BuildMeta(rows []session.Session, loc map[string]string, remote map[string]state.Runtime, inv ...*mux.Inventory) map[string]view.RowMeta {
	c := service.Catalog{Sessions: rows, Locators: loc}
	if len(inv) != 0 {
		c.Inventory = inv[0]
	}
	_, meta := c.Project(nil, remote, false).Rows()
	return meta
}

type catalogMux struct {
	nonAgentPickerMux
	reads int
	err   error
}

func (m *catalogMux) Inventory() (mux.Inventory, error) {
	m.reads++
	inv := m.inv
	inv.Panes = slices.Clone(inv.Panes)
	inv.Windows = maps.Clone(inv.Windows)
	return inv, m.err
}

func TestCatalogLocationsWithoutInventory(t *testing.T) {
	for _, err := range []error{nil, errors.New("inventory unavailable")} {
		c := service.Catalog{InventoryErr: err}
		if records, got := c.Locations(); records != nil || got != err {
			t.Fatalf("absent inventory returned records=%v err=%v, want %v", records, got, err)
		}
	}
}

func TestCatalogPickerSnapshotParity(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Mux, cfg.Muxes = "tmux", nil
	at := time.Now().Add(-time.Minute)
	s := session.Session{Details: session.Details{ID: "worker", Harness: "claude", Model: "native-model", Last: at}, TurnState: "stop", TurnAt: at}
	dst := mux.Location{Instance: "fixture", SessionID: "$1", WindowID: "@1"}
	other := dst
	other.SessionID = "$2" // the same window ID in a different parent is not this Target
	pane := mux.Pane{ID: "%1", Locator: "work:1.0", Location: dst, SessionID: s.ID, SessionVerified: true, Agent: s.Harness, Cmd: s.Harness, AgentStatus: "working", StatusAt: at.Add(time.Second)}
	m := &catalogMux{}
	m.inv = mux.Inventory{Scope: "tmux:catalog", Complete: true, Origin: dst, OriginPane: pane.ID,
		Windows: map[string]mux.LocationRecord{dst.Key(): {Location: dst}, other.Key(): {Location: other}}, Panes: []mux.Pane{pane}}
	svc := service.New(service.Options{Mux: m, LocalOnly: true,
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session { return []session.Session{s} },
	})
	p := newTestPicker(nil, nil)
	p.mx, p.locations.hideClosed = m, true
	check := func(want string, live bool) {
		t.Helper()
		snap, err := svc.Snapshot(t.Context(), service.ListOptions{})
		if err != nil || len(snap.Sessions) != 1 {
			t.Fatalf("snapshot: %+v %v", snap.Sessions, err)
		}
		sv, row := snap.Sessions[0], p.Meta[s.ID]
		if sv.Key != s.ID || sv.Model != s.Model || sv.Activity != want || row.Activity != want || sv.State != row.State || (sv.State == state.Live) != live || sv.DisplayPhase != row.DisplayPhase || sv.LocationKey != row.LocationKey || sv.Locator != row.Locator {
			t.Fatalf("want %q live=%v, Web=%+v picker=%+v", want, live, sv, row)
		}
		if live && (sv.LocationKey != dst.Key() || p.OriginKey() != s.ID || !slices.Equal(sv.LocationKeys, []string{dst.Key()})) {
			t.Fatalf("lost exact origin or Target: %q %+v", p.OriginKey(), sv)
		}
		if !live && (sv.LocationKey != "" || sv.Locator != "" || p.OriginKey() != "" || len(sv.LocationKeys) != 0) {
			t.Fatalf("stale Target: %q %+v", p.OriginKey(), sv)
		}
	}
	load := func() {
		t.Helper()
		u := HostUpdate{Config: cfg, Sessions: []session.Session{s}, locationRevision: p.locations.revision}
		inv, err := m.Inventory()
		reads := m.reads
		u.DiscoverLocal(m, &inv, err, true)
		if m.reads != reads {
			t.Fatal("discarded pre-fetched inventory")
		}
		p.applyReindex(u)
	}
	load()
	check(state.Working, true)
	p.chooseLocation(locationRow{Location: other})
	wrong, err := svc.Snapshot(t.Context(), service.ListOptions{LocationKey: other.Key()})
	if err != nil || len(wrong.Sessions) != 0 || len(p.matches) != 0 {
		t.Fatalf("crossed Target: %+v %v %v", wrong.Sessions, testMatchIDs(p), err)
	}
	p.chooseLocation(locationRow{Location: dst})
	reads := m.reads
	peer := session.Session{Host: "box", Details: s.Details}
	p.applyHostUpdate(HostUpdate{Config: cfg, Sessions: []session.Session{peer}, RemoteState: map[string]state.Runtime{"box/worker": {State: state.Live, Activity: state.Idle}}})
	if cur, ok := p.cur(); !ok || session.Key(cur) != s.ID || m.reads != reads || p.Meta[session.Key(peer)].Activity != state.Idle {
		t.Fatalf("late peer disturbed focus, owner or inventory: %+v %+v reads=%d", cur, p.Meta, m.reads-reads)
	}
	check(state.Working, true)
	m.inv.Panes[0].StatusAt = at.Add(-time.Second)
	if !p.refreshLocations() {
		t.Fatal(p.notice)
	}
	check(state.Idle, true) // stale busy status must not outrank the newer stop
	m.err = errors.New("inventory unavailable")
	m.inv.LiveSessions = map[string]mux.Pane{s.ID: pane}
	load()
	check("", false) // a partial inventory is not liveness or focus evidence
	m.err = nil
	delete(m.inv.Windows, dst.Key())
	load()
	check("", false)
}
