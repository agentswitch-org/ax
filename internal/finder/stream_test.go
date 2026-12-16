package finder

import (
	"slices"
	"testing"

	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestHostUpdateMergesIntoOpenPicker(t *testing.T) {
	p := newTestPicker([]session.Session{{Details: session.Details{ID: "a", Title: "alpha"}}}, map[string]view.RowMeta{})
	p.Hosts = []view.HostStatus{
		{Name: "local", State: view.HostLocal, Sessions: 1},
		{Name: "box", State: view.HostPending},
	}
	if s, ok := p.cur(); !ok || s.ID != "a" {
		t.Fatalf("cursor should start on a")
	}

	remote := session.Session{Details: session.Details{ID: "r1", Title: "remote"}, Host: "box"}
	p.applyHostUpdate(HostUpdate{
		Sessions: []session.Session{{Details: session.Details{ID: "a", Title: "alpha"}}, remote},
		Config:   p.Config,
		RemoteState: map[string]state.Runtime{
			session.Key(remote): {State: state.Live},
		},
		Hosts: []view.HostStatus{
			{Name: "local", State: view.HostLocal, Sessions: 1},
			{Name: "box", State: view.HostOnline, Sessions: 1},
		},
	})

	seen := map[string]bool{}
	for _, mi := range p.matches {
		if s, ok := p.rowSession(mi); ok {
			seen[s.ID] = true
		}
	}
	if !seen["r1"] {
		t.Fatalf("remote session r1 should appear after its host update; matches=%v", p.matches)
	}
	if s, ok := p.cur(); !ok || s.ID != "a" {
		t.Fatalf("cursor should stay on session a after a host update, got %v", s.ID)
	}
	if p.Hosts[1].State != view.HostOnline {
		t.Fatalf("roster should flip box to online, got %q", p.Hosts[1].State)
	}
	if p.RemoteState[session.Key(remote)].State != state.Live {
		t.Fatalf("owner-reported remote state should swap in")
	}
}

func TestHostUpdateWithSavedColumnPreferences(t *testing.T) {
	p := newTestPicker(nil, nil)
	p.colPrefs = []colPref{{Key: "tag:role", Visible: true, Width: 12}, {Key: "tag:team", Width: 9}}
	update := HostUpdate{
		Config:      p.Config,
		Sessions:    []session.Session{{Host: "box", Details: session.Details{ID: "one"}}},
		RemoteState: map[string]state.Runtime{"box/one": {State: state.Live}},
	}
	p.applyHostUpdate(update)
	rows := p.currentColRows()
	if view.ColumnKey(p.Config, 0) != "host" || view.ColumnKey(p.Config, 1) != "tag:role" || rows[0].key != "host" || rows[2].key != "tag:team" || rows[2].visible || rows[2].width != 9 {
		t.Fatalf("picker and editor disagree: %v, %+v", p.Config.Columns, rows)
	}
	p.colPrefs = append(p.colPrefs, colPref{Key: "host", Visible: false})
	p.applyHostUpdate(update)
	if view.ColumnIndex(p.Config, "host") >= 0 {
		t.Fatal("host update restored an explicitly hidden column")
	}
}

func TestHostUpdateClearsSkeletonWhenLocalIsEmpty(t *testing.T) {
	p := newTestPicker(nil, map[string]view.RowMeta{})
	p.loading = true

	p.applyHostUpdate(HostUpdate{
		Config: p.Config,
		Hosts: []view.HostStatus{
			{Name: "local", State: view.HostLocal},
			{Name: "dead", State: view.HostOffline},
			{Name: "box", State: view.HostPending},
		},
	})
	if !p.loading {
		t.Fatalf("an empty host update must not clear the skeleton")
	}
	if p.Hosts[1].State != view.HostOffline {
		t.Fatalf("roster should still flip the dead host to offline")
	}

	remote := session.Session{Details: session.Details{ID: "r1"}, Host: "box"}
	p.applyHostUpdate(HostUpdate{
		Sessions: []session.Session{remote},
		Config:   p.Config,
		Hosts: []view.HostStatus{
			{Name: "local", State: view.HostLocal},
			{Name: "dead", State: view.HostOffline},
			{Name: "box", State: view.HostOnline, Sessions: 1},
		},
	})
	if p.loading {
		t.Fatalf("the first host update with rows should clear the skeleton")
	}
	if s, ok := p.cur(); !ok || s.ID != "r1" {
		t.Fatalf("remote rows should be selectable, got %v", s)
	}
}

func TestKeysAcceptedWhileHostsPending(t *testing.T) {
	p := newTestPicker([]session.Session{{Details: session.Details{ID: "a"}}, {Details: session.Details{ID: "b"}}}, map[string]view.RowMeta{})
	p.Hosts = []view.HostStatus{
		{Name: "local", State: view.HostLocal, Sessions: 2},
		{Name: "box", State: view.HostPending},
	}
	if p.loading {
		t.Fatalf("picker must not be in the loading state after the local load")
	}
	p.dispatch(keys.Down)
	if s, ok := p.cur(); !ok || s.ID != "b" {
		t.Fatalf("navigation should work while a host is pending, cursor on %v", s.ID)
	}
}

func TestSlowHostUpdatePreservesLatestLocalDiscovery(t *testing.T) {
	fresh := session.Session{Details: session.Details{ID: "existing", Title: "updated locally"}}
	created := session.Session{Details: session.Details{ID: "new", Title: "created while remote was loading"}}
	p := newTestPicker([]session.Session{fresh, created}, nil)
	p.cursor = 1
	p.applyHostUpdate(HostUpdate{Config: p.Config, Sessions: []session.Session{
		{Details: session.Details{ID: "existing", Title: "old local snapshot"}},
		{Details: session.Details{ID: "remote"}, Host: "remote"},
	}})
	if len(p.Sessions) != 3 {
		t.Fatalf("host result discarded local discovery: %+v", p.Sessions)
	}
	if s, ok := sessionByKey("existing", p.Sessions); !ok || s.Title != fresh.Title {
		t.Fatalf("host result restored stale local contents: %+v", s)
	}
	if s, ok := p.cur(); !ok || s.ID != created.ID {
		t.Fatalf("host result moved selection away from new local session: %+v", s)
	}
}

func TestHostUpdateJoinsSSHAndKeepsMuseInLiveLocations(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := newTestPicker(nil, nil)
	dst := mux.Location{Instance: "server", SessionID: "$3", Session: "Lab", WindowID: "@6"}
	inv := &mux.Inventory{Scope: "tmux:test", Windows: map[string]mux.LocationRecord{dst.Key(): {Location: dst}}, Panes: []mux.Pane{{Location: dst, ID: "%2", Locator: "Lab:1.1", PID: 123, Agent: "ssh", SessionID: "box/id"}, {Location: dst, ID: "%3", Locator: "Lab:1.2", PID: 456, Agent: "muse"}}}
	p.applyLocations(inv, nil)
	p.chooseLocation(locationRow{liveOnly: true})
	p.applyHostUpdate(HostUpdate{Config: p.Config})
	if len(p.matches) != 2 {
		t.Fatal("missing foreground client before host update", p.Sessions)
	}
	s := session.Session{Host: "box", Details: session.Details{ID: "id", Harness: "codex"}}
	for range 2 {
		p.applyHostUpdate(HostUpdate{Config: p.Config, Sessions: []session.Session{s}, RemoteState: map[string]state.Runtime{"box/id": {State: state.Live}}})
		// A reindex that started before the host reply must not undo the join.
		p.applyReindex(HostUpdate{Config: p.Config, Inventory: inv, Sessions: []session.Session{}, locationRevision: p.locations.revision - 1})
		if len(p.matches) != 2 || len(p.Sessions) != 2 || p.locations.native["box/id"].ID != "%2" || p.Meta["box/id"].Locator != "Lab:1.1" {
			t.Fatal("lost or duplicated live clients", p.Sessions, p.locations.native)
		}
	}
}

func TestConfirmedEmptyRefreshRemovesUnavailableRemoteSessions(t *testing.T) {
	p := newTestPicker([]session.Session{{Details: session.Details{ID: "remote"}, Host: "remote"}}, nil)
	p.preview = []string{"stale transcript"}
	p.applyReindex(HostUpdate{Config: p.Config, Sessions: []session.Session{}, Meta: map[string]view.RowMeta{}, Hosts: []view.HostStatus{{Name: "remote", State: view.HostOffline}}})
	p.buildPreview()
	if len(p.Sessions) != 0 || len(p.matches) != 0 || len(p.preview) != 0 || p.open() {
		t.Fatalf("confirmed empty report left a stale session selectable: %+v / %v / %v", p.Sessions, p.matches, p.preview)
	}
	if p.Hosts[0].State != view.HostOffline {
		t.Fatal("lost offline host state")
	}
}

func TestLiveLocationsIncludesDetachedLiveRemotePeerSessions(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	local := session.Session{Details: session.Details{ID: "local-live", Harness: "codex"}}
	p := newTestPicker([]session.Session{local}, nil)
	dst := mux.Location{Instance: "tmux::server", SessionID: "$1", Session: "Work", WindowID: "@1"}
	inv := &mux.Inventory{
		Scope:   "composite:test",
		Windows: map[string]mux.LocationRecord{dst.Key(): {Location: dst}},
		Panes:   []mux.Pane{{Location: dst, ID: "%1", Locator: "Work:1.1", PID: 123, Agent: "codex", SessionID: "local-live"}},
	}
	p.applyLocations(inv, nil)
	p.chooseLocation(locationRow{liveOnly: true})
	p.applyHostUpdate(HostUpdate{
		Config: p.Config,
		Sessions: []session.Session{
			local,
			{Host: "worker-a", Details: session.Details{ID: "remote-live", Harness: "pi"}},
			{Host: "worker-a", Details: session.Details{ID: "remote-idle", Harness: "codex"}},
		},
		RemoteState: map[string]state.Runtime{
			"worker-a/remote-live": {State: state.Live},
			"worker-a/remote-idle": {},
		},
	})
	got := testMatchIDs(p)
	if !slices.Contains(got, "local-live") || !slices.Contains(got, "remote-live") || slices.Contains(got, "remote-idle") {
		t.Fatalf("Live Locations = %v, want local-live and remote-live only", got)
	}
}
