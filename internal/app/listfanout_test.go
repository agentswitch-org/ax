package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/agentswitch-org/ax/internal/wire"
)

type reportMux struct {
	recordingWindowMux
	panes []mux.Pane
}

func (m reportMux) Panes() []mux.Pane { return m.panes }

func TestLocalReportIncludesNativePaneState(t *testing.T) {
	id := isolatedIndex(t, "box01")
	if err := state.WriteHook(id, "blocked"); err != nil {
		t.Fatal(err)
	}
	a := App{mux: &reportMux{panes: []mux.Pane{{Tag: id, SessionID: id, Locator: "%1"}}}}
	rep := listReport(a.listView("", retention.All, false))
	if len(rep.Sessions) != 1 {
		t.Fatalf("sessions = %+v", rep.Sessions)
	}
	if s := rep.Sessions[0]; s.State != state.Live || s.Waiting != "input" || s.Activity != state.Idle {
		t.Fatalf("native blocked pane state = %+v", s)
	}
}

func stubFetchHost(t *testing.T, fn func(config.Host) ([]session.Session, map[string]state.Runtime, string)) {
	t.Helper()
	orig := fetchHostFn
	fetchHostFn = fn
	t.Cleanup(func() { fetchHostFn = orig })
}

func isolatedIndex(t *testing.T, host string) (localID string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", home)

	localID = "00000000-0000-0000-0000-0000000000ab"
	proj := filepath.Join(home, ".claude", "projects", "proj")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, localID+".jsonl"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(home, "config.toml")
	body := "[[host]]\nname = \"" + host + "\"\ntransport = \"ssh " + host + "\"\n"
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", cfgPath)
	return localID
}

func TestListDefaultDoesNotFanOut(t *testing.T) {
	isolatedIndex(t, "box01")
	calls := 0
	stubFetchHost(t, func(config.Host) ([]session.Session, map[string]state.Runtime, string) {
		calls++
		return nil, nil, view.HostOnline
	})

	captureStdout(t, func() { App{mux: inactiveMux{}}.List(nil) })
	captureStdout(t, func() { App{mux: inactiveMux{}}.List([]string{"--json"}) })

	if calls != 0 {
		t.Fatalf("default list fanned out to a host %d time(s); it must stay local-only", calls)
	}
}

func TestFederatedHostsMergeAndOfflineDegrade(t *testing.T) {
	stubFetchHost(t, func(h config.Host) ([]session.Session, map[string]state.Runtime, string) {
		if h.Name == "box01" {
			return []session.Session{{Details: session.Details{ID: "abc"}, Host: "box01"}},
				map[string]state.Runtime{"box01/abc": {State: state.Live}}, view.HostOnline
		}
		return nil, nil, view.HostOffline
	})

	remote, rt := federatedHostsWithFilter([]config.Host{{Name: "box01"}, {Name: "dead"}}, retention.ActiveOnly)
	if len(remote) != 1 {
		t.Fatalf("only the online host should contribute sessions, got %d", len(remote))
	}
	if got := session.Key(remote[0]); got != "box01/abc" {
		t.Fatalf("remote row not host-qualified, key = %q", got)
	}
	if rt["box01/abc"].State != state.Live {
		t.Fatalf("online host runtime state should merge, got %+v", rt)
	}
}

func TestListFederatedJSONMerges(t *testing.T) {
	localID := isolatedIndex(t, "box01")
	stubFetchHost(t, func(config.Host) ([]session.Session, map[string]state.Runtime, string) {
		return []session.Session{{Details: session.Details{ID: "abc", Harness: "claude"}, Host: "box01"}},
			map[string]state.Runtime{"box01/abc": {State: state.Live}}, view.HostOnline
	})

	out := captureStdout(t, func() {
		App{mux: inactiveMux{}}.List([]string{"--federated", "--json"})
	})
	var rep wire.Report
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("federated --json is not a wire.Report: %v\n%s", err, out)
	}
	ids := map[string]bool{}
	for _, s := range rep.Sessions {
		ids[s.ID] = true
	}
	if !ids[localID] {
		t.Fatalf("local session %q dropped from federated report, got ids %v", localID, ids)
	}
	if !ids["box01/abc"] {
		t.Fatalf("remote row not present host-qualified, got ids %v", ids)
	}
	if len(rep.Sessions) != 2 {
		t.Fatalf("federated report should be local + one remote, got %d rows", len(rep.Sessions))
	}
}

func TestListFederatedJSONOfflineHostKeepsLocal(t *testing.T) {
	localID := isolatedIndex(t, "box01")
	stubFetchHost(t, func(config.Host) ([]session.Session, map[string]state.Runtime, string) {
		return nil, nil, view.HostOffline
	})

	out := captureStdout(t, func() {
		App{mux: inactiveMux{}}.List([]string{"--federated", "--json"})
	})
	var rep wire.Report
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("federated --json is not a wire.Report: %v\n%s", err, out)
	}
	if len(rep.Sessions) != 1 || rep.Sessions[0].ID != localID {
		t.Fatalf("offline host should leave exactly the local row, got %+v", rep.Sessions)
	}
}

func TestListJSONStaysNonRecursive(t *testing.T) {
	isolatedIndex(t, "box01")
	calls := 0
	stubFetchHost(t, func(config.Host) ([]session.Session, map[string]state.Runtime, string) {
		calls++
		return nil, nil, view.HostOnline
	})

	out := captureStdout(t, func() { App{mux: inactiveMux{}}.List([]string{"--json"}) })
	if calls != 0 {
		t.Fatalf("list --json fanned out %d time(s); the self-report must stay non-recursive", calls)
	}
	if !strings.Contains(out, "\"schema_version\"") {
		t.Fatalf("list --json did not emit a wire.Report:\n%s", out)
	}
}

func TestListJSONCarriesRetentionFields(t *testing.T) {
	localID := isolatedIndex(t, "box01")
	archivedAt := time.Date(2026, 7, 5, 12, 0, 0, 0, time.UTC)
	if err := meta.Save(localID, meta.Meta{Archived: true, ArchivedAt: archivedAt}); err != nil {
		t.Fatal(err)
	}

	out := captureStdout(t, func() { App{mux: inactiveMux{}}.List([]string{"--json"}) })
	var hidden wire.Report
	if err := json.Unmarshal([]byte(out), &hidden); err != nil {
		t.Fatalf("list --json is not a wire.Report: %v\n%s", err, out)
	}
	if len(hidden.Sessions) != 0 {
		t.Fatalf("default list --json should hide archived rows, got %+v", hidden.Sessions)
	}

	out = captureStdout(t, func() { App{mux: inactiveMux{}}.List([]string{"--json", "--all"}) })
	var rep wire.Report
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("list --json --all is not a wire.Report: %v\n%s", err, out)
	}
	if rep.SchemaVersion != wire.SchemaVersion || len(rep.Sessions) != 1 {
		t.Fatalf("report shape = v%d/%d sessions", rep.SchemaVersion, len(rep.Sessions))
	}
	got := rep.Sessions[0]
	if got.Lifecycle != state.LifecycleDormant || !got.Archived || got.Ephemeral || !got.ArchivedAt.Equal(archivedAt) {
		t.Fatalf("retention fields not carried: %+v", got)
	}
}

func TestFederatedHostsHideArchivedByDefault(t *testing.T) {
	stubFetchHost(t, func(h config.Host) ([]session.Session, map[string]state.Runtime, string) {
		ss := []session.Session{
			{Details: session.Details{ID: "active"}, Host: h.Name},
			{Details: session.Details{ID: "archived", Archived: true}, Host: h.Name},
		}
		rt := map[string]state.Runtime{
			h.Name + "/active":   {},
			h.Name + "/archived": {},
		}
		return ss, rt, view.HostOnline
	})

	ss, _ := federatedHostsWithFilter([]config.Host{{Name: "box01"}}, retention.ActiveOnly)
	if len(ss) != 1 || ss[0].ID != "active" {
		t.Fatalf("default federatedHosts should hide archived rows, got %+v", ss)
	}
	ss, _ = federatedHostsWithFilter([]config.Host{{Name: "box01"}}, retention.All)
	if len(ss) != 2 {
		t.Fatalf("--all federated host filter should include archived rows, got %+v", ss)
	}
}

func TestRemoteLastOpenedUsesNativeReportAndClientFocus(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const id = "11111111-2222-4333-8444-555555555555"
	opened := time.Date(2026, 7, 5, 12, 0, 0, 0, time.UTC)
	remote := session.Session{Details: session.Details{ID: id}, LastOpened: opened}
	data, err := json.Marshal(toWire(remote, state.Runtime{}))
	if err != nil {
		t.Fatal(err)
	}
	var row wire.Session
	if err := json.Unmarshal(data, &row); err != nil {
		t.Fatal(err)
	}
	if got := fromWire(row, "remote"); !got.LastOpened.Equal(opened) {
		t.Fatalf("remote native opening missing: %+v", got)
	}
	focus := opened.Add(time.Minute)
	if err := meta.SaveOpened("remote/"+id, focus); err != nil {
		t.Fatal(err)
	}
	if got := fromWire(row, "remote"); !got.LastOpened.Equal(focus) {
		t.Fatalf("newer client focus replaced by older remote opening: %+v", got)
	}
	row.LastOpened = focus.Add(time.Minute)
	if got := fromWire(row, "remote"); !got.LastOpened.Equal(row.LastOpened) {
		t.Fatalf("newer remote opening was hidden by older client focus: %+v", got)
	}
	row.LastOpened = time.Time{}
	if got := fromWire(row, "remote"); !got.LastOpened.Equal(focus) {
		t.Fatalf("older server without timestamp lost client focus: %+v", got)
	}
	if got := fromWire(row, "other"); !got.LastOpened.IsZero() {
		t.Fatalf("unknown remote opening inherited another host's timestamp: %+v", got)
	}
}

func TestListReportNativeTernTarget(t *testing.T) {
	loc := mux.Location{Instance: "tern::tern:window", SessionID: "1", WindowID: "2"}
	pane := mux.Pane{ID: loc.Instance + "-3", Location: loc, Cmd: "agy"}
	const id = "pane-0123456789abcdef01234567"
	rep := listReport(finder.View{
		Inventory: &mux.Inventory{
			Scope: "composite:tern,tmux", Panes: []mux.Pane{pane},
			Windows:      map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
			LiveSessions: map[string]mux.Pane{id: pane},
		},
		Sessions: []session.Session{{Details: session.Details{ID: id, Harness: "agy"}, LivePane: pane.ID}},
	})
	if len(rep.Locations) != 1 || rep.Locations[0].Mux != "tern" || len(rep.Locations[0].Agents) != 1 || rep.Locations[0].Agents[0] != id {
		t.Fatalf("native Tern pane detached from SSH report: %+v", rep.Locations)
	}
}

func TestListReportExportsLocalLocationsOnly(t *testing.T) {
	loc := mux.Location{
		Instance:  "tmux::default",
		SessionID: "$1",
		Session:   "work",
		WindowID:  "@2",
		Window:    "editor",
	}
	inv := &mux.Inventory{
		Scope: "composite:tmux,herdr-app",
		Windows: map[string]mux.LocationRecord{
			loc.Key(): {
				Location: loc,
				Agents:   []string{"local-1", "other-peer/forwarded-2"},
				Dirs:     []string{t.TempDir()},
			},
		},
		Panes: []mux.Pane{
			{Location: loc, ID: "%1", SessionID: "local-1"},
		},
	}
	rep := listReport(finder.View{
		Inventory: inv,
		Sessions:  []session.Session{{Details: session.Details{ID: "local-1", Harness: "claude"}}},
		Meta:      map[string]view.RowMeta{},
	})
	if len(rep.ActiveMuxes) != 1 || rep.ActiveMuxes[0] != "tmux" {
		t.Fatalf("ActiveMuxes = %v, want [tmux]", rep.ActiveMuxes)
	}
	if len(rep.Locations) != 1 {
		t.Fatalf("Locations len = %d, want 1", len(rep.Locations))
	}
	if len(rep.Locations[0].Agents) != 1 || rep.Locations[0].Agents[0] != "local-1" {
		t.Fatalf("Locations[0].Agents = %v, want [local-1] (must strip forwarded peer IDs)", rep.Locations[0].Agents)
	}
}
