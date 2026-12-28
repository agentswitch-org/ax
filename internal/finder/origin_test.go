package finder

import (
	"encoding/base64"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestPickerStartsOnOriginAndDoesNotFollowItOnRefresh(t *testing.T) {
	p := mousePicker(t, "stacked")
	dst := mux.Location{SessionID: "space", WindowID: "tab"}
	inv := &mux.Inventory{Scope: "herdr-app:test", Origin: dst, OriginPane: "t2", Windows: map[string]mux.LocationRecord{dst.Key(): {Location: dst}}, LiveSessions: map[string]mux.Pane{
		"1": {ID: "t1", Location: dst}, "2": {ID: "t2", Location: dst},
	}}
	p.lastSession, p.selfID = "1", "1" // a stale inherited ID must not win over the originating pane
	p.groupBy = "dir"
	p.collapsed = map[string]bool{}
	for _, s := range p.Sessions {
		key, _ := p.pivotKey(s)
		p.collapsed[key] = true
	}
	v := p.View
	v.Inventory = inv
	p.applyInitialLoad(v, false)
	if cur, ok := p.cur(); !ok || cur.ID != "2" || p.selfID != "2" || p.locations.focused || !p.locations.selected.liveOnly {
		t.Fatalf("opened with %+v, here=%q locations=%+v", cur, p.selfID, p.locations.selected)
	}
	if !p.restoreCursorRef(rowRef{sessionKey: "1"}) {
		t.Fatal("missing other Session")
	}
	p.applyReindex(HostUpdate{Inventory: inv, Config: p.Config, Sessions: p.Sessions, Meta: p.Meta})
	if cur, ok := p.cur(); !ok || cur.ID != "1" {
		t.Fatalf("refresh stole selection: %+v", cur)
	}
	if !meta.OpenedAt("2").IsZero() {
		t.Fatal("selecting the origin acknowledged it")
	}
	inv.OriginPane = "gone"
	if got := originSession(inv, "1"); got != "" {
		t.Fatalf("guessed a sibling: %q", got)
	}
}

func TestOpeningTaggedWorkerRequiresOriginNotLastSelection(t *testing.T) {
	p := newTestPicker([]session.Session{
		{Details: session.Details{ID: "root"}},
		{Details: session.Details{ID: "worker", Labels: []string{"ax.parent=root"}}},
	}, nil)
	p.lastSession = "worker"
	p.selectOpeningSession()
	if cur, ok := p.cur(); !ok || cur.ID != "root" || p.stateLabel() != "Top-level" {
		t.Fatalf("last selection broadened default state: %s, %+v", p.stateLabel(), cur)
	}
	p.selfID = "worker"
	p.selectOpeningSession()
	if cur, ok := p.cur(); !ok || cur.ID != "worker" || p.stateLabel() != "All + subagents" {
		t.Fatalf("origin worker was not revealed: %s, %+v", p.stateLabel(), cur)
	}
}

func TestRevealArchivedOriginAndRecent(t *testing.T) {
	p := mousePicker(t, "stacked")
	dst := mux.Location{Instance: "mux", SessionID: "s", WindowID: "w"}
	v := p.View
	v.Inventory = &mux.Inventory{Scope: "tmux:fixture", Origin: dst, OriginPane: "%1",
		Windows:      map[string]mux.LocationRecord{dst.Key(): {Location: dst}},
		LiveSessions: map[string]mux.Pane{"1": {ID: "%1", Location: dst}}}
	v.Sessions[1].Archived, v.Sessions[1].Subagent = true, true
	v.Sessions[2].LastOpened = time.Now()
	p.scope, p.archive = scopeWorking, retention.ActiveOnly
	p.groupBy, p.collapsed = "dir", map[string]bool{}
	p.applyInitialLoad(v, false)
	check := func(want string) {
		t.Helper()
		if s, ok := p.cur(); !ok || s.ID != want || p.locations.focused || p.previewFocused {
			t.Fatalf("want %s, got %+v, notice %q", want, s, p.notice)
		}
	}
	check("1")
	for _, sidebar := range []bool{true, false} {
		group, _ := p.pivotKey(p.Sessions[0])
		p.collapsed[group] = true
		p.scope, p.archive = scopeNeedsYou, retention.ActiveOnly
		p.committed, p.query = mFilter, "never matches"
		p.hostFilter, p.groupFilter = "other", "other"
		p.locations.focused = sidebar
		p.locations.selectRow(locationRow{unlocated: true})
		p.recompute()
		p.handle(ev{t: evRune, r: '.'})
		check("1")
	}
	p.Inventory.OriginPane = "%shell"
	p.handle(ev{t: evRune, r: '.'})
	check("2")
	if p.notice != "jumped to last opened" {
		t.Fatal(p.notice)
	}
	for i := range p.Sessions {
		p.Sessions[i].LastOpened = time.Time{}
	}
	p.handle(ev{t: evRune, r: '.'})
	if p.notice != "no origin or recent session" {
		t.Fatal(p.notice)
	}
}

func TestYankSessionTargetAndOrigin(t *testing.T) {
	p := mousePicker(t, "stacked")
	t.Setenv("PATH", t.TempDir()) // exercise OSC 52 without touching a real clipboard
	out, err := os.CreateTemp(t.TempDir(), "osc")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	p.sc.out = out
	dst := mux.Location{SessionID: "space", WindowID: "work"}
	inv := &mux.Inventory{Scope: "tmux:fixture", Origin: dst, OriginPane: "%1",
		Windows:      map[string]mux.LocationRecord{dst.Key(): {Location: dst}},
		LiveSessions: map[string]mux.Pane{"1": {ID: "%1", Location: dst}, "2": {ID: "%2", Location: dst}}}
	p.Sessions[1].Archived = true
	p.Sessions[2].LastOpened = time.Now()
	p.applyLocations(inv, nil)
	p.chooseLocation(locationRow{Location: dst})
	var copied strings.Builder
	press := func(key rune, id, notice string) {
		t.Helper()
		p.handle(ev{t: evRune, r: key})
		if id != "" {
			copied.WriteString("\x1b]52;c;" + base64.StdEncoding.EncodeToString([]byte(id)) + "\x07")
		}
		got, err := os.ReadFile(out.Name())
		if err != nil || string(got) != copied.String() || view.StripANSI(p.notice) != notice {
			t.Fatalf("%c: %q, %q, %v", key, got, p.notice, err)
		}
	}
	press('y', "2", "yanked 2")
	press('Y', "1", "yanked 1 (origin)")
	p.locations.focused = true
	press('Y', "1", "yanked 1 (origin)")
	press('y', "1", "yanked 1 (space / work)")
	inv.OriginPane = "%shell"
	press('y', "2", "yanked 2 (space / work)")
	press('Y', "2", "yanked 2 (last opened)")
	delete(inv.LiveSessions, "2")
	press('y', "1", "yanked 1")
	delete(inv.LiveSessions, "1")
	press('y', "", "no live session in location")
	p.Sessions[2].LastOpened = time.Time{}
	press('Y', "", "no origin or recent session")
}

func TestReopenSelectedTargetWithSameSession(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dst := mux.Location{Instance: "server", SessionID: "space", WindowID: "tab", Window: "work"}
	other := dst
	other.WindowID = "other" // same label, different Target
	inv := &mux.Inventory{Scope: "herdr-app:test", Origin: dst, OriginPane: "t2",
		Windows:      map[string]mux.LocationRecord{dst.Key(): {Location: dst}, other.Key(): {Location: other}},
		LiveSessions: map[string]mux.Pane{"1": {ID: "t1", Location: other}, "2": {ID: "t2", Location: dst}},
	}
	open := func() *picker {
		p := newTestPicker([]session.Session{{Details: session.Details{ID: "1"}}, {Details: session.Details{ID: "2"}}}, nil)
		prefs := loadPrefs()
		p.lastSession, p.lastTargets = prefs.LastSession, prefs.LastTargets
		p.Inventory = inv
		p.applyInitialLoad(p.View, true)
		return p
	}
	if err := savePrefs(uiPrefs{LastSession: "2"}); err != nil {
		t.Fatal(err)
	}
	p := open()
	p.chooseLocation(locationRow{Location: dst})
	if !p.handle(ev{t: evEnter}) {
		t.Fatal("Enter did not leave the picker")
	}
	if picked := p.finish().Picked; len(picked) != 1 || picked[0].ID != "2" {
		t.Fatalf("expected Session 2 at the selected Target, got %v", picked)
	}
	dst.Window = "renamed"
	inv.Windows[dst.Key()] = mux.LocationRecord{Location: dst}
	p = open()
	if s, ok := p.cur(); !ok || s.ID != "2" || len(p.matches) != 1 || p.locations.selected.Location != dst || p.locations.focused {
		t.Fatalf("reopened with selection %+v, Sessions %v", p.locations.selected, p.matches)
	}
	p.chooseLocation(locationRow{liveOnly: true})
	p.applyReindex(HostUpdate{Inventory: inv, Config: p.Config, Sessions: p.Sessions, Meta: p.Meta})
	if !p.locations.selected.liveOnly {
		t.Fatal("refresh reapplied the remembered Target")
	}
	p.finish()
	if p = open(); !p.locations.selected.liveOnly || len(p.matches) != 2 {
		t.Fatal("leaving the Target filter did not clear it for next time")
	}
}

func TestPaneOnlyRenameUsesSessionIdentityWhenKnown(t *testing.T) {
	const uuid = "d3a0a696-0af9-4dd3-8f51-47af20158225"
	for _, scenario := range []string{"verified", "unknown", "unsafe", "tag only", "switched", "moved", "gone"} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			loc := mux.Location{Instance: "server", SessionID: "$0", WindowID: "@1"}
			pane := mux.Pane{Location: loc, ID: "%1", Locator: "work:1.0", Cmd: "claude", Agent: "claude", SessionID: uuid, SessionVerified: true}
			switch scenario {
			case "unknown":
				pane.SessionID, pane.SessionVerified = "", false
			case "unsafe":
				pane.SessionID = "../unsafe"
			case "tag only":
				pane.Tag, pane.SessionVerified = uuid, false
			}
			m := &shellTargetMux{inv: mux.Inventory{Scope: "tmux:fixture", Panes: []mux.Pane{pane}}}
			u := HostUpdate{Config: config.Default()}
			u.DiscoverLocal(m, nil, nil, false)
			if len(u.Sessions) != 1 || u.Sessions[0].LivePane != pane.ID {
				t.Fatalf("expected one native row: %+v", u.Sessions)
			}
			p := newTestPicker(u.Sessions, u.Meta)
			p.Config, p.mx, p.Inventory = u.Config, m, u.Inventory
			row := u.Sessions[0]
			const other = "3f75bc22-9230-4a2e-ae26-42bfb63519eb"
			switch scenario {
			case "switched":
				pane.SessionID = other
				m.inv.Panes = []mux.Pane{pane}
			case "moved":
				pane.Location.WindowID = "@2"
				m.inv.Panes = []mux.Pane{pane}
			case "gone":
				m.inv.Panes = nil
			}
			p.applyRename(row, "review")
			if scenario == "switched" || scenario == "moved" || scenario == "gone" {
				if !strings.Contains(p.notice, "changed") || p.Sessions[0].Name != row.Name || meta.Load(uuid).Name != "" || meta.Load(other).Name != "" || meta.Load(row.ID).Name != "" {
					t.Fatalf("stale rename: row=%+v notice=%q", p.Sessions[0], p.notice)
				}
				return
			}
			want, untouched := row.ID, uuid
			if scenario == "verified" {
				want, untouched = uuid, row.ID
			}
			if meta.Load(want).Name != "review" || meta.Load(untouched).Name != "" || p.Sessions[0].Name != "review" {
				t.Fatalf("wrong identity: want %s, row=%+v notice=%q", want, p.Sessions[0], p.notice)
			}
		})
	}
}

func TestReopenLastShownWithoutOrigin(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	rows := []session.Session{{Details: session.Details{ID: "1"}, LastOpened: time.Now()}, {Details: session.Details{ID: "2"}}}
	p := newTestPicker(rows, nil)
	if !p.restoreCursorRef(rowRef{sessionKey: "2"}) {
		t.Fatal("missing Session")
	}
	p.finish()
	q := newTestPicker(rows, nil)
	q.lastSession = loadPrefs().LastSession
	q.selectOpeningSession()
	if s, ok := q.cur(); !ok || s.ID != "2" {
		t.Fatal("lost last shown Session", s)
	}
	q.lastSession = "deleted"
	q.selectOpeningSession()
	if s, _ := q.cur(); s.ID != "1" {
		t.Fatal("did not fall back to most recently opened")
	}
}

func TestLinkedOriginTakesPriorityOverRememberedTarget(t *testing.T) {
	p := mousePicker(t, "stacked")
	here := mux.Location{Instance: "tmux-server", SessionID: "$1", WindowID: "@1"}
	link := here
	link.SessionID = "$2"
	old := here
	old.WindowID = "@2"
	inv := &mux.Inventory{Scope: "tmux:example", Origin: here, OriginPane: "%3",
		Windows:      map[string]mux.LocationRecord{here.Key(): {Location: here}, link.Key(): {Location: link}, old.Key(): {Location: old}},
		LiveSessions: map[string]mux.Pane{"2": {ID: "%3", Location: link}, "1": {ID: "%4", Location: old}},
	}
	p.lastTargets = map[string]string{inv.Scope: old.Key()}
	p.lastSession = "1"
	v := p.View
	v.Inventory = inv
	p.applyInitialLoad(v, false)
	if s, ok := p.cur(); !ok || s.ID != "2" || !p.locations.selected.liveOnly {
		t.Fatalf("opened with session %q and target %+v", s.ID, p.locations.selected)
	}
	inv.LiveSessions["1"] = mux.Pane{ID: "%3", Location: here}
	if s := originSession(inv, "1"); s != "" {
		t.Fatalf("ambiguous origin selected %q", s)
	}
}
