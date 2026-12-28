package finder

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestLiveLocationsStartupSwitchAndReopen(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	now := time.Now()
	cfg := config.Default()
	cfg.Columns = []string{"spin", "name", "age"}
	desc := true
	if err := savePrefs(uiPrefs{GroupBy: "host", SortCol: "age", SortDesc: &desc, LastSession: "old", HideNonAgentPanes: true, HideClosedLocations: true}); err != nil {
		t.Fatal(err)
	}
	open := func() *picker {
		t.Helper()
		run := &broker.Info{ID: "current", RunID: "active-run", Harness: "omp", Started: now.Add(-time.Hour)}
		rows := []session.Session{
			{Details: session.Details{ID: "old", Last: now.Add(-48 * time.Hour)}},
			{Details: session.Details{ID: run.ID, Harness: run.Harness, Labels: []string{"ax.parent=parent"}}, Managed: true, ManagedRunID: run.RunID, ManagedRun: run, TurnState: state.Working, TurnAt: now},
			{Details: session.Details{ID: "archived", Archived: true, Last: now.Add(time.Minute)}},
		}
		for i := 1; i <= 40; i++ {
			rows = append(rows, session.Session{Details: session.Details{ID: strconv.Itoa(i), Last: now.Add(-time.Duration(i) * time.Hour)}})
		}
		loc := mux.Location{Instance: "tmux::fixture", SessionID: "work", WindowID: "shell"}
		inv := &mux.Inventory{Scope: "tmux:fixture", Origin: loc, OriginPane: "%1", Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
			Panes: []mux.Pane{{Location: loc, ID: "%1", Cmd: "zsh", OutputAt: now.Add(time.Hour)}}}
		u := HostUpdate{Config: cfg}
		u.buildRows(service.Catalog{Sessions: rows, Inventory: inv, Locators: map[string]string{"old": "other"}}, true)
		p := loadingPicker()
		prefs := loadPrefs()
		p.applyLoadedPrefs(prefs)
		p.lastSession = prefs.LastSession
		p.applyInitialLoad(View{Config: cfg, Sessions: u.Sessions, Meta: u.Meta, Inventory: inv, Targets: u.Targets}, true)
		return p
	}
	checkLive := func(p *picker) {
		t.Helper()
		if !p.locations.selected.liveOnly || p.stateLabel() != "All + subagents" || p.top != 0 || !p.working ||
			!slices.Equal(testMatchIDs(p), []string{"current", "old"}) || p.summary.Panes != 0 || !p.Meta["current"].Detached {
			t.Fatalf("Live: state=%s top=%d rows=%v summary=%+v current=%+v", p.stateLabel(), p.top, testMatchIDs(p), p.summary, p.Meta["current"])
		}
	}
	p := open()
	checkLive(p)
	if cur, ok := p.cur(); !ok || cur.ID != "old" {
		t.Fatal("valid remembered Live selection lost")
	}
	for range 2 {
		p.locations.focused = true
		p.handleLocationKey(ev{t: evRune, r: 'g'})
		if p.top != 0 || p.cursor != 0 || p.summary.Sessions != 42 || testMatchIDs(p)[0] != "current" {
			t.Fatalf("All followed the old live selection: cursor=%d top=%d rows=%v", p.cursor, p.top, testMatchIDs(p))
		}
		p.handleLocationKey(ev{t: evEnter})
		if cur, ok := p.cur(); !ok || cur.ID != "current" || p.summary.Sessions != 42 || p.locations.focused {
			t.Fatalf("All Enter changed State or skipped the first Session: %+v, %s", cur, p.stateLabel())
		}
		p.move(len(p.matches))
		p.locations.focused = true
		p.handleLocationKey(ev{t: evDown})
		checkLive(p)
		p.handleLocationKey(ev{t: evEnter})
		p.finish()
		p = open()
		checkLive(p)
	}
	chooseViewForTest(t, p, keys.Scope, "Top-level")
	for _, r := range []locationRow{{}, {liveOnly: true}} {
		p.locations.focused = true
		p.chooseLocation(r)
		p.handleLocationKey(ev{t: evEnter})
		if p.stateLabel() != "Top-level" || p.matchIndexOf("current") >= 0 || p.matchIndexOf("archived") >= 0 {
			t.Fatalf("aggregate Enter changed explicit Top-level: %s %v", p.stateLabel(), testMatchIDs(p))
		}
	}
}

func TestLiveLocationsRefreshWithoutLocalTargets(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	now := time.Now()
	run := &broker.Info{ID: "local", Harness: "omp", RunID: "run", Started: now.Add(-time.Minute)}
	local := session.Session{Details: session.Details{ID: run.ID, Harness: run.Harness}, Managed: true, ManagedRun: run, ManagedRunID: run.RunID, TurnState: state.Working, TurnAt: now}
	p := loadingPicker()
	p.locations.hideClosed = true
	cfg := config.Default()
	u := HostUpdate{Config: cfg}
	u.buildRows(service.Catalog{Sessions: []session.Session{local}, Inventory: &mux.Inventory{Scope: "tmux:empty"}}, true)
	p.applyInitialLoad(View{Config: cfg, Sessions: u.Sessions, Meta: u.Meta, Inventory: u.Inventory}, false)
	p.applyReindex(HostUpdate{Config: cfg, Sessions: []session.Session{local}, Meta: u.Meta, Inventory: &mux.Inventory{Scope: "tmux:empty"}, InventoryErr: errors.New("disconnected"), metadataApplied: true})
	stale := HostUpdate{Config: cfg, Sessions: []session.Session{local}, Meta: u.Meta, metadataApplied: true, locationRevision: p.locations.revision}
	peer := session.Session{Host: "peer", Details: session.Details{ID: "remote", Harness: "omp", Labels: []string{"ax.parent=worker"}}}
	p.applyHostUpdate(HostUpdate{Config: cfg, Sessions: []session.Session{peer}, RemoteState: map[string]state.Runtime{"peer/remote": {State: state.Live, Activity: state.Working}}})
	p.applyReindex(stale)
	if p.summary.Live != 2 || p.matchIndexOf("peer/remote") < 0 || p.Meta[run.ID].Activity != state.Working || p.Meta[run.ID].Locator != "" {
		t.Fatalf("lost independent live evidence on peer refresh: %v %+v", testMatchIDs(p), p.Meta)
	}
	p.locations.query = "not-a-location"
	p.locations.filterRows()
	p.recompute()
	if len(p.matches) != 0 {
		t.Fatalf("detached Sessions bypassed the Location search: %v", testMatchIDs(p))
	}
	p.locations.query = ""
	p.locations.filterRows()
	p.applyReindex(HostUpdate{Config: cfg, Sessions: []session.Session{{Details: session.Details{ID: run.ID}}, peer}, Meta: map[string]view.RowMeta{}, metadataApplied: true, locationRevision: p.locations.revision})
	if len(p.matches) != 0 || p.working {
		t.Fatalf("lost runtime was still live: %v", testMatchIDs(p))
	}
}

func TestManagedPickerTargetsAndHeadlessRefresh(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	run := &broker.Info{ID: "current", Harness: "grok", PID: 103, RunID: "launch-generation", Clients: []int{201, 202}, Started: time.Now()}
	s := session.Session{Details: session.Details{ID: run.ID, Harness: run.Harness, Name: "task"}, Managed: true, ManagedRun: run, ManagedRunID: run.RunID}
	a := mux.Location{Instance: "tmux::fixture", SessionID: "project", WindowID: "first"}
	b := mux.Location{Instance: "rex::fixture", SessionID: "project", WindowID: "second"}
	mx := &nonAgentPickerMux{inv: mux.Inventory{Scope: "composite:fixture", Origin: b, OriginPane: "two", Windows: map[string]mux.LocationRecord{a.Key(): {Location: a}, b.Key(): {Location: b}}}}
	for i, loc := range []mux.Location{a, b} {
		id := []string{"one", "two"}[i]
		mx.inv.Panes = append(mx.inv.Panes, mux.Pane{Location: loc, ID: id, Locator: id, PID: run.Clients[i], Agent: s.Harness, Cmd: "ax", Managed: true, SessionID: s.ID, SessionVerified: true, AgentStatus: "working"})
	}
	p := newTestPicker(nil, nil)
	p.mx, p.locations.hideClosed, p.scope = mx, true, scopeLive
	update := func() {
		t.Helper()
		u := HostUpdate{Sessions: []session.Session{s}, Config: config.Default(), locationRevision: p.locations.revision}
		u.DiscoverLocal(mx, nil, nil, true)
		u.rememberedLocations = mx.inv.Windows
		p.applyReindex(u.WithRestorePlan(RestoreSummary{Items: []RestoreItem{{SessionID: s.ID}, {SessionID: "stopped"}}}))
		if len(p.RestorePlan.Items) != 1 || p.RestorePlan.Items[0].SessionID != "stopped" || p.Meta[s.ID].Activity != state.Idle {
			t.Fatalf("viewer status or duplicate resume: %+v %+v", p.Meta, p.RestorePlan)
		}
	}
	update()
	if p.OriginKey() != s.ID || p.Meta[s.ID].Locator != "two" {
		t.Fatalf("origin lost to first viewer: %q %+v", p.OriginKey(), p.Meta)
	}
	for _, loc := range []mux.Location{a, b} {
		p.chooseLocation(locationRow{Location: loc})
		p.locations.markActivity(s.ID, locationNeedsInput)
		if !slices.Equal(testMatchIDs(p), []string{s.ID}) || !slices.Contains(slices.Collect(p.liveTargetKeys(s)), loc.Key()) || p.locations.activity[loc.Key()] != locationNeedsInput || len(p.Inventory.Windows[loc.Key()].Panes) != 1 {
			t.Fatalf("missing viewer %v: %+v %+v", loc, testMatchIDs(p), p.locations.activity)
		}
		p.applyHostUpdate(HostUpdate{Config: p.Config})
		if !slices.Equal(testMatchIDs(p), []string{s.ID}) {
			t.Fatal("peer refresh lost a viewer", testMatchIDs(p))
		}
	}
	mx.inv.Panes, mx.inv.OriginPane = nil, ""
	run.Clients = nil
	update()
	if len(p.matches) != 0 || !p.Meta[s.ID].Detached || p.Meta[s.ID].ManagedRunID != run.RunID {
		t.Fatal("detached run remained in its historical Target", testMatchIDs(p), p.Meta)
	}
	for _, row := range []locationRow{{unlocated: true}, {liveOnly: true}} {
		p.chooseLocation(row)
		if !slices.Equal(testMatchIDs(p), []string{s.ID}) || !p.open() || len(p.choice.ResumeLocations) != 0 {
			t.Fatalf("headless Enter routed to a remembered Target: %+v %+v", testMatchIDs(p), p.choice)
		}
	}
	p.choice = Choice{}
	p.locations.focused = false
	if !p.dispatch(keys.Permissions) || p.choice.OwnerPID != run.PID || p.choice.OwnerStart != run.RunID || len(p.choice.ResumeLocations) != 0 {
		t.Fatalf("permissions not pinned to supervised child: %+v %s", p.choice, p.notice)
	}
}

func TestManagedMoveRequiresSharedCurrentAttachment(t *testing.T) {
	run := &broker.Info{ID: "first", Harness: "fixture", RunID: "run", Clients: []int{21, 22}}
	other := &broker.Info{ID: "second", Harness: "fixture", RunID: "other", Clients: []int{23}}
	dst := mux.Location{SessionID: "$1", WindowID: "@1"}
	only := mux.Location{SessionID: "$1", WindowID: "@2"}
	p := newTestPicker(nil, nil)
	p.Inventory = &mux.Inventory{Scope: "tmux:fixture", Complete: true, Windows: map[string]mux.LocationRecord{dst.Key(): {Location: dst}, only.Key(): {Location: only}}}
	for _, r := range []*broker.Info{run, other} {
		p.Sessions = append(p.Sessions, session.Session{Details: session.Details{ID: r.ID, Harness: r.Harness}, Managed: true, ManagedRunID: r.RunID, ManagedRun: r})
		p.Inventory.Panes = append(p.Inventory.Panes, mux.Pane{ID: r.ID, Locator: r.ID, Location: dst, SessionID: r.ID, Agent: r.Harness, Managed: true, SessionVerified: true, PID: r.Clients[0]})
	}
	p.Inventory.Panes = append(p.Inventory.Panes, mux.Pane{ID: "extra", Locator: "extra", Location: only, SessionID: run.ID, Agent: run.Harness, Managed: true, SessionVerified: true, PID: run.Clients[1]})
	picked := slices.Clone(p.Sessions)
	if targets, problem := p.managedMoveTargets(picked); problem != "" || targets[dst.Key()] != 2 || targets[only.Key()] == 2 {
		t.Fatalf("not the intersection: %v, %s", targets, problem)
	}
	for _, change := range []func(*session.Session){
		func(s *session.Session) { s.ManagedRunID = "stale" },
		func(s *session.Session) { s.Host = "peer" },
		func(s *session.Session) { s.Managed = false },
	} {
		picked[1] = p.Sessions[1]
		change(&picked[1])
		if _, problem := p.managedMoveTargets(picked); problem == "" {
			t.Fatalf("unsafe batch allowed: %+v", picked[1])
		}
	}
}

func TestRexTargetPreferredViewer(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	run := &broker.Info{ID: "chat", Harness: "fixture", RunID: "run", Clients: []int{201, 202}}
	s := session.Session{Details: session.Details{ID: run.ID, Harness: run.Harness}, Managed: true, ManagedRun: run, ManagedRunID: run.RunID}
	dst := mux.Location{Instance: "rex:server", SessionID: "session:1", Session: "Basin", WindowID: "window:2", Window: "Dock"}
	other := dst
	other.WindowID = "window:1"
	preferred := mux.Pane{ID: "block:2", Locator: "block:2", Location: dst, SessionID: s.ID, Agent: run.Harness, Managed: true, SessionVerified: true, PID: 201}
	caller := preferred
	caller.ID, caller.Locator, caller.Location, caller.PID = "block:1", "block:1", other, 202
	inv := &mux.Inventory{Scope: "rex:fixture", Origin: other, OriginPane: caller.ID, Panes: []mux.Pane{caller, preferred},
		Windows:      map[string]mux.LocationRecord{other.Key(): {Location: other}, dst.Key(): {Location: dst}},
		LiveSessions: map[string]mux.Pane{s.ID: caller}}
	u := HostUpdate{Config: config.Config{Columns: []string{"win"}}}
	u.buildRows(service.Catalog{Sessions: []session.Session{s}, Inventory: inv, Locators: map[string]string{s.ID: caller.Locator}}, false)
	p := newTestPicker(u.Sessions, u.Meta)
	p.Config, p.Targets = u.Config, u.Targets
	p.applyLocationsWithRecords(inv, nil, inv.Windows, nil)
	m := p.Meta[s.ID]
	if m.Locator != preferred.Locator || m.LocationKey != dst.Key() || m.Mux != "rex" || m.LocationPath != "Basin / Dock #2" {
		t.Fatalf("wrong displayed viewer: %+v", m)
	}
	if got := view.StripANSI(view.Row(p.Config, nil, s, m, 0)); got != "Bas… / Dock #2" {
		t.Fatalf("Target = %q", got)
	}
	typeFilter(p, "Dock #2")
	p.handle(ev{t: evEnter})
	if !slices.Equal(testMatchIDs(p), []string{s.ID}) {
		t.Fatalf("preferred Target filter: %v", testMatchIDs(p))
	}
	locationKeys(p, "L")
	l := &p.locations
	if !l.focused || l.selected.Location != dst || l.visible[l.index()].Location != dst {
		t.Fatalf("L revealed %+v: %s", l.selected, p.notice)
	}
	_, badge := l.rowParts(l.index(), 24, false)
	if !strings.Contains(view.StripANSI(badge), "#2") {
		t.Fatalf("highlighted duplicate missing badge: %q", badge)
	}
}

func TestRejectedViewerRetryAcrossRefresh(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	row := session.Session{Details: session.Details{ID: "chat", Harness: "omp"}, Managed: true, ManagedRunID: "run"}
	target := mux.Location{Instance: "rex:fixture", SessionID: "source", WindowID: "viewer"}
	p := newTestPicker([]session.Session{row}, nil)
	p.sc = &screen{rows: 24, cols: 80, events: make(chan ev, 1)}
	refresh := func(detached bool) {
		inv := &mux.Inventory{Scope: "rex:fixture", Windows: map[string]mux.LocationRecord{}}
		if !detached {
			inv.Windows[target.Key()] = mux.LocationRecord{Location: target, Agents: []string{row.ID}}
		}
		meta := view.RowMeta{Runtime: state.Runtime{State: state.Live, ManagedRunID: row.ManagedRunID}, Detached: detached}
		p.applyReindex(HostUpdate{Config: p.Config, Sessions: []session.Session{row}, Meta: map[string]view.RowMeta{row.ID: meta},
			Inventory: inv, rememberedLocations: inv.Windows, locationRevision: p.locations.revision})
	}
	const refusal = SelectionError("no connected Rex app; switch tabs manually")
	refresh(true)
	for _, detached := range []bool{true, false} {
		p.reportError("", refusal)
		refresh(detached)
		p.applyReindex(HostUpdate{Err: errors.New("inventory unavailable")})
		if !strings.Contains(p.footerLine(), refusal.Error()) || p.Meta[row.ID].Detached != detached {
			t.Fatalf("refresh hid the rejection: %q", p.footerLine())
		}
		p.sc.events <- ev{t: evEnter}
		if !p.handleInputBatch(ev{t: evEsc}) || len(p.choice.Picked) != 1 || p.choice.Picked[0].ManagedRunID != row.ManagedRunID {
			t.Fatalf("Esc redirected retry to Locations: %+v", p.choice)
		}
		p.choice = Choice{}
	}
	p.reportError("", refusal)
	if p.handle(ev{t: evEsc}) || p.locations.focused || strings.Contains(p.footerLine(), refusal.Error()) {
		t.Fatal("first Esc should only dismiss the rejection")
	}
	if p.handle(ev{t: evEsc}) || !p.locations.focused {
		t.Fatal("second Esc should focus Locations")
	}
}

func TestManagedPeerTargetsStayHostScoped(t *testing.T) {
	peer := session.Session{Details: session.Details{ID: "same", Harness: "grok"}, Host: "peer", Managed: true, ManagedRunID: "peer-generation"}
	key := session.Key(peer)
	p := newTestPicker(nil, nil)
	rt := state.Runtime{State: state.Live, ManagedRunID: peer.ManagedRunID}
	u := HostUpdate{Config: config.Default(), Sessions: []session.Session{peer}, RemoteState: map[string]state.Runtime{key: rt}, Hosts: []view.HostStatus{{Name: "peer", State: view.HostOnline}}}
	for _, id := range []string{"first", "second"} {
		l := mux.Location{Instance: "peer::mux", SessionID: "project", WindowID: id}
		u.RemoteLocations = append(u.RemoteLocations, RemoteLocation{Host: peer.Host, LocationRecord: mux.LocationRecord{Location: l, Agents: []string{key}}})
	}
	p.applyHostUpdate(u)
	for _, rec := range u.RemoteLocations {
		p.chooseLocation(locationRow{host: peer.Host, Location: rec.Location})
		if got, ok := p.cur(); !ok || session.Key(got) != key || got.ManagedRun != nil || got.ManagedRunID != rt.ManagedRunID || p.Meta[key].ManagedRunID != rt.ManagedRunID || p.choosePermissions() {
			t.Fatalf("peer state lost or treated as local: %+v %+v", got, p.Meta)
		}
	}
}
