package finder

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/meta"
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

	p.applyRename("a", "new-name")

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

func TestRenameRowSkipsRemoteRow(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)

	p := newTestPicker([]session.Session{{Details: session.Details{ID: "r", Name: "remote-name"}, Host: "otherhost"}}, map[string]view.RowMeta{})
	p.renameRow()
	if p.Sessions[0].Name != "remote-name" {
		t.Fatalf("remote row should not be renamed, got %q", p.Sessions[0].Name)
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
				p.applyRename("a", "changed")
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
	p.applyRename(local.ID, "renamed")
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
	p.applyRename(s.ID, "changed")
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
				p.applyRename(s.ID, "renamed")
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
