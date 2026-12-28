package finder

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestJournalViewFollowsTargetWithoutBinding(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const id = "30000000-0000-4000-8000-000000000011"
	root := t.TempDir()
	cfg := config.Default()
	cfg.Columns = []string{"spin", "name", "status", "updated"}
	saved := session.Session{Details: session.Details{ID: id, Harness: "omp", Dir: root, Name: "Saved worker", Last: time.Now()}}
	before := mux.Location{Instance: "tern:fixture", SessionID: "1", WindowID: "2"}
	after := before
	after.WindowID = "4"
	mx := &nonAgentPickerMux{}
	p := newTestPicker(nil, nil)
	p.mx, p.locations.hideClosed, p.scope = mx, true, scopeLive
	observe := func(target mux.Location, working bool) {
		t.Helper()
		pane := mux.Pane{Location: target, ID: "3", Locator: "3", Cmd: "omp", Agent: "omp", Cwd: root, PID: os.Getpid()}
		mx.inv = mux.Inventory{Scope: "tern:fixture", Complete: true, Origin: target, OriginPane: pane.ID,
			Windows: map[string]mux.LocationRecord{before.Key(): {Location: before}, after.Key(): {Location: after}}, Panes: []mux.Pane{pane}}
		rows, loc, inv, err := adopt.Discover(mx, []session.Session{saved}, cfg.HarnessNames())
		if err != nil || len(rows) != 2 {
			t.Fatalf("native discovery: %+v %v", rows, err)
		}
		native := rows[1].ID
		u := HostUpdate{Config: cfg, Sessions: rows, Inventory: inv, locationRevision: p.locations.revision,
			OMPViews: service.OMPViews{id: {NativeID: native, Working: working}}}
		c := service.Catalog{Sessions: rows, Inventory: inv, Locators: loc, OMPViews: u.OMPViews}
		for range 2 {
			u.buildRows(c, false)
			if len(u.Sessions) != 1 || u.Sessions[0].ID != id || !u.Sessions[0].ObservedOnly || len(c.Sessions) != 2 || c.Sessions[0].ObservedOnly || c.Sessions[1].ID != native {
				t.Fatalf("projecting a saved row changed native discovery: %+v, %+v", u.Sessions, c.Sessions)
			}
		}
		u = u.WithRestorePlan(RestoreSummary{Items: []RestoreItem{{SessionID: id}, {SessionID: "stopped"}}})
		if len(u.RestorePlan.Items) != 1 || u.RestorePlan.Items[0].SessionID != "stopped" || loc[id] != "" || loc[native] != pane.Locator || len(inv.Windows[target.Key()].Panes) != 0 {
			t.Fatalf("display match changed restore evidence: %+v %+v %+v", u.RestorePlan, loc, inv.Windows)
		}
		p.applyReindex(u)
		p.chooseLocation(locationRow{Location: target})
		for range 2 {
			if got := testMatchIDs(p); !slices.Equal(got, []string{id}) || p.OriginKey() != id || p.summary.Live != 1 || p.summary.Total != 1 || p.working != working || p.Meta[id].LocationKey != target.Key() || p.locations.native[id].ID != pane.ID {
				t.Fatalf("wrong live view: %v %+v %+v", got, p.summary, p.Meta)
			}
			if _, bound := p.Inventory.LiveSessions[id]; bound || p.Inventory.LiveSessions[native].SessionVerified || len(p.Inventory.LiveSessions) != 1 {
				t.Fatal("projected identity leaked into the inventory")
			}
			p.applyHostUpdate(HostUpdate{Config: cfg})
		}
		peer := session.Session{Host: "peer", Details: saved.Details}
		p.applyHostUpdate(HostUpdate{Config: cfg, Sessions: []session.Session{peer}})
		if p.OMPViews[id].NativeID != native || p.Meta[session.Key(peer)].State == state.Live || len(p.Sessions) != 2 || !slices.Equal(testMatchIDs(p), []string{id}) {
			t.Fatalf("peer refresh lost or exported the observed identity: %+v %+v", p.OMPViews, p.Sessions)
		}
	}
	observe(before, true)
	observe(after, false)
	p.chooseLocation(locationRow{Location: before})
	if len(p.matches) != 0 {
		t.Fatal("prior Target retained the moved Session")
	}
	p.chooseLocation(locationRow{liveOnly: true})
	// The transport still exists but can no longer prove the writer.
	if !p.refreshLocations() || len(p.matches) != 1 || !adopt.IsNativeID(p.Sessions[p.matches[0]].ID) || p.Meta[id].State == state.Live || len(p.OMPViews) != 0 {
		t.Fatalf("lost owner kept projection: %+v %+v", p.Sessions, p.Meta)
	}
	if row, ok := sessionByKey(id, p.Sessions); !ok || row.ObservedOnly {
		t.Fatalf("stale journal pin after refresh: %+v", row)
	}
	mx.inv.Panes[0].Cmd = "zsh"
	mx.inv.Panes = append(mx.inv.Panes, mux.Pane{ID: "9", Agent: "omp", Location: before, Locator: "9", Dead: true})
	u := HostUpdate{Config: cfg, Sessions: []session.Session{saved}}
	agents, loc := u.DiscoverLocal(mx, nil, nil, true)
	if len(agents) != 1 || agents[0].ID != id || len(loc) != 0 || len(u.Sessions) != 2 || !u.Sessions[1].NonAgent || u.Meta[id].State == state.Live || len(u.Inventory.Windows) != 2 {
		t.Fatalf("shell or dead pane became a Session: %+v %+v", u.Sessions, loc)
	}
}

func TestUpdatedUsesNewestEventNotProcessBirth(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const id = "native"
	s := session.Session{Details: session.Details{ID: id, Harness: "omp"}, LivePane: "3"}
	pane := mux.Pane{ID: "3", PID: os.Getpid(), AgentStatus: "idle"}
	rows := func() view.RowMeta {
		return BuildMeta([]session.Session{s}, map[string]string{id: "3"}, nil, &mux.Inventory{LiveSessions: map[string]mux.Pane{id: pane}})[id]
	}
	for _, status := range []string{"idle", "working", ""} {
		pane.AgentStatus = status
		m := rows()
		if m.State != state.Live || !m.SignalAt.IsZero() || !view.ActivityTime(s, m).IsZero() || !strings.HasPrefix(view.UpdatedAge(s, m), "seen ") {
			t.Fatalf("%q invented activity: %+v", status, m)
		}
	}
	now := time.Now()
	s.Last, s.TurnAt = now.Add(-4*time.Hour), now.Add(-time.Hour)
	if got := view.UpdatedAge(s, rows()); got != "1h" {
		t.Fatalf("newer turn lost to Last: %s", got)
	}
	pane.AgentStatus, pane.StatusAt = "working", now
	if m := rows(); !view.LastEvent(s, m).Equal(now) || view.UpdatedAge(s, m) != "now" {
		t.Fatalf("newer mux event lost to old transcript: %+v", m)
	}
}
