package pickerview_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/pickerview"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

func buildFixtureSnapshot(t *testing.T, scope pickerview.Scope) (*pickerview.LiveSnapshot, map[string]mux.Location) {
	t.Helper()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

	locTmux1 := mux.Location{Instance: "tmux::1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "code"}
	locRex1 := mux.Location{Instance: "rex::rex:1", SessionID: "sp-1", Session: "desk", WindowID: "tab-1", Window: "pair"}
	locPeer1 := mux.Location{Instance: "peer::homelab::tmux::1", SessionID: "$9", Session: "lab", WindowID: "@9", Window: "ops"}
	locClosed := mux.Location{Instance: "tmux::1", SessionID: "$2", Session: "old", WindowID: "@2", Window: "hist"}

	locs := map[string]mux.Location{
		"tmux1":  locTmux1,
		"rex1":   locRex1,
		"peer1":  locPeer1,
		"closed": locClosed,
	}

	preSaveNative := "pane-0123456789abcdef01234567"
	preSaveUUID := "11111111-1111-4111-8111-111111111111"
	paneNvimID := "proc-aaaaaaaaaaaaaaaaaaaaaaaa"
	paneZshID := "proc-bbbbbbbbbbbbbbbbbbbbbbbb"

	sessions := []session.Session{
		{
			// Multi-attached local live working Claude session (in BOTH tmux1 AND rex1).
			Details: session.Details{
				ID: "s-work", Harness: "claude", Name: "Build presets", Dir: "/repo/ax",
				Labels: []string{"project=ax"}, Last: now.Add(-5 * time.Minute),
			},
			Managed: true,
		},
		{
			// Local live Needs You Codex session at tmux1.
			Details: session.Details{
				ID: "s-need", Harness: "codex", Name: "Approve patch", Dir: "/repo/ax",
				Labels: []string{"project=ax"}, Last: now.Add(-2 * time.Minute),
			},
		},
		{
			// Local live delegated subagent (pickerSubagent via ax.parent label).
			Details: session.Details{
				ID: "s-sub", Harness: "claude", Name: "Worker", Dir: "/repo/ax",
				Labels: []string{"ax.parent=s-work", "project=ax"}, Last: now.Add(-1 * time.Minute),
			},
		},
		{
			// Live pre-save native Pi pane mapped to verified UUID via PreSaveKeys.
			Details: session.Details{
				ID: preSaveNative, Harness: "pi", Title: "Fresh Pi", Dir: "/repo/other",
				Last: now.Add(-3 * time.Minute),
			},
			LivePane: "tmux::%44",
		},
		{
			// Local archived session.
			Details: session.Details{
				ID: "s-arch", Harness: "claude", Name: "Done old", Dir: "/repo/old",
				Archived: true, ArchivedAt: now.Add(-48 * time.Hour), Last: now.Add(-72 * time.Hour),
			},
		},
		{
			// Remote peer live idle session at peer1.
			Details: session.Details{
				ID: "s-remote", Harness: "codex", Name: "Remote ops", Dir: "/srv/app",
				Last: now.Add(-10 * time.Minute),
			},
			Host: "homelab",
		},
		{
			// Non-agent pane row mixed into picker Sessions slice (routed to EntityPanes, never EntitySessions).
			Details: session.Details{
				ID: paneNvimID, Title: "server.go", Dir: "/repo/ax", Last: now.Add(-1 * time.Minute),
			},
			NonAgent: true,
			Process:  "env SECRET=leak /usr/bin/nvim main.go --token=secret",
			Mux:      "tmux",
		},
		{
			// Interactive shell non-agent pane.
			Details: session.Details{
				ID: paneZshID, Title: "work / code", Dir: "/repo/other", Last: now.Add(-1 * time.Minute),
			},
			NonAgent: true,
			Process:  "-zsh -c 'export API_KEY=hidden'",
			Mux:      "rex",
		},
	}

	meta := map[string]view.RowMeta{
		"s-work": {
			Runtime:      state.Runtime{State: state.Live, Activity: state.Working, DirExists: true},
			LocationKey:  locTmux1.Key(),
			LocationPath: locTmux1.DisplayPath(),
			Mux:          "tmux",
		},
		"s-need": {
			Runtime:      state.Runtime{State: state.Live, Activity: state.Idle, Waiting: "input", DirExists: true},
			LocationKey:  locTmux1.Key(),
			LocationPath: locTmux1.DisplayPath(),
			Mux:          "tmux",
		},
		"s-sub": {
			Runtime:      state.Runtime{State: state.Live, Activity: state.Working, DirExists: true},
			LocationKey:  locTmux1.Key(),
			LocationPath: locTmux1.DisplayPath(),
			Mux:          "tmux",
		},
		preSaveNative: {
			Runtime:      state.Runtime{State: state.Live, Activity: state.Idle, DirExists: true},
			LocationKey:  locRex1.Key(),
			LocationPath: locRex1.DisplayPath(),
			Mux:          "rex",
		},
		"s-arch": {
			Runtime:  state.Runtime{State: state.Idle, DirExists: true},
			Archived: true,
		},
		"homelab/s-remote": {
			Runtime:      state.Runtime{State: state.Live, Activity: state.Idle, DirExists: true},
			LocationKey:  locPeer1.Key(),
			LocationPath: locPeer1.DisplayPath(),
			Mux:          "tmux",
		},
		paneNvimID: {
			NonAgent:     true,
			LocationKey:  locTmux1.Key(),
			LocationPath: locTmux1.DisplayPath(),
			Mux:          "tmux",
		},
		paneZshID: {
			NonAgent:     true,
			LocationKey:  locRex1.Key(),
			LocationPath: locRex1.DisplayPath(),
			Mux:          "rex",
		},
	}

	snap, err := pickerview.BuildSnapshot(pickerview.SnapshotInput{
		Now:      now,
		Scope:    scope,
		MuxScope: "composite:tmux+rex",
		Sessions: sessions,
		Meta:     meta,
		PreSaveKeys: map[string]string{
			preSaveNative: preSaveUUID,
		},
		SessionLocationKeys: map[string][]string{
			"s-work":           {locTmux1.Key(), locRex1.Key()},
			"s-need":           {locTmux1.Key()},
			"s-sub":            {locTmux1.Key()},
			preSaveNative:      {locRex1.Key()},
			"homelab/s-remote": {locPeer1.Key()},
		},
		PreferredLocationKeys: map[string]string{
			"s-work": locTmux1.Key(),
		},
		NonAgentPanes: map[string]mux.Pane{
			paneNvimID: {ID: "tmux::%9", Cmd: "nvim --secret=1", Start: "SECRET_TOKEN=topsecret nvim main.go", Location: locTmux1, Cwd: "/repo/ax"},
			paneZshID:  {ID: "rex::p2", Cmd: "-zsh -l", Start: "API_KEY=hidden zsh -l", Location: locRex1, Cwd: "/repo/other"},
		},
		Locations: []pickerview.LocationInput{
			{Location: locTmux1, Live: true, Mux: "tmux", PaneCount: 4, HasPaneCount: true, SessionCount: -1, UpdatedAt: now},
			{Location: locRex1, Live: true, Mux: "rex", PaneCount: 3, HasPaneCount: true, SessionCount: -1, UpdatedAt: now},
			{Location: locPeer1, Host: "homelab", Live: true, Mux: "tmux", SessionCount: -1, UpdatedAt: now},
			{Location: locClosed, Live: false, Mux: "tmux", SessionCount: -1, Agents: []string{"s-arch"}, UpdatedAt: now.Add(-24 * time.Hour)},
		},
		Hosts: []pickerview.HostInput{
			{Name: "local", Status: view.HostLocal, Configured: true},
			{Name: "homelab", RawAlias: "homelab", Status: view.HostOnline, Configured: true},
			{Name: "offline-box", RawAlias: "offline-box", Status: view.HostOffline, Configured: true},
		},
	})
	if err != nil {
		t.Fatalf("BuildSnapshot: %v", err)
	}
	return snap, locs
}

func TestPickerViewStatesFiltersMultiGroupAndPreSaveIdentity(t *testing.T) {
	cfg := config.Default()
	cfg.Picker = config.PickerConfig{
		Filters: []config.PickerFilterPreset{
			{ID: "claude", Label: "Claude", Set: "harness", Where: "harness = 'claude'"},
			{ID: "codex", Label: "Codex", Set: "harness", Where: "harness = 'codex'"},
			{ID: "pi", Label: "Pi", Set: "harness", Where: "harness = 'pi'"},
			{ID: "project_ax", Label: "AX", Where: "project = 'ax'"},
		},
		Groups: []config.PickerGroupPreset{
			{ID: "host_dir", Label: "Host / Dir", By: config.StringList{"COALESCE(host, 'local')", "dir"}},
		},
	}
	reg, err := pickerview.Compile(cfg)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	snap, _ := buildFixtureSnapshot(t, pickerview.Scope{})

	// 1. Top-level state excludes delegated subagents and archived sessions, and never mixes in panes.
	planTop, err := reg.CompilePlan(pickerview.PlanSpec{
		Target:  pickerview.TargetSessions,
		StateID: pickerview.StateTopLevel,
		GroupID: "host_dir",
	})
	if err != nil {
		t.Fatalf("CompilePlan top_level: %v", err)
	}
	if planTop.StatePreset == nil || planTop.StatePreset.NativeID != pickerview.StateTopLevel || !planTop.StatePreset.TracksHiddenSubagents || !planTop.IncludesPanes() {
		t.Fatalf("unexpected top_level state metadata: %+v", planTop.StatePreset)
	}
	resTop, err := snap.Eval(context.Background(), planTop)
	if err != nil {
		t.Fatalf("Eval top_level: %v", err)
	}
	wantTop := []string{"s-work", "s-need", "pane-0123456789abcdef01234567", "homelab/s-remote"}
	if !slices.Equal(resTop.MatchedKeys, wantTop) {
		t.Fatalf("top_level matched = %v, want %v", resTop.MatchedKeys, wantTop)
	}
	preRow := resTop.Rows[2]
	if preRow.Session == nil || preRow.PickerKey != "pane-0123456789abcdef01234567" || preRow.Session.AXQLKey != "11111111-1111-4111-8111-111111111111" {
		t.Fatalf("pre-save live identity mismatch: %+v", preRow)
	}
	if !resTop.MatchedSet["pane-0123456789abcdef01234567"] || !resTop.MatchedSet["11111111-1111-4111-8111-111111111111"] {
		t.Fatalf("MatchedSet must match both PickerKey and PreSave AXQLKey: %+v", resTop.MatchedSet)
	}
	if !slices.Equal(resTop.Rows[0].Group.Labels, []string{"local", "/repo/ax"}) ||
		!slices.Equal(resTop.Rows[1].Group.Labels, []string{"local", "/repo/ax"}) ||
		!slices.Equal(resTop.Rows[3].Group.Labels, []string{"homelab", "/srv/app"}) {
		t.Fatalf("unexpected multi-dim group labels: r0=%v r1=%v r3=%v", resTop.Rows[0].Group.Labels, resTop.Rows[1].Group.Labels, resTop.Rows[3].Group.Labels)
	}
	if resTop.Rows[0].Group.Key != resTop.Rows[1].Group.Key || resTop.Rows[0].Group.Key == resTop.Rows[3].Group.Key {
		t.Fatalf("group composite keys mismatch: r0=%q r1=%q r3=%q", resTop.Rows[0].Group.Key, resTop.Rows[1].Group.Key, resTop.Rows[3].Group.Key)
	}

	// 2. Builtin Needs You state preserves native ID and excludes panes.
	planNeeds, err := reg.CompilePlan(pickerview.PlanSpec{
		Target:  pickerview.TargetSessions,
		StateID: pickerview.StateNeedsYou,
	})
	if err != nil {
		t.Fatalf("CompilePlan needs_you: %v", err)
	}
	if planNeeds.StatePreset.NativeID != pickerview.StateNeedsYou || planNeeds.IncludesPanes() {
		t.Fatalf("needs_you metadata mismatch: %+v", planNeeds.StatePreset)
	}
	resNeeds, err := snap.Eval(context.Background(), planNeeds)
	if err != nil {
		t.Fatalf("Eval needs_you: %v", err)
	}
	if !slices.Equal(resNeeds.MatchedKeys, []string{"s-need"}) {
		t.Fatalf("needs_you matched = %v, want [s-need]", resNeeds.MatchedKeys)
	}

	// 3. Builtin Idle state handles NULL waiting/activity cleanly under SQL 3-valued logic.
	planIdle, err := reg.CompilePlan(pickerview.PlanSpec{
		Target:  pickerview.TargetSessions,
		StateID: pickerview.StateIdle,
	})
	if err != nil {
		t.Fatalf("CompilePlan idle: %v", err)
	}
	resIdle, err := snap.Eval(context.Background(), planIdle)
	if err != nil {
		t.Fatalf("Eval idle: %v", err)
	}
	if !slices.Equal(resIdle.MatchedKeys, []string{"pane-0123456789abcdef01234567", "homelab/s-remote"}) {
		t.Fatalf("idle matched = %v, want [preSave homelab/s-remote]", resIdle.MatchedKeys)
	}

	// 4. Filter toggle sets: OR within same set ("harness": claude OR codex), AND across sets ("project_ax").
	planCombo, err := reg.CompilePlan(pickerview.PlanSpec{
		Target:    pickerview.TargetSessions,
		StateID:   pickerview.StateAll,
		FilterIDs: []string{"claude", "codex", "project_ax"},
	})
	if err != nil {
		t.Fatalf("CompilePlan combo: %v", err)
	}
	resCombo, err := snap.Eval(context.Background(), planCombo)
	if err != nil {
		t.Fatalf("Eval combo: %v", err)
	}
	if !slices.Equal(resCombo.MatchedKeys, []string{"s-work", "s-need", "s-sub"}) {
		t.Fatalf("combo (claude OR codex) AND project_ax = %v, want [s-work s-need s-sub]", resCombo.MatchedKeys)
	}
}

func TestPickerViewManyToManySessionLocationsAndTreePresets(t *testing.T) {
	reg, err := pickerview.Compile(config.Default())
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	snap, locs := buildFixtureSnapshot(t, pickerview.Scope{})

	// s-work is attached to BOTH tmux1 AND rex1 (many:many).
	if got := snap.SessionLocations("s-work"); len(got) != 2 {
		t.Fatalf("s-work expected 2 live locations, got %d: %+v", len(got), got)
	}

	planAtRex, err := reg.CompilePlan(pickerview.PlanSpec{
		Target:       pickerview.TargetSessions,
		StateID:      pickerview.StateAll,
		LocationKeys: []string{locs["rex1"].Key()},
	})
	if err != nil {
		t.Fatalf("CompilePlan at rex1: %v", err)
	}
	resAtRex, err := snap.Eval(context.Background(), planAtRex)
	if err != nil {
		t.Fatalf("Eval at rex1: %v", err)
	}
	if !slices.Equal(resAtRex.MatchedKeys, []string{"s-work", "pane-0123456789abcdef01234567"}) {
		t.Fatalf("sessions at rex1 = %v, want [s-work preSave]", resAtRex.MatchedKeys)
	}

	// Selecting a parent Location expands to concrete children and includes s-work, s-need, s-sub.
	parentTmux := locs["tmux1"]
	parentTmux.WindowID, parentTmux.Window = "", ""
	planAtParent, err := reg.CompilePlan(pickerview.PlanSpec{
		Target:       pickerview.TargetSessions,
		StateID:      pickerview.StateAll,
		LocationKeys: []string{parentTmux.Key()},
	})
	if err != nil {
		t.Fatalf("CompilePlan at parent tmux: %v", err)
	}
	resAtParent, err := snap.Eval(context.Background(), planAtParent)
	if err != nil {
		t.Fatalf("Eval at parent tmux: %v", err)
	}
	if !slices.Equal(resAtParent.MatchedKeys, []string{"s-work", "s-need", "s-sub"}) {
		t.Fatalf("sessions at parent tmux = %v, want [s-work s-need s-sub]", resAtParent.MatchedKeys)
	}

	// Location tree preset: Live Locations + With Sessions + multi-dimension host/mux grouping.
	treePlan, err := reg.CompilePlan(pickerview.PlanSpec{
		Target:     pickerview.TargetLocations,
		StateID:    pickerview.LocStateLive,
		FilterIDs:  []string{"active"},
		GroupExprs: []string{"COALESCE(host, 'local')", "mux"},
	})
	if err != nil {
		t.Fatalf("CompilePlan tree: %v", err)
	}
	treeRes, err := snap.Eval(context.Background(), treePlan)
	if err != nil {
		t.Fatalf("Eval tree: %v", err)
	}
	if len(treeRes.Rows) == 0 {
		t.Fatal("expected matched live active locations in tree")
	}
	for _, r := range treeRes.Rows {
		if r.Location == nil || !r.Location.Live || len(r.Group.Labels) != 2 {
			t.Fatalf("unexpected tree row: %+v", r)
		}
	}
}

func TestPickerViewPanesSeparateSourceNoCommandArgsAndTableGrouping(t *testing.T) {
	cfg := config.Default()
	cfg.Picker.Panes = []config.PickerPanesPreset{
		{ID: "editors", Label: "Editors", Where: "process IN ('nvim', 'vim')"},
	}
	cfg.Picker.Views = []config.PickerViewPreset{
		{ID: "pane_table", Label: "Panes", Query: "SELECT id, process, shell, title, mux FROM panes ORDER BY process ASC"},
	}
	reg, err := pickerview.Compile(cfg)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	snap, locs := buildFixtureSnapshot(t, pickerview.Scope{})

	// 1. Verify command arguments in Process/Cmd/Start NEVER leak into panes.process or panes.title.
	paneViewPlan, err := reg.CompilePlan(pickerview.PlanSpec{ViewID: "pane_table"})
	if err != nil {
		t.Fatalf("CompilePlan pane_table: %v", err)
	}
	paneViewRes, err := snap.Eval(context.Background(), paneViewPlan)
	if err != nil {
		t.Fatalf("Eval pane_table: %v", err)
	}
	if len(paneViewRes.Rows) != 2 {
		t.Fatalf("pane_table rows = %d, want 2", len(paneViewRes.Rows))
	}
	for _, r := range paneViewRes.Rows {
		for _, v := range r.Values {
			s, _ := v.(string)
			for _, secret := range []string{"SECRET", "token", "API_KEY", "topsecret", "hidden", "--"} {
				if strings.Contains(strings.ToLower(s), strings.ToLower(secret)) {
					t.Fatalf("pane value leaked command argument %q: %+v", secret, r.Values)
				}
			}
		}
	}
	if paneViewRes.Rows[0].Values[1] != "nvim" || paneViewRes.Rows[0].Values[2] != false ||
		paneViewRes.Rows[1].Values[1] != "zsh" || paneViewRes.Rows[1].Values[2] != true {
		t.Fatalf("unexpected normalized pane processes: r0=%v r1=%v", paneViewRes.Rows[0].Values, paneViewRes.Rows[1].Values)
	}

	// 2. PanesOff returns empty cleanly.
	offPlan, grouped, err := reg.CompilePanesPlanForTable(pickerview.PanesOff, pickerview.GroupDir, nil)
	if err != nil || !offPlan.Disabled || grouped {
		t.Fatalf("PanesOff = (plan=%+v grouped=%v err=%v)", offPlan, grouped, err)
	}
	offRes, err := snap.Eval(context.Background(), offPlan)
	if err != nil || len(offRes.Rows) != 0 {
		t.Fatalf("Eval PanesOff = (%+v, %v)", offRes, err)
	}

	// 3. Panes tools + compatible session group (dir) groups panes by dir.
	toolsPlan, grouped, err := reg.CompilePanesPlanForTable(pickerview.PanesTools, pickerview.GroupDir, nil)
	if err != nil || !grouped {
		t.Fatalf("PanesTools with GroupDir: grouped=%v err=%v", grouped, err)
	}
	toolsRes, err := snap.Eval(context.Background(), toolsPlan)
	if err != nil {
		t.Fatalf("Eval PanesTools: %v", err)
	}
	if !slices.Equal(toolsRes.MatchedKeys, []string{"proc-aaaaaaaaaaaaaaaaaaaaaaaa"}) ||
		toolsRes.Rows[0].Pane == nil || toolsRes.Rows[0].Pane.Process != "nvim" ||
		toolsRes.Rows[0].SessionKey != "" || !slices.Equal(toolsRes.Rows[0].Group.Labels, []string{"/repo/ax"}) {
		t.Fatalf("unexpected PanesTools result: %+v", toolsRes.Rows)
	}

	// 4. Session-only group (harness) cleanly sets grouped=false for panes without failing.
	onPlan, grouped, err := reg.CompilePanesPlanForTable(pickerview.PanesOn, pickerview.GroupHarness, []string{locs["rex1"].Key()})
	if err != nil || grouped {
		t.Fatalf("PanesOn with GroupHarness: grouped=%v err=%v", grouped, err)
	}
	onRes, err := snap.Eval(context.Background(), onPlan)
	if err != nil || !slices.Equal(onRes.MatchedKeys, []string{"proc-bbbbbbbbbbbbbbbbbbbbbbbb"}) {
		t.Fatalf("Eval PanesOn at rex1 = (%+v, %v)", onRes, err)
	}

	// 5. Remote host scope must NEVER leak local non-agent panes.
	peerSnap, _ := buildFixtureSnapshot(t, pickerview.Scope{Host: "homelab"})
	peerPanesPlan, err := reg.CompilePlan(pickerview.PlanSpec{Target: pickerview.TargetPanes, PanesID: pickerview.PanesOn})
	if err != nil {
		t.Fatalf("CompilePlan peer panes: %v", err)
	}
	peerPanesRes, err := peerSnap.Eval(context.Background(), peerPanesPlan)
	if err != nil || len(peerPanesRes.Rows) != 0 {
		t.Fatalf("remote host scope leaked local panes: %+v err=%v", peerPanesRes, err)
	}
}

func TestPickerViewHostScopeTranscriptAndLimitGuards(t *testing.T) {
	cfg := config.Default()
	cfg.AXQL.MaxResultRows = 2
	cfg.Picker.Views = []config.PickerViewPreset{
		{ID: "msg_view", Label: "Messages", Query: "SELECT session_id, content FROM messages"},
		{ID: "agg_harness", Label: "By Harness", Query: "SELECT harness, COUNT(*) AS n FROM sessions GROUP BY harness ORDER BY n DESC"},
		{ID: "all_sessions", Label: "All Sessions", Query: "SELECT id, harness FROM sessions ORDER BY id ASC"},
		{ID: "peer_only", Label: "Peer Only", Query: "SELECT id, host FROM sessions WHERE host = 'homelab'"},
	}
	reg, err := pickerview.Compile(cfg)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	// 1. LocalOnly rejects remote peer scope explicitly.
	if _, err := pickerview.BuildSnapshot(pickerview.SnapshotInput{
		Scope: pickerview.Scope{Host: "homelab", LocalOnly: true},
	}); !errors.Is(err, pickerview.ErrInvalidScope) {
		t.Fatalf("expected ErrInvalidScope for remote host in local-only mode, got %v", err)
	}

	// 2. Host scope cannot be broadened by a named SELECT view querying WHERE host = 'homelab'.
	localSnap, _ := buildFixtureSnapshot(t, pickerview.Scope{Host: "local"})
	broadenPlan, err := reg.CompilePlan(pickerview.PlanSpec{ViewID: "peer_only"})
	if err != nil {
		t.Fatalf("CompilePlan peer_only: %v", err)
	}
	broadenRes, err := localSnap.Eval(context.Background(), broadenPlan)
	if err != nil || len(broadenRes.Rows) != 0 {
		t.Fatalf("local snapshot broadened to remote peer rows: %+v err=%v", broadenRes, err)
	}

	// 3. Transcript SELECT view is flagged RequiresTranscript and rejected on LiveSnapshot planning.
	vp, ok := reg.View("msg_view")
	if !ok || !vp.RequiresTranscript {
		t.Fatalf("expected msg_view RequiresTranscript == true: %+v", vp)
	}
	if _, err := reg.CompilePlan(pickerview.PlanSpec{ViewID: "msg_view"}); !errors.Is(err, pickerview.ErrTranscriptDisallowed) {
		t.Fatalf("expected ErrTranscriptDisallowed on msg_view, got %v", err)
	}

	// 4. Aggregated generic SELECT view preserves Aggregated=true with empty SessionKey.
	aggPlan, err := reg.CompilePlan(pickerview.PlanSpec{ViewID: "agg_harness"})
	if err != nil {
		t.Fatalf("CompilePlan agg_harness: %v", err)
	}
	peerSnap, _ := buildFixtureSnapshot(t, pickerview.Scope{Host: "homelab"})
	aggRes, err := peerSnap.Eval(context.Background(), aggPlan)
	if err != nil {
		t.Fatalf("Eval agg_harness: %v", err)
	}
	if !aggRes.Aggregated || len(aggRes.Rows) != 1 || aggRes.Rows[0].SessionKey != "" || !strings.HasPrefix(aggRes.Rows[0].SourceKey, "grp:") {
		t.Fatalf("unexpected aggregated result: %+v", aggRes)
	}

	// 5. MaxResultRows (2) fails explicitly rather than silently truncating 6 sessions.
	allSnap, _ := buildFixtureSnapshot(t, pickerview.Scope{})
	allPlan, err := reg.CompilePlan(pickerview.PlanSpec{ViewID: "all_sessions"})
	if err != nil {
		t.Fatalf("CompilePlan all_sessions: %v", err)
	}
	if _, err := allSnap.Eval(context.Background(), allPlan); !errors.Is(err, pickerview.ErrLimitExceeded) {
		t.Fatalf("expected ErrLimitExceeded when matching 6 > max_result_rows 2, got %v", err)
	}
}

func TestPickerViewHostsLocationsAndLocationScopedSelectViews(t *testing.T) {
	cfg := config.Default()
	cfg.Picker.Views = []config.PickerViewPreset{
		{ID: "top_two", Label: "Top Two", Query: "SELECT id, harness FROM sessions ORDER BY id ASC LIMIT 2"},
	}
	reg, err := pickerview.Compile(cfg)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	snap, locs := buildFixtureSnapshot(t, pickerview.Scope{})

	// Hosts table preset (Online state + status grouping).
	hostPlan, err := reg.CompilePlan(pickerview.PlanSpec{
		Target:  pickerview.TargetHosts,
		StateID: pickerview.HostStateOnline,
		GroupID: pickerview.GroupStatus,
	})
	if err != nil {
		t.Fatalf("CompilePlan hosts: %v", err)
	}
	hostRes, err := snap.Eval(context.Background(), hostPlan)
	if err != nil {
		t.Fatalf("Eval hosts: %v", err)
	}
	if !slices.Equal(hostRes.MatchedKeys, []string{"local", "homelab"}) ||
		hostRes.Rows[0].Host == nil || !slices.Equal(hostRes.Rows[0].Group.Labels, []string{"local"}) ||
		!slices.Equal(hostRes.Rows[1].Group.Labels, []string{"online"}) {
		t.Fatalf("unexpected hosts result: %+v", hostRes.Rows)
	}

	// Builtin hosts_overview complete SELECT view (host_summary counts match scoped entities).
	hostViewPlan, err := reg.CompilePlan(pickerview.PlanSpec{ViewID: pickerview.ViewHostsOverview})
	if err != nil {
		t.Fatalf("CompilePlan hosts_overview: %v", err)
	}
	hostViewRes, err := snap.Eval(context.Background(), hostViewPlan)
	if err != nil {
		t.Fatalf("Eval hosts_overview: %v", err)
	}
	if len(hostViewRes.Rows) != 3 || len(hostViewRes.Columns) != 5 ||
		hostViewRes.Rows[0].Values[0] != "local" || hostViewRes.Rows[0].Values[2] != int64(4) || hostViewRes.Rows[0].Values[3] != int64(5) {
		t.Fatalf("unexpected hosts_overview rows: %+v", hostViewRes.Rows)
	}

	// Builtin GroupLocation resolves opaque loc:<hex> back to human-readable Location path.
	locGroupPlan, err := reg.CompilePlan(pickerview.PlanSpec{
		Target:  pickerview.TargetSessions,
		StateID: pickerview.StateLive,
		GroupID: pickerview.GroupLocation,
	})
	if err != nil {
		t.Fatalf("CompilePlan GroupLocation: %v", err)
	}
	locGroupRes, err := snap.Eval(context.Background(), locGroupPlan)
	if err != nil {
		t.Fatalf("Eval GroupLocation: %v", err)
	}
	if len(locGroupRes.Rows) == 0 || locGroupRes.Rows[0].Group.Labels[0] != "work / code" {
		t.Fatalf("expected GroupLocation label 'work / code', got %+v", locGroupRes.Rows[0].Group)
	}

	// Named SELECT view with LIMIT + LocationKeys scopes via many:many session_locations BEFORE LIMIT.
	limPlan, err := reg.CompilePlan(pickerview.PlanSpec{
		ViewID:       "top_two",
		LocationKeys: []string{locs["rex1"].Key()},
	})
	if err != nil {
		t.Fatalf("CompilePlan top_two: %v", err)
	}
	limRes, err := snap.Eval(context.Background(), limPlan)
	if err != nil {
		t.Fatalf("Eval top_two: %v", err)
	}
	if len(limRes.Rows) != 2 {
		t.Fatalf("limited location view returned %d rows, want 2: %+v", len(limRes.Rows), limRes.Rows)
	}

	// Mux scope filtering preserves multi-attached session s-work under BOTH mux=tmux AND mux=rex.
	for _, muxName := range []string{"tmux", "rex"} {
		mSnap, _ := buildFixtureSnapshot(t, pickerview.Scope{Mux: muxName})
		mPlan, err := reg.CompilePlan(pickerview.PlanSpec{Target: pickerview.TargetSessions, StateID: pickerview.StateLive})
		if err != nil {
			t.Fatalf("CompilePlan mux=%s: %v", muxName, err)
		}
		mRes, err := mSnap.Eval(context.Background(), mPlan)
		if err != nil {
			t.Fatalf("Eval mux=%s: %v", muxName, err)
		}
		if !mRes.MatchedSet["s-work"] {
			t.Fatalf("multi-attached session s-work missing under mux=%s: matched=%v", muxName, mRes.MatchedKeys)
		}
	}
}

func TestPickerViewLocationScopingWindowOverLimitAndSessionLocations(t *testing.T) {
	cfg := config.Default()
	cfg.AXQL.MaxResultRows = 2
	cfg.Picker.Views = []config.PickerViewPreset{
		{
			ID:    "latest_per_harness",
			Label: "Latest Per Harness",
			Query: "SELECT id, harness FROM sessions QUALIFY ROW_NUMBER() OVER (PARTITION BY harness ORDER BY updated_timestamp DESC) = 1",
		},
		{
			ID:    "loc_attachments",
			Label: "Attachments",
			Query: "SELECT session_id, location_id, preferred FROM session_locations",
		},
		{
			ID:    "scoped_cte",
			Label: "Scoped CTE",
			Query: "WITH x AS (SELECT id FROM sessions) SELECT id AS session_id FROM x ORDER BY id LIMIT 1",
		},
	}
	reg, err := pickerview.Compile(cfg)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	locA := mux.Location{Instance: "tmux::1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "a"}
	locB := mux.Location{Instance: "tmux::1", SessionID: "$1", Session: "work", WindowID: "@2", Window: "b"}

	snap, err := pickerview.BuildSnapshot(pickerview.SnapshotInput{
		Now:      now,
		MuxScope: "tmux:default",
		Sessions: []session.Session{
			// Newer claude session in locA, older claude session in locB, plus two codex sessions in locA so total=4 > max_result_rows=2.
			{Details: session.Details{ID: "c-new-a", Harness: "claude", Last: now}},
			{Details: session.Details{ID: "c-old-b", Harness: "claude", Last: now.Add(-10 * time.Minute)}},
			{Details: session.Details{ID: "x-1-a", Harness: "codex", Last: now.Add(-1 * time.Minute)}},
			{Details: session.Details{ID: "x-2-a", Harness: "codex", Last: now.Add(-2 * time.Minute)}},
		},
		Meta: map[string]view.RowMeta{
			"c-new-a": {Runtime: state.Runtime{State: state.Live}},
			"c-old-b": {Runtime: state.Runtime{State: state.Live}},
			"x-1-a":   {Runtime: state.Runtime{State: state.Live}},
			"x-2-a":   {Runtime: state.Runtime{State: state.Live}},
		},
		SessionLocationKeys: map[string][]string{
			"c-new-a": {locA.Key()},
			"c-old-b": {locB.Key()},
			"x-1-a":   {locA.Key()},
			"x-2-a":   {locA.Key()},
		},
		Locations: []pickerview.LocationInput{
			{Location: locA, Live: true, Mux: "tmux", PaneCount: 3, HasPaneCount: true, SessionCount: -1},
			{Location: locB, Live: true, Mux: "tmux", PaneCount: 1, HasPaneCount: true, SessionCount: -1},
		},
	})
	if err != nil {
		t.Fatalf("BuildSnapshot: %v", err)
	}

	ctePlan, err := reg.CompilePlan(pickerview.PlanSpec{ViewID: "scoped_cte", LocationKeys: []string{locB.Key()}})
	if err != nil {
		t.Fatal(err)
	}
	cte, err := snap.Eval(t.Context(), ctePlan)
	if err != nil || cte.Entity != "query" || len(cte.Rows) != 1 || cte.Rows[0].Values[0] != "c-old-b" ||
		cte.Rows[0].Session != nil || cte.Rows[0].SessionKey != "" || len(cte.MatchedSet) != 0 || len(cte.MatchedKeys) != 0 {
		t.Fatalf("scope or identity leaked through CTE: %+v %v", cte, err)
	}

	// 1. Single-table WINDOW/QUALIFY view scoped to locB must rank WITHIN locB, returning c-old-b.
	winPlan, err := reg.CompilePlan(pickerview.PlanSpec{
		ViewID:       "latest_per_harness",
		LocationKeys: []string{locB.Key()},
	})
	if err != nil {
		t.Fatalf("CompilePlan latest_per_harness: %v", err)
	}
	winRes, err := snap.Eval(context.Background(), winPlan)
	if err != nil {
		t.Fatalf("Eval latest_per_harness at locB: %v", err)
	}
	if !slices.Equal(winRes.MatchedKeys, []string{"c-old-b"}) {
		t.Fatalf("window/QUALIFY at locB = %v, want [c-old-b]", winRes.MatchedKeys)
	}

	// 2. Composed single-table plan scoped to locB succeeds even when total catalog (4) > max_result_rows (2),
	// while locA (3 sessions > 2) still fails explicitly with ErrLimitExceeded.
	planLocB, err := reg.CompilePlan(pickerview.PlanSpec{
		Target:       pickerview.TargetSessions,
		StateID:      pickerview.StateAll,
		LocationKeys: []string{locB.Key()},
	})
	if err != nil {
		t.Fatalf("CompilePlan locB: %v", err)
	}
	resLocB, err := snap.Eval(context.Background(), planLocB)
	if err != nil || !slices.Equal(resLocB.MatchedKeys, []string{"c-old-b"}) {
		t.Fatalf("locB over-catalog-limit eval = (%v, %v), want [c-old-b]", resLocB, err)
	}
	planLocA, err := reg.CompilePlan(pickerview.PlanSpec{
		Target:       pickerview.TargetSessions,
		StateID:      pickerview.StateAll,
		LocationKeys: []string{locA.Key()},
	})
	if err != nil {
		t.Fatalf("CompilePlan locA: %v", err)
	}
	if _, err := snap.Eval(context.Background(), planLocA); !errors.Is(err, pickerview.ErrLimitExceeded) {
		t.Fatalf("locA (3 > max 2) err = %v, want ErrLimitExceeded", err)
	}

	// 3. session_locations-rooted view respects LocationKeys.
	slPlan, err := reg.CompilePlan(pickerview.PlanSpec{
		ViewID:       "loc_attachments",
		LocationKeys: []string{locB.Key()},
	})
	if err != nil {
		t.Fatalf("CompilePlan loc_attachments: %v", err)
	}
	slRes, err := snap.Eval(context.Background(), slPlan)
	if err != nil || !slices.Equal(slRes.MatchedKeys, []string{"c-old-b"}) {
		t.Fatalf("session_locations at locB = (%v, %v), want [c-old-b]", slRes, err)
	}
}

func TestPickerViewParityMuxInferenceCrossHostContextLabelsAndViewIdentities(t *testing.T) {
	cfg := config.Default()
	cfg.Picker.Groups = []config.PickerGroupPreset{
		{ID: "host_loc", Label: "Host / Location", By: config.StringList{"COALESCE(host, 'local')", "location_id"}},
	}
	cfg.Picker.Views = []config.PickerViewPreset{
		{ID: "occ", Label: "Occupancy", Query: "SELECT id, pane_count, session_count FROM location_occupancy ORDER BY id"},
		{ID: "ctx", Label: "Context", Query: "SELECT id, context_tokens, context_window, context_pct FROM sessions ORDER BY id"},
		{ID: "loc_mux", Label: "Loc Mux", Query: "SELECT path, mux FROM locations WHERE kind = 'concrete' ORDER BY path"},
	}
	reg, err := pickerview.Compile(cfg)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	// 1. CompilePanesPlanForTable with GroupLocation resolves loc:<hex> to display path (matching Sessions),
	// and multi-dimension user groups with location_id resolve their location_id dimension too.
	snap, _ := buildFixtureSnapshot(t, pickerview.Scope{})
	paneLocPlan, grouped, err := reg.CompilePanesPlanForTable(pickerview.PanesOn, pickerview.GroupLocation, nil)
	if err != nil || !grouped {
		t.Fatalf("CompilePanesPlanForTable(GroupLocation): grouped=%v err=%v", grouped, err)
	}
	paneLocRes, err := snap.Eval(context.Background(), paneLocPlan)
	if err != nil || len(paneLocRes.Rows) != 2 {
		t.Fatalf("Eval paneLocPlan = (%+v, %v)", paneLocRes, err)
	}
	for _, r := range paneLocRes.Rows {
		if len(r.Group.Labels) != 1 || strings.HasPrefix(r.Group.Labels[0], "loc:") {
			t.Fatalf("pane GroupLocation rendered raw hash label: %+v", r.Group)
		}
	}
	multiLocPlan, err := reg.CompilePlan(pickerview.PlanSpec{
		Target:  pickerview.TargetSessions,
		StateID: pickerview.StateNeedsYou,
		GroupID: "host_loc",
	})
	if err != nil {
		t.Fatalf("CompilePlan host_loc: %v", err)
	}
	multiLocRes, err := snap.Eval(context.Background(), multiLocPlan)
	if err != nil || len(multiLocRes.Rows) != 1 || !slices.Equal(multiLocRes.Rows[0].Group.Labels, []string{"local", "work / code"}) {
		t.Fatalf("multi-dim host_loc labels = %+v (err=%v)", multiLocRes, err)
	}

	// 2. Builtin hosts_overview (host_summary) and location_occupancy populate Host / Location identities,
	// and unknown location_occupancy.pane_count remains NULL (matching current service semantics).
	hostViewPlan, err := reg.CompilePlan(pickerview.PlanSpec{ViewID: pickerview.ViewHostsOverview})
	if err != nil {
		t.Fatalf("CompilePlan hosts_overview: %v", err)
	}
	hostViewRes, err := snap.Eval(context.Background(), hostViewPlan)
	if err != nil || len(hostViewRes.Rows) != 3 {
		t.Fatalf("Eval hosts_overview = (%+v, %v)", hostViewRes, err)
	}
	if hostViewRes.Rows[0].Host == nil || hostViewRes.Rows[0].PickerKey != "local" {
		t.Fatalf("hosts_overview missing HostIdentity correlation: %+v", hostViewRes.Rows[0])
	}

	occPlan, err := reg.CompilePlan(pickerview.PlanSpec{ViewID: "occ"})
	if err != nil {
		t.Fatalf("CompilePlan occ: %v", err)
	}
	occRes, err := snap.Eval(context.Background(), occPlan)
	if err != nil || len(occRes.Rows) == 0 {
		t.Fatalf("Eval occ = (%+v, %v)", occRes, err)
	}
	sawRemoteNullPaneCount := false
	for _, r := range occRes.Rows {
		if r.Location == nil || r.PickerKey != r.Location.RawKey {
			t.Fatalf("location_occupancy missing LocationIdentity correlation: %+v", r)
		}
		if r.Location.Remote && r.Values[1] == nil {
			sawRemoteNullPaneCount = true
		}
	}
	if !sawRemoteNullPaneCount {
		t.Fatal("expected remote location_occupancy.pane_count to remain NULL when unreported")
	}

	// 3. Mux inference must never turn a peer alias or local '::' socket path into mux;
	// unverified local hints and loose peer Agents must not fabricate location_id/membership;
	// cross-host SessionLocationKeys and ambiguous cross-host raw LocationKeys fail closed;
	// context_pct uses view.ContextUsage (ScreenContext + rounding).
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	sharedRaw := mux.Location{Instance: "sock-a::default", SessionID: "$1", Session: "main", WindowID: "@1", Window: "dev"}
	peerSock := mux.Location{Instance: "homelab::sock-b::default", SessionID: "$2", Session: "remote", WindowID: "@2", Window: "ops"}
	pSnap, err := pickerview.BuildSnapshot(pickerview.SnapshotInput{
		Now:      now,
		MuxScope: "tmux:sock-a::default",
		Sessions: []session.Session{
			{Details: session.Details{ID: "s-round", Harness: "claude", CtxTok: 999, CtxWindow: 1000, Last: now}},
			{Details: session.Details{ID: "s-pi-screen", Harness: "pi", Last: now}},
			{Details: session.Details{ID: "s-unverified", Harness: "codex", Last: now}},
			{Details: session.Details{ID: "s-peer-loose", Harness: "codex", Last: now}, Host: "homelab"},
		},
		Meta: map[string]view.RowMeta{
			"s-round":              {Runtime: state.Runtime{State: state.Live}},
			"s-pi-screen":          {Runtime: state.Runtime{State: state.Live}, ScreenContext: "64%/200k"},
			"s-unverified":         {Runtime: state.Runtime{State: state.Live}, LocationKey: sharedRaw.Key(), LocationPath: sharedRaw.DisplayPath()},
			"homelab/s-peer-loose": {Runtime: state.Runtime{State: state.Live}, LocationKey: peerSock.Key(), LocationPath: peerSock.DisplayPath()},
		},
		SessionLocationKeys: map[string][]string{
			// Local session attempts to claim a peer-only raw location key -> must be rejected.
			"s-round": {sharedRaw.Key(), peerSock.Key()},
		},
		Locations: []pickerview.LocationInput{
			{Location: sharedRaw, Host: "", Live: true, PaneCount: 1, HasPaneCount: true, SessionCount: -1},
			// Same raw key on another host to verify cross-host raw LocationKeys ambiguity fails closed.
			{Location: sharedRaw, Host: "other", Live: true, SessionCount: -1},
			// Remote peer location with empty Mux and raw Instance "homelab::..." + loose Agents hint.
			{Location: peerSock, Host: "homelab", Live: true, Agents: []string{"homelab/s-peer-loose"}, SessionCount: -1},
		},
	})
	if err != nil {
		t.Fatalf("BuildSnapshot parity fixture: %v", err)
	}

	// Verify mux inference: local '::' socket stays "tmux"; remote "homelab::..." does NOT become "homelab".
	muxPlan, err := reg.CompilePlan(pickerview.PlanSpec{ViewID: "loc_mux"})
	if err != nil {
		t.Fatalf("CompilePlan loc_mux: %v", err)
	}
	muxRes, err := pSnap.Eval(context.Background(), muxPlan)
	if err != nil {
		t.Fatalf("Eval loc_mux: %v", err)
	}
	for _, r := range muxRes.Rows {
		if r.Location.Host == "" && r.Values[1] != "tmux" {
			t.Fatalf("local '::' socket inferred mux=%v, want tmux", r.Values[1])
		}
		if r.Location.Host == "homelab" && r.Values[1] != nil {
			t.Fatalf("remote peer location inferred mux=%v, want nil (never peer alias or local mux)", r.Values[1])
		}
	}

	// Verify unverified local hint & loose peer Agents did NOT fabricate session_locations / location_id.
	if locs := pSnap.SessionLocations("s-unverified"); len(locs) != 0 {
		t.Fatalf("unverified local display hint leaked into SessionLocations: %+v", locs)
	}
	if locs := pSnap.SessionLocations("homelab/s-peer-loose"); len(locs) != 0 {
		t.Fatalf("loose peer Agents hint leaked into SessionLocations: %+v", locs)
	}
	// Cross-host peerSock key on local s-round was rejected; only local sharedRaw remains.
	if locs := pSnap.SessionLocations("s-round"); len(locs) != 1 || locs[0].Host != "" {
		t.Fatalf("s-round SessionLocations = %+v, want only local sharedRaw", locs)
	}
	// Ambiguous cross-host raw key fails closed under all-hosts scope, while opaque loc:<hex> targets local exact match.
	if got := pSnap.SessionsAtLocations([]string{sharedRaw.Key()}, nil); len(got) != 0 {
		t.Fatalf("ambiguous cross-host raw key should fail closed, got %+v", got)
	}
	localOpaque := axql.OpaqueLocationKey("", sharedRaw.Key())
	if got := pSnap.SessionsAtLocations([]string{localOpaque}, nil); !got["s-round"] || len(got) != 1 {
		t.Fatalf("opaque local key should resolve s-round unambiguously, got %+v", got)
	}

	// Verify context_pct rounding (999/1000 -> 100) and ScreenContext ("64%/200k" -> pct=64, win=200000).
	ctxPlan, err := reg.CompilePlan(pickerview.PlanSpec{ViewID: "ctx"})
	if err != nil {
		t.Fatalf("CompilePlan ctx: %v", err)
	}
	ctxRes, err := pSnap.Eval(context.Background(), ctxPlan)
	if err != nil {
		t.Fatalf("Eval ctx: %v", err)
	}
	byID := map[string][]any{}
	for _, r := range ctxRes.Rows {
		byID[r.Values[0].(string)] = r.Values
	}
	if got := byID["s-round"]; got[1] != int64(999) || got[2] != int64(1000) || got[3] != int64(100) {
		t.Fatalf("s-round context = %#v, want [s-round 999 1000 100]", got)
	}
	if got := byID["s-pi-screen"]; got[1] != int64(0) || got[2] != int64(200000) || got[3] != int64(64) {
		t.Fatalf("s-pi-screen context = %#v, want [s-pi-screen 0 200000 64]", got)
	}
}

func TestPickerViewAmbiguousIdentitiesFailClosedAndRejectStaleUnverifiedAttachments(t *testing.T) {
	cfg := config.Default()
	cfg.Picker.Filters = []config.PickerFilterPreset{
		{ID: "claude", Label: "Claude", Where: "harness = 'claude'"},
	}
	cfg.Picker.Views = []config.PickerViewPreset{
		{ID: "sl_all", Label: "Attachments", Query: "SELECT session_id, location_id FROM session_locations ORDER BY session_id"},
	}
	reg, err := pickerview.Compile(cfg)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	locLive := mux.Location{Instance: "tmux::1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
	locParent := mux.Location{Instance: "tmux::1", SessionID: "$1", Session: "work"}
	locClosed := mux.Location{Instance: "tmux::1", SessionID: "$2", Session: "old", WindowID: "@2", Window: "hist"}
	locMissing := mux.Location{Instance: "tmux::1", SessionID: "$9", Session: "gone", WindowID: "@9", Window: "missing"}
	locOtherMux := mux.Location{Instance: "rex::rex:1", SessionID: "sp-1", Session: "desk", WindowID: "tab-1", Window: "pair"}
	locPeerLive := mux.Location{Instance: "homelab::tmux::1", SessionID: "$5", Session: "lab", WindowID: "@5", Window: "ops"}

	// 1. Duplicate ambiguous identities (same peer ID with different harness, duplicate
	// local ID, and pre-save/saved collision) must fail closed in BOTH input orders.
	preNative := "pane-aaaaaaaaaaaaaaaaaaaaaaaa"
	preUUID := "22222222-2222-4222-8222-222222222222"
	peerA := session.Session{Details: session.Details{ID: "dup-peer", Harness: "claude", Last: now}, Host: "homelab"}
	peerB := session.Session{Details: session.Details{ID: "dup-peer", Harness: "codex", Last: now}, Host: "homelab"}
	localA := session.Session{Details: session.Details{ID: "dup-local", Harness: "claude", Last: now}}
	localB := session.Session{Details: session.Details{ID: "dup-local", Harness: "codex", Last: now}}
	prePane := session.Session{Details: session.Details{ID: preNative, Harness: "pi", Last: now}, LivePane: "tmux::%9"}
	preSaved := session.Session{Details: session.Details{ID: preUUID, Harness: "pi", Last: now}}
	clean := session.Session{Details: session.Details{ID: "s-clean", Harness: "claude", Last: now}}

	for _, order := range []struct {
		name string
		rows []session.Session
	}{
		{"forward", []session.Session{peerA, peerB, localA, localB, prePane, preSaved, clean}},
		{"reversed", []session.Session{clean, preSaved, prePane, localB, localA, peerB, peerA}},
	} {
		t.Run(order.name, func(t *testing.T) {
			snap, err := pickerview.BuildSnapshot(pickerview.SnapshotInput{
				Now:         now,
				MuxScope:    "tmux:default",
				Sessions:    order.rows,
				PreSaveKeys: map[string]string{preNative: preUUID},
				Meta: map[string]view.RowMeta{
					"homelab/dup-peer": {Runtime: state.Runtime{State: state.Live}},
					"dup-local":        {Runtime: state.Runtime{State: state.Live}},
					preNative:          {Runtime: state.Runtime{State: state.Live}},
					preUUID:            {Runtime: state.Runtime{State: state.Live}},
					"s-clean":          {Runtime: state.Runtime{State: state.Live}},
				},
				SessionLocationKeys: map[string][]string{
					"homelab/dup-peer": {locPeerLive.Key()},
					"dup-local":        {locLive.Key()},
					preNative:          {locLive.Key()},
					preUUID:            {locLive.Key()},
					"s-clean":          {locLive.Key()},
				},
				Locations: []pickerview.LocationInput{
					{Location: locLive, Live: true, Mux: "tmux", PaneCount: 1, HasPaneCount: true, SessionCount: -1},
					{Location: locPeerLive, Host: "homelab", Live: true, Mux: "tmux", SessionCount: -1},
				},
			})
			if err != nil {
				t.Fatalf("BuildSnapshot(%s): %v", order.name, err)
			}
			plan, err := reg.CompilePlan(pickerview.PlanSpec{
				Target:    pickerview.TargetSessions,
				StateID:   pickerview.StateAll,
				FilterIDs: []string{"claude"},
			})
			if err != nil {
				t.Fatalf("CompilePlan: %v", err)
			}
			res, err := snap.Eval(context.Background(), plan)
			if err != nil {
				t.Fatalf("Eval: %v", err)
			}
			if !slices.Equal(res.MatchedKeys, []string{"s-clean"}) {
				t.Fatalf("order=%s claude matched=%v, want only [s-clean]", order.name, res.MatchedKeys)
			}
			for _, dropped := range []string{"homelab/dup-peer", "dup-local", preNative, preUUID} {
				if res.MatchedSet[dropped] {
					t.Fatalf("order=%s leaked ambiguous key %q into MatchedSet", order.name, dropped)
				}
				if _, ok := snap.SessionByKey(dropped); ok {
					t.Fatalf("order=%s retained ambiguous key %q in SessionByKey", order.name, dropped)
				}
			}
			// ExtraSessionKeys must never re-admit dropped ambiguous identities.
			if got := snap.SessionsAtLocations([]string{locLive.Key()}, []string{"homelab/dup-peer", "dup-local"}); got["homelab/dup-peer"] || got["dup-local"] {
				t.Fatalf("order=%s extraSessionKeys re-admitted ambiguous key: %+v", order.name, got)
			}
		})
	}

	// 2. Unverified raw associations, observed-only views, and missing/stale/parent
	// attachments must never enter verified session_locations or broaden membership.
	snap, err := pickerview.BuildSnapshot(pickerview.SnapshotInput{
		Now:      now,
		MuxScope: "composite:tmux+rex",
		Sessions: []session.Session{
			{Details: session.Details{ID: "s-stale", Harness: "claude", Last: now}},
			{Details: session.Details{ID: "s-obs", Harness: "omp", Last: now}, ObservedOnly: true},
			{Details: session.Details{ID: "s-obs-stopped", Harness: "omp", Last: now}, ObservedOnly: true},
			{Details: session.Details{ID: "s-good", Harness: "claude", Last: now}},
		},
		Meta: map[string]view.RowMeta{
			"s-stale":       {Runtime: state.Runtime{State: state.Live}, Mux: "tmux"},
			"s-obs":         {Runtime: state.Runtime{State: state.Live}, LocationKey: locLive.Key(), LocationPath: locLive.DisplayPath(), Mux: "tmux"},
			"s-obs-stopped": {Runtime: state.Runtime{State: state.Idle}, LocationKey: locLive.Key(), LocationPath: locLive.DisplayPath(), Mux: "tmux"},
			"s-good":        {Runtime: state.Runtime{State: state.Live}, Mux: "tmux"},
		},
		SessionLocationKeys: map[string][]string{
			// Only stale (closed), missing, and parent keys -> zero verified attachments.
			"s-stale": {locClosed.Key(), locMissing.Key(), locParent.Key()},
			// Even if caller passes a raw key for ObservedOnly, it must not become verified.
			"s-obs":  {locLive.Key()},
			"s-good": {locLive.Key(), locOtherMux.Key()},
		},
		Panes: []pickerview.PaneInput{
			{Key: "proc-stale", Process: "nvim", Mux: "tmux", RawLocationKey: locMissing.Key(), RowIndex: -1},
			{Key: "proc-closed", Process: "zsh", Mux: "tmux", RawLocationKey: locClosed.Key(), RowIndex: -1},
		},
		Locations: []pickerview.LocationInput{
			{Location: locLive, Live: true, Mux: "tmux", PaneCount: 1, HasPaneCount: true, SessionCount: -1},
			{Location: locClosed, Live: false, Mux: "tmux", SessionCount: -1},
			{Location: locOtherMux, Live: true, Mux: "rex", PaneCount: 1, HasPaneCount: true, SessionCount: -1},
		},
	})
	if err != nil {
		t.Fatalf("BuildSnapshot stale/unverified: %v", err)
	}

	// Only s-good has verified session_locations; s-stale, s-obs, s-obs-stopped have none.
	slPlan, err := reg.CompilePlan(pickerview.PlanSpec{ViewID: "sl_all"})
	if err != nil {
		t.Fatalf("CompilePlan sl_all: %v", err)
	}
	slRes, err := snap.Eval(context.Background(), slPlan)
	if err != nil {
		t.Fatalf("Eval sl_all: %v", err)
	}
	if len(slRes.Rows) != 2 || slRes.Rows[0].SessionKey != "s-good" || slRes.Rows[1].SessionKey != "s-good" {
		t.Fatalf("session_locations leaked stale/unverified rows: %+v", slRes.Rows)
	}
	if got := snap.SessionLocations("s-stale"); len(got) != 0 {
		t.Fatalf("s-stale SessionLocations = %+v, want empty", got)
	}
	if got := snap.SessionLocations("s-obs"); len(got) != 0 {
		t.Fatalf("observed-only s-obs promoted into verified SessionLocations: %+v", got)
	}
	if got := snap.LocationSessions(locLive.Key()); len(got) != 1 || got[0].PickerKey != "s-good" {
		t.Fatalf("LocationSessions(locLive) = %+v, want only verified [s-good]", got)
	}
	// Live observed-only s-obs stays visible via display-only SessionsAtLocations,
	// while stopped s-obs-stopped and stale s-stale do NOT.
	if atLive := snap.SessionsAtLocations([]string{locLive.Key()}, nil); !atLive["s-good"] || !atLive["s-obs"] || atLive["s-obs-stopped"] || atLive["s-stale"] {
		t.Fatalf("SessionsAtLocations(locLive) = %+v, want s-good + live s-obs only", atLive)
	}
	// Missing/closed panes do not appear at missing/closed locations.
	if got := snap.PanesAtLocations([]string{locMissing.Key(), locClosed.Key()}); len(got) != 0 {
		t.Fatalf("stale/missing panes broadened PanesAtLocations: %+v", got)
	}
	// Missing LocationKeys paired with extraSessionKeys must NOT broaden session_locations.
	slMissingPlan, err := reg.CompilePlan(pickerview.PlanSpec{
		ViewID:           "sl_all",
		LocationKeys:     []string{locMissing.Key()},
		ExtraSessionKeys: []string{"s-good"},
	})
	if err != nil {
		t.Fatalf("CompilePlan slMissing: %v", err)
	}
	slMissingRes, err := snap.Eval(context.Background(), slMissingPlan)
	if err != nil || len(slMissingRes.Rows) != 0 {
		t.Fatalf("missing LocationKeys broadened session_locations: %+v err=%v", slMissingRes, err)
	}

	// 3. Under Scope.Mux="tmux", a live session whose only verified input attachment
	// is missing/stale/other-mux must NOT broaden tmux membership via stale rm.Mux.
	muxSnap, err := pickerview.BuildSnapshot(pickerview.SnapshotInput{
		Now:      now,
		Scope:    pickerview.Scope{Mux: "tmux"},
		MuxScope: "composite:tmux+rex",
		Sessions: []session.Session{
			{Details: session.Details{ID: "s-rex-only", Harness: "claude", Last: now}},
			{Details: session.Details{ID: "s-stale-only", Harness: "claude", Last: now}},
		},
		Meta: map[string]view.RowMeta{
			"s-rex-only":   {Runtime: state.Runtime{State: state.Live}, Mux: "tmux"},
			"s-stale-only": {Runtime: state.Runtime{State: state.Live}, Mux: "tmux"},
		},
		SessionLocationKeys: map[string][]string{
			"s-rex-only":   {locOtherMux.Key()},
			"s-stale-only": {locClosed.Key()},
		},
		Locations: []pickerview.LocationInput{
			{Location: locLive, Live: true, Mux: "tmux", PaneCount: 1, HasPaneCount: true, SessionCount: -1},
			{Location: locClosed, Live: false, Mux: "tmux", SessionCount: -1},
			{Location: locOtherMux, Live: true, Mux: "rex", PaneCount: 1, HasPaneCount: true, SessionCount: -1},
		},
	})
	if err != nil {
		t.Fatalf("BuildSnapshot mux scope: %v", err)
	}
	if _, ok := muxSnap.SessionByKey("s-rex-only"); ok {
		t.Fatal("Scope.Mux=tmux broadened to live session attached only to rex")
	}
	if _, ok := muxSnap.SessionByKey("s-stale-only"); ok {
		t.Fatal("Scope.Mux=tmux broadened to live session with only stale closed attachment")
	}
}

func TestPickerControlDocsAndConfigExamplesCompile(t *testing.T) {
	root := filepath.Join("..", "..")
	readDoc := func(rel string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		return strings.ReplaceAll(string(b), "\r\n", "\n")
	}

	readme := readDoc("README.md")
	axqlDoc := readDoc("AXQL.md")
	exampleToml := readDoc("config.example.toml")
	manPage := readDoc(filepath.Join("man", "ax.1"))

	// Verify cross-doc anchor link and named-view coverage across docs.
	if !strings.Contains(readme, "AXQL.md#programmable-picker-controls") {
		t.Fatal("README.md missing link to AXQL.md#programmable-picker-controls")
	}
	if !strings.Contains(axqlDoc, "## Programmable Picker Controls") {
		t.Fatal("AXQL.md missing '## Programmable Picker Controls' heading")
	}
	for name, body := range map[string]string{
		"README.md":           readme,
		"AXQL.md":             axqlDoc,
		"config.example.toml": exampleToml,
		"man/ax.1":            manPage,
	} {
		for _, want := range []string{"[[picker.view]]", "default_view", "hosts_overview"} {
			if !strings.Contains(body, want) {
				t.Errorf("%s missing named view documentation %q", name, want)
			}
		}
		if strings.Contains(strings.ToLower(body), "zero transcript reads") {
			t.Errorf("%s contains blanket 'zero transcript reads' phrasing despite explicit transcript named views", name)
		}
	}
	for name, body := range map[string]string{
		"README.md": readme,
		"AXQL.md":   axqlDoc,
		"man/ax.1":  manPage,
	} {
		if !strings.Contains(body, "one explicit peer") {
			t.Errorf("%s missing transcript single-host scope constraint ('one explicit peer')", name)
		}
		if !strings.Contains(strings.ToLower(body), "client scope") {
			t.Errorf("%s missing live-filter (a) client scope constraint", name)
		}
	}
	for _, want := range []string{
		"Filters & Presets",
		"AXQL views",
		"AXQL View Controls",
		"[[picker.state]]",
		"[[picker.filter]]",
		"[[picker.group]]",
		"[[picker.panes]]",
		"[[picker.view]]",
		"AX_CONFIG=/dev/null",
	} {
		if !strings.Contains(manPage, want) {
			t.Errorf("man/ax.1 missing %q", want)
		}
	}

	// Extract commented [picker] section from config.example.toml and uncomment it.
	var cfgExampleLines []string
	inPicker := false
	for _, line := range strings.Split(exampleToml, "\n") {
		if line == "# [picker]" {
			inPicker = true
		}
		if !inPicker {
			continue
		}
		if strings.TrimSpace(line) == "" {
			break
		}
		if trimmed, ok := strings.CutPrefix(line, "# "); ok {
			cfgExampleLines = append(cfgExampleLines, trimmed)
		} else if line == "#" {
			cfgExampleLines = append(cfgExampleLines, "")
		} else {
			break
		}
	}
	if len(cfgExampleLines) == 0 {
		t.Fatal("failed to extract commented [picker] example from config.example.toml")
	}

	extractTomlBlock := func(doc, marker string) string {
		t.Helper()
		idx := strings.Index(doc, marker)
		if idx < 0 {
			t.Fatalf("marker %q not found", marker)
		}
		rest := doc[idx:]
		start := strings.Index(rest, "```toml\n")
		if start < 0 {
			t.Fatalf("toml block after %q not found", marker)
		}
		rest = rest[start+len("```toml\n"):]
		end := strings.Index(rest, "\n```")
		if end < 0 {
			t.Fatalf("unterminated toml block after %q", marker)
		}
		return rest[:end]
	}

	examples := map[string]string{
		"config.example.toml": strings.Join(cfgExampleLines, "\n"),
		"README.md":           extractTomlBlock(readme, "#### Programmable Picker Controls"),
		"AXQL.md":             extractTomlBlock(axqlDoc, "## Programmable Picker Controls"),
	}

	for name, tomlText := range examples {
		t.Run(name, func(t *testing.T) {
			cfgPath := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(cfgPath, []byte(tomlText), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("AX_CONFIG", cfgPath)
			cfg, err := config.Load()
			if err != nil {
				t.Fatalf("config.Load(%s) failed: %v\n%s", name, err, tomlText)
			}
			reg, err := pickerview.Compile(cfg)
			if err != nil {
				t.Fatalf("pickerview.Compile(%s) failed: %v", name, err)
			}
			// Verify default view resolves cleanly.
			if _, ok := reg.DefaultView(); !ok {
				t.Fatalf("%s expected an enabled default_view", name)
			}
			// Compile executable plans for every documented Session, Location, Host, Panes, and View preset.
			if sp, ok := reg.DefaultState(pickerview.TargetSessions); ok {
				var groupID string
				if gp, ok := reg.DefaultGroup(pickerview.TargetSessions); ok {
					groupID = gp.ID
				}
				if _, err := reg.CompilePlan(pickerview.PlanSpec{
					Target:    pickerview.TargetSessions,
					StateID:   sp.ID,
					FilterIDs: reg.DefaultFilters(pickerview.TargetSessions),
					GroupID:   groupID,
				}); err != nil {
					t.Fatalf("%s default sessions plan failed: %v", name, err)
				}
			}
			for _, f := range reg.Filters(pickerview.TargetSessions) {
				if _, err := reg.CompilePlan(pickerview.PlanSpec{
					Target:    pickerview.TargetSessions,
					FilterIDs: []string{f.ID},
				}); err != nil {
					t.Fatalf("%s session filter %q failed: %v", name, f.ID, err)
				}
			}
			for _, g := range reg.Groups(pickerview.TargetLocations) {
				if _, err := reg.CompilePlan(pickerview.PlanSpec{
					Target:  pickerview.TargetLocations,
					GroupID: g.ID,
				}); err != nil {
					t.Fatalf("%s location group %q failed: %v", name, g.ID, err)
				}
			}
			for _, f := range reg.Filters(pickerview.TargetLocations) {
				if _, err := reg.CompilePlan(pickerview.PlanSpec{
					Target:    pickerview.TargetLocations,
					FilterIDs: []string{f.ID},
				}); err != nil {
					t.Fatalf("%s location filter %q failed: %v", name, f.ID, err)
				}
			}
			for _, s := range reg.States(pickerview.TargetHosts) {
				if _, err := reg.CompilePlan(pickerview.PlanSpec{
					Target:  pickerview.TargetHosts,
					StateID: s.ID,
				}); err != nil {
					t.Fatalf("%s host state %q failed: %v", name, s.ID, err)
				}
			}
			for _, f := range reg.Filters(pickerview.TargetHosts) {
				if _, err := reg.CompilePlan(pickerview.PlanSpec{
					Target:    pickerview.TargetHosts,
					FilterIDs: []string{f.ID},
				}); err != nil {
					t.Fatalf("%s host filter %q failed: %v", name, f.ID, err)
				}
			}
			for _, g := range reg.Groups(pickerview.TargetHosts) {
				if _, err := reg.CompilePlan(pickerview.PlanSpec{
					Target:  pickerview.TargetHosts,
					GroupID: g.ID,
				}); err != nil {
					t.Fatalf("%s host group %q failed: %v", name, g.ID, err)
				}
			}
			for _, pn := range reg.Panes() {
				if _, _, err := reg.CompilePanesPlanForTable(pn.ID, "", nil); err != nil {
					t.Fatalf("%s panes preset %q failed: %v", name, pn.ID, err)
				}
			}
			for _, vp := range reg.Views() {
				if vp.RequiresTranscript {
					if _, err := reg.CompilePlan(pickerview.PlanSpec{ViewID: vp.ID}); !errors.Is(err, pickerview.ErrTranscriptDisallowed) {
						t.Fatalf("%s transcript view %q must be disallowed for in-memory plan, got %v", name, vp.ID, err)
					}
					if _, err := axql.ParseReadOnlySelect(vp.Query, axql.ParseOptions{Limits: reg.Limits()}); err != nil {
						t.Fatalf("%s transcript view %q query parse failed: %v", name, vp.ID, err)
					}
					continue
				}
				if _, err := reg.CompilePlan(pickerview.PlanSpec{ViewID: vp.ID}); err != nil {
					t.Fatalf("%s view %q failed: %v", name, vp.ID, err)
				}
			}
		})
	}
}
