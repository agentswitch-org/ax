package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestSelectedKillRejectsStaleRowsWithoutRetargeting(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := config.Default()
	loc := mux.Location{SessionID: "$1", WindowID: "@1"}
	row := session.Session{Details: session.Details{ID: "task-current", Harness: "claude"}}
	other := row
	other.ID = "other"
	m := &fakeMux{active: true, inv: mux.Inventory{Scope: "tmux:fixture", Panes: []mux.Pane{
		{ID: "%1", Cmd: "claude", SessionID: row.ID, Location: loc, Locator: "work:1.0"},
		{ID: "%2", Cmd: "claude", SessionID: other.ID, Location: loc, Locator: "work:1.1"},
	}}}
	indexes := 0
	svc := New(Options{Mux: m, LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session {
		indexes++
		return []session.Session{row, other}
	}})
	prefix, stale := row, row
	prefix.ID = "task"
	stale.Managed, stale.ManagedRunID = true, "expired"
	failed := svc.KillSelected(t.Context(), nil, []session.Session{prefix, stale, other})
	if len(failed) != 2 || !errors.Is(failed[prefix.ID], ErrNotFound) || !errors.Is(failed[stale.ID], ErrManagedChanged) || !slices.Equal(m.closed, []string{"%2"}) || indexes != 1 {
		t.Fatalf("wrong stop results: %v, closed=%v, indexes=%d", failed, m.closed, indexes)
	}
}

func TestSelectedEditsRejectNonAgentsAndChangedNativeOwner(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := config.Default()
	m := &fakeMux{active: true}
	svc := New(Options{Mux: m, LoadConfig: func() (config.Config, error) { return cfg, nil }})
	row := session.Session{Details: session.Details{ID: "editor", Harness: "codex"}, NonAgent: true}
	name := "wrong"
	if _, err := UpdateLocalMeta(row, mux.Pane{}, MetaPatch{Name: &name}); !errors.Is(err, ErrInvalidInput) || meta.Load(row.ID).Name != "" {
		t.Fatalf("renamed a non-agent: %v", err)
	}
	if failed := ArchiveSessions(t.Context(), nil, []ArchiveChange{{Session: row, Archived: true}}); !errors.Is(failed[row.ID], ErrInvalidInput) || meta.Load(row.ID).Archived {
		t.Fatalf("archived a non-agent: %v", failed)
	}
	if failed := svc.KillSelected(t.Context(), nil, []session.Session{row}); !errors.Is(failed[row.ID], ErrInvalidInput) || len(m.closed) != 0 {
		t.Fatalf("stopped a non-agent: %v", failed)
	}
	stale := session.Session{Details: session.Details{ID: "pane-0123456789abcdef01234567", Harness: "codex"}, LivePane: "%3"}
	if _, err := UpdateLocalMeta(stale, mux.Pane{ID: "%8", SessionID: "10000000-0000-4000-8000-000000000001"}, MetaPatch{Name: &name}); err == nil {
		t.Fatal("rename followed a replacement pane")
	}
	picked := []session.Session{row, stale}
	if _, failed := svc.MoveSelected(t.Context(), cfg, picked, picked, mux.Location{SessionID: "$1"}); !errors.Is(failed[row.ID], ErrInvalidInput) || failed[stale.ID] == nil || len(m.placed) != 0 {
		t.Fatalf("moved or launched a non-agent or disappeared pane: %v, placed=%v", failed, m.placed)
	}
	control := func(config.Harness, session.Session, string) (bool, error) {
		t.Fatal("permission control reached a non-agent or stale supervisor")
		return false, nil
	}
	if _, _, err := SelectPermissions(cfg, row, "on", false, mux.Pane{}, control); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("permission change accepted a non-agent: %v", err)
	}
	row.NonAgent, row.Managed, row.ManagedRunID = false, true, "expired"
	if _, err := ChangePermissions(cfg, m, nil, row, "on", &PermissionTarget{PID: 99, Start: "expired"}, control); !errors.Is(err, ErrManagedChanged) {
		t.Fatalf("permission change against stale run: %v", err)
	}
}

func TestPermissionResumeRequiresCorrectSavedSource(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "saved")
	if err := os.WriteFile(path, []byte("conversation"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"claude", "codex", "grok", "omp", "opencode", "antigravity", "unknown"} {
		h := config.Harness{Name: format, Format: format, Stores: []config.Store{{Glob: path}, {DB: path}}}
		row := session.Session{Details: session.Details{Harness: format, ID: "saved", Dir: dir}, Format: format, File: path}
		if format == "opencode" || format == "antigravity" {
			row.File, row.Database = "", path
		}
		if err := CheckPermissionResume(h, row); (err == nil) != (format != "unknown") {
			t.Fatalf("%s saved source: %v", format, err)
		}
		row.File, row.Database = row.Database, row.File
		if err := CheckPermissionResume(h, row); err == nil {
			t.Fatalf("%s accepted the wrong source type", format)
		}
	}
}

func TestOMPSelectionRequiresSavedManagedOwner(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := config.Default()
	row := session.Session{Details: session.Details{ID: "20000000-0000-4000-8000-000000000001", Harness: "omp"}}
	if _, _, err := SelectPermissions(cfg, row, "on", false, mux.Pane{}, nil); err == nil {
		t.Fatal("accepted unsaved OMP")
	}
	row.File = "saved.jsonl"
	if _, _, err := SelectPermissions(cfg, row, "on", true, mux.Pane{PID: 123}, nil); err == nil {
		t.Fatal("accepted unmanaged OMP without draft protection")
	}
	if _, _, err := SelectPermissions(cfg, row, "off", false, mux.Pane{}, nil); err != nil {
		t.Fatal(err)
	}
	row.AmbiguousHistory = true
	if _, _, err := SelectPermissions(cfg, row, "on", false, mux.Pane{}, nil); err == nil {
		t.Fatal("accepted ambiguous OMP history")
	}
}

type selectedMoveMux struct {
	*fakeMux
	locations []mux.Location
}

func (m *selectedMoveMux) PlaceAgent(dst mux.Location, req mux.AgentPlacement) (mux.Location, error) {
	m.locations = append(m.locations, dst)
	dst.SessionID, dst.WindowID, dst.Window = "$new", "@"+req.Agent, req.Agent
	if req.Agent == "first" {
		return dst, errors.New("created Location, placement failed")
	}
	return dst, nil
}

func TestSelectedMoveKeepsCreatedParentOnPartialFailure(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := config.Default()
	m := &selectedMoveMux{fakeMux: &fakeMux{active: true}}
	var picked []session.Session
	for _, id := range []string{"first", "second"} {
		picked = append(picked, session.Session{Details: session.Details{ID: id, Harness: "claude"}})
		m.inv.Panes = append(m.inv.Panes, mux.Pane{ID: "%" + id, SessionID: id, Cmd: "claude", SessionVerified: true})
	}
	svc := New(Options{Mux: m})
	placed, failed := svc.MoveSelected(t.Context(), cfg, picked, picked, mux.Location{Session: "new"})
	if len(failed) != 1 || failed["first"] == nil || placed.SessionID != "$new" || placed.WindowID != "" || placed.Window != "" {
		t.Fatalf("lost parent or per-row error: %+v %v", placed, failed)
	}
	if len(m.locations) != 2 || m.locations[1] != placed {
		t.Fatalf("second Session did not use the created parent: %+v", m.locations)
	}
}

func TestSelectedMoveRejectsManagedPeer(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	h := config.Host{Name: "peer", Transport: "ssh peer", Shell: "posix"}
	cfg := config.Config{Hosts: []config.Host{h}}
	row := session.Session{Host: h.Name, Details: session.Details{ID: "worker", Harness: "fixture"}, Managed: true, ManagedRunID: "current"}
	key := session.Key(row)
	dst := mux.Location{SessionID: "$1", WindowID: "@1"}
	m := &fakeMux{active: true, inv: mux.Inventory{Scope: "tmux:fixture", Complete: true}}
	svc := New(Options{Mux: m, LoadConfig: func() (config.Config, error) { return cfg, nil }})
	for _, panes := range [][]mux.Pane{nil, {{ID: "%1", Cmd: "ssh", SessionID: key, SessionVerified: true, Endpoint: mux.RemoteEndpointTag(h)}}} {
		m.inv.Panes = panes
		rows := []session.Session{row}
		if _, failed := svc.MoveSelected(t.Context(), cfg, rows, rows, dst); !errors.Is(failed[key], ErrInvalidInput) || len(m.placed) != 0 || len(m.opened) != 0 {
			t.Fatalf("managed peer reached native placement: %v, %+v", failed, m.placed)
		}
	}
}

func TestSelectedPeerKillChecksReportedRun(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	h := config.Host{Name: "peer", Transport: "ssh peer", Shell: "posix"}
	cfg := config.Config{Hosts: []config.Host{h}}
	svc := New(Options{LoadConfig: func() (config.Config, error) { return cfg, nil }})
	row := session.Session{Host: h.Name, Details: session.Details{ID: "worker"}, Managed: true, ManagedRunID: "old"}
	var calls int
	defer setRemoteHostExec(func(_ context.Context, argv []string) ([]byte, error) {
		calls++
		return []byte(`{"schema_version":9,"sessions":[{"id":"worker","managed":true,"state":"live","managed_run_id":"new"}]}`), nil
	})()
	failed := svc.KillSelected(t.Context(), map[string]config.Host{h.Name: h}, []session.Session{row})
	if !errors.Is(failed[session.Key(row)], ErrManagedChanged) || calls != 1 {
		t.Fatalf("a stop was sent after the run changed: %v, commands=%d", failed, calls)
	}
}
