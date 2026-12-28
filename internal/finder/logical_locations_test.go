package finder

import (
	"crypto/sha256"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

func writeClientHistory(t *testing.T, s session.Session, origins ...broker.ClientOrigin) string {
	t.Helper()
	path := axdir.StatePath("clients", fmt.Sprintf("%x.json", sha256.Sum256([]byte(s.Harness+"\x00"+s.ID))))
	h := broker.ClientRegistry{ClientCount: len(origins), LastVisit: &broker.ClientEvent{ClientOrigin: origins[0], Type: "visit", At: time.Now().Add(-time.Hour)},
		LastInteraction: &broker.ClientEvent{ClientOrigin: origins[len(origins)-1], Type: "input", At: time.Now()}}
	for _, c := range origins {
		h.Clients = append(h.Clients, broker.ClientRecord{ClientOrigin: c, PID: 78})
	}
	if err := axdir.WriteJSON(path, &h); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLogicalLocationsProjects(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	live := session.Session{Details: session.Details{ID: "live", Harness: "pi"}}
	saved := session.Session{Details: session.Details{ID: "saved", Harness: "omp"}}
	other := session.Session{Details: session.Details{ID: "other", Labels: []string{"project=lab:software2"}}}
	shell := session.Session{Details: session.Details{ID: "shell", Labels: []string{"project=lab:software"}}, NonAgent: true}
	p := newTestPicker([]session.Session{live, saved, other, shell}, map[string]view.RowMeta{live.ID: {Runtime: state.Runtime{State: state.Live}}})
	p.locations.hideClosed = true
	if err := meta.Save(saved.ID, meta.Meta{Labels: []string{"role=review"}}); err != nil {
		t.Fatal(err)
	}
	p.applyLabelEdit([]session.Session{live, saved}, "project=lab:software")
	if !p.locations.hasSidebar() || !slices.Equal(meta.Load(saved.ID).Labels, []string{"role=review", "project=lab:software"}) {
		t.Fatal("project assignment lost tags or required a mux")
	}
	chooseViewForTest(t, p, keys.GroupBy, "Project")
	if p.groupBy != "tag:project" || !slices.ContainsFunc(p.groupRows, func(g groupRow) bool { return g.label == "project=lab:software" && len(g.members) == 2 }) {
		t.Fatalf("grouping: %+v", p.groupRows)
	}
	p.groupBy = ""
	p.recompute()
	locationKeys(p, "H/lab:software")
	if p.locations.selected.label() != "lab:software" || p.summary.Sessions != 2 || p.summary.Live != 1 || slices.Contains(testMatchIDs(p), "shell") {
		t.Fatalf("project filter: %+v %v", p.locations.selected, testMatchIDs(p))
	}
	p.handle(ev{t: evEnter})
	p.applyLabelEdit([]session.Session{saved}, "project=")
	if !slices.Equal(testMatchIDs(p), []string{live.ID}) || !slices.Equal(meta.Load(saved.ID).Labels, []string{"role=review"}) {
		t.Fatalf("clearing project did not refresh membership: %v", testMatchIDs(p))
	}
}

func TestLogicalLocationsHistoryIsolation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s := session.Session{Details: session.Details{ID: "same", Harness: "pi"}}
	peer, omp := s, s
	peer.Host, omp.Harness = "box", "omp"
	web := broker.ClientOrigin{Kind: "web", ID: "abcd1111eeee"}
	origins := []broker.ClientOrigin{web}
	for _, kind := range []string{"http", "cli", "mcp", "acp", "ssh", "rpc", "tty"} {
		origins = append(origins, broker.ClientOrigin{Kind: kind, ID: "abcdef"})
	}
	origins = append(origins, broker.ClientOrigin{Kind: "tty", ID: "deadbeef", Location: "tmux:private/pane:%2/window:@1"}, broker.ClientOrigin{Kind: "cli", ID: "\x1b[31mprivate"})
	path := writeClientHistory(t, s, origins...)
	web.ID = "abcd2222eeee"
	other := writeClientHistory(t, omp, web)
	p := newTestPicker(nil, nil)
	refresh := func() {
		p.applyReindex(HostUpdate{Sessions: []session.Session{s, peer, omp}, Config: p.Config, metadataApplied: true})
	}
	refresh()
	l := &p.locations
	var labels []string
	for _, r := range l.rows {
		if r.filterLabel == "" {
			continue
		}
		labels = append(labels, r.label())
		p.chooseLocation(r)
		got, ok := p.cur()
		if !ok || len(p.matches) != 1 || got.Host != "" || (got.Harness == "omp") != strings.HasPrefix(r.label(), "2. Web") {
			t.Fatalf("crossed client, harness or host: %q %+v %v", r.label(), got, testMatchIDs(p))
		}
	}
	text := strings.Join(labels, "|")
	for _, want := range []string{"1. Web", "2. Web", "HTTP", "CLI", "MCP", "ACP", "SSH", "RPC", "Terminal", "tmux TTY"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %s: %s", want, text)
		}
	}
	footer := view.StripANSI(strings.Join(p.clientFooter(s, 42, 4), "\n"))
	if strings.ContainsAny(text, "\x1b\n") || strings.Contains(text+footer, "private") || !strings.Contains(footer, "Clients: 10") || !strings.Contains(footer, "last visit Web") || !strings.Contains(footer, "last activity CLI") {
		t.Fatalf("unsafe or incomplete history: %q %q", text, footer)
	}
	for _, file := range []string{path, other} {
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	}
	locationKeys(p, "H/HTTP")
	if len(p.matches) != 1 || !l.focused {
		t.Fatal("typing discarded the current inventory snapshot")
	}
	refresh()
	if l.hasSidebar() || l.focused || len(p.matches) != 3 || len(p.clientFooter(s, 80, 4)) != 0 {
		t.Fatal("stale history or invisible sidebar focus after last client removed")
	}
}

func TestLogicalLocationsViewerAndActionIsolation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s := session.Session{Details: session.Details{ID: "chat", Harness: "pi", Labels: []string{"project=work"}}}
	writeClientHistory(t, s, broker.ClientOrigin{Kind: "web", ID: "abcdef"})
	a, b := historyLocation("work", "first"), historyLocation("work", "second")
	a.Instance, b.Instance = "tmux::server", "rex::server"
	p := newTestPicker([]session.Session{s}, map[string]view.RowMeta{s.ID: {Runtime: state.Runtime{State: state.Live}, LocationKey: a.Key()}})
	p.confirmFn = func(string) bool { t.Fatal("filter attempted native removal"); return false }
	p.syncLogicalLocations(p.Sessions, true)
	l := &p.locations
	l.scope, l.muxFilter = "composite:fixture", "rex"
	l.live = map[string]mux.LocationRecord{a.Key(): {Location: a}, b.Key(): {Location: b}}
	l.records = l.live
	l.native = map[string]mux.Pane{s.ID: {Location: a}}
	l.otherLocal = map[string][]mux.Location{s.ID: {b}}
	l.rebuild()
	p.focusLocations()
	count := 0
	for _, r := range l.rows {
		if r.filterKey == "" {
			continue
		}
		count++
		p.chooseLocation(r)
		if _, kind := l.creation(); kind != "" || r.moveDestination() || r.IsTarget() || l.selectedLive() || !slices.Equal(testMatchIDs(p), []string{s.ID}) {
			t.Fatalf("filter missed second viewer or became a route: %+v %v", r, testMatchIDs(p))
		}
		locationKeys(p, "VcrCMRSxtD")
		if l.hasSelection() || p.choice.New || p.choice.NewArgs || len(l.selectedLocations()) != 0 || l.selected != r {
			t.Fatal("filter accepted an action", r)
		}
	}
	if count != 4 {
		t.Fatal("expected Projects, Clients and a member of each", count)
	}
	l.muxFilter = ""
	l.collapsed = map[string]bool{a.ParentKey(): true}
	l.rebuild()
	locationKeys(p, "h ")
	if l.selected.sectionHeader != "Clients" || !l.collapsed[l.selected.groupKey] {
		t.Fatalf("client parent did not fold: %+v", l.selected)
	}
	locationKeys(p, "/web")
	p.handle(ev{t: evEnter})
	p.marks[s.ID] = true
	locationKeys(p, "L")
	if !l.focused || l.selected.Location != a || !p.marks[s.ID] || l.query != "" || l.collapsed[a.ParentKey()] || !l.collapsed[locGroupKey("logical", "Clients")] {
		t.Fatalf("L failed to reveal exact Target or changed unrelated state: %+v", l.selected)
	}
	for _, target := range []mux.Location{a, b} {
		p.chooseLocation(locationRow{Location: target})
		if !slices.Equal(testMatchIDs(p), []string{s.ID}) {
			t.Fatal("viewer missing from real Target", target)
		}
	}
}
