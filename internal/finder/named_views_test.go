package finder

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/pickerview"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

func pushScreenEvents(sc *screen, evs ...ev) {
	for _, e := range evs {
		sc.events <- e
	}
}

func newNamedViewTestPicker(t *testing.T, cfg config.Config) *picker {
	t.Helper()
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	dirA := filepath.Join(t.TempDir(), "alpha")
	dirB := filepath.Join(t.TempDir(), "beta")

	rows := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: dirA, Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: dirB, Last: now.Add(-time.Minute)}},
		{Details: session.Details{ID: "r1", Name: "remote-api", Harness: "claude", Dir: "/srv/api", Last: now.Add(-2 * time.Minute)}, Host: "east"},
		{Details: session.Details{ID: "s3", Name: "archived-one", Harness: "pi", Dir: dirA, Last: now.Add(-3 * time.Minute), Archived: true}},
		{Details: session.Details{ID: "proc-111111111111111111111111", Name: "nvim", Title: "main.go", Dir: dirA, Last: now}, Process: "nvim --secret-arg=DO_NOT_LEAK", NonAgent: true},
		{Details: session.Details{ID: "proc-222222222222222222222222", Name: "zsh", Title: "shell", Dir: dirB, Last: now}, Process: "zsh", NonAgent: true},
	}
	meta := map[string]view.RowMeta{
		"s1":                            {Runtime: state.Runtime{State: state.Live, Waiting: "input"}, Mux: "tmux", Unread: true},
		"s2":                            {Runtime: state.Runtime{State: state.Live, Activity: state.Working}, Mux: "tmux"},
		"east/r1":                       {Runtime: state.Runtime{State: state.Live, Activity: state.Idle}, Mux: "tmux"},
		"s3":                            {Runtime: state.Runtime{State: state.Idle}, Archived: true},
		"proc-111111111111111111111111": {Runtime: state.Runtime{State: state.Live}, NonAgent: true, Mux: "tmux"},
		"proc-222222222222222222222222": {Runtime: state.Runtime{State: state.Live}, NonAgent: true, Mux: "tmux"},
	}

	p := newPresetTestPicker(t, cfg, rows, meta)
	p.presets.nowFn = func() time.Time { return now }
	p.Hosts = []view.HostStatus{
		{Name: "local", State: view.HostOnline, Sessions: 3},
		{Name: "east", State: view.HostOnline, Sessions: 1},
		{Name: "west", State: view.HostOffline, Sessions: 0},
	}

	locA := historyLocation("work", "api")
	locB := historyLocation("work", "shell")
	inv := mux.Inventory{
		Scope: "tmux:named",
		Windows: map[string]mux.LocationRecord{
			locA.Key(): {Location: locA, LastSeen: now, WindowIndex: 1},
			locB.Key(): {Location: locB, LastSeen: now, WindowIndex: 2},
		},
		LiveSessions: map[string]mux.Pane{
			"s1": {Location: locA},
			"s2": {Location: locA},
		},
		Panes: []mux.Pane{
			{Location: locA, SessionID: "s1", Cmd: "claude"},
			{Location: locA, Cmd: "nvim", Start: "nvim --secret-arg=DO_NOT_LEAK"},
			{Location: locB, Cmd: "zsh", Start: "zsh -i"},
		},
	}
	p.Targets = &service.CatalogTargets{
		Keys: map[string][]string{
			"s1": {locA.Key()},
			"s2": {locA.Key()},
		},
		Preferred: map[string]string{
			"s1": locA.Key(),
			"s2": locA.Key(),
		},
	}
	p.applyLocationsWithRecords(&inv, nil, inv.Windows, nil)
	p.locations.nonAgentPanes = map[string]mux.Pane{
		"proc-111111111111111111111111": {Location: locA, Cmd: "nvim", Start: "nvim --secret-arg=DO_NOT_LEAK", Title: "main.go"},
		"proc-222222222222222222222222": {Location: locB, Cmd: "zsh", Start: "zsh -i", Title: "shell"},
	}
	p.invalidatePresetSnapshot()
	return p
}

func TestNamedViewOpenMenuBuiltinsCustomViewsAndNavigation(t *testing.T) {
	cfg := config.Default()
	cfg.Picker = config.PickerConfig{
		Views: []config.PickerViewPreset{
			{
				ID:    "custom_hosts",
				Label: "Host Inventory",
				Query: "SELECT name, status, configured FROM hosts ORDER BY name ASC",
			},
			{
				ID:    "loc_occ",
				Label: "Location Occupancy",
				Query: "SELECT path, kind, session_count, shell_only FROM location_occupancy WHERE kind = 'concrete' ORDER BY path ASC",
			},
		},
	}

	p := newNamedViewTestPicker(t, cfg)
	p.sc.cols, p.sc.rows = 120, 32

	// 1. Open AXQL views via actual UI entrypoint openNamedPickerViews and pick
	// builtin "Hosts" (index 3: sessions_live, sessions_needs_you, locations_live, hosts_overview).
	pushScreenEvents(p.sc, ev{t: evDown}, ev{t: evDown}, ev{t: evDown}, ev{t: evEnter})
	p.openNamedPickerViews()

	if !p.axqlResultsActive() || p.axql.open {
		t.Fatalf("expected named view active without opening AXQL editor: active=%v open=%v err=%q", p.axqlResultsActive(), p.axql.open, p.axql.errText)
	}
	rs := p.axql.activeResult()
	resp, ok := p.axql.currentResp()
	if !ok || rs == nil || rs.named == nil || rs.named.viewID != pickerview.ViewHostsOverview {
		t.Fatalf("expected hosts_overview active, got rs=%+v", rs)
	}
	if resp.Entity != axql.EntityHostSummary || len(resp.Rows) != 3 {
		t.Fatalf("hosts_overview entity=%q rows=%d, want host_summary/3", resp.Entity, len(resp.Rows))
	}

	frame := p.frameLines()
	plain := view.StripANSI(strings.Join(frame, "\n"))
	if !strings.Contains(plain, "[VIEW: Hosts]") || !strings.Contains(plain, "views/filters (f)") || !strings.Contains(plain, "east") || !strings.Contains(plain, "west") {
		t.Fatalf("unexpected rendered hosts_overview frame:\n%s", plain)
	}
	for i, ln := range frame {
		if w := view.Width(ln); w > p.sc.cols {
			t.Fatalf("frame line %d width %d > %d", i, w, p.sc.cols)
		}
		assertNoColorEmoji(t, ln)
	}

	// Enter on host_summary must NOT open a Session.
	if p.handle(ev{t: evEnter}) {
		t.Fatal("Enter on host_summary should not open a Session")
	}

	// 2. Switch to custom Location Occupancy view via openNamedPickerViews (index 5).
	// Initial cursor starts at active view index 3 (hosts_overview), so two downs land on index 5 (loc_occ).
	pushScreenEvents(p.sc, ev{t: evDown}, ev{t: evDown}, ev{t: evEnter})
	p.openNamedPickerViews()
	rs = p.axql.activeResult()
	resp, ok = p.axql.currentResp()
	if !ok || rs == nil || rs.named == nil || rs.named.viewID != "loc_occ" || resp.Entity != axql.EntityLocationOccupancy {
		t.Fatalf("expected loc_occ active, got rs=%+v resp=%+v", rs, resp)
	}
	if len(resp.Rows) != 2 {
		t.Fatalf("loc_occ rows=%d, want 2 concrete locations", len(resp.Rows))
	}

	// 3. Switch to builtin sessions_live (index 0) and open selected Session with Enter.
	// Current cursor is index 5, so 5 ups reach index 0.
	pushScreenEvents(p.sc, ev{t: evUp}, ev{t: evUp}, ev{t: evUp}, ev{t: evUp}, ev{t: evUp}, ev{t: evEnter})
	p.openNamedPickerViews()
	rs = p.axql.activeResult()
	if rs == nil || rs.named == nil || rs.named.viewID != pickerview.ViewSessionsLive {
		t.Fatalf("expected sessions_live active, got rs=%+v", rs)
	}
	if !p.handle(ev{t: evEnter}) || len(p.choice.Picked) != 1 || p.choice.Picked[0].ID != "s1" {
		t.Fatalf("Enter on sessions_live did not open exact selected session s1: choice=%+v err=%q", p.choice, p.axql.errText)
	}
	p.choice = Choice{}

	// 4. Esc in result mode dismisses named view cleanly back to native Sessions.
	p.handle(ev{t: evEsc})
	if p.axqlResultsActive() {
		t.Fatal("Esc did not dismiss named view back to native Sessions")
	}
}

func TestNamedViewStartDefaultAndNoAutoTranscriptOnStartup(t *testing.T) {
	t.Run("no default view is a clean no-op", func(t *testing.T) {
		p := newNamedViewTestPicker(t, config.Default())
		p.startDefaultPickerView()
		if p.axqlResultsActive() || p.axql.open {
			t.Fatalf("unexpected view activation without default_view: results=%v open=%v", p.axqlResultsActive(), p.axql.open)
		}
	})

	t.Run("non-transcript default view activates with host defaults and zero service calls", func(t *testing.T) {
		cfg := config.Default()
		cfg.Picker = config.PickerConfig{
			DefaultView: pickerview.ViewHostsOverview,
			States: []config.PickerStatePreset{
				{ID: pickerview.HostStateOnline, Target: config.PickerTargetHosts, Default: true},
			},
			Groups: []config.PickerGroupPreset{
				{ID: pickerview.GroupStatus, Target: config.PickerTargetHosts, Default: true},
			},
		}
		p := newNamedViewTestPicker(t, cfg)
		var axqlCalls atomic.Int32
		p.AXQL = func(context.Context, service.AXQLRequest, bool) (service.AXQLResponse, error) {
			axqlCalls.Add(1)
			return service.AXQLResponse{}, nil
		}

		p.startDefaultPickerView()
		if axqlCalls.Load() != 0 {
			t.Fatalf("startup non-transcript default view called Service.AXQL %d times, want 0", axqlCalls.Load())
		}
		rs := p.axql.activeResult()
		resp, ok := p.axql.currentResp()
		if !ok || rs == nil || rs.named == nil || rs.named.viewID != pickerview.ViewHostsOverview {
			t.Fatalf("default view hosts_overview did not activate: rs=%+v notice=%q err=%q", rs, p.notice, p.axql.errText)
		}
		// Only local + east match Online state (west is offline/disconnected).
		if len(resp.Rows) != 2 {
			t.Fatalf("expected 2 online hosts under host default state, got %d: %+v", len(resp.Rows), resp.Rows)
		}
		if rs.named.groupLabel != "Status" || len(rs.pageGroups) != 1 || len(rs.pageGroups[0]) != 2 {
			t.Fatalf("expected Status grouping applied from host defaults: named=%+v", rs.named)
		}
	})

	t.Run("transcript default view never auto-runs on startup and runs read-only only on explicit user open", func(t *testing.T) {
		cfg := config.Default()
		cfg.Picker = config.PickerConfig{
			DefaultView: "recent_msgs",
			Views: []config.PickerViewPreset{
				{
					ID:    "recent_msgs",
					Label: "Recent Messages",
					Query: "SELECT session_id, role, content FROM messages WHERE role = 'user' ORDER BY timestamp DESC LIMIT 10",
				},
			},
		}
		p := newNamedViewTestPicker(t, cfg)
		var calls atomic.Int32
		var sawWrite atomic.Bool
		var lastReq service.AXQLRequest
		p.AXQL = func(_ context.Context, req service.AXQLRequest, allowWrite bool) (service.AXQLResponse, error) {
			calls.Add(1)
			if allowWrite {
				sawWrite.Store(true)
			}
			lastReq = req
			return service.AXQLResponse{
				Kind:        string(axql.StmtSelect),
				Entity:      axql.EntityMessages,
				Columns:     []string{"session_id", "role", "content"},
				Rows:        [][]any{{"s1", "user", "fix the router"}},
				Keys:        []string{"msg:0123456789abcdef0123456789abcdef"},
				SessionKeys: []string{"s1"},
				Total:       1,
				ReadOnly:    true,
			}, nil
		}

		// Startup MUST NOT invoke p.AXQL or activate transcript view.
		p.startDefaultPickerView()
		if calls.Load() != 0 || p.axqlResultsActive() {
			t.Fatalf("startup auto-executed transcript view: calls=%d active=%v", calls.Load(), p.axqlResultsActive())
		}
		if !strings.Contains(p.notice, "transcript history") {
			t.Fatalf("expected explicit startup notice for transcript default view, got %q", p.notice)
		}

		// Explicit user selection via openNamedPickerViews (index 4: after 4 builtins).
		pushScreenEvents(p.sc, ev{t: evDown}, ev{t: evDown}, ev{t: evDown}, ev{t: evDown}, ev{t: evEnter})
		p.openNamedPickerViews()

		if calls.Load() != 1 || sawWrite.Load() {
			t.Fatalf("explicit transcript run calls=%d sawWrite=%v, want 1/false", calls.Load(), sawWrite.Load())
		}
		if !strings.Contains(lastReq.Query, "FROM messages") {
			t.Fatalf("unexpected transcript request query: %q", lastReq.Query)
		}
		rs := p.axql.activeResult()
		if rs == nil || rs.named == nil || !rs.named.transcript || rs.named.viewID != "recent_msgs" {
			t.Fatalf("transcript view not active after explicit selection: rs=%+v err=%q", rs, p.axql.errText)
		}
		plain := view.StripANSI(strings.Join(p.frameLines(), "\n"))
		if !strings.Contains(plain, "[VIEW: Recent Messages]") || !strings.Contains(plain, "fix the router") {
			t.Fatalf("transcript view did not render in shared grid:\n%s", plain)
		}

		// Explicit r refresh re-runs through authorized p.AXQL read-only.
		p.handle(ev{t: evRune, r: 'r'})
		if calls.Load() != 2 || sawWrite.Load() {
			t.Fatalf("refresh on transcript view calls=%d sawWrite=%v, want 2/false", calls.Load(), sawWrite.Load())
		}
	})

	t.Run("transcript view fails closed when AXQL service is nil", func(t *testing.T) {
		cfg := config.Default()
		cfg.Picker = config.PickerConfig{
			Views: []config.PickerViewPreset{
				{ID: "msgs", Label: "Msgs", Query: "SELECT session_id, content FROM messages LIMIT 5"},
			},
		}
		p := newNamedViewTestPicker(t, cfg)
		p.AXQL = nil
		if p.activateNamedView("msgs", true) {
			t.Fatal("expected transcript view activation to fail when p.AXQL is nil")
		}
		if !strings.Contains(p.axql.errText, "unavailable") || p.axqlResultsActive() {
			t.Fatalf("expected explicit service-unavailable error without partial results: err=%q active=%v", p.axql.errText, p.axqlResultsActive())
		}
	})
}

func TestNamedViewResultModeFControlsHostsAndGroupedGrid(t *testing.T) {
	cfg := config.Default()
	cfg.Picker = config.PickerConfig{
		Views: []config.PickerViewPreset{
			{
				ID:    "hosts_table",
				Label: "Hosts Table",
				Query: "SELECT name, status, configured FROM hosts ORDER BY name ASC",
			},
		},
		Groups: []config.PickerGroupPreset{
			{
				ID:     "host_harness",
				Label:  "Host + Harness",
				Target: config.PickerTargetSessions,
				By:     config.StringList{"COALESCE(host, 'local')", "harness"},
			},
		},
	}

	p := newNamedViewTestPicker(t, cfg)
	p.sc.cols, p.sc.rows = 120, 32

	// Activate hosts_table directly, then drive result-mode f menu via real 'f' key.
	if !p.activateNamedView("hosts_table", true) {
		t.Fatalf("activate hosts_table failed: %q", p.axql.errText)
	}
	rs := p.axql.activeResult()
	reg := p.ensurePresets()
	items := p.buildAXQLResultMenuItems(reg, rs)
	selectable := make([]int, 0, len(items))
	for i, it := range items {
		if it.kind != rmSection && it.kind != rmNote {
			selectable = append(selectable, i)
		}
	}
	findSel := func(kind resultMenuKind, id string) int {
		for si, idx := range selectable {
			if items[idx].kind == kind && items[idx].id == id {
				return si
			}
		}
		t.Fatalf("missing f-menu item kind=%d id=%q in %+v", kind, id, items)
		return -1
	}

	// Verify host-specific state, filters, and group controls are all present in f menu.
	_ = findSel(rmEntityState, pickerview.HostStateOnline)
	_ = findSel(rmEntityState, pickerview.HostStateConfigured)
	idxOnlineFilter := findSel(rmEntityFilter, "online")
	idxDiscFilter := findSel(rmEntityFilter, "disconnected")
	idxStatusGroup := findSel(rmEntityGroup, pickerview.GroupStatus)

	// Press 'f' in result mode: select Host Filter "Online" + "Disconnected" (OR-set) and Group "Status", then Esc.
	var evs []ev
	cur := 0
	moveTo := func(target int) {
		for cur < target {
			evs = append(evs, ev{t: evDown})
			cur++
		}
		for cur > target {
			evs = append(evs, ev{t: evUp})
			cur--
		}
	}
	moveTo(idxOnlineFilter)
	evs = append(evs, ev{t: evRune, r: ' '})
	moveTo(idxDiscFilter)
	evs = append(evs, ev{t: evRune, r: ' '})
	moveTo(idxStatusGroup)
	evs = append(evs, ev{t: evEnter})
	evs = append(evs, ev{t: evEsc})
	pushScreenEvents(p.sc, evs...)

	p.handle(ev{t: evRune, r: 'f'})

	rs = p.axql.activeResult()
	resp, ok := p.axql.currentResp()
	if !ok || rs == nil || rs.named == nil {
		t.Fatalf("expected active hosts_table after f menu, err=%q", p.axql.errText)
	}
	// OR-set status: online (local, east) OR disconnected (west) => all 3 hosts grouped by status!
	if len(resp.Rows) != 3 {
		t.Fatalf("OR-set online|disconnected rows=%d, want 3: %+v", len(resp.Rows), resp.Rows)
	}
	if rs.named.groupLabel != "Status" {
		t.Fatalf("groupLabel=%q, want Status", rs.named.groupLabel)
	}

	// Render grouped shared grid: verify group headers, row cursor stepping, preview sync, and cached formatting.
	frame := p.frameLines()
	plain := view.StripANSI(strings.Join(frame, "\n"))
	if !strings.Contains(plain, "▾ online") || !strings.Contains(plain, "▾ local") || !strings.Contains(plain, "▾ disconnected") {
		t.Fatalf("grouped headers missing from shared grid:\n%s", plain)
	}
	if !strings.Contains(plain, "group:Status") {
		t.Fatalf("toolbar missing active group metadata:\n%s", plain)
	}
	for i, ln := range frame {
		assertNoColorEmoji(t, ln)
		if w := view.Width(ln); w > p.sc.cols {
			t.Fatalf("grouped frame line %d width %d > %d", i, w, p.sc.cols)
		}
	}

	// Step through all 3 data rows across group headers: cursor always maps to valid data row & updates preview.
	seenHosts := []any{resp.Rows[rs.rowCursor][0]}
	for range 2 {
		p.handle(ev{t: evRune, r: 'j'})
		seenHosts = append(seenHosts, resp.Rows[rs.rowCursor][0])
		pv := view.StripANSI(strings.Join(p.preview, "\n"))
		wantHost := formatAXQLValue(resp.Rows[rs.rowCursor][0])
		if !strings.Contains(pv, wantHost) {
			t.Fatalf("preview did not track grouped data row %d (%s): %s", rs.rowCursor, wantHost, pv)
		}
	}
	if len(seenHosts) != 3 || rs.rowCursor != 2 {
		t.Fatalf("grouped navigation did not traverse all 3 data rows: cursor=%d seen=%v", rs.rowCursor, seenHosts)
	}
	// Cached formatting: repeated renders + cursor moves formatted page ONCE.
	for range 10 {
		p.handle(ev{t: evRune, r: 'k'})
		p.handle(ev{t: evRune, r: 'j'})
		_ = p.frameLines()
	}
	if rs.formatRuns != 1 {
		t.Fatalf("expected grouped page formatted once, got formatRuns=%d", rs.formatRuns)
	}

	// Now press 'f' again and toggle Online Host State (ANDed with OR filters -> excludes disconnected west).
	evs = nil
	cur = 0
	// Rebuild selectable because "Clear filters & grouping" action is now present.
	items = p.buildAXQLResultMenuItems(reg, rs)
	selectable = selectable[:0]
	for i, it := range items {
		if it.kind != rmSection && it.kind != rmNote {
			selectable = append(selectable, i)
		}
	}
	idxOnlineState := findSel(rmEntityState, pickerview.HostStateOnline)
	moveTo(idxOnlineState)
	evs = append(evs, ev{t: evEnter}, ev{t: evEsc})
	pushScreenEvents(p.sc, evs...)
	p.handle(ev{t: evRune, r: 'f'})

	resp, _ = p.axql.currentResp()
	if len(resp.Rows) != 2 {
		t.Fatalf("after enabling Host State Online, expected 2 rows (local + east), got %d: %+v", len(resp.Rows), resp.Rows)
	}

	// Press 'c' in result mode to clear active view filters/state/grouping cleanly.
	p.handle(ev{t: evRune, r: 'c'})
	rs = p.axql.activeResult()
	resp, _ = p.axql.currentResp()
	if rs.named.hasAnyRefinements || len(resp.Rows) != 3 || len(rs.pageGroups) != 0 {
		t.Fatalf("c did not clear view refinements: named=%+v rows=%d groups=%d", rs.named, len(resp.Rows), len(rs.pageGroups))
	}

	// Verify multi-field custom grouping on sessions_live preserves exact Session open on Enter.
	if !p.activateNamedViewWithControls(pickerview.ViewSessionsLive, namedViewControls{groupID: "host_harness"}, true, true) {
		t.Fatalf("grouped sessions_live failed: %q", p.axql.errText)
	}
	rs = p.axql.activeResult()
	resp, _ = p.axql.currentResp()
	gPlain := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	if !strings.Contains(gPlain, "▾ local · claude") || !strings.Contains(gPlain, "▾ local · codex") || !strings.Contains(gPlain, "▾ east · claude") {
		t.Fatalf("multi-field group headers missing on sessions_live:\n%s", gPlain)
	}
	// Move to second data row across group boundary and verify Enter opens that exact Session.
	p.handle(ev{t: evRune, r: 'j'})
	wantKey := resp.SessionKeys[rs.rowCursor]
	if !p.handle(ev{t: evEnter}) || len(p.choice.Picked) != 1 || sessionKey(&p.choice.Picked[0]) != wantKey {
		t.Fatalf("Enter on grouped sessions_live opened %+v, want %q", p.choice.Picked, wantKey)
	}
}

func TestNamedViewLocalPanesAndFailClosedCombinations(t *testing.T) {
	cfg := config.Default()
	cfg.Picker = config.PickerConfig{
		Views: []config.PickerViewPreset{
			{
				ID:    "local_panes",
				Label: "Local Panes",
				Query: "SELECT process, title, location FROM panes ORDER BY process ASC",
			},
			{
				ID:    "sess_with_panes",
				Label: "Sessions + Panes",
				Query: "SELECT s.name AS sess, p.process AS pane_proc FROM sessions s JOIN panes p ON s.location_id = p.location_id ORDER BY s.id ASC",
			},
			{
				ID:    "agg_harness",
				Label: "By Harness",
				Query: "SELECT harness, COUNT(*) AS cnt FROM sessions GROUP BY harness ORDER BY cnt DESC",
			},
			{
				ID:    "msgs_view",
				Label: "Messages",
				Query: "SELECT session_id, role, content FROM messages LIMIT 5",
			},
		},
	}

	p := newNamedViewTestPicker(t, cfg)
	p.sc.cols, p.sc.rows = 120, 32

	// 1. Local panes view runs on scoped local snapshot without leaking command args.
	if !p.activateNamedView("local_panes", true) {
		t.Fatalf("activate local_panes failed: %q", p.axql.errText)
	}
	rs := p.axql.activeResult()
	resp, _ := p.axql.currentResp()
	if rs.named == nil || !rs.named.usesPanes || rs.named.controls.host != "local" || len(resp.Rows) != 2 {
		t.Fatalf("unexpected local_panes result: rs=%+v rows=%+v", rs, resp.Rows)
	}
	plain := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	if strings.Contains(plain, "DO_NOT_LEAK") || !strings.Contains(plain, "nvim") || !strings.Contains(plain, "zsh") {
		t.Fatalf("unexpected panes rendering (must never leak argv):\n%s", plain)
	}

	// Panes preset "tools" filters to non-shell panes (only nvim).
	if !p.activateNamedViewWithControls("local_panes", namedViewControls{panesID: pickerview.PanesTools}, true, true) {
		t.Fatalf("local_panes + tools failed: %q", p.axql.errText)
	}
	resp, _ = p.axql.currentResp()
	if len(resp.Rows) != 1 || resp.Rows[0][0] != "nvim" {
		t.Fatalf("tools preset on local_panes = %+v, want only nvim", resp.Rows)
	}

	// Panes preset "off" on a panes view MUST fail closed explicitly.
	if p.activateNamedViewWithControls("local_panes", namedViewControls{panesID: pickerview.PanesOff}, true, true) {
		t.Fatal("expected panes preset 'off' on panes view to fail closed")
	}
	if !strings.Contains(p.axql.errText, "cannot be combined") {
		t.Fatalf("unexpected error for panes=off on panes view: %q", p.axql.errText)
	}

	// 2. Remote host scope on panes view MUST fail closed (never silently broaden to local).
	p.dismissAXQLResults()
	p.hostFilter = "east"
	if p.activateNamedView("local_panes", true) {
		t.Fatal("expected remote hostFilter + panes view to fail closed")
	}
	if p.axqlResultsActive() || !strings.Contains(p.axql.errText, "local scope") {
		t.Fatalf("expected explicit local-scope error without results: active=%v err=%q", p.axqlResultsActive(), p.axql.errText)
	}
	p.hostFilter = ""

	// 3. Unknown host scope MUST fail closed (never broaden to all hosts).
	if p.activateNamedViewWithControls(pickerview.ViewSessionsLive, namedViewControls{host: "ghost-peer"}, true, true) {
		t.Fatal("expected unknown host scope to fail closed")
	}
	if !strings.Contains(p.axql.errText, "unknown host") {
		t.Fatalf("unexpected error for unknown host: %q", p.axql.errText)
	}

	// 4. Per-row grouping on aggregated view MUST fail closed explicitly, and f menu advertises unavailability.
	if !p.activateNamedView("agg_harness", true) {
		t.Fatalf("activate agg_harness failed: %q", p.axql.errText)
	}
	aggItems := p.buildAXQLResultMenuItems(p.ensurePresets(), p.axql.activeResult())
	if !slices.ContainsFunc(aggItems, func(it resultMenuItem) bool {
		return it.kind == rmNote && strings.Contains(it.label, "Grouping unavailable")
	}) {
		t.Fatalf("expected explicit grouping-unavailable note in f menu for aggregated view: %+v", aggItems)
	}
	if p.activateNamedViewWithControls("agg_harness", namedViewControls{groupID: pickerview.GroupHarness}, true, true) {
		t.Fatal("expected grouping on aggregated view to fail closed")
	}
	if !strings.Contains(p.axql.errText, "aggregated") {
		t.Fatalf("unexpected error for grouping on aggregate view: %q", p.axql.errText)
	}

	// 5. Incompatible host preset ("configured") on host_summary MUST be excluded from f menu and fail closed if forced.
	if !p.activateNamedView(pickerview.ViewHostsOverview, true) {
		t.Fatalf("activate hosts_overview failed: %q", p.axql.errText)
	}
	hsItems := p.buildAXQLResultMenuItems(p.ensurePresets(), p.axql.activeResult())
	if slices.ContainsFunc(hsItems, func(it resultMenuItem) bool { return it.id == "configured" }) {
		t.Fatalf("host_summary f menu should not offer incompatible 'configured' preset: %+v", hsItems)
	}
	if p.activateNamedViewWithControls(pickerview.ViewHostsOverview, namedViewControls{stateID: pickerview.HostStateConfigured}, true, true) {
		t.Fatal("expected incompatible host state 'configured' on host_summary to fail closed")
	}

	// 6. Refinements on transcript views MUST fail closed (no silent dropping).
	p.AXQL = func(context.Context, service.AXQLRequest, bool) (service.AXQLResponse, error) {
		t.Fatal("Service.AXQL must not be called when refinements are invalid on transcript view")
		return service.AXQLResponse{}, nil
	}
	if p.activateNamedViewWithControls("msgs_view", namedViewControls{filterIDs: []string{"live"}}, true, true) {
		t.Fatal("expected refinements on transcript view to fail closed")
	}
	if !strings.Contains(p.axql.errText, "not supported on transcript") {
		t.Fatalf("unexpected error for transcript refinements: %q", p.axql.errText)
	}

	// 7. Refined sessions named view refuses 'a' apply so live refresh never broadens past view filters.
	if !p.activateNamedViewWithControls(pickerview.ViewSessionsLive, namedViewControls{filterIDs: []string{"unread"}}, true, true) {
		t.Fatalf("sessions_live + unread failed: %q", p.axql.errText)
	}
	if p.applyAXQLFilterFromResults() {
		t.Fatal("expected refined sessions named view to refuse 'a' apply rather than silently broadening")
	}
	if !strings.Contains(p.axql.notice, "Clear active view filters") {
		t.Fatalf("expected honest refusal notice on refined apply, got %q", p.axql.notice)
	}

	// 8. Join referencing picker-local panes enforces local-only scope, refuses 'a' apply,
	// and still supports Enter open on exact Session rows.
	if !p.activateNamedView("sess_with_panes", true) {
		t.Fatalf("activate sess_with_panes failed: %q", p.axql.errText)
	}
	rs = p.axql.activeResult()
	resp, _ = p.axql.currentResp()
	if rs.named == nil || !rs.named.usesPanes || rs.named.controls.host != "local" || len(resp.Rows) == 0 {
		t.Fatalf("unexpected sess_with_panes result: rs=%+v rows=%+v", rs, resp.Rows)
	}
	if p.canApplyAXQLFilter(resp) || p.applyAXQLFilterFromResults() {
		t.Fatal("expected sessions JOIN panes view to refuse apply (a)")
	}
	if !strings.Contains(p.axql.notice, "picker-local panes") {
		t.Fatalf("expected explicit panes apply notice, got %q", p.axql.notice)
	}
	if !p.handle(ev{t: evEnter}) || len(p.choice.Picked) != 1 || p.choice.Picked[0].ID != "s1" {
		t.Fatalf("Enter on sessions JOIN panes did not open exact session s1: choice=%+v", p.choice)
	}
	p.choice = Choice{}

	// 9. Result-mode f -> "AXQL views..." switches views cleanly (cursor starts on active sess_with_panes=5; 2 ups -> hosts_overview=3)
	// and custom Filters key -> "Back to Sessions" dismisses.
	pushScreenEvents(p.sc, ev{t: evEnter}, ev{t: evUp}, ev{t: evUp}, ev{t: evEnter})
	p.dispatchAXQLControl('f')
	if rs := p.axql.activeResult(); rs == nil || rs.named == nil || rs.named.viewID != pickerview.ViewHostsOverview {
		t.Fatalf("f -> AXQL views did not switch to hosts_overview: rs=%+v", rs)
	}
	// Open f menu via custom keys.Filters override ('F') and pick last item ("Back to Sessions").
	cfgCustom := cfg
	cfgCustom.Keys = map[string]config.StringList{"filters": {"F"}}
	p.Config = view.WithDefaultColumns(cfgCustom)
	p.km = newNamedViewTestPicker(t, cfgCustom).km
	items := p.buildAXQLResultMenuItems(p.ensurePresets(), p.axql.activeResult())
	selCount := 0
	for _, it := range items {
		if it.kind != rmSection && it.kind != rmNote {
			selCount++
		}
	}
	var backEvs []ev
	for range selCount - 1 {
		backEvs = append(backEvs, ev{t: evDown})
	}
	backEvs = append(backEvs, ev{t: evEnter})
	pushScreenEvents(p.sc, backEvs...)
	p.handle(ev{t: evRune, r: 'F'})
	if p.axqlResultsActive() {
		t.Fatal("custom Filters key -> Back to Sessions did not dismiss named view")
	}
}

func TestNamedViewPreservesUnfinishedQDrafts(t *testing.T) {
	p := newNamedViewTestPicker(t, config.Default())
	p.sc.cols, p.sc.rows = 120, 32
	p.AXQL = func(context.Context, service.AXQLRequest, bool) (service.AXQLResponse, error) {
		return service.AXQLResponse{}, nil
	}

	draft := "SELECT id, name\nFROM sessions\nWHERE harness = 'clau"
	draftCursor := len("SELECT id, name\nFROM sessions")
	p.openAXQLEditor(true)
	if err := p.axql.ed.setText(draft); err != nil {
		t.Fatal(err)
	}
	p.axql.ed.cursor = draftCursor
	p.axql.savedName = "wip_query"
	p.syncAXQLDraft()
	p.closeAXQLEditor()

	assertDraftIntact := func(stage string) {
		t.Helper()
		if p.axqlLastQuery != draft {
			t.Fatalf("%s: axqlLastQuery clobbered: got %q, want %q", stage, p.axqlLastQuery, draft)
		}
		if p.axqlLastCursor != draftCursor {
			t.Fatalf("%s: axqlLastCursor clobbered: got %d, want %d", stage, p.axqlLastCursor, draftCursor)
		}
		if p.axqlLastSaved != "wip_query" {
			t.Fatalf("%s: axqlLastSaved clobbered: got %q, want wip_query", stage, p.axqlLastSaved)
		}
		if p.axql.ed.text != draft {
			t.Fatalf("%s: editor buffer clobbered: got %q, want %q", stage, p.axql.ed.text, draft)
		}
	}

	// Open named views, refine, refresh, apply unrefined sessions_live, dismiss, and reopen AXQL.
	pushScreenEvents(p.sc, ev{t: evEnter}) // sessions_live
	p.openNamedPickerViews()
	assertDraftIntact("after openNamedPickerViews")

	if !p.activateNamedViewWithControls(pickerview.ViewSessionsLive, namedViewControls{filterIDs: []string{"unread"}, groupID: pickerview.GroupHarness}, true, true) {
		t.Fatalf("refine failed: %q", p.axql.errText)
	}
	assertDraftIntact("after refine + group")

	p.handle(ev{t: evRune, r: 'r'})
	assertDraftIntact("after refresh")

	p.handle(ev{t: evRune, r: 'c'})
	assertDraftIntact("after clear refinements")

	// Apply unrefined sessions_live via 'a' -> still must preserve AXQL draft!
	if !p.applyAXQLFilterFromResults() {
		t.Fatalf("apply unrefined sessions_live failed: notice=%q err=%q", p.axql.notice, p.axql.errText)
	}
	assertDraftIntact("after apply unrefined named view")
	p.clearAXQLFilter()

	// Re-open named view and press AXQL -> restores exact unfinished draft & cursor!
	if !p.activateNamedView(pickerview.ViewHostsOverview, true) {
		t.Fatalf("activate hosts_overview failed: %q", p.axql.errText)
	}
	p.handle(ev{t: evRune, r: 'i'})
	if !p.axql.open || !p.axql.focused {
		t.Fatalf("AXQL from named view did not open editor: open=%v focused=%v", p.axql.open, p.axql.focused)
	}
	assertDraftIntact("after reopening Q from named view")
	if p.axql.ed.cursor != draftCursor {
		t.Fatalf("AXQL cursor = %d, want %d", p.axql.ed.cursor, draftCursor)
	}
}

func TestNamedViewCompiledPlanReuseAndAsyncCancellation(t *testing.T) {
	cfg := config.Default()
	cfg.Picker = config.PickerConfig{
		Views: []config.PickerViewPreset{
			{
				ID:    "slow_msgs",
				Label: "Slow Messages",
				Query: "SELECT session_id, content FROM messages LIMIT 5",
			},
		},
	}
	p := newNamedViewTestPicker(t, cfg)
	p.sc.cols, p.sc.rows = 120, 32

	// 1. Compiled plan reuse across refreshes, host scope switches, and filter order permutations.
	c1 := namedViewControls{filterIDs: []string{"unread", "live"}, groupID: pickerview.GroupHarness}
	if !p.activateNamedViewWithControls(pickerview.ViewSessionsLive, c1, true, true) {
		t.Fatalf("first activate failed: %q", p.axql.errText)
	}
	if p.axql.namedPlanCompiles != 1 {
		t.Fatalf("namedPlanCompiles = %d, want 1", p.axql.namedPlanCompiles)
	}

	// Refresh reuses compiled plan.
	p.handle(ev{t: evRune, r: 'r'})
	// Switching host scope ("local", "east", "") reuses compiled plan.
	for _, h := range []string{"local", "east", ""} {
		next := c1.clone()
		next.host = h
		if !p.activateNamedViewWithControls(pickerview.ViewSessionsLive, next, true, true) {
			t.Fatalf("host %q activate failed: %q", h, p.axql.errText)
		}
	}
	// Permuted filter order produces the same stable plan key -> zero extra compiles!
	cPerm := namedViewControls{filterIDs: []string{"live", "unread"}, groupID: pickerview.GroupHarness}
	if !p.activateNamedViewWithControls(pickerview.ViewSessionsLive, cPerm, true, true) {
		t.Fatalf("permuted filters failed: %q", p.axql.errText)
	}
	if p.axql.namedPlanCompiles != 1 {
		t.Fatalf("expected compiled plan reuse across refresh/host/order, got namedPlanCompiles=%d", p.axql.namedPlanCompiles)
	}

	// Fresh view activation honors current p.hostFilter instead of silently broadening past it.
	p.handle(ev{t: evRune, r: 'c'}) // clear remembered unread filter so east/r1 matches
	p.hostFilter = "east"
	if !p.activateNamedView(pickerview.ViewSessionsLive, true) {
		t.Fatalf("re-activate under hostFilter=east failed: %q", p.axql.errText)
	}
	rs := p.axql.activeResult()
	resp, _ := p.axql.currentResp()
	if rs.named.controls.host != "east" || len(resp.Rows) != 1 || resp.SessionKeys[0] != "east/r1" {
		t.Fatalf("fresh activation did not honor hostFilter=east: named=%+v keys=%v", rs.named, resp.SessionKeys)
	}
	p.hostFilter = ""

	// 2. Async execution and Esc cancellation over p.axqlExecReady.
	p.axqlExecReady = make(chan axqlExecMsg, 2)
	started := make(chan struct{})
	canceled := make(chan struct{})
	p.AXQL = func(ctx context.Context, _ service.AXQLRequest, allowWrite bool) (service.AXQLResponse, error) {
		if allowWrite {
			t.Error("transcript view must never request allowWrite=true")
		}
		close(started)
		<-ctx.Done()
		close(canceled)
		return service.AXQLResponse{}, ctx.Err()
	}

	if !p.activateNamedView("slow_msgs", true) {
		t.Fatalf("async slow_msgs launch failed: %q", p.axql.errText)
	}
	if !p.axql.inFlight {
		t.Fatal("expected async named view launch to set inFlight=true")
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for async transcript view to start")
	}
	p.cancelAXQLInFlight()
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for async transcript view context cancellation")
	}
	select {
	case msg := <-p.axqlExecReady:
		p.handleAXQLExecMsg(msg)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for canceled async exec message")
	}
	if p.axql.inFlight || !strings.Contains(p.axql.notice, "canceled") {
		t.Fatalf("cancel state unexpected: inFlight=%v notice=%q", p.axql.inFlight, p.axql.notice)
	}

	// Async non-transcript view also completes cleanly through p.axqlExecReady.
	if !p.activateNamedView(pickerview.ViewHostsOverview, true) {
		t.Fatalf("async hosts_overview launch failed: %q", p.axql.errText)
	}
	select {
	case msg := <-p.axqlExecReady:
		p.handleAXQLExecMsg(msg)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for async hosts_overview result")
	}
	if rs := p.axql.activeResult(); rs == nil || rs.named == nil || rs.named.viewID != pickerview.ViewHostsOverview {
		t.Fatalf("async hosts_overview did not land cleanly: rs=%+v err=%q", rs, p.axql.errText)
	}
}

func TestNamedViewEventLoopMenuAndReturnScopeIntegrity(t *testing.T) {
	p := newNamedViewTestPicker(t, config.Default())
	p.sc.cols, p.sc.rows = 120, 32
	p.AXQL = func(context.Context, service.AXQLRequest, bool) (service.AXQLResponse, error) {
		return service.AXQLResponse{}, nil
	}

	// Set active native picker state + unfinished AXQL draft before launching event loop.
	p.hostFilter = "east"
	p.locations.hostFilter = "east"
	p.scope = scopeLive
	p.groupBy = "harness"
	p.recompute()
	p.marks["east/r1"] = true

	draft := "SELECT id, name FROM sessions WHERE name LIKE '%wip"
	draftCursor := len("SELECT id, name FROM sessions")
	p.axqlLastQuery = draft
	p.axqlLastCursor = draftCursor
	p.axqlLastCursorText = draft
	p.axqlHasCursor = true
	p.axqlLastSaved = "wip_draft"

	// Precompute exact selectable index for "AXQL views" in the unified f menu.
	reg := p.ensurePresets()
	presetItems := p.buildPresetMenuItems(reg)
	axqlViewsIdx := -1
	pos := 0
	for _, it := range presetItems {
		if it.kind == pmSection {
			continue
		}
		if it.kind == pmNamedViews {
			axqlViewsIdx = pos
			break
		}
		pos++
	}
	if axqlViewsIdx < 0 {
		t.Fatalf("missing pmNamedViews ('AXQL views') in unified f menu: %+v", presetItems)
	}

	// Verify shared liveSnapshotInput does not leak unverified sidebar hints into session_locations.
	p.Targets = nil
	p.invalidatePresetSnapshot()
	snapLocal, err := p.namedViewSnapshot("local", true, false)
	if err != nil {
		t.Fatalf("namedViewSnapshot local failed: %v", err)
	}
	if snapLocal.AXQLSnapshot().Count(axql.EntitySessionLocations) != 0 {
		t.Fatalf("unverified sidebar hints leaked into namedViewSnapshot session_locations: %d", snapLocal.AXQLSnapshot().Count(axql.EntitySessionLocations))
	}
	if p.hostFilter != "east" {
		t.Fatalf("namedViewSnapshot mutated p.hostFilter: got %q, want east", p.hostFilter)
	}

	pw := attachPipeWatcher(t, p)
	loopDone := make(chan error, 1)
	go func() {
		loopDone <- p.runEventLoop(nil, func(Choice) error { return nil })
	}()

	// 1. Press 'f', navigate to "AXQL views", Enter (closes f menu -> opens AXQL views),
	// navigate to "Hosts" (index 3), Enter -> activates hosts_overview asynchronously and returns!
	evs := []ev{{t: evRune, r: 'f'}}
	for range axqlViewsIdx {
		evs = append(evs, ev{t: evDown})
	}
	evs = append(evs,
		ev{t: evEnter},
		ev{t: evDown}, ev{t: evDown}, ev{t: evDown}, ev{t: evEnter},
	)
	pushScreenEvents(p.sc, evs...)

	// Initial hosts_overview must honor active p.hostFilter="east" (1 row: east, no broadening).
	out := pw.waitContains(t, "[VIEW: Hosts]", 3*time.Second)
	if !strings.Contains(out, "host:east") || !strings.Contains(out, "rows 1-1 of 1") {
		t.Fatalf("expected hosts_overview scoped to host:east (1 row), got:\n%s", out)
	}

	// 2. Stale native Session actions must not fire or mutate state during named view results.
	// 3. Result-mode f -> override Host Scope to "All hosts" (index 1 after "AXQL views..."), then Esc.
	pushScreenEvents(p.sc,
		ev{t: evRune, r: 'D'},
		ev{t: evRune, r: 'x'},
		ev{t: evRune, r: 'M'},
		ev{t: evRune, r: 'R'},
		ev{t: evRune, r: ' '},
		ev{t: evRune, r: 'v'},
		ev{t: evRune, r: 'N'},
		ev{t: evRune, r: 'f'}, ev{t: evDown}, ev{t: evEnter}, ev{t: evEsc},
	)
	pw.waitContains(t, "rows 1-3 of 3", 3*time.Second)

	// 4. Open AXQL from named view -> preserves exact unfinished AXQL draft, then hide AXQL and dismiss view (Esc).
	pushScreenEvents(p.sc, ev{t: evRune, r: 'i'})
	pw.waitContains(t, "WHERE name LIKE '%wip", 3*time.Second)

	// INSERT -> NORMAL -> return to native Sessions.
	pushScreenEvents(p.sc, ev{t: evEsc}, ev{t: evRune, r: ';'}, ev{t: evEOF})

	select {
	case err := <-loopDone:
		if err != nil {
			t.Fatalf("runEventLoop returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for runEventLoop to exit")
	}

	// 5. Verify zero scope bleed, zero draft corruption, and zero stale state mutation after return.
	if p.axqlResultsActive() || p.axql.open {
		t.Fatalf("named view/editor not dismissed on return: active=%v open=%v", p.axqlResultsActive(), p.axql.open)
	}
	if p.hostFilter != "east" || p.locations.hostFilter != "east" {
		t.Fatalf("host scope bled on return: hostFilter=%q locHost=%q", p.hostFilter, p.locations.hostFilter)
	}
	if p.scope != scopeLive || p.groupBy != "harness" || !p.marks["east/r1"] || len(p.marks) != 1 {
		t.Fatalf("native picker state mutated on return: scope=%v groupBy=%q marks=%v", p.scope, p.groupBy, p.marks)
	}
	if p.axqlLastQuery != draft || p.axqlLastCursor != draftCursor || p.axqlLastSaved != "wip_draft" || p.axql.ed.text != draft {
		t.Fatalf("AXQL draft corrupted on return: query=%q cursor=%d saved=%q ed=%q", p.axqlLastQuery, p.axqlLastCursor, p.axqlLastSaved, p.axql.ed.text)
	}
	if len(p.choice.Picked) != 0 || p.choice.New {
		t.Fatalf("stale choice triggered during named view: %+v", p.choice)
	}
}

func TestNamedViewEventLoopStartupDefaultViewOnceWhenReady(t *testing.T) {
	t.Run("async initial load activates default_view once and does not re-trigger on later HostUpdate", func(t *testing.T) {
		cfg := config.Default()
		cfg.Picker = config.PickerConfig{
			DefaultView: pickerview.ViewHostsOverview,
		}
		now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
		hostUpdates := make(chan HostUpdate, 1)
		loadReady := make(chan View, 1)

		t.Setenv("XDG_STATE_HOME", t.TempDir())
		p := &picker{
			View: View{
				Config:      view.WithDefaultColumns(cfg),
				HostUpdates: hostUpdates,
			},
			loading:   true,
			scope:     scopeMain,
			collapsed: map[string]bool{},
			marks:     map[string]bool{},
			visual:    -1,
			sc:        newPresetTestScreen(t, 120, 32),
		}
		p.presets.nowFn = func() time.Time { return now }

		pw := attachPipeWatcher(t, p)
		loopDone := make(chan error, 1)
		go func() {
			loopDone <- p.runEventLoop(loadReady, func(Choice) error { return nil })
		}()

		// While initial load is pending, loading screen renders and default_view does NOT fire prematurely.
		loadingOut := pw.waitContains(t, "loading sessions…", 3*time.Second)
		if strings.Contains(loadingOut, "[VIEW: Hosts]") {
			t.Fatalf("default_view activated before initial inventory was ready:\n%s", loadingOut)
		}

		// Deliver initial inventory on loadReady -> default_view activates automatically once ready.
		loadReady <- View{
			Config:      view.WithDefaultColumns(cfg),
			HostUpdates: hostUpdates,
			Sessions: []session.Session{
				{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Last: now}},
			},
			Meta: map[string]view.RowMeta{
				"s1": {Runtime: state.Runtime{State: state.Live}},
			},
			Hosts: []view.HostStatus{
				{Name: "local", State: view.HostOnline, Sessions: 1},
				{Name: "east", State: view.HostOnline, Sessions: 0},
			},
		}

		out := pw.waitContains(t, "[VIEW: Hosts]", 3*time.Second)
		if !strings.Contains(out, "rows 1-2 of 2") {
			t.Fatalf("startup hosts_overview did not render 2 hosts:\n%s", out)
		}

		// Dismiss with Esc, then deliver a later HostUpdate -> must NOT re-open default_view!
		pushScreenEvents(p.sc, ev{t: evEsc})
		pw.waitContains(t, "alpha", 3*time.Second)

		hostUpdates <- HostUpdate{
			Config: view.WithDefaultColumns(cfg),
			Sessions: []session.Session{
				{Details: session.Details{ID: "r1", Name: "remote-merged", Harness: "codex", Last: now}, Host: "east"},
			},
			Hosts: []view.HostStatus{
				{Name: "local", State: view.HostOnline, Sessions: 1},
				{Name: "east", State: view.HostOnline, Sessions: 1},
			},
		}
		pw.waitContains(t, "remote-merged", 3*time.Second)

		pushScreenEvents(p.sc, ev{t: evEOF})
		select {
		case err := <-loopDone:
			if err != nil {
				t.Fatalf("runEventLoop returned error: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for runEventLoop exit")
		}
		if p.axqlResultsActive() {
			t.Fatal("HostUpdate unexpectedly re-activated startup default_view")
		}
	})

	t.Run("transcript default_view never auto-runs or blocks UI on startup", func(t *testing.T) {
		cfg := config.Default()
		cfg.Picker = config.PickerConfig{
			DefaultView: "msgs_startup",
			Views: []config.PickerViewPreset{
				{
					ID:    "msgs_startup",
					Label: "Startup Messages",
					Query: "SELECT session_id, content FROM messages LIMIT 5",
				},
			},
		}
		p := newNamedViewTestPicker(t, cfg)
		var axqlCalls atomic.Int32
		p.AXQL = func(context.Context, service.AXQLRequest, bool) (service.AXQLResponse, error) {
			axqlCalls.Add(1)
			return service.AXQLResponse{}, nil
		}

		loopDone := make(chan error, 1)
		go func() {
			loopDone <- p.runEventLoop(nil, func(Choice) error { return nil })
		}()

		pushScreenEvents(p.sc, ev{t: evEOF})
		select {
		case err := <-loopDone:
			if err != nil {
				t.Fatalf("runEventLoop returned error: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for runEventLoop exit")
		}
		if axqlCalls.Load() != 0 || p.axqlResultsActive() {
			t.Fatalf("startup auto-ran transcript default_view: calls=%d active=%v", axqlCalls.Load(), p.axqlResultsActive())
		}
		if !strings.Contains(p.notice, "transcript history") {
			t.Fatalf("expected startup notice for transcript default_view, got %q", p.notice)
		}
	})
}

func TestNamedViewFailedCanceledAndSuccessHostSwitchDiscardsStaleActions(t *testing.T) {
	newTranscriptPicker := func(t *testing.T) *picker {
		t.Helper()
		cfg := config.Default()
		cfg.Picker = config.PickerConfig{
			Views: []config.PickerViewPreset{
				{
					ID:    "peer_msgs",
					Label: "Peer Messages",
					Query: "SELECT session_id, role, content FROM messages LIMIT 5",
				},
			},
		}
		p := newNamedViewTestPicker(t, cfg)
		p.sc.cols, p.sc.rows = 120, 32
		p.axqlBusyDelay = 10 * time.Millisecond
		return p
	}

	peerAResp := service.AXQLResponse{
		Kind:        string(axql.StmtSelect),
		Entity:      axql.EntityMessages,
		Host:        "east",
		Columns:     []string{"session_id", "role", "content"},
		Rows:        [][]any{{"east/r1", "user", "hello from east"}},
		Keys:        []string{"msg:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		SessionKeys: []string{"east/r1"},
		Total:       1,
		ReadOnly:    true,
	}
	peerBResp := service.AXQLResponse{
		Kind:        string(axql.StmtSelect),
		Entity:      axql.EntityMessages,
		Host:        "west",
		Columns:     []string{"session_id", "role", "content"},
		Rows:        [][]any{{"s1", "user", "hello from west"}},
		Keys:        []string{"msg:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
		SessionKeys: []string{"s1"},
		Total:       1,
		ReadOnly:    true,
	}

	t.Run("failed host switch preserves previous results and discards queued Enter and stale gestures", func(t *testing.T) {
		p := newTranscriptPicker(t)
		p.hostFilter = "east"
		releaseFail := make(chan struct{})
		p.AXQL = func(_ context.Context, req service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
			if req.Peer == "east" {
				return peerAResp, nil
			}
			<-releaseFail
			return service.AXQLResponse{}, service.ErrAXQLPeerUnavailable
		}

		// Load east transcript view first.
		if !p.activateNamedView("peer_msgs", true) {
			t.Fatalf("initial east activate failed: %q", p.axql.errText)
		}
		p.gesture = mouseGesture{target: "axql-list", index: 0}
		p.lastClickKey = "stale-click"

		pw := attachPipeWatcher(t, p)
		var picked Choice
		loopDone := make(chan error, 1)
		go func() {
			loopDone <- p.runEventLoop(nil, func(c Choice) error { picked = c; return nil })
		}()
		pw.waitContains(t, "hello from east", 3*time.Second)

		// Open f menu in result mode: [0]=AXQL views..., [1]=local, [2]=east, [3]=west -> select west.
		pushScreenEvents(p.sc, ev{t: evRune, r: 'f'}, ev{t: evDown}, ev{t: evDown}, ev{t: evDown}, ev{t: evEnter})
		pw.waitContains(t, "Loading transcripts…", 3*time.Second)

		// Press Enter and 'a' while west is loading, then fail west.
		pushScreenEvents(p.sc, ev{t: evEnter}, ev{t: evRune, r: 'a'})
		close(releaseFail)

		pw.waitContains(t, "peer unavailable", 3*time.Second)
		pushScreenEvents(p.sc, ev{t: evEOF})
		select {
		case err := <-loopDone:
			if err != nil {
				t.Fatalf("runEventLoop error: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for event loop exit")
		}

		if len(picked.Picked) != 0 || p.axqlFilter.active {
			t.Fatalf("failed host switch replayed stale Enter/apply against preserved east results: picked=%+v filter=%v", picked.Picked, p.axqlFilter.active)
		}
		if p.gesture.target != "" || p.lastClickKey != "" {
			t.Fatalf("stale gesture persisted after failed host switch: gesture=%+v lastClick=%q", p.gesture, p.lastClickKey)
		}
		if rs := p.axql.activeResult(); rs == nil || rs.named == nil || rs.named.controls.host != "east" {
			t.Fatalf("expected east results preserved after failed west switch, got rs=%+v", rs)
		}
	})

	t.Run("canceled host switch discards queued Enter and stale gestures", func(t *testing.T) {
		p := newTranscriptPicker(t)
		p.hostFilter = "east"
		canceledCh := make(chan struct{})
		p.AXQL = func(ctx context.Context, req service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
			if req.Peer == "east" {
				return peerAResp, nil
			}
			<-ctx.Done()
			close(canceledCh)
			return service.AXQLResponse{}, ctx.Err()
		}

		if !p.activateNamedView("peer_msgs", true) {
			t.Fatalf("initial east activate failed: %q", p.axql.errText)
		}
		p.gesture = mouseGesture{target: "axql-list", index: 0}
		p.lastClickKey = "stale-click"

		pw := attachPipeWatcher(t, p)
		var picked Choice
		loopDone := make(chan error, 1)
		go func() {
			loopDone <- p.runEventLoop(nil, func(c Choice) error { picked = c; return nil })
		}()
		pw.waitContains(t, "hello from east", 3*time.Second)

		// Switch to west, queue Enter while loading, then cancel with Esc.
		pushScreenEvents(p.sc, ev{t: evRune, r: 'f'}, ev{t: evDown}, ev{t: evDown}, ev{t: evDown}, ev{t: evEnter})
		pw.waitContains(t, "Loading transcripts…", 3*time.Second)
		pushScreenEvents(p.sc, ev{t: evEnter}, ev{t: evEsc})

		select {
		case <-canceledCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for west transcript cancel")
		}
		pw.waitContains(t, "AXQL query canceled", 3*time.Second)
		pushScreenEvents(p.sc, ev{t: evEOF})
		select {
		case err := <-loopDone:
			if err != nil {
				t.Fatalf("runEventLoop error: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for event loop exit")
		}
		if len(picked.Picked) != 0 || p.gesture.target != "" || p.lastClickKey != "" {
			t.Fatalf("canceled host switch leaked stale action/gesture: picked=%+v gesture=%+v click=%q", picked.Picked, p.gesture, p.lastClickKey)
		}
	})

	t.Run("successful host switch discards stale Enter queued during loading", func(t *testing.T) {
		p := newTranscriptPicker(t)
		p.hostFilter = "east"
		releaseWest := make(chan struct{})
		p.AXQL = func(_ context.Context, req service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
			if req.Peer == "east" {
				return peerAResp, nil
			}
			<-releaseWest
			return peerBResp, nil
		}

		if !p.activateNamedView("peer_msgs", true) {
			t.Fatalf("initial east activate failed: %q", p.axql.errText)
		}
		p.gesture = mouseGesture{target: "axql-list", index: 0}
		p.lastClickKey = "stale-click"

		pw := attachPipeWatcher(t, p)
		var picked Choice
		loopDone := make(chan error, 1)
		go func() {
			loopDone <- p.runEventLoop(nil, func(c Choice) error { picked = c; return nil })
		}()
		pw.waitContains(t, "hello from east", 3*time.Second)

		pushScreenEvents(p.sc, ev{t: evRune, r: 'f'}, ev{t: evDown}, ev{t: evDown}, ev{t: evDown}, ev{t: evEnter})
		pw.waitContains(t, "Loading transcripts…", 3*time.Second)
		pushScreenEvents(p.sc, ev{t: evEnter})
		close(releaseWest)

		pw.waitContains(t, "hello from west", 3*time.Second)
		pushScreenEvents(p.sc, ev{t: evEOF})
		select {
		case err := <-loopDone:
			if err != nil {
				t.Fatalf("runEventLoop error: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for event loop exit")
		}
		if len(picked.Picked) != 0 || p.gesture.target != "" || p.lastClickKey != "" {
			t.Fatalf("successful host switch replayed stale Enter/gesture against unseen rows: picked=%+v gesture=%+v click=%q", picked.Picked, p.gesture, p.lastClickKey)
		}
		if rs := p.axql.activeResult(); rs == nil || rs.named == nil || rs.named.controls.host != "west" {
			t.Fatalf("expected west active after switch, got rs=%+v", rs)
		}
	})
}

func TestNamedViewMuxScopedViewRefusesBroadeningApply(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	cfg := config.Default()
	rows := []session.Session{
		{Details: session.Details{ID: "s-tmux", Name: "tmux-work", Harness: "claude", Last: now}},
		{Details: session.Details{ID: "s-rex", Name: "rex-work", Harness: "codex", Last: now.Add(-time.Minute)}},
	}
	meta := map[string]view.RowMeta{
		"s-tmux": {Runtime: state.Runtime{State: state.Live}, Mux: "tmux"},
		"s-rex":  {Runtime: state.Runtime{State: state.Live}, Mux: "rex"},
	}
	p := newPresetTestPicker(t, cfg, rows, meta)
	p.presets.nowFn = func() time.Time { return now }
	p.locations.muxFilter = "tmux"
	p.invalidatePresetSnapshot()

	if !p.activateNamedView(pickerview.ViewSessionsLive, true) {
		t.Fatalf("activate sessions_live under mux=tmux failed: %q", p.axql.errText)
	}
	rs := p.axql.activeResult()
	resp, ok := p.axql.currentResp()
	if !ok || rs == nil || rs.named == nil || rs.named.muxFilter != "tmux" {
		t.Fatalf("expected retained muxFilter=tmux on named view, got rs=%+v", rs)
	}
	if !slices.Equal(resp.SessionKeys, []string{"s-tmux"}) {
		t.Fatalf("mux-scoped sessions_live admitted other mux sessions: %v", resp.SessionKeys)
	}
	plain := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	if !strings.Contains(plain, "Client:tmux") {
		t.Fatalf("toolbar did not surface retained Client:tmux scope:\n%s", plain)
	}
	if strings.Contains(plain, "apply (a)") {
		t.Fatalf("hint bar advertised apply (a) on mux-scoped view:\n%s", plain)
	}
	if p.canApplyAXQLFilter(resp) || p.applyAXQLFilterFromResults() || p.axqlFilter.active {
		t.Fatalf("mux-scoped named view must refuse apply (a) to prevent mux broadening on refresh")
	}
	if !strings.Contains(p.axql.notice, "Client filter") {
		t.Fatalf("expected explicit mux-filter refusal notice, got %q", p.axql.notice)
	}
	// Enter still opens the exact mux-isolated Session directly.
	if !p.handle(ev{t: evEnter}) || len(p.choice.Picked) != 1 || p.choice.Picked[0].ID != "s-tmux" {
		t.Fatalf("Enter on mux-scoped sessions_live failed: choice=%+v", p.choice)
	}
	p.choice = Choice{}

	// Once mux filter is cleared and view refreshed, both sessions appear and apply works cleanly.
	p.locations.muxFilter = ""
	p.handle(ev{t: evRune, r: 'r'})
	resp, _ = p.axql.currentResp()
	if len(resp.SessionKeys) != 2 || !p.canApplyAXQLFilter(resp) {
		t.Fatalf("after clearing muxFilter expected 2 rows and apply enabled: keys=%v canApply=%v", resp.SessionKeys, p.canApplyAXQLFilter(resp))
	}
}

func TestNamedViewClockRelativeQueryInvalidatesStaleSnapshot(t *testing.T) {
	t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	curNow := t0
	cfg := config.Default()
	cfg.Picker = config.PickerConfig{
		Views: []config.PickerViewPreset{
			{
				ID:    "recent_1h",
				Label: "Last Hour",
				Query: "SELECT id, name FROM sessions WHERE updated_timestamp >= AGO('1h') ORDER BY id ASC",
			},
		},
	}
	rows := []session.Session{
		{Details: session.Details{ID: "fresh", Name: "fresh-sess", Harness: "claude", Last: t0.Add(-30 * time.Minute)}},
		{Details: session.Details{ID: "old", Name: "old-sess", Harness: "codex", Last: t0.Add(-2 * time.Hour)}},
	}
	meta := map[string]view.RowMeta{
		"fresh": {Runtime: state.Runtime{State: state.Live}},
		"old":   {Runtime: state.Runtime{State: state.Live}},
	}
	p := newPresetTestPicker(t, cfg, rows, meta)
	p.presets.nowFn = func() time.Time { return curNow }

	// At T0: "fresh" (30m old) matches AGO('1h').
	if !p.activateNamedView("recent_1h", true) {
		t.Fatalf("initial recent_1h failed: %q", p.axql.errText)
	}
	if resp, _ := p.axql.currentResp(); !slices.Equal(resp.Keys, []string{"fresh"}) {
		t.Fatalf("at T0 expected [fresh], got %v", resp.Keys)
	}

	// Dismiss and advance clock by 45m (fresh is now 75m old) with ZERO inventory changes.
	p.dismissAXQLResults()
	curNow = t0.Add(45 * time.Minute)

	// Reopening recent_1h must invalidate stale snapshot clock and exclude expired "fresh".
	if !p.activateNamedView("recent_1h", true) {
		t.Fatalf("reopen recent_1h after cutoff failed: %q", p.axql.errText)
	}
	if resp, _ := p.axql.currentResp(); len(resp.Rows) != 0 {
		t.Fatalf("stale clock preserved expired row on reopen (default scope): %+v", resp.Rows)
	}

	// Also verify overridden-host cache (p.axql.namedSnap) invalidates clock when time advances.
	curNow = t0
	if !p.activateNamedViewWithControls("recent_1h", namedViewControls{host: "local"}, true, true) {
		t.Fatalf("local recent_1h at T0 failed: %q", p.axql.errText)
	}
	if resp, _ := p.axql.currentResp(); !slices.Equal(resp.Keys, []string{"fresh"}) {
		t.Fatalf("local at T0 expected [fresh], got %v", resp.Keys)
	}
	curNow = t0.Add(45 * time.Minute)
	if !p.activateNamedViewWithControls("recent_1h", namedViewControls{host: "local"}, true, true) {
		t.Fatalf("local recent_1h at T0+45m failed: %q", p.axql.errText)
	}
	if resp, _ := p.axql.currentResp(); len(resp.Rows) != 0 {
		t.Fatalf("stale clock preserved expired row on overridden-host cache: %+v", resp.Rows)
	}

	// Explicit r refresh evaluates with fresh clock and drops expired rows;
	// background tickPresetClock does NOT silently mutate an open named view.
	curNow = t0
	if !p.activateNamedView("recent_1h", true) {
		t.Fatalf("re-open recent_1h at T0 failed: %q", p.axql.errText)
	}
	if resp, _ := p.axql.currentResp(); len(resp.Rows) != 1 {
		t.Fatalf("expected 1 row before advance, got %d", len(resp.Rows))
	}
	curNow = t0.Add(45 * time.Minute)
	p.tickPresetClock(curNow)
	if resp, _ := p.axql.currentResp(); !slices.Equal(resp.Keys, []string{"fresh"}) {
		t.Fatalf("tickPresetClock unexpectedly mutated open named view in background: %v", resp.Keys)
	}
	p.handle(ev{t: evRune, r: 'r'})
	if resp, _ := p.axql.currentResp(); len(resp.Rows) != 0 {
		t.Fatalf("explicit r refresh did not expire row in clock-relative named view: %+v", resp.Rows)
	}
}

func TestNamedViewClockTickPreservesEditorFocusAndPinnedSelection(t *testing.T) {
	t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	var curNowNano atomic.Int64
	curNowNano.Store(t0.UnixNano())

	cfg := config.Default()
	cfg.Picker = config.PickerConfig{
		Views: []config.PickerViewPreset{
			{
				ID:    "recent_1h",
				Label: "Last Hour",
				Query: "SELECT id, name FROM sessions WHERE updated_timestamp >= AGO('1h') ORDER BY id ASC",
			},
		},
	}
	rows := []session.Session{
		{Details: session.Details{ID: "a-expiring", Name: "expiring-sess", Harness: "claude", Last: t0.Add(-50 * time.Minute)}},
		{Details: session.Details{ID: "b-surviving", Name: "surviving-sess", Harness: "codex", Last: t0.Add(-10 * time.Minute)}},
	}
	meta := map[string]view.RowMeta{
		"a-expiring":  {Runtime: state.Runtime{State: state.Live}},
		"b-surviving": {Runtime: state.Runtime{State: state.Live}},
	}

	t.Run("editor focus and real typing survive background clock ticks on AGO view", func(t *testing.T) {
		curNowNano.Store(t0.UnixNano())
		p := newPresetTestPicker(t, cfg, rows, meta)
		p.presets.nowFn = func() time.Time { return time.Unix(0, curNowNano.Load()).UTC() }
		p.AXQL = func(context.Context, service.AXQLRequest, bool) (service.AXQLResponse, error) {
			return service.AXQLResponse{}, nil
		}

		if !p.activateNamedView("recent_1h", true) {
			t.Fatalf("activate recent_1h failed: %q", p.axql.errText)
		}
		// Press 'i' to open & focus inline AXQL editor above the AGO() view.
		p.handle(ev{t: evRune, r: 'i'})
		if !p.axql.open || !p.axql.focused || p.axql.ed.mode != axqlModeInsert {
			t.Fatalf("i did not focus editor in INSERT mode: open=%v focused=%v mode=%v", p.axql.open, p.axql.focused, p.axql.ed.mode)
		}

		// Advance clock past the 1h cutoff and run periodic clock tick while user is typing.
		curNowNano.Store(t0.Add(20 * time.Minute).UnixNano())
		p.tickPresetClock(t0.Add(20 * time.Minute))

		if !p.axql.focused || p.axql.ed.mode != axqlModeInsert {
			t.Fatalf("clock tick stole editor focus: focused=%v mode=%v", p.axql.focused, p.axql.ed.mode)
		}
		for _, r := range "SELECT 1" {
			p.handle(ev{t: evRune, r: r})
		}
		if p.axql.ed.text != "SELECT 1" || p.axqlLastQuery != "SELECT 1" {
			t.Fatalf("real typing after clock tick was lost or redirected: ed=%q draft=%q", p.axql.ed.text, p.axqlLastQuery)
		}
	})

	t.Run("pinned selection never silently retargets Enter and explicit r refreshes and redraws", func(t *testing.T) {
		curNowNano.Store(t0.UnixNano())
		p := newPresetTestPicker(t, cfg, rows, meta)
		p.presets.nowFn = func() time.Time { return time.Unix(0, curNowNano.Load()).UTC() }

		if !p.activateNamedView("recent_1h", true) {
			t.Fatalf("activate recent_1h failed: %q", p.axql.errText)
		}
		// Cursor is on row 0 ("a-expiring"). Advance clock so row 0 is past the 1h cutoff.
		curNowNano.Store(t0.Add(20 * time.Minute).UnixNano())
		p.tickPresetClock(t0.Add(20 * time.Minute))

		// Pressing Enter must still open the exact displayed row ("a-expiring"), never silently retargeting to "b-surviving".
		if !p.handle(ev{t: evEnter}) || len(p.choice.Picked) != 1 || p.choice.Picked[0].ID != "a-expiring" {
			t.Fatalf("Enter silently retargeted after clock tick: choice=%+v", p.choice)
		}
		p.choice = Choice{}

		// Explicit 'r' in real event loop re-evaluates with fresh clock and redraws only [b-surviving].
		pw := attachPipeWatcher(t, p)
		loopDone := make(chan error, 1)
		go func() {
			loopDone <- p.runEventLoop(nil, func(Choice) error { return nil })
		}()
		pw.waitContains(t, "expiring-sess", 3*time.Second)

		beforeRefresh := pw.snapshotLen()
		pushScreenEvents(p.sc, ev{t: evRune, r: 'r'})
		refreshed := pw.waitAfterContains(t, beforeRefresh, "rows 1-1 of 1", 3*time.Second)
		if !strings.Contains(refreshed, "surviving-sess") || strings.Contains(refreshed, "expiring-sess") {
			t.Fatalf("explicit r refresh did not redraw fresh AGO('1h') membership:\n%s", refreshed)
		}
		pushScreenEvents(p.sc, ev{t: evEOF})
		select {
		case err := <-loopDone:
			if err != nil {
				t.Fatalf("runEventLoop error: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for runEventLoop exit")
		}
	})
}

func TestNamedViewFastTransitionAndSyncValidationDiscardBufferedEnter(t *testing.T) {
	newFastTranscriptPicker := func(t *testing.T) *picker {
		t.Helper()
		cfg := config.Default()
		cfg.Picker = config.PickerConfig{
			Views: []config.PickerViewPreset{
				{
					ID:    "peer_msgs",
					Label: "Peer Messages",
					Query: "SELECT session_id, role, content FROM messages LIMIT 5",
				},
				{
					ID:    "local_panes",
					Label: "Local Panes",
					Query: "SELECT process, title FROM panes ORDER BY process ASC",
				},
			},
		}
		p := newNamedViewTestPicker(t, cfg)
		p.sc.cols, p.sc.rows = 120, 32
		// Keep busyDelay long so fast transitions finish BEFORE busyShown flips true.
		p.axqlBusyDelay = 5 * time.Second
		return p
	}

	peerAResp := service.AXQLResponse{
		Kind:        string(axql.StmtSelect),
		Entity:      axql.EntityMessages,
		Host:        "east",
		Columns:     []string{"session_id", "role", "content"},
		Rows:        [][]any{{"east/r1", "user", "hello from east"}},
		Keys:        []string{"msg:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		SessionKeys: []string{"east/r1"},
		Total:       1,
		ReadOnly:    true,
	}
	peerBResp := service.AXQLResponse{
		Kind:        string(axql.StmtSelect),
		Entity:      axql.EntityMessages,
		Host:        "west",
		Columns:     []string{"session_id", "role", "content"},
		Rows:        [][]any{{"s1", "user", "hello from west"}},
		Keys:        []string{"msg:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
		SessionKeys: []string{"s1"},
		Total:       1,
		ReadOnly:    true,
	}

	t.Run("fast peer switch before busy delay discards screen-buffered Enter", func(t *testing.T) {
		p := newFastTranscriptPicker(t)
		p.hostFilter = "east"
		westStarted := make(chan struct{})
		releaseWest := make(chan struct{})
		p.AXQL = func(_ context.Context, req service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
			if req.Peer == "east" {
				return peerAResp, nil
			}
			close(westStarted)
			<-releaseWest
			return peerBResp, nil
		}

		if !p.activateNamedView("peer_msgs", true) {
			t.Fatalf("initial east activate failed: %q", p.axql.errText)
		}

		pw := attachPipeWatcher(t, p)
		var picked Choice
		loopDone := make(chan error, 1)
		go func() {
			loopDone <- p.runEventLoop(nil, func(c Choice) error { picked = c; return nil })
		}()
		pw.waitContains(t, "hello from east", 3*time.Second)

		// Trigger peer switch east -> west via f menu; wait until west is in flight (< busyDelay).
		pushScreenEvents(p.sc, ev{t: evRune, r: 'f'}, ev{t: evDown}, ev{t: evDown}, ev{t: evDown}, ev{t: evEnter})
		select {
		case <-westStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for west transcript query to start")
		}

		// Queue Enter into p.sc.events BEFORE busy delay fires, then complete west quickly.
		pushScreenEvents(p.sc, ev{t: evEnter})
		close(releaseWest)

		pw.waitContains(t, "hello from west", 3*time.Second)
		pushScreenEvents(p.sc, ev{t: evEOF})
		select {
		case err := <-loopDone:
			if err != nil {
				t.Fatalf("runEventLoop error: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for runEventLoop exit")
		}

		if len(picked.Picked) != 0 {
			t.Fatalf("buffered Enter survived fast peer switch and opened unseen session: %+v", picked.Picked)
		}
		if rs := p.axql.activeResult(); rs == nil || rs.named == nil || rs.named.controls.host != "west" {
			t.Fatalf("expected west active after fast switch, got rs=%+v", rs)
		}
	})

	t.Run("fast peer switch discards stale Enter but preserves mode-switch and real editor typing", func(t *testing.T) {
		p := newFastTranscriptPicker(t)
		p.hostFilter = "east"
		westStarted := make(chan struct{})
		releaseWest := make(chan struct{})
		p.AXQL = func(_ context.Context, req service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
			if req.Peer == "east" {
				return peerAResp, nil
			}
			close(westStarted)
			<-releaseWest
			return peerBResp, nil
		}

		if !p.activateNamedView("peer_msgs", true) {
			t.Fatalf("initial east activate failed: %q", p.axql.errText)
		}

		pw := attachPipeWatcher(t, p)
		var picked Choice
		loopDone := make(chan error, 1)
		go func() {
			loopDone <- p.runEventLoop(nil, func(c Choice) error { picked = c; return nil })
		}()
		pw.waitContains(t, "hello from east", 3*time.Second)

		pushScreenEvents(p.sc, ev{t: evRune, r: 'f'}, ev{t: evDown}, ev{t: evDown}, ev{t: evDown}, ev{t: evEnter})
		select {
		case <-westStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for west transcript query to start")
		}

		// Queue stale Enter followed by 'i' (open editor) + real typing "ab", then release west.
		pushScreenEvents(p.sc, ev{t: evEnter}, ev{t: evRune, r: 'i'}, ev{t: evRune, r: 'a'}, ev{t: evRune, r: 'b'})
		close(releaseWest)

		pw.waitContains(t, "hello from west", 3*time.Second)
		pw.waitContains(t, "[INSERT]", 3*time.Second)
		pushScreenEvents(p.sc, ev{t: evEOF})
		select {
		case err := <-loopDone:
			if err != nil {
				t.Fatalf("runEventLoop error: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for runEventLoop exit")
		}

		if len(picked.Picked) != 0 {
			t.Fatalf("stale Enter opened session during fast switch: %+v", picked.Picked)
		}
		if !p.axql.open || !p.axql.focused || p.axql.ed.text != "ab" {
			t.Fatalf("real typing after mode-switch was discarded: open=%v focused=%v text=%q", p.axql.open, p.axql.focused, p.axql.ed.text)
		}
	})

	t.Run("synchronous validation failure discards buffered Enter against previous results", func(t *testing.T) {
		p := newFastTranscriptPicker(t)
		p.hostFilter = "east"

		// Active view on east has 1 Session ("east/r1").
		if !p.activateNamedView(pickerview.ViewSessionsLive, true) {
			t.Fatalf("initial sessions_live failed: %q", p.axql.errText)
		}

		pw := attachPipeWatcher(t, p)
		var picked Choice
		loopDone := make(chan error, 1)
		go func() {
			loopDone <- p.runEventLoop(nil, func(c Choice) error { picked = c; return nil })
		}()
		pw.waitContains(t, "remote-api", 3*time.Second)

		// Open f -> AXQL views... -> select local_panes (index 5 after 4 builtins + peer_msgs)
		// under p.hostFilter="east" (synchronous validateNamedViewHost failure!), with Enter queued right behind.
		pushScreenEvents(p.sc,
			ev{t: evRune, r: 'f'}, ev{t: evEnter},
			ev{t: evDown}, ev{t: evDown}, ev{t: evDown}, ev{t: evDown}, ev{t: evDown}, ev{t: evEnter},
			ev{t: evEnter}, // stale buffered Enter that must NOT open previous east/r1!
		)

		pw.waitContains(t, "Error: invalid picker scope", 3*time.Second)
		pushScreenEvents(p.sc, ev{t: evEOF})
		select {
		case err := <-loopDone:
			if err != nil {
				t.Fatalf("runEventLoop error: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for runEventLoop exit")
		}

		if !strings.Contains(p.axql.errText, "local scope") {
			t.Fatalf("expected explicit local-scope error text, got %q", p.axql.errText)
		}

		if len(picked.Picked) != 0 {
			t.Fatalf("synchronous validation failure left buffered Enter targeting previous results: %+v", picked.Picked)
		}
		if rs := p.axql.activeResult(); rs == nil || rs.named == nil || rs.named.viewID != pickerview.ViewSessionsLive {
			t.Fatalf("expected previous sessions_live preserved on validation error, got rs=%+v", rs)
		}
	})

	t.Run("non-mode inputs preceding Enter are discarded on fast and slow switches", func(t *testing.T) {
		prefixes := []struct {
			name string
			evs  []ev
		}{
			{"ctrl_d_then_enter", []ev{{t: evCtrl, r: 'd'}, {t: evEnter}}},
			{"ctrl_u_then_enter", []ev{{t: evCtrl, r: 'u'}, {t: evEnter}}},
			{"unbound_rune_then_enter", []ev{{t: evRune, r: 'z'}, {t: evEnter}}},
			{"f_menu_then_enter", []ev{{t: evRune, r: 'f'}, {t: evEnter}}},
			{"esc_then_enter", []ev{{t: evEsc}, {t: evEnter}}},
		}

		for _, tc := range prefixes {
			t.Run("fast_"+tc.name, func(t *testing.T) {
				p := newFastTranscriptPicker(t)
				p.hostFilter = "east"
				westStarted := make(chan struct{})
				releaseWest := make(chan struct{})
				p.AXQL = func(_ context.Context, req service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
					if req.Peer == "east" {
						return peerAResp, nil
					}
					close(westStarted)
					<-releaseWest
					return peerBResp, nil
				}
				if !p.activateNamedView("peer_msgs", true) {
					t.Fatalf("initial east activate failed: %q", p.axql.errText)
				}

				pw := attachPipeWatcher(t, p)
				var picked Choice
				loopDone := make(chan error, 1)
				go func() {
					loopDone <- p.runEventLoop(nil, func(c Choice) error { picked = c; return nil })
				}()
				pw.waitContains(t, "hello from east", 3*time.Second)

				pushScreenEvents(p.sc, ev{t: evRune, r: 'f'}, ev{t: evDown}, ev{t: evDown}, ev{t: evDown}, ev{t: evEnter})
				select {
				case <-westStarted:
				case <-time.After(3 * time.Second):
					t.Fatal("timed out waiting for west query")
				}

				pushScreenEvents(p.sc, tc.evs...)
				close(releaseWest)

				pw.waitContains(t, "hello from west", 3*time.Second)
				pushScreenEvents(p.sc, ev{t: evEOF})
				select {
				case err := <-loopDone:
					if err != nil {
						t.Fatalf("runEventLoop error: %v", err)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("timed out waiting for runEventLoop exit")
				}
				if len(picked.Picked) != 0 {
					t.Fatalf("%s replayed Enter on fast switch: %+v", tc.name, picked.Picked)
				}
			})

			t.Run("slow_failed_"+tc.name, func(t *testing.T) {
				p := newFastTranscriptPicker(t)
				p.axqlBusyDelay = 10 * time.Millisecond
				p.hostFilter = "east"
				releaseFail := make(chan struct{})
				p.AXQL = func(_ context.Context, req service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
					if req.Peer == "east" {
						return peerAResp, nil
					}
					<-releaseFail
					return service.AXQLResponse{}, service.ErrAXQLPeerUnavailable
				}
				if !p.activateNamedView("peer_msgs", true) {
					t.Fatalf("initial east activate failed: %q", p.axql.errText)
				}

				pw := attachPipeWatcher(t, p)
				var picked Choice
				loopDone := make(chan error, 1)
				go func() {
					loopDone <- p.runEventLoop(nil, func(c Choice) error { picked = c; return nil })
				}()
				pw.waitContains(t, "hello from east", 3*time.Second)

				pushScreenEvents(p.sc, ev{t: evRune, r: 'f'}, ev{t: evDown}, ev{t: evDown}, ev{t: evDown}, ev{t: evEnter})
				pw.waitContains(t, "Loading transcripts…", 3*time.Second)

				pushScreenEvents(p.sc, tc.evs...)
				close(releaseFail)

				wantStatus := "peer unavailable"
				if len(tc.evs) > 0 && tc.evs[0].t == evEsc {
					wantStatus = "AXQL query canceled"
				}
				pw.waitContains(t, wantStatus, 3*time.Second)
				pushScreenEvents(p.sc, ev{t: evEOF})
				select {
				case err := <-loopDone:
					if err != nil {
						t.Fatalf("runEventLoop error: %v", err)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("timed out waiting for runEventLoop exit")
				}
				if len(picked.Picked) != 0 {
					t.Fatalf("%s replayed Enter on slow failed switch: %+v", tc.name, picked.Picked)
				}
				if rs := p.axql.activeResult(); rs == nil || rs.named == nil || rs.named.controls.host != "east" {
					t.Fatalf("expected east preserved after failed switch, got rs=%+v", rs)
				}
			})
		}
	})

	t.Run("positive list preserves all genuine editor mode switches and rejects non-entering Q or nil AXQL", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			modeEv   ev
			wantText string
		}{
			{"i_opens_editor", ev{t: evRune, r: 'i'}, "xy"},
			{"slash_opens_editor", ev{t: evRune, r: '/'}, "xy"},
			{"tab_opens_editor", ev{t: evTab}, "xy"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p := newFastTranscriptPicker(t)
				p.hostFilter = "east"
				westStarted := make(chan struct{})
				releaseWest := make(chan struct{})
				p.AXQL = func(_ context.Context, req service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
					if req.Peer == "east" {
						return peerAResp, nil
					}
					close(westStarted)
					<-releaseWest
					return peerBResp, nil
				}
				if !p.activateNamedView("peer_msgs", true) {
					t.Fatalf("initial east activate failed: %q", p.axql.errText)
				}

				pw := attachPipeWatcher(t, p)
				var picked Choice
				loopDone := make(chan error, 1)
				go func() {
					loopDone <- p.runEventLoop(nil, func(c Choice) error { picked = c; return nil })
				}()
				pw.waitContains(t, "hello from east", 3*time.Second)

				pushScreenEvents(p.sc, ev{t: evRune, r: 'f'}, ev{t: evDown}, ev{t: evDown}, ev{t: evDown}, ev{t: evEnter})
				select {
				case <-westStarted:
				case <-time.After(3 * time.Second):
					t.Fatal("timed out waiting for west query")
				}

				// Queue non-mode Ctrl-D + stale Enter BEFORE genuine editor mode switch + real typing.
				pushScreenEvents(p.sc,
					ev{t: evCtrl, r: 'd'},
					ev{t: evEnter},
					tc.modeEv,
					ev{t: evRune, r: 'x'},
					ev{t: evRune, r: 'y'},
				)
				close(releaseWest)

				pw.waitContains(t, "hello from west", 3*time.Second)
				pw.waitContains(t, "[INSERT]", 3*time.Second)
				pushScreenEvents(p.sc, ev{t: evEOF})
				select {
				case err := <-loopDone:
					if err != nil {
						t.Fatalf("runEventLoop error: %v", err)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("timed out waiting for runEventLoop exit")
				}
				if len(picked.Picked) != 0 {
					t.Fatalf("%s: stale Enter fired: %+v", tc.name, picked.Picked)
				}
				if !p.axql.open || !p.axql.focused || p.axql.ed.text != tc.wantText {
					t.Fatalf("%s: editor typing lost: open=%v focused=%v text=%q", tc.name, p.axql.open, p.axql.focused, p.axql.ed.text)
				}
			})
		}

		// When editor is already open (unfocused), AXQL hides editor rather than entering INSERT mode:
		// AXQL + Enter must both be discarded, and when p.AXQL == nil, i + Enter must both be discarded.
		p := newFastTranscriptPicker(t)
		p.AXQL = func(context.Context, service.AXQLRequest, bool) (service.AXQLResponse, error) {
			return service.AXQLResponse{}, nil
		}
		p.axql.open = true
		p.axql.focused = false
		p.axql.pendingEvs = []ev{{t: evRune, r: ';'}, {t: evEnter}}
		p.discardNamedViewTransitionInputs(false)
		if len(p.axql.pendingEvs) != 0 {
			t.Fatalf("AXQL while editor already open must not preserve trailing Enter: %+v", p.axql.pendingEvs)
		}

		p.axql.open = false
		p.AXQL = nil
		pushScreenEvents(p.sc, ev{t: evRune, r: 'i'}, ev{t: evEnter})
		p.discardNamedViewTransitionInputs(true)
		if len(p.axql.pendingEvs) != 0 || len(p.sc.events) != 0 {
			t.Fatalf("i when AXQL service is nil must not preserve trailing Enter: pending=%+v screen=%d", p.axql.pendingEvs, len(p.sc.events))
		}
	})
}

func TestNamedViewGenericTranscriptResultCannotClaimOwnership(t *testing.T) {
	const query = `WITH t AS (SELECT session_id, content FROM messages) SELECT session_id AS k, content AS k FROM t`
	cfg := config.Default()
	cfg.Picker.Views = []config.PickerViewPreset{{ID: "history", Label: "History", Query: query}}
	p := newNamedViewTestPicker(t, cfg)
	reply := service.AXQLResponse{
		Kind: "select", Entity: "query", Host: "east", ReadOnly: true, Total: 1,
		Columns: []string{"k", "k"}, ColumnTypes: []string{"string", "unknown"},
		Rows: [][]any{{"east/r1", "content"}}, Keys: []string{"row:cccccccccccccccccccccccccccccccc"},
	}
	p.hostFilter = "east"
	p.AXQL = func(_ context.Context, req service.AXQLRequest, write bool) (service.AXQLResponse, error) {
		if req.Peer != "east" || req.Query != query || write {
			t.Fatalf("wrong transcript scope: request=%+v write=%t", req, write)
		}
		return reply, nil
	}
	if !p.activateNamedView("history", true) {
		t.Fatalf("valid peer result rejected: %s", p.axql.errText)
	}
	page, ok := p.axql.currentResp()
	if !ok || page.Entity != "query" || p.canApplyAXQLFilter(page) || p.openSelectedAXQLSession() || len(p.choice.Picked) != 0 {
		t.Fatalf("generic result did not stay inspect-only: %+v", page)
	}
	reply.Entity, reply.SessionKeys = axql.EntityMessages, []string{"east/r1"}
	if p.activateNamedView("history", true) || p.axql.errText == "" {
		t.Fatal("accepted invented owner on generic transcript view")
	}
	if _, err := collectAllAXQLSessionKeys(t.Context(), p.AXQL, service.AXQLRequest{Peer: "east", Query: query}); err == nil {
		t.Fatal("filter refresh collected invented Session identity")
	}
}

func TestNamedViewTranscriptHostScopeExplicitLocalAndPeers(t *testing.T) {
	cfg := config.Default()
	cfg.Picker = config.PickerConfig{
		Views: []config.PickerViewPreset{
			{
				ID:    "msgs_scope",
				Label: "Messages",
				Query: "SELECT session_id, role, content FROM messages LIMIT 5",
			},
		},
	}
	p := newNamedViewTestPicker(t, cfg)
	p.sc.cols, p.sc.rows = 120, 32
	p.hostFilter = "" // native picker on "All hosts"

	var reqs []service.AXQLRequest
	p.AXQL = func(_ context.Context, req service.AXQLRequest, allowWrite bool) (service.AXQLResponse, error) {
		if allowWrite {
			t.Error("transcript view must stay read-only")
		}
		reqs = append(reqs, req)
		host := "local"
		sk := "s1"
		if req.Peer != "" {
			host = req.Peer
			sk = req.Peer + "/r1"
		}
		return service.AXQLResponse{
			Kind:        string(axql.StmtSelect),
			Entity:      axql.EntityMessages,
			Host:        host,
			Columns:     []string{"session_id", "role", "content"},
			Rows:        [][]any{{sk, "user", "msg on " + host}},
			Keys:        []string{"msg:cccccccccccccccccccccccccccccccc"},
			SessionKeys: []string{sk},
			Total:       1,
			ReadOnly:    true,
		}, nil
	}

	// Opening messages view from "All hosts" picker must resolve explicitly to local, never misleading "All hosts".
	if !p.activateNamedView("msgs_scope", true) {
		t.Fatalf("activate msgs_scope failed: %q", p.axql.errText)
	}
	if len(reqs) != 1 || !reqs[0].LocalOnly || reqs[0].Peer != "" {
		t.Fatalf("expected explicit LocalOnly transcript request, got %+v", reqs)
	}
	rs := p.axql.activeResult()
	if rs == nil || rs.named == nil || rs.named.controls.host != "local" {
		t.Fatalf("expected transcript controls.host='local', got rs=%+v", rs)
	}
	plain := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	if !strings.Contains(plain, "host:local") {
		t.Fatalf("transcript toolbar did not surface explicit host:local:\n%s", plain)
	}

	// Result-mode f menu must expose explicit local and individual peers — NEVER "All hosts".
	items := p.buildAXQLResultMenuItems(p.ensurePresets(), rs)
	var hostIDs []string
	for _, it := range items {
		if it.kind == rmHostScope {
			if it.id == "" || strings.EqualFold(it.label, "All hosts") {
				t.Fatalf("transcript f menu exposed misleading All hosts option: %+v", it)
			}
			hostIDs = append(hostIDs, it.id)
		}
	}
	if !slices.Equal(hostIDs, []string{"local", "east", "west"}) {
		t.Fatalf("transcript host choices = %v, want [local east west]", hostIDs)
	}

	// Switching to explicit peer "east" via result-mode f sends Peer="east", LocalOnly=false.
	// Selectable indices: [0]=AXQL views..., [1]=local, [2]=east.
	pushScreenEvents(p.sc, ev{t: evDown}, ev{t: evDown}, ev{t: evEnter})
	p.handle(ev{t: evRune, r: 'f'})
	if len(reqs) != 2 || reqs[1].LocalOnly || reqs[1].Peer != "east" {
		t.Fatalf("expected explicit Peer='east' transcript request, got %+v", reqs)
	}
	rs = p.axql.activeResult()
	if rs == nil || rs.named == nil || rs.named.controls.host != "east" {
		t.Fatalf("expected host='east' after switch, got rs=%+v", rs)
	}
	plain = view.StripANSI(strings.Join(p.frameLines(), "\n"))
	if !strings.Contains(plain, "host:east") {
		t.Fatalf("transcript toolbar missing host:east after peer switch:\n%s", plain)
	}
}
