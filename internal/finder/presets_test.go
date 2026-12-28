package finder

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/pickerview"
	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

func newPresetTestScreen(t *testing.T, cols, rows int) *screen {
	t.Helper()
	out, err := os.CreateTemp(t.TempDir(), "terminal")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = out.Close() })
	return &screen{out: out, cols: cols, rows: rows, events: make(chan ev, 32)}
}

func newPresetTestPicker(t *testing.T, cfg config.Config, rows []session.Session, meta map[string]view.RowMeta) *picker {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if meta == nil {
		meta = map[string]view.RowMeta{}
	}
	p := &picker{
		View: View{
			Config:   cfg,
			Sessions: rows,
			Meta:     meta,
		},
		scope:     scopeMain,
		archive:   retention.ActiveOnly,
		collapsed: map[string]bool{},
		marks:     map[string]bool{},
		visual:    -1,
		km:        keys.Build(cfg.Keys),
		sc:        newPresetTestScreen(t, 140, 32),
	}
	p.applyInitialLoad(p.View, false)
	return p
}

func TestPresetSessionStateAndCustomMultiFieldGroup(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	dirA := filepath.Join(t.TempDir(), "alpha")
	dirB := filepath.Join(t.TempDir(), "beta")

	cfg := config.Default()
	cfg.Picker = config.PickerConfig{
		DefaultState: "claude_live",
		DefaultGroup: "host_dir",
		States: []config.PickerStatePreset{
			{
				ID:    "claude_live",
				Label: "Claude Live",
				Where: "live = true AND harness = 'claude'",
			},
		},
		Groups: []config.PickerGroupPreset{
			{
				ID:    "host_dir",
				Label: "Host + Dir",
				By:    config.StringList{"COALESCE(host, 'local')", "dir"},
			},
		},
	}

	rows := []session.Session{
		{Details: session.Details{ID: "c1", Harness: "claude", Dir: dirA, Last: now}},
		{Details: session.Details{ID: "c2", Harness: "claude", Dir: dirB, Last: now.Add(-time.Minute)}, Host: "box01"},
		{Details: session.Details{ID: "x1", Harness: "codex", Dir: dirA, Last: now.Add(-2 * time.Minute)}},
		{Details: session.Details{ID: "c3", Harness: "claude", Dir: dirA, Last: now.Add(-3 * time.Minute)}},
	}
	meta := map[string]view.RowMeta{
		"c1":       {Runtime: state.Runtime{State: state.Live}},
		"box01/c2": {Runtime: state.Runtime{State: state.Live}},
		"x1":       {Runtime: state.Runtime{State: state.Live}},
		"c3":       {Runtime: state.Runtime{State: state.Idle}},
	}

	p := newPresetTestPicker(t, cfg, rows, meta)
	if p.stateLabel() != "Claude Live" {
		t.Fatalf("stateLabel = %q, want Claude Live", p.stateLabel())
	}
	if p.groupBy != "host_dir" {
		t.Fatalf("groupBy = %q, want host_dir", p.groupBy)
	}
	if got := testMatchIDs(p); !slices.Equal(got, []string{"c1", "c2"}) {
		t.Fatalf("matched sessions = %v, want [c1 c2]", got)
	}
	if len(p.groupRows) != 2 {
		t.Fatalf("groupRows = %+v, want 2 multi-field groups", p.groupRows)
	}
	wantLabels := []string{"local / " + dirA, "box01 / " + dirB}
	gotLabels := []string{p.groupRows[0].label, p.groupRows[1].label}
	if !slices.Equal(gotLabels, wantLabels) {
		t.Fatalf("multi-field group labels = %v, want %v", gotLabels, wantLabels)
	}

	// Folding and unfolding a multi-field custom group works with standard controls.
	p.cursor = 0
	if !p.headerToggle() {
		t.Fatal("headerToggle on custom multi-field group returned false")
	}
	if !p.groupRows[0].collapsed {
		t.Fatal("first custom group should be collapsed after headerToggle")
	}
	if got := testMatchIDs(p); !slices.Equal(got, []string{"c2"}) {
		t.Fatalf("folded matches = %v, want only uncollapsed [c2]", got)
	}
	p.setCollapsedAll(false)
	if got := testMatchIDs(p); !slices.Equal(got, []string{"c1", "c2"}) {
		t.Fatalf("expanded matches = %v, want [c1 c2]", got)
	}
}

func TestPresetFiltersMenuCompositionAndClear(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	cfg := config.Default()
	cfg.Picker = config.PickerConfig{
		Filters: []config.PickerFilterPreset{
			{ID: "claude", Label: "Claude", Set: "agent", Where: "harness = 'claude'"},
			{ID: "codex", Label: "Codex", Set: "agent", Where: "harness = 'codex'"},
			{ID: "managed_only", Label: "Managed Only", Where: "managed = true"},
		},
	}
	rows := []session.Session{
		{Details: session.Details{ID: "a1", Harness: "claude", Last: now}, Managed: true},
		{Details: session.Details{ID: "a2", Harness: "claude", Last: now.Add(-time.Minute)}},
		{Details: session.Details{ID: "b1", Harness: "codex", Last: now.Add(-2 * time.Minute)}, Managed: true},
		{Details: session.Details{ID: "g1", Harness: "gemini", Last: now.Add(-3 * time.Minute)}, Managed: true},
	}
	meta := map[string]view.RowMeta{
		"a1": {Runtime: state.Runtime{State: state.Live, ManagedRunID: "run-1"}},
		"a2": {Runtime: state.Runtime{State: state.Live}},
		"b1": {Runtime: state.Runtime{State: state.Live, ManagedRunID: "run-2"}},
		"g1": {Runtime: state.Runtime{State: state.Live, ManagedRunID: "run-3"}},
	}

	p := newPresetTestPicker(t, cfg, rows, meta)
	if got := testMatchIDs(p); len(got) != 4 {
		t.Fatalf("initial matches = %v, want 4", got)
	}

	// Open unified f Filters & Presets menu, toggle builtin filters / custom filters via keyboard.
	reg := p.ensurePresets()
	items := p.buildPresetMenuItems(reg)
	findSelectableIdx := func(kind presetMenuKind, id string) int {
		pos := 0
		for _, it := range items {
			if it.kind == pmSection {
				continue
			}
			if it.kind == kind && it.id == id {
				return pos
			}
			pos++
		}
		t.Fatalf("menu item %d/%q not found in %+v", kind, id, items)
		return -1
	}

	idxClaude := findSelectableIdx(pmSessionFilter, "claude")
	idxCodex := findSelectableIdx(pmSessionFilter, "codex")
	idxManaged := findSelectableIdx(pmSessionFilter, "managed_only")

	// Drive menu via real f key: navigate down to claude, space, codex, space, managed_only, space, Esc.
	for range idxClaude {
		p.sc.events <- ev{t: evRune, r: 'j'}
	}
	p.sc.events <- ev{t: evRune, r: ' '}
	for range idxCodex - idxClaude {
		p.sc.events <- ev{t: evRune, r: 'j'}
	}
	p.sc.events <- ev{t: evRune, r: ' '}
	for range idxManaged - idxCodex {
		p.sc.events <- ev{t: evRune, r: 'j'}
	}
	p.sc.events <- ev{t: evRune, r: ' '}
	p.sc.events <- ev{t: evEsc}

	p.handle(ev{t: evRune, r: 'f'})

	// (claude OR codex) AND managed_only => a1, b1 (excludes unmanaged a2 and gemini g1).
	if got := testMatchIDs(p); !slices.Equal(got, []string{"a1", "b1"}) {
		t.Fatalf("composed filter matches = %v, want [a1 b1]", got)
	}
	if p.activeFiltersCount() != 3 {
		t.Fatalf("activeFiltersCount = %d, want 3", p.activeFiltersCount())
	}
	if seg := view.StripANSI(p.sessionsToolbarSegment()); !strings.Contains(seg, "Filters: ↻ 3 active") {
		t.Fatalf("toolbar missing Filters chip: %q", seg)
	}
	if hint := view.StripANSI(p.hintLine()); !strings.Contains(hint, "f filters:3") {
		t.Fatalf("hint missing f filters:3: %q", hint)
	}

	// Open menu again and press 'c' to clear filters, then Esc.
	p.sc.events <- ev{t: evRune, r: 'c'}
	p.sc.events <- ev{t: evEsc}
	p.handle(ev{t: evRune, r: 'f'})

	if p.activeFiltersCount() != 0 {
		t.Fatalf("activeFiltersCount after clear = %d, want 0", p.activeFiltersCount())
	}
	if got := testMatchIDs(p); len(got) != 4 {
		t.Fatalf("matches after clear = %v, want all 4", got)
	}
}

func TestPresetLocationFilterPreservesAncestorsAndMultiFieldGroup(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	cfg := config.Default()
	cfg.DefaultLocation = "all"
	cfg.Picker = config.PickerConfig{
		DefaultLocationGroup: "host_mux",
		Filters: []config.PickerFilterPreset{
			{
				ID:     "api_win",
				Label:  "API Windows",
				Target: config.PickerTargetLocations,
				Where:  "window = 'api'",
			},
		},
		Groups: []config.PickerGroupPreset{
			{
				ID:     "host_mux",
				Label:  "Host + Mux",
				Target: config.PickerTargetLocations,
				By:     config.StringList{"COALESCE(host, 'local')", "mux"},
			},
		},
	}

	locAPI := mux.Location{Instance: "tmux::srv", SessionID: "$1", Session: "work", WindowID: "@1", Window: "api"}
	locDocs := mux.Location{Instance: "tmux::srv", SessionID: "$1", Session: "work", WindowID: "@2", Window: "docs"}
	locRemoteAPI := mux.Location{Instance: "tmux::rem", SessionID: "$2", Session: "prod", WindowID: "@9", Window: "api"}

	inv := &mux.Inventory{
		Scope: "composite:local",
		Windows: map[string]mux.LocationRecord{
			locAPI.Key():  {Location: locAPI, Agents: []string{"s1"}, Latest: []string{"s1"}, LastSeen: now},
			locDocs.Key(): {Location: locDocs, Agents: []string{"s2"}, Latest: []string{"s2"}, LastSeen: now},
		},
		LiveSessions: map[string]mux.Pane{
			"s1": {ID: "%1", Location: locAPI, SessionID: "s1"},
			"s2": {ID: "%2", Location: locDocs, SessionID: "s2"},
		},
	}

	p := &picker{
		View: View{
			Config:    cfg,
			Inventory: inv,
			Sessions: []session.Session{
				{Details: session.Details{ID: "s1", Last: now}},
				{Details: session.Details{ID: "s2", Last: now}},
				{Details: session.Details{ID: "r1", Last: now}, Host: "box01"},
			},
			Meta: map[string]view.RowMeta{
				"s1":       {Runtime: state.Runtime{State: state.Live}, LocationKey: locAPI.Key(), Mux: "tmux"},
				"s2":       {Runtime: state.Runtime{State: state.Live}, LocationKey: locDocs.Key(), Mux: "tmux"},
				"box01/r1": {Runtime: state.Runtime{State: state.Live}, LocationKey: locRemoteAPI.Key(), Mux: "tmux"},
			},
			RemoteLocations: []RemoteLocation{
				{LocationRecord: mux.LocationRecord{Location: locRemoteAPI, Agents: []string{"box01/r1"}, LastSeen: now}, Host: "box01"},
			},
			Hosts: []view.HostStatus{
				{Name: "local", State: view.HostOnline, Sessions: 2},
				{Name: "box01", State: view.HostOnline, Sessions: 1},
			},
		},
		scope:     scopeMain,
		archive:   retention.ActiveOnly,
		collapsed: map[string]bool{},
		marks:     map[string]bool{},
		visual:    -1,
		km:        keys.Build(cfg.Keys),
		sc:        newPresetTestScreen(t, 140, 32),
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p.applyInitialLoad(p.View, false)

	// Custom multi-field Location group renders both Host + Mux section headers.
	var headers []string
	for _, r := range p.locations.visible {
		if r.sectionHeader != "" {
			headers = append(headers, r.sectionHeader)
		}
	}
	if !slices.Equal(headers, []string{"box01 / tmux", "local / tmux"}) {
		t.Fatalf("location multi-field headers = %v, want [box01 / tmux local / tmux]", headers)
	}

	// Activate Location filter "api_win" => child @1 (api) matches, parent $1 (work)
	// is preserved as ancestor, and sibling @2 (docs) is excluded.
	p.togglePresetMenuItem(presetMenuItem{kind: pmLocationFilter, id: "api_win"})

	var hasWorkParent, hasAPI, hasDocs, hasProdParent, hasRemoteAPI bool
	for _, r := range p.locations.visible {
		switch {
		case r.host == "" && r.SessionID == "$1" && r.WindowID == "":
			hasWorkParent = true
		case r.host == "" && r.WindowID == "@1":
			hasAPI = true
		case r.host == "" && r.WindowID == "@2":
			hasDocs = true
		case r.host == "box01" && r.SessionID == "$2" && r.WindowID == "":
			hasProdParent = true
		case r.host == "box01" && r.WindowID == "@9":
			hasRemoteAPI = true
		}
	}
	if !hasWorkParent || !hasAPI || hasDocs || !hasProdParent || !hasRemoteAPI {
		t.Fatalf("ancestor preservation mismatch: workParent=%v api=%v docs=%v prodParent=%v remoteAPI=%v rows=%+v",
			hasWorkParent, hasAPI, hasDocs, hasProdParent, hasRemoteAPI, p.locations.visible)
	}
}

func TestPresetPanesSeparateSourceAndSelection(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	cfg := config.Default()
	cfg.DefaultLocation = "all"
	cfg.Picker = config.PickerConfig{
		DefaultPanes: "editors",
		Panes: []config.PickerPanesPreset{
			{ID: "editors", Label: "Editors", Where: "process IN ('nvim', 'vim')"},
		},
	}

	loc := mux.Location{Instance: "tmux::srv", SessionID: "$1", Session: "dev", WindowID: "@1", Window: "code"}
	rows := []session.Session{
		{Details: session.Details{ID: "s1", Harness: "claude", Last: now}},
		{Details: session.Details{ID: "proc-nvim", Last: now}, Process: "nvim --secret-arg=token123", NonAgent: true},
		{Details: session.Details{ID: "proc-zsh", Last: now}, Process: "zsh", NonAgent: true},
	}
	meta := map[string]view.RowMeta{
		"s1":        {Runtime: state.Runtime{State: state.Live}, LocationKey: loc.Key(), Mux: "tmux"},
		"proc-nvim": {Runtime: state.Runtime{State: state.Live}, NonAgent: true, LocationKey: loc.Key(), Mux: "tmux"},
		"proc-zsh":  {Runtime: state.Runtime{State: state.Live}, NonAgent: true, LocationKey: loc.Key(), Mux: "tmux"},
	}

	p := newPresetTestPicker(t, cfg, rows, meta)

	// Default panes preset "editors" keeps agent s1 + editor pane proc-nvim, hides shell proc-zsh.
	if got := testMatchIDs(p); !slices.Equal(got, []string{"s1", "proc-nvim"}) {
		t.Fatalf("editors panes preset matches = %v, want [s1 proc-nvim]", got)
	}
	if got := p.panesPresetLabel(); got != "Editors" {
		t.Fatalf("panesPresetLabel = %q, want Editors", got)
	}
	// Verify snapshot sanitized process name (no command arguments leaked).
	snap, err := p.liveSnapshot()
	if err != nil {
		t.Fatalf("liveSnapshot: %v", err)
	}
	if _, ok := snap.SessionByKey("proc-nvim"); ok {
		t.Fatal("non-agent pane leaked into EntitySessions")
	}
	panesPlan, _, err := p.ensurePresets().CompilePanesPlanForTable("editors", "", nil)
	if err != nil {
		t.Fatalf("CompilePanesPlanForTable: %v", err)
	}
	panesRes, err := snap.Eval(context.Background(), panesPlan)
	if err != nil {
		t.Fatalf("snap.Eval panes: %v", err)
	}
	if len(panesRes.Rows) != 1 || panesRes.Rows[0].Pane == nil || panesRes.Rows[0].Pane.Process != "nvim" {
		t.Fatalf("pane eval rows = %+v, want single sanitized basename nvim", panesRes.Rows)
	}

	// Switch to built-in "shells" via preset menu => only shell pane shown alongside agent s1.
	p.togglePresetMenuItem(presetMenuItem{kind: pmPanesPreset, id: pickerview.PanesShells})
	if got := testMatchIDs(p); !slices.Equal(got, []string{"s1", "proc-zsh"}) {
		t.Fatalf("shells panes preset matches = %v, want [s1 proc-zsh]", got)
	}

	// Switch to "off" => non-agent panes hidden cleanly.
	p.togglePresetMenuItem(presetMenuItem{kind: pmPanesPreset, id: pickerview.PanesOff})
	if !p.hideNonAgentPanes {
		t.Fatal("hideNonAgentPanes should be true when panes=off")
	}
	if got := testMatchIDs(p); !slices.Equal(got, []string{"s1"}) {
		t.Fatalf("off panes preset matches = %v, want [s1]", got)
	}
}

func TestPresetZeroConfigParityAndNeedsYou(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	cfg := config.Default()
	cfg.DefaultLocation = "all"
	rows := []session.Session{
		{Details: session.Details{ID: "need", Harness: "claude", Last: now}},
		{Details: session.Details{ID: "work", Harness: "codex", Last: now.Add(-time.Minute)}},
		{Details: session.Details{ID: "sub", Harness: "claude", Subagent: true, Last: now.Add(-2 * time.Minute)}},
		{Details: session.Details{ID: "proc-sh", Last: now.Add(-3 * time.Minute)}, Process: "zsh", NonAgent: true},
	}
	meta := map[string]view.RowMeta{
		"need":    {Runtime: state.Runtime{State: state.Live, Waiting: "input"}},
		"work":    {Runtime: state.Runtime{State: state.Live, Activity: state.Working}},
		"sub":     {Runtime: state.Runtime{State: state.Live}},
		"proc-sh": {Runtime: state.Runtime{State: state.Live}, NonAgent: true},
	}

	p := newPresetTestPicker(t, cfg, rows, meta)

	// Zero-config default matches exact native state choices and dims.
	choices := p.presetStateChoices()
	if len(choices) != len(stateChoices) {
		t.Fatalf("zero-config state choices len = %d, want %d", len(choices), len(stateChoices))
	}
	for i, want := range stateChoices {
		if choices[i].label != want.label {
			t.Fatalf("state choice %d = %q, want %q", i, choices[i].label, want.label)
		}
	}
	if p.stateLabel() != "Top-level" {
		t.Fatalf("zero-config stateLabel = %q, want Top-level", p.stateLabel())
	}
	if got := testMatchIDs(p); !slices.Equal(got, []string{"need", "work", "proc-sh"}) {
		t.Fatalf("zero-config default matches = %v, want [need work proc-sh]", got)
	}
	if p.hiddenSubagents != 1 {
		t.Fatalf("zero-config hiddenSubagents = %d, want 1", p.hiddenSubagents)
	}
	if seg := view.StripANSI(p.sessionsToolbarSegment()); strings.Contains(seg, "Filters:") {
		t.Fatalf("zero-config toolbar should not show Filters chip when inactive: %q", seg)
	}

	// Binary 'p' toggle works identically with no custom panes config.
	p.handle(ev{t: evRune, r: 'p'})
	if !p.hideNonAgentPanes || !strings.Contains(view.StripANSI(p.flashText), "Non-agent panes hidden") {
		t.Fatalf("binary p toggle off failed: hide=%v flash=%q", p.hideNonAgentPanes, view.StripANSI(p.flashText))
	}
	if got := testMatchIDs(p); !slices.Equal(got, []string{"need", "work"}) {
		t.Fatalf("after binary p off = %v, want [need work]", got)
	}
	p.handle(ev{t: evRune, r: 'p'})
	if p.hideNonAgentPanes || !strings.Contains(view.StripANSI(p.flashText), "Non-agent panes shown") {
		t.Fatalf("binary p toggle on failed: hide=%v flash=%q", p.hideNonAgentPanes, view.StripANSI(p.flashText))
	}

	// Clicking "Needs you" navbar control switches cleanly via preset state ID.
	p.cycleNavControl("needs_you")
	if p.stateLabel() != "Needs you" || p.scope != scopeNeedsYou {
		t.Fatalf("needs_you control state=%q scope=%v", p.stateLabel(), p.scope)
	}
	if got := testMatchIDs(p); !slices.Equal(got, []string{"need"}) {
		t.Fatalf("needs_you matches = %v, want [need]", got)
	}
}

func TestPresetStateOverridesDisableIncludePanesAndClockRefresh(t *testing.T) {
	baseNow := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	curNow := baseNow
	disabled := false
	includePanesFalse := false
	includePanesTrue := true

	cfg := config.Default()
	cfg.DefaultLocation = "all"
	cfg.Picker = config.PickerConfig{
		States: []config.PickerStatePreset{
			{ID: pickerview.StateIdle, Enabled: &disabled},
			{ID: pickerview.StateTopLevel, Label: "Main"},
			{ID: "recent_no_panes", Label: "Recent Agents", Where: "updated_timestamp >= AGO('10m')", IncludePanes: &includePanesFalse},
			{ID: "recent_with_panes", Label: "Recent + Panes", Where: "updated_timestamp >= AGO('10m')", IncludePanes: &includePanesTrue},
		},
	}

	rows := []session.Session{
		{Details: session.Details{ID: "fresh", Harness: "claude", Last: baseNow.Add(-5 * time.Minute)}},
		{Details: session.Details{ID: "stale", Harness: "claude", Last: baseNow.Add(-30 * time.Minute)}},
		{Details: session.Details{ID: "proc-sh", Last: baseNow.Add(-2 * time.Minute)}, Process: "zsh", NonAgent: true},
	}
	meta := map[string]view.RowMeta{
		"fresh":   {Runtime: state.Runtime{State: state.Live}},
		"stale":   {Runtime: state.Runtime{State: state.Live}},
		"proc-sh": {Runtime: state.Runtime{State: state.Live}, NonAgent: true},
	}

	p := newPresetTestPicker(t, cfg, rows, meta)
	p.presets.nowFn = func() time.Time { return curNow }
	p.invalidatePresetSnapshot()
	p.recompute()

	// Overridden builtin label applies, disabled "idle" is absent from choices.
	if p.stateLabel() != "Main" {
		t.Fatalf("overridden builtin stateLabel = %q, want Main", p.stateLabel())
	}
	for _, ch := range p.presetStateChoices() {
		if ch.id == pickerview.StateIdle {
			t.Fatal("disabled builtin state 'idle' remained in presetStateChoices")
		}
	}

	// Custom state with include_panes=false hides non-agent panes even though Panes=on.
	p.setSessionStatePreset("recent_no_panes")
	p.recompute()
	if got := testMatchIDs(p); !slices.Equal(got, []string{"fresh"}) {
		t.Fatalf("recent_no_panes matches = %v, want [fresh]", got)
	}

	// Custom state with include_panes=true includes non-agent panes.
	p.setSessionStatePreset("recent_with_panes")
	p.recompute()
	if got := testMatchIDs(p); !slices.Equal(got, []string{"fresh", "proc-sh"}) {
		t.Fatalf("recent_with_panes matches = %v, want [fresh proc-sh]", got)
	}

	// Advancing clock past 10m and ticking preset clock drops "fresh" in-memory.
	curNow = baseNow.Add(6 * time.Minute)
	p.tickPresetClock(curNow)
	if got := testMatchIDs(p); !slices.Equal(got, []string{"proc-sh"}) {
		t.Fatalf("after clock advance past AGO('10m'), matches = %v, want [proc-sh]", got)
	}
}

func TestPresetMultiFieldSessionGroupSurfacesNeedsYouAndPaneCompatibility(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	dirA := filepath.Join(t.TempDir(), "repo")

	cfg := config.Default()
	cfg.DefaultLocation = "all"
	cfg.Picker = config.PickerConfig{
		DefaultGroup: "host_harness",
		Groups: []config.PickerGroupPreset{
			{ID: "host_harness", Label: "Host + Harness", By: config.StringList{"COALESCE(host, 'local')", "harness"}},
			{ID: "mux_dir", Label: "Mux + Dir", By: config.StringList{"mux", "dir"}},
		},
	}

	rows := []session.Session{
		{Details: session.Details{ID: "need", Harness: "claude", Dir: dirA, Last: now}},
		{Details: session.Details{ID: "calm", Harness: "claude", Dir: dirA, Last: now.Add(-time.Minute)}},
		{Details: session.Details{ID: "proc-nvim", Dir: dirA, Last: now.Add(-2 * time.Minute)}, Process: "nvim", NonAgent: true},
	}
	meta := map[string]view.RowMeta{
		"need":      {Runtime: state.Runtime{State: state.Live, Waiting: "input"}, Mux: "tmux"},
		"calm":      {Runtime: state.Runtime{State: state.Live}, Mux: "tmux"},
		"proc-nvim": {Runtime: state.Runtime{State: state.Live}, NonAgent: true, Mux: "tmux"},
	}

	p := newPresetTestPicker(t, cfg, rows, meta)

	// Incompatible group ("harness" not on panes): panes bucket cleanly as "Non-agent panes".
	if !slices.ContainsFunc(p.groupRows, func(g groupRow) bool { return g.label == "local / claude" }) {
		t.Fatalf("missing expected group local / claude in %+v", p.groupRows)
	}
	if !slices.ContainsFunc(p.groupRows, func(g groupRow) bool { return g.label == "Non-agent panes" && g.panes == 1 }) {
		t.Fatalf("expected Non-agent panes fallback bucket for incompatible group: %+v", p.groupRows)
	}

	// Collapsing all groups still surfaces the Needs you session.
	p.setCollapsedAll(true)
	if got := testMatchIDs(p); !slices.Equal(got, []string{"need"}) {
		t.Fatalf("collapsed custom group must still surface Needs you: got %v, want [need]", got)
	}

	// Switch to pane-compatible multi-field group ("mux_dir"): pane shares the "tmux / <dir>" group.
	p.groupBy = "mux_dir"
	p.collapsed = map[string]bool{}
	p.recompute()
	if len(p.groupRows) != 1 || p.groupRows[0].label != "tmux / "+dirA || len(p.groupRows[0].members) != 3 {
		t.Fatalf("compatible multi-field group mux_dir = %+v, want single group with all 3 rows", p.groupRows)
	}
}

func TestPresetLocationTreeModesClosedShellOnlySectionSelectionAndFold(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	cfg := config.Default()
	cfg.DefaultLocation = "all"
	cfg.Picker = config.PickerConfig{
		Filters: []config.PickerFilterPreset{
			{ID: "no_shell", Label: "Not Shell-Only", Target: config.PickerTargetLocations, Where: "NOT COALESCE(shell_only, false)"},
			{ID: "api_only", Label: "API Only", Target: config.PickerTargetLocations, Where: "window = 'api'"},
		},
		Groups: []config.PickerGroupPreset{
			{ID: "host_mux", Label: "Host + Mux", Target: config.PickerTargetLocations, By: config.StringList{"COALESCE(host, 'local')", "mux"}},
		},
	}

	locAPI := mux.Location{Instance: "tmux::srv", SessionID: "$1", Session: "work", WindowID: "@1", Window: "api"}
	locDocs := mux.Location{Instance: "tmux::srv", SessionID: "$1", Session: "work", WindowID: "@2", Window: "docs"}
	locShell := mux.Location{Instance: "tmux::srv", SessionID: "$2", Session: "scratch", WindowID: "@3", Window: "sh"}
	locClosed := mux.Location{Instance: "tmux::srv", SessionID: "$3", Session: "old", WindowID: "@4", Window: "legacy"}
	locRemote := mux.Location{Instance: "tmux::rem", SessionID: "$9", Session: "prod", WindowID: "@9", Window: "api"}

	inv := &mux.Inventory{
		Scope: "composite:local",
		Windows: map[string]mux.LocationRecord{
			locAPI.Key():   {Location: locAPI, Agents: []string{"s-api"}, Latest: []string{"s-api"}, LastSeen: now},
			locDocs.Key():  {Location: locDocs, Agents: []string{"s-docs"}, Latest: []string{"s-docs"}, LastSeen: now},
			locShell.Key(): {Location: locShell, LastSeen: now},
		},
		LiveSessions: map[string]mux.Pane{
			"s-api":  {ID: "%1", Location: locAPI, SessionID: "s-api"},
			"s-docs": {ID: "%2", Location: locDocs, SessionID: "s-docs"},
		},
		Panes: []mux.Pane{
			{ID: "%1", Location: locAPI, SessionID: "s-api", Cmd: "claude"},
			{ID: "%2", Location: locDocs, SessionID: "s-docs", Cmd: "codex"},
			{ID: "%3", Location: locShell, Cmd: "zsh"},
		},
	}

	p := &picker{
		View: View{
			Config:    cfg,
			Inventory: inv,
			Sessions: []session.Session{
				{Details: session.Details{ID: "s-api", Last: now}},
				{Details: session.Details{ID: "s-docs", Last: now}},
				{Details: session.Details{ID: "s-old", Last: now.Add(-time.Hour)}},
				{Details: session.Details{ID: "r-api", Last: now}, Host: "box01"},
			},
			Meta: map[string]view.RowMeta{
				"s-api":       {Runtime: state.Runtime{State: state.Live}, LocationKey: locAPI.Key(), Mux: "tmux"},
				"s-docs":      {Runtime: state.Runtime{State: state.Live}, LocationKey: locDocs.Key(), Mux: "tmux"},
				"s-old":       {Runtime: state.Runtime{State: state.Idle}, LocationKey: locClosed.Key(), Mux: "tmux"},
				"box01/r-api": {Runtime: state.Runtime{State: state.Live}, LocationKey: locRemote.Key(), Mux: "tmux"},
			},
			RemoteLocations: []RemoteLocation{
				{LocationRecord: mux.LocationRecord{Location: locRemote, Agents: []string{"box01/r-api"}, LastSeen: now}, Host: "box01"},
			},
			Hosts: []view.HostStatus{
				{Name: "local", State: view.HostOnline, Sessions: 3},
				{Name: "box01", State: view.HostOnline, Sessions: 1},
			},
		},
		scope:     scopeMain,
		archive:   retention.ActiveOnly,
		collapsed: map[string]bool{},
		marks:     map[string]bool{},
		visual:    -1,
		km:        keys.Build(cfg.Keys),
		sc:        newPresetTestScreen(t, 140, 32),
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p.applyInitialLoad(p.View, false)
	// Inject closed location into remembered records alongside live windows.
	p.locations.records[locClosed.Key()] = mux.LocationRecord{Location: locClosed, Agents: []string{"s-old"}, Latest: []string{"s-old"}, LastSeen: now.Add(-time.Hour)}
	p.locations.rebuild()
	p.recompute()

	// Location group dims include none, host, and custom host_mux; verify switching & folding.
	dims := p.presetLocationGroupDims()
	if !slices.Equal(dims, []string{"", "host", "host_mux"}) {
		t.Fatalf("presetLocationGroupDims = %v, want [\"\" host host_mux]", dims)
	}
	p.locations.groupBy = "host_mux"
	p.locations.rebuild()
	p.recompute()

	// Fold custom section header "local / tmux" and verify children disappear until expanded.
	localSecIdx := slices.IndexFunc(p.locations.visible, func(r locationRow) bool { return r.sectionHeader == "local / tmux" })
	if localSecIdx < 0 {
		t.Fatalf("missing custom section local / tmux in %+v", p.locations.visible)
	}
	p.chooseLocation(p.locations.visible[localSecIdx])
	p.toggleLocationFold()
	if slices.ContainsFunc(p.locations.visible, func(r locationRow) bool { return r.host == "" && r.WindowID == "@1" }) {
		t.Fatal("folding custom Location group did not hide child @1")
	}
	p.toggleLocationFold()
	if !slices.ContainsFunc(p.locations.visible, func(r locationRow) bool { return r.host == "" && r.WindowID == "@1" }) {
		t.Fatal("unfolding custom Location group did not restore child @1")
	}

	// Toggle Location filter "no_shell": shell-only window @3 AND its parent $2 must BOTH be hidden.
	p.togglePresetMenuItem(presetMenuItem{kind: pmLocationFilter, id: "no_shell"})
	if slices.ContainsFunc(p.locations.visible, func(r locationRow) bool { return r.SessionID == "$2" }) {
		t.Fatalf("shell-only parent $2 leaked through NOT COALESCE(shell_only, false): %+v", p.locations.visible)
	}

	// Closed location $3/@4 is visible when hideClosed=false and hidden when 'o' (hideClosed=true) or Location State="live".
	if !slices.ContainsFunc(p.locations.visible, func(r locationRow) bool { return r.WindowID == "@4" }) {
		t.Fatal("expected closed location @4 when hideClosed=false")
	}
	p.togglePresetMenuItem(presetMenuItem{kind: pmLocationState, id: pickerview.LocStateLive})
	if slices.ContainsFunc(p.locations.visible, func(r locationRow) bool { return r.WindowID == "@4" }) {
		t.Fatal("Location State 'live' should hide closed location @4")
	}
	p.togglePresetMenuItem(presetMenuItem{kind: pmLocationState, id: pickerview.LocStateAll})
	p.toggleClosed()
	if slices.ContainsFunc(p.locations.visible, func(r locationRow) bool { return r.WindowID == "@4" }) {
		t.Fatal("'o' hideClosed should hide closed location @4")
	}

	// Activate "api_only" filter and select custom section header "local / tmux":
	// only s-api (from matching @1) must show, NOT excluded sibling s-docs (from @2).
	p.clearPresetFilters()
	p.togglePresetMenuItem(presetMenuItem{kind: pmLocationFilter, id: "api_only"})
	localSecIdx = slices.IndexFunc(p.locations.visible, func(r locationRow) bool { return r.sectionHeader == "local / tmux" })
	if localSecIdx < 0 {
		t.Fatalf("missing local / tmux header after api_only filter: %+v", p.locations.visible)
	}
	p.chooseLocation(p.locations.visible[localSecIdx])
	if got := testMatchIDs(p); !slices.Equal(got, []string{"s-api"}) {
		t.Fatalf("selecting filtered custom section local / tmux leaked excluded sibling: got %v, want [s-api]", got)
	}

	// Selecting remote custom section "box01 / tmux" scopes strictly to box01/r-api.
	remoteSecIdx := slices.IndexFunc(p.locations.visible, func(r locationRow) bool { return r.sectionHeader == "box01 / tmux" })
	if remoteSecIdx < 0 {
		t.Fatalf("missing box01 / tmux header: %+v", p.locations.visible)
	}
	p.chooseLocation(p.locations.visible[remoteSecIdx])
	if got := testMatchIDs(p); !slices.Equal(got, []string{"r-api"}) {
		t.Fatalf("selecting custom section box01 / tmux got %v, want [r-api]", got)
	}

	// Focusing Locations puts Location State/Filters first in the unified 'f' menu.
	p.locations.focused = true
	items := p.buildPresetMenuItems(p.ensurePresets())
	if len(items) == 0 || items[0].kind != pmSection || items[0].label != "Location State" {
		t.Fatalf("Locations-focused menu first section = %+v, want Location State", items)
	}
}

func TestPresetClientsProjectsNoLocationAndManyToManyMembership(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	cfg := config.Default()
	cfg.DefaultLocation = "all"
	cfg.Picker = config.PickerConfig{
		Filters: []config.PickerFilterPreset{
			{ID: "claude_only", Label: "Claude Only", Where: "harness = 'claude'"},
		},
	}

	loc1 := mux.Location{Instance: "tmux::srv", SessionID: "$1", Session: "desk", WindowID: "@1", Window: "w1"}
	loc2 := mux.Location{Instance: "tmux::srv", SessionID: "$2", Session: "pair", WindowID: "@2", Window: "w2"}

	sShared := session.Session{Details: session.Details{ID: "shared", Harness: "claude", Labels: []string{"project=lab:core"}, Last: now}}
	sOther := session.Session{Details: session.Details{ID: "other", Harness: "codex", Labels: []string{"project=lab:core"}, Last: now.Add(-time.Minute)}}
	sHeadless := session.Session{Details: session.Details{ID: "headless", Harness: "claude", Last: now.Add(-2 * time.Minute)}, Managed: true}

	writeClientHistory(t, sShared, broker.ClientOrigin{Kind: "cli", ID: "cli-1"})
	writeClientHistory(t, sOther, broker.ClientOrigin{Kind: "cli", ID: "cli-1"})

	inv := &mux.Inventory{
		Scope: "tmux:srv",
		Windows: map[string]mux.LocationRecord{
			loc1.Key(): {Location: loc1, Agents: []string{"shared"}, Latest: []string{"shared"}, LastSeen: now},
			loc2.Key(): {Location: loc2, Agents: []string{"shared", "other"}, Latest: []string{"shared", "other"}, LastSeen: now},
		},
		LiveSessions: map[string]mux.Pane{
			"shared": {ID: "%1", Location: loc1, SessionID: "shared"},
			"other":  {ID: "%2", Location: loc2, SessionID: "other"},
		},
		Panes: []mux.Pane{
			{ID: "%1", Location: loc1, SessionID: "shared", SessionVerified: true},
			{ID: "%3", Location: loc2, SessionID: "shared", SessionVerified: true},
			{ID: "%2", Location: loc2, SessionID: "other", SessionVerified: true},
		},
	}
	targets := &service.CatalogTargets{
		Native: map[string]mux.Pane{
			"shared": {ID: "%1", Location: loc1, SessionID: "shared"},
			"other":  {ID: "%2", Location: loc2, SessionID: "other"},
		},
		Keys: map[string][]string{
			"shared": {loc1.Key(), loc2.Key()},
			"other":  {loc2.Key()},
		},
		Preferred: map[string]string{
			"shared": loc1.Key(),
		},
	}

	p := &picker{
		View: View{
			Config:    cfg,
			Inventory: inv,
			Targets:   targets,
			Sessions:  []session.Session{sShared, sOther, sHeadless},
			Meta: map[string]view.RowMeta{
				"shared":   {Runtime: state.Runtime{State: state.Live}, LocationKey: loc1.Key(), Locator: loc1.DisplayPath(), Mux: "tmux"},
				"other":    {Runtime: state.Runtime{State: state.Live}, LocationKey: loc2.Key(), Locator: loc2.DisplayPath(), Mux: "tmux"},
				"headless": {Runtime: state.Runtime{State: state.Live, ManagedRunID: "run-99"}},
			},
		},
		scope:     scopeMain,
		archive:   retention.ActiveOnly,
		collapsed: map[string]bool{},
		marks:     map[string]bool{},
		visual:    -1,
		km:        keys.Build(cfg.Keys),
		sc:        newPresetTestScreen(t, 140, 32),
	}
	p.applyInitialLoad(p.View, false)

	// Many:many session_locations: "shared" is visible under BOTH loc1 and loc2 in LiveSnapshot and picker.
	snap, err := p.liveSnapshot()
	if err != nil {
		t.Fatalf("liveSnapshot: %v", err)
	}
	if locs := snap.SessionLocations("shared"); len(locs) != 2 {
		t.Fatalf("many:many SessionLocations(shared) = %+v, want 2 concrete locations", locs)
	}
	p.chooseLocation(locationRow{Location: loc1})
	if got := testMatchIDs(p); !slices.Equal(got, []string{"shared"}) {
		t.Fatalf("loc1 sessions = %v, want [shared]", got)
	}
	p.chooseLocation(locationRow{Location: loc2})
	if got := testMatchIDs(p); !slices.Equal(got, []string{"shared", "other"}) {
		t.Fatalf("loc2 sessions = %v, want [shared other]", got)
	}

	// Logical Projects row composes cleanly with Session filter "claude_only".
	projIdx := slices.IndexFunc(p.locations.visible, func(r locationRow) bool { return r.groupDim == "Projects" && r.filterLabel == "lab:core" })
	if projIdx < 0 {
		t.Fatalf("missing logical Projects row lab:core in %+v", p.locations.visible)
	}
	p.chooseLocation(p.locations.visible[projIdx])
	if got := testMatchIDs(p); !slices.Equal(got, []string{"shared", "other"}) {
		t.Fatalf("Projects row before filter = %v, want [shared other]", got)
	}
	p.togglePresetMenuItem(presetMenuItem{kind: pmSessionFilter, id: "claude_only"})
	if got := testMatchIDs(p); !slices.Equal(got, []string{"shared"}) {
		t.Fatalf("Projects row + claude_only filter = %v, want [shared]", got)
	}

	// Logical Clients row composes cleanly with Session filter "claude_only".
	clientIdx := slices.IndexFunc(p.locations.visible, func(r locationRow) bool { return r.groupDim == "Clients" && r.filterKey != "" })
	if clientIdx < 0 {
		t.Fatalf("missing logical Clients row in %+v", p.locations.visible)
	}
	p.chooseLocation(p.locations.visible[clientIdx])
	if got := testMatchIDs(p); !slices.Equal(got, []string{"shared"}) {
		t.Fatalf("Clients row + claude_only filter = %v, want [shared]", got)
	}

	// No Location row shows headless managed session while honoring Session filter.
	unlocIdx := slices.IndexFunc(p.locations.visible, func(r locationRow) bool { return r.unlocated })
	if unlocIdx < 0 {
		t.Fatalf("missing No Location row in %+v", p.locations.visible)
	}
	p.chooseLocation(p.locations.visible[unlocIdx])
	if got := testMatchIDs(p); !slices.Equal(got, []string{"headless"}) {
		t.Fatalf("No Location + claude_only filter = %v, want [headless]", got)
	}
}

func TestPresetPreSaveIdentityAndPanesCycleRemoteScope(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	cfg := config.Default()
	cfg.DefaultLocation = "all"
	cfg.Picker = config.PickerConfig{
		Filters: []config.PickerFilterPreset{
			{ID: "by_verified_id", Label: "Verified ID", Where: "id = 'uuid-live-9001'"},
		},
		Panes: []config.PickerPanesPreset{
			{ID: "editors", Label: "Editors", Where: "process = 'nvim'"},
		},
	}

	rows := []session.Session{
		{Details: session.Details{ID: "pane-1", Harness: "pi", Last: now}, LivePane: "%1"},
		{Details: session.Details{ID: "remote-1", Harness: "claude", Last: now.Add(-time.Minute)}, Host: "box01"},
		{Details: session.Details{ID: "proc-nvim", Last: now.Add(-2 * time.Minute)}, Process: "nvim", NonAgent: true},
		{Details: session.Details{ID: "proc-sh", Last: now.Add(-3 * time.Minute)}, Process: "zsh", NonAgent: true},
	}
	meta := map[string]view.RowMeta{
		"pane-1":         {Runtime: state.Runtime{State: state.Live}},
		"box01/remote-1": {Runtime: state.Runtime{State: state.Live}},
		"proc-nvim":      {Runtime: state.Runtime{State: state.Live}, NonAgent: true},
		"proc-sh":        {Runtime: state.Runtime{State: state.Live}, NonAgent: true},
	}

	p := &picker{
		View: View{
			Config:   cfg,
			Sessions: rows,
			Meta:     meta,
			Targets: &service.CatalogTargets{
				PreSave: map[string]string{"pane-1": "uuid-live-9001"},
			},
			Hosts: []view.HostStatus{
				{Name: "local", State: view.HostOnline, Sessions: 1},
				{Name: "box01", State: view.HostOnline, Sessions: 1},
			},
		},
		scope:     scopeMain,
		archive:   retention.ActiveOnly,
		collapsed: map[string]bool{},
		marks:     map[string]bool{},
		visual:    -1,
		km:        keys.Build(cfg.Keys),
		sc:        newPresetTestScreen(t, 220, 32),
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p.applyInitialLoad(p.View, false)

	// PreSave native Pi/OMP identity correlates pane-1 <-> uuid-live-9001 without creating fake Sessions.
	p.togglePresetMenuItem(presetMenuItem{kind: pmSessionFilter, id: "by_verified_id"})
	if got := testMatchIDs(p); !slices.Equal(got, []string{"pane-1", "proc-nvim", "proc-sh"}) {
		t.Fatalf("PreSave identity filter = %v, want [pane-1 proc-nvim proc-sh]", got)
	}
	p.clearPresetFilters()

	// With custom [[picker.panes]], 'p' opens Panes preset cycle menu instead of binary toggle.
	if hint := view.StripANSI(p.hintLine()); !strings.Contains(hint, "p panes") || !strings.Contains(hint, "f filters") {
		t.Fatalf("hint with custom panes config should include 'p panes' and 'f filters': %q", hint)
	}
	chooseViewForTest(t, p, keys.TogglePanes, "Editors")
	if p.panesPresetLabel() != "Editors" {
		t.Fatalf("after p cycle to Editors, label = %q", p.panesPresetLabel())
	}
	if got := testMatchIDs(p); !slices.Equal(got, []string{"pane-1", "remote-1", "proc-nvim"}) {
		t.Fatalf("Editors panes selection = %v, want [pane-1 remote-1 proc-nvim]", got)
	}

	// Remote host scope excludes local non-agent panes cleanly.
	p.hostFilter = "box01"
	p.locations.hostFilter = "box01"
	p.recompute()
	if got := testMatchIDs(p); !slices.Equal(got, []string{"remote-1"}) {
		t.Fatalf("remote hostFilter leaked local non-agent panes: %v", got)
	}
}

func TestPresetNoDuplicateSnapshotsOnRedrawAndControlToggles(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	cfg := config.Default()
	cfg.DefaultLocation = "all"
	cfg.Picker = config.PickerConfig{
		Filters: []config.PickerFilterPreset{
			{ID: "claude_only", Label: "Claude Only", Where: "harness = 'claude'"},
			{ID: "live_loc", Label: "Live Loc", Target: config.PickerTargetLocations, Where: "live = true"},
		},
		Groups: []config.PickerGroupPreset{
			{ID: "host_harness", Label: "Host + Harness", By: config.StringList{"COALESCE(host, 'local')", "harness"}},
			{ID: "host_mux", Label: "Host + Mux", Target: config.PickerTargetLocations, By: config.StringList{"COALESCE(host, 'local')", "mux"}},
		},
		Panes: []config.PickerPanesPreset{
			{ID: "editors", Label: "Editors", Where: "process = 'nvim'"},
		},
	}

	loc := mux.Location{Instance: "tmux::srv", SessionID: "$1", Session: "dev", WindowID: "@1", Window: "code"}
	inv := &mux.Inventory{
		Scope: "tmux:srv",
		Windows: map[string]mux.LocationRecord{
			loc.Key(): {Location: loc, Agents: []string{"s1"}, Latest: []string{"s1"}, LastSeen: now},
		},
		LiveSessions: map[string]mux.Pane{
			"s1": {ID: "%1", Location: loc, SessionID: "s1"},
		},
	}

	p := &picker{
		View: View{
			Config:    cfg,
			Inventory: inv,
			Sessions: []session.Session{
				{Details: session.Details{ID: "s1", Harness: "claude", Last: now}},
				{Details: session.Details{ID: "s2", Harness: "codex", Last: now.Add(-time.Minute)}, Host: "box01"},
				{Details: session.Details{ID: "proc-nvim", Last: now.Add(-2 * time.Minute)}, Process: "nvim", NonAgent: true},
			},
			Meta: map[string]view.RowMeta{
				"s1":        {Runtime: state.Runtime{State: state.Live}, LocationKey: loc.Key(), Mux: "tmux"},
				"box01/s2":  {Runtime: state.Runtime{State: state.Live}},
				"proc-nvim": {Runtime: state.Runtime{State: state.Live}, NonAgent: true, LocationKey: loc.Key(), Mux: "tmux"},
			},
		},
		scope:     scopeMain,
		archive:   retention.ActiveOnly,
		collapsed: map[string]bool{},
		marks:     map[string]bool{},
		visual:    -1,
		km:        keys.Build(cfg.Keys),
		sc:        newPresetTestScreen(t, 140, 32),
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p.applyInitialLoad(p.View, false)

	initialBuilds := p.presets.snapBuilds
	if initialBuilds != 1 {
		t.Fatalf("expected exactly 1 snapshot build after initial load, got %d", initialBuilds)
	}

	// Repeated redraws, cursor movement, State, Filter, Group, Panes, and Location
	// preset toggles must reuse the exact same immutable LiveSnapshot (0 new builds).
	for range 10 {
		_ = p.frameLines()
	}
	p.move(1)
	p.move(-1)
	p.setSessionStatePreset(pickerview.StateLiveTopLevel)
	p.recompute()
	p.togglePresetMenuItem(presetMenuItem{kind: pmSessionFilter, id: "claude_only"})
	p.groupBy = "host_harness"
	p.recompute()
	p.setCollapsedAll(true)
	p.setCollapsedAll(false)
	p.togglePresetMenuItem(presetMenuItem{kind: pmPanesPreset, id: "editors"})
	p.togglePresetMenuItem(presetMenuItem{kind: pmLocationFilter, id: "live_loc"})
	p.locations.groupBy = "host_mux"
	p.locations.rebuild()
	p.recompute()
	for range 5 {
		_ = p.frameLines()
	}
	if p.presets.snapBuilds != initialBuilds {
		t.Fatalf("redraws and preset toggles rebuilt snapshot: got %d builds, want %d", p.presets.snapBuilds, initialBuilds)
	}

	// Toolbar click hit-testing finds "filters" chip when active.
	g := p.geometry()
	plain := view.StripANSI(p.sessionsToolbarSegment())
	filtersIdx := strings.Index(plain, "Filters:")
	if filtersIdx < 0 {
		t.Fatalf("expected Filters chip in toolbar: %q", plain)
	}
	if ctrl := p.toolbarControlAt(g.toolbar.x+2+filtersIdx+1, g); ctrl != "filters" {
		t.Fatalf("toolbarControlAt on Filters chip = %q, want filters", ctrl)
	}

	// Changing hostFilter rebuilds snapshot exactly once for the new scope.
	p.hostFilter = "box01"
	p.locations.hostFilter = "box01"
	p.locations.rebuild()
	p.recompute()
	if p.presets.snapBuilds != initialBuilds+1 {
		t.Fatalf("hostFilter scope change snapBuilds = %d, want %d", p.presets.snapBuilds, initialBuilds+1)
	}

	// Ctrl-R (resetView) clears active preset filters/location state/custom panes while keeping Session groupBy.
	p.handle(ev{t: evCtrl, r: 'r'})
	if p.activeFiltersCount() != 0 {
		t.Fatalf("resetView left activeFiltersCount = %d", p.activeFiltersCount())
	}
	if p.locations.groupBy != "" {
		t.Fatalf("resetView left locations.groupBy = %q", p.locations.groupBy)
	}
	if p.groupBy != "host_harness" {
		t.Fatalf("resetView should keep Session groupBy, got %q", p.groupBy)
	}
	if p.panesPresetLabel() != "on" {
		t.Fatalf("resetView should clear non-binary panes filter to on, got %q", p.panesPresetLabel())
	}
}

func TestPresetInvalidConfigFailsExplicitWithoutBroadening(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	cfg := config.Default()
	cfg.DefaultLocation = "all"
	cfg.Picker = config.PickerConfig{
		States: []config.PickerStatePreset{
			{ID: "bad_field", Label: "Bad", Where: "no_such_column = true"},
		},
	}
	rows := []session.Session{
		{Details: session.Details{ID: "s1", Harness: "claude", Last: now}},
	}
	p := newPresetTestPicker(t, cfg, rows, nil)
	if p.presets.reg != nil || p.presets.regErr == "" {
		t.Fatalf("expected explicit compile error for invalid predicate, got reg=%v err=%q", p.presets.reg, p.presets.regErr)
	}
	if !strings.Contains(p.notice, "Picker presets:") {
		t.Fatalf("expected explicit notice for invalid preset config, got %q", p.notice)
	}
	if got := testMatchIDs(p); len(got) != 0 {
		t.Fatalf("invalid preset config must fail closed rather than broadening: got %v", got)
	}
}

func TestPresetDoesNotInventVerifiedAttachments(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	cfg := config.Default()
	cfg.DefaultLocation = "all"

	locVerified := mux.Location{Instance: "tmux::srv", SessionID: "$1", Session: "work", WindowID: "@1", Window: "ver"}
	locUnverified := mux.Location{Instance: "tmux::srv", SessionID: "$1", Session: "work", WindowID: "@2", Window: "hint"}
	locPeer := mux.Location{Instance: "east::tmux::rem", SessionID: "$2", Session: "prod", WindowID: "@9", Window: "api"}

	inv := &mux.Inventory{
		Scope: "tmux:srv",
		Windows: map[string]mux.LocationRecord{
			locVerified.Key():   {Location: locVerified, Agents: []string{"s-ver"}, Latest: []string{"s-ver"}, LastSeen: now},
			locUnverified.Key(): {Location: locUnverified, Agents: []string{"s-hint"}, Latest: []string{"s-hint"}, LastSeen: now},
		},
		LiveSessions: map[string]mux.Pane{
			"s-ver":  {ID: "%1", Location: locVerified, SessionID: "s-ver", SessionVerified: true},
			"s-hint": {ID: "%2", Location: locUnverified, SessionID: "s-hint", SessionVerified: false},
		},
	}

	p := &picker{
		View: View{
			Config:    cfg,
			Inventory: inv,
			Targets: &service.CatalogTargets{
				Native: map[string]mux.Pane{
					"s-ver":  {ID: "%1", Location: locVerified, SessionID: "s-ver", SessionVerified: true},
					"s-hint": {ID: "%2", Location: locUnverified, SessionID: "s-hint", SessionVerified: false},
				},
				// Verified attachment evidence ONLY contains s-ver, never unverified s-hint or peer display hint.
				Keys: map[string][]string{
					"s-ver": {locVerified.Key()},
				},
			},
			Sessions: []session.Session{
				{Details: session.Details{ID: "s-ver", Last: now}},
				{Details: session.Details{ID: "s-hint", Last: now}},
				{Details: session.Details{ID: "peer-hint", Last: now}, Host: "east"},
			},
			Meta: map[string]view.RowMeta{
				"s-ver":          {Runtime: state.Runtime{State: state.Live}, LocationKey: locVerified.Key(), Mux: "tmux"},
				"s-hint":         {Runtime: state.Runtime{State: state.Live}, LocationKey: locUnverified.Key(), Mux: "tmux"},
				"east/peer-hint": {Runtime: state.Runtime{State: state.Live}, LocationKey: locPeer.Key(), Mux: "tmux"},
			},
			RemoteLocations: []RemoteLocation{
				{LocationRecord: mux.LocationRecord{Location: locPeer, Agents: []string{"east/peer-hint"}, LastSeen: now}, Host: "east", Mux: "tmux"},
			},
		},
		scope:     scopeMain,
		archive:   retention.ActiveOnly,
		collapsed: map[string]bool{},
		marks:     map[string]bool{},
		visual:    -1,
		km:        keys.Build(cfg.Keys),
		sc:        newPresetTestScreen(t, 140, 32),
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p.applyInitialLoad(p.View, false)

	snap, err := p.liveSnapshot()
	if err != nil {
		t.Fatalf("liveSnapshot: %v", err)
	}
	if locs := snap.SessionLocations("s-ver"); len(locs) != 1 || locs[0].RawKey != locVerified.Key() {
		t.Fatalf("verified session locations = %+v, want [%s]", locs, locVerified.Key())
	}
	if locs := snap.SessionLocations("s-hint"); len(locs) != 0 {
		t.Fatalf("unverified native pane invented verified session_locations: %+v", locs)
	}
	if locs := snap.SessionLocations("east/peer-hint"); len(locs) != 0 {
		t.Fatalf("remote display hint invented verified session_locations: %+v", locs)
	}

	// Sidebar display associations remain browsable independently of verified session_locations.
	p.chooseLocation(locationRow{Location: locUnverified})
	if got := testMatchIDs(p); !slices.Equal(got, []string{"s-hint"}) {
		t.Fatalf("sidebar display browsing for unverified pane = %v, want [s-hint]", got)
	}
	p.chooseLocation(locationRow{Location: locPeer, host: "east"})
	if got := testMatchIDs(p); !slices.Equal(got, []string{"peer-hint"}) {
		t.Fatalf("sidebar display browsing for peer hint = %v, want [peer-hint]", got)
	}
}

func TestPresetDuplicateIdentitiesRejectedByUniqueMembership(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	cfg := config.Default()
	cfg.DefaultLocation = "all"
	cfg.Picker = config.PickerConfig{
		Filters: []config.PickerFilterPreset{
			{ID: "claude_only", Label: "Claude Only", Where: "harness = 'claude'"},
		},
	}

	rows := []session.Session{
		{Details: session.Details{ID: "dup", Harness: "claude", Last: now}, Host: "box01"},
		{Details: session.Details{ID: "dup", Harness: "codex", Last: now.Add(-time.Minute)}, Host: "box01"},
		{Details: session.Details{ID: "ok", Harness: "claude", Last: now.Add(-2 * time.Minute)}, Host: "box01"},
		{Details: session.Details{ID: "pane-a", Harness: "claude", Last: now.Add(-3 * time.Minute)}, LivePane: "%1"},
		{Details: session.Details{ID: "pane-b", Harness: "codex", Last: now.Add(-4 * time.Minute)}, LivePane: "%2"},
		{Details: session.Details{ID: "local-ok", Harness: "claude", Last: now.Add(-5 * time.Minute)}},
	}
	meta := map[string]view.RowMeta{
		"box01/dup": {Runtime: state.Runtime{State: state.Live}},
		"box01/ok":  {Runtime: state.Runtime{State: state.Live}},
		"pane-a":    {Runtime: state.Runtime{State: state.Live}},
		"pane-b":    {Runtime: state.Runtime{State: state.Live}},
		"local-ok":  {Runtime: state.Runtime{State: state.Live}},
	}

	p := &picker{
		View: View{
			Config:   cfg,
			Sessions: rows,
			Meta:     meta,
			Targets: &service.CatalogTargets{
				PreSave: map[string]string{
					"pane-a": "uuid-clash",
					"pane-b": "uuid-clash",
				},
			},
		},
		scope:     scopeMain,
		archive:   retention.ActiveOnly,
		collapsed: map[string]bool{},
		marks:     map[string]bool{},
		visual:    -1,
		km:        keys.Build(cfg.Keys),
		sc:        newPresetTestScreen(t, 140, 32),
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p.applyInitialLoad(p.View, false)

	p.togglePresetMenuItem(presetMenuItem{kind: pmSessionFilter, id: "claude_only"})
	if got := testMatchIDs(p); !slices.Equal(got, []string{"ok", "local-ok"}) {
		t.Fatalf("duplicate identities must be rejected under unique membership: got %v, want [ok local-ok]", got)
	}
}

func TestPresetLocationEnterRevealsFilteredAndCustomStateSessions(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	loc := mux.Location{Instance: "tmux::srv", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
	inv := &mux.Inventory{
		Scope: "tmux:srv",
		Windows: map[string]mux.LocationRecord{
			loc.Key(): {Location: loc, Agents: []string{"u1"}, Latest: []string{"u1"}, LastSeen: now},
		},
		LiveSessions: map[string]mux.Pane{
			"u1": {ID: "%1", Location: loc, SessionID: "u1"},
		},
	}

	build := func(disableAll bool) *picker {
		cfg := config.Default()
		cfg.DefaultLocation = "all"
		states := []config.PickerStatePreset{
			{ID: "claude_live", Label: "Claude Live", Where: "live = true AND harness = 'claude'"},
		}
		if disableAll {
			disabled := false
			states = append(states, config.PickerStatePreset{ID: pickerview.StateAll, Enabled: &disabled})
		}
		cfg.Picker = config.PickerConfig{States: states}
		p := &picker{
			View: View{
				Config:    cfg,
				Inventory: inv,
				Sessions: []session.Session{
					{Details: session.Details{ID: "u1", Harness: "codex", Last: now}},
				},
				Meta: map[string]view.RowMeta{
					"u1": {Runtime: state.Runtime{State: state.Live}, LocationKey: loc.Key(), Mux: "tmux"},
				},
			},
			scope:     scopeMain,
			archive:   retention.ActiveOnly,
			collapsed: map[string]bool{},
			marks:     map[string]bool{},
			visual:    -1,
			km:        keys.Build(cfg.Keys),
			sc:        newPresetTestScreen(t, 140, 32),
		}
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		p.applyInitialLoad(p.View, false)
		return p
	}

	// Case 1: Builtin Managed filter hides unmanaged u1; Enter on concrete Location clears filter and reveals u1.
	p := build(false)
	p.togglePresetMenuItem(presetMenuItem{kind: pmSessionFilter, id: "managed"})
	p.chooseLocation(locationRow{Location: loc})
	p.locations.focused = true
	if len(p.matches) != 0 {
		t.Fatalf("expected unmanaged session hidden by managed filter, got %v", testMatchIDs(p))
	}
	if p.handle(ev{t: evEnter}) || p.locations.focused {
		t.Fatal("Enter on Location with hidden sessions should focus Sessions, not close picker")
	}
	if got := testMatchIDs(p); !slices.Equal(got, []string{"u1"}) || len(p.presets.sessionFilterIDs) != 0 {
		t.Fatalf("Enter failed to reveal filter-hidden session: matches=%v filters=%v", got, p.presets.sessionFilterIDs)
	}

	// Case 2: Custom state claude_live hides codex u1; Enter on concrete Location widens state and reveals u1.
	p = build(false)
	p.setSessionStatePreset("claude_live")
	p.chooseLocation(locationRow{Location: loc})
	p.locations.focused = true
	if len(p.matches) != 0 {
		t.Fatalf("expected codex session hidden by claude_live state, got %v", testMatchIDs(p))
	}
	p.handle(ev{t: evEnter})
	if got := testMatchIDs(p); !slices.Equal(got, []string{"u1"}) {
		t.Fatalf("Enter failed to reveal custom-state-hidden session: matches=%v err=%q", got, p.presets.evalErr)
	}

	// Case 3: Builtin "all" disabled + custom state claude_live; Enter still reveals u1 cleanly without error.
	p = build(true)
	p.setSessionStatePreset("claude_live")
	p.chooseLocation(locationRow{Location: loc})
	p.locations.focused = true
	p.handle(ev{t: evEnter})
	if got := testMatchIDs(p); !slices.Equal(got, []string{"u1"}) || p.presets.evalErr != "" {
		t.Fatalf("Enter with disabled 'all' failed to reveal u1: matches=%v err=%q", got, p.presets.evalErr)
	}
}

func TestPresetRemoteLocationMuxDoesNotUsePeerAlias(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	cfg := config.Default()
	cfg.DefaultLocation = "all"
	cfg.Picker = config.PickerConfig{
		Filters: []config.PickerFilterPreset{
			{ID: "mux_tmux", Label: "Mux tmux", Target: config.PickerTargetLocations, Where: "mux = 'tmux'"},
			{ID: "mux_east", Label: "Mux east", Target: config.PickerTargetLocations, Where: "mux = 'east'"},
		},
	}

	eastTmux := mux.Location{Instance: "east::tmux::srv", SessionID: "$1", Session: "prod", WindowID: "@1", Window: "api"}
	westTmux := mux.Location{Instance: "west::tmux::srv", SessionID: "$2", Session: "staging", WindowID: "@2", Window: "web"}
	westRex := mux.Location{Instance: "west::rex:sock", SessionID: "sp1", Session: "desk", WindowID: "tab1", Window: "term"}

	p := &picker{
		View: View{
			Config: cfg,
			Sessions: []session.Session{
				{Details: session.Details{ID: "s1", Last: now}, Host: "east"},
				{Details: session.Details{ID: "s2", Last: now}, Host: "west"},
			},
			Meta: map[string]view.RowMeta{
				"east/s1": {Runtime: state.Runtime{State: state.Live}},
				"west/s2": {Runtime: state.Runtime{State: state.Live}},
			},
			RemoteLocations: []RemoteLocation{
				{LocationRecord: mux.LocationRecord{Location: eastTmux, Agents: []string{"east/s1"}, LastSeen: now}, Host: "east", Mux: "tmux"},
				{LocationRecord: mux.LocationRecord{Location: westTmux, Agents: []string{"west/s2"}, LastSeen: now}, Host: "west"},
				{LocationRecord: mux.LocationRecord{Location: westRex, LastSeen: now}, Host: "west", Mux: "rex"},
			},
		},
		scope:     scopeMain,
		archive:   retention.ActiveOnly,
		collapsed: map[string]bool{},
		marks:     map[string]bool{},
		visual:    -1,
		km:        keys.Build(cfg.Keys),
		sc:        newPresetTestScreen(t, 140, 32),
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p.applyInitialLoad(p.View, false)

	// Filtering mux='tmux' keeps BOTH east (explicit Mux) and west (stripped peer alias), excluding west rex.
	p.togglePresetMenuItem(presetMenuItem{kind: pmLocationFilter, id: "mux_tmux"})
	var hasEastTmux, hasWestTmux, hasWestRex bool
	for _, r := range p.locations.visible {
		switch {
		case r.host == "east" && r.WindowID == "@1":
			hasEastTmux = true
		case r.host == "west" && r.WindowID == "@2":
			hasWestTmux = true
		case r.host == "west" && r.WindowID == "tab1":
			hasWestRex = true
		}
	}
	if !hasEastTmux || !hasWestTmux || hasWestRex {
		t.Fatalf("mux='tmux' remote match mismatch: eastTmux=%v westTmux=%v westRex=%v rows=%+v",
			hasEastTmux, hasWestTmux, hasWestRex, p.locations.visible)
	}

	// Filtering mux='east' must NEVER match peer alias "east".
	p.clearPresetFilters()
	p.togglePresetMenuItem(presetMenuItem{kind: pmLocationFilter, id: "mux_east"})
	for _, r := range p.locations.visible {
		if r.SessionID != "" {
			t.Fatalf("peer alias 'east' leaked as mux name: %+v", r)
		}
	}
}

func TestPresetCustomLocationGroupPartitionsSiblingsPreservingAncestry(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	cfg := config.Default()
	cfg.DefaultLocation = "all"
	cfg.Picker = config.PickerConfig{
		DefaultLocationGroup: "by_shell",
		Groups: []config.PickerGroupPreset{
			{ID: "by_shell", Label: "Shell Only", Target: config.PickerTargetLocations, By: config.StringList{"shell_only"}},
		},
	}

	locAgent := mux.Location{Instance: "tmux::srv", SessionID: "$1", Session: "work", WindowID: "@1", Window: "agent"}
	locShell := mux.Location{Instance: "tmux::srv", SessionID: "$1", Session: "work", WindowID: "@2", Window: "shell"}

	inv := &mux.Inventory{
		Scope: "tmux:srv",
		Windows: map[string]mux.LocationRecord{
			locAgent.Key(): {Location: locAgent, Agents: []string{"s-agent"}, Latest: []string{"s-agent"}, LastSeen: now},
			locShell.Key(): {Location: locShell, LastSeen: now},
		},
		LiveSessions: map[string]mux.Pane{
			"s-agent": {ID: "%1", Location: locAgent, SessionID: "s-agent"},
		},
		Panes: []mux.Pane{
			{ID: "%1", Location: locAgent, SessionID: "s-agent", Cmd: "claude"},
			{ID: "%2", Location: locShell, Cmd: "zsh"},
		},
	}

	p := &picker{
		View: View{
			Config:    cfg,
			Inventory: inv,
			Targets: &service.CatalogTargets{
				Native: map[string]mux.Pane{
					"s-agent": {ID: "%1", Location: locAgent, SessionID: "s-agent", SessionVerified: true},
				},
				NonAgent: map[string]mux.Pane{
					"proc-zsh": {ID: "%2", Location: locShell, Cmd: "zsh"},
				},
				Keys: map[string][]string{
					"s-agent": {locAgent.Key()},
				},
			},
			Sessions: []session.Session{
				{Details: session.Details{ID: "s-agent", Harness: "claude", Last: now}},
				{Details: session.Details{ID: "proc-zsh", Last: now.Add(-time.Minute)}, Process: "zsh", NonAgent: true},
			},
			Meta: map[string]view.RowMeta{
				"s-agent":  {Runtime: state.Runtime{State: state.Live}, LocationKey: locAgent.Key(), Mux: "tmux"},
				"proc-zsh": {Runtime: state.Runtime{State: state.Live}, NonAgent: true, LocationKey: locShell.Key(), Mux: "tmux"},
			},
		},
		scope:     scopeMain,
		archive:   retention.ActiveOnly,
		collapsed: map[string]bool{},
		marks:     map[string]bool{},
		visual:    -1,
		km:        keys.Build(cfg.Keys),
		sc:        newPresetTestScreen(t, 140, 32),
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p.applyInitialLoad(p.View, false)

	// Verify siblings @1 (false) and @2 (true) are partitioned into their own sections,
	// each with preserved ancestor $1 (work).
	type secContents struct {
		parents  []string
		children []string
	}
	bySec := map[string]*secContents{}
	curSec := ""
	var falseSecRow, trueSecRow, falseParentRow, trueParentRow locationRow
	for _, r := range p.locations.visible {
		if r.sectionHeader != "" {
			curSec = r.sectionHeader
			bySec[curSec] = &secContents{}
			if curSec == "false" {
				falseSecRow = r
			} else if curSec == "true" {
				trueSecRow = r
			}
			continue
		}
		if curSec == "" || r.SessionID == "" {
			continue
		}
		if r.WindowID == "" {
			bySec[curSec].parents = append(bySec[curSec].parents, r.SessionID)
			if curSec == "false" {
				falseParentRow = r
			} else if curSec == "true" {
				trueParentRow = r
			}
		} else {
			bySec[curSec].children = append(bySec[curSec].children, r.WindowID)
		}
	}
	if bySec["false"] == nil || !slices.Equal(bySec["false"].parents, []string{"$1"}) || !slices.Equal(bySec["false"].children, []string{"@1"}) {
		t.Fatalf("section 'false' mismatch: %+v (all rows: %+v)", bySec["false"], p.locations.visible)
	}
	if bySec["true"] == nil || !slices.Equal(bySec["true"].parents, []string{"$1"}) || !slices.Equal(bySec["true"].children, []string{"@2"}) {
		t.Fatalf("section 'true' mismatch: %+v (all rows: %+v)", bySec["true"], p.locations.visible)
	}

	// Selecting section headers and split ancestors scopes strictly to each partition.
	p.chooseLocation(falseSecRow)
	if got := testMatchIDs(p); !slices.Equal(got, []string{"s-agent"}) {
		t.Fatalf("section 'false' sessions = %v, want [s-agent]", got)
	}
	p.chooseLocation(trueSecRow)
	if got := testMatchIDs(p); !slices.Equal(got, []string{"proc-zsh"}) {
		t.Fatalf("section 'true' sessions = %v, want [proc-zsh]", got)
	}
	p.chooseLocation(falseParentRow)
	if got := testMatchIDs(p); !slices.Equal(got, []string{"s-agent"}) {
		t.Fatalf("split ancestor under 'false' = %v, want [s-agent]", got)
	}
	p.chooseLocation(trueParentRow)
	if got := testMatchIDs(p); !slices.Equal(got, []string{"proc-zsh"}) {
		t.Fatalf("split ancestor under 'true' = %v, want [proc-zsh]", got)
	}
	// Cursor index stays pinned on the 'true' ancestor copy rather than jumping to 'false'.
	if gotRow := p.locations.visible[p.locations.index()]; gotRow.groupKey != trueParentRow.groupKey {
		t.Fatalf("index() jumped across split ancestors: got groupKey=%q, want %q", gotRow.groupKey, trueParentRow.groupKey)
	}
}

func TestPresetParentOnlyFilterMatchesSynthesizedParents(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	cfg := config.Default()
	cfg.DefaultLocation = "all"
	cfg.Picker = config.PickerConfig{
		Filters: []config.PickerFilterPreset{
			{ID: "parents_only", Label: "Parents Only", Target: config.PickerTargetLocations, Where: "kind = 'parent'"},
		},
	}

	// Child-only inventory: only concrete windows, zero explicit parent records.
	loc1 := mux.Location{Instance: "tmux::srv", SessionID: "$1", Session: "work", WindowID: "@1", Window: "api"}
	loc2 := mux.Location{Instance: "tmux::srv", SessionID: "$1", Session: "work", WindowID: "@2", Window: "docs"}
	loc3 := mux.Location{Instance: "tmux::srv", SessionID: "$2", Session: "ops", WindowID: "@3", Window: "logs"}

	inv := &mux.Inventory{
		Scope: "tmux:srv",
		Windows: map[string]mux.LocationRecord{
			loc1.Key(): {Location: loc1, LastSeen: now},
			loc2.Key(): {Location: loc2, LastSeen: now},
			loc3.Key(): {Location: loc3, LastSeen: now},
		},
	}

	p := &picker{
		View: View{
			Config:    cfg,
			Inventory: inv,
			Sessions:  []session.Session{{Details: session.Details{ID: "s1", Last: now}}},
			Meta:      map[string]view.RowMeta{"s1": {Runtime: state.Runtime{State: state.Live}}},
		},
		scope:     scopeMain,
		archive:   retention.ActiveOnly,
		collapsed: map[string]bool{},
		marks:     map[string]bool{},
		visual:    -1,
		km:        keys.Build(cfg.Keys),
		sc:        newPresetTestScreen(t, 140, 32),
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p.applyInitialLoad(p.View, false)

	p.togglePresetMenuItem(presetMenuItem{kind: pmLocationFilter, id: "parents_only"})

	var parents, children []string
	for _, r := range p.locations.visible {
		if r.SessionID == "" {
			continue
		}
		if r.WindowID == "" {
			parents = append(parents, r.SessionID)
		} else {
			children = append(children, r.WindowID)
		}
	}
	slices.Sort(parents)
	if !slices.Equal(parents, []string{"$1", "$2"}) || len(children) != 0 {
		t.Fatalf("kind='parent' on child-only inventory rendered parents=%v children=%v (rows=%+v)", parents, children, p.locations.visible)
	}
}

func TestPresetDisabledBuiltinDefaultsNeverBlankPicker(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	disabled := false
	loc := mux.Location{Instance: "tmux::srv", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
	inv := &mux.Inventory{
		Scope: "tmux:srv",
		Windows: map[string]mux.LocationRecord{
			loc.Key(): {Location: loc, Agents: []string{"s1"}, Latest: []string{"s1"}, LastSeen: now},
		},
		LiveSessions: map[string]mux.Pane{
			"s1": {ID: "%1", Location: loc, SessionID: "s1"},
		},
	}

	// Subcase A: top_level disabled without explicit replacement => startup + Ctrl-R resolve via enabled default.
	cfgA := config.Default()
	cfgA.DefaultLocation = "all"
	cfgA.Picker = config.PickerConfig{
		States: []config.PickerStatePreset{
			{ID: pickerview.StateTopLevel, Enabled: &disabled},
			{ID: pickerview.StateNeedsYou, Enabled: &disabled},
		},
		Panes: []config.PickerPanesPreset{
			{ID: pickerview.PanesOn, Enabled: &disabled},
		},
	}
	rows := []session.Session{
		{Details: session.Details{ID: "s1", Harness: "claude", Last: now}},
		{Details: session.Details{ID: "s-need", Harness: "claude", Last: now.Add(-time.Minute)}},
		{Details: session.Details{ID: "proc-nvim", Last: now.Add(-2 * time.Minute)}, Process: "nvim", NonAgent: true},
	}
	meta := map[string]view.RowMeta{
		"s1":        {Runtime: state.Runtime{State: state.Live}, LocationKey: loc.Key(), Mux: "tmux"},
		"s-need":    {Runtime: state.Runtime{State: state.Live, Waiting: "input"}},
		"proc-nvim": {Runtime: state.Runtime{State: state.Live}, NonAgent: true, LocationKey: loc.Key(), Mux: "tmux"},
	}

	pA := newPresetTestPicker(t, cfgA, rows, meta)
	if pA.presets.evalErr != "" || len(pA.matches) == 0 {
		t.Fatalf("disabling top_level + panes.on blanked startup: matches=%v err=%q", testMatchIDs(pA), pA.presets.evalErr)
	}
	// Reset view (Ctrl-R) must also resolve via enabled default, never hardcoded disabled top_level/on.
	pA.handle(ev{t: evCtrl, r: 'r'})
	if pA.presets.evalErr != "" || len(pA.matches) == 0 {
		t.Fatalf("Ctrl-R with disabled top_level blanked picker: matches=%v err=%q", testMatchIDs(pA), pA.presets.evalErr)
	}
	// Clicking Needs you navbar control when needs_you state is disabled still filters cleanly.
	pA.cycleNavControl("needs_you")
	if got := testMatchIDs(pA); !slices.Equal(got, []string{"s-need"}) || pA.presets.evalErr != "" {
		t.Fatalf("needs_you control with disabled builtin state failed: matches=%v err=%q", got, pA.presets.evalErr)
	}

	// Subcase B: "all" disabled + starting in Live Locations => startup resolves via enabled default (never blank).
	cfgB := config.Default()
	cfgB.DefaultLocation = "live"
	cfgB.Picker = config.PickerConfig{
		States: []config.PickerStatePreset{
			{ID: pickerview.StateAll, Enabled: &disabled},
		},
	}
	pB := &picker{
		View: View{
			Config:    cfgB,
			Inventory: inv,
			Sessions:  rows[:1],
			Meta:      meta,
		},
		scope:     scopeMain,
		archive:   retention.ActiveOnly,
		collapsed: map[string]bool{},
		marks:     map[string]bool{},
		visual:    -1,
		km:        keys.Build(cfgB.Keys),
		sc:        newPresetTestScreen(t, 140, 32),
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	pB.applyInitialLoad(pB.View, false)
	if pB.presets.evalErr != "" || !slices.Equal(testMatchIDs(pB), []string{"s1"}) {
		t.Fatalf("Live Locations startup with disabled 'all' blanked picker: matches=%v state=%q err=%q",
			testMatchIDs(pB), pB.stateLabel(), pB.presets.evalErr)
	}
}
