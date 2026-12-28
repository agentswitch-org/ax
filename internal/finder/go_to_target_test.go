package finder

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestGoToTargetRevealsDisplayedViewer(t *testing.T) {
	p := mousePicker(t, "stacked")
	p.sc.rows = 16
	p.Config.Columns = []string{"title", "win"}
	p.Sessions = p.Sessions[:3]
	origin := mux.Location{Instance: "tmux::one", SessionID: "$1", Session: "work", WindowID: "@1", Window: "review"}
	dst := origin
	dst.Instance = "tmux::two"
	live := map[string]mux.LocationRecord{origin.Key(): {Location: origin}, dst.Key(): {Location: dst}}
	for i := range 20 {
		loc := dst
		loc.WindowID, loc.Window = fmt.Sprint(i), fmt.Sprintf("build-%02d", i)
		live[loc.Key()] = mux.LocationRecord{Location: loc}
	}
	l := &p.locations
	group := locGroupKey("host", "local")
	*l = locationSidebar{scope: "composite:test", groupBy: "host", hosts: []string{"local", "peer"}, muxFilter: "tmux",
		origin: origin, records: live, live: live, selected: locationRow{liveOnly: true},
		native:     map[string]mux.Pane{"0": {Location: origin}, "1": {Location: dst}, "2": {Location: origin}},
		otherLocal: map[string][]mux.Location{"2": {dst}},
		collapsed:  map[string]bool{origin.ParentKey(): true, dst.ParentKey(): true, group: true},
	}
	l.rebuild()
	p.Meta["2"] = view.RowMeta{Runtime: state.Runtime{State: state.Live}, Locator: "work:9.1", LocationKey: dst.Key()}
	p.query, p.committed, p.filterCol, p.hostFilter, p.scope = "session", mFilter, -1, "local", scopeAll
	p.recompute()
	p.cursor = p.matchIndexOf("2")
	p.marks["0"], p.selfID = true, "0"
	p.unread = map[string]time.Time{"2": time.Unix(42, 0)}
	locationKeys(p, "H")
	if !l.focused || !l.selected.liveOnly {
		t.Fatal("H should focus the current Location, not the Session's Target")
	}
	p.handle(ev{t: evEsc})
	if p.handle(ev{t: evRune, r: 'L'}) || !l.focused || l.selected.Location != dst || l.visible[l.index()].Location != dst {
		t.Fatalf("wrong Target: %+v, %s", l.selected, p.notice)
	}
	frame := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	if l.top == 0 || !strings.Contains(frame, "review") || !l.collapsed[origin.ParentKey()] || l.collapsed[dst.ParentKey()] || l.collapsed[group] {
		t.Fatalf("Target not revealed or unrelated fold lost:\n%s", frame)
	}
	if s, ok := p.cur(); !ok || s.ID != "2" || p.query != "session" || p.committed != mFilter || p.hostFilter != "local" || p.scope != scopeAll || l.muxFilter != "tmux" {
		t.Fatalf("lost Session or scope: %+v %v", s, p.matches)
	}
	if p.choice.New || len(p.choice.Picked) != 0 || p.unread["2"].IsZero() {
		t.Fatal("navigation launched, visited or acknowledged a Session")
	}
	l.rebuild()
	p.recompute()
	locationKeys(p, "l")
	if s, ok := p.cur(); !ok || s.ID != "2" || l.focused || l.selected.Location != dst {
		t.Fatal("refresh or return to Sessions changed the selection")
	}
}

func TestGoToTargetPeerAndLocalSSHViewer(t *testing.T) {
	peer := session.Session{Details: session.Details{ID: "same"}, Host: "peer"}
	key := session.Key(peer)
	p := newTestPicker([]session.Session{peer}, map[string]view.RowMeta{key: {Runtime: state.Runtime{State: state.Live}}})
	a := historyLocation("work", "review")
	b := a
	a.Instance, b.Instance = "peer::one", "peer::two"
	for _, loc := range []mux.Location{a, b} {
		p.RemoteLocations = append(p.RemoteLocations, RemoteLocation{Host: peer.Host, LocationRecord: mux.LocationRecord{Location: loc, Agents: []string{key}}})
	}
	p.syncLocationPeers()
	l := &p.locations
	l.rebuild()
	p.km = keys.Build(map[string][]string{"go_to_target": {"a"}})
	locationKeys(p, "a")
	if l.focused || l.selected != (locationRow{}) || p.notice == "" {
		t.Fatal("ambiguous peer Target picked by report order")
	}
	p.Meta[key] = view.RowMeta{LocationKey: b.Key()}
	l.query = "All Locations"
	l.filterRows()
	locationKeys(p, "a")
	if !l.focused || l.selected.host != peer.Host || l.selected.Location != b || l.query != "" {
		t.Fatalf("wrong peer Target: %+v %s", l.selected, p.notice)
	}
	locationKeys(p, "l")
	local := historyLocation("work", "review")
	l.scope = "tmux:test"
	l.records = map[string]mux.LocationRecord{local.Key(): {Location: local}}
	l.live, l.native = l.records, map[string]mux.Pane{key: {Location: local, Agent: "ssh"}}
	l.rebuild()
	p.Meta[key] = view.RowMeta{LocationKey: local.Key()}
	locationKeys(p, "a")
	if !l.focused || l.selected.remote() || l.selected.Location != local {
		t.Fatalf("lost displayed local SSH viewer: %+v", l.selected)
	}
}

func TestGoToTargetNoFallback(t *testing.T) {
	dst := historyLocation("work", "review")
	other := historyLocation("work", "other")
	for _, tc := range []string{"empty", "header", "parent", "stale", "closed", "unavailable", "out of scope", "ambiguous"} {
		t.Run(tc, func(t *testing.T) {
			p := mousePicker(t, "stacked")
			l := &p.locations
			*l = locationSidebar{scope: "tmux:test", hidden: true, collapsed: map[string]bool{dst.ParentKey(): true},
				records: map[string]mux.LocationRecord{dst.Key(): {Location: dst}, other.Key(): {Location: other}},
				native:  map[string]mux.Pane{"0": {Location: dst}},
			}
			l.live = l.records
			p.marks["1"] = true
			switch tc {
			case "empty":
				p.matches = nil
			case "header":
				p.matches = []int{-1}
			case "parent":
				l.native["0"] = mux.Pane{Location: historyLocation("work", "")}
			case "stale":
				p.Meta["0"] = view.RowMeta{LocationKey: other.Key()}
			case "closed":
				l.live = nil
			case "unavailable":
				l.unavailable = true
			case "out of scope":
				l.muxNames, l.muxFilter = []string{"rex"}, "rex"
			case "ambiguous":
				l.otherLocal = map[string][]mux.Location{"0": {other}}
			}
			l.rebuild()
			before, filter := l.selected, l.muxFilter
			if p.handle(ev{t: evRune, r: 'L'}) || p.notice == "" || !l.hidden || l.focused || l.selected != before || filter != l.muxFilter || !p.marks["1"] || !l.collapsed[dst.ParentKey()] {
				t.Fatalf("failed jump changed view or gave no feedback: %+v %q", l.selected, p.notice)
			}
		})
	}
}
