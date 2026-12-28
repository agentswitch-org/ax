package service

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/pickerview"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestServiceAXQLDoesNotExposeLocalPanesPublicly(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	// Public AXQL schema and support info must never expose picker-local panes.
	for _, caps := range []Capabilities{ReadOnlyCapabilities(), AllCapabilities()} {
		schema := AXQLSchemaInfoFor(config.Default(), caps)
		if _, ok := schema.Entity(axql.EntityPanes); ok {
			t.Fatalf("AXQLSchemaInfoFor leaked picker-local panes entity")
		}
		if slices.Contains(schema.Support.Entities, axql.EntityPanes) ||
			slices.Contains(schema.Support.ReadOnlyEntities, axql.EntityPanes) {
			t.Fatalf("AXQLSupportInfoFor leaked picker-local panes entity: %+v", schema.Support)
		}
	}

	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return config.Default(), nil },
		Mux:        &fakeMux{active: false},
		IndexSessions: func(config.Config) []session.Session {
			return nil
		},
	})
	if _, err := svc.AXQL(context.Background(), AXQLRequest{Query: "SELECT * FROM panes", LocalOnly: true}, false); err == nil {
		t.Fatal("public Service.AXQL unexpectedly allowed FROM panes")
	}
}

func TestServiceCatalogFeedsPickerViewDirectAndRunsNamedViewsViaAXQL(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("TERM_PROGRAM", "")
	t.Setenv("TERN_PANE", "")
	t.Setenv("TERN_PANE_SOCKET", "")

	now := time.Now().UTC().Truncate(time.Second)
	locA := mux.Location{Instance: "tmux::1:100", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
	locB := mux.Location{Instance: "tern::tern:abc-123", SessionID: "1", Session: "lab", WindowID: "2", Window: "pair"}
	workDir := t.TempDir()

	// Managed session attached to BOTH locA (tmux) and locB (tern) -> many:many session_locations!
	paneAgentA := mux.Pane{ID: "tmux::%1", Locator: "work:1.0", Location: locA, Cmd: "claude", SessionID: "sess-1", SessionVerified: true, Managed: true, Cwd: workDir, PID: 301}
	paneAgentB := mux.Pane{ID: "tern::tern:abc-123-1", Locator: "lab:2.0", Location: locB, Cmd: "claude", SessionID: "sess-1", SessionVerified: true, Managed: true, Cwd: workDir, PID: 302}
	paneNvim := mux.Pane{ID: "tmux::%2", Locator: "work:1.1", Location: locA, Cmd: "nvim", Start: "TOP_SECRET=xyz nvim main.go --api-key=secret", Title: "main.go", Cwd: workDir, PID: 303, OutputAt: now}
	paneZsh := mux.Pane{ID: "tern::tern:abc-123-2", Locator: "lab:2.1", Location: locB, Cmd: "-zsh", Start: "API_KEY=secret zsh -l", Cwd: workDir, PID: 304, OutputAt: now}
	panePicker := mux.Pane{ID: "tmux::%3", Locator: "work:1.2", Location: locA, Cmd: "ax", Start: "ax pick", Cwd: workDir, PID: 305}

	inv := mux.Inventory{
		Scope:    "composite:tmux+tern",
		Complete: true,
		Windows: map[string]mux.LocationRecord{
			locA.Key(): {Location: locA, Agents: []string{"sess-1"}},
			locB.Key(): {Location: locB, Agents: []string{"sess-1"}},
		},
		Panes: []mux.Pane{paneAgentA, paneAgentB, paneNvim, paneZsh, panePicker},
		LiveSessions: map[string]mux.Pane{
			"sess-1": paneAgentA,
		},
	}

	cfg := config.Default()
	cfg.Mux = "all"
	cfg.Picker = config.PickerConfig{
		Panes: []config.PickerPanesPreset{
			{ID: "editors", Label: "Editors", Where: "process = 'nvim'"},
		},
		Groups: []config.PickerGroupPreset{
			{ID: "host_mux", Label: "Host / Mux", Target: config.PickerTargetLocations, By: config.StringList{"COALESCE(host, 'local')", "mux"}},
		},
	}

	reg, err := pickerview.Compile(cfg)
	if err != nil {
		t.Fatalf("pickerview.Compile: %v", err)
	}

	// 1. Direct picker feed from Catalog.Project -> pickerview.BuildSnapshot (zero extra service calls!).
	cat := Catalog{
		cfg:       cfg,
		Inventory: &inv,
		Sessions: []session.Session{
			{
				Details: session.Details{ID: "sess-1", Harness: "claude", Name: "Alpha", Dir: workDir, Last: now},
				Format:  "claude",
				Managed: true,
			},
			{
				Details: session.Details{ID: "sess-arch", Harness: "codex", Name: "Old", Dir: workDir, Archived: true, Last: now.Add(-48 * time.Hour)},
				Format:  "codex",
			},
		},
	}
	proj := cat.Project(cfg.HarnessNames(), nil, true)
	rows, metaMap := proj.Rows()
	// Mark sess-1 live in metaMap (in real picker broker census sets Managed live state).
	rm := metaMap["sess-1"]
	rm.State = "live"
	metaMap["sess-1"] = rm

	liveSnap, err := pickerview.BuildSnapshot(pickerview.SnapshotInput{
		Now:                   now,
		MuxScope:              inv.Scope,
		Sessions:              rows,
		Meta:                  metaMap,
		PreSaveKeys:           proj.Targets.PreSave,
		SessionLocationKeys:   proj.Targets.Keys,
		PreferredLocationKeys: proj.Targets.Preferred,
		NonAgentPanes:         proj.Targets.NonAgent,
		Locations: []pickerview.LocationInput{
			{Location: locA, Live: true, Mux: "tmux", PaneCount: 3, HasPaneCount: true, SessionCount: -1},
			{Location: locB, Live: true, Mux: "tern", PaneCount: 2, HasPaneCount: true, SessionCount: -1},
		},
		Hosts: []pickerview.HostInput{
			{Name: "local", Status: view.HostLocal, Configured: true},
		},
	})
	if err != nil {
		t.Fatalf("pickerview.BuildSnapshot: %v", err)
	}

	// Many:many: sess-1 is live at BOTH locA and locB, so filtering by locB matches sess-1.
	atLocBPlan, err := reg.CompilePlan(pickerview.PlanSpec{
		Target:       pickerview.TargetSessions,
		StateID:      pickerview.StateLive,
		LocationKeys: []string{locB.Key()},
	})
	if err != nil {
		t.Fatalf("CompilePlan at locB: %v", err)
	}
	atLocBRes, err := liveSnap.Eval(context.Background(), atLocBPlan)
	if err != nil {
		t.Fatalf("Eval at locB: %v", err)
	}
	if !slices.Equal(atLocBRes.MatchedKeys, []string{"sess-1"}) {
		t.Fatalf("sessions at locB = %v, want [sess-1]", atLocBRes.MatchedKeys)
	}

	// Non-agent panes evaluated strictly via picker-local panes source (no fake sessions, no command args).
	editorsPlan, err := reg.CompilePlan(pickerview.PlanSpec{Target: pickerview.TargetPanes, PanesID: "editors"})
	if err != nil {
		t.Fatalf("CompilePlan editors: %v", err)
	}
	editorsRes, err := liveSnap.Eval(context.Background(), editorsPlan)
	if err != nil {
		t.Fatalf("Eval editors: %v", err)
	}
	if len(editorsRes.Rows) != 1 || editorsRes.Rows[0].Pane == nil ||
		!adopt.IsNonAgentID(editorsRes.Rows[0].PickerKey) ||
		editorsRes.Rows[0].Pane.Process != "nvim" ||
		editorsRes.Rows[0].SessionKey != "" {
		t.Fatalf("unexpected editors panes result: %+v", editorsRes.Rows)
	}
	if strings.Contains(editorsRes.Rows[0].Pane.Process, "TOP_SECRET") || strings.Contains(editorsRes.Rows[0].Pane.Process, "--api-key") {
		t.Fatalf("pane process leaked command args: %q", editorsRes.Rows[0].Pane.Process)
	}

	// 2. Named complete SELECT view from pickerview.Registry runs interactively through normal Service.AXQL!
	fm := &fakeMux{active: true, inv: inv}
	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		Mux:        fm,
		IndexSessions: func(config.Config) []session.Session {
			return cat.Sessions
		},
	})
	hostView, ok := reg.View(pickerview.ViewHostsOverview)
	if !ok {
		t.Fatal("builtin ViewHostsOverview missing")
	}
	resp, err := svc.AXQL(context.Background(), AXQLRequest{Query: hostView.Query, LocalOnly: true}, false)
	if err != nil {
		t.Fatalf("Service.AXQL(%s): %v", hostView.ID, err)
	}
	if resp.Entity != axql.EntityHostSummary || len(resp.Rows) != 1 || resp.Rows[0][0] != "local" {
		t.Fatalf("unexpected Service.AXQL hosts_overview response: %+v", resp)
	}
}
