package finder

import (
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/uistate"
	"github.com/agentswitch-org/ax/internal/view"
)

func multiHostMultiMuxPicker(t *testing.T) *picker {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	out, err := os.CreateTemp(t.TempDir(), "terminal")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { out.Close() })

	now := time.Now()
	tmuxLoc := mux.Location{Instance: "tmux::1:1", SessionID: "$1", Session: "dev", WindowID: "@1", Window: "api"}
	herdrLoc := mux.Location{Instance: "herdr-app::core", SessionID: "sp1", Session: "studio", WindowID: "tab1", Window: "ui"}
	remoteLoc := mux.Location{Instance: "worker-a::tmux", SessionID: "$2", Session: "lab", WindowID: "@2", Window: "agent"}

	p := newTestPicker([]session.Session{
		{Details: session.Details{ID: "s0", Name: "alpha", Harness: "claude", Dir: "/src/api", Last: now}},
		{Details: session.Details{ID: "s1", Name: "bravo", Harness: "codex", Dir: "/src/ui", Last: now.Add(-time.Minute)}},
		{Details: session.Details{ID: "r1", Name: "charlie", Harness: "pi", Dir: "/srv/lab", Last: now.Add(-2 * time.Minute)}, Host: "worker-a"},
	}, map[string]view.RowMeta{
		"s0":          {Runtime: state.Runtime{State: state.Live, Activity: state.Working}, Locator: "dev:1"},
		"s1":          {Runtime: state.Runtime{State: state.Live}, Locator: "studio:1"},
		"worker-a/r1": {Runtime: state.Runtime{State: state.Live}, Locator: "lab:1"},
	})
	p.Config.DefaultLocation = "all"
	p.sc = &screen{out: out, rows: 24, cols: 140, events: make(chan ev, 64)}
	p.hostMux = "tmux"
	p.Hosts = []view.HostStatus{
		{Name: "local", State: view.HostLocal, Sessions: 2},
		{Name: "worker-a", State: view.HostOnline, Sessions: 1},
		{Name: "worker-b", State: view.HostOnline, Sessions: 0},
	}
	p.RemoteLocations = []RemoteLocation{
		{
			LocationRecord: mux.LocationRecord{
				Location: remoteLoc,
				Agents:   []string{"worker-a/r1"},
				Latest:   []string{"worker-a/r1"},
			},
			Host: "worker-a",
		},
	}
	inv := &mux.Inventory{
		Scope: "composite:herdr-app+tmux",
		Windows: map[string]mux.LocationRecord{
			tmuxLoc.Key():  {Location: tmuxLoc, Agents: []string{"s0"}, Latest: []string{"s0"}},
			herdrLoc.Key(): {Location: herdrLoc, Agents: []string{"s1"}, Latest: []string{"s1"}},
		},
		LiveSessions: map[string]mux.Pane{
			"s0": {ID: "%1", Location: tmuxLoc, SessionID: "s0"},
			"s1": {ID: "tab1", Location: herdrLoc, SessionID: "s1"},
		},
	}
	p.syncLocationPeers()
	p.applyLocations(inv, nil)
	p.recompute()
	return p
}

func runPopupEvs(t *testing.T, p *picker, open ev, input ...ev) string {
	t.Helper()
	p.sc.lastFrame = nil
	for len(p.sc.events) > 0 {
		<-p.sc.events
	}
	for _, e := range input {
		p.sc.events <- e
	}
	p.sc.events <- ev{t: evCtrlC} // guard against hangs if popup fails to close
	if p.handle(open) {
		t.Fatalf("opening %+v closed the picker", open)
	}
	if len(p.sc.events) != 1 {
		t.Fatalf("popup did not consume expected events: remaining=%d", len(p.sc.events))
	}
	<-p.sc.events
	return view.StripANSI(strings.Join(p.sc.lastFrame, "\n"))
}

func TestCycleViewHostAndMuxPopupsInSessionsAndLocations(t *testing.T) {
	for _, locFocused := range []bool{false, true} {
		name := "sessions"
		if locFocused {
			name = "locations"
		}
		t.Run(name, func(t *testing.T) {
			p := multiHostMultiMuxPicker(t)
			p.locations.focused = locFocused

			// Host (m): preview local, then worker-a. Only Enter applies the preview.
			frame := runPopupEvs(t, p, ev{t: evRune, r: 'm'}, ev{t: evRune, r: 'm'}, ev{t: evEnter})
			for _, want := range []string{"Host", "› worker-a", "m cycle", "i search", "Esc cancel"} {
				if !strings.Contains(frame, want) {
					t.Fatalf("Host popup missing %q:\n%s", want, frame)
				}
			}
			if p.hostFilter != "worker-a" || p.locations.hostFilter != "worker-a" {
				t.Fatalf("Host not synchronized: picker=%q loc=%q", p.hostFilter, p.locations.hostFilter)
			}

			// Host (m): i enters INSERT fuzzy search, Esc returns to NORMAL keeping query, Enter confirms.
			frame = runPopupEvs(t, p, ev{t: evRune, r: 'm'},
				ev{t: evRune, r: 'i'}, ev{t: evRune, r: 'l'}, ev{t: evRune, r: 'o'}, ev{t: evRune, r: 'c'},
				ev{t: evEsc}, ev{t: evEnter})
			if !strings.Contains(frame, "❯ loc") || p.hostFilter != "local" || p.locations.hostFilter != "local" {
				t.Fatalf("Host INSERT search failed: filter=%q loc=%q\n%s", p.hostFilter, p.locations.hostFilter, frame)
			}

			// Host (m): j/k navigation in Normal mode + Enter confirms, and Ctrl-C leaves live state untouched.
			p.marks["s0"] = true
			origHost := p.hostFilter
			origLocRows := slices.Clone(p.locations.rows)
			origLocVisible := slices.Clone(p.locations.visible)
			runPopupEvs(t, p, ev{t: evRune, r: 'm'}, ev{t: evRune, r: 'j'}, ev{t: evCtrlC})
			if p.hostFilter != origHost || p.locations.hostFilter != origHost || !p.marks["s0"] {
				t.Fatalf("Host Ctrl-C mutated live picker: host=%q locHost=%q marks=%v", p.hostFilter, p.locations.hostFilter, p.marks)
			}
			if !slices.Equal(p.locations.rows, origLocRows) || !slices.Equal(p.locations.visible, origLocVisible) {
				t.Fatal("Host Ctrl-C mutated live locations rows/visible")
			}

			// Reset host filter to All via g + Enter.
			runPopupEvs(t, p, ev{t: evRune, r: 'm'}, ev{t: evRune, r: 'g'}, ev{t: evEnter})
			if p.hostFilter != "" || p.locations.hostFilter != "" {
				t.Fatalf("Host g+Enter did not select All: host=%q loc=%q", p.hostFilter, p.locations.hostFilter)
			}

			// Mux (X): first press cycles All -> herdr-app, repeat X -> tmux, Enter confirms.
			frame = runPopupEvs(t, p, ev{t: evRune, r: 'X'}, ev{t: evRune, r: 'X'}, ev{t: evEnter})
			for _, want := range []string{"Client", "› tmux", "X cycle", "i search"} {
				if !strings.Contains(frame, want) {
					t.Fatalf("Mux popup missing %q:\n%s", want, frame)
				}
			}
			if p.locations.muxFilter != "tmux" || !strings.Contains(p.flashText, "Client: tmux") {
				t.Fatalf("Mux confirm failed: filter=%q flash=%q", p.locations.muxFilter, p.flashText)
			}

			// Mux (X): Ctrl-C must NOT leak cleared marks, location marks, or rebuilt location rows!
			p.marks["s0"] = true
			p.locations.marks = map[string]bool{"keep-me": true}
			p.locations.collapsed = map[string]bool{"fold-me": true}
			origMux := p.locations.muxFilter
			origSel := p.locations.selected
			origAgents := maps.Clone(p.locations.agents)
			runPopupEvs(t, p, ev{t: evRune, r: 'X'}, ev{t: evRune, r: 'k'}, ev{t: evCtrlC})
			if p.locations.muxFilter != origMux || p.locations.selected != origSel {
				t.Fatalf("Mux Ctrl-C leaked filter/selection: mux=%q sel=%+v", p.locations.muxFilter, p.locations.selected)
			}
			if !p.marks["s0"] || !p.locations.marks["keep-me"] || !p.locations.collapsed["fold-me"] {
				t.Fatalf("Mux Ctrl-C leaked map mutations: marks=%v locMarks=%v locCollapsed=%v", p.marks, p.locations.marks, p.locations.collapsed)
			}
			if !maps.Equal(p.locations.agents, origAgents) {
				t.Fatalf("Mux Ctrl-C leaked agents map: got=%v want=%v", p.locations.agents, origAgents)
			}

			// Mux (X): i fuzzy search for "herdr", Esc to Normal, Enter confirms.
			runPopupEvs(t, p, ev{t: evRune, r: 'X'},
				ev{t: evRune, r: 'i'}, ev{t: evRune, r: 'h'}, ev{t: evRune, r: 'e'}, ev{t: evRune, r: 'r'},
				ev{t: evEsc}, ev{t: evEnter})
			if p.locations.muxFilter != "herdr-app" {
				t.Fatalf("Mux fuzzy search got %q, want herdr-app", p.locations.muxFilter)
			}
		})
	}
}

func historyPeerPicker(t *testing.T) *picker {
	t.Helper()
	p := multiHostMultiMuxPicker(t)
	p.Sessions = append(p.Sessions,
		session.Session{Host: "worker-b", Details: session.Details{ID: "saved", Name: "alpha saved"}},
		session.Session{Host: "worker-b", Details: session.Details{ID: "other", Name: "bravo"}},
		session.Session{Host: "worker-b", Details: session.Details{ID: "child", Name: "alpha child", Labels: []string{"ax.parent=saved"}}},
		session.Session{Host: "worker-b", Details: session.Details{ID: "old", Name: "alpha old", Archived: true}},
	)
	p.Hosts[2].Sessions = 4
	p.syncLocationPeers()
	p.scope, p.archive = scopeMain, retention.ActiveOnly
	p.locations.hideClosed = true
	p.locations.rebuild()
	p.chooseLocation(locationRow{liveOnly: true})
	return p
}

func TestRemoteHostHistoryFromBothLists(t *testing.T) {
	for _, focus := range []string{"Sessions", "Locations"} {
		t.Run(focus, func(t *testing.T) {
			p := historyPeerPicker(t)
			l := &p.locations
			l.focused = focus == "Locations"
			if got := testMatchIDs(p); !slices.Equal(got, []string{"s0", "s1", "r1"}) {
				t.Fatalf("Live Locations leaked history: %v", got)
			}
			l.muxFilter = "tmux"
			if l.focused {
				l.query = "api"
			}
			l.rebuild()
			p.query, p.committed, p.filterKey = "alpha", mFilter, filterAllKey
			p.recompute()
			p.marks["s0"] = true
			before, ref := l.selected, p.cursorRef()
			host := ev{t: evRune, r: 'm'}
			runPopupEvs(t, p, host, host, host, ev{t: evEsc})
			if l.focused != (focus == "Locations") || l.selected != before || p.cursorRef() != ref || !p.marks["s0"] ||
				p.hostFilter != "" || l.hostFilter != "" || l.muxFilter != "tmux" || l.focused && l.query != "api" || p.query != "alpha" {
				t.Fatal("Esc changed picker selection or filters")
			}
			// Explicit local and All keep a compatible Location and Mux.
			runPopupEvs(t, p, host, ev{t: evEnter})
			runPopupEvs(t, p, host, ev{t: evRune, r: 'g'}, ev{t: evEnter})
			if l.selected != before || l.muxFilter != "tmux" || p.hostFilter != "" {
				t.Fatal("local or All reset the Location")
			}
			runPopupEvs(t, p, host, ev{t: evRune, r: 'G'}, ev{t: evEnter})
			if p.hostFilter != "worker-b" || l.hostFilter != p.hostFilter || l.selected != (locationRow{}) || l.muxFilter != "" || l.query != "" ||
				p.query != "alpha" || p.committed != mFilter || !strings.Contains(view.StripANSI(p.hostControlSegment()), "worker-b 4") {
				t.Fatalf("remote context: %q %+v %q %q", p.hostFilter, l.selected, l.muxFilter, p.query)
			}
			if l.focused {
				p.handle(ev{t: evEnter})
			}
			if l.focused || p.hostFilter != "worker-b" || l.hostFilter != p.hostFilter {
				t.Fatal("entering Sessions lost the peer filter")
			}
			check := func(label, want string) {
				t.Helper()
				got := testMatchIDs(p)
				slices.Sort(got)
				if p.stateLabel() != label || strings.Join(got, " ") != want || p.summary.Sessions != len(got) || p.summary.Live != 0 {
					t.Fatalf("want %s: %s, got %s: %v %+v", label, want, p.stateLabel(), got, p.summary)
				}
			}
			check("Top-level", "saved")
			runPopupEvs(t, p, ev{t: evRune, r: 't'}, ev{t: evRune, r: 'G'}, ev{t: evEnter})
			check("Archived", "old")
			runPopupEvs(t, p, host, ev{t: evRune, r: 'G'}, ev{t: evEnter})
			check("Archived", "old")
			chooseViewForTest(t, p, keys.Scope, "All + subagents")
			check("All + subagents", "child saved")
			p.applyHostUpdate(HostUpdate{Config: p.Config, Hosts: p.Hosts, Sessions: p.Sessions})
			check("All + subagents", "child saved")
		})
	}
}

func TestHistoryOnlyHostGroupTracksTargets(t *testing.T) {
	p := historyPeerPicker(t)
	l := &p.locations
	l.focused = true
	runPopupEvs(t, p, ev{t: evRune, r: 'b'}, ev{t: evEnter})
	find := func(host string, target bool) locationRow {
		t.Helper()
		for _, row := range l.visible {
			if target && row.host == host && row.IsTarget() || !target && row.sectionHeader == host {
				return row
			}
		}
		t.Fatalf("missing %s target=%v in %+v", host, target, l.visible)
		return locationRow{}
	}
	header := find("worker-b", false)
	p.chooseLocation(header)
	if _, kind := l.creation(); kind != "" || header.moveDestination() || l.foldHint() != "" || l.groupCounts[header.groupKey] != 0 {
		t.Fatal("history-only peer advertised a destination or children")
	}
	p.handle(ev{t: evRune, r: ' '})
	if l.collapsed[header.groupKey] || !slices.Equal(testMatchIDs(p), []string{"saved", "other"}) {
		t.Fatalf("history-only peer folded or leaked Sessions: %v", testMatchIDs(p))
	}
	p.handle(ev{t: evEnter})
	if l.focused || p.stateLabel() != "Top-level" || !slices.Equal(testMatchIDs(p), []string{"saved", "other"}) {
		t.Fatalf("Enter on history-only host revealed hidden or unrelated rows: %v", testMatchIDs(p))
	}
	l.focused = true
	loc := mux.Location{Instance: "worker-b::tmux", SessionID: "$1", Session: "proj", WindowID: "@1", Window: "build"}
	update := HostUpdate{Config: p.Config, Sessions: p.Sessions, Hosts: p.Hosts, RemoteLocations: []RemoteLocation{
		{Host: "worker-b", LocationRecord: mux.LocationRecord{Location: loc, Agents: []string{"worker-b/saved"}}},
	}, RemoteState: map[string]state.Runtime{"worker-b/saved": {State: state.Live}}}
	p.applyHostUpdate(update)
	if l.selected != header || l.foldHint() != "collapse" || p.summary.Sessions != 2 {
		t.Fatalf("host with a Target lost history or selection: %+v %v", l.selected, testMatchIDs(p))
	}
	p.chooseLocation(find("worker-b", true))
	if got := testMatchIDs(p); !slices.Equal(got, []string{"saved"}) {
		t.Fatalf("real Target included unrelated history: %v", got)
	}
	p.chooseLocation(header)
	p.handle(ev{t: evEnter})
	if !l.focused || !l.collapsed[header.groupKey] {
		t.Fatal("Enter should fold a host with children")
	}
	update.RemoteLocations, update.RemoteState = nil, nil
	p.applyHostUpdate(update)
	if l.selected != header || l.foldHint() != "" || p.summary.Sessions != 2 {
		t.Fatal("last Target disappearing lost the peer filter")
	}
	p.handle(ev{t: evRight})
	if l.focused {
		t.Fatal("obsolete fold prevented focusing Sessions")
	}
	update.Hosts[2].Sessions = 0
	update.Sessions = update.Sessions[:3]
	p.applyHostUpdate(update)
	if len(p.matches) != 0 {
		t.Fatalf("empty peer refresh exposed unrelated Sessions: %v", testMatchIDs(p))
	}
}

func TestHiddenWorkerKeepsTargetAndAlert(t *testing.T) {
	p := multiHostMultiMuxPicker(t)
	p.Sessions[0].Labels = []string{"ax.parent=s1"}
	p.Meta["s0"] = view.RowMeta{Runtime: state.Runtime{State: state.Live, Waiting: "input"}}
	p.unread = map[string]time.Time{"s0": time.Unix(10, 0)}
	row := locationRow{Location: p.Inventory.LiveSessions["s0"].Location}
	for _, scope := range []scopeMode{scopeMain, scopeLive} {
		p.scope, p.locations.focused = scope, true
		p.chooseLocation(row)
		if p.summary.Sessions != 0 || p.locationEnterAction() != enterSessions || p.attention != 1 || p.locations.activityDot(row) == "" {
			t.Fatalf("%s lost hidden worker or alert: %+v, action=%s, alerts=%d", p.stateLabel(), p.summary, p.locationEnterAction(), p.attention)
		}
		if p.handle(ev{t: evEnter}) || p.locations.focused || p.locations.selected != row || p.stateLabel() != "All + subagents" {
			t.Fatalf("Enter did not reveal Sessions in the selected Target: %s, %+v", p.stateLabel(), p.locations.selected)
		}
		if cur, ok := p.cur(); !ok || cur.ID != "s0" || len(p.choice.Picked) != 0 || p.attention != 1 {
			t.Fatalf("Enter should reveal, not open or acknowledge, the worker: %+v", cur)
		}
	}
	p.cycleNavControl("needs_you")
	if got := testMatchIDs(p); !slices.Equal(got, []string{"s0"}) {
		t.Fatalf("alert did not show worker: %v", got)
	}
}

func TestCycleViewLocationGroupAndStateAndSingleOptionFlashes(t *testing.T) {
	p := multiHostMultiMuxPicker(t)
	p.locations.focused = true

	// Location Group (b): cycles None -> Host -> Client via cycleView; Ctrl-C does not persist or mutate.
	p.locations.collapsed = map[string]bool{"keep": true}
	origRows := slices.Clone(p.locations.rows)
	runPopupEvs(t, p, ev{t: evRune, r: 'b'}, ev{t: evRune, r: 'b'}, ev{t: evCtrlC})
	if p.locations.groupBy != "" || loadPrefs().locationsGroupBy() != "" || !p.locations.collapsed["keep"] || !slices.Equal(p.locations.rows, origRows) {
		t.Fatalf("Location Group Ctrl-C leaked state: groupBy=%q prefs=%q collapsed=%v", p.locations.groupBy, loadPrefs().locationsGroupBy(), p.locations.collapsed)
	}

	// Location Group (b): open, press 'i', search "cli", Esc to Normal, Enter confirms & persists.
	frame := runPopupEvs(t, p, ev{t: evRune, r: 'b'},
		ev{t: evRune, r: 'i'}, ev{t: evRune, r: 'c'}, ev{t: evRune, r: 'l'}, ev{t: evRune, r: 'i'},
		ev{t: evEsc}, ev{t: evEnter})
	if !strings.Contains(frame, "Group Locations") || !strings.Contains(frame, "Client") || p.locations.groupBy != "mux" || loadPrefs().locationsGroupBy() != "mux" {
		t.Fatalf("Location Group fuzzy search failed: groupBy=%q prefs=%q\n%s", p.locations.groupBy, loadPrefs().locationsGroupBy(), frame)
	}

	// Clicking Location Group header pill opens cycleView and cycles Client -> None on Esc.
	g := p.geometry()
	_, _, start, end := p.locations.toolbarGroupLayout(g.header.x - 2)
	if start < 0 || end <= start {
		t.Fatalf("expected visible Location Group pill, got start=%d end=%d", start, end)
	}
	p.sc.events <- ev{t: evEsc}
	click(p, start+1, 1)
	if p.locations.groupBy != "" || loadPrefs().locationsGroupBy() != "" {
		t.Fatalf("Location Group pill click did not cycle via popup: groupBy=%q", p.locations.groupBy)
	}

	// Non-t State/Archive binding works from Locations focus via cycleView while default 't' keeps createLocation.
	p.km = keys.Build(map[string][]string{"archive": {"A"}})
	p.scope, p.archive = scopeMain, retention.ActiveOnly
	runPopupEvs(t, p, ev{t: evRune, r: 'A'}, ev{t: evRune, r: 'G'}, ev{t: evEnter})
	if p.stateLabel() != "Archived" || !p.locations.focused {
		t.Fatalf("Location archive/state popup failed: state=%q focused=%v", p.stateLabel(), p.locations.focused)
	}

	// Single host flashes clearly and does NOT open a 1-item popup.
	p.Hosts = []view.HostStatus{{Name: "local", State: view.HostLocal}}
	p.hostFilter = "stale"
	p.locations.hostFilter = "stale"
	p.handle(ev{t: evRune, r: 'm'})
	if p.hostFilter != "" || p.locations.hostFilter != "" || !strings.Contains(p.flashText, "Only one host active (local)") {
		t.Fatalf("single host did not clear & flash: host=%q locHost=%q flash=%q", p.hostFilter, p.locations.hostFilter, p.flashText)
	}

	// Single mux flashes clearly and does NOT open a 1-item popup.
	p.locations.muxNames = []string{"tmux"}
	p.locations.live = map[string]mux.LocationRecord{}
	p.locations.records = map[string]mux.LocationRecord{}
	p.locations.muxFilter = "stale"
	p.handle(ev{t: evRune, r: 'X'})
	if p.locations.muxFilter != "" || !strings.Contains(p.flashText, "Only one Client active (tmux)") {
		t.Fatalf("single mux did not clear & flash: mux=%q flash=%q", p.locations.muxFilter, p.flashText)
	}
}

func TestCycleViewHoldToScrollJKAndKittyRepeats(t *testing.T) {
	t.Run("tsp hold j and k inside cycleView", func(t *testing.T) {
		p := multiHostMultiMuxPicker(t)
		p.sc.tsp = true
		p.scope, p.archive = scopeMain, retention.ActiveOnly

		// Open State popup: cycles All -> Live (index 1).
		// Hold j via TSP evHold ON -> moves to index 2 (Needs you) immediately,
		// timer fires at least once to move further down, then OFF + Enter confirms.
		done := make(chan struct{})
		go func() {
			defer close(done)
			p.handle(ev{t: evRune, r: 't'})
		}()

		p.sc.events <- ev{t: evHold, r: 'j', holdOn: true}
		time.Sleep(holdRepeatInterval*2 + 25*time.Millisecond)
		p.sc.events <- ev{t: evHold, r: 'j', holdOn: false}
		// Ensure insert mode ignores TSP hold without altering filter or cursor.
		p.sc.events <- ev{t: evRune, r: 'i'}
		p.sc.events <- ev{t: evHold, r: 'k', holdOn: true}
		p.sc.events <- ev{t: evHold, r: 'k', holdOn: false}
		p.sc.events <- ev{t: evEsc}
		p.sc.events <- ev{t: evEnter}

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("cycleView with TSP hold did not exit")
		}
		// Started at Live (1), immediate hold j -> Needs you (2), >=1 timer tick -> Working (3) or deeper.
		gotIdx := slices.IndexFunc(stateChoices, func(c stateChoice) bool { return c.label == p.stateLabel() })
		if gotIdx < 3 {
			t.Fatalf("TSP hold j in cycleView did not repeat past Needs you: state=%q (idx %d)", p.stateLabel(), gotIdx)
		}
	})

	t.Run("kitty repeat sequences inside cycleView", func(t *testing.T) {
		p := multiHostMultiMuxPicker(t)
		p.scope, p.archive = scopeMain, retention.ActiveOnly
		// Kitty j tap + j repeat + j release (ignored) + k repeat + Enter.
		evs := decodeString(t, "\x1b[106;1:1u\x1b[106;1:2u\x1b[106;1:3u\x1b[107;1:2u\r")
		runPopupEvs(t, p, ev{t: evRune, r: 't'}, evs...)
		// All -> open cycles to Live (1) -> +j (2) -> +j (3) -> release ignored -> -k (2: Needs you).
		if p.stateLabel() != "Needs you" {
			t.Fatalf("kitty repeat sequence in cycleView selected %q, want Needs you", p.stateLabel())
		}
	})
}

func TestGroupByActiveColumnsAndNonGroupables(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	now := time.Now()
	sessions := []session.Session{
		{Details: session.Details{ID: "s_needs", Dir: "/a", Labels: []string{"env=prod"}, Last: now}, Effort: "high"},
		{Details: session.Details{ID: "s_auth", Dir: "/a", Labels: []string{"env=prod"}, Last: now.Add(-1 * time.Minute)}, Effort: "medium"},
		{Details: session.Details{ID: "s_review", Dir: "/a", Last: now.Add(-2 * time.Minute)}, Effort: ""},
		{Details: session.Details{ID: "s_wait", Dir: "/a", Last: now.Add(-3 * time.Minute)}, Effort: "low"},
		{Details: session.Details{ID: "s_fail", Dir: "/a", Last: now.Add(-4 * time.Minute)}},
		{Details: session.Details{ID: "s_done", Dir: "/a", Last: now.Add(-5 * time.Minute)}},
		{Details: session.Details{ID: "s_work", Dir: "/a", Last: now.Add(-6 * time.Minute)}},
		{Details: session.Details{ID: "s_det", Dir: "/a", Last: now.Add(-7 * time.Minute)}},
		{Details: session.Details{ID: "s_idle", Dir: "/a", Last: now.Add(-8 * time.Minute)}},
		{Details: session.Details{ID: "s_crash", Dir: "/a", Last: now.Add(-9 * time.Minute)}},
		{Details: session.Details{ID: "s_old", Dir: "/a", Archived: true, Last: now.Add(-10 * time.Minute)}},
	}
	meta := map[string]view.RowMeta{
		"s_needs":  {Runtime: state.Runtime{State: state.Live, Waiting: "input", Yolo: true}, DisplayPhase: state.DisplayLiveWaiting, Locator: "dev:1"},
		"s_auth":   {Runtime: state.Runtime{State: state.Live, Waiting: "auth", YoloPending: "on"}, DisplayPhase: state.DisplayLiveWaiting},
		"s_review": {Runtime: state.Runtime{State: state.Live, Waiting: "done"}, DisplayPhase: state.DisplayLiveDoneResident},
		"s_wait":   {Runtime: state.Runtime{State: state.Live, Waiting: "children"}, DisplayPhase: state.DisplayLiveWorking},
		"s_fail":   {Runtime: state.Runtime{State: state.Live, Failed: true}, DisplayPhase: state.DisplayConcluded},
		"s_done":   {Runtime: state.Runtime{State: state.Live, Done: true}, DisplayPhase: state.DisplayLiveDoneResident},
		"s_work":   {Runtime: state.Runtime{State: state.Live, Activity: state.Working}, DisplayPhase: state.DisplayLiveWorking},
		"s_det":    {Runtime: state.Runtime{State: state.Live, Activity: state.Idle}, Detached: true, DisplayPhase: state.DisplayLiveWaiting},
		"s_idle":   {Runtime: state.Runtime{State: state.Live, Activity: state.Idle}, DisplayPhase: state.DisplayLiveWaiting},
		"s_crash":  {Runtime: state.Runtime{State: state.Crash}, DisplayPhase: state.DisplayCrashed},
		"s_old":    {Archived: true, DisplayPhase: state.DisplayDormant},
	}

	p := newTestPicker(sessions, meta)
	p.Config = view.WithDefaultColumns(config.Config{})
	p.archive = retention.All
	p.recompute()

	// Default columns must NOT clutter groupByDims with disabled niche columns.
	baseDims := p.groupByDims()
	for _, extra := range []string{"status", "lifecycle", "activity", "effort", "yolo", "archived"} {
		if slices.Contains(baseDims, extra) {
			t.Fatalf("disabled column %q leaked into default groupByDims: %v", extra, baseDims)
		}
	}

	// Non-groupable columns must NEVER appear in groupByDims even when explicitly active.
	nonGroupable := []string{"age", "opened", "ctx", "ctx_ratio", "cost", "tokens", "id", "name", "title", "spin", "tags"}
	p.Config.Columns = append([]string{"harness"}, nonGroupable...)
	for _, bad := range nonGroupable {
		if slices.Contains(p.groupByDims(), bad) {
			t.Fatalf("non-groupable column %q appeared in groupByDims: %v", bad, p.groupByDims())
		}
	}

	// Enable each new groupable column via the '\' column editor and verify it immediately appears in groupByDims.
	p.Config = view.WithDefaultColumns(config.Config{})
	runColumnKeys(t, p,
		ev{t: evRune, r: 'i'}, ev{t: evRune, r: 'e'}, ev{t: evRune, r: 'f'}, ev{t: evRune, r: 'f'}, ev{t: evRune, r: 'o'}, ev{t: evRune, r: 'r'}, ev{t: evRune, r: 't'},
		ev{t: evEsc}, ev{t: evRune, r: ' '}, ev{t: evEnter})
	if !slices.Contains(p.groupByDims(), "effort") {
		t.Fatalf("enabling Effort via column editor did not expose it in groupByDims: %v", p.groupByDims())
	}

	// Enable all 6 new columns + an explicit tag column.
	p.Config.Columns = []string{"status", "lifecycle", "activity", "effort", "yolo", "archived", "tag:team", "win"}
	dims := p.groupByDims()
	for _, want := range []string{"", "host", "dir", "harness", "location", "model", "run", "state", "status", "lifecycle", "activity", "effort", "yolo", "archived", "tag:team", "tag:env"} {
		if !slices.Contains(dims, want) {
			t.Fatalf("missing %q in groupByDims: %v", want, dims)
		}
	}

	// Check label & canonicalization for "win" -> "location" -> "Location".
	if got := groupLabel("location"); got != "Location" {
		t.Fatalf("groupLabel(location) = %q, want Location", got)
	}
	if got := groupLabel("win"); got != "Location" {
		t.Fatalf("groupLabel(win) = %q, want Location", got)
	}
	p.groupBy = "win"
	p.saveCurrentPrefs()
	if got := loadPrefs().GroupBy; got != "location" {
		t.Fatalf("persisted GroupBy for win = %q, want location", got)
	}
	if got := (uistate.Prefs{GroupBy: "win"}).EffectiveGroupBy(); got != "location" {
		t.Fatalf("EffectiveGroupBy(win) = %q, want location", got)
	}

	// Check exact grouping buckets for all 6 new dimensions + target.
	bucketsFor := func(dim string) map[string]int {
		t.Helper()
		p.groupBy = dim
		p.collapsed = map[string]bool{}
		p.recompute()
		got := map[string]int{}
		for _, g := range p.groupRows {
			got[g.label] = len(g.members)
		}
		return got
	}

	if got := bucketsFor("status"); !maps.Equal(got, map[string]int{
		"Needs you": 1, "Needs auth": 1, "Review": 1, "Waiting": 1,
		"Failed": 1, "Done": 1, "Working": 1, "Detached": 1, "Idle": 1, "Crash": 1, "Inactive": 1,
	}) {
		t.Fatalf("status buckets = %v", got)
	}
	if got := bucketsFor("lifecycle"); !maps.Equal(got, map[string]int{
		"waiting-live": 4, "done-resident": 2, "working-live": 2, "concluded": 1, "crashed": 1, "dormant": 1,
	}) {
		t.Fatalf("lifecycle buckets = %v", got)
	}
	if got := bucketsFor("activity"); !maps.Equal(got, map[string]int{
		"Waiting": 4, "Working": 1, "Idle": 4, "Inactive": 2,
	}) {
		t.Fatalf("activity buckets = %v", got)
	}
	if got := bucketsFor("effort"); !maps.Equal(got, map[string]int{
		"high": 1, "medium": 1, "low": 1, "(unset)": 8,
	}) {
		t.Fatalf("effort buckets = %v", got)
	}
	if got := bucketsFor("yolo"); !maps.Equal(got, map[string]int{
		"YOLO": 2, "Standard": 9,
	}) {
		t.Fatalf("yolo buckets = %v", got)
	}
	if got := bucketsFor("archived"); !maps.Equal(got, map[string]int{
		"Active": 10, "Archived": 1,
	}) {
		t.Fatalf("archived buckets = %v", got)
	}
	if got := bucketsFor("location"); !maps.Equal(got, map[string]int{
		"dev:1": 1, "(no location)": 10,
	}) {
		t.Fatalf("location buckets = %v", got)
	}

	// Current persisted groupBy stays in groupByDims even if its column is later disabled.
	p.Config.Columns = []string{"name"}
	p.groupBy = "effort"
	if !slices.Contains(p.groupByDims(), "effort") {
		t.Fatalf("persisted active groupBy=effort was dropped from groupByDims: %v", p.groupByDims())
	}
}
