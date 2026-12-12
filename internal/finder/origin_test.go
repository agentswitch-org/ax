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
