package finder

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestAXQLModeHeaderPreservesBothGrids(t *testing.T) {
	p := newAXQLFixture(t, []session.Session{
		{Details: session.Details{ID: "one", Name: "alpha", Harness: "codex"}},
		{Details: session.Details{ID: "two", Name: "bravo", Harness: "codex"}},
	}, nil).picker
	loc := historyLocation("work", "api")
	inv := mux.Inventory{Scope: "tmux:fixture", Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}}}
	p.applyLocationsWithRecords(&inv, nil, inv.Windows, nil)
	p.locations.hidden = false
	p.cursor = 1
	p.locations.focused = true
	p.axqlLastQuery = "SELECT name AS projected_label FROM sessions ORDER BY name"
	original := p.AXQL
	calls := 0
	p.AXQL = func(ctx context.Context, req service.AXQLRequest, write bool) (service.AXQLResponse, error) {
		calls++
		return original(ctx, req, write)
	}
	press := func(r rune) { p.handle(ev{t: evRune, r: r}) }
	press('Q')
	if p.inAXQL() {
		t.Fatal("Q remains bound")
	}
	headerClick := func(label string) {
		t.Helper()
		line := view.StripANSI(p.frameLines()[0])
		idx := strings.Index(line, label)
		if idx < 0 {
			t.Fatalf("missing %q: %s", label, line)
		}
		click(p, view.Width(line[:idx])+1, 0)
	}
	headerClick("AXQL")
	if !p.axql.focused || p.locations.focused {
		t.Fatal("AXQL header did not focus editor")
	}
	p.handle(ev{t: evShiftEnter})
	press('j')
	press('e')
	if p.axql.open || !p.axqlResultsActive() || p.axql.activeResult().rowCursor != 1 {
		t.Fatal("e did not leave full-height results focused")
	}
	headerClick("AX |")
	if p.inAXQL() || !p.locations.focused || p.cursor != 1 || p.hasQueryScope() {
		t.Fatal("switch changed native grid or applied a filter")
	}
	press(';')
	if p.axql.open || !p.axqlResultsActive() || p.axql.activeResult().rowCursor != 1 || calls != 1 {
		t.Fatal("toggle lost or reran the active result")
	}
	press('e')
	if !p.axql.open || p.axql.focused {
		t.Fatal("showing editor stole result focus")
	}
	if !strings.Contains(view.StripANSI(strings.Join(p.frameLines(), "\n")), "projected_label") {
		t.Fatal("missing raw projection")
	}
	g := p.geometry()
	hint := view.StripANSI(p.hintLine())
	idx := strings.Index(hint, "apply (a)")
	if idx < 0 {
		t.Fatalf("no apply: %s", hint)
	}
	click(p, g.header.x+view.Width(hint[:idx])+1, g.promptY)
	if p.inAXQL() || !p.axqlFilter.active || calls != 1 {
		t.Fatalf("click did not apply displayed result: %s", p.axql.errText)
	}
	headerClick("Sessions:2")
	if p.hasQueryScope() || p.cursor != 1 || !p.locations.focused {
		t.Fatalf("clicking Session count: active=%t cursor=%d sidebar=%t", p.hasQueryScope(), p.cursor, p.locations.focused)
	}
	p.sc.cols, p.sc.rows = 40, 12
	headerClick("AXQL")
	for _, line := range p.frameLines() {
		if view.Width(line) > 40 {
			t.Fatalf("clipped: %s", line)
		}
	}
	headerClick("AX |")
	if p.inAXQL() || calls != 1 {
		t.Fatal("narrow header switch reran query")
	}
}

func TestAXQLModeVimAndRemaps(t *testing.T) {
	p := newAXQLFixture(t, nil, nil).picker
	press := func(r rune) { p.handle(ev{t: evRune, r: r}) }
	press(';')
	press('x')
	press(';')
	p.handle(ev{t: evPasteStart})
	press(';')
	p.handle(ev{t: evPasteEnd})
	if p.axql.ed.text != "x;;" {
		t.Fatalf("INSERT or paste consumed: %q", p.axql.ed.text)
	}
	p.handle(ev{t: evEsc})
	press('0')
	press('v')
	press(';')
	if !p.inAXQL() || p.axql.ed.mode != axqlModeVisual {
		t.Fatal("swallowed visual selection")
	}
	p.handle(ev{t: evEsc})
	press('a')
	press('x')
	p.handle(ev{t: evEsc})
	if p.axql.ed.mode != axqlModeNormal || !strings.Contains(p.axql.ed.text, "x") {
		t.Fatal("a did not append")
	}
	press(';')
	if p.inAXQL() {
		t.Fatal("NORMAL did not switch")
	}
	p.km = keys.Build(map[string][]string{"query": {"!"}})
	press(';')
	if p.inAXQL() {
		t.Fatal("default key survived override")
	}
	press('!')
	if !p.axql.focused || p.axql.ed.mode != axqlModeNormal {
		t.Fatal("lost editor mode")
	}
	press('!')
	if p.inAXQL() {
		t.Fatal("remapped free NORMAL key did not switch")
	}
}

func TestAXQLModeIndependentScopesAndStaleOwners(t *testing.T) {
	one := session.Session{Details: session.Details{ID: "one", Harness: "codex"}}
	two := session.Session{Details: session.Details{ID: "two", Harness: "codex"}}
	p := newAXQLFixture(t, []session.Session{one, two}, nil).picker
	apply := func(sql string) bool {
		openInlineAXQL(p, sql)
		p.runAXQLQuery()
		return p.applyAXQLFilterFromResults()
	}
	if !apply("SELECT * FROM sessions WHERE id = 'one'") || !apply("SELECT * FROM hosts WHERE name = 'local'") {
		t.Fatalf("apply: %s / %s", p.axql.errText, p.axql.notice)
	}
	if got := testMatchIDs(p); !slices.Equal(got, []string{"one"}) {
		t.Fatalf("Host filter widened Session scope: %v", got)
	}
	if !apply("SELECT name AS id FROM sessions WHERE id = 'two'") || !slices.Equal(testMatchIDs(p), []string{"two"}) {
		t.Fatalf("replacement: %v / %s", testMatchIDs(p), p.axql.errText)
	}
	header := view.StripANSI(p.navbar())
	if strings.Count(header, "Sessions:1") != 1 || !strings.Contains(header, "Hosts:1") {
		t.Fatalf("hidden or stacked scope: %s", header)
	}
	if apply("SELECT DISTINCT id FROM sessions") || !p.inAXQL() {
		t.Fatal("DISTINCT applied")
	}
	openInlineAXQL(p, "SELECT id FROM sessions WHERE id = 'one'")
	p.runAXQLQuery()
	p.Sessions = append(p.Sessions, one)
	if p.applyAXQLFilterFromResults() || !p.inAXQL() || !p.axqlFilter.keys["two"] {
		t.Fatal("ambiguous owner replaced Session scope")
	}
	p.Sessions = []session.Session{two}
	if p.applyAXQLFilterFromResults() || !p.inAXQL() || !p.axqlFilter.keys["two"] {
		t.Fatal("stale owner widened Session scope")
	}
	p.Sessions = []session.Session{one, two}
	p.handle(ev{t: evRune, r: ';'})
	p.handle(ev{t: evEsc})
	if p.axqlFilter.active || p.queryHostKeys == nil || len(p.matches) != 2 {
		t.Fatalf("first Esc cleared unrelated slot or revived older Session scope: %v", p.matches)
	}
	p.handle(ev{t: evEsc})
	if p.hasQueryScope() {
		t.Fatal("Esc did not clear Host slot")
	}
}

func TestAXQLModeNeverRestoresConfirmation(t *testing.T) {
	p := newAXQLFixture(t, []session.Session{{Details: session.Details{ID: "one", Harness: "codex"}}}, nil).picker
	p.confirmFn = func(string) bool { t.Fatal("stale confirmation reopened"); return false }
	openInlineAXQL(p, "UPDATE sessions SET status = 'archived' WHERE id = 'one'")
	p.runAXQLQuery()
	if !p.axqlResultsActive() || p.axql.activeResult().pendingToken == "" {
		t.Fatalf("missing preview: %s", p.axql.errText)
	}
	for _, r := range ";;y" {
		p.handle(ev{t: evRune, r: r})
	}
	resp, ok := p.axql.currentResp()
	if !ok || resp.Confirm != "" || resp.RequiresConfirm || p.axql.activeResult().pendingToken != "" || p.hasQueryScope() {
		t.Fatal("restored mutation authority")
	}
}

func TestAXQLModeLocationMembershipAndReplacement(t *testing.T) {
	p := newAXQLFixture(t, nil, nil).picker
	a, b := historyLocation("work", "api"), historyLocation("work", "web")
	inv := mux.Inventory{Scope: "tmux:fixture", Windows: map[string]mux.LocationRecord{a.Key(): {Location: a}, b.Key(): {Location: b}}}
	p.applyLocationsWithRecords(&inv, nil, inv.Windows, nil)
	p.locations.hidden = true
	p.chooseLocation(locationRow{Location: b})
	key := axql.OpaqueLocationKey("", a.Key())
	p.AXQL = func(context.Context, service.AXQLRequest, bool) (service.AXQLResponse, error) {
		return service.AXQLResponse{Kind: "select", Entity: "locations", Columns: []string{"alias"}, Rows: [][]any{{"web"}}, Keys: []string{key}, Total: 1}, nil
	}
	apply := func() bool {
		openInlineAXQL(p, "SELECT name AS alias FROM locations")
		p.runAXQLQuery()
		return p.applyAXQLFilterFromResults()
	}
	if !apply() {
		t.Fatalf("apply: %s / %s", p.axql.errText, p.axql.notice)
	}
	checkTree := func(want ...string) {
		t.Helper()
		var got []string
		for _, r := range p.locations.visible {
			if r.SessionID != "" {
				got = append(got, r.Key())
			}
		}
		if !slices.Equal(got, want) || p.locations.hidden || len(p.choice.Picked) != 0 {
			t.Fatalf("tree: %q want %q", got, want)
		}
	}
	checkTree(canonicalParentKey(a), a.Key())
	p.moveLocation(1)
	if p.locations.queryLocations == nil {
		t.Fatal("moving past Live discarded Location result")
	}
	key = axql.OpaqueLocationKey("", canonicalParentKey(a))
	if !apply() {
		t.Fatalf("parent: %s", p.axql.errText)
	}
	checkTree(canonicalParentKey(a))
	key = axql.OpaqueLocationKey("", "missing")
	if apply() || !p.inAXQL() {
		t.Fatal("stale Location replaced prior scope")
	}
	p.handle(ev{t: evRune, r: ';'})
	checkTree(canonicalParentKey(a))
	p.handle(ev{t: evEsc})
	if p.hasQueryScope() || !p.locations.hidden || p.locations.selected.Location != b {
		t.Fatalf("Location state not restored: %+v", p.locations.selected)
	}
	key = axql.OpaqueLocationKey("", a.Key())
	if !apply() {
		t.Fatal(p.axql.errText)
	}
	p.moveLocation(0)
	p.handle(ev{t: evEnter})
	if p.hasQueryScope() || p.locations.selected != (locationRow{}) || len(p.choice.Picked) != 0 {
		t.Fatal("All Locations did not exit cleanly")
	}
}

func TestAXQLModeLocationNavigationDropsHiddenMarks(t *testing.T) {
	a, b := historyLocation("work", "a"), historyLocation("work", "b")
	p := newAXQLFixture(t, []session.Session{
		{Details: session.Details{ID: "one", Harness: "codex"}},
		{Details: session.Details{ID: "two", Harness: "codex"}},
	}, map[string]view.RowMeta{
		"one": {Runtime: state.Runtime{State: state.Live}},
		"two": {Runtime: state.Runtime{State: state.Live}},
	}).picker
	inv := mux.Inventory{
		Scope:        "tmux:fixture",
		Windows:      map[string]mux.LocationRecord{a.Key(): {Location: a}, b.Key(): {Location: b}},
		LiveSessions: map[string]mux.Pane{"one": {Location: a}, "two": {Location: b}},
	}
	p.applyLocationsWithRecords(&inv, nil, inv.Windows, nil)
	p.AXQL = func(context.Context, service.AXQLRequest, bool) (service.AXQLResponse, error) {
		return service.AXQLResponse{
			Kind: "select", Entity: "locations", Columns: []string{"name"}, Rows: [][]any{{"a"}, {"b"}},
			Keys: []string{axql.OpaqueLocationKey("", a.Key()), axql.OpaqueLocationKey("", b.Key())}, Total: 2,
		}, nil
	}
	openInlineAXQL(p, "SELECT name FROM locations")
	p.runAXQLQuery()
	locationKeys(p, "a")
	if !p.locations.focused || p.locations.queryLocations == nil {
		t.Fatalf("Location Apply failed: %s", p.axql.errText)
	}
	for range p.locations.visible {
		if p.locations.selected.Location == a {
			break
		}
		locationKeys(p, "j")
	}
	locationKeys(p, "lVH")
	if !p.locations.focused || !p.marks["one"] {
		t.Fatalf("failed to mark A: %v", p.marks)
	}
	locationKeys(p, "jl")
	if !slices.Equal(testMatchIDs(p), []string{"two"}) || p.locations.focused {
		t.Fatalf("expected only B in Sessions: %v", testMatchIDs(p))
	}
	var archived []string
	p.OnArchive = func(changes []ArchiveChange) map[string]error {
		for _, change := range changes {
			archived = append(archived, change.Session.ID)
		}
		return nil
	}
	locationKeys(p, "D")
	if !slices.Equal(archived, []string{"two"}) {
		t.Fatalf("archive targeted hidden mark instead of B: %v", archived)
	}
}

func TestAXQLModeHiddenSidebarCannotRegainFocus(t *testing.T) {
	p := newAXQLFixture(t, []session.Session{{Details: session.Details{ID: "one", Harness: "codex"}}}, map[string]view.RowMeta{"one": {}}).picker
	a := historyLocation("work", "a")
	inv := mux.Inventory{Scope: "tmux:fixture", Windows: map[string]mux.LocationRecord{a.Key(): {Location: a}}}
	p.applyLocationsWithRecords(&inv, nil, inv.Windows, nil)
	p.axqlLastQuery = "SELECT id FROM sessions"
	locationKeys(p, "H;")
	p.handle(ev{t: evShiftEnter})
	locationKeys(p, "B;")
	if p.inAXQL() || p.sidebarWidth() != 0 || p.locations.focused {
		t.Fatal("hidden Location sidebar retained native focus")
	}
	var prompt string
	p.confirmFn = func(msg string) bool { prompt = msg; return false }
	locationKeys(p, "x")
	if !strings.Contains(prompt, "1 selected row") {
		t.Fatalf("x did not target visible Session: %q", prompt)
	}
	var archived string
	p.OnArchive = func(changes []ArchiveChange) map[string]error {
		archived = changes[0].Session.ID
		return nil
	}
	locationKeys(p, "D")
	if archived != "one" {
		t.Fatalf("D targeted %q instead of visible Session", archived)
	}

	// Park the results with Location focus, then hide the sidebar in AX.
	locationKeys(p, ";H;B;")
	if !p.axqlResultsActive() || p.sidebarWidth() != 0 || p.locations.focused {
		t.Fatal("hidden Location sidebar retained AXQL focus")
	}
}

func TestAXQLModeApplyDrainsQueuedActions(t *testing.T) {
	for _, tc := range []struct {
		name     string
		pageSize int
		busy     bool
	}{
		{"cached", 2, false},
		{"before busy indicator", 1, false},
		{"during busy indicator", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newAXQLFixture(t, []session.Session{
				{Details: session.Details{ID: "one", Harness: "codex"}},
				{Details: session.Details{ID: "two", Harness: "codex"}},
			}, map[string]view.RowMeta{"one": {}, "two": {}}).picker
			p.axqlPageSize = tc.pageSize
			p.axqlBusyDelay = time.Hour
			openInlineAXQL(p, "SELECT id FROM sessions ORDER BY id")
			p.runAXQLQuery()
			if resp, ok := p.axql.currentResp(); !ok || resp.HasMore != (tc.pageSize == 1) {
				t.Fatalf("unexpected first page: %+v", resp)
			}
			var archives atomic.Int32
			p.OnArchive = func(changes []ArchiveChange) map[string]error {
				archives.Add(int32(len(changes)))
				return nil
			}
			collecting, release := make(chan struct{}), make(chan struct{})
			query := p.AXQL
			p.AXQL = func(ctx context.Context, req service.AXQLRequest, write bool) (service.AXQLResponse, error) {
				if req.Cursor != "" {
					close(collecting)
					select {
					case <-release:
					case <-ctx.Done():
						return service.AXQLResponse{}, ctx.Err()
					}
				}
				return query(ctx, req, write)
			}
			stale := []ev{{t: evRune, r: 'D'}, {t: evHold, r: 'j', holdOn: true}, {t: evHold, r: 'j'}, {t: evMouse, m: mouseEvent{action: mouseUp}}, {t: evRune, r: 'i'}, {t: evRune, r: 'D'}}
			if tc.busy {
				p.axqlBusyDelay = time.Millisecond
				// Each send must reach the busy loop before collection completes.
				p.sc.events = make(chan ev)
			} else if tc.pageSize == 2 {
				pushScreenEvents(p.sc, ev{t: evRune, r: 'a'})
				pushScreenEvents(p.sc, stale...)
			}
			pw := attachPipeWatcher(t, p)
			done := make(chan error, 1)
			go func() { done <- p.runEventLoop(nil, func(Choice) error { return nil }) }()
			send := func(e ev) {
				t.Helper()
				select {
				case p.sc.events <- e:
				case <-time.After(2 * time.Second):
					t.Fatal("input not consumed")
				}
			}
			if tc.pageSize == 1 {
				send(ev{t: evRune, r: 'a'})
				select {
				case <-collecting:
				case <-time.After(2 * time.Second):
					t.Fatal("Apply did not request the remaining page")
				}
				for _, e := range stale {
					send(e)
				}
				close(release)
			}
			pw.waitContains(t, "Sessions:2", 2*time.Second)
			send(ev{t: evEOF})
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("picker did not accept fresh EOF after Apply")
			}
			if archives.Load() != 0 || len(p.dismissed) != 0 || p.mode != mNormal || len(p.matches) != 2 || p.holdKey != 0 {
				t.Fatalf("AXQL input reached native picker: archives=%d mode=%v rows=%v hold=%q", archives.Load(), p.mode, testMatchIDs(p), p.holdKey)
			}
			locationKeys(p, "D")
			if archives.Load() != 1 {
				t.Fatal("fresh native D was discarded")
			}
		})
	}
}

func TestAXQLModeApplyDuringQueuedPaste(t *testing.T) {
	const paste = "\x1b[200~D界D\x1b[201~"
	// Include unread input, every partial bracket (notably ESC[200 | ~),
	// a split UTF-8 rune, and an entirely buffered paste.
	for split := 0; split <= len(paste); split++ {
		t.Run("after-byte-"+strconv.Itoa(split), func(t *testing.T) {
			p := newAXQLFixture(t, []session.Session{{Details: session.Details{ID: "one", Harness: "codex"}}}, nil).picker
			archives := 0
			p.OnArchive = func(changes []ArchiveChange) map[string]error {
				archives += len(changes)
				return nil
			}
			openInlineAXQL(p, "SELECT id FROM sessions")
			p.runAXQLQuery()
			if !bracketedPasteMode.Load() {
				t.Fatal("expected paste reporting in AXQL")
			}
			const input = paste + "V"
			reader := strings.NewReader(input)
			decodeInputWithPaste(func(time.Duration) (byte, error) {
				if len(input)-reader.Len() == split {
					locationKeys(p, "a")
					if p.inAXQL() || !p.axqlFilter.active || bracketedPasteMode.Load() {
						t.Fatal("Apply did not return to native input")
					}
				}
				return reader.ReadByte()
			}, p.sc.events, nil, &bracketedPasteMode)
			for len(p.sc.events) != 0 {
				p.handle(<-p.sc.events)
			}
			if archives != 0 || !slices.Equal(testMatchIDs(p), []string{"one"}) {
				t.Fatalf("pasted D reached native actions: archives=%d rows=%v", archives, testMatchIDs(p))
			}
			if p.inNonEditorPaste || !p.marks["one"] {
				t.Fatal("native V immediately after the paste did not mark the Session")
			}
			locationKeys(p, "D")
			if archives != 1 {
				t.Fatalf("fresh native D: got %d archives, want 1", archives)
			}
		})
	}
}

func TestAXQLModeVerifiedHostsBothPickers(t *testing.T) {
	local := session.Session{Details: session.Details{ID: "r1", Harness: "codex"}}
	remote := local
	remote.Host = "east"
	p := newAXQLFixture(t, []session.Session{local, remote}, nil).picker
	var calls atomic.Int32
	svc := newPickerScopeService(nil, true, &calls)
	p.AXQL = func(ctx context.Context, r service.AXQLRequest, write bool) (service.AXQLResponse, error) {
		r.OwnerHistory = true
		return svc.AXQL(ctx, r, write)
	}
	key := service.VerifiedAXQLHostKey("east")
	p.Hosts = []view.HostStatus{{Name: "east", State: view.HostOnline, AXQLKey: key}}
	a := historyLocation("work", "api")
	inv := mux.Inventory{Scope: "tmux:fixture", Windows: map[string]mux.LocationRecord{a.Key(): {Location: a}}}
	peer := historyLocation("peer", "remote")
	p.RemoteLocations = []RemoteLocation{{Host: "east", LocationRecord: mux.LocationRecord{Location: peer}}}
	p.syncLocationPeers()
	p.applyLocationsWithRecords(&inv, nil, inv.Windows, nil)
	openInlineAXQL(p, "SELECT status AS name FROM hosts WHERE name = 'east'")
	p.runAXQLQuery()
	before := calls.Load()
	if !p.applyAXQLFilterFromResults() || calls.Load() != before || len(p.matches) != 1 || p.Sessions[p.matches[0]].Host != "east" {
		t.Fatalf("host apply: %v %s %s", p.matches, p.axql.errText, p.axql.notice)
	}
	found := false
	for _, r := range p.locations.visible {
		if r.SessionID != "" && r.host != "east" {
			t.Fatalf("unrelated Location: %+v", r)
		}
		if r.host == "east" && r.Location == peer {
			found = true
		}
	}
	if !found {
		t.Fatal("missing verified peer Location")
	}
	p.Hosts[0].AXQLKey = service.VerifiedAXQLHostKey("replacement")
	p.syncLocationPeers()
	p.locations.filterRows()
	p.recompute()
	if len(p.matches) != 0 || p.locations.queryAllowsHost("east") {
		t.Fatal("reused alias inherited Host scope")
	}
	p.handle(ev{t: evEsc})
	if p.hasQueryScope() || len(p.matches) != 2 {
		t.Fatal("Esc did not restore native hosts")
	}
	p.Hosts[0].AXQLKey = key
	p.handle(ev{t: evRune, r: ';'})
	rs := p.axql.activeResult()
	rs.pages[0].VerifiedHosts = nil
	if p.applyAXQLFilterFromResults() || p.hasQueryScope() {
		t.Fatal("unverified snapshot matched current alias")
	}
}
