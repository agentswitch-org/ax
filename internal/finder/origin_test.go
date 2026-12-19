package finder

import (
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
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
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const uuid = "d3a0a696-0af9-4dd3-8f51-47af20158225"
	for _, tc := range []struct{ key, known, persisted string }{{"pane-a", uuid, uuid}, {"pane-b", "", "pane-b"}, {"pane-c", "../unsafe", "pane-c"}} {
		p := newTestPicker([]session.Session{{Details: session.Details{ID: tc.key}, LivePane: "t1"}}, nil)
		p.locations.native = map[string]mux.Pane{tc.key: {ID: "t1", SessionID: tc.known}}
		p.applyRename(tc.key, "review")
		if meta.Load(tc.persisted).Name != "review" || p.Sessions[0].Name != "review" {
			t.Fatalf("lost live rename: %+v", tc)
		}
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
