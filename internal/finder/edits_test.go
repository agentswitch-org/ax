package finder

import (
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestJournalViewRefusesOwnerMutations(t *testing.T) {
	row := session.Session{Details: session.Details{ID: "observed", Harness: "omp"}}
	p := newTestPicker([]session.Session{row}, nil)
	p.OMPViews = service.OMPViews{row.ID: {NativeID: "pane-0123456789abcdef01234567"}}
	p.OnKill = func([]session.Session) error { t.Fatal("stop called for observed owner"); return nil }
	p.OnPlace = func(config.Config, []session.Session, []session.Session, mux.Location) (mux.Location, map[string]error) {
		t.Fatal("move called for observed owner")
		return mux.Location{}, nil
	}
	for _, action := range []keys.Action{keys.Permissions, keys.Move} {
		p.notice = ""
		if p.dispatch(action) || !strings.Contains(p.notice, "journal") || p.choice.Permissions != "" {
			t.Fatalf("%s did not reject a journal-only view: %q", action, p.notice)
		}
	}
	p.notice = ""
	p.placeSessions([]session.Session{row}, mux.Location{SessionID: "$1", WindowID: "@1"})
	if !strings.Contains(p.notice, "journal") {
		t.Fatalf("drag move did not report journal-only view: %q", p.notice)
	}
	p.confirmFn = func(msg string) bool { return strings.Contains(msg, "Hide") }
	p.dispatch(keys.Kill)
	if len(testMatchIDs(p)) != 0 {
		t.Fatal("journal row not hidden")
	}
}

func TestPeerJournalSelectionAfterRefresh(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	peer := session.Session{Host: "peer", Details: session.Details{ID: "same", Harness: "omp"}}
	p := newTestPicker(nil, nil)
	update := func(observed bool) {
		peer.ObservedOnly = observed
		p.applyHostUpdate(HostUpdate{Config: config.Default(), Sessions: []session.Session{peer}})
	}
	update(false)
	if !p.open() {
		t.Fatal("ordinary peer cannot open")
	}
	p.choice = Choice{}
	update(true)
	p.OnPlace = func(config.Config, []session.Session, []session.Session, mux.Location) (mux.Location, map[string]error) {
		t.Fatal("moved a journal-only peer")
		return mux.Location{}, nil
	}
	p.OnOpenWindows = func(config.Config, []session.Session, []session.Session, map[string]mux.Location) (int, error) {
		t.Fatal("reopened a journal-only peer")
		return 0, nil
	}
	for _, action := range []keys.Action{keys.Open, keys.OpenArgs, keys.OpenWin, keys.Permissions, keys.Move, keys.Bind} {
		p.notice = ""
		if p.dispatch(action) || !strings.Contains(p.notice, "journal") || len(p.choice.Picked) != 0 {
			t.Fatalf("peer %s escaped observation: %q %+v", action, p.notice, p.choice)
		}
	}
	if !p.dispatch(keys.Fork) || !p.choice.Fork || len(p.choice.Picked) != 1 || session.Key(p.choice.Picked[0]) != "peer/same" {
		t.Fatalf("lost saved-transcript Fork: %+v", p.choice)
	}
	p.OnKill = func([]session.Session) error { t.Fatal("stopped a journal-only peer"); return nil }
	p.confirmFn = func(msg string) bool { return strings.Contains(msg, "Hide") }
	p.dispatch(keys.Kill)
	if len(testMatchIDs(p)) != 0 {
		t.Fatal("peer journal not hidden")
	}
	p.resetView()
	p.choice = Choice{}
	update(false)
	p.OMPViews = service.OMPViews{peer.ID: {NativeID: "pane-0123456789abcdef01234567"}}
	if !p.open() || session.Key(p.choice.Picked[0]) != "peer/same" {
		t.Fatalf("stale or local observation blocked a peer: %q", p.notice)
	}
}

func TestLabelReplacePreservesConcurrentMetadataAndPartialFailure(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	row := session.Session{Details: session.Details{ID: "saved", Labels: []string{"team=red"}}}
	bad := session.Session{Details: session.Details{ID: "../invalid", Labels: []string{"team=old"}}}
	p := newTestPicker([]session.Session{row, bad}, nil)
	if err := meta.Save(row.ID, meta.Meta{Name: "external", Labels: []string{"team=red", "other"}}); err != nil {
		t.Fatal(err)
	}
	p.applyLabelEdit(p.Sessions, "-team", "team=blue")
	saved := meta.Load(row.ID)
	if !slices.Contains(saved.Labels, "team=blue") || !slices.Contains(saved.Labels, "other") || saved.Name != "external" || !strings.Contains(p.notice, bad.ID) {
		t.Fatalf("incorrect label transaction: %+v, %q", saved, p.notice)
	}
	for _, got := range p.Sessions {
		if got.ID == row.ID && !slices.Equal(got.Labels, saved.Labels) || got.ID == bad.ID && !slices.Equal(got.Labels, bad.Labels) {
			t.Fatalf("wrong visible row after partial failure: %+v", got)
		}
	}
}
