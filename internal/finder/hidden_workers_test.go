package finder

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

func typeAllFilter(p *picker, query string) {
	p.enterAllFilter()
	for _, r := range query {
		p.handle(ev{t: evRune, r: r})
	}
}

func hiddenWorkersFixture(t *testing.T) (*picker, mux.Location, mux.Location, mux.Location) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	tmuxLoc := mux.Location{Instance: "tmux::1:1", SessionID: "$1", Session: "dev", WindowID: "@1", Window: "api"}
	herdrLoc := mux.Location{Instance: "herdr-app::core", SessionID: "sp1", Session: "studio", WindowID: "tab1", Window: "ui"}
	remoteLoc := mux.Location{Instance: "worker-b::tmux", SessionID: "$2", Session: "lab", WindowID: "@2", Window: "agent"}

	sessions := []session.Session{
		{Details: session.Details{ID: "root-0000-1111", Name: "Root Session", Title: "main task", Group: "alpha", Harness: "claude"}},
		{Details: session.Details{ID: "eb93a23f-1111-2222-3333-444455556666", Name: "Agy Live Delegate", Title: "investigate worker", Group: "alpha", Harness: "agy", Labels: []string{"ax.parent=root-0000-1111"}}, Format: "antigravity"},
		{Details: session.Details{ID: "ab12cd34-1111-2222-3333-444455556666", Name: "Agy Stopped Delegate", Title: "finished worker", Group: "beta", Harness: "agy", Labels: []string{"ax.parent=root-0000-1111"}}, Format: "antigravity"},
		{Details: session.Details{ID: "cd56ef78-1111-2222-3333-444455556666", Name: "Native Subagent", Title: "native helper", Group: "alpha", Harness: "claude", Subagent: true}},
		{Host: "worker-b", Details: session.Details{ID: "ef90ab12-1111-2222-3333-444455556666", Name: "Remote Delegate", Title: "remote worker", Group: "alpha", Harness: "agy", Labels: []string{"ax.parent=remote-root"}}},
		{Details: session.Details{ID: "11223344-aaaa-bbbb-cccc-dddddddddddd", Name: "Archived Delegate", Title: "old worker", Group: "alpha", Harness: "agy", Archived: true, Labels: []string{"ax.parent=root-0000-1111"}}},
	}
	meta := map[string]view.RowMeta{
		"root-0000-1111":                                {Runtime: state.Runtime{State: state.Live, Activity: state.Idle}},
		"eb93a23f-1111-2222-3333-444455556666":          {Runtime: state.Runtime{State: state.Live, Activity: state.Working}},
		"cd56ef78-1111-2222-3333-444455556666":          {Runtime: state.Runtime{State: state.Live, Activity: state.Idle}},
		"worker-b/ef90ab12-1111-2222-3333-444455556666": {Runtime: state.Runtime{State: state.Live, Activity: state.Working}},
	}
	inv := &mux.Inventory{
		Scope: "composite:herdr-app+tmux",
		Windows: map[string]mux.LocationRecord{
			tmuxLoc.Key():  {Location: tmuxLoc, Agents: []string{"root-0000-1111", "eb93a23f-1111-2222-3333-444455556666"}, Latest: []string{"root-0000-1111", "eb93a23f-1111-2222-3333-444455556666"}},
			herdrLoc.Key(): {Location: herdrLoc, Agents: []string{"cd56ef78-1111-2222-3333-444455556666"}, Latest: []string{"cd56ef78-1111-2222-3333-444455556666"}},
		},
		LiveSessions: map[string]mux.Pane{
			"root-0000-1111":                       {ID: "%1", Location: tmuxLoc, SessionID: "root-0000-1111"},
			"eb93a23f-1111-2222-3333-444455556666": {ID: "%2", Location: tmuxLoc, SessionID: "eb93a23f-1111-2222-3333-444455556666"},
			"cd56ef78-1111-2222-3333-444455556666": {ID: "tab1", Location: herdrLoc, SessionID: "cd56ef78-1111-2222-3333-444455556666"},
		},
	}
	out, err := os.CreateTemp(t.TempDir(), "term")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { out.Close() })

	p := &picker{
		View: View{
			Config:   config.Config{Columns: []string{"status", "harness", "name", "title", "id"}, DefaultLocation: "all"},
			Sessions: sessions,
			Meta:     meta,
			Hosts: []view.HostStatus{
				{Name: "local", State: view.HostLocal, Sessions: 5},
				{Name: "worker-b", State: view.HostOnline, Sessions: 1},
			},
			RemoteState: map[string]state.Runtime{
				"worker-b/ef90ab12-1111-2222-3333-444455556666": {State: state.Live, Activity: state.Working},
			},
			RemoteLocations: []RemoteLocation{
				{Host: "worker-b", LocationRecord: mux.LocationRecord{Location: remoteLoc, Agents: []string{"worker-b/ef90ab12-1111-2222-3333-444455556666"}, Latest: []string{"worker-b/ef90ab12-1111-2222-3333-444455556666"}}},
			},
			Inventory: inv,
		},
		sc:        &screen{out: out, cols: 140, rows: 30, events: make(chan ev, 16)},
		collapsed: map[string]bool{},
		marks:     map[string]bool{},
		visual:    -1,
		km:        keys.Build[[]string](nil),
		scope:     scopeMain,
		archive:   retention.ActiveOnly,
		hostMux:   "tmux",
	}
	p.locations.hideClosed = true
	p.syncLocationPeers()
	p.applyLocations(inv, nil)
	p.chooseLocation(locationRow{})
	return p, tmuxLoc, herdrLoc, remoteLoc
}

func TestHiddenWorkerCountRespectsLocationHostMuxGroupArchiveAndLive(t *testing.T) {
	p, tmuxLoc, herdrLoc, _ := hiddenWorkersFixture(t)

	// Default Top-level, All Locations: 4 non-archived workers (archived excluded).
	if p.stateLabel() != "Top-level" || p.hiddenSubagents != 4 {
		t.Fatalf("Top-level all locations: state=%q hidden=%d, want 4", p.stateLabel(), p.hiddenSubagents)
	}
	if bar := view.StripANSI(p.sessionsToolbarSegment()); !strings.Contains(bar, "State: ↻ Top-level") || !strings.Contains(bar, "4 subagents hidden (t)") {
		t.Fatalf("toolbar missing hidden worker count: %q", bar)
	}

	// Live top-level excludes stopped worker and archived worker -> 3 live workers hidden.
	p.scope = scopeLive
	p.recompute()
	if p.stateLabel() != "Live top-level" || p.hiddenSubagents != 3 {
		t.Fatalf("Live top-level: state=%q hidden=%d, want 3", p.stateLabel(), p.hiddenSubagents)
	}
	if bar := view.StripANSI(p.sessionsToolbarSegment()); !strings.Contains(bar, "State: ↻ Live top-level") || !strings.Contains(bar, "3 subagents hidden (t)") {
		t.Fatalf("Live top-level toolbar missing count: %q", bar)
	}

	// Non-top-level states do not show a hidden-subagents count.
	for _, choice := range stateChoices[2:] {
		p.scope, p.archive = choice.scope, choice.archive
		p.recompute()
		if p.hiddenSubagents != 0 || strings.Contains(view.StripANSI(p.sessionsToolbarSegment()), "hidden") {
			t.Fatalf("state %q unexpectedly reported hidden=%d toolbar=%q", choice.label, p.hiddenSubagents, view.StripANSI(p.sessionsToolbarSegment()))
		}
	}

	// Back to Top-level: verify Location, Mux, Host, and Group scoping of the count.
	p.scope, p.archive = scopeMain, retention.ActiveOnly
	p.chooseLocation(locationRow{liveOnly: true})
	if p.hiddenSubagents != 3 {
		t.Fatalf("Live Locations hidden=%d, want 3", p.hiddenSubagents)
	}

	p.chooseLocation(locationRow{Location: tmuxLoc})
	if p.hiddenSubagents != 1 || !strings.Contains(view.StripANSI(p.sessionsToolbarSegment()), "1 subagent hidden (t)") {
		t.Fatalf("tmux Target hidden=%d toolbar=%q", p.hiddenSubagents, view.StripANSI(p.sessionsToolbarSegment()))
	}

	// Target containing only a hidden native subagent -> empty Sessions list explains the hidden worker.
	p.chooseLocation(locationRow{Location: herdrLoc})
	if len(p.matches) != 0 || p.hiddenSubagents != 1 {
		t.Fatalf("herdr Target matches=%v hidden=%d", testMatchIDs(p), p.hiddenSubagents)
	}
	empty := view.StripANSI(strings.Join(p.filteredEmptyLines(), "\n"))
	if !strings.Contains(empty, "1 subagent hidden by Top-level") || !strings.Contains(empty, "press t for + subagents") {
		t.Fatalf("empty state did not explain hidden worker: %q", empty)
	}

	// Locations focus with default "t" binding omits "(t)" because "t" creates an empty Location there.
	p.locations.focused = true
	if bar := view.StripANSI(p.sessionsToolbarSegment()); !strings.Contains(bar, "1 subagent hidden") || strings.Contains(bar, "(t)") {
		t.Fatalf("Locations focus advertised conflicting (t): %q", bar)
	}
	p.locations.focused = false

	// Mux filter = herdr-app under All Locations counts only the herdr subagent.
	p.chooseLocation(locationRow{})
	p.locations.muxFilter = "herdr-app"
	p.locations.rebuild()
	p.recompute()
	if p.hiddenSubagents != 1 {
		t.Fatalf("herdr mux filter hidden=%d, want 1", p.hiddenSubagents)
	}
	p.locations.muxFilter = ""
	p.locations.rebuild()

	// Host filter = worker-b counts only the remote worker on worker-b.
	p.hostFilter, p.locations.hostFilter = "worker-b", "worker-b"
	p.locations.rebuild()
	p.recompute()
	if p.hiddenSubagents != 1 {
		t.Fatalf("host filter worker-b hidden=%d, want 1", p.hiddenSubagents)
	}
	p.hostFilter, p.locations.hostFilter = "", ""
	p.locations.rebuild()

	// Group filter = beta counts only the stopped worker in beta.
	p.groupFilter = "beta"
	p.recompute()
	if p.hiddenSubagents != 1 {
		t.Fatalf("group filter beta hidden=%d, want 1", p.hiddenSubagents)
	}
	p.groupFilter = ""
	p.recompute()

	// Clicking the hidden-subagents toolbar label opens the State popup.
	g := p.geometry()
	bar := view.StripANSI(p.sessionsToolbarSegment())
	at := strings.Index(bar, "4 subagents hidden")
	if at < 0 {
		t.Fatalf("missing hidden badge in %q", bar)
	}
	x := g.toolbar.x + 2 + view.Width(bar[:at]) + 2
	if got := p.toolbarControlAt(x, g); got != "state" {
		t.Fatalf("toolbarControlAt(hidden badge) = %q, want state", got)
	}
	p.sc.events <- ev{t: evEsc}
	click(p, x, g.toolbar.y)
	if p.stateLabel() != "Live top-level" {
		t.Fatalf("clicking hidden badge did not cycle State: %q", p.stateLabel())
	}
}

func TestAllColumnSearchRevealsHiddenWorkerByExactIDAndUnambiguousPrefix(t *testing.T) {
	p, _, _, _ := hiddenWorkersFixture(t)

	// 7-char prefix does NOT reveal hidden worker.
	typeAllFilter(p, "eb93a23")
	if got := testMatchIDs(p); len(got) != 0 || p.hiddenSubagents != 4 {
		t.Fatalf("7-char prefix revealed hidden worker: got=%v hidden=%d", got, p.hiddenSubagents)
	}
	// While typing in INSERT search, empty hint must not tell user to press "t" directly.
	empty := view.StripANSI(strings.Join(p.filteredEmptyLines(), "\n"))
	if !strings.Contains(empty, "4 subagents hidden by Top-level") || strings.Contains(empty, "press t") {
		t.Fatalf("unexpected INSERT empty hint: %q", empty)
	}

	// 8-char unambiguous prefix reveals the hidden agy delegate.
	p.handle(ev{t: evRune, r: 'f'})
	if got := testMatchIDs(p); !slices.Equal(got, []string{"eb93a23f-1111-2222-3333-444455556666"}) || p.hiddenSubagents != 3 {
		t.Fatalf("8-char prefix did not reveal agy delegate cleanly: got=%v hidden=%d", got, p.hiddenSubagents)
	}

	// Enter commits the filter keeping the revealed worker selected.
	p.handle(ev{t: evEnter})
	if p.mode != mNormal || p.committed != mFilter {
		t.Fatalf("Enter did not commit filter: mode=%d committed=%d", p.mode, p.committed)
	}
	if cur, ok := p.cur(); !ok || cur.ID != "eb93a23f-1111-2222-3333-444455556666" || p.hiddenSubagents != 3 {
		t.Fatalf("committed filter lost revealed worker: cur=%+v hidden=%d", cur, p.hiddenSubagents)
	}
	if sel := p.selection(); len(sel) != 1 || p.selectionID(sel[0]) != "eb93a23f-1111-2222-3333-444455556666" {
		t.Fatalf("selection on revealed worker = %+v", sel)
	}
	// Grouped view preserves the revealed worker under its group header and lets Enter open it.
	p.groupBy = "harness"
	p.recompute()
	if cur, ok := p.cur(); !ok || cur.ID != "eb93a23f-1111-2222-3333-444455556666" {
		t.Fatalf("grouped committed reveal lost worker: cur=%+v", cur)
	}
	if !p.handle(ev{t: evEnter}) || len(p.choice.Picked) != 1 || p.choice.Picked[0].ID != "eb93a23f-1111-2222-3333-444455556666" {
		t.Fatalf("Enter on committed revealed worker did not pick it: %+v", p.choice)
	}
	p.choice = Choice{}
	p.groupBy = ""
	p.recompute()

	// Esc clears the committed filter and hides the worker again.
	p.handle(ev{t: evEsc})
	if p.committed != 0 || p.query != "" || !slices.Equal(testMatchIDs(p), []string{"root-0000-1111"}) || p.hiddenSubagents != 4 {
		t.Fatalf("Esc did not restore clean Top-level list: matches=%v hidden=%d", testMatchIDs(p), p.hiddenSubagents)
	}

	// Mixed-case Session ID matches smart-case rules (lowercase folds, uppercase is exact-case).
	p.Sessions = append(p.Sessions, session.Session{
		Details: session.Details{ID: "ses_3AbC9999xxxx", Name: "Mixed Case Delegate", Labels: []string{"ax.parent=root-0000-1111"}},
	})
	typeAllFilter(p, "ses_3abc9999")
	if got := testMatchIDs(p); !slices.Equal(got, []string{"ses_3AbC9999xxxx"}) {
		t.Fatalf("lowercase smart-case prefix failed for mixed-case ID: %v", got)
	}
	typeAllFilter(p, "ses_3AbC9999")
	if got := testMatchIDs(p); !slices.Equal(got, []string{"ses_3AbC9999xxxx"}) {
		t.Fatalf("exact-case mixed prefix failed: %v", got)
	}
	typeAllFilter(p, "EB93A23F")
	if got := testMatchIDs(p); len(got) != 0 {
		t.Fatalf("uppercase smart-case query should stay case-sensitive against lowercase ID: %v", got)
	}

	// Exact full Session ID reveals native subagent too.
	typeAllFilter(p, "cd56ef78-1111-2222-3333-444455556666")
	if got := testMatchIDs(p); !slices.Equal(got, []string{"cd56ef78-1111-2222-3333-444455556666"}) {
		t.Fatalf("exact ID failed for native subagent: %v", got)
	}

	// Host-qualified prefix requires >= 8 chars of the ID part, not total string length.
	typeAllFilter(p, "worker-b/ef90ab1")
	if got := testMatchIDs(p); len(got) != 0 {
		t.Fatalf("host-qualified 7-char ID prefix leaked remote worker: %v", got)
	}
	p.handle(ev{t: evRune, r: '2'})
	if got := testMatchIDs(p); !slices.Equal(got, []string{"ef90ab12-1111-2222-3333-444455556666"}) {
		t.Fatalf("host-qualified 8-char ID prefix failed: %v", got)
	}

	// Exact short Session ID (<8 chars) reveals when exact.
	p.Sessions = append(p.Sessions, session.Session{
		Details: session.Details{ID: "short1", Name: "Short Delegate", Labels: []string{"ax.parent=root-0000-1111"}},
	})
	typeAllFilter(p, "short")
	if got := testMatchIDs(p); len(got) != 0 {
		t.Fatalf("5-char prefix leaked short worker: %v", got)
	}
	p.handle(ev{t: evRune, r: '1'})
	if got := testMatchIDs(p); !slices.Equal(got, []string{"short1"}) {
		t.Fatalf("exact short Session ID failed: %v", got)
	}

	// Title/name search in i all-column search does NOT reveal hidden workers.
	typeAllFilter(p, "Agy Live Delegate")
	if got := testMatchIDs(p); len(got) != 0 {
		t.Fatalf("name search leaked hidden worker: %v", got)
	}
	typeAllFilter(p, "investigate")
	if got := testMatchIDs(p); len(got) != 0 {
		t.Fatalf("title search leaked hidden worker: %v", got)
	}

	// Single-column filter (I) even on the id column does NOT reveal hidden workers.
	p.enter(mNormal)
	p.selCol = view.ColumnIndex(p.Config, "id")
	typeFilter(p, "eb93a23f-1111-2222-3333-444455556666")
	if got := testMatchIDs(p); len(got) != 0 {
		t.Fatalf("single-column filter leaked hidden worker: %v", got)
	}

	// Content search (/) does NOT reveal hidden workers even if search hits include them.
	p.enter(mNormal)
	p.mode = mContent
	p.query = "eb93a23f-1111-2222-3333-444455556666"
	p.searches[localSearch] = contentSearch{
		query: p.query,
		hits:  map[string]bool{"eb93a23f-1111-2222-3333-444455556666": true},
	}
	p.recompute()
	if got := testMatchIDs(p); len(got) != 0 {
		t.Fatalf("content search leaked hidden worker: %v", got)
	}
}

func TestIDRevealPreservesAmbiguityRules(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := newTestPicker([]session.Session{
		{Details: session.Details{ID: "aa11bb22-top-session", Name: "Top"}},
		{Details: session.Details{ID: "aa11bb22-sub-worker", Name: "Worker A", Labels: []string{"ax.parent=aa11bb22-top-session"}}},
		{Details: session.Details{ID: "cc33dd44-worker-one", Name: "Worker 1", Labels: []string{"ax.parent=aa11bb22-top-session"}}},
		{Details: session.Details{ID: "cc33dd44-worker-two", Name: "Worker 2", Labels: []string{"ax.parent=aa11bb22-top-session"}}},
		{Details: session.Details{ID: "ee55ff66", Name: "Exact Worker", Labels: []string{"ax.parent=aa11bb22-top-session"}}},
		{Details: session.Details{ID: "ee55ff66-top-longer", Name: "Longer Top"}},
		{Details: session.Details{ID: "dup12345678", Name: "Local Dup", Labels: []string{"ax.parent=aa11bb22-top-session"}}},
		{Host: "worker-b", Details: session.Details{ID: "dup12345678", Name: "Remote Dup", Labels: []string{"ax.parent=remote"}}},
	}, nil)

	// Shared >=8 prefix between visible top-level and hidden worker is ambiguous -> worker stays hidden.
	typeAllFilter(p, "aa11bb22")
	if got := testMatchIDs(p); !slices.Equal(got, []string{"aa11bb22-top-session"}) {
		t.Fatalf("ambiguous top+worker prefix revealed worker: %v", got)
	}
	// Extending prefix to uniquely identify worker reveals it.
	typeAllFilter(p, "aa11bb22-sub")
	if got := testMatchIDs(p); !slices.Equal(got, []string{"aa11bb22-sub-worker"}) {
		t.Fatalf("disambiguated prefix did not reveal worker: %v", got)
	}

	// Shared >=8 prefix between two hidden workers is ambiguous -> neither revealed.
	typeAllFilter(p, "cc33dd44")
	if got := testMatchIDs(p); len(got) != 0 {
		t.Fatalf("ambiguous dual-worker prefix revealed workers: %v", got)
	}
	typeAllFilter(p, "cc33dd44-worker-two")
	if got := testMatchIDs(p); !slices.Equal(got, []string{"cc33dd44-worker-two"}) {
		t.Fatalf("disambiguated worker ID failed: %v", got)
	}

	// Exact Session ID reveals hidden worker even when another session shares it as prefix.
	typeAllFilter(p, "ee55ff66")
	got := testMatchIDs(p)
	if !slices.Contains(got, "ee55ff66") {
		t.Fatalf("exact Session ID did not reveal worker: %v", got)
	}

	// Duplicate bare ID across two hosts is ambiguous when hostFilter == "".
	typeAllFilter(p, "dup12345678")
	if got := testMatchIDs(p); len(got) != 0 {
		t.Fatalf("ambiguous cross-host bare ID revealed workers: %v", got)
	}
	// Host-qualified ID resolves ambiguity cleanly.
	typeAllFilter(p, "worker-b/dup12345678")
	if got := testMatchIDs(p); len(got) != 1 || p.Sessions[p.matches[0]].Host != "worker-b" {
		t.Fatalf("host-qualified ID failed: matches=%v", got)
	}
	// Pinning hostFilter also resolves ambiguity for bare ID within that host.
	p.hostFilter = "worker-b"
	typeAllFilter(p, "dup12345678")
	if got := testMatchIDs(p); len(got) != 1 || p.Sessions[p.matches[0]].Host != "worker-b" {
		t.Fatalf("host-filtered bare ID failed: matches=%v", got)
	}
}

func TestIDRevealNeverBypassesPinsLocationHostMuxGroupArchiveOrLive(t *testing.T) {
	p, tmuxLoc, herdrLoc, _ := hiddenWorkersFixture(t)

	// 1. Archived worker stays hidden in Top-level (ActiveOnly) even by exact ID.
	typeAllFilter(p, "11223344-aaaa-bbbb-cccc-dddddddddddd")
	if got := testMatchIDs(p); len(got) != 0 {
		t.Fatalf("exact ID bypassed ActiveOnly archive filter: %v", got)
	}

	// 2. Active worker stays hidden in Archived (ArchivedOnly) even by exact ID.
	p.scope, p.archive = scopeAll, retention.ArchivedOnly
	typeAllFilter(p, "eb93a23f-1111-2222-3333-444455556666")
	if got := testMatchIDs(p); len(got) != 0 {
		t.Fatalf("exact ID bypassed ArchivedOnly filter: %v", got)
	}

	// 3. Stopped worker stays hidden in Live top-level (Live pin) even by exact ID.
	p.scope, p.archive = scopeLive, retention.ActiveOnly
	typeAllFilter(p, "ab12cd34-1111-2222-3333-444455556666")
	if got := testMatchIDs(p); len(got) != 0 {
		t.Fatalf("exact ID bypassed Live top-level pin for stopped worker: %v", got)
	}
	// Live worker IS revealed in Live top-level by >=8 prefix.
	typeAllFilter(p, "eb93a23f")
	if got := testMatchIDs(p); !slices.Equal(got, []string{"eb93a23f-1111-2222-3333-444455556666"}) {
		t.Fatalf("Live top-level failed to reveal live worker by prefix: %v", got)
	}

	// 4. Status pin (Needs you / Working) is never bypassed by exact ID.
	p.scope = scopeNeedsYou
	typeAllFilter(p, "eb93a23f-1111-2222-3333-444455556666")
	if got := testMatchIDs(p); len(got) != 0 {
		t.Fatalf("exact ID bypassed Needs you pin: %v", got)
	}

	// 5. Host pin is never bypassed by exact ID.
	p.scope = scopeMain
	p.hostFilter, p.locations.hostFilter = "local", "local"
	p.locations.rebuild()
	typeAllFilter(p, "ef90ab12-1111-2222-3333-444455556666")
	if got := testMatchIDs(p); len(got) != 0 {
		t.Fatalf("exact ID bypassed local Host pin: %v", got)
	}
	p.hostFilter, p.locations.hostFilter = "", ""
	p.locations.rebuild()

	// 6. Target Location pin is never bypassed by exact ID.
	p.chooseLocation(locationRow{Location: tmuxLoc})
	typeAllFilter(p, "cd56ef78-1111-2222-3333-444455556666")
	if got := testMatchIDs(p); len(got) != 0 {
		t.Fatalf("exact ID bypassed tmux Target pin: %v", got)
	}
	// Worker inside tmuxLoc IS revealed.
	typeAllFilter(p, "eb93a23f")
	if got := testMatchIDs(p); !slices.Equal(got, []string{"eb93a23f-1111-2222-3333-444455556666"}) {
		t.Fatalf("worker inside pinned tmux Target was not revealed: %v", got)
	}

	// 7. Live Locations pin excludes stopped unlocated worker even by exact ID.
	p.chooseLocation(locationRow{liveOnly: true})
	typeAllFilter(p, "ab12cd34-1111-2222-3333-444455556666")
	if got := testMatchIDs(p); len(got) != 0 {
		t.Fatalf("exact ID bypassed Live Locations pin: %v", got)
	}

	// 8. Mux pin excludes worker in another mux even by exact ID.
	p.chooseLocation(locationRow{})
	p.locations.muxFilter = "herdr-app"
	p.locations.rebuild()
	typeAllFilter(p, "eb93a23f-1111-2222-3333-444455556666")
	if got := testMatchIDs(p); len(got) != 0 {
		t.Fatalf("exact ID bypassed Mux pin: %v", got)
	}
	p.locations.muxFilter = ""
	p.locations.rebuild()

	// 9. Group pin excludes worker in another group even by exact ID.
	p.groupFilter = "alpha"
	typeAllFilter(p, "ab12cd34-1111-2222-3333-444455556666")
	if got := testMatchIDs(p); len(got) != 0 {
		t.Fatalf("exact ID bypassed Group pin: %v", got)
	}
	p.groupFilter = ""

	// 10. Explicit Location Enter on herdr Target still reveals hidden worker by switching to All + subagents.
	p.enter(mNormal)
	p.locations.focused = true
	p.chooseLocation(locationRow{Location: herdrLoc})
	if p.handle(ev{t: evEnter}) || p.locations.focused || p.stateLabel() != "All + subagents" {
		t.Fatalf("explicit Location Enter did not reveal hidden worker: focused=%v state=%q", p.locations.focused, p.stateLabel())
	}
	if cur, ok := p.cur(); !ok || cur.ID != "cd56ef78-1111-2222-3333-444455556666" {
		t.Fatalf("explicit Location Enter did not select worker: %+v", cur)
	}
}

func TestIDRevealVerifiedLivePaneSessionID(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	loc := mux.Location{Instance: "tmux::1:1", SessionID: "$1", Session: "dev", WindowID: "@1", Window: "w"}
	worker := session.Session{
		LivePane: "%9",
		Details:  session.Details{ID: "pane-tmux-9", Harness: "agy", Labels: []string{"ax.parent=root"}},
	}
	p := newTestPicker([]session.Session{
		{Details: session.Details{ID: "root"}},
		worker,
	}, map[string]view.RowMeta{
		"root":        {Runtime: state.Runtime{State: state.Live}},
		"pane-tmux-9": {Runtime: state.Runtime{State: state.Live}},
	})
	p.Inventory = &mux.Inventory{
		Scope:   "tmux:test",
		Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc, Agents: []string{"pane-tmux-9"}}},
		LiveSessions: map[string]mux.Pane{
			"pane-tmux-9": {ID: "%9", Location: loc, SessionVerified: true, SessionID: "eb93a23f-verified-live"},
		},
	}
	p.recompute()
	typeAllFilter(p, "eb93a23f")
	if got := testMatchIDs(p); !slices.Equal(got, []string{"pane-tmux-9"}) {
		t.Fatalf("verified live pane ID prefix did not reveal pre-save worker: %v", got)
	}
}

func TestPopupControlsAndBackupLocationPicker(t *testing.T) {
	p, _, _, _ := hiddenWorkersFixture(t)

	// State popup: j/k + Enter selects exact choice; Ctrl-C cancels without changing State.
	runPopupEvs(t, p, ev{t: evRune, r: 't'}, ev{t: evRune, r: 'j'}, ev{t: evRune, r: 'k'}, ev{t: evEnter})
	if p.stateLabel() != "Live top-level" {
		t.Fatalf("State popup j/k Enter gave %q, want Live top-level", p.stateLabel())
	}
	runPopupEvs(t, p, ev{t: evRune, r: 't'}, ev{t: evRune, r: 'j'}, ev{t: evCtrlC})
	if p.stateLabel() != "Live top-level" {
		t.Fatalf("State popup Ctrl-C mutated state to %q", p.stateLabel())
	}

	// Shared modal filter editing helper: '/' focuses insert, edits query, Ctrl-H/Back deletes, Enter returns to normal.
	m := &menuState{filter: filterNormal}
	query := ""
	if !m.handleFilterModalKey(&query, ev{t: evRune, r: '/'}) || m.filter != filterInsert {
		t.Fatal("'/' did not enter filterInsert")
	}
	for _, r := range "abc" {
		if !m.handleFilterModalKey(&query, ev{t: evRune, r: r}) {
			t.Fatalf("rune %q not handled in insert mode", r)
		}
	}
	if !m.handleFilterModalKey(&query, ev{t: evBack}) || query != "ab" {
		t.Fatalf("backspace failed: query=%q", query)
	}
	if !m.handleFilterModalKey(&query, ev{t: evCtrl, r: 'h'}) || query != "a" {
		t.Fatalf("Ctrl-H failed: query=%q", query)
	}
	if !m.handleFilterModalKey(&query, ev{t: evEnter}) || m.filter != filterNormal {
		t.Fatalf("Enter did not exit filterInsert: mode=%v", m.filter)
	}

	// Backup location picker supports j/k + Enter and Esc cancel via menu.next.
	p.Config.Backups = []config.BackupLocation{
		{Name: "local-bak", URI: t.TempDir()},
		{Name: "s3-bak", URI: "s3://bucket/prefix"},
	}
	p.sc.events <- ev{t: evRune, r: 'j'}
	p.sc.events <- ev{t: evEnter}
	if got, ok := p.pickBackupLocation("local-bak"); !ok || got != "s3-bak" {
		t.Fatalf("pickBackupLocation j+Enter = (%q, %v), want (s3-bak, true)", got, ok)
	}
	p.sc.events <- ev{t: evEsc}
	if got, ok := p.pickBackupLocation("local-bak"); ok || got != "" {
		t.Fatalf("pickBackupLocation Esc = (%q, %v), want cancel", got, ok)
	}
}
