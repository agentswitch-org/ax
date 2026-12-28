package finder

import (
	"errors"
	"os"
	"path/filepath"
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

func TestApplyRenamePersistsAndUpdatesInMemory(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)

	p := newTestPicker([]session.Session{
		{Details: session.Details{ID: "a", Name: "old-name"}},
		{Details: session.Details{ID: "b", Name: "untouched"}},
	}, map[string]view.RowMeta{})

	p.applyRename(p.Sessions[0], "new-name")

	if p.Sessions[0].Name != "new-name" {
		t.Fatalf("in-memory row a should be renamed, got %q", p.Sessions[0].Name)
	}
	if p.Sessions[1].Name != "untouched" {
		t.Fatalf("row b should be untouched, got %q", p.Sessions[1].Name)
	}
	if got := meta.Load("a").Name; got != "new-name" {
		t.Fatalf("meta sidecar for a should persist the new name, got %q", got)
	}
	if got := meta.Load("b").Name; got != "" {
		t.Fatalf("meta sidecar for b should not be written, got %q", got)
	}
}

func TestRenameRowWithoutRemoteWriter(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)

	p := newTestPicker([]session.Session{{Details: session.Details{ID: "r", Name: "remote-name"}, Host: "otherhost"}}, map[string]view.RowMeta{})
	p.renameRow()
	if p.Sessions[0].Name != "remote-name" || !strings.Contains(p.notice, "otherhost") {
		t.Fatalf("missing writer: name=%q notice=%q", p.Sessions[0].Name, p.notice)
	}
}

func TestRemoteRenameFollowsOwnerAcrossPickerUpdates(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	h := config.Host{Name: "peer", Transport: "ssh peer"}
	s := session.Session{Details: session.Details{ID: "same", Name: "old"}, Host: h.Name}
	local, other := s, s
	local.Host, other.Host = "", "other"
	stale := []session.Session{s, local, other}
	p := newTestPicker(append([]session.Session(nil), stale...), nil)
	p.Config.Hosts = []config.Host{h}
	out, err := os.CreateTemp(t.TempDir(), "terminal")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	p.sc = &screen{out: out, cols: 120, rows: 24, events: make(chan ev, 8)}
	writes := make(chan string, 2)
	release := make(chan error, 1)
	defer close(release)
	p.RemoteRename = func(host config.Host, id, name string) error {
		writes <- host.Transport + "/" + id + ":" + name
		return <-release
	}
	p.sc.events <- ev{t: evEsc}
	p.renameRow()
	if len(p.renames) != 0 {
		t.Fatal("cancel started a write")
	}
	p.sc.events <- ev{t: evRune, r: '!'}
	p.sc.events <- ev{t: evEnter}
	p.renameRow()
	if !strings.Contains(p.toolbarAlert(), "Renaming") || p.Sessions[0].Name != "old" {
		t.Fatal("missing pending feedback or premature rename")
	}
	p.sc.events <- ev{t: evEsc}
	p.renameRow()
	if len(p.sc.events) != 1 {
		t.Fatal("pending rename allowed another prompt")
	}
	<-p.sc.events
	p.cursor = 1
	finish := func(err error) {
		t.Helper()
		release <- err
		select {
		case r := <-p.renameReady:
			p.finishRemoteRename(r)
		case <-time.After(2 * time.Second):
			t.Fatal("remote rename did not complete")
		}
	}
	finish(nil)
	if len(writes) != 1 || <-writes != "ssh peer/same:old!" || p.cursorRef().sessionKey != "same" {
		t.Fatal("wrong write or focus moved to the renamed Session")
	}
	check := func(name string) {
		t.Helper()
		for _, row := range p.Sessions {
			if row.Host == h.Name && row.Name != name || row.Host != h.Name && row.Name != "old" {
				t.Fatalf("wrong owner or name: %+v", row)
			}
		}
	}
	check("old!")
	p.applyReindex(HostUpdate{Sessions: stale, Config: p.Config})
	check("old!")
	if stale[0].Name != "old" || meta.Load("same").Name != "" {
		t.Fatal("remote rename mutated the input snapshot or local metadata")
	}
	// A second edit can finish before the first peer poll. Neither the
	// original report nor one showing the intermediate name may undo it.
	p.restoreCursorRef(rowRef{sessionKey: session.Key(s)})
	cur, ok := p.cur()
	if !ok || cur.Host != h.Name {
		t.Fatal("lost remote row")
	}
	p.startRemoteRename(cur, "twice")
	p.applyReindex(HostUpdate{Sessions: stale, Config: p.Config})
	check("old!")
	finish(nil)
	check("twice")
	for _, name := range []string{"old", "old!", "twice"} {
		stale[0].Name = name
		p.applyReindex(HostUpdate{Sessions: stale, Config: p.Config})
		check("twice")
	}
	stale[0].Name = "old"
	p.applyReindex(HostUpdate{Sessions: stale, Config: p.Config})
	check("old")
	p.restoreCursorRef(rowRef{sessionKey: session.Key(s)})
	p.sc.events <- ev{t: evRune, r: '?'}
	p.sc.events <- ev{t: evEnter}
	p.renameRow()
	finish(errors.New("offline"))
	check("old")
	if !strings.Contains(p.notice, "offline") || len(p.renames) != 0 {
		t.Fatalf("failure hidden or retry blocked: %q", p.notice)
	}
}

func TestMetadataEditsReportWriteFailure(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocked, nil, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", blocked)
	for _, edit := range []string{"rename", "labels"} {
		t.Run(edit, func(t *testing.T) {
			s := session.Session{Details: session.Details{ID: "a", Name: "original", Labels: []string{"original"}}}
			p := newTestPicker([]session.Session{s}, nil)
			if edit == "rename" {
				p.applyRename(s, "changed")
			} else {
				p.applyLabelEdit([]session.Session{s}, "changed")
			}
			if p.Sessions[0].Name != "original" || strings.Join(p.Sessions[0].Labels, ",") != "original" {
				t.Fatalf("failed write changed the visible row: %+v", p.Sessions[0])
			}
			if !strings.Contains(p.notice, "save") {
				t.Fatalf("write failure was hidden: %q", p.notice)
			}
		})
	}
}

func TestMetadataEditsSurviveQueuedSnapshots(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	local := session.Session{Details: session.Details{ID: "same", Name: "old", Labels: []string{"old"}}}
	remote := local
	remote.Host = "remote"
	p := newTestPicker([]session.Session{local, remote}, nil)
	p.applyRename(local, "renamed")
	p.applyLabelEdit([]session.Session{local}, "-old", "new")
	stale := []session.Session{local, remote}
	p.applyReindex(HostUpdate{Sessions: stale, Config: p.Config})
	for _, s := range p.Sessions {
		if s.Host == "" && (s.Name != "renamed" || strings.Join(s.Labels, ",") != "new") {
			t.Fatalf("queued snapshot undid a saved edit: %+v", s)
		}
		if s.Host != "" && (s.Name != "old" || strings.Join(s.Labels, ",") != "old") {
			t.Fatalf("local edit changed remote metadata: %+v", s)
		}
	}
	if stale[0].Name != "old" || strings.Join(stale[0].Labels, ",") != "old" {
		t.Fatal("refresh mutated its source snapshot")
	}
	if err := meta.Update(local.ID, func(m *meta.Meta) { m.Name = "external" }); err != nil {
		t.Fatal(err)
	}
	p.applyReindex(HostUpdate{Sessions: stale, Config: p.Config})
	for _, s := range p.Sessions {
		if s.Host == "" && s.Name != "external" {
			t.Fatalf("picker hid a later metadata change: %+v", s)
		}
	}
}

func TestPickerEditsInvalidateOnlyStaleIndexes(t *testing.T) {
	for _, withMux := range []bool{false, true} {
		p := mousePicker(t, "stacked")
		row := session.Session{Details: session.Details{ID: "archived", Name: "old", Archived: true}}
		seed := meta.Meta{Name: row.Name}
		seed.SetArchive(true, "")
		if err := meta.Save(row.ID, seed); err != nil {
			t.Fatal(err)
		}
		p.Config.DefaultLocation = "all" // keep the stopped row visible when the mux first appears
		p.Sessions, p.archive = []session.Session{row}, retention.ArchivedOnly
		p.recompute()
		stale := HostUpdate{Config: p.Config, Sessions: []session.Session{row}, metadataApplied: true, locationRevision: p.locations.revision}
		if withMux {
			stale.Inventory = &mux.Inventory{Scope: "tmux:fixture"}
		}
		runPopupEvs(t, p, ev{t: evRune, r: 'R'}, ev{t: evRune, r: '!'}, ev{t: evEnter})
		runPopupEvs(t, p, ev{t: evRune, r: 'T'}, ev{t: evRune, r: 'a'}, ev{t: evRune, r: 'a'}, ev{t: evEnter}, ev{t: evEsc})
		p.applyReindex(stale)
		got, ok := p.cur()
		saved := meta.Load(row.ID)
		if !ok || got.Name != "old!" || strings.Join(got.Labels, ",") != "a" || !got.Archived ||
			saved.Name != got.Name || strings.Join(saved.Labels, ",") != "a" || !saved.Archived || !saved.ArchiveEdit.Equal(seed.ArchiveEdit) {
			t.Fatalf("mux=%v: stale snapshot overwrote edits: %+v, saved=%+v", withMux, got, saved)
		}
		stale.locationRevision = p.locations.revision
		stale.Sessions[0].Name = "later"
		p.applyReindex(stale)
		if s, ok := p.cur(); !ok || s.Name != "later" {
			t.Fatalf("later index ignored: %+v", s)
		}
	}
}

func TestMetadataEditsPreserveMalformedFile(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := meta.Save("session", meta.Meta{Name: "original"}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(os.Getenv("XDG_STATE_HOME"), "ax", "meta", "session.json")
	const damaged = `{"name":`
	if err := os.WriteFile(file, []byte(damaged), 0600); err != nil {
		t.Fatal(err)
	}
	s := session.Session{Details: session.Details{ID: "session", Name: "original"}}
	p := newTestPicker([]session.Session{s}, nil)
	p.applyRename(s, "changed")
	if p.Sessions[0].Name != "original" || !strings.Contains(p.notice, "save") {
		t.Fatalf("failed metadata read was hidden: row=%q notice=%q", p.Sessions[0].Name, p.notice)
	}
	if got, err := os.ReadFile(file); err != nil || string(got) != damaged {
		t.Fatalf("failed edit replaced metadata: %q, %v", got, err)
	}
}

func TestMetadataEditUsesSavedResult(t *testing.T) {
	for _, action := range []string{"rename", "label"} {
		t.Run(action, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			s := session.Session{Details: session.Details{ID: "session", Name: "old", Labels: []string{"old"}}}
			p := newTestPicker([]session.Session{s}, nil)
			if err := meta.Save(s.ID, meta.Meta{Name: "external", Labels: []string{"external"}}); err != nil {
				t.Fatal(err)
			}
			if action == "rename" {
				p.applyRename(s, "renamed")
			} else {
				p.applyLabelEdit([]session.Session{s}, "added")
			}
			saved := meta.Load(s.ID)
			got := p.Sessions[0]
			if got.Name != saved.Name || strings.Join(got.Labels, ",") != strings.Join(saved.Labels, ",") {
				t.Fatalf("visible metadata differs from saved result: row=%+v saved=%+v", got, saved)
			}
		})
	}
}
